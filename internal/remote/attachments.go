package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	// MaxRemoteAttachmentBytes enforces the 25 MiB per-attachment ceiling across all upload paths.
	MaxRemoteAttachmentBytes = 25 * 1024 * 1024
	// RemoteAttachmentsDirName is the subdirectory under ~/.curia-remote storing synced attachments.
	RemoteAttachmentsDirName = "attachments"
	maxCleanAttachmentName   = 80
)

var (
	attachmentImageMIMEToExts = map[string][]string{
		"image/png":  {".png"},
		"image/jpeg": {".jpg", ".jpeg"},
		"image/webp": {".webp"},
		"image/gif":  {".gif"},
		"image/bmp":  {".bmp"},
	}

	attachmentExtraMIMEToExts = map[string][]string{
		"application/pdf":    {".pdf"},
		"text/plain":         {".txt", ".log", ".diff", ".patch"},
		"text/markdown":      {".md", ".markdown"},
		"application/json":   {".json", ".jsonl"},
		"text/csv":           {".csv"},
		"text/yaml":          {".yaml", ".yml"},
		"application/x-yaml": {".yaml", ".yml"},
		"application/xml":    {".xml"},
		"text/xml":           {".xml"},
	}

	attachmentImageExtToMIME = func() map[string]string {
		m := map[string]string{}
		for mt, exts := range attachmentImageMIMEToExts {
			for _, e := range exts {
				m[e] = mt
			}
		}
		return m
	}()

	attachmentAllExtToMIME = func() map[string]string {
		m := map[string]string{}
		for mt, exts := range attachmentImageMIMEToExts {
			for _, e := range exts {
				if _, ok := m[e]; !ok {
					m[e] = mt
				}
			}
		}
		for mt, exts := range attachmentExtraMIMEToExts {
			for _, e := range exts {
				if _, ok := m[e]; !ok {
					m[e] = mt
				}
			}
		}
		return m
	}()

	attachmentExecutableMagics = [][]byte{
		{0x7f, 'E', 'L', 'F'},
		{'M', 'Z'},
		{0xfe, 0xed, 0xfa, 0xce},
		{0xfe, 0xed, 0xfa, 0xcf},
		{0xcf, 0xfa, 0xed, 0xfe},
		{0xce, 0xfa, 0xed, 0xfe},
		{0xca, 0xfe, 0xba, 0xbe},
	}

	safeAttachmentCharRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	safeAttachmentExtRe  = regexp.MustCompile(`^\.[a-z0-9]{1,10}$`)

	// Attachment section headers used by Desktop Composer, ReviewStore, and users.
	attachmentHeaderRe = regexp.MustCompile(`^\s*(?:附图[：:]|\[Attachments\]|\*\*Attachments\*\*[：:]?|\*\*附图\/附件\*\*[：:]?)\s*$`)
	attachmentBulletRe = regexp.MustCompile(`^(\s*[-*]\s+)(.*)$`)

	// Quick prefilter to avoid filesystem/regex work on plain text pastes.
	imageExtHintRe = regexp.MustCompile(`(?i)\.(?:png|jpe?g|webp|gif|bmp)\b`)

	// Remote attachment filename pattern: <12hex>-<name>
	RemoteAttachmentPathRe = regexp.MustCompile(`/\.curia-remote/attachments/\d{4}-\d{2}/([0-9a-f]{12})-[A-Za-z0-9._-]+$`)
)

// AttachmentSyncOptions configures validation and destination placement for remote attachment sync.
type AttachmentSyncOptions struct {
	// RemoteDir overrides the remote ~/.curia-remote root (default: <remoteHome>/.curia-remote).
	RemoteDir string
	// MaxBytes caps file size (default: MaxRemoteAttachmentBytes = 25 MiB).
	MaxBytes int64
	// AllowNonImage allows non-image attachments (e.g. .pdf, .txt, .md, .json) in addition to images.
	AllowNonImage bool
	// AllowedRoots, when non-empty, confines local file reads strictly within these directories
	// via os.OpenRoot (eliminating symlink escapes and out-of-root reads).
	AllowedRoots []string
	// Now overrides clock for deterministic YYYY-MM path tests.
	Now func() time.Time
}

// AttachmentSyncResult describes a synced attachment file on the remote host.
type AttachmentSyncResult struct {
	LocalPath        string `json:"local_path,omitempty"`
	RemotePath       string `json:"remote_path"`
	Filename         string `json:"filename"`
	MimeType         string `json:"mime_type"`
	SHA256           string `json:"sha256"`
	Size             int64  `json:"size"`
	Skipped          bool   `json:"skipped"`
	BytesTransferred int64  `json:"bytes_transferred"`
}

// SniffAttachmentMIME detects known binary attachment formats by magic header bytes.
func SniffAttachmentMIME(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	case bytes.HasPrefix(data, []byte("BM")):
		return "image/bmp"
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return "application/pdf"
	default:
		return ""
	}
}

// IsImageExtension reports whether ext (case-insensitive, with leading dot) is a supported image extension.
func IsImageExtension(ext string) bool {
	_, ok := attachmentImageExtToMIME[strings.ToLower(strings.TrimSpace(ext))]
	return ok
}

// IsAllowedAttachmentExtension reports whether ext is allowed for the given AllowNonImage policy.
func IsAllowedAttachmentExtension(ext string, allowNonImage bool) bool {
	e := strings.ToLower(strings.TrimSpace(ext))
	if allowNonImage {
		_, ok := attachmentAllExtToMIME[e]
		return ok
	}
	_, ok := attachmentImageExtToMIME[e]
	return ok
}

// DefaultExtForMIME returns the canonical file extension for a supported MIME type.
func DefaultExtForMIME(mimeType string) string {
	mt := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	if exts, ok := attachmentImageMIMEToExts[mt]; ok && len(exts) > 0 {
		return exts[0]
	}
	if exts, ok := attachmentExtraMIMEToExts[mt]; ok && len(exts) > 0 {
		return exts[0]
	}
	return ""
}

func isExecutableAttachment(data []byte) bool {
	for _, sig := range attachmentExecutableMagics {
		if bytes.HasPrefix(data, sig) {
			return true
		}
	}
	return false
}

// SanitizeAttachmentFilename produces a safe ASCII filename containing only [A-Za-z0-9._-].
func SanitizeAttachmentFilename(filename, fallbackExt string) string {
	raw := strings.TrimSpace(strings.ReplaceAll(filename, "\x00", ""))
	if raw != "" {
		raw = strings.ReplaceAll(raw, "\\", "/")
		raw = path.Base(raw)
	}
	base := strings.TrimLeft(strings.TrimSpace(raw), ".")
	if base == "" || base == "." || base == ".." {
		return "attachment" + fallbackExt
	}
	ext := strings.ToLower(path.Ext(base))
	stem := strings.TrimSuffix(base, path.Ext(base))
	cleanStem := strings.Trim(safeAttachmentCharRe.ReplaceAllString(stem, "_"), "._-")
	for strings.Contains(cleanStem, "__") {
		cleanStem = strings.ReplaceAll(cleanStem, "__", "_")
	}
	if cleanStem == "" {
		cleanStem = "attachment"
	}
	if !safeAttachmentExtRe.MatchString(ext) {
		ext = fallbackExt
	}
	maxStem := maxCleanAttachmentName - len(ext)
	if maxStem < 8 {
		maxStem = 8
	}
	if len(cleanStem) > maxStem {
		cleanStem = strings.TrimRight(cleanStem[:maxStem], "._-")
		if cleanStem == "" {
			cleanStem = "attachment"
		}
	}
	return cleanStem + ext
}

// ValidateAttachmentPayload validates raw attachment bytes, extension, and magic header.
// Returns the resolved MIME type and sanitized filename.
func ValidateAttachmentPayload(data []byte, filename, declaredMIME string, maxBytes int64, allowNonImage bool) (string, string, error) {
	if maxBytes <= 0 {
		maxBytes = MaxRemoteAttachmentBytes
	}
	if len(data) == 0 {
		return "", "", errors.New("attachment is empty")
	}
	if int64(len(data)) > maxBytes {
		return "", "", fmt.Errorf("attachment size %d exceeds %d-byte limit", len(data), maxBytes)
	}
	if isExecutableAttachment(data) {
		return "", "", errors.New("executable binary payloads are not allowed")
	}

	sniffed := SniffAttachmentMIME(data)
	declared := strings.ToLower(strings.TrimSpace(strings.Split(declaredMIME, ";")[0]))
	if declared == "application/octet-stream" {
		declared = ""
	}

	rawExt := strings.ToLower(filepath.Ext(strings.TrimSpace(strings.ReplaceAll(filename, "\x00", ""))))
	extMap := attachmentImageExtToMIME
	if allowNonImage {
		extMap = attachmentAllExtToMIME
	}

	var resolvedMIME, defaultExt string
	if declared != "" {
		if !allowNonImage && !strings.HasPrefix(declared, "image/") {
			return "", "", fmt.Errorf("unsupported non-image MIME type %q", declared)
		}
		defaultExt = DefaultExtForMIME(declared)
		if defaultExt == "" {
			return "", "", fmt.Errorf("unsupported attachment MIME type %q", declared)
		}
		if sniffed != "" && sniffed != declared {
			return "", "", fmt.Errorf("payload signature (%s) does not match declared type (%s)", sniffed, declared)
		}
		if strings.HasPrefix(declared, "image/") && sniffed == "" {
			return "", "", fmt.Errorf("image payload %q failed magic header verification", filename)
		}
		resolvedMIME = declared
	} else if rawExt != "" {
		extMIME, ok := extMap[rawExt]
		if !ok {
			return "", "", fmt.Errorf("unsupported attachment extension %q", rawExt)
		}
		if sniffed != "" && sniffed != extMIME {
			return "", "", fmt.Errorf("payload signature (%s) does not match extension (%s)", sniffed, rawExt)
		}
		if strings.HasPrefix(extMIME, "image/") && sniffed == "" {
			return "", "", fmt.Errorf("image file %q failed magic header verification", filename)
		}
		resolvedMIME = extMIME
		defaultExt = rawExt
	} else if sniffed != "" {
		if !allowNonImage && !strings.HasPrefix(sniffed, "image/") {
			return "", "", fmt.Errorf("unsupported non-image payload signature %q", sniffed)
		}
		defaultExt = DefaultExtForMIME(sniffed)
		if defaultExt == "" {
			return "", "", fmt.Errorf("unsupported payload signature %q", sniffed)
		}
		resolvedMIME = sniffed
	} else {
		return "", "", errors.New("unable to determine allowed attachment type")
	}

	cleanName := SanitizeAttachmentFilename(filename, defaultExt)
	finalExt := strings.ToLower(path.Ext(cleanName))
	if extMIME, ok := extMap[finalExt]; !ok || (strings.HasPrefix(resolvedMIME, "image/") && extMIME != resolvedMIME) {
		stem := strings.TrimSuffix(cleanName, path.Ext(cleanName))
		if stem == "" {
			stem = "attachment"
		}
		cleanName = stem + defaultExt
	}
	return resolvedMIME, cleanName, nil
}

var deniedAttachmentBasenames = map[string]bool{
	"daemon.token":     true,
	"bridge.token":     true,
	".env":             true,
	".netrc":           true,
	".npmrc":           true,
	"id_rsa":           true,
	"id_ed25519":       true,
	"id_ecdsa":         true,
	"authorized_keys":  true,
	"known_hosts":      true,
	"credentials":      true,
	"credentials.json": true,
	"secrets.json":     true,
	"gemini.md":        true,
}

func isDeniedAttachmentPath(absPath string) bool {
	clean := filepath.Clean(absPath)
	lower := strings.ToLower(clean)
	for _, prefix := range []string{"/proc", "/sys", "/dev"} {
		if clean == prefix || strings.HasPrefix(clean, prefix+string(filepath.Separator)) {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(clean))
	if deniedAttachmentBasenames[base] {
		return true
	}
	if strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") {
		return true
	}
	for _, seg := range strings.Split(lower, string(os.PathSeparator)) {
		if seg == ".ssh" || seg == ".aws" || seg == ".gnupg" {
			return true
		}
	}
	return false
}

func pathWithinAllowedRoot(absPath, root string) bool {
	rel, err := filepath.Rel(root, absPath)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ReadSafeLocalAttachment safely reads a local attachment file without ever blocking on FIFOs,
// escaping AllowedRoots (when configured), reading non-regular files, or exceeding maxBytes.
func ReadSafeLocalAttachment(rawPath string, opts AttachmentSyncOptions) (resolvedPath string, data []byte, mimeType string, cleanName string, err error) {
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxRemoteAttachmentBytes
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", nil, "", "", errors.New("invalid local attachment path")
	}
	expanded := ExpandTilde(trimmed, "")
	if !filepath.IsAbs(expanded) {
		return "", nil, "", "", fmt.Errorf("attachment path must be absolute: %q", rawPath)
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", nil, "", "", fmt.Errorf("resolve attachment path %q: %w", rawPath, err)
	}
	if isDeniedAttachmentPath(abs) {
		return "", nil, "", "", fmt.Errorf("refusing to read protected path %q", rawPath)
	}

	var f *os.File
	if len(opts.AllowedRoots) > 0 {
		var matchedRoot, relPath string
		for _, r := range opts.AllowedRoots {
			r = strings.TrimSpace(r)
			if r == "" {
				continue
			}
			rAbs, rerr := filepath.Abs(ExpandTilde(r, ""))
			if rerr != nil {
				continue
			}
			candidates := []string{rAbs}
			if realR, rerr2 := filepath.EvalSymlinks(rAbs); rerr2 == nil && realR != rAbs {
				candidates = append(candidates, realR)
			}
			for _, cand := range candidates {
				if pathWithinAllowedRoot(abs, cand) {
					if rel, rerr3 := filepath.Rel(cand, abs); rerr3 == nil {
						matchedRoot = cand
						relPath = rel
						break
					}
				}
			}
			if matchedRoot != "" {
				break
			}
		}
		if matchedRoot == "" || relPath == "." || relPath == "" {
			return "", nil, "", "", fmt.Errorf("attachment path %q is outside allowed roots", rawPath)
		}
		rootDir, rerr := os.OpenRoot(matchedRoot)
		if rerr != nil {
			return "", nil, "", "", fmt.Errorf("open allowed root for %q: %w", rawPath, rerr)
		}
		defer rootDir.Close()

		// Stat inside os.Root first: rejects escaping symlinks, directories, FIFOs, and devices
		// before calling open().
		st, serr := rootDir.Stat(relPath)
		if serr != nil {
			return "", nil, "", "", fmt.Errorf("stat attachment %q: %w", rawPath, serr)
		}
		if !st.Mode().IsRegular() {
			return "", nil, "", "", fmt.Errorf("attachment %q is not a regular file", rawPath)
		}
		candidate := filepath.Join(matchedRoot, relPath)
		realP, rerr := filepath.EvalSymlinks(candidate)
		if rerr != nil {
			return "", nil, "", "", fmt.Errorf("resolve symlink for attachment %q: %w", rawPath, rerr)
		}
		if isDeniedAttachmentPath(realP) {
			return "", nil, "", "", fmt.Errorf("refusing to read protected path %q", rawPath)
		}
		f, err = rootDir.OpenFile(relPath, os.O_RDONLY|openNonBlockFlag, 0)
		if err != nil {
			return "", nil, "", "", fmt.Errorf("open attachment %q: %w", rawPath, err)
		}
		resolvedPath = realP
	} else {
		// Resolve symlinks strictly before opening so protected targets (e.g. ~/.ssh, daemon.token,
		// .env*, *.pem, *.key, GEMINI.md) can never be bypassed via symlinks, and never fall back
		// to opening the raw path if EvalSymlinks fails.
		realP, rerr := filepath.EvalSymlinks(abs)
		if rerr != nil {
			return "", nil, "", "", fmt.Errorf("resolve symlink for attachment %q: %w", rawPath, rerr)
		}
		if isDeniedAttachmentPath(realP) {
			return "", nil, "", "", fmt.Errorf("refusing to read protected symlink target for %q", rawPath)
		}
		// Pre-check stat so FIFOs/devices/directories are rejected up front,
		// AND open with O_NONBLOCK + re-check f.Stat() on the fd to close any TOCTOU window.
		st, serr := os.Stat(realP)
		if serr != nil {
			return "", nil, "", "", fmt.Errorf("stat attachment %q: %w", rawPath, serr)
		}
		if !st.Mode().IsRegular() {
			return "", nil, "", "", fmt.Errorf("attachment %q is not a regular file", rawPath)
		}
		resolvedPath = realP
		f, err = os.OpenFile(realP, os.O_RDONLY|openNonBlockFlag, 0)
		if err != nil {
			return "", nil, "", "", fmt.Errorf("open attachment %q: %w", rawPath, err)
		}
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", nil, "", "", fmt.Errorf("fstat attachment %q: %w", rawPath, err)
	}
	if !fi.Mode().IsRegular() {
		return "", nil, "", "", fmt.Errorf("attachment %q is not a regular file", rawPath)
	}
	if fi.Size() <= 0 {
		return "", nil, "", "", fmt.Errorf("attachment %q is empty", rawPath)
	}
	if fi.Size() > maxBytes {
		return "", nil, "", "", fmt.Errorf("attachment %q size %d exceeds %d-byte limit", rawPath, fi.Size(), maxBytes)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", nil, "", "", fmt.Errorf("read attachment %q: %w", rawPath, err)
	}
	if int64(len(raw)) > maxBytes {
		return "", nil, "", "", fmt.Errorf("attachment %q size exceeds %d-byte limit", rawPath, maxBytes)
	}

	mimeType, cleanName, err = ValidateAttachmentPayload(raw, filepath.Base(abs), "", maxBytes, opts.AllowNonImage)
	if err != nil {
		return "", nil, "", "", fmt.Errorf("validate attachment %q: %w", filepath.Base(abs), err)
	}
	return resolvedPath, raw, mimeType, cleanName, nil
}

// SaveLocalAttachmentBytes persists validated attachment bytes atomically into
// `<curiaHome>/attachments/YYYY-MM/att-YYYYMMDD-<rand>-<safeName>` with 0700/0600 permissions.
func SaveLocalAttachmentBytes(curiaHome string, data []byte, filename, mimeType string, nowFn func() time.Time) (localPath, shaHex, cleanName, resolvedMIME string, err error) {
	resolvedMIME, cleanName, err = ValidateAttachmentPayload(data, filename, mimeType, MaxRemoteAttachmentBytes, false)
	if err != nil {
		return "", "", "", "", err
	}
	now := time.Now().UTC()
	if nowFn != nil {
		now = nowFn().UTC()
	}
	sum := sha256.Sum256(data)
	shaHex = hex.EncodeToString(sum[:])

	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	attID := fmt.Sprintf("att-%s-%s", now.Format("20060102"), hex.EncodeToString(rnd[:]))
	attDir := filepath.Join(curiaHome, RemoteAttachmentsDirName)
	monthDir := filepath.Join(attDir, now.Format("2006-01"))
	if err := os.MkdirAll(attDir, 0o700); err != nil {
		return "", "", "", "", err
	}
	_ = os.Chmod(attDir, 0o700)
	if err := os.MkdirAll(monthDir, 0o700); err != nil {
		return "", "", "", "", err
	}
	_ = os.Chmod(monthDir, 0o700)

	localPath = filepath.Join(monthDir, attID+"-"+cleanName)
	tmpPath := fmt.Sprintf("%s.%d.tmp", localPath, os.Getpid())
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return "", "", "", "", err
	}
	_ = os.Chmod(tmpPath, 0o600)
	if err := os.Rename(tmpPath, localPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", "", "", err
	}
	return localPath, shaHex, cleanName, resolvedMIME, nil
}

// SyncAttachmentFile validates a local attachment file and uploads it idempotently over SFTP
// to `<remoteHome>/.curia-remote/attachments/YYYY-MM/<sha256[:12]>-<safeName>` with mode 0600.
func SyncAttachmentFile(ctx context.Context, client *ssh.Client, localPath string, opts AttachmentSyncOptions) (*AttachmentSyncResult, error) {
	syncer := NewAttachmentSyncer(client, opts)
	defer syncer.Close()
	return syncer.SyncFile(ctx, localPath, opts)
}

// SyncAttachmentBytes validates raw attachment bytes and uploads them idempotently over SFTP
// to `<remoteHome>/.curia-remote/attachments/YYYY-MM/<sha256[:12]>-<safeName>` with mode 0600.
func SyncAttachmentBytes(ctx context.Context, client *ssh.Client, data []byte, filename, declaredMIME string, opts AttachmentSyncOptions) (*AttachmentSyncResult, error) {
	syncer := NewAttachmentSyncer(client, opts)
	defer syncer.Close()
	return syncer.SyncBytes(ctx, data, filename, declaredMIME, opts)
}

// AttachmentSyncer reuses a single SFTP session and caches the remote base directory across
// multiple attachment uploads on the same *ssh.Client.
type AttachmentSyncer struct {
	client   *ssh.Client
	defaults AttachmentSyncOptions

	mu        sync.Mutex
	sftpCli   *sftp.Client
	sftpSess  *ssh.Session
	remoteDir string
}

// NewAttachmentSyncer creates a reusable SFTP attachment uploader bound to client.
func NewAttachmentSyncer(client *ssh.Client, defaults AttachmentSyncOptions) *AttachmentSyncer {
	return &AttachmentSyncer{
		client:   client,
		defaults: defaults,
	}
}

// Close releases the underlying cached SFTP subsystem session.
func (s *AttachmentSyncer) Close() error {
	s.mu.Lock()
	cli := s.sftpCli
	sess := s.sftpSess
	s.sftpCli = nil
	s.sftpSess = nil
	s.mu.Unlock()

	if sess != nil {
		_ = sess.Close()
	}
	if cli != nil {
		return cli.Close()
	}
	return nil
}

func (s *AttachmentSyncer) resetLocked() {
	if s.sftpSess != nil {
		_ = s.sftpSess.Close()
		s.sftpSess = nil
	}
	if s.sftpCli != nil {
		_ = s.sftpCli.Close()
		s.sftpCli = nil
	}
}

func (s *AttachmentSyncer) ensureSFTPLocked(ctx context.Context, remoteDirOverride string) (*sftp.Client, *ssh.Session, string, error) {
	if s.client == nil {
		return nil, nil, "", errors.New("nil SSH client")
	}
	if s.sftpCli == nil {
		cli, sess, err := newConcurrentSFTPClient(ctx, s.client)
		if err != nil {
			return nil, nil, "", fmt.Errorf("open SFTP subsystem: %w", err)
		}
		s.sftpCli = cli
		s.sftpSess = sess
	}
	rDir := strings.TrimSpace(remoteDirOverride)
	if rDir == "" {
		rDir = strings.TrimSpace(s.defaults.RemoteDir)
	}
	if rDir == "" {
		if s.remoteDir != "" {
			rDir = s.remoteDir
		} else {
			stopGetwdCancel := context.AfterFunc(ctx, func() {
				_ = s.sftpSess.Close()
			})
			wd, err := s.sftpCli.Getwd()
			stopGetwdCancel()
			if err != nil {
				s.resetLocked()
				if ctx.Err() != nil {
					return nil, nil, "", ctx.Err()
				}
				return nil, nil, "", fmt.Errorf("resolve remote home via SFTP: %w", err)
			}
			rDir = path.Join(wd, DefaultRemoteDirName)
			s.remoteDir = rDir
		}
	}
	return s.sftpCli, s.sftpSess, rDir, nil
}

// SyncFile reads, validates, and uploads localPath idempotently to the remote attachments directory.
func (s *AttachmentSyncer) SyncFile(ctx context.Context, localPath string, opts AttachmentSyncOptions) (*AttachmentSyncResult, error) {
	eff := s.mergeOpts(opts)
	resolved, data, mimeType, cleanName, err := ReadSafeLocalAttachment(localPath, eff)
	if err != nil {
		return nil, err
	}
	res, err := s.uploadValidated(ctx, data, cleanName, mimeType, eff)
	if err != nil {
		return nil, err
	}
	res.LocalPath = resolved
	return res, nil
}

// SyncBytes validates and uploads in-memory bytes idempotently to the remote attachments directory.
func (s *AttachmentSyncer) SyncBytes(ctx context.Context, data []byte, filename, declaredMIME string, opts AttachmentSyncOptions) (*AttachmentSyncResult, error) {
	eff := s.mergeOpts(opts)
	mimeType, cleanName, err := ValidateAttachmentPayload(data, filename, declaredMIME, eff.MaxBytes, eff.AllowNonImage)
	if err != nil {
		return nil, err
	}
	return s.uploadValidated(ctx, data, cleanName, mimeType, eff)
}

func (s *AttachmentSyncer) mergeOpts(opts AttachmentSyncOptions) AttachmentSyncOptions {
	eff := s.defaults
	if opts.RemoteDir != "" {
		eff.RemoteDir = opts.RemoteDir
	}
	if opts.MaxBytes > 0 {
		eff.MaxBytes = opts.MaxBytes
	}
	if opts.AllowNonImage {
		eff.AllowNonImage = true
	}
	if len(opts.AllowedRoots) > 0 {
		eff.AllowedRoots = opts.AllowedRoots
	}
	if opts.Now != nil {
		eff.Now = opts.Now
	}
	if eff.MaxBytes <= 0 {
		eff.MaxBytes = MaxRemoteAttachmentBytes
	}
	return eff
}

func (s *AttachmentSyncer) uploadValidated(ctx context.Context, data []byte, cleanName, mimeType string, opts AttachmentSyncOptions) (*AttachmentSyncResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])
	shaPrefix := shaHex[:12]
	now := time.Now().UTC()
	if opts.Now != nil {
		now = opts.Now().UTC()
	}
	month := now.Format("2006-01")

	s.mu.Lock()
	defer s.mu.Unlock()

	sftpCli, sftpSess, remoteBase, err := s.ensureSFTPLocked(ctx, opts.RemoteDir)
	if err != nil {
		return nil, err
	}

	stopCancel := context.AfterFunc(ctx, func() {
		_ = sftpSess.Close()
	})
	defer stopCancel()

	attRoot := path.Join(remoteBase, RemoteAttachmentsDirName)
	monthDir := path.Join(attRoot, month)
	remoteName := shaPrefix + "-" + cleanName
	remotePath := path.Join(monthDir, remoteName)

	// Fast idempotent deduplication: matching SHA-256 prefix filename + exact regular file size.
	if st, serr := sftpCli.Stat(remotePath); serr == nil && st.Mode().IsRegular() && st.Size() == int64(len(data)) {
		_ = sftpCli.Chmod(remotePath, 0o600)
		return &AttachmentSyncResult{
			RemotePath:       remotePath,
			Filename:         cleanName,
			MimeType:         mimeType,
			SHA256:           shaHex,
			Size:             int64(len(data)),
			Skipped:          true,
			BytesTransferred: 0,
		}, nil
	}
	if err := ctx.Err(); err != nil {
		s.resetLocked()
		return nil, err
	}

	for _, dir := range []string{remoteBase, attRoot, monthDir} {
		if err := ensureRemoteDir(sftpCli, dir, 0o700); err != nil {
			s.resetLocked()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("create remote attachment dir %s: %w", dir, err)
		}
	}

	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmpPath := path.Join(monthDir, fmt.Sprintf(".%s.%d.%s.tmp", remoteName, os.Getpid(), hex.EncodeToString(rb[:])))

	f, err := sftpCli.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		s.resetLocked()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("create remote temp attachment %s: %w", tmpPath, err)
	}
	written, werr := io.Copy(f, bytes.NewReader(data))
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = sftpCli.Remove(tmpPath)
		s.resetLocked()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if werr != nil {
			return nil, fmt.Errorf("write remote attachment %s: %w", remotePath, werr)
		}
		return nil, fmt.Errorf("close remote attachment %s: %w", remotePath, cerr)
	}
	if err := sftpCli.Chmod(tmpPath, 0o600); err != nil {
		_ = sftpCli.Remove(tmpPath)
		s.resetLocked()
		return nil, fmt.Errorf("chmod remote attachment %s: %w", remotePath, err)
	}
	if err := sftpCli.PosixRename(tmpPath, remotePath); err != nil {
		_ = sftpCli.Remove(remotePath)
		if err2 := sftpCli.Rename(tmpPath, remotePath); err2 != nil {
			_ = sftpCli.Remove(tmpPath)
			s.resetLocked()
			return nil, fmt.Errorf("rename remote attachment %s: %w", remotePath, err2)
		}
	}

	return &AttachmentSyncResult{
		RemotePath:       remotePath,
		Filename:         cleanName,
		MimeType:         mimeType,
		SHA256:           shaHex,
		Size:             int64(len(data)),
		Skipped:          false,
		BytesTransferred: written,
	}, nil
}

// AttachmentSyncFunc abstracts syncing a single local file path to a remote host
// (allowing AttachmentSyncer, daemon UDS RPC, or unit test mocks).
type AttachmentSyncFunc func(ctx context.Context, localPath string, allowNonImage bool) (*AttachmentSyncResult, error)

// MessageRewriteResult holds the result of rewriting local attachment paths in a message or paste.
type MessageRewriteResult struct {
	Text     string
	Changed  bool
	Synced   []AttachmentSyncResult
	Warnings []string
}

type pathSpan struct {
	start         int
	end           int
	localPath     string
	quoteChar     byte // 0, '\'', '"', '`'
	fromFileURI   bool
	allowNonImage bool
}

// RewriteMessageAttachments scans text for `[Attachments]` / `**Attachments**:` / `附图：` blocks
// and explicit local image paths (e.g. `/home/.../foo.png`, `~/Desktop/bar.jpg`, quoted or escaped,
// or `file:///...`), uploads any existing local files via syncFn, and rewrites their paths in-place
// to the uploaded remote absolute paths.
// Non-existent paths (e.g. paths already on the remote machine) and URLs (http/https/data) are untouched.
// If an existing local file fails upload, a clear warning is returned rather than silently swallowing it.
func RewriteMessageAttachments(ctx context.Context, text string, syncFn AttachmentSyncFunc) MessageRewriteResult {
	if text == "" || syncFn == nil {
		return MessageRewriteResult{Text: text}
	}
	if !strings.Contains(text, "/") && !strings.Contains(text, "~") {
		return MessageRewriteResult{Text: text}
	}

	spans := collectMessageAttachmentSpans(text)
	if len(spans) == 0 {
		return MessageRewriteResult{Text: text}
	}
	return applyPathSpans(ctx, text, spans, syncFn)
}

// RewritePastedInput handles terminal drag-and-drop and bracketed paste payloads.
// It first checks whether the payload consists of one or more local image file paths
// (plain, single/double-quoted, backslash-escaped, or `file://` URIs, space/newline separated)
// and rewrites them preserving original quoting/spacing; otherwise it falls back to
// RewriteMessageAttachments for multi-line messages containing `[Attachments]` or inline image paths.
func RewritePastedInput(ctx context.Context, payload string, syncFn AttachmentSyncFunc) MessageRewriteResult {
	if payload == "" || syncFn == nil {
		return MessageRewriteResult{Text: payload}
	}
	// Ultra-fast short-circuit for normal text pastes with zero syscalls.
	if !imageExtHintRe.MatchString(payload) &&
		!strings.Contains(payload, "[Attachments]") &&
		!strings.Contains(payload, "**Attachments**") &&
		!strings.Contains(payload, "附图") {
		return MessageRewriteResult{Text: payload}
	}

	// Fast path: terminal file drag-and-drop (one or more space/newline-separated local image paths).
	if spans, ok := parseDraggedImageSpans(payload); ok && len(spans) > 0 {
		return applyPathSpans(ctx, payload, spans, syncFn)
	}

	return RewriteMessageAttachments(ctx, payload, syncFn)
}

// RewriteDraggedImagePaths checks whether payload consists strictly of one or more
// whitespace-separated local image paths (plain, quoted, backslash-escaped, or file:// URIs)
// and rewrites existing local images to their uploaded remote paths.
// Intended for non-bracketed terminal drag-and-drop / single-line path paste chunks.
func RewriteDraggedImagePaths(ctx context.Context, payload string, syncFn AttachmentSyncFunc) MessageRewriteResult {
	if payload == "" || syncFn == nil || !imageExtHintRe.MatchString(payload) {
		return MessageRewriteResult{Text: payload}
	}
	spans, ok := parseDraggedImageSpans(payload)
	if !ok || len(spans) == 0 {
		return MessageRewriteResult{Text: payload}
	}
	return applyPathSpans(ctx, payload, spans, syncFn)
}

func applyPathSpans(ctx context.Context, text string, spans []pathSpan, syncFn AttachmentSyncFunc) MessageRewriteResult {
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})

	// Deduplicate overlapping spans (prefer earlier/longer match).
	var dedup []pathSpan
	lastEnd := -1
	for _, sp := range spans {
		if sp.start < lastEnd || sp.start >= sp.end {
			continue
		}
		dedup = append(dedup, sp)
		lastEnd = sp.end
	}

	type cachedRes struct {
		res *AttachmentSyncResult
		err error
	}
	cache := map[string]cachedRes{}
	var (
		synced   []AttachmentSyncResult
		warnings []string
		warnSeen = map[string]bool{}
		changed  bool
	)

	var out strings.Builder
	out.Grow(len(text))
	cursor := 0

	for _, sp := range dedup {
		exp := ExpandTilde(sp.localPath, "")
		if !filepath.IsAbs(exp) {
			continue
		}
		if strings.Contains(exp, "/.curia-remote/attachments/") {
			continue
		}
		// Only touch paths that actually exist locally (Lstat catches FIFOs/symlinks too!).
		if _, err := os.Lstat(exp); err != nil {
			continue
		}

		cacheKey := fmt.Sprintf("%s|%v", exp, sp.allowNonImage)
		cr, ok := cache[cacheKey]
		if !ok {
			res, err := syncFn(ctx, exp, sp.allowNonImage)
			cr = cachedRes{res: res, err: err}
			cache[cacheKey] = cr
		}
		if cr.err != nil {
			msg := fmt.Sprintf("failed to sync local attachment %q to remote host: %v", sp.localPath, cr.err)
			if !warnSeen[msg] {
				warnSeen[msg] = true
				warnings = append(warnings, msg)
			}
			continue
		}
		if cr.res == nil || cr.res.RemotePath == "" {
			continue
		}

		out.WriteString(text[cursor:sp.start])
		replacement := cr.res.RemotePath
		if sp.quoteChar != 0 && !sp.fromFileURI {
			replacement = string(sp.quoteChar) + replacement + string(sp.quoteChar)
		}
		out.WriteString(replacement)
		cursor = sp.end
		changed = true
		synced = append(synced, *cr.res)
	}
	out.WriteString(text[cursor:])

	return MessageRewriteResult{
		Text:     out.String(),
		Changed:  changed,
		Synced:   synced,
		Warnings: warnings,
	}
}

func collectMessageAttachmentSpans(text string) []pathSpan {
	var spans []pathSpan

	// 1. Parse explicit `[Attachments]` / `**Attachments**:` / `附图：` sections first.
	// Track byte ranges covered by attachment bullets so inline scanner doesn't duplicate them.
	type byteRange struct{ start, end int }
	var covered []byteRange

	offset := 0
	inAttSection := false
	for offset < len(text) {
		nl := strings.IndexByte(text[offset:], '\n')
		lineEnd := len(text)
		nextOffset := len(text)
		if nl >= 0 {
			lineEnd = offset + nl
			nextOffset = lineEnd + 1
		}
		line := strings.TrimSuffix(text[offset:lineEnd], "\r")

		if attachmentHeaderRe.MatchString(line) {
			inAttSection = true
			offset = nextOffset
			continue
		}
		if inAttSection {
			if strings.TrimSpace(line) == "" {
				offset = nextOffset
				continue
			}
			if bm := attachmentBulletRe.FindStringSubmatchIndex(line); bm != nil {
				valStart := offset + bm[4]
				valEnd := offset + bm[5]
				rawVal := text[valStart:valEnd]
				if sp, ok := parseSinglePathToken(rawVal, valStart, true); ok {
					spans = append(spans, sp)
					covered = append(covered, byteRange{start: offset, end: lineEnd})
				}
				offset = nextOffset
				continue
			}
			inAttSection = false
		}
		offset = nextOffset
	}

	isCovered := func(pos int) bool {
		for _, r := range covered {
			if pos >= r.start && pos < r.end {
				return true
			}
		}
		return false
	}

	// 2. Scan for explicit inline/standalone local image paths anywhere in text.
	if imageExtHintRe.MatchString(text) {
		for _, sp := range scanInlineImagePaths(text) {
			if !isCovered(sp.start) {
				spans = append(spans, sp)
			}
		}
	}
	return spans
}

func parseSinglePathToken(raw string, baseOffset int, allowNonImage bool) (pathSpan, bool) {
	leadTrim := len(raw) - len(strings.TrimLeft(raw, " \t"))
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return pathSpan{}, false
	}
	start := baseOffset + leadTrim
	end := start + len(trimmed)

	var quote byte
	inner := trimmed
	if len(inner) >= 2 {
		first, last := inner[0], inner[len(inner)-1]
		if (first == '`' && last == '`') || (first == '\'' && last == '\'') || (first == '"' && last == '"') {
			quote = first
			inner = inner[1 : len(inner)-1]
		}
	}
	decoded, fromURI, ok := decodeLocalPathString(inner)
	if !ok {
		return pathSpan{}, false
	}
	if !IsAllowedAttachmentExtension(filepath.Ext(decoded), allowNonImage) {
		return pathSpan{}, false
	}
	return pathSpan{
		start:         start,
		end:           end,
		localPath:     decoded,
		quoteChar:     quote,
		fromFileURI:   fromURI,
		allowNonImage: allowNonImage,
	}, true
}

func decodeLocalPathString(s string) (decoded string, fromURI bool, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false, false
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		u, err := url.Parse(s)
		if err != nil || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) {
			return "", false, false
		}
		p, err := url.PathUnescape(u.Path)
		if err != nil || !strings.HasPrefix(p, "/") {
			return "", false, false
		}
		return p, true, true
	}
	if strings.HasPrefix(s, "~/") || strings.HasPrefix(s, "/") {
		return unescapeShellPath(s), false, true
	}
	return "", false, false
}

func unescapeShellPath(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			switch next {
			case ' ', '\t', '\'', '"', '(', ')', '[', ']', '&', ';', '$', '#', '!', '\\', ',', '~', '@', '%', '+', '=':
				b.WriteByte(next)
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseDraggedImageSpans parses a terminal drag-and-drop / path-paste payload consisting solely
// of one or more whitespace-separated local image file paths (plain, quoted, escaped, or file://).
func parseDraggedImageSpans(payload string) ([]pathSpan, bool) {
	i := 0
	n := len(payload)
	var spans []pathSpan

	for i < n {
		// Skip whitespace between paths.
		for i < n && (payload[i] == ' ' || payload[i] == '\t' || payload[i] == '\r' || payload[i] == '\n') {
			i++
		}
		if i >= n {
			break
		}

		tokStart := i
		var quote byte
		var inner string
		if payload[i] == '\'' || payload[i] == '"' {
			quote = payload[i]
			i++
			innerStart := i
			for i < n && payload[i] != quote {
				if quote == '"' && payload[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
			if i >= n {
				return nil, false // unclosed quote -> not a clean path drop
			}
			inner = payload[innerStart:i]
			i++ // consume closing quote
		} else {
			for i < n {
				c := payload[i]
				if c == '\\' && i+1 < n {
					i += 2
					continue
				}
				if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
					break
				}
				i++
			}
			inner = payload[tokStart:i]
		}
		tokEnd := i

		// Next char must be EOF or whitespace.
		if i < n && payload[i] != ' ' && payload[i] != '\t' && payload[i] != '\r' && payload[i] != '\n' {
			return nil, false
		}

		decoded, fromURI, ok := decodeLocalPathString(inner)
		if !ok || !IsImageExtension(filepath.Ext(decoded)) {
			return nil, false
		}
		spans = append(spans, pathSpan{
			start:         tokStart,
			end:           tokEnd,
			localPath:     decoded,
			quoteChar:     quote,
			fromFileURI:   fromURI,
			allowNonImage: false,
		})
	}
	return spans, len(spans) > 0
}

func isPathBoundaryBefore(text string, idx int) bool {
	if idx <= 0 {
		return true
	}
	prev := text[idx-1]
	switch prev {
	case ' ', '\t', '\n', '\r', '(', '[', '{', '<', ',', ';', ':', '=', '"', '\'', '`':
		// Reject URL scheme prefixes like http:// or https:// immediately before '/'.
		if prev == '/' {
			return false
		}
		if prev == ':' && idx >= 2 {
			// Guard against `http://` (handled by prev=='/'), `file:` etc.
			if idx >= 5 && strings.EqualFold(text[idx-5:idx], "file:") {
				return false
			}
		}
		return true
	default:
		// Also allow CJK / non-ASCII punctuation right before a path (e.g. "看看图片/home/a.png").
		return prev >= 0x80
	}
}

// scanInlineImagePaths finds explicit local image paths inside freeform text while ignoring
// URLs (`http://`, `https://`, `data:`) and relative paths (`assets/logo.png`).
func scanInlineImagePaths(text string) []pathSpan {
	var spans []pathSpan
	n := len(text)
	i := 0
	for i < n {
		// 1. Quoted path: `'/abs/path.png'`, `"/abs/path.png"`, `` `/abs/path.png` ``
		if (text[i] == '\'' || text[i] == '"' || text[i] == '`') && isPathBoundaryBefore(text, i) {
			q := text[i]
			end := strings.IndexByte(text[i+1:], q)
			if end > 0 {
				inner := text[i+1 : i+1+end]
				if !strings.ContainsAny(inner, "\r\n") {
					if decoded, fromURI, ok := decodeLocalPathString(inner); ok && IsImageExtension(filepath.Ext(decoded)) {
						spans = append(spans, pathSpan{
							start:       i,
							end:         i + 1 + end + 1,
							localPath:   decoded,
							quoteChar:   q,
							fromFileURI: fromURI,
						})
						i = i + 1 + end + 1
						continue
					}
				}
			}
		}

		// 2. Unquoted file:// URI
		if i+7 < n && strings.EqualFold(text[i:i+7], "file://") && isPathBoundaryBefore(text, i) {
			j := scanUnquotedPathEnd(text, i)
			cand := trimTrailingPathPunct(text[i:j])
			if decoded, fromURI, ok := decodeLocalPathString(cand); ok && IsImageExtension(filepath.Ext(decoded)) {
				spans = append(spans, pathSpan{
					start:       i,
					end:         i + len(cand),
					localPath:   decoded,
					fromFileURI: fromURI,
				})
				i += len(cand)
				continue
			}
		}

		// 3. Unquoted absolute `/...` or home `~/...` path (supporting backslash-escaped spaces).
		startsAbs := text[i] == '/' && isPathBoundaryBefore(text, i)
		startsHome := text[i] == '~' && i+1 < n && text[i+1] == '/' && isPathBoundaryBefore(text, i)
		if startsAbs || startsHome {
			// Skip `//...` protocol-relative URLs.
			if startsAbs && i+1 < n && text[i+1] == '/' {
				i++
				continue
			}
			j := scanUnquotedPathEnd(text, i)
			cand := trimTrailingPathPunct(text[i:j])
			if len(cand) > 4 {
				decoded := unescapeShellPath(cand)
				if IsImageExtension(filepath.Ext(decoded)) {
					spans = append(spans, pathSpan{
						start:     i,
						end:       i + len(cand),
						localPath: decoded,
					})
					i += len(cand)
					continue
				}
			}
		}
		i++
	}
	return spans
}

func scanUnquotedPathEnd(text string, start int) int {
	n := len(text)
	j := start
	for j < n {
		c := text[j]
		if c == '\\' && j+1 < n && text[j+1] != '\n' && text[j+1] != '\r' {
			j += 2
			continue
		}
		if c < 0x80 {
			if isInlinePathStopChar(c) {
				break
			}
			j++
			continue
		}
		r, size := utf8.DecodeRuneInString(text[j:])
		if isCJKPathStopRune(r) {
			break
		}
		j += size
	}
	return j
}

func isCJKPathStopRune(r rune) bool {
	switch r {
	case '，', '。', '；', '：', '！', '？', '、', '（', '）', '【', '】', '「', '」', '『', '』', '《', '》', '“', '”', '‘', '’':
		return true
	}
	return false
}

func isInlinePathStopChar(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '"', '\'', '`', '<', '>', '|', '(', ')', '[', ']', '{', '}':
		return true
	}
	return false
}

func trimTrailingPathPunct(s string) string {
	return strings.TrimRight(s, ".,;:!?")
}
