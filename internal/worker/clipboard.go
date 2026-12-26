package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/remote"
)

const (
	defaultClipboardProbeTimeout = 300 * time.Millisecond
	defaultClipboardReadTimeout  = 3 * time.Second
	defaultClipboardWaitDelay    = 200 * time.Millisecond
)

var errClipboardTooLarge = fmt.Errorf("clipboard image exceeds %d-byte limit", remote.MaxRemoteAttachmentBytes)

// ClipboardImage holds an image read from the local OS clipboard.
type ClipboardImage struct {
	Data     []byte
	MimeType string
	Ext      string
}

// ClipboardReader probes the local OS clipboard for an image payload.
// When the clipboard does not contain an image (or no clipboard tool is available),
// ReadImage MUST return (nil, false, nil) so callers transparently pass Ctrl+V through.
type ClipboardReader interface {
	ReadImage(ctx context.Context) (*ClipboardImage, bool, error)
}

// OSClipboardReader probes Wayland (`wl-paste`), X11 (`xclip`), and macOS (`pngpaste`/`osascript`)
// clipboards with strict short probe timeouts so non-image Ctrl+V passthrough stays snappy.
type OSClipboardReader struct {
	ProbeTimeout time.Duration
	ReadTimeout  time.Duration
	GOOS         string
	Getenv       func(string) string
	LookPath     func(string) (string, error)
	RunCmd       func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func (r *OSClipboardReader) probeTimeout() time.Duration {
	if r != nil && r.ProbeTimeout > 0 {
		return r.ProbeTimeout
	}
	return defaultClipboardProbeTimeout
}

func (r *OSClipboardReader) readTimeout() time.Duration {
	if r != nil && r.ReadTimeout > 0 {
		return r.ReadTimeout
	}
	return defaultClipboardReadTimeout
}

func (r *OSClipboardReader) goos() string {
	if r != nil && r.GOOS != "" {
		return r.GOOS
	}
	return runtime.GOOS
}

func (r *OSClipboardReader) getenv(k string) string {
	if r != nil && r.Getenv != nil {
		return r.Getenv(k)
	}
	return os.Getenv(k)
}

func (r *OSClipboardReader) lookPath(bin string) (string, error) {
	if r != nil && r.LookPath != nil {
		return r.LookPath(bin)
	}
	return exec.LookPath(bin)
}

func (r *OSClipboardReader) runCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	if r != nil && r.RunCmd != nil {
		return r.RunCmd(ctx, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = defaultClipboardWaitDelay
	var out bytes.Buffer
	// Cap captured clipboard output at MaxRemoteAttachmentBytes to prevent OOM
	// and abort immediately with an explicit size-limit error instead of io.ErrShortWrite.
	lw := &limitedWriter{w: &out, max: remote.MaxRemoteAttachmentBytes}
	cmd.Stdout = lw
	err := cmd.Run()
	if lw.exceeded || errors.Is(err, errClipboardTooLarge) {
		return nil, errClipboardTooLarge
	}
	return out.Bytes(), err
}

type limitedWriter struct {
	w        io.Writer
	max      int64
	n        int64
	exceeded bool
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n+int64(len(p)) > l.max {
		l.exceeded = true
		return 0, errClipboardTooLarge
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return n, err
}

var clipboardImagePriority = []string{
	"image/png",
	"image/jpeg",
	"image/webp",
	"image/gif",
	"image/bmp",
}

func pickClipboardImageMIME(listOutput string) string {
	avail := map[string]bool{}
	for _, line := range strings.Split(listOutput, "\n") {
		mt := strings.ToLower(strings.TrimSpace(strings.Split(line, ";")[0]))
		if mt != "" {
			avail[mt] = true
		}
	}
	for _, want := range clipboardImagePriority {
		if avail[want] {
			return want
		}
	}
	return ""
}

// ReadImage probes the local clipboard and returns an image if one is currently present.
func (r *OSClipboardReader) ReadImage(ctx context.Context) (*ClipboardImage, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	switch r.goos() {
	case "darwin":
		return r.readDarwin(ctx)
	default:
		return r.readLinux(ctx)
	}
}

func (r *OSClipboardReader) readLinux(ctx context.Context) (*ClipboardImage, bool, error) {
	// 1. Wayland (`wl-paste`)
	if strings.TrimSpace(r.getenv("WAYLAND_DISPLAY")) != "" {
		if bin, err := r.lookPath("wl-paste"); err == nil && bin != "" {
			pCtx, cancel := context.WithTimeout(ctx, r.probeTimeout())
			typesOut, perr := r.runCmd(pCtx, bin, "--list-types")
			cancel()
			if perr == nil {
				if mime := pickClipboardImageMIME(string(typesOut)); mime != "" {
					rCtx, rCancel := context.WithTimeout(ctx, r.readTimeout())
					data, rerr := r.runCmd(rCtx, bin, "--no-newline", "--type", mime)
					rCancel()
					if rerr != nil {
						return nil, true, fmt.Errorf("wl-paste read %s: %w", mime, rerr)
					}
					return buildClipboardImage(data, mime)
				}
				// Wayland clipboard answered cleanly with non-image types.
				return nil, false, nil
			}
		}
	}

	// 2. X11 / XWayland fallback (`xclip`)
	if strings.TrimSpace(r.getenv("DISPLAY")) != "" {
		if bin, err := r.lookPath("xclip"); err == nil && bin != "" {
			pCtx, cancel := context.WithTimeout(ctx, r.probeTimeout())
			targetsOut, perr := r.runCmd(pCtx, bin, "-selection", "clipboard", "-t", "TARGETS", "-o")
			cancel()
			if perr == nil {
				if mime := pickClipboardImageMIME(string(targetsOut)); mime != "" {
					rCtx, rCancel := context.WithTimeout(ctx, r.readTimeout())
					data, rerr := r.runCmd(rCtx, bin, "-selection", "clipboard", "-t", mime, "-o")
					rCancel()
					if rerr != nil {
						return nil, true, fmt.Errorf("xclip read %s: %w", mime, rerr)
					}
					return buildClipboardImage(data, mime)
				}
				return nil, false, nil
			}
		}
	}

	return nil, false, nil
}

func (r *OSClipboardReader) readDarwin(ctx context.Context) (*ClipboardImage, bool, error) {
	// 1. Fast path: `pngpaste -` (exits non-zero immediately if clipboard has no image).
	if bin, err := r.lookPath("pngpaste"); err == nil && bin != "" {
		rCtx, cancel := context.WithTimeout(ctx, r.readTimeout())
		data, rerr := r.runCmd(rCtx, bin, "-")
		cancel()
		if errors.Is(rerr, errClipboardTooLarge) {
			return nil, true, rerr
		}
		if rerr == nil && len(data) > 0 && remote.SniffAttachmentMIME(data) != "" {
			return buildClipboardImage(data, "image/png")
		}
		// Non-zero exit from pngpaste means no image in clipboard.
		return nil, false, nil
	}

	// 2. Fallback: `osascript` clipboard info + PNG extraction.
	if bin, err := r.lookPath("osascript"); err == nil && bin != "" {
		pCtx, cancel := context.WithTimeout(ctx, r.probeTimeout())
		infoOut, perr := r.runCmd(pCtx, bin, "-e", "clipboard info")
		cancel()
		if perr != nil {
			return nil, false, nil
		}
		infoStr := string(infoOut)
		hasPNG := strings.Contains(infoStr, "PNGf")
		hasTIFF := strings.Contains(infoStr, "TIFF picture")
		hasJPEG := strings.Contains(infoStr, "JPEG picture")
		if !hasPNG && !hasTIFF && !hasJPEG {
			return nil, false, nil
		}

		tmpFile, err := os.CreateTemp("", "curia-clip-*.png")
		if err != nil {
			return nil, true, err
		}
		tmpPath := tmpFile.Name()
		_ = tmpFile.Chmod(0o600)
		_ = tmpFile.Close()
		defer os.Remove(tmpPath)

		script := fmt.Sprintf(`set f to POSIX file %q
set fh to open for access f with write permission
try
  set eof fh to 0
  write (the clipboard as «class PNGf») to fh
  close access fh
on error errMsg
  close access fh
  error errMsg
end try`, tmpPath)
		rCtx, rCancel := context.WithTimeout(ctx, r.readTimeout())
		_, rerr := r.runCmd(rCtx, bin, "-e", script)
		rCancel()
		if rerr != nil {
			return nil, true, fmt.Errorf("osascript clipboard PNG export: %w", rerr)
		}
		data, err := os.ReadFile(tmpPath)
		if err != nil {
			return nil, true, err
		}
		return buildClipboardImage(data, "image/png")
	}

	return nil, false, nil
}

func buildClipboardImage(data []byte, declaredMIME string) (*ClipboardImage, bool, error) {
	if len(data) == 0 {
		return nil, false, nil
	}
	if int64(len(data)) > remote.MaxRemoteAttachmentBytes {
		return nil, true, fmt.Errorf("clipboard image exceeds %d-byte limit", remote.MaxRemoteAttachmentBytes)
	}
	sniffed := remote.SniffAttachmentMIME(data)
	if !strings.HasPrefix(sniffed, "image/") {
		return nil, false, nil
	}
	ext := remote.DefaultExtForMIME(sniffed)
	if ext == "" {
		ext = remote.DefaultExtForMIME(declaredMIME)
	}
	if ext == "" {
		ext = ".png"
	}
	return &ClipboardImage{
		Data:     data,
		MimeType: sniffed,
		Ext:      ext,
	}, true, nil
}
