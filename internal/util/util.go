package util

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"unicode"
)

var (
	ansiOSCRe     = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiCSIRe     = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	ansiCharsetRe = regexp.MustCompile(`\x1b[()][0-9A-Za-z]`)
	ansiSingleRe  = regexp.MustCompile(`\x1b(?:[@-Z\\-_]|[=>78])`)
)

// TruncateRunes truncates s to at most maxRunes Unicode code points.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// TruncateEllipsis truncates s to at most maxRunes runes, trimming trailing
// whitespace and appending "…" when truncated.
func TruncateEllipsis(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	cut := maxRunes - 1
	if cut < 1 {
		cut = 1
	}
	return strings.TrimRightFunc(string(runes[:cut]), unicode.IsSpace) + "…"
}

// SplitLines matches Python str.splitlines() semantics: splits on "\r\n", "\n",
// and "\r", drops a single trailing line break, and returns nil for "".
func SplitLines(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		} else if s[i] == '\r' {
			out = append(out, s[start:i])
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// AtomicWriteFile writes data atomically to path using a temp file in the same
// directory + fsync + rename, creating parent directories with dirPerm.
func AtomicWriteFile(path string, data []byte, perm, dirPerm os.FileMode) error {
	dir := filepath.Dir(path)
	if dirPerm == 0 {
		dirPerm = 0o755
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", filepath.Base(path), os.Getpid(), hex.EncodeToString(rnd[:])))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(path, perm)
	return nil
}

func writeFileExclusive(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// AtomicWriteNewFile atomically writes data to path without overwriting an
// existing file. It stages into a temp file created with O_CREATE|O_EXCL and
// perm (respecting process umask), fsyncs, and publishes via os.Link so any
// pre-existing path returns os.ErrExist untouched. On filesystems that do not
// support hard links, it falls back to O_CREATE|O_EXCL directly.
func AtomicWriteNewFile(path string, data []byte, perm, dirPerm os.FileMode) error {
	dir := filepath.Dir(path)
	if dirPerm == 0 {
		dirPerm = 0o700
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", filepath.Base(path), os.Getpid(), hex.EncodeToString(rnd[:])))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Link(tmp, path); err != nil {
		_ = os.Remove(tmp)
		if errors.Is(err, os.ErrExist) {
			return err
		}
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EINVAL) {
			return writeFileExclusive(path, data, perm)
		}
		return err
	}
	_ = os.Remove(tmp)
	return nil
}

// AtomicWriteUniqueFile creates a uniquely named new file in dir using
// makeName(randHex) (4 random bytes = 8 lowercase hex chars) without ever
// overwriting an existing file. It retries with fresh randomness on os.ErrExist
// and returns the absolute path of the written file.
func AtomicWriteUniqueFile(dir string, makeName func(randHex string) string, data []byte, perm, dirPerm os.FileMode) (string, error) {
	const maxAttempts = 8
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var rnd [4]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", err
		}
		p := filepath.Join(dir, makeName(hex.EncodeToString(rnd[:])))
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		err := AtomicWriteNewFile(p, data, perm, dirPerm)
		if err == nil {
			return p, nil
		}
		lastErr = err
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("create unique file in %s after %d attempts: %w", dir, maxAttempts, lastErr)
}

// PIDAlive returns true if pid exists and is not a Linux zombie ('Z').
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && err != syscall.EPERM {
		return false
	}
	statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err == nil {
		s := string(statBytes)
		if idx := strings.LastIndexByte(s, ')'); idx >= 0 && idx+2 < len(s) {
			fields := strings.Fields(s[idx+2:])
			if len(fields) > 0 && fields[0] == "Z" {
				return false
			}
		}
	}
	return true
}

// PIDMatchesProcess reports whether pid is alive and, when Linux /proc/<pid>/cmdline
// is readable, its command line contains at least one of expectedTokens (case-insensitive).
// On non-/proc platforms or if cmdline is unreadable for a live PID, it falls back to PIDAlive(pid).
func PIDMatchesProcess(pid int, expectedTokens ...string) bool {
	if !PIDAlive(pid) {
		return false
	}
	if len(expectedTokens) == 0 {
		return true
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		// On /proc-equipped systems (Linux), ENOENT/ESRCH means the process vanished
		// between PIDAlive and ReadFile (microsecond TOCTOU); also re-verify PIDAlive.
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH) {
			if _, statErr := os.Stat("/proc/self"); statErr == nil {
				return false
			}
		}
		if !PIDAlive(pid) {
			return false
		}
		// Non-/proc OS (e.g. macOS) or unreadable cmdline (e.g. EACCES) for a live PID: fall back to PIDAlive.
		return true
	}
	cmdline := strings.ToLower(strings.ReplaceAll(string(raw), "\x00", " "))
	if strings.TrimSpace(cmdline) == "" {
		return false
	}
	for _, tok := range expectedTokens {
		if tok != "" && strings.Contains(cmdline, strings.ToLower(tok)) {
			return true
		}
	}
	return false
}

// IsGoTestBinary reports whether path points to a compiled `go test` binary
// (*.test / *.test.exe, or the current test process executable under `go test`).
func IsGoTestBinary(path string) bool {
	p := strings.TrimSpace(path)
	if p == "" {
		return false
	}
	low := strings.ToLower(p)
	if strings.HasSuffix(low, ".test") || strings.HasSuffix(low, ".test.exe") {
		return true
	}
	if testing.Testing() {
		if exe, err := os.Executable(); err == nil && exe != "" {
			cleanP := filepath.Clean(p)
			cleanExe := filepath.Clean(exe)
			if cleanP == cleanExe {
				return true
			}
			if rp, err1 := filepath.EvalSymlinks(cleanP); err1 == nil {
				if re, err2 := filepath.EvalSymlinks(cleanExe); err2 == nil && rp == re {
					return true
				}
			}
		}
	}
	return false
}

// ResolveCuriaBin resolves the curia CLI executable path in priority order:
// explicit > CURIA_BIN env > os.Executable() (with symlink resolution).
// When rejectTestBin is true, compiled `go test` binaries are rejected with an error
// so subprocess invocations never recursively re-execute a test suite.
func ResolveCuriaBin(explicit string, rejectTestBin bool) (string, error) {
	cand := strings.TrimSpace(explicit)
	if cand == "" {
		cand = strings.TrimSpace(os.Getenv("CURIA_BIN"))
	}
	if cand == "" {
		exe, err := os.Executable()
		if err != nil || strings.TrimSpace(exe) == "" {
			return "", fmt.Errorf("resolve curia executable: %w", err)
		}
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil && strings.TrimSpace(resolved) != "" {
			cand = resolved
		} else {
			cand = exe
		}
	}
	if rejectTestBin && IsGoTestBinary(cand) {
		return "", fmt.Errorf("refusing to invoke go test binary %q as curia CLI", cand)
	}
	return cand, nil
}

// StripANSI removes ANSI OSC, CSI/SGR, charset, and single-byte ESC sequences.
func StripANSI(text string) string {
	if text == "" {
		return ""
	}
	s := ansiOSCRe.ReplaceAllString(text, "")
	s = ansiCSIRe.ReplaceAllString(s, "")
	s = ansiCharsetRe.ReplaceAllString(s, "")
	s = ansiSingleRe.ReplaceAllString(s, "")
	return s
}

// DispWidth returns the approximate terminal column width of s, treating
// combining marks as width 0 and East Asian wide/fullwidth runes as width 2.
func DispWidth(s string) int {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 128 {
			ascii = false
			break
		}
	}
	if ascii {
		return len(s)
	}
	w := 0
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		if isEastAsianWide(r) {
			w += 2
		} else {
			w++
		}
	}
	return w
}

func isEastAsianWide(r rune) bool {
	return (r >= 0x1100 && r <= 0x115F) ||
		r == 0x2329 || r == 0x232A ||
		(r >= 0x2E80 && r <= 0x303E) ||
		(r >= 0x3040 && r <= 0xA4CF) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE19) ||
		(r >= 0xFE30 && r <= 0xFE6F) ||
		(r >= 0xFF00 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x20000 && r <= 0x2FFFD) ||
		(r >= 0x30000 && r <= 0x3FFFD)
}

// StrVal returns v if it is a string, otherwise "".
func StrVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// MapStr extracts m[key] as a string, falling back to fmt.Sprint for non-nil values.
func MapStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// MapStrDefault returns trimmed m[key] as string, or def when absent/empty.
func MapStrDefault(m map[string]any, key, def string) string {
	if m == nil {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	if s, ok := v.(string); ok {
		if strings.TrimSpace(s) != "" {
			return s
		}
		return def
	}
	return fmt.Sprint(v)
}

// HTTPToWSURL rewrites an http(s):// URL prefix to ws(s)://.
func HTTPToWSURL(raw string) string {
	low := strings.ToLower(raw)
	if strings.HasPrefix(low, "https://") {
		return "wss://" + raw[len("https://"):]
	}
	if strings.HasPrefix(low, "http://") {
		return "ws://" + raw[len("http://"):]
	}
	return raw
}
