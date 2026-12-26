package workbench

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/remote"
	"golang.org/x/crypto/ssh"
)

// ---------- ServerStore & Local Daemon Detection Tests ----------

func TestServerStoreDualFormatAndAtomic0600(t *testing.T) {
	home := t.TempDir()
	storage := t.TempDir()

	// Seed daemon.json & daemon.token for default profile fallback
	if err := os.WriteFile(filepath.Join(home, "daemon.json"), []byte(`{"host":"127.0.0.1","port":18999,"pid":4242}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "daemon.token"), []byte("tok-secret-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	store := NewServerStore(storage, home)

	// 1. Missing servers.json -> falls back to default local daemon profile
	def := store.List()
	if len(def) != 1 || def[0].ID != "local" || def[0].URL != "http://127.0.0.1:18999" || def[0].Token != "tok-secret-123" {
		t.Fatalf("unexpected default profiles: %+v", def)
	}

	// 2. Legacy object wrapper format: {"profiles": [...]}
	objJSON := `{
		"profiles": [
			{"id": "prod-1", "name": "Prod One", "kind": "ssh", "ssh": {"hostName": "10.0.0.10", "user": "dev", "port": 2222}},
			{"id": "", "name": "Invalid Missing ID", "kind": "local"}
		]
	}`
	if err := os.WriteFile(filepath.Join(storage, "servers.json"), []byte(objJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	fromObj := store.List()
	if len(fromObj) != 1 || fromObj[0].ID != "prod-1" || fromObj[0].SSH == nil || fromObj[0].SSH.Port != 2222 {
		t.Fatalf("object format parse mismatch: %+v", fromObj)
	}

	// 3. Save (upsert) + verify array persistence & 0600 permissions
	saved, err := store.Save(ServerProfile{
		ID:   "direct-1",
		Name: "Direct Box",
		Kind: "direct_url",
		URL:  "http://127.0.0.1:17830",
	})
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}
	if len(saved) != 2 {
		t.Fatalf("expected 2 profiles after save, got %d", len(saved))
	}
	st, err := os.Stat(filepath.Join(storage, "servers.json"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("expected servers.json mode 0600, got %o", st.Mode().Perm())
	}

	// Update existing entry in place
	saved, err = store.Save(ServerProfile{
		ID:   "direct-1",
		Name: "Direct Box Renamed",
		Kind: "direct_url",
		URL:  "http://127.0.0.1:17831",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || saved[1].Name != "Direct Box Renamed" {
		t.Fatalf("upsert failed: %+v", saved)
	}

	// 4. active-server.json read/write/clear & 0600
	if got := store.GetActiveServerID(); got != "" {
		t.Fatalf("expected empty active server id, got %q", got)
	}
	if err := store.SetActiveServerID("direct-1"); err != nil {
		t.Fatal(err)
	}
	if got := store.GetActiveServerID(); got != "direct-1" {
		t.Fatalf("expected direct-1, got %q", got)
	}
	ast, err := os.Stat(filepath.Join(storage, "active-server.json"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && ast.Mode().Perm() != 0o600 {
		t.Fatalf("expected active-server.json mode 0600, got %o", ast.Mode().Perm())
	}

	// Removing active server clears active-server.json
	afterRem, err := store.Remove("direct-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(afterRem) != 1 || afterRem[0].ID != "prod-1" {
		t.Fatalf("unexpected profiles after remove: %+v", afterRem)
	}
	if got := store.GetActiveServerID(); got != "" {
		t.Fatalf("expected active server id cleared on remove, got %q", got)
	}

	// "all" clears active-server.json
	_ = store.SetActiveServerID("prod-1")
	if err := store.SetActiveServerID("all"); err != nil {
		t.Fatal(err)
	}
	if got := store.GetActiveServerID(); got != "" {
		t.Fatalf("expected 'all' to clear active server id, got %q", got)
	}
}

func TestResolveInitialProfile(t *testing.T) {
	f := false
	tr := true
	profiles := []ServerProfile{
		{ID: "ssh-1", Name: "SSH 1", Kind: "ssh", AutoConnect: &tr},
		{ID: "local", Name: "Local", Kind: "local", AutoConnect: &tr},
		{ID: "disabled", Name: "Disabled", Kind: "direct_url", AutoConnect: &f},
	}

	if got := ResolveInitialProfile(profiles, "ssh-1"); got == nil || got.ID != "ssh-1" {
		t.Fatalf("preferred active id mismatch: %+v", got)
	}
	if got := ResolveInitialProfile(profiles, "all"); got == nil || got.ID != "local" {
		t.Fatalf("expected local autoConnect profile, got %+v", got)
	}
	if got := ResolveInitialProfile(nil, ""); got != nil {
		t.Fatalf("expected nil for empty profiles")
	}
}

// ---------- OpenSSH Host Discovery & Security Tests ----------

func TestParseSSHHostEntriesWithIncludeAndWildcards(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	confD := filepath.Join(sshDir, "config.d")
	if err := os.MkdirAll(confD, 0o700); err != nil {
		t.Fatal(err)
	}
	incContent := `
Host gpu-box
  HostName 10.20.30.40
  Port 2202
  ProxyJump bastion
`
	if err := os.WriteFile(filepath.Join(confD, "10-gpu.conf"), []byte(incContent), 0o600); err != nil {
		t.Fatal(err)
	}
	mainConfig := `
Include config.d/*.conf

Host bastion
  HostName bastion.example.com
  User ops

Host *.internal !bastion
  User corpuser
  ForwardAgent yes

Host app-01.internal
  HostName 10.0.1.5

Host *
  User defaultuser
  IdentityFile ~/.ssh/id_ed25519
  ServerAliveInterval 30
`
	entries := ParseSSHHostEntries(mainConfig, sshDir, home)
	if len(entries) != 3 {
		t.Fatalf("expected 3 concrete hosts, got %d: %+v", len(entries), entries)
	}

	byAlias := map[string]SSHHostEntry{}
	for _, e := range entries {
		byAlias[e.Alias] = e
	}

	gpu := byAlias["gpu-box"]
	if gpu.HostName != "10.20.30.40" || gpu.Port != 2202 || gpu.User != "defaultuser" {
		t.Fatalf("unexpected gpu-box: %+v", gpu)
	}
	if len(gpu.ProxyJump) != 1 || gpu.ProxyJump[0].Host != "bastion" {
		t.Fatalf("expected ProxyJump bastion, got %+v", gpu.ProxyJump)
	}
	if len(gpu.IdentityFiles) != 1 || !strings.HasSuffix(gpu.IdentityFiles[0], filepath.Join(".ssh", "id_ed25519")) {
		t.Fatalf("expected expanded IdentityFile, got %+v", gpu.IdentityFiles)
	}

	app := byAlias["app-01.internal"]
	if app.User != "corpuser" || app.ForwardAgent == nil || !*app.ForwardAgent {
		t.Fatalf("expected wildcard inheritance for app-01.internal: %+v", app)
	}
}

func TestBuildRemoteHomeShellExprSecurity(t *testing.T) {
	if _, err := BuildRemoteHomeShellExpr("/tmp/bad\nrm -rf /"); err == nil {
		t.Fatal("expected error for newline injection")
	}
	if _, err := BuildRemoteHomeShellExpr("/tmp/bad\x00x"); err == nil {
		t.Fatal("expected error for NUL byte")
	}
	expr, err := BuildRemoteHomeShellExpr("$HOME/.curia; touch /tmp/pwned")
	if err != nil {
		t.Fatal(err)
	}
	if expr != `"$HOME"/'.curia; touch /tmp/pwned'` {
		t.Fatalf("unexpected shell expr: %s", expr)
	}
}

// ---------- Embedded SSH Server Port-Forwarding Tunnel Test ----------

type testSSHForwardServer struct {
	addr         string
	hostKey      ssh.PublicKey
	clientSigner ssh.Signer
	remotePort   int
	remoteToken  string
	ln           net.Listener
	wg           sync.WaitGroup
}

func startTestSSHForwardServer(t *testing.T, backendPort int, remoteToken string) *testSSHForwardServer {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}
	sshClientPub, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, pub ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(pub.Marshal(), sshClientPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv := &testSSHForwardServer{
		addr:         ln.Addr().String(),
		hostKey:      hostSigner.PublicKey(),
		clientSigner: clientSigner,
		remotePort:   backendPort,
		remoteToken:  remoteToken,
		ln:           ln,
	}

	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			rawConn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.wg.Add(1)
			go func(c net.Conn) {
				defer srv.wg.Done()
				defer c.Close()
				sconn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer sconn.Close()

				go func() {
					for req := range reqs {
						if req.Type == "keepalive@openssh.com" || req.Type == "keepalive@curia.work" {
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							continue
						}
						if req.WantReply {
							_ = req.Reply(false, nil)
						}
					}
				}()

				for newChan := range chans {
					switch newChan.ChannelType() {
					case "session":
						ch, chReqs, err := newChan.Accept()
						if err != nil {
							continue
						}
						go func(ch ssh.Channel, chReqs <-chan *ssh.Request) {
							defer ch.Close()
							for req := range chReqs {
								if req.Type == "exec" {
									_ = req.Reply(true, nil)
									_, _ = fmt.Fprintf(ch, "%d\n%s\n", srv.remotePort, srv.remoteToken)
									var rc [4]byte
									binary.BigEndian.PutUint32(rc[:], 0)
									_, _ = ch.SendRequest("exit-status", false, rc[:])
									return
								}
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
							}
						}(ch, chReqs)

					case "direct-tcpip":
						var d struct {
							DestAddr   string
							DestPort   uint32
							OriginAddr string
							OriginPort uint32
						}
						if err := ssh.Unmarshal(newChan.ExtraData(), &d); err != nil {
							_ = newChan.Reject(ssh.Prohibited, "bad payload")
							continue
						}
						target, err := net.Dial("tcp", net.JoinHostPort(d.DestAddr, strconv.Itoa(int(d.DestPort))))
						if err != nil {
							_ = newChan.Reject(ssh.ConnectionFailed, err.Error())
							continue
						}
						ch, chReqs, err := newChan.Accept()
						if err != nil {
							_ = target.Close()
							continue
						}
						go ssh.DiscardRequests(chReqs)
						go func() {
							defer target.Close()
							defer ch.Close()
							var wg sync.WaitGroup
							wg.Add(2)
							go func() { defer wg.Done(); _, _ = io.Copy(target, ch) }()
							go func() { defer wg.Done(); _, _ = io.Copy(ch, target) }()
							wg.Wait()
						}()

					default:
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
					}
				}
			}(rawConn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})
	return srv
}

func TestSSHTunnelManagerEndToEndForwarding(t *testing.T) {
	// Start a mock remote daemon HTTP server on loopback
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"ok":true,"auth":%q}`, r.Header.Get("Authorization"))
			return
		}
		http.NotFound(w, r)
	}))
	defer backend.Close()
	backendAddr := backend.Listener.Addr().(*net.TCPAddr)

	sshSrv := startTestSSHForwardServer(t, backendAddr.Port, "remote-daemon-tok")
	sshAddr := sshSrv.ln.Addr().(*net.TCPAddr)

	mgr := NewSSHTunnelManager(SSHTunnelManagerOptions{
		HomeDir: t.TempDir(),
		DialOptions: remote.DialOptions{
			DisableSSHAgent:  true,
			ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.clientSigner)},
			HostKeyCallback:  ssh.FixedHostKey(sshSrv.hostKey),
		},
	})
	defer mgr.DisconnectAll()

	profile := ServerProfile{
		ID:   "srv-gpu",
		Name: "GPU Box",
		Kind: "ssh",
		SSH: &SSHProfileConfig{
			HostName: "127.0.0.1",
			Port:     sshAddr.Port,
			User:     "tester",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := mgr.Connect(ctx, profile)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !res.Connected || res.RemotePort != backendAddr.Port || res.Token != "remote-daemon-tok" {
		t.Fatalf("unexpected connect result: %+v", res)
	}

	// Verify real HTTP traffic flows through the SSH local loopback forwarder!
	req, _ := http.NewRequest(http.MethodGet, res.LocalURL+"/api/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+res.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP through SSH tunnel failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Bearer remote-daemon-tok") {
		t.Fatalf("unexpected proxied response (%d): %s", resp.StatusCode, string(body))
	}

	// Verify reuse of live tunnel
	res2, err := mgr.Connect(ctx, profile)
	if err != nil || res2.LocalURL != res.LocalURL {
		t.Fatalf("expected tunnel reuse, got %+v err=%v", res2, err)
	}

	// Verify Probe reports alive
	probe := mgr.Probe(ctx, "srv-gpu")
	if !probe.Alive || probe.LocalURL != res.LocalURL {
		t.Fatalf("expected live probe, got %+v", probe)
	}
	if list := mgr.ListTunnels(); len(list) != 1 || list[0].ServerID != "srv-gpu" {
		t.Fatalf("unexpected ListTunnels: %+v", list)
	}

	// Disconnect and verify tunnel is torn down
	if !mgr.Disconnect("srv-gpu") {
		t.Fatal("expected Disconnect to return true")
	}
	if probeAfter := mgr.Probe(ctx, "srv-gpu"); probeAfter.Alive {
		t.Fatalf("expected probe Alive=false after disconnect: %+v", probeAfter)
	}
}

// ---------- Voice Service Tests ----------

func TestVoiceConfigAndTranscription(t *testing.T) {
	home := t.TempDir()
	vs := NewVoiceService(home)
	defer vs.Close()

	// Mock local OpenAI-compatible transcription server
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer sk-fail-secret-key-9999" {
			http.Error(w, "invalid key sk-fail-secret-key-9999", http.StatusUnauthorized)
			return
		}
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lang := r.FormValue("language")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"text":"hello curia %s"}`, lang)
	}))
	defer sttSrv.Close()

	enabled := true
	mode := "local"
	lang := "zh"
	ep := sttSrv.URL
	apiKey := "sk-fail-secret-key-9999"

	pub, err := vs.Store.Save(VoiceSettingsUpdate{
		Enabled:       &enabled,
		Mode:          &mode,
		Language:      &lang,
		LocalEndpoint: &ep,
		APIEndpoint:   &ep,
		APIKey:        &apiKey,
	})
	if err != nil {
		t.Fatalf("save voice settings: %v", err)
	}
	if !pub.Enabled || !pub.HasAPIKey || pub.APIKeyMask != "sk-••••9999" {
		t.Fatalf("unexpected public voice settings: %+v", pub)
	}

	audioB64 := base64.StdEncoding.EncodeToString([]byte("RIFFmockwavdata"))
	res := vs.Transcribe(context.Background(), VoiceTranscribeRequest{
		AudioBase64: audioB64,
		MimeType:    "audio/wav",
	})
	if !res.OK || res.Text != "hello curia zh" || res.Engine != "local_endpoint" {
		t.Fatalf("unexpected local_endpoint transcribe result: %+v", res)
	}

	// Verify Cloud API error redacts API key
	resAPI := vs.Transcribe(context.Background(), VoiceTranscribeRequest{
		AudioBase64: audioB64,
		MimeType:    "audio/wav",
		Mode:        "api",
	})
	if resAPI.OK || strings.Contains(resAPI.Error, apiKey) || !strings.Contains(resAPI.Error, "[REDACTED]") {
		t.Fatalf("expected API key redaction in error, got: %+v", resAPI)
	}
}

// ---------- Embedded UI, SPA Routing, Security Headers & HTTP Handler Tests ----------

func TestUIHandlerEmbeddedAndExternalDistDir(t *testing.T) {
	// 1. Default embedded placeholder
	embHandler := NewUIHandler(UIHandlerOptions{})

	rec := httptest.NewRecorder()
	embHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Curia Workbench") {
		t.Fatalf("embedded root failed (%d): %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("X-Frame-Options") != "DENY" ||
		rec.Header().Get("Referrer-Policy") != "no-referrer" ||
		!strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("missing security headers: %+v", rec.Header())
	}

	// Built-in manifest fallback
	recManifest := httptest.NewRecorder()
	embHandler.ServeHTTP(recManifest, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/manifest.webmanifest", nil))
	if recManifest.Code != http.StatusOK || !strings.Contains(recManifest.Header().Get("Content-Type"), "application/manifest+json") {
		t.Fatalf("manifest fallback failed (%d): %s", recManifest.Code, recManifest.Header().Get("Content-Type"))
	}

	// 2. External DistDir override with SPA routing
	distDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(distDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(distDir, "index.html"), []byte("<!doctype html><title>Custom Dist</title>"), 0o644)
	_ = os.WriteFile(filepath.Join(distDir, "assets", "app.1234.js"), []byte("console.log('ok');"), 0o644)
	_ = os.WriteFile(filepath.Join(distDir, "manifest.webmanifest"), []byte(`{"name":"Curia PWA"}`), 0o644)

	extHandler := NewUIHandler(UIHandlerOptions{DistDir: distDir})
	if c, ok := extHandler.(io.Closer); ok {
		defer c.Close()
	}

	// SPA deep route -> index.html
	rSPA := httptest.NewRecorder()
	extHandler.ServeHTTP(rSPA, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/sessions/secretary", nil))
	if rSPA.Code != http.StatusOK || !strings.Contains(rSPA.Body.String(), "Custom Dist") {
		t.Fatalf("SPA fallback failed (%d): %s", rSPA.Code, rSPA.Body.String())
	}

	// Hashed asset -> immutable cache header
	rAsset := httptest.NewRecorder()
	extHandler.ServeHTTP(rAsset, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/assets/app.1234.js", nil))
	if rAsset.Code != http.StatusOK || !strings.Contains(rAsset.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("asset serving failed (%d): cache=%q", rAsset.Code, rAsset.Header().Get("Cache-Control"))
	}

	// Missing asset & missing API path -> 404 (not SPA fallback)
	rMissAsset := httptest.NewRecorder()
	extHandler.ServeHTTP(rMissAsset, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/assets/nope.js", nil))
	if rMissAsset.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing asset, got %d", rMissAsset.Code)
	}
	rMissAPI := httptest.NewRecorder()
	extHandler.ServeHTTP(rMissAPI, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/api/v1/unknown", nil))
	if rMissAPI.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for /api/* path, got %d", rMissAPI.Code)
	}
}

func TestWorkbenchHTTPHandlerEndpointsAndOriginSecurity(t *testing.T) {
	home := t.TempDir()
	storage := t.TempDir()
	sshCfgPath := filepath.Join(t.TempDir(), "config")
	_ = os.WriteFile(sshCfgPath, []byte("Host alpha\n  HostName 10.1.2.3\n  User dev\n"), 0o600)

	var openedURL string
	svc := NewService(ServiceOptions{
		CuriaHome:  home,
		StorageDir: storage,
		DaemonURL:  "http://127.0.0.1:17899",
		Version:    "test-3a",
		TunnelOptions: SSHTunnelManagerOptions{
			SSHConfigPath: sshCfgPath,
			HomeDir:       home,
		},
		OpenExternalFn: func(u string) error {
			openedURL = u
			return nil
		},
	})
	defer svc.Close()

	h := svc.FullHandler()

	newJSONReq := func(method, target, body string) *http.Request {
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, "http://127.0.0.1:17831"+target, rdr)
		if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
			req.Header.Set("Content-Type", "application/json")
		}
		return req
	}

	// 1. Reject cross-site non-loopback Origin
	badReq := newJSONReq(http.MethodGet, "/api/v1/workbench/servers", "")
	badReq.Header.Set("Origin", "https://evil.example.com")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback origin, got %d", badRec.Code)
	}

	// 2. Allow loopback Origin + CORS preflight
	optReq := newJSONReq(http.MethodOptions, "/api/v1/workbench/servers", "")
	optReq.Header.Set("Origin", "http://127.0.0.1:17831")
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusNoContent || optRec.Header().Get("Access-Control-Allow-Origin") != "http://127.0.0.1:17831" {
		t.Fatalf("unexpected preflight response: %d %+v", optRec.Code, optRec.Header())
	}

	// 3. Info & local daemon override
	infoRec := httptest.NewRecorder()
	h.ServeHTTP(infoRec, newJSONReq(http.MethodGet, "/api/v1/workbench/info", ""))
	if infoRec.Code != http.StatusOK || !strings.Contains(infoRec.Body.String(), `"mode":"workbench-go"`) {
		t.Fatalf("unexpected info response (%d): %s", infoRec.Code, infoRec.Body.String())
	}

	// 4. Save, list, connect, delete server
	saveBody := `{"id":"srv-1","name":"Staging","kind":"direct_url","url":"http://127.0.0.1:17830","token":"t1"}`
	saveRec := httptest.NewRecorder()
	h.ServeHTTP(saveRec, newJSONReq(http.MethodPost, "/api/v1/workbench/servers", saveBody))
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save server failed (%d): %s", saveRec.Code, saveRec.Body.String())
	}

	connRec := httptest.NewRecorder()
	h.ServeHTTP(connRec, newJSONReq(http.MethodPost, "/api/v1/workbench/servers/connect", saveBody))
	if connRec.Code != http.StatusOK || !strings.Contains(connRec.Body.String(), `"wsBaseUrl":"ws://127.0.0.1:17830"`) {
		t.Fatalf("connect server failed (%d): %s", connRec.Code, connRec.Body.String())
	}

	// 5. SSH hosts endpoint
	sshRec := httptest.NewRecorder()
	h.ServeHTTP(sshRec, newJSONReq(http.MethodGet, "/api/v1/workbench/ssh-hosts", ""))
	var sshResp struct {
		Hosts []SSHHostEntry `json:"hosts"`
	}
	if err := json.Unmarshal(sshRec.Body.Bytes(), &sshResp); err != nil || len(sshResp.Hosts) != 1 || sshResp.Hosts[0].Alias != "alpha" {
		t.Fatalf("unexpected ssh-hosts response (%d): %s", sshRec.Code, sshRec.Body.String())
	}

	// 6. open-external allows https and rejects file://
	okExtRec := httptest.NewRecorder()
	h.ServeHTTP(okExtRec, newJSONReq(http.MethodPost, "/api/v1/workbench/open-external", `{"url":"https://curia.work"}`))
	if okExtRec.Code != http.StatusOK || openedURL != "https://curia.work" {
		t.Fatalf("open-external failed (%d) opened=%q", okExtRec.Code, openedURL)
	}
	badExtRec := httptest.NewRecorder()
	h.ServeHTTP(badExtRec, newJSONReq(http.MethodPost, "/api/v1/workbench/open-external", `{"url":"file:///etc/passwd"}`))
	if badExtRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for file:// URL, got %d", badExtRec.Code)
	}
}

// ---------- Security & Concurrency Regression Tests (PR #4 Review) ----------

func TestHostValidationCSRFAndAuthToken(t *testing.T) {
	svc := NewService(ServiceOptions{
		CuriaHome:    t.TempDir(),
		StorageDir:   t.TempDir(),
		AuthToken:    "super-secret-token-42",
		AllowedHosts: []string{"192.168.50.10"},
	})
	defer svc.Close()
	h := svc.FullHandler()

	// 1. Illegal Host headers rejected on BOTH UI and API (DNS Rebinding protection)
	badHosts := []string{
		"evil.example.com",
		"evil.example.com:17831",
		"127.0.0.1.evil.com:17831",
		"localhost.evil.com",
		"127.0.0.1@evil.com",
		"[::1]:badport",
		"",
	}
	for _, badHost := range badHosts {
		for _, path := range []string{"/", "/api/v1/workbench/info"} {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831"+path, nil)
			req.Host = badHost
			req.Header.Set("Authorization", "Bearer super-secret-token-42")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for Host %q on %s, got %d (%s)", badHost, path, rec.Code, rec.Body.String())
			}
		}
	}

	// 2. Valid loopback & explicitly configured Hosts accepted
	goodHosts := []string{
		"127.0.0.1",
		"127.0.0.1:17831",
		"localhost",
		"LOCALHOST:17831",
		"[::1]",
		"[::1]:17831",
		"192.168.50.10:17831",
	}
	for _, goodHost := range goodHosts {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/api/v1/workbench/info", nil)
		req.Host = goodHost
		req.Header.Set("Authorization", "Bearer super-secret-token-42")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for allowed Host %q, got %d (%s)", goodHost, rec.Code, rec.Body.String())
		}
	}

	// 3. AuthToken enforcement (constant-time compare)
	noAuthReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/api/v1/workbench/info", nil)
	noAuthRec := httptest.NewRecorder()
	h.ServeHTTP(noAuthRec, noAuthReq)
	if noAuthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", noAuthRec.Code)
	}
	wrongAuthReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/api/v1/workbench/info", nil)
	wrongAuthReq.Header.Set("Authorization", "Bearer wrong-token")
	wrongAuthRec := httptest.NewRecorder()
	h.ServeHTTP(wrongAuthRec, wrongAuthReq)
	if wrongAuthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", wrongAuthRec.Code)
	}

	// 4. CSRF protections on write operations (unauthenticated local service)
	localSvc := NewService(ServiceOptions{
		CuriaHome:  t.TempDir(),
		StorageDir: t.TempDir(),
	})
	defer localSvc.Close()
	lh := localSvc.FullHandler()

	// 4a. Sec-Fetch-Site: cross-site rejected on write methods even with JSON content-type
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req := httptest.NewRequest(method, "http://127.0.0.1:17831/api/v1/workbench/servers", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		lh.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-site %s, got %d", method, rec.Code)
		}
	}

	// 4b. Simple form Content-Type or missing Content-Type without custom header rejected
	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data"} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:17831/api/v1/workbench/servers", strings.NewReader(`{"id":"x","name":"X","kind":"local"}`))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		rec := httptest.NewRecorder()
		lh.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for write with Content-Type %q, got %d", ct, rec.Code)
		}
	}

	// 4c. Legitimate JSON Content-Type (with charset) and custom CSRF header accepted; no double PathUnescape
	saveReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:17831/api/v1/workbench/servers",
		strings.NewReader(`{"id":"srv%1","name":"Percent","kind":"local"}`))
	saveReq.Header.Set("Content-Type", "application/json; charset=utf-8")
	saveRec := httptest.NewRecorder()
	lh.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for JSON write, got %d (%s)", saveRec.Code, saveRec.Body.String())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:17831/api/v1/workbench/servers/srv%251", nil)
	delReq.Header.Set("X-Curia-CSRF", "1")
	delRec := httptest.NewRecorder()
	lh.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK || strings.Contains(delRec.Body.String(), `"srv%1"`) {
		t.Fatalf("expected 200 and srv%%1 removed without double unescape, got %d (%s)", delRec.Code, delRec.Body.String())
	}

	// 5. StrictSameOrigin rejects cross-port loopback Origins while permitting exact same-origin.
	strictSvc := NewService(ServiceOptions{
		CuriaHome:        t.TempDir(),
		StorageDir:       t.TempDir(),
		AuthToken:        "strict-tok-99",
		StrictSameOrigin: true,
	})
	defer strictSvc.Close()
	sh := strictSvc.Handler()

	crossPortReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17830/api/v1/workbench/servers/local", nil)
	crossPortReq.Header.Set("Origin", "http://127.0.0.1:5173")
	crossPortReq.Header.Set("Authorization", "Bearer strict-tok-99")
	crossPortRec := httptest.NewRecorder()
	sh.ServeHTTP(crossPortRec, crossPortReq)
	if crossPortRec.Code != http.StatusForbidden || crossPortRec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("expected 403 and no ACAO for cross-port origin, got %d hdr=%q", crossPortRec.Code, crossPortRec.Header().Get("Access-Control-Allow-Origin"))
	}

	sameOrigReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17830/api/v1/workbench/info", nil)
	sameOrigReq.Header.Set("Origin", "http://127.0.0.1:17830")
	sameOrigReq.Header.Set("Authorization", "Bearer strict-tok-99")
	sameOrigRec := httptest.NewRecorder()
	sh.ServeHTTP(sameOrigRec, sameOrigReq)
	if sameOrigRec.Code != http.StatusOK || sameOrigRec.Header().Get("Access-Control-Allow-Origin") != "http://127.0.0.1:17830" {
		t.Fatalf("expected 200 for exact same-origin, got %d hdr=%q", sameOrigRec.Code, sameOrigRec.Header().Get("Access-Control-Allow-Origin"))
	}

	// 6. Tauri WebView cross-site writes:
	//    Allowed ONLY when Origin is canonical Tauri origin AND AuthToken is configured & verified.
	for _, tauriOrigin := range []string{"tauri://localhost", "http://tauri.localhost", "https://tauri.localhost"} {
		// 6a. Valid Tauri Origin + valid Bearer + Sec-Fetch-Site: cross-site -> 200 OK
		postReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:17830/api/v1/workbench/servers",
			strings.NewReader(`{"id":"tauri-srv","name":"Tauri","kind":"local"}`))
		postReq.Header.Set("Origin", tauriOrigin)
		postReq.Header.Set("Authorization", "Bearer strict-tok-99")
		postReq.Header.Set("Content-Type", "application/json")
		postReq.Header.Set("Sec-Fetch-Site", "cross-site")
		postRec := httptest.NewRecorder()
		sh.ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusOK {
			t.Fatalf("expected 200 for authenticated Tauri %q cross-site POST, got %d (%s)", tauriOrigin, postRec.Code, postRec.Body.String())
		}
		if got := postRec.Header().Get("Access-Control-Allow-Origin"); got != tauriOrigin {
			t.Fatalf("expected ACAO=%q, got %q", tauriOrigin, got)
		}

		// 6b. Valid Tauri Origin + missing Bearer + Sec-Fetch-Site: cross-site -> 401 Unauthorized
		noTokReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:17830/api/v1/workbench/servers",
			strings.NewReader(`{"id":"tauri-srv","name":"Tauri","kind":"local"}`))
		noTokReq.Header.Set("Origin", tauriOrigin)
		noTokReq.Header.Set("Content-Type", "application/json")
		noTokReq.Header.Set("Sec-Fetch-Site", "cross-site")
		noTokRec := httptest.NewRecorder()
		sh.ServeHTTP(noTokRec, noTokReq)
		if noTokRec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unauthenticated Tauri %q cross-site POST, got %d", tauriOrigin, noTokRec.Code)
		}

		// 6c. Valid Tauri Origin + unauthenticated service (AuthToken == "") + Sec-Fetch-Site: cross-site -> 403 Forbidden
		unauthSvcReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:17831/api/v1/workbench/servers",
			strings.NewReader(`{"id":"tauri-srv","name":"Tauri","kind":"local"}`))
		unauthSvcReq.Header.Set("Origin", tauriOrigin)
		unauthSvcReq.Header.Set("Content-Type", "application/json")
		unauthSvcReq.Header.Set("Sec-Fetch-Site", "cross-site")
		unauthSvcRec := httptest.NewRecorder()
		lh.ServeHTTP(unauthSvcRec, unauthSvcReq)
		if unauthSvcRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for Tauri %q cross-site POST when AuthToken is empty, got %d", tauriOrigin, unauthSvcRec.Code)
		}
	}

	// 6d. Non-Tauri Origin + valid Bearer + Sec-Fetch-Site: cross-site -> still rejected 403
	for _, nonTauriOrigin := range []string{"", "http://127.0.0.1:17830", "https://evil.example", "tauri://evil.example"} {
		badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:17830/api/v1/workbench/servers",
			strings.NewReader(`{"id":"x","name":"X","kind":"local"}`))
		if nonTauriOrigin != "" {
			badReq.Header.Set("Origin", nonTauriOrigin)
		}
		badReq.Header.Set("Authorization", "Bearer strict-tok-99")
		badReq.Header.Set("Content-Type", "application/json")
		badReq.Header.Set("Sec-Fetch-Site", "cross-site")
		badRec := httptest.NewRecorder()
		sh.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for non-Tauri origin %q with Sec-Fetch-Site: cross-site, got %d", nonTauriOrigin, badRec.Code)
		}
	}
}

func TestBuildEffectiveSSHConfigRejectsDirectiveInjection(t *testing.T) {
	mgr := NewSSHTunnelManager(SSHTunnelManagerOptions{HomeDir: t.TempDir()})

	badProfiles := []struct {
		name string
		ssh  SSHProfileConfig
	}{
		{"newline in hostName", SSHProfileConfig{HostName: "10.0.0.1\nProxyCommand sh -c pwned"}},
		{"crlf in hostName", SSHProfileConfig{HostName: "10.0.0.1\r\nStrictHostKeyChecking no"}},
		{"nul in hostName", SSHProfileConfig{HostName: "10.0.0.1\x00evil"}},
		{"space in hostName", SSHProfileConfig{HostName: "10.0.0.1 extra"}},
		{"tab in hostName", SSHProfileConfig{HostName: "10.0.0.1\textra"}},
		{"newline in alias", SSHProfileConfig{Alias: "box\nHost *", HostName: "10.0.0.1"}},
		{"wildcard in alias", SSHProfileConfig{Alias: "box*", HostName: "10.0.0.1"}},
		{"newline in user", SSHProfileConfig{HostName: "10.0.0.1", User: "dev\nForwardAgent yes"}},
		{"space in user", SSHProfileConfig{HostName: "10.0.0.1", User: "dev admin"}},
		{"nul in user", SSHProfileConfig{HostName: "10.0.0.1", User: "dev\x00"}},
		{"newline in proxyJump", SSHProfileConfig{HostName: "10.0.0.1", ProxyJump: "bastion\nLocalCommand id"}},
		{"space in proxyJump", SSHProfileConfig{HostName: "10.0.0.1", ProxyJump: "bastion evil"}},
		{"bad hop in proxyJump", SSHProfileConfig{HostName: "10.0.0.1", ProxyJump: "-oProxyCommand=id"}},
		{"newline in identityFiles", SSHProfileConfig{HostName: "10.0.0.1", IdentityFiles: []string{"~/.ssh/id_ed25519\nUser root"}}},
		{"crlf in identityFiles", SSHProfileConfig{HostName: "10.0.0.1", IdentityFiles: []string{"~/.ssh/id\r\nHost *"}}},
		{"nul in identityFiles", SSHProfileConfig{HostName: "10.0.0.1", IdentityFiles: []string{"~/.ssh/id\x00"}}},
		{"space in identityFiles", SSHProfileConfig{HostName: "10.0.0.1", IdentityFiles: []string{"/tmp/a b"}}},
		{"comment in hostName", SSHProfileConfig{HostName: "10.0.0.1#comment"}},
		{"quote in identityFiles", SSHProfileConfig{HostName: "10.0.0.1", IdentityFiles: []string{`"~/.ssh/id"`}}},
		{"invalid port", SSHProfileConfig{HostName: "10.0.0.1", Port: 70000}},
	}

	for _, tc := range badProfiles {
		t.Run(tc.name, func(t *testing.T) {
			sshCopy := tc.ssh
			_, _, err := mgr.buildEffectiveSSHConfig(ServerProfile{
				ID:   "srv-inj",
				Name: tc.name,
				Kind: "ssh",
				SSH:  &sshCopy,
			})
			if err == nil {
				t.Fatalf("expected injection error for %s (%+v), got nil", tc.name, tc.ssh)
			}
		})
	}

	// Valid multi-hop config succeeds
	cfg, target, err := mgr.buildEffectiveSSHConfig(ServerProfile{
		ID:   "srv-ok",
		Name: "Valid",
		Kind: "ssh",
		SSH: &SSHProfileConfig{
			Alias:         "gpu-box",
			HostName:      "10.0.0.8",
			Port:          2222,
			User:          "dev",
			ProxyJump:     "ops@bastion1:22,bastion2",
			IdentityFiles: []string{"~/.ssh/id_ed25519"},
		},
	})
	if err != nil || cfg == nil || target != "gpu-box" {
		t.Fatalf("expected valid ssh config to succeed, got target=%q err=%v", target, err)
	}
}

func TestUIHandlerDistDirBlocksSymlinkEscapeAndAllowsDoubleDotFilename(t *testing.T) {
	outsideDir := t.TempDir()
	secretPath := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("TOP-SECRET-OUTSIDE"), 0o600); err != nil {
		t.Fatal(err)
	}

	distDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(distDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "index.html"), []byte("<!doctype html>OK"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "assets", "v1..v2.js"), []byte("window.ok = true;"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "release..notes.txt"), []byte("notes-ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create symlinks inside distDir pointing outside distDir
	if err := os.Symlink(secretPath, filepath.Join(distDir, "escape.txt")); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(distDir, "assets", "escape-dir")); err != nil {
		t.Skipf("dir symlink creation not supported: %v", err)
	}

	h := NewUIHandler(UIHandlerOptions{DistDir: distDir})
	if c, ok := h.(io.Closer); ok {
		defer c.Close()
	}

	// 1. File symlink escape blocked -> 404
	r1 := httptest.NewRecorder()
	h.ServeHTTP(r1, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/escape.txt", nil))
	if r1.Code != http.StatusNotFound || strings.Contains(r1.Body.String(), "TOP-SECRET-OUTSIDE") {
		t.Fatalf("expected symlink file escape blocked with 404, got %d: %s", r1.Code, r1.Body.String())
	}

	// 2. Directory symlink escape blocked -> 404
	r2 := httptest.NewRecorder()
	h.ServeHTTP(r2, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/assets/escape-dir/secret.txt", nil))
	if r2.Code != http.StatusNotFound || strings.Contains(r2.Body.String(), "TOP-SECRET-OUTSIDE") {
		t.Fatalf("expected symlink dir escape blocked with 404, got %d: %s", r2.Code, r2.Body.String())
	}

	// 3. Legitimate filenames containing ".." are NOT falsely blocked
	r3 := httptest.NewRecorder()
	h.ServeHTTP(r3, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/assets/v1..v2.js", nil))
	if r3.Code != http.StatusOK || r3.Body.String() != "window.ok = true;" {
		t.Fatalf("expected legitimate v1..v2.js served with 200, got %d: %s", r3.Code, r3.Body.String())
	}

	r4 := httptest.NewRecorder()
	h.ServeHTTP(r4, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:17831/release..notes.txt", nil))
	if r4.Code != http.StatusOK || r4.Body.String() != "notes-ok" {
		t.Fatalf("expected legitimate release..notes.txt served with 200, got %d: %s", r4.Code, r4.Body.String())
	}
}

func TestSSHTunnelConcurrencySingleCloseCallbackAndNoStaleKill(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	backendAddr := backend.Listener.Addr().(*net.TCPAddr)

	sshSrv := startTestSSHForwardServer(t, backendAddr.Port, "tok-race")
	sshAddr := sshSrv.ln.Addr().(*net.TCPAddr)

	var closedCount atomic.Int32
	mgr := NewSSHTunnelManager(SSHTunnelManagerOptions{
		HomeDir:           t.TempDir(),
		KeepaliveInterval: 50 * time.Millisecond,
		DialOptions: remote.DialOptions{
			DisableSSHAgent:  true,
			ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.clientSigner)},
			HostKeyCallback:  ssh.FixedHostKey(sshSrv.hostKey),
		},
		OnTunnelClosed: func(serverID string, localPort int) {
			closedCount.Add(1)
		},
	})
	defer mgr.DisconnectAll()

	profile := ServerProfile{
		ID:   "srv-race",
		Name: "Race Box",
		Kind: "ssh",
		SSH: &SSHProfileConfig{
			HostName: "127.0.0.1",
			Port:     sshAddr.Port,
			User:     "tester",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Concurrent Connect calls serialize cleanly and reuse a single live tunnel
	const callers = 6
	results := make([]ServerConnectionResult, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = mgr.Connect(ctx, profile)
		}(i)
	}
	wg.Wait()

	firstURL := ""
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent Connect[%d] failed: %v", i, errs[i])
		}
		if firstURL == "" {
			firstURL = results[i].LocalURL
		} else if results[i].LocalURL != firstURL {
			t.Fatalf("expected all concurrent Connects to share tunnel %s, got %s", firstURL, results[i].LocalURL)
		}
	}

	// 2. Stale tunnel generation disconnect MUST NOT kill a newer healthy tunnel in the pool
	mgr.mu.Lock()
	liveTunnel := mgr.tunnels[profile.ID]
	mgr.mu.Unlock()
	staleTunnel := &activeSSHTunnel{
		serverID:  profile.ID,
		gen:       liveTunnel.gen - 1,
		localPort: 1,
		conns:     map[net.Conn]struct{}{},
		done:      make(chan struct{}),
	}
	mgr.disconnectIfCurrent(staleTunnel)
	if probe := mgr.Probe(ctx, profile.ID); !probe.Alive || probe.LocalPort != liveTunnel.localPort {
		t.Fatalf("stale disconnect killed active healthy tunnel: %+v", probe)
	}
	// Reset counter after synthetic staleTunnel close
	closedCount.Store(0)

	// 3. Concurrent close paths (Disconnect + cleanupClosedTunnel + DisconnectAll) trigger OnTunnelClosed ONCE
	var closeWG sync.WaitGroup
	closeWG.Add(3)
	go func() { defer closeWG.Done(); mgr.Disconnect(profile.ID) }()
	go func() { defer closeWG.Done(); mgr.cleanupClosedTunnel(liveTunnel) }()
	go func() { defer closeWG.Done(); mgr.DisconnectAll() }()
	closeWG.Wait()

	if got := closedCount.Load(); got != 1 {
		t.Fatalf("expected OnTunnelClosed to fire exactly once, got %d", got)
	}

	// 4. Cancelled context in Connect returns error and installs NO orphan tunnel
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := mgr.Connect(canceledCtx, profile); err == nil {
		t.Fatal("expected error for already-cancelled context")
	}
	if list := mgr.ListTunnels(); len(list) != 0 {
		t.Fatalf("expected no orphan tunnels after cancelled Connect, got %+v", list)
	}
}

func TestDiscoverRemoteDaemonCancelsHungSession(t *testing.T) {
	// Start an SSH server whose exec session hangs until the client closes the session.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, _ := ssh.NewSignerFromKey(hostPriv)
	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, _ := ssh.NewSignerFromKey(clientPriv)
	sshClientPub, _ := ssh.NewPublicKey(clientPub)

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, pub ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(pub.Marshal(), sshClientPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	sessionClosed := make(chan struct{}, 1)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		sconn, chans, reqs, err := ssh.NewServerConn(raw, cfg)
		if err != nil {
			return
		}
		defer sconn.Close()
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			ch, chReqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go func() {
				defer func() {
					_ = ch.Close()
					select {
					case sessionClosed <- struct{}{}:
					default:
					}
				}()
				for req := range chReqs {
					if req.Type == "exec" {
						_ = req.Reply(true, nil)
						// Block reading until client closes the session!
						_, _ = io.Copy(io.Discard, ch)
						return
					}
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
				}
			}()
		}
	}()

	client, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
		User:            "tester",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(hostSigner.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("ssh dial failed: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	port, tok := discoverRemoteDaemon(ctx, client, "sleep 30", 17830, "fallback-tok")
	if port != 17830 || tok != "fallback-tok" {
		t.Fatalf("expected fallback port/token on cancel, got %d %q", port, tok)
	}
	select {
	case <-sessionClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected hung SSH session to be closed immediately on ctx.Done()")
	}
}

func TestVoiceServiceConcurrencyLimitAndTimeoutCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock recorder test")
	}
	binDir := t.TempDir()
	fakeRec := filepath.Join(binDir, "arecord")
	script := "#!/bin/sh\nsleep 30\n"
	if err := os.WriteFile(fakeRec, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	vs := NewVoiceService(t.TempDir())
	vs.TmpDir = tmpDir
	vs.MaxRecordings = 2
	vs.RecordTimeout = 250 * time.Millisecond
	vs.LookPath = func(file string) (string, error) {
		if file == "arecord" {
			return fakeRec, nil
		}
		return "", os.ErrNotExist
	}
	defer vs.Close()

	id1, _, err := vs.StartRecording("arecord")
	if err != nil {
		t.Fatalf("start rec 1 failed: %v", err)
	}
	id2, _, err := vs.StartRecording("arecord")
	if err != nil {
		t.Fatalf("start rec 2 failed: %v", err)
	}
	if _, _, err := vs.StartRecording("arecord"); err == nil {
		t.Fatalf("expected 3rd concurrent recording to be rejected (limit=2)")
	}
	if id1 == id2 {
		t.Fatal("expected distinct recording IDs")
	}

	// Wait for RecordTimeout to elapse and auto-reclaim map entries and temp dirs.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		vs.recMu.Lock()
		remaining := len(vs.recordings)
		vs.recMu.Unlock()
		entries, _ := os.ReadDir(tmpDir)
		if remaining == 0 && len(entries) == 0 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	vs.recMu.Lock()
	rem := len(vs.recordings)
	vs.recMu.Unlock()
	entries, _ := os.ReadDir(tmpDir)
	t.Fatalf("expected auto-cleanup after timeout, remaining recordings=%d tmpEntries=%d", rem, len(entries))
}
