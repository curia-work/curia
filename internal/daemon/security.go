package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/util"
)

const (
	DaemonAPIVersion       = "v1"
	DefaultDaemonHost      = "127.0.0.1"
	DefaultDaemonPort      = 17830
	MaxJSONBodyBytes       = 2 * 1024 * 1024  // 2 MiB
	MaxAttachmentBodyBytes = 36 * 1024 * 1024 // 36 MiB
	MaxLocaleJSONBytes     = 512 * 1024       // 512 KiB
	MaxSafeFileBytes       = 4 * 1024 * 1024  // 4 MiB
	MaxSafeImageBytes      = 25 * 1024 * 1024 // 25 MiB
)

var DaemonCapabilities = []string{
	"tmux_cc",
	"transcript_stream",
	"batch_review",
	"attachments",
	"memory_v2",
	"user_insights",
	"sim_harness",
	"workbench_ui",
}

// Typed HTTP domain errors for clean status code mapping.
type PathAccessError struct{ Msg string }

func (e *PathAccessError) Error() string { return e.Msg }

type BodyTooLargeError struct{ Msg string }

func (e *BodyTooLargeError) Error() string { return e.Msg }

type BadRequestError struct{ Msg string }

func (e *BadRequestError) Error() string { return e.Msg }

type NotFoundError struct{ Msg string }

func (e *NotFoundError) Error() string { return e.Msg }

type ConflictError struct{ Msg string }

func (e *ConflictError) Error() string { return e.Msg }

// ValidateLoopbackHost enforces that the daemon only ever binds to a loopback address.
func ValidateLoopbackHost(host string) (string, error) {
	return util.ValidateLoopbackHost(host, DefaultDaemonHost)
}

// IsAllowedHostHeader strictly validates an HTTP Host header against loopback hosts
// (127.0.0.1, localhost, [::1]) to prevent DNS Rebinding attacks.
func IsAllowedHostHeader(hostHeader string) bool {
	if strings.TrimSpace(hostHeader) == "::1" {
		return true
	}
	return util.IsAllowedHost(hostHeader, nil)
}

// IsAllowedOrigin strictly validates an HTTP Origin header per daemon-http-ws-v1 §1.4.
func IsAllowedOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	return util.IsAllowedLoopbackOrigin(origin) || util.IsAllowedTauriOrigin(origin)
}

// VerifyTokenConstantTime compares got against expected in constant time.
func VerifyTokenConstantTime(got, expected string) bool {
	return util.VerifyTokenConstantTime(got, expected)
}

// LoadOrCreateToken reads <home>/daemon.token or atomically creates a 0600 URL-safe token.
func LoadOrCreateToken(home string) (string, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", err
	}
	tokPath := filepath.Join(home, "daemon.token")
	if data, err := os.ReadFile(tokPath); err == nil {
		if tok := strings.TrimSpace(string(data)); len(tok) >= 16 {
			_ = os.Chmod(tokPath, 0o600)
			return tok, nil
		}
	}
	var rnd [32]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(rnd[:])
	// Atomic exclusive create first; if racing with another process, fall back to read.
	f, err := os.OpenFile(tokPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			if data, rerr := os.ReadFile(tokPath); rerr == nil {
				if existing := strings.TrimSpace(string(data)); len(existing) >= 16 {
					_ = os.Chmod(tokPath, 0o600)
					return existing, nil
				}
			}
			// Replace short/corrupt token atomically.
			if werr := atomicWriteFile(tokPath, []byte(tok+"\n"), 0o600); werr != nil {
				return "", werr
			}
			return tok, nil
		}
		return "", err
	}
	_, werr := f.WriteString(tok + "\n")
	var serr error
	if werr == nil {
		serr = f.Sync()
	}
	cerr := f.Close()
	if werr != nil {
		return "", werr
	}
	if serr != nil {
		return "", serr
	}
	if cerr != nil {
		return "", cerr
	}
	_ = os.Chmod(tokPath, 0o600)
	return tok, nil
}

// DaemonInfo is the JSON discovery payload persisted at <home>/daemon.json.
type DaemonInfo struct {
	PID         int    `json:"pid"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	URL         string `json:"url"`
	TokenFile   string `json:"token_file"`
	ControlSock string `json:"control_sock,omitempty"`
	StartedAt   string `json:"started_at"`
	Version     string `json:"version"`
	Runtime     string `json:"runtime,omitempty"`
}

// PIDAlive returns true if pid exists and is NOT a Linux zombie ('Z').
func PIDAlive(pid int) bool {
	return util.PIDAlive(pid)
}

// ReadDaemonInfo loads <home>/daemon.json and verifies the recorded PID is alive.
func ReadDaemonInfo(home string) (*DaemonInfo, error) {
	b, err := os.ReadFile(filepath.Join(home, "daemon.json"))
	if err != nil {
		return nil, err
	}
	var info DaemonInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, err
	}
	if !PIDAlive(info.PID) {
		return nil, os.ErrNotExist
	}
	return &info, nil
}

// ReadDaemonToken reads <home>/daemon.token if present.
func ReadDaemonToken(home string) string {
	b, err := os.ReadFile(filepath.Join(home, "daemon.token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	return util.AtomicWriteFile(path, data, perm, 0o700)
}

// ---------- HTTP Response & Request Helpers ----------

func addCORSHeaders(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin != "" && IsAllowedOrigin(origin) {
		util.SetCORSHeaders(w, origin, "GET, POST, PUT, DELETE, OPTIONS", "Authorization, Content-Type")
	}
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, obj any) {
	addCORSHeaders(w, r)
	w.Header().Set("Cache-Control", "no-store")
	util.WriteJSON(w, status, obj)
}

func writeJSONError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeJSON(w, r, status, map[string]any{"error": msg})
}

func writeHTML(w http.ResponseWriter, r *http.Request, status int, html string) {
	b := []byte(html)
	addCORSHeaders(w, r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeBinaryImage(w http.ResponseWriter, r *http.Request, contentType string, data []byte) {
	addCORSHeaders(w, r)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func validateJSONContentType(r *http.Request) (int, string) {
	rawCL := strings.TrimSpace(r.Header.Get("Content-Length"))
	var cl int64
	if rawCL != "" {
		v, err := strconv.ParseInt(rawCL, 10, 64)
		if err != nil || v < 0 {
			return http.StatusBadRequest, fmt.Sprintf("invalid Content-Length header: %q", rawCL)
		}
		cl = v
	}
	rawCT := strings.TrimSpace(r.Header.Get("Content-Type"))
	baseCT := ""
	if rawCT != "" {
		baseCT = strings.ToLower(strings.TrimSpace(strings.Split(rawCT, ";")[0]))
	}
	if (baseCT != "" && baseCT != "application/json") || (cl > 0 && baseCT != "application/json") {
		return http.StatusUnsupportedMediaType, "Content-Type must be application/json"
	}
	return 0, ""
}

func readJSONBody(r *http.Request, maxBytes int64, strict bool) (map[string]any, error) {
	if r.ContentLength > maxBytes {
		return nil, &BodyTooLargeError{Msg: fmt.Sprintf("request body too large (%d > %d bytes)", r.ContentLength, maxBytes)}
	}
	lr := io.LimitReader(r.Body, maxBytes+1)
	raw, err := io.ReadAll(lr)
	if err != nil {
		return nil, &BadRequestError{Msg: err.Error()}
	}
	if int64(len(raw)) > maxBytes {
		return nil, &BodyTooLargeError{Msg: fmt.Sprintf("request body too large (> %d bytes)", maxBytes)}
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		if strict {
			return nil, &BadRequestError{Msg: "empty JSON body"}
		}
		return map[string]any{}, nil
	}
	var obj any
	if err := json.Unmarshal(raw, &obj); err != nil {
		if strict {
			return nil, &BadRequestError{Msg: "invalid JSON body: " + err.Error()}
		}
		return map[string]any{}, nil
	}
	m, ok := obj.(map[string]any)
	if !ok {
		if strict {
			return nil, &BadRequestError{Msg: "JSON body must be an object"}
		}
		return map[string]any{}, nil
	}
	return m, nil
}

// ---------- Safe File & Image Access ----------

var deniedCredentialBasenames = map[string]bool{
	"daemon.token":     true,
	".env":             true,
	".netrc":           true,
	".npmrc":           true,
	"id_rsa":           true,
	"id_ed25519":       true,
	"id_ecdsa":         true,
	"authorized_keys":  true,
	"credentials":      true,
	"credentials.json": true,
	"bridge.token":     true,
	"secrets.json":     true,
	"gemini.md":        true,
}

func isDeniedCredentialPath(absPath string) bool {
	low := strings.ToLower(absPath)
	base := strings.ToLower(filepath.Base(absPath))
	if deniedCredentialBasenames[base] {
		return true
	}
	if strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") {
		return true
	}
	for _, seg := range strings.Split(low, string(os.PathSeparator)) {
		if seg == ".ssh" || seg == ".aws" || seg == ".gnupg" {
			return true
		}
	}
	return false
}

func pathWithinRoot(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func sameResolvedPath(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if strings.HasPrefix(a, "~/") || a == "~" {
		if uh, err := os.UserHomeDir(); err == nil && uh != "" {
			if a == "~" {
				a = uh
			} else {
				a = filepath.Join(uh, a[2:])
			}
		}
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	if absA == absB {
		return true
	}
	realA, errRA := filepath.EvalSymlinks(absA)
	realB, errRB := filepath.EvalSymlinks(absB)
	if errRA == nil && errRB == nil && realA == realB {
		return true
	}
	return false
}

func (d *Daemon) allowedFileRoots() []string {
	roots := []string{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		appendUnique := func(cand string) {
			for _, r := range roots {
				if r == cand {
					return
				}
			}
			roots = append(roots, cand)
		}
		appendUnique(abs)
		if realP, err2 := filepath.EvalSymlinks(abs); err2 == nil && realP != abs {
			appendUnique(realP)
		}
	}
	add(d.Home)
	add(filepath.Join(d.Home, "attachments"))
	add(filepath.Join(d.Home, "reports"))
	add(filepath.Join(d.Home, "reviews-inline"))
	if reg, err := d.Registry.Read(); err == nil {
		for _, w := range reg.Workers {
			add(w.String("dir"))
		}
	}
	return roots
}

// openAndReadSafeFileInRoot opens relPath strictly inside matchedRoot using Go's os.OpenRoot,
// eliminating symlink escapes, TOCTOU races, out-of-root existence oracles, and FIFO hangs.
func openAndReadSafeFileInRoot(matchedRoot, relPath string, maxBytes int64) (string, []byte, os.FileInfo, error) {
	if relPath == "." || relPath == "" {
		return "", nil, nil, &BadRequestError{Msg: "path is a directory"}
	}

	rootDir, err := os.OpenRoot(matchedRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, nil, &NotFoundError{Msg: "file not found"}
		}
		return "", nil, nil, &PathAccessError{Msg: "cannot open root"}
	}
	defer rootDir.Close()

	// Stat inside os.Root first: rejects escaping symlinks, directories, and FIFOs/devices
	// without ever calling blocking open() on a FIFO.
	st, err := rootDir.Stat(relPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, nil, &NotFoundError{Msg: "file not found"}
		}
		return "", nil, nil, &PathAccessError{Msg: "path outside allowed roots"}
	}
	if st.IsDir() {
		return "", nil, nil, &BadRequestError{Msg: "path is a directory"}
	}
	if !st.Mode().IsRegular() {
		return "", nil, nil, &BadRequestError{Msg: "file is not a regular file"}
	}

	// Open with O_NONBLOCK inside os.Root so even a concurrent TOCTOU swap to a FIFO cannot block.
	f, err := rootDir.OpenFile(relPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, nil, &NotFoundError{Msg: "file not found"}
		}
		return "", nil, nil, &PathAccessError{Msg: "path outside allowed roots"}
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", nil, nil, err
	}
	if fi.IsDir() {
		return "", nil, nil, &BadRequestError{Msg: "path is a directory"}
	}
	if !fi.Mode().IsRegular() {
		return "", nil, nil, &BadRequestError{Msg: "file is not a regular file"}
	}

	// Guard against in-root symlinks pointing to denied credential files (e.g. daemon.token, GEMINI.md).
	resolved := filepath.Join(matchedRoot, relPath)
	if realP, rerr := filepath.EvalSymlinks(resolved); rerr == nil {
		resolved = realP
		if isDeniedCredentialPath(realP) {
			return "", nil, nil, &PathAccessError{Msg: "access to credential file is forbidden"}
		}
	}

	if fi.Size() > maxBytes {
		return "", nil, nil, &BodyTooLargeError{Msg: "file exceeds size limit"}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", nil, nil, err
	}
	if int64(len(data)) > maxBytes {
		return "", nil, nil, &BodyTooLargeError{Msg: "file exceeds size limit"}
	}
	return resolved, data, fi, nil
}

// resolveAgyUserUploadedImage strictly validates that rawPath points to a single file directly
// inside `$AGY_DATA_DIR/brain/<conv_id>/.user_uploaded/<file>` (never exposing any other
// directory or log under `brain/`). Used ONLY by ReadSafeImage, never by ReadSafeFile.
func resolveAgyUserUploadedImage(rawPath string) (brainRoot, relPath string, ok bool) {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.ContainsRune(p, 0) {
		return "", "", false
	}
	userHome, _ := os.UserHomeDir()
	if strings.HasPrefix(p, "~/") && userHome != "" {
		p = filepath.Join(userHome, p[2:])
	}
	if !filepath.IsAbs(p) {
		return "", "", false
	}
	abs, err := filepath.Abs(p)
	if err != nil || isDeniedCredentialPath(abs) {
		return "", "", false
	}

	agyDataDir := strings.TrimSpace(os.Getenv("AGY_DATA_DIR"))
	if agyDataDir == "" {
		if userHome == "" {
			return "", "", false
		}
		agyDataDir = filepath.Join(userHome, ".gemini", "antigravity-cli")
	} else if strings.HasPrefix(agyDataDir, "~/") && userHome != "" {
		agyDataDir = filepath.Join(userHome, agyDataDir[2:])
	}

	baseBrain := filepath.Join(agyDataDir, "brain")
	brainAbs, err := filepath.Abs(baseBrain)
	if err != nil {
		return "", "", false
	}
	candidates := []string{brainAbs}
	if realB, err2 := filepath.EvalSymlinks(brainAbs); err2 == nil && realB != brainAbs {
		candidates = append(candidates, realB)
	}

	for _, candRoot := range candidates {
		if !pathWithinRoot(abs, candRoot) {
			continue
		}
		rel, rerr := filepath.Rel(candRoot, abs)
		if rerr != nil {
			continue
		}
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) != 3 {
			continue
		}
		convID, uploadDir, fileName := parts[0], parts[1], parts[2]
		if convID == "" || convID == "." || convID == ".." ||
			uploadDir != ".user_uploaded" ||
			fileName == "" || fileName == "." || fileName == ".." {
			continue
		}
		// Reject symlinks on <conv_id> or .user_uploaded directories themselves, and confine
		// os.OpenRoot directly to `.user_uploaded/` so even an in-brain symlink cannot escape it.
		convPath := filepath.Join(candRoot, convID)
		if lfi, lerr := os.Lstat(convPath); lerr == nil && (lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir()) {
			return "", "", false
		}
		upPath := filepath.Join(convPath, uploadDir)
		if lfi, lerr := os.Lstat(upPath); lerr == nil && (lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir()) {
			return "", "", false
		}
		return upPath, fileName, true
	}
	return "", "", false
}

// readSafeFileViaRoot opens rawPath strictly inside an allowed root using Go's os.OpenRoot,
// eliminating symlink escapes, TOCTOU races, out-of-root existence oracles, and FIFO hangs.
func (d *Daemon) readSafeFileViaRoot(rawPath string, maxBytes int64) (string, []byte, os.FileInfo, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.ContainsRune(p, 0) {
		return "", nil, nil, &BadRequestError{Msg: "path is required"}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(d.Home, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", nil, nil, &PathAccessError{Msg: "invalid path"}
	}
	if isDeniedCredentialPath(abs) {
		return "", nil, nil, &PathAccessError{Msg: "access to credential file is forbidden"}
	}

	// Find an allowed root lexically containing abs BEFORE touching the filesystem,
	// preventing any 403/404 existence oracle for paths outside allowed roots.
	var matchedRoot, relPath string
	for _, root := range d.allowedFileRoots() {
		if pathWithinRoot(abs, root) {
			rel, rerr := filepath.Rel(root, abs)
			if rerr == nil {
				matchedRoot = root
				relPath = rel
				break
			}
		}
	}
	if matchedRoot == "" {
		return "", nil, nil, &PathAccessError{Msg: "path outside allowed roots"}
	}
	return openAndReadSafeFileInRoot(matchedRoot, relPath, maxBytes)
}

// ReadSafeFile implements GET /api/files/content with os.OpenRoot confinement,
// regular-file enforcement, and credential denylist.
func (d *Daemon) ReadSafeFile(rawPath string) (map[string]any, error) {
	resolved, data, fi, err := d.readSafeFileViaRoot(rawPath, MaxSafeFileBytes)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	mt := mime.TypeByExtension(filepath.Ext(resolved))
	if mt == "" {
		mt = "text/plain; charset=utf-8"
	}
	return map[string]any{
		"path":      resolved,
		"content":   string(data),
		"size":      len(data),
		"mtime":     fi.ModTime().UTC().Format(time.RFC3339),
		"sha256":    hex.EncodeToString(sum[:]),
		"mime_type": mt,
	}, nil
}

// ReadSafeImage implements GET /api/files/image with os.OpenRoot confinement and magic-byte verification.
func (d *Daemon) ReadSafeImage(rawPath string) ([]byte, string, error) {
	_, data, _, err := d.readSafeFileViaRoot(rawPath, MaxSafeImageBytes)
	if err != nil {
		// Strictly allow agy terminal user-uploaded images under
		// `$AGY_DATA_DIR/brain/<conv_id>/.user_uploaded/<file>` (image endpoint ONLY).
		if brainRoot, relPath, ok := resolveAgyUserUploadedImage(rawPath); ok {
			_, data, _, err = openAndReadSafeFileInRoot(brainRoot, relPath, MaxSafeImageBytes)
		}
	}
	if err != nil && d.Attachments != nil {
		// If the UI requests a synced remote attachment path (`.../.curia-remote/attachments/YYYY-MM/<sha12>-<name>`),
		// fall back safely to the local attachment copy with matching SHA-256 prefix (still read via os.OpenRoot).
		if m := remote.RemoteAttachmentPathRe.FindStringSubmatch(strings.TrimSpace(rawPath)); len(m) == 2 {
			if rec := d.Attachments.FindBySHA256Prefix(m[1]); rec != nil {
				if localPath, _ := rec["path"].(string); localPath != "" {
					_, data, _, err = d.readSafeFileViaRoot(localPath, MaxSafeImageBytes)
				}
			}
		}
	}
	if err != nil {
		return nil, "", err
	}
	mt := sniffMagicMIME(data)
	if !strings.HasPrefix(mt, "image/") {
		return nil, "", &BadRequestError{Msg: "file is not a valid image"}
	}
	return data, mt, nil
}

func formatHostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func formatDaemonURL(host string, port int) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return fmt.Sprintf("http://[%s]:%d", host, port)
	}
	return fmt.Sprintf("http://%s:%d", host, port)
}
