package workbench

import (
	"embed"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

//go:embed all:ui_dist
var embeddedUIDist embed.FS

// DefaultPWAManifest is served at /manifest.webmanifest when the UI dist directory
// does not provide its own manifest file.
const DefaultPWAManifest = `{
  "name": "Curia Workbench",
  "short_name": "Curia",
  "description": "Attention is all you need — Curia multi-agent orchestration workbench",
  "start_url": "/",
  "scope": "/",
  "display": "standalone",
  "background_color": "#0d1117",
  "theme_color": "#0d1117"
}
`

const uiCSPHeader = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: http://127.0.0.1:* http://localhost:* https:; connect-src 'self' http://127.0.0.1:* http://localhost:* ws://127.0.0.1:* ws://localhost:* https: wss:; font-src 'self' data:; manifest-src 'self'"

// UIHandlerOptions configures the Workbench static/SPA HTTP handler.
type UIHandlerOptions struct {
	// DistDir, when non-empty, serves static assets from this filesystem directory
	// instead of the go:embed ui_dist bundle (opened via os.OpenRoot to block symlink escapes).
	DistDir string
	// OverrideFS allows unit tests to inject a custom fs.FS.
	OverrideFS fs.FS
	// AllowedHosts lists additional hostnames permitted in the HTTP Host header
	// alongside loopback (127.0.0.1, localhost, [::1]).
	AllowedHosts []string
}

type emptyFS struct{}

func (emptyFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

type uiHandler struct {
	rootFS       fs.FS
	osRoot       *os.Root
	allowedHosts []string
}

func (h *uiHandler) Close() error {
	if h.osRoot != nil {
		return h.osRoot.Close()
	}
	return nil
}

// NewUIHandler returns an http.Handler serving the Curia Workbench SPA (with security
// headers, strict Host header validation, PWA manifest support, immutable asset caching,
// and SPA history fallback).
func NewUIHandler(opts UIHandlerOptions) http.Handler {
	var rootFS fs.FS
	var osRoot *os.Root
	switch {
	case opts.OverrideFS != nil:
		rootFS = opts.OverrideFS
	case strings.TrimSpace(opts.DistDir) != "":
		if root, err := os.OpenRoot(opts.DistDir); err == nil {
			osRoot = root
			rootFS = root.FS()
		} else {
			rootFS = emptyFS{}
		}
	default:
		sub, err := fs.Sub(embeddedUIDist, "ui_dist")
		if err != nil {
			rootFS = embeddedUIDist
		} else {
			rootFS = sub
		}
	}

	return &uiHandler{
		rootFS:       rootFS,
		osRoot:       osRoot,
		allowedHosts: normalizeAllowedHosts(opts.AllowedHosts),
	}
}

func (h *uiHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setUISecurityHeaders(w)

	if !IsAllowedHost(r.Host, h.allowedHosts) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	cleanPath := path.Clean("/" + r.URL.Path)
	// Never swallow API or WebSocket paths in SPA fallback.
	if strings.HasPrefix(cleanPath, "/api/") || cleanPath == "/api" ||
		strings.HasPrefix(cleanPath, "/ws/") || cleanPath == "/ws" {
		http.NotFound(w, r)
		return
	}

	rel := strings.TrimPrefix(cleanPath, "/")
	if rel == "" {
		rel = "index.html"
	}

	// Try direct static file hit first.
	if f, stat, ok := openRegularFile(h.rootFS, rel); ok {
		defer f.Close()
		serveStaticFile(w, r, rel, f, stat)
		return
	}

	// Built-in fallback for PWA manifest.webmanifest if dist didn't include one.
	if rel == "manifest.webmanifest" {
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, DefaultPWAManifest)
		}
		return
	}

	// Missing static assets with file extensions or under /assets/ return 404.
	if strings.HasPrefix(rel, "assets/") || filepath.Ext(rel) != "" {
		http.NotFound(w, r)
		return
	}

	// SPA fallback to index.html.
	f, stat, ok := openRegularFile(h.rootFS, "index.html")
	if !ok {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	serveStaticFile(w, r, "index.html", f, stat)
}

func setUISecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", uiCSPHeader)
}

func openRegularFile(rootFS fs.FS, rel string) (fs.File, fs.FileInfo, bool) {
	if rel == "" || rel == "." || !fs.ValidPath(rel) {
		return nil, nil, false
	}
	f, err := rootFS.Open(rel)
	if err != nil {
		return nil, nil, false
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, false
	}
	return f, st, true
}

func serveStaticFile(w http.ResponseWriter, r *http.Request, rel string, f fs.File, stat fs.FileInfo) {
	switch {
	case rel == "manifest.webmanifest":
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
	case rel == "index.html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
	default:
		if ext := path.Ext(rel); ext != "" {
			if ct := mime.TypeByExtension(ext); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
		}
		if strings.HasPrefix(rel, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
	}

	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, stat.Name(), stat.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "failed to read asset", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
