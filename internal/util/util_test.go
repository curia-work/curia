package util

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestStringAndWidthHelpers(t *testing.T) {
	if got := TruncateRunes("hello世界", 6); got != "hello世" {
		t.Fatalf("TruncateRunes = %q, want hello世", got)
	}
	if got := TruncateRunes("abc", 0); got != "" {
		t.Fatalf("TruncateRunes(0) = %q, want empty", got)
	}
	if got := TruncateEllipsis("hello world", 7); got != "hello…" {
		t.Fatalf("TruncateEllipsis = %q, want hello…", got)
	}
	if got := SplitLines("a\r\nb\nc\rd\n"); !reflect.DeepEqual(got, []string{"a", "b", "c", "d"}) {
		t.Fatalf("SplitLines = %#v", got)
	}
	if got := SplitLines(""); got != nil {
		t.Fatalf("SplitLines('') = %#v, want nil", got)
	}
	if got := StripANSI("\x1b[32mok\x1b[0m \x1b]0;title\x07\x1b(B!"); got != "ok !" {
		t.Fatalf("StripANSI = %q, want 'ok !'", got)
	}
	if got := DispWidth("abc你好"); got != 7 {
		t.Fatalf("DispWidth('abc你好') = %d, want 7", got)
	}
	if got := HTTPToWSURL("https://example.com/a"); got != "wss://example.com/a" {
		t.Fatalf("HTTPToWSURL = %q", got)
	}
	if got := HTTPToWSURL("http://127.0.0.1:17830"); got != "ws://127.0.0.1:17830" {
		t.Fatalf("HTTPToWSURL = %q", got)
	}
}

func TestAtomicWriteFileAndPIDAlive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nested", "data.txt")
	if err := AtomicWriteFile(p, []byte("hello\n"), 0o600, 0o700); err != nil {
		t.Fatalf("AtomicWriteFile: %v", err)
	}
	got, err := os.ReadFile(p)
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("ReadFile = %q, %v", string(got), err)
	}
	if !PIDAlive(os.Getpid()) {
		t.Fatal("PIDAlive(self) = false")
	}
	if PIDAlive(0) || PIDAlive(-1) {
		t.Fatal("PIDAlive(<=0) should be false")
	}
	if PIDMatchesProcess(99999999, "curia") {
		t.Fatal("PIDMatchesProcess(nonexistent) should be false")
	}
	if !PIDMatchesProcess(os.Getpid(), "util") {
		t.Fatal("PIDMatchesProcess(self, 'util') should be true")
	}
	if PIDMatchesProcess(os.Getpid(), "definitely-not-this-process-token-xyz") {
		t.Fatal("PIDMatchesProcess(self, mismatch) should be false")
	}
}

func TestHTTPSecurityHelpers(t *testing.T) {
	for _, good := range []string{"127.0.0.1", "localhost:17830", "[::1]:8080", "[::1]"} {
		if !IsAllowedHost(good, nil) {
			t.Errorf("IsAllowedHost(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", "evil.com", "127.0.0.1:99999", "localhost/x", "[::1]:abc"} {
		if IsAllowedHost(bad, nil) {
			t.Errorf("IsAllowedHost(%q) = true, want false", bad)
		}
	}
	if !IsAllowedHost("curia.lan:17830", NormalizeAllowedHosts([]string{"curia.lan:17830", "*"})) {
		t.Fatal("expected normalized extra host to be allowed")
	}
	if !IsAllowedLoopbackOrigin("http://127.0.0.1:5173") {
		t.Fatal("expected loopback http origin allowed")
	}
	if IsAllowedLoopbackOrigin("https://127.0.0.1:5173") || IsAllowedLoopbackOrigin("http://evil.com") || IsAllowedLoopbackOrigin("http://127.0.0.1:99999") {
		t.Fatal("unexpected loopback origin accepted")
	}
	if !IsStrictSameOrigin("http://127.0.0.1:17830", "127.0.0.1:17830", nil) {
		t.Fatal("expected exact same-origin accepted")
	}
	if IsStrictSameOrigin("http://127.0.0.1:5173", "127.0.0.1:17830", nil) {
		t.Fatal("expected cross-port loopback origin rejected under strict same-origin")
	}
	for _, good := range []string{"tauri://localhost", "http://tauri.localhost", "https://tauri.localhost"} {
		if !IsAllowedTauriOrigin(good) {
			t.Errorf("IsAllowedTauriOrigin(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", "tauri://evil.com", "tauri://localhost:1234", "tauri://localhost/x", "http://tauri.localhost.evil.com"} {
		if IsAllowedTauriOrigin(bad) {
			t.Errorf("IsAllowedTauriOrigin(%q) = true, want false", bad)
		}
	}
	if !VerifyTokenConstantTime("secret-token", "secret-token") || VerifyTokenConstantTime("", "") {
		t.Fatal("VerifyTokenConstantTime mismatch")
	}

	rr := httptest.NewRecorder()
	WriteJSON(rr, http.StatusCreated, map[string]any{"ok": true})
	if rr.Code != http.StatusCreated || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected WriteJSON response: code=%d headers=%v", rr.Code, rr.Header())
	}
}
