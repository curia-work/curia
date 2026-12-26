package workbench

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/util"
)

const (
	maxJSONBodyBytes  = 1 * 1024 * 1024  // 1 MB for standard API payloads
	maxVoiceBodyBytes = 36 * 1024 * 1024 // accommodates 25 MB base64-encoded audio
)

// ServiceOptions configures the Workbench HTTP service.
type ServiceOptions struct {
	CuriaHome        string
	StorageDir       string
	DaemonURL        string
	DistDir          string
	Version          string
	AuthToken        string
	AllowedHosts     []string
	StrictSameOrigin bool
	TunnelOptions    SSHTunnelManagerOptions
	OpenExternalFn   func(rawURL string) error
	VoiceService     *VoiceService
	UIOptions        UIHandlerOptions
}

// Service bundles all Go-side Workbench capabilities (ServerStore, SSHTunnelManager,
// VoiceService, external URL opener, and UI static handler) so both `curia ui` and
// Phase 2B Go Daemon can mount it in a single line.
type Service struct {
	Servers          *ServerStore
	Tunnels          *SSHTunnelManager
	Voice            *VoiceService
	Version          string
	DaemonURL        string
	AuthToken        string
	AllowedHosts     []string
	StrictSameOrigin bool
	OpenExternalFn   func(rawURL string) error
	UIHandler        http.Handler
}

// NewService creates a ready-to-mount Workbench Service.
func NewService(opts ServiceOptions) *Service {
	curiaHome := opts.CuriaHome
	if curiaHome == "" {
		curiaHome = config.DefaultHome()
	}
	servers := NewServerStore(opts.StorageDir, curiaHome)
	if opts.DaemonURL != "" {
		servers.SetDaemonURLOverride(opts.DaemonURL)
	}
	tunnels := NewSSHTunnelManager(opts.TunnelOptions)
	voice := opts.VoiceService
	if voice == nil {
		voice = NewVoiceService(curiaHome)
	}
	allowedHosts := util.NormalizeAllowedHosts(opts.AllowedHosts)
	uiOpts := opts.UIOptions
	if uiOpts.DistDir == "" && opts.DistDir != "" {
		uiOpts.DistDir = opts.DistDir
	}
	if len(uiOpts.AllowedHosts) == 0 && len(allowedHosts) > 0 {
		uiOpts.AllowedHosts = append([]string(nil), allowedHosts...)
	}
	openFn := opts.OpenExternalFn
	if openFn == nil {
		openFn = defaultOpenExternal
	}
	ver := opts.Version
	if ver == "" {
		ver = "0.1.0-phase3a"
	}
	return &Service{
		Servers:          servers,
		Tunnels:          tunnels,
		Voice:            voice,
		Version:          ver,
		DaemonURL:        strings.TrimRight(strings.TrimSpace(opts.DaemonURL), "/"),
		AuthToken:        strings.TrimSpace(opts.AuthToken),
		AllowedHosts:     allowedHosts,
		StrictSameOrigin: opts.StrictSameOrigin,
		OpenExternalFn:   openFn,
		UIHandler:        NewUIHandler(uiOpts),
	}
}

// Close releases all active SSH tunnels, native audio recordings, and any open UI root handle.
func (s *Service) Close() {
	if s.Tunnels != nil {
		s.Tunnels.DisconnectAll()
	}
	if s.Voice != nil {
		s.Voice.Close()
	}
	if c, ok := s.UIHandler.(io.Closer); ok {
		_ = c.Close()
	}
}

// Handler returns the `/api/v1/workbench/*` HTTP API handler suitable for one-line mounting
// into any Go HTTP mux (e.g., Phase 2B Go Daemon).
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(s.serveAPI)
}

// FullHandler returns an http.Handler serving both `/api/v1/workbench/*` and the embedded/external
// Workbench SPA UI (used directly by `curia ui`).
func (s *Service) FullHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/v1/workbench/", s.Handler())
	mux.Handle("/", s.UIHandler)
	return mux
}

// IsLoopbackHost reports whether rawHost (hostname, IP, or host:port) refers to a loopback host
// (127.0.0.1, localhost, or ::1).
func IsLoopbackHost(rawHost string) bool {
	return util.IsLoopbackHost(rawHost)
}

func normalizeAllowedHosts(hosts []string) []string {
	return util.NormalizeAllowedHosts(hosts)
}

// IsAllowedHost enforces strict Host header validation to prevent DNS Rebinding attacks.
// By default only loopback hosts (127.0.0.1, localhost, [::1]) are permitted; any explicitly
// configured extraAllowed hosts are also matched case-insensitively.
func IsAllowedHost(rawHost string, extraAllowed []string) bool {
	return util.IsAllowedHost(rawHost, extraAllowed)
}

// IsAllowedLoopbackOrigin enforces strict loopback HTTP origin validation.
func IsAllowedLoopbackOrigin(origin string) bool {
	return util.IsAllowedLoopbackOrigin(origin)
}

func (s *Service) isAllowedOriginForRequest(origin, reqHost string) bool {
	if util.IsAllowedTauriOrigin(origin) {
		return true
	}
	if s.StrictSameOrigin {
		return util.IsStrictSameOrigin(origin, reqHost, s.AllowedHosts)
	}
	return util.IsAllowedOrigin(origin, s.AllowedHosts)
}

func isWriteHTTPMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func hasValidWriteCSRFProof(r *http.Request) bool {
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		if mediaType, _, err := mime.ParseMediaType(ct); err == nil && strings.EqualFold(mediaType, "application/json") {
			return true
		}
	}
	if strings.TrimSpace(r.Header.Get("X-Curia-CSRF")) != "" {
		return true
	}
	if strings.TrimSpace(r.Header.Get("X-Requested-With")) != "" {
		return true
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") && strings.TrimSpace(auth[len("Bearer "):]) != "" {
		return true
	}
	return false
}

// IsSafeExternalHTTPURL mirrors desktop/src/utils/url.ts isSafeExternalHttpUrl.
func IsSafeExternalHTTPURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != ""
}

func defaultOpenExternal(rawURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func (s *Service) serveAPI(w http.ResponseWriter, r *http.Request) {
	if !IsAllowedHost(r.Host, s.AllowedHosts) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden host"})
		return
	}

	origin := r.Header.Get("Origin")
	if origin != "" {
		if !s.isAllowedOriginForRequest(origin, r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden origin"})
			return
		}
		util.SetCORSHeaders(w, origin, "GET, POST, PUT, PATCH, DELETE, OPTIONS", "Authorization, Content-Type, X-Curia-CSRF, X-Requested-With")
	}

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if s.AuthToken != "" {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		provided := strings.TrimSpace(auth[len("Bearer "):])
		if !util.VerifyTokenConstantTime(provided, s.AuthToken) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
	}

	if isWriteHTTPMethod(r.Method) {
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
			// Tauri WebViews use canonical tauri://localhost or http(s)://tauri.localhost
			// origins, which browsers mark Sec-Fetch-Site: cross-site when talking to
			// 127.0.0.1. Exempt only when AuthToken is configured (and Bearer auth above
			// already succeeded) AND the Origin is an allowed canonical Tauri origin.
			if !(s.AuthToken != "" && util.IsAllowedTauriOrigin(origin)) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden cross-site request"})
				return
			}
		}
		if !hasValidWriteCSRFProof(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden: write requests require application/json content-type or custom header"})
			return
		}
	}

	const prefix = "/api/v1/workbench"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, prefix)
	sub = strings.TrimRight(sub, "/")

	switch {
	case sub == "/info" || sub == "/health":
		s.handleInfo(w, r)
	case sub == "/servers":
		s.handleServers(w, r)
	case sub == "/servers/active":
		s.handleActiveServer(w, r)
	case sub == "/servers/local":
		s.handleDetectLocal(w, r)
	case sub == "/servers/connect":
		s.handleConnectServer(w, r)
	case sub == "/servers/disconnect":
		s.handleDisconnectServer(w, r)
	case strings.HasPrefix(sub, "/servers/"):
		s.handleServerByID(w, r, strings.TrimPrefix(sub, "/servers/"))
	case sub == "/tunnels":
		s.handleTunnels(w, r)
	case strings.HasPrefix(sub, "/tunnels/"):
		s.handleTunnelByID(w, r, strings.TrimPrefix(sub, "/tunnels/"))
	case sub == "/ssh-hosts":
		s.handleSSHHosts(w, r)
	case sub == "/voice/settings":
		s.handleVoiceSettings(w, r)
	case sub == "/voice/detect":
		s.handleVoiceDetect(w, r)
	case sub == "/voice/transcribe":
		s.handleVoiceTranscribe(w, r)
	case sub == "/voice/record/start":
		s.handleVoiceRecordStart(w, r)
	case sub == "/voice/record/stop":
		s.handleVoiceRecordStop(w, r)
	case sub == "/open-external":
		s.handleOpenExternal(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown workbench endpoint"})
	}
}

func (s *Service) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	local := s.Servers.DetectLocal()
	recorders := s.Voice.DetectAudioRecorders()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"mode":        "workbench-go",
		"platform":    runtime.GOOS,
		"version":     s.Version,
		"daemonUrl":   local.URL,
		"daemonFound": local.Found,
		"capabilities": map[string]any{
			"servers":        true,
			"tunnels":        true,
			"sshHosts":       true,
			"voice":          true,
			"nativeRecorder": len(recorders) > 0,
			"openExternal":   true,
		},
	})
}

func (s *Service) handleServers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		profiles := s.Servers.List()
		activeID := s.Servers.GetActiveServerID()
		var activeVal any
		if activeID != "" {
			activeVal = activeID
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"profiles":       profiles,
			"activeServerId": activeVal,
		})
	case http.MethodPost, http.MethodPut:
		var profile ServerProfile
		if err := decodeJSONBody(w, r, &profile, maxJSONBodyBytes); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		profiles, err := s.Servers.Save(profile)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles})
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *Service) handleServerByID(w http.ResponseWriter, r *http.Request, rawID string) {
	id := strings.TrimSpace(rawID)
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid server id"})
		return
	}
	switch r.Method {
	case http.MethodDelete:
		s.Tunnels.Disconnect(id)
		profiles, err := s.Servers.Remove(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles})
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *Service) handleActiveServer(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		activeID := s.Servers.GetActiveServerID()
		var activeVal any
		if activeID != "" {
			activeVal = activeID
		}
		writeJSON(w, http.StatusOK, map[string]any{"activeServerId": activeVal})
	case http.MethodPut, http.MethodPost:
		var body struct {
			ServerID       string `json:"serverId"`
			ActiveServerID string `json:"activeServerId"`
		}
		if err := decodeJSONBody(w, r, &body, maxJSONBodyBytes); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		id := strings.TrimSpace(body.ServerID)
		if id == "" {
			id = strings.TrimSpace(body.ActiveServerID)
		}
		if err := s.Servers.SetActiveServerID(id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		activeID := s.Servers.GetActiveServerID()
		var activeVal any
		if activeID != "" {
			activeVal = activeID
		}
		writeJSON(w, http.StatusOK, map[string]any{"activeServerId": activeVal})
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *Service) handleDetectLocal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	writeJSON(w, http.StatusOK, s.Servers.DetectLocal())
}

func (s *Service) handleConnectServer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var profile ServerProfile
	if err := decodeJSONBody(w, r, &profile, maxJSONBodyBytes); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	switch profile.Kind {
	case "ssh":
		res, err := s.Tunnels.Connect(r.Context(), profile)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ServerConnectionResult{
				ServerID:  profile.ID,
				Connected: false,
				Error:     err.Error(),
			})
			return
		}
		_ = s.Servers.SetActiveServerID(profile.ID)
		writeJSON(w, http.StatusOK, res)
	case "local":
		local := s.Servers.DetectLocal()
		targetURL := strings.TrimRight(profile.URL, "/")
		if local.Found && local.URL != "" {
			targetURL = local.URL
		}
		if targetURL == "" {
			targetURL = local.URL
		}
		token := local.Token
		if token == "" {
			token = profile.Token
		}
		_ = s.Servers.SetActiveServerID(profile.ID)
		writeJSON(w, http.StatusOK, ServerConnectionResult{
			ServerID:   profile.ID,
			Connected:  true,
			LocalURL:   targetURL,
			WSBaseURL:  httpToWSURL(targetURL),
			Token:      token,
			RemotePort: local.Port,
		})
	case "direct_url":
		cleanURL := strings.TrimRight(strings.TrimSpace(profile.URL), "/")
		if !IsSafeExternalHTTPURL(cleanURL) {
			writeJSON(w, http.StatusBadRequest, ServerConnectionResult{
				ServerID:  profile.ID,
				Connected: false,
				Error:     "invalid direct_url server URL",
			})
			return
		}
		_ = s.Servers.SetActiveServerID(profile.ID)
		writeJSON(w, http.StatusOK, ServerConnectionResult{
			ServerID:  profile.ID,
			Connected: true,
			LocalURL:  cleanURL,
			WSBaseURL: httpToWSURL(cleanURL),
			Token:     profile.Token,
		})
	default:
		writeJSON(w, http.StatusBadRequest, ServerConnectionResult{
			ServerID:  profile.ID,
			Connected: false,
			Error:     "unsupported server connection configuration",
		})
	}
}

func (s *Service) handleDisconnectServer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var body struct {
		ServerID string `json:"serverId"`
	}
	// Body is optional (empty disconnects all).
	if r.ContentLength != 0 {
		if err := decodeJSONBody(w, r, &body, maxJSONBodyBytes); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	s.Tunnels.Disconnect(body.ServerID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleTunnels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"tunnels": s.Tunnels.ListTunnels()})
	case http.MethodPost:
		var profile ServerProfile
		if err := decodeJSONBody(w, r, &profile, maxJSONBodyBytes); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if profile.Kind == "" {
			profile.Kind = "ssh"
		}
		res, err := s.Tunnels.Connect(r.Context(), profile)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ServerConnectionResult{
				ServerID:  profile.ID,
				Connected: false,
				Error:     err.Error(),
			})
			return
		}
		writeJSON(w, http.StatusOK, res)
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *Service) handleTunnelByID(w http.ResponseWriter, r *http.Request, rest string) {
	if strings.HasSuffix(rest, "/probe") {
		id := strings.TrimSpace(strings.TrimSuffix(rest, "/probe"))
		if id == "" || strings.Contains(id, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid tunnel id"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		status := s.Tunnels.Probe(r.Context(), id)
		code := http.StatusOK
		if !status.Alive {
			code = http.StatusNotFound
		}
		writeJSON(w, code, status)
		return
	}

	id := strings.TrimSpace(rest)
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid tunnel id"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		status := s.Tunnels.Probe(r.Context(), id)
		code := http.StatusOK
		if !status.Alive {
			code = http.StatusNotFound
		}
		writeJSON(w, code, status)
	case http.MethodDelete:
		disconnected := s.Tunnels.Disconnect(id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "disconnected": disconnected})
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *Service) handleSSHHosts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	hosts := s.Tunnels.ListImportedSSHHosts()
	writeJSON(w, http.StatusOK, map[string]any{"hosts": hosts})
}

func (s *Service) handleVoiceSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.Voice.Store.GetPublic())
	case http.MethodPut, http.MethodPost:
		var update VoiceSettingsUpdate
		if err := decodeJSONBody(w, r, &update, maxJSONBodyBytes); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		pub, err := s.Voice.Store.Save(update)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, pub)
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *Service) handleVoiceDetect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	writeJSON(w, http.StatusOK, s.Voice.DetectLocalBackends())
}

func (s *Service) handleVoiceTranscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var req VoiceTranscribeRequest
	if err := decodeJSONBody(w, r, &req, maxVoiceBodyBytes); err != nil {
		writeJSON(w, http.StatusBadRequest, VoiceTranscribeResult{OK: false, Error: err.Error()})
		return
	}
	res := s.Voice.Transcribe(r.Context(), req)
	writeJSON(w, http.StatusOK, res)
}

func (s *Service) handleVoiceRecordStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var body struct {
		Backend string `json:"backend"`
	}
	if r.ContentLength != 0 {
		_ = decodeJSONBody(w, r, &body, maxJSONBodyBytes)
	}
	recID, backend, err := s.Voice.StartRecording(body.Backend)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"recordingId": recID,
		"backend":     backend,
	})
}

func (s *Service) handleVoiceRecordStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var body struct {
		RecordingID string `json:"recordingId"`
		Mode        string `json:"mode"`
		Language    string `json:"language"`
	}
	if err := decodeJSONBody(w, r, &body, maxJSONBodyBytes); err != nil {
		writeJSON(w, http.StatusBadRequest, VoiceTranscribeResult{OK: false, Error: err.Error()})
		return
	}
	res := s.Voice.StopAndTranscribe(r.Context(), body.RecordingID, body.Mode, body.Language)
	writeJSON(w, http.StatusOK, res)
}

func (s *Service) handleOpenExternal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var body struct {
		URL string `json:"url"`
	}
	if err := decodeJSONBody(w, r, &body, maxJSONBodyBytes); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if !IsSafeExternalHTTPURL(body.URL) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "only http/https URLs are allowed"})
		return
	}
	if err := s.OpenExternalFn(strings.TrimSpace(body.URL)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func httpToWSURL(raw string) string {
	return util.HTTPToWSURL(raw)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	util.WriteJSON(w, status, payload)
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
}
