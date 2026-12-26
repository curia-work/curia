package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunUIHelpAndInvalidFlags(t *testing.T) {
	if code := Run([]string{"curia", "ui", "--help"}); code != 0 {
		t.Fatalf("expected exit 0 for curia ui --help, got %d", code)
	}
	if code := Run([]string{"curia", "ui", "--port", "99999"}); code != 2 {
		t.Fatalf("expected exit 2 for invalid port, got %d", code)
	}
	if code := Run([]string{"curia", "ui", "--dist-dir", "/nonexistent/curia/ui/dir"}); code != 2 {
		t.Fatalf("expected exit 2 for missing dist-dir, got %d", code)
	}
}

func TestServeUINoOpenAndGracefulShutdown(t *testing.T) {
	distDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(distDir, "index.html"), []byte("<!doctype html><title>Curia UI Test</title>"), 0o644)
	_ = os.WriteFile(filepath.Join(distDir, "manifest.webmanifest"), []byte(`{"name":"Curia Workbench","display":"standalone"}`), 0o644)

	storageDir := t.TempDir()
	curiaHome := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout bytes.Buffer
	listenCh := make(chan string, 1)
	doneCh := make(chan error, 1)

	go func() {
		doneCh <- serveUI(ctx, uiOptions{
			Host:         "127.0.0.1",
			Port:         0,
			PortExplicit: true,
			NoOpen:       true,
			DaemonURL:    "http://127.0.0.1:17888",
			DistDir:      distDir,
			StorageDir:   storageDir,
			CuriaHome:    curiaHome,
			Out:          &stdout,
			ErrOut:       io.Discard,
			OnListening: func(u string) {
				listenCh <- u
			},
		})
	}()

	var baseURL string
	select {
	case baseURL = <-listenCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for curia ui to start listening")
	}

	// 1. Index page
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Curia UI Test") {
		t.Fatalf("unexpected GET / (%d): %s", resp.StatusCode, string(body))
	}

	// 2. PWA manifest
	mResp, err := http.Get(baseURL + "/manifest.webmanifest")
	if err != nil {
		t.Fatalf("GET /manifest.webmanifest failed: %v", err)
	}
	mBody, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK || !strings.Contains(string(mBody), `"standalone"`) {
		t.Fatalf("unexpected manifest (%d): %s", mResp.StatusCode, string(mBody))
	}

	// 3. Workbench servers API & daemon-url override
	sResp, err := http.Get(baseURL + "/api/v1/workbench/servers")
	if err != nil {
		t.Fatalf("GET /api/v1/workbench/servers failed: %v", err)
	}
	var payload struct {
		Profiles []struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"profiles"`
	}
	if err := json.NewDecoder(sResp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode servers response: %v", err)
	}
	_ = sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK || len(payload.Profiles) == 0 || payload.Profiles[0].URL != "http://127.0.0.1:17888" {
		t.Fatalf("unexpected servers payload: %+v", payload)
	}

	// 4. Graceful shutdown
	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("serveUI returned error on graceful shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for curia ui graceful shutdown")
	}
}

func TestServeUINonLoopbackRequiresAuthToken(t *testing.T) {
	// 1. Non-loopback host without AuthToken must be rejected immediately.
	err := serveUI(context.Background(), uiOptions{
		Host:         "0.0.0.0",
		Port:         0,
		PortExplicit: true,
		NoOpen:       true,
		StorageDir:   t.TempDir(),
		CuriaHome:    t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "auth-token") {
		t.Fatalf("expected non-loopback bind without AuthToken to fail, got: %v", err)
	}

	// 2. Non-loopback host WITH AuthToken starts and enforces Bearer auth + Host check.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	listenCh := make(chan string, 1)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- serveUI(ctx, uiOptions{
			Host:         "0.0.0.0",
			Port:         0,
			PortExplicit: true,
			AuthToken:    "lan-secret-123",
			NoOpen:       true,
			StorageDir:   t.TempDir(),
			CuriaHome:    t.TempDir(),
			OnListening: func(u string) {
				listenCh <- u
			},
		})
	}()

	var baseURL string
	select {
	case baseURL = <-listenCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for non-loopback serveUI")
	}

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}

	// Unauthenticated API call returns 401
	unauthResp, err := client.Get(baseURL + "/api/v1/workbench/info")
	if err != nil {
		t.Fatalf("GET info failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, unauthResp.Body)
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth token, got %d", unauthResp.StatusCode)
	}

	// Illegal Host header rejected with 403 (DNS Rebinding protection)
	badHostReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/workbench/info", nil)
	badHostReq.Host = "evil.example.com"
	badHostReq.Header.Set("Authorization", "Bearer lan-secret-123")
	badHostResp, err := client.Do(badHostReq)
	if err != nil {
		t.Fatalf("bad host GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, badHostResp.Body)
	_ = badHostResp.Body.Close()
	if badHostResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for bad Host header, got %d", badHostResp.StatusCode)
	}

	// Authenticated API call returns 200
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/workbench/info", nil)
	req.Header.Set("Authorization", "Bearer lan-secret-123")
	authResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("authenticated GET info failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, authResp.Body)
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid auth token, got %d", authResp.StatusCode)
	}

	client.CloseIdleConnections()

	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("serveUI returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}
}
