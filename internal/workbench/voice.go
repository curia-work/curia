package workbench

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/util"
)

const (
	DefaultVoiceAPIEndpoint = "https://api.openai.com/v1/audio/transcriptions"
	DefaultVoiceAPIModel    = "whisper-1"
	DefaultVoiceLocalModel  = "small"
	MaxVoiceAudioBytes      = 25 * 1024 * 1024
	VoiceTranscribeTimeout  = 90 * time.Second
	MaxNativeRecordDuration = 120 * time.Second
	MaxConcurrentRecordings = 4
)

var (
	safeVoiceLanguageRe = regexp.MustCompile(`^(?:auto|[a-zA-Z]{2,3}(?:-[a-zA-Z0-9]{2,8})?)$`)
	safeVoiceModelRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/+-]{0,127}$`)
)

// StoredVoiceConfig matches ~/.curia/desktop-voice.json.
type StoredVoiceConfig struct {
	Enabled       bool   `json:"enabled"`
	Mode          string `json:"mode"` // "local" | "api" | "cli"
	Language      string `json:"language"`
	LocalModel    string `json:"localModel"`
	LocalEndpoint string `json:"localEndpoint"`
	LocalCommand  string `json:"localCommand"`
	APIEndpoint   string `json:"apiEndpoint"`
	APIModel      string `json:"apiModel"`
	APIKey        string `json:"apiKey"`
}

// VoiceSettingsPublic mirrors desktop/src/types/bridge.ts VoiceSettingsPublic.
type VoiceSettingsPublic struct {
	Enabled       bool   `json:"enabled"`
	Mode          string `json:"mode"`
	Language      string `json:"language"`
	LocalModel    string `json:"localModel"`
	LocalEndpoint string `json:"localEndpoint"`
	LocalCommand  string `json:"localCommand"`
	APIEndpoint   string `json:"apiEndpoint"`
	APIModel      string `json:"apiModel"`
	HasAPIKey     bool   `json:"hasApiKey"`
	APIKeyMask    string `json:"apiKeyMask"`
}

// VoiceSettingsUpdate mirrors desktop/src/types/bridge.ts VoiceSettingsUpdate.
type VoiceSettingsUpdate struct {
	Enabled       *bool   `json:"enabled,omitempty"`
	Mode          *string `json:"mode,omitempty"`
	Language      *string `json:"language,omitempty"`
	LocalModel    *string `json:"localModel,omitempty"`
	LocalEndpoint *string `json:"localEndpoint,omitempty"`
	LocalCommand  *string `json:"localCommand,omitempty"`
	APIEndpoint   *string `json:"apiEndpoint,omitempty"`
	APIModel      *string `json:"apiModel,omitempty"`
	APIKey        *string `json:"apiKey,omitempty"`
}

// VoiceBackendInfo describes one detected local STT backend.
type VoiceBackendInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Path  string `json:"path,omitempty"`
}

// AudioRecorderInfo describes an available native audio capture tool (pw-record / arecord / ffmpeg).
type AudioRecorderInfo struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// LocalVoiceDetection mirrors desktop/src/types/bridge.ts LocalVoiceDetection plus optional recorders list.
type LocalVoiceDetection struct {
	Available bool                `json:"available"`
	Backends  []VoiceBackendInfo  `json:"backends"`
	Recorders []AudioRecorderInfo `json:"recorders,omitempty"`
	Hint      string              `json:"hint,omitempty"`
}

// VoiceTranscribeRequest mirrors desktop/src/types/bridge.ts VoiceTranscribeRequest.
type VoiceTranscribeRequest struct {
	AudioBase64 string `json:"audioBase64"`
	MimeType    string `json:"mimeType"`
	Mode        string `json:"mode,omitempty"`
	Language    string `json:"language,omitempty"`
}

// VoiceTranscribeResult mirrors desktop/src/types/bridge.ts VoiceTranscribeResult.
type VoiceTranscribeResult struct {
	OK     bool   `json:"ok"`
	Text   string `json:"text,omitempty"`
	Engine string `json:"engine,omitempty"`
	Error  string `json:"error,omitempty"`
	Hint   string `json:"hint,omitempty"`
}

func defaultVoiceConfig() StoredVoiceConfig {
	return StoredVoiceConfig{
		Enabled:       false,
		Mode:          "local",
		Language:      "auto",
		LocalModel:    DefaultVoiceLocalModel,
		LocalEndpoint: "",
		LocalCommand:  "",
		APIEndpoint:   DefaultVoiceAPIEndpoint,
		APIModel:      DefaultVoiceAPIModel,
		APIKey:        "",
	}
}

// MaskSecretKey masks an API key for safe display in Workbench settings.
func MaskSecretKey(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return ""
	}
	if len(clean) <= 8 {
		return "••••"
	}
	return clean[:3] + "••••" + clean[len(clean)-4:]
}

func normalizeVoiceMode(raw string) string {
	switch strings.TrimSpace(raw) {
	case "api", "cli", "local":
		return strings.TrimSpace(raw)
	default:
		return "local"
	}
}

func sanitizeVoiceLanguage(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	if safeVoiceLanguageRe.MatchString(s) {
		return s
	}
	return fallback
}

func sanitizeLocalModel(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	if strings.HasPrefix(s, "-") {
		return fallback
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return fallback
		}
	}
	if safeVoiceModelRe.MatchString(s) || filepath.IsAbs(s) || strings.HasPrefix(s, "~/") {
		return s
	}
	return fallback
}

func sanitizeHTTPURL(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fallback
	}
	return u.String()
}

func isLoopbackURL(raw string) bool { return util.IsLoopbackURL(raw) }

// ToPublicVoiceSettings converts StoredVoiceConfig into its redacted public view.
func ToPublicVoiceSettings(cfg StoredVoiceConfig) VoiceSettingsPublic {
	cleanKey := strings.TrimSpace(cfg.APIKey)
	lang := strings.TrimSpace(cfg.Language)
	if lang == "" {
		lang = "auto"
	}
	localModel := strings.TrimSpace(cfg.LocalModel)
	if localModel == "" {
		localModel = DefaultVoiceLocalModel
	}
	apiEndpoint := strings.TrimSpace(cfg.APIEndpoint)
	if apiEndpoint == "" {
		apiEndpoint = DefaultVoiceAPIEndpoint
	}
	apiModel := strings.TrimSpace(cfg.APIModel)
	if apiModel == "" {
		apiModel = DefaultVoiceAPIModel
	}
	return VoiceSettingsPublic{
		Enabled:       cfg.Enabled,
		Mode:          normalizeVoiceMode(cfg.Mode),
		Language:      lang,
		LocalModel:    localModel,
		LocalEndpoint: strings.TrimSpace(cfg.LocalEndpoint),
		LocalCommand:  strings.TrimSpace(cfg.LocalCommand),
		APIEndpoint:   apiEndpoint,
		APIModel:      apiModel,
		HasAPIKey:     cleanKey != "",
		APIKeyMask:    MaskSecretKey(cleanKey),
	}
}

// VoiceConfigStore stores desktop-voice.json with 0600 atomic writes.
type VoiceConfigStore struct {
	mu       sync.Mutex
	filePath string
}

// NewVoiceConfigStore creates a VoiceConfigStore at filePath (default $CURIA_HOME/desktop-voice.json).
func NewVoiceConfigStore(filePath, curiaHome string) *VoiceConfigStore {
	if filePath == "" {
		if curiaHome == "" {
			curiaHome = config.DefaultHome()
		}
		filePath = filepath.Join(curiaHome, "desktop-voice.json")
	}
	return &VoiceConfigStore{filePath: filePath}
}

// LoadRaw reads StoredVoiceConfig from disk with safe defaults.
func (s *VoiceConfigStore) LoadRaw() StoredVoiceConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadRawLocked()
}

func (s *VoiceConfigStore) loadRawLocked() StoredVoiceConfig {
	def := defaultVoiceConfig()
	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		return def
	}
	var parsed StoredVoiceConfig
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return def
	}
	apiModel := strings.TrimSpace(parsed.APIModel)
	if apiModel == "" {
		apiModel = def.APIModel
	}
	return StoredVoiceConfig{
		Enabled:       parsed.Enabled,
		Mode:          normalizeVoiceMode(parsed.Mode),
		Language:      sanitizeVoiceLanguage(parsed.Language, def.Language),
		LocalModel:    sanitizeLocalModel(parsed.LocalModel, def.LocalModel),
		LocalEndpoint: sanitizeHTTPURL(parsed.LocalEndpoint, ""),
		LocalCommand:  strings.TrimSpace(parsed.LocalCommand),
		APIEndpoint:   sanitizeHTTPURL(parsed.APIEndpoint, def.APIEndpoint),
		APIModel:      apiModel,
		APIKey:        strings.TrimSpace(parsed.APIKey),
	}
}

// GetPublic returns the redacted public voice settings.
func (s *VoiceConfigStore) GetPublic() VoiceSettingsPublic {
	return ToPublicVoiceSettings(s.LoadRaw())
}

// Save applies update and atomically persists desktop-voice.json (0600).
func (s *VoiceConfigStore) Save(update VoiceSettingsUpdate) (VoiceSettingsPublic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cur := s.loadRawLocked()
	next := cur
	if update.Enabled != nil {
		next.Enabled = *update.Enabled
	}
	if update.Mode != nil {
		next.Mode = normalizeVoiceMode(*update.Mode)
	}
	if update.Language != nil {
		next.Language = sanitizeVoiceLanguage(*update.Language, cur.Language)
	}
	if update.LocalModel != nil {
		next.LocalModel = sanitizeLocalModel(*update.LocalModel, cur.LocalModel)
	}
	if update.LocalEndpoint != nil {
		next.LocalEndpoint = sanitizeHTTPURL(*update.LocalEndpoint, "")
	}
	if update.LocalCommand != nil {
		next.LocalCommand = strings.TrimSpace(*update.LocalCommand)
	}
	if update.APIEndpoint != nil {
		next.APIEndpoint = sanitizeHTTPURL(*update.APIEndpoint, cur.APIEndpoint)
	}
	if update.APIModel != nil {
		if m := strings.TrimSpace(*update.APIModel); m != "" {
			next.APIModel = m
		}
	}
	if update.APIKey != nil {
		next.APIKey = strings.TrimSpace(*update.APIKey)
	}

	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return VoiceSettingsPublic{}, err
	}
	data = append(data, '\n')
	if err := writeFileAtomic0600(s.filePath, data); err != nil {
		return VoiceSettingsPublic{}, err
	}
	return ToPublicVoiceSettings(next), nil
}

// SplitCommandTemplate tokenizes a command template with quote awareness and no shell evaluation.
func SplitCommandTemplate(commandLine string) []string {
	var args []string
	var cur strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(commandLine); i++ {
		ch := commandLine[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			if cur.Len() > 0 {
				args = append(args, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		args = append(args, cur.String())
	}
	return args
}

func extensionForMime(mimeType string) string {
	low := strings.ToLower(mimeType)
	switch {
	case strings.Contains(low, "wav"):
		return ".wav"
	case strings.Contains(low, "ogg"):
		return ".ogg"
	case strings.Contains(low, "mp4"), strings.Contains(low, "m4a"), strings.Contains(low, "aac"):
		return ".m4a"
	case strings.Contains(low, "mpeg"), strings.Contains(low, "mp3"):
		return ".mp3"
	case strings.Contains(low, "flac"):
		return ".flac"
	default:
		return ".webm"
	}
}

// VoiceService provides voice settings, STT backend discovery, transcription, and native audio capture.
type VoiceService struct {
	Store         *VoiceConfigStore
	HTTPClient    *http.Client
	LookPath      func(file string) (string, error)
	HomeDir       string
	TmpDir        string
	MaxRecordings int
	RecordTimeout time.Duration

	recMu        sync.Mutex
	startingRecs int
	recordings   map[string]*activeRecording
}

type activeRecording struct {
	id       string
	backend  string
	filePath string
	workDir  string
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	done     chan error
}

// NewVoiceService constructs a VoiceService backed by curiaHome/desktop-voice.json.
func NewVoiceService(curiaHome string) *VoiceService {
	homeDir, _ := os.UserHomeDir()
	return &VoiceService{
		Store:      NewVoiceConfigStore("", curiaHome),
		HTTPClient: &http.Client{Timeout: VoiceTranscribeTimeout},
		LookPath:   exec.LookPath,
		HomeDir:    homeDir,
		TmpDir:     os.TempDir(),
		recordings: map[string]*activeRecording{},
	}
}

func (v *VoiceService) lookPath(bin string) string {
	lp := v.LookPath
	if lp == nil {
		lp = exec.LookPath
	}
	p, err := lp(bin)
	if err != nil {
		return ""
	}
	return p
}

// DetectAudioRecorders lists available native audio capture binaries (pw-record, arecord, ffmpeg).
func (v *VoiceService) DetectAudioRecorders() []AudioRecorderInfo {
	candidates := []string{"pw-record", "arecord", "ffmpeg"}
	out := make([]AudioRecorderInfo, 0, len(candidates))
	for _, bin := range candidates {
		if p := v.lookPath(bin); p != "" {
			out = append(out, AudioRecorderInfo{ID: bin, Path: p})
		}
	}
	return out
}

// DetectLocalBackends detects configured and installed local STT backends and audio recorders.
func (v *VoiceService) DetectLocalBackends() LocalVoiceDetection {
	cfg := v.Store.LoadRaw()
	backends := make([]VoiceBackendInfo, 0, 5)

	if ep := sanitizeHTTPURL(cfg.LocalEndpoint, ""); ep != "" {
		backends = append(backends, VoiceBackendInfo{
			ID:    "local_endpoint",
			Label: fmt.Sprintf("Local HTTP (%s)", ep),
			Path:  ep,
		})
	}
	if cmd := strings.TrimSpace(cfg.LocalCommand); cmd != "" {
		if argv := SplitCommandTemplate(cmd); len(argv) > 0 {
			backends = append(backends, VoiceBackendInfo{
				ID:    "custom_command",
				Label: fmt.Sprintf("Custom CLI (%s)", argv[0]),
				Path:  argv[0],
			})
		}
	}
	if p := v.lookPath("whisper-cli"); p != "" {
		backends = append(backends, VoiceBackendInfo{
			ID:    "whisper-cli",
			Label: "whisper-cli (whisper.cpp)",
			Path:  p,
		})
	}
	if p := v.lookPath("whisper"); p != "" {
		backends = append(backends, VoiceBackendInfo{
			ID:    "whisper",
			Label: "whisper (local CLI)",
			Path:  p,
		})
	}

	hint := ""
	if len(backends) == 0 {
		hint = "No local speech-to-text tool detected. Start a local OpenAI-compatible server (e.g. http://127.0.0.1:8000/v1/audio/transcriptions) or install whisper-cli."
	}
	return LocalVoiceDetection{
		Available: len(backends) > 0,
		Backends:  backends,
		Recorders: v.DetectAudioRecorders(),
		Hint:      hint,
	}
}

// Transcribe transcribes base64-encoded audio using the configured voice engine.
func (v *VoiceService) Transcribe(ctx context.Context, req VoiceTranscribeRequest) VoiceTranscribeResult {
	cfg := v.Store.LoadRaw()
	mode := normalizeVoiceMode(req.Mode)
	if strings.TrimSpace(req.Mode) == "" {
		mode = normalizeVoiceMode(cfg.Mode)
	}
	language := sanitizeVoiceLanguage(req.Language, sanitizeVoiceLanguage(cfg.Language, "auto"))
	safeLocalModel := sanitizeLocalModel(cfg.LocalModel, DefaultVoiceLocalModel)

	b64 := strings.TrimSpace(req.AudioBase64)
	if b64 == "" {
		return VoiceTranscribeResult{OK: false, Error: "Empty audio recording."}
	}
	maxB64 := ((MaxVoiceAudioBytes * 4) / 3) + 64
	if len(b64) > maxB64 {
		return VoiceTranscribeResult{OK: false, Error: "Audio recording exceeds the 25 MB limit."}
	}
	audioBytes, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return VoiceTranscribeResult{OK: false, Error: "Invalid base64 audio payload."}
	}
	if len(audioBytes) == 0 {
		return VoiceTranscribeResult{OK: false, Error: "Empty audio recording."}
	}
	if len(audioBytes) > MaxVoiceAudioBytes {
		return VoiceTranscribeResult{OK: false, Error: "Audio recording exceeds the 25 MB limit."}
	}
	mimeType := strings.TrimSpace(req.MimeType)
	if mimeType == "" {
		mimeType = "audio/webm"
	}

	return v.transcribeBytes(ctx, cfg, mode, language, safeLocalModel, audioBytes, mimeType)
}

func (v *VoiceService) transcribeBytes(
	ctx context.Context,
	cfg StoredVoiceConfig,
	mode, language, safeLocalModel string,
	audioBytes []byte,
	mimeType string,
) VoiceTranscribeResult {
	if mode == "api" {
		endpoint := sanitizeHTTPURL(cfg.APIEndpoint, "")
		if endpoint == "" {
			return VoiceTranscribeResult{OK: false, Error: "Invalid Cloud API transcription endpoint URL."}
		}
		apiKey := strings.TrimSpace(cfg.APIKey)
		if apiKey == "" && !isLoopbackURL(endpoint) {
			return VoiceTranscribeResult{
				OK:    false,
				Error: "Cloud API Key is not configured.",
				Hint:  "Open Settings → Voice Dictation and enter your API Key.",
			}
		}
		model := cfg.APIModel
		if model == "" {
			model = DefaultVoiceAPIModel
		}
		text, err := v.postOpenAICompatible(ctx, endpoint, apiKey, model, language, audioBytes, mimeType)
		if err != nil {
			msg := err.Error()
			if apiKey != "" {
				msg = strings.ReplaceAll(msg, apiKey, "[REDACTED]")
			}
			return VoiceTranscribeResult{OK: false, Error: "Cloud transcription failed: " + msg, Engine: "api"}
		}
		return VoiceTranscribeResult{OK: true, Text: text, Engine: "api"}
	}

	if mode == "cli" {
		return VoiceTranscribeResult{
			OK:     false,
			Error:  "CLI /voice mode runs directly inside the local terminal session instead of audio upload.",
			Engine: "cli",
		}
	}

	// mode == "local"
	// 1. User-configured local OpenAI-compatible HTTP endpoint
	if ep := sanitizeHTTPURL(cfg.LocalEndpoint, ""); ep != "" {
		text, err := v.postOpenAICompatible(ctx, ep, "", safeLocalModel, language, audioBytes, mimeType)
		if err != nil {
			return VoiceTranscribeResult{
				OK:     false,
				Error:  "Local transcription server failed: " + err.Error(),
				Engine: "local_endpoint",
			}
		}
		return VoiceTranscribeResult{OK: true, Text: text, Engine: "local_endpoint"}
	}

	// Write audio to a private temp directory (0700) / file (0600).
	tmpBase := v.TmpDir
	if tmpBase == "" {
		tmpBase = os.TempDir()
	}
	workDir, err := os.MkdirTemp(tmpBase, "curia-voice-")
	if err != nil {
		return VoiceTranscribeResult{OK: false, Error: "Failed to allocate temp dir: " + err.Error(), Engine: "local"}
	}
	defer os.RemoveAll(workDir)
	_ = os.Chmod(workDir, 0o700)

	ext := extensionForMime(mimeType)
	audioFile := filepath.Join(workDir, "input"+ext)
	if err := os.WriteFile(audioFile, audioBytes, 0o600); err != nil {
		return VoiceTranscribeResult{OK: false, Error: "Failed to write temp audio: " + err.Error(), Engine: "local"}
	}
	_ = os.Chmod(audioFile, 0o600)

	tCtx, cancel := context.WithTimeout(ctx, VoiceTranscribeTimeout)
	defer cancel()

	// 2. Custom local command template
	if cmdTpl := strings.TrimSpace(cfg.LocalCommand); cmdTpl != "" {
		if strings.ContainsRune(cmdTpl, '\x00') {
			return VoiceTranscribeResult{OK: false, Error: "Custom local transcription command contains invalid null bytes."}
		}
		rawTokens := SplitCommandTemplate(cmdTpl)
		if len(rawTokens) == 0 {
			return VoiceTranscribeResult{OK: false, Error: "Custom local transcription command is empty."}
		}
		hasFile := false
		resolved := make([]string, len(rawTokens))
		langArg := language
		if langArg == "auto" {
			langArg = ""
		}
		for i, tok := range rawTokens {
			if strings.Contains(tok, "{file}") {
				hasFile = true
			}
			tok = strings.ReplaceAll(tok, "{file}", audioFile)
			tok = strings.ReplaceAll(tok, "{model}", safeLocalModel)
			tok = strings.ReplaceAll(tok, "{language}", langArg)
			resolved[i] = tok
		}
		if !hasFile {
			resolved = append(resolved, audioFile)
		}
		cmd := exec.CommandContext(tCtx, resolved[0], resolved[1:]...)
		out, err := cmd.Output()
		if err != nil {
			return VoiceTranscribeResult{OK: false, Error: "Local transcription failed: " + formatExecErr(err), Engine: "custom_command"}
		}
		return VoiceTranscribeResult{OK: true, Text: strings.TrimSpace(string(out)), Engine: "custom_command"}
	}

	homeDir := v.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	// 3. Auto-detected whisper-cli with locally cached ggml weights
	if whisperCli := v.lookPath("whisper-cli"); whisperCli != "" {
		if ggmlModel := findCachedGgmlModel(safeLocalModel, homeDir); ggmlModel != "" {
			inputPath := audioFile
			if ext != ".wav" {
				if ffmpeg := v.lookPath("ffmpeg"); ffmpeg != "" {
					wavPath := filepath.Join(workDir, "input.wav")
					conv := exec.CommandContext(tCtx, ffmpeg, "-y", "-i", audioFile, "-ar", "16000", "-ac", "1", wavPath)
					if conv.Run() == nil {
						inputPath = wavPath
					}
				}
			}
			args := []string{"-m", ggmlModel, "-f", inputPath, "--no-timestamps"}
			if language != "" && language != "auto" {
				args = append(args, "-l", language)
			}
			out, err := exec.CommandContext(tCtx, whisperCli, args...).Output()
			if err != nil {
				return VoiceTranscribeResult{OK: false, Error: "Local transcription failed: " + formatExecErr(err), Engine: "whisper-cli"}
			}
			return VoiceTranscribeResult{OK: true, Text: strings.TrimSpace(string(out)), Engine: "whisper-cli"}
		}
	}

	// 4. Auto-detected whisper CLI with locally cached .pt weights
	if whisperBin := v.lookPath("whisper"); whisperBin != "" && hasCachedOpenAIWhisperModel(safeLocalModel, homeDir) {
		args := []string{audioFile, "--model", safeLocalModel, "--output_format", "txt", "--output_dir", workDir}
		if language != "" && language != "auto" {
			args = append(args, "--language", language)
		}
		if err := exec.CommandContext(tCtx, whisperBin, args...).Run(); err != nil {
			return VoiceTranscribeResult{OK: false, Error: "Local transcription failed: " + formatExecErr(err), Engine: "whisper"}
		}
		txtBytes, _ := os.ReadFile(filepath.Join(workDir, "input.txt"))
		return VoiceTranscribeResult{OK: true, Text: strings.TrimSpace(string(txtBytes)), Engine: "whisper"}
	}

	return VoiceTranscribeResult{
		OK:     false,
		Error:  fmt.Sprintf(`No ready local speech model found for "%s".`, safeLocalModel),
		Hint:   "Install whisper-cli with a local model, point Local Endpoint to a local Whisper server (e.g. http://127.0.0.1:8000/v1/audio/transcriptions), or switch to Cloud API Key / CLI /voice mode in Settings.",
		Engine: "local",
	}
}

func (v *VoiceService) postOpenAICompatible(
	ctx context.Context,
	endpoint, apiKey, model, language string,
	audioBytes []byte,
	mimeType string,
) (string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	ext := extensionForMime(mimeType)
	part, err := writer.CreateFormFile("file", "recording"+ext)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(audioBytes); err != nil {
		return "", err
	}
	if err := writer.WriteField("model", model); err != nil {
		return "", err
	}
	if language != "" && language != "auto" {
		if err := writer.WriteField("language", language); err != nil {
			return "", err
		}
	}
	if err := writer.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	client := v.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: VoiceTranscribeTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return "", err
	}
	respStr := string(rawResp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(respStr)
		if len(snippet) > 240 {
			snippet = snippet[:240]
		}
		if snippet != "" {
			return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
		}
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(rawResp, &parsed) == nil && parsed.Text != nil {
		return strings.TrimSpace(*parsed.Text), nil
	}
	return strings.TrimSpace(respStr), nil
}

func findCachedGgmlModel(modelName, homeDir string) string {
	clean := strings.TrimSpace(modelName)
	if clean != "" {
		if st, err := os.Stat(clean); err == nil && !st.IsDir() {
			return clean
		}
	}
	dirs := []string{
		filepath.Join(homeDir, ".cache", "whisper"),
		filepath.Join(homeDir, ".local", "share", "whisper"),
		filepath.Join(homeDir, ".cache", "whisper.cpp"),
		"/usr/share/whisper",
	}
	needle := strings.ToLower(clean)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() {
				names = append(names, e.Name())
			}
		}
		for _, f := range names {
			if strings.ToLower(f) == "ggml-"+needle+".bin" {
				return filepath.Join(dir, f)
			}
		}
		for _, f := range names {
			low := strings.ToLower(f)
			if strings.HasSuffix(low, ".bin") && strings.Contains(low, needle) {
				return filepath.Join(dir, f)
			}
		}
		for _, f := range names {
			low := strings.ToLower(f)
			if strings.HasPrefix(low, "ggml-") && strings.HasSuffix(low, ".bin") {
				return filepath.Join(dir, f)
			}
		}
	}
	return ""
}

func hasCachedOpenAIWhisperModel(modelName, homeDir string) bool {
	entries, err := os.ReadDir(filepath.Join(homeDir, ".cache", "whisper"))
	if err != nil {
		return false
	}
	needle := strings.ToLower(strings.TrimSpace(modelName))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		low := strings.ToLower(e.Name())
		if strings.HasSuffix(low, ".pt") && (low == needle+".pt" || strings.Contains(low, needle)) {
			return true
		}
	}
	return false
}

func formatExecErr(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
		return strings.TrimSpace(string(exitErr.Stderr))
	}
	return err.Error()
}

// ---------- Native Host Audio Capture (pw-record / arecord / ffmpeg) ----------

// StartRecording starts a host-native 16kHz mono WAV recording using pw-record, arecord, or ffmpeg.
// This bypasses WebKitGTK MediaRecorder limitations on Linux/Wayland.
func (v *VoiceService) StartRecording(preferredBackend string) (recordingID, backend string, err error) {
	recorders := v.DetectAudioRecorders()
	if len(recorders) == 0 {
		return "", "", errors.New("no native audio recorder found (install pw-record, arecord, or ffmpeg)")
	}
	chosen := recorders[0]
	if pref := strings.TrimSpace(preferredBackend); pref != "" {
		for _, r := range recorders {
			if r.ID == pref {
				chosen = r
				break
			}
		}
	}

	maxRecs := v.MaxRecordings
	if maxRecs <= 0 {
		maxRecs = MaxConcurrentRecordings
	}
	v.recMu.Lock()
	if len(v.recordings)+v.startingRecs >= maxRecs {
		v.recMu.Unlock()
		return "", "", fmt.Errorf("maximum concurrent recordings (%d) reached", maxRecs)
	}
	v.startingRecs++
	v.recMu.Unlock()

	releaseSlot := true
	defer func() {
		if releaseSlot {
			v.recMu.Lock()
			v.startingRecs--
			v.recMu.Unlock()
		}
	}()

	tmpBase := v.TmpDir
	if tmpBase == "" {
		tmpBase = os.TempDir()
	}
	workDir, err := os.MkdirTemp(tmpBase, "curia-rec-")
	if err != nil {
		return "", "", err
	}
	_ = os.Chmod(workDir, 0o700)
	outFile := filepath.Join(workDir, "recording.wav")

	timeout := v.RecordTimeout
	if timeout <= 0 {
		timeout = MaxNativeRecordDuration
	}
	recCtx, cancel := context.WithTimeout(context.Background(), timeout)
	cmd := buildRecorderCommand(recCtx, chosen.ID, chosen.Path, outFile)
	if err := cmd.Start(); err != nil {
		cancel()
		_ = os.RemoveAll(workDir)
		return "", "", fmt.Errorf("start %s: %w", chosen.ID, err)
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	recID := "rec-" + hex.EncodeToString(rnd[:])

	rec := &activeRecording{
		id:       recID,
		backend:  chosen.ID,
		filePath: outFile,
		workDir:  workDir,
		cmd:      cmd,
		cancel:   cancel,
		done:     make(chan error, 1),
	}

	v.recMu.Lock()
	v.startingRecs--
	releaseSlot = false
	v.recordings[recID] = rec
	v.recMu.Unlock()

	go func() {
		waitErr := cmd.Wait()
		rec.done <- waitErr
		close(rec.done)

		// If the recording ended on its own (e.g. RecordTimeout elapsed or process crashed)
		// without StopRecording or Close claiming it, reclaim the map entry and temp dir.
		v.recMu.Lock()
		if cur, exists := v.recordings[recID]; exists && cur == rec {
			delete(v.recordings, recID)
			v.recMu.Unlock()
			cancel()
			_ = os.RemoveAll(workDir)
			return
		}
		v.recMu.Unlock()
	}()

	return recID, chosen.ID, nil
}

func buildRecorderCommand(ctx context.Context, backend, binPath, outFile string) *exec.Cmd {
	switch backend {
	case "pw-record":
		return exec.CommandContext(ctx, binPath, "--format", "s16", "--rate", "16000", "--channels", "1", outFile)
	case "arecord":
		return exec.CommandContext(ctx, binPath, "-q", "-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "wav", outFile)
	default: // ffmpeg
		if runtime.GOOS == "darwin" {
			return exec.CommandContext(ctx, binPath, "-y", "-f", "avfoundation", "-i", ":0", "-ar", "16000", "-ac", "1", outFile)
		}
		return exec.CommandContext(ctx, binPath, "-y", "-f", "pulse", "-i", "default", "-ar", "16000", "-ac", "1", outFile)
	}
}

// StopRecording gracefully stops an active native recording and returns its WAV bytes.
func (v *VoiceService) StopRecording(recordingID string) ([]byte, string, error) {
	v.recMu.Lock()
	rec, ok := v.recordings[recordingID]
	if ok {
		delete(v.recordings, recordingID)
	}
	v.recMu.Unlock()
	if !ok {
		return nil, "", fmt.Errorf("recording %q not found", recordingID)
	}
	defer func() {
		rec.cancel()
		_ = os.RemoveAll(rec.workDir)
	}()

	if rec.cmd.Process != nil {
		_ = rec.cmd.Process.Signal(os.Interrupt)
	}
	select {
	case <-rec.done:
	case <-time.After(3 * time.Second):
		rec.cancel()
		<-rec.done
	}

	data, err := os.ReadFile(rec.filePath)
	if err != nil {
		return nil, "", fmt.Errorf("read recorded audio: %w", err)
	}
	if len(data) == 0 {
		return nil, "", errors.New("recorded audio is empty")
	}
	return data, "audio/wav", nil
}

// StopAndTranscribe stops an active native recording and immediately transcribes it.
func (v *VoiceService) StopAndTranscribe(ctx context.Context, recordingID, mode, language string) VoiceTranscribeResult {
	data, mimeType, err := v.StopRecording(recordingID)
	if err != nil {
		return VoiceTranscribeResult{OK: false, Error: err.Error()}
	}
	cfg := v.Store.LoadRaw()
	effMode := normalizeVoiceMode(mode)
	if strings.TrimSpace(mode) == "" {
		effMode = normalizeVoiceMode(cfg.Mode)
	}
	effLang := sanitizeVoiceLanguage(language, sanitizeVoiceLanguage(cfg.Language, "auto"))
	safeModel := sanitizeLocalModel(cfg.LocalModel, DefaultVoiceLocalModel)
	return v.transcribeBytes(ctx, cfg, effMode, effLang, safeModel, data, mimeType)
}

// Close cancels and cleans up any active native recordings.
func (v *VoiceService) Close() {
	v.recMu.Lock()
	all := make([]*activeRecording, 0, len(v.recordings))
	for id, rec := range v.recordings {
		delete(v.recordings, id)
		all = append(all, rec)
	}
	v.recMu.Unlock()

	for _, rec := range all {
		if rec.cmd != nil && rec.cmd.Process != nil {
			_ = rec.cmd.Process.Signal(os.Interrupt)
		}
		rec.cancel()
		select {
		case <-rec.done:
		case <-time.After(1 * time.Second):
		}
		_ = os.RemoveAll(rec.workDir)
	}
}
