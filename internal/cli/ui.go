package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/workbench"
)

const (
	defaultUIHost = "127.0.0.1"
	defaultUIPort = 17831
)

const uiHelpText = `usage: curia ui [options]

Launch or connect to the zero-Electron Curia Workbench Web/PWA UI.

Options:
  --port, -p PORT       TCP port to bind (default 17831; 0 for ephemeral free port)
  --host HOST           bind address (default 127.0.0.1; non-loopback requires --auth-token)
  --auth-token TOKEN    require Bearer token for API calls (also CURIA_UI_AUTH_TOKEN)
  --no-open             do not open a browser or PWA window automatically
  --app                 open in standalone Chromium/Chrome --app=<url> PWA window mode
  --daemon-url URL      override local Curia daemon URL (e.g. http://127.0.0.1:17830)
  --dist-dir DIR        serve frontend assets from DIR instead of go:embed bundle
  --storage-dir DIR     override directory for servers.json and active-server.json
  -h, --help            show this help message and exit
`

type uiOptions struct {
	Host         string
	Port         int
	PortExplicit bool
	AuthToken    string
	AllowedHosts []string
	NoOpen       bool
	AppMode      bool
	DaemonURL    string
	DistDir      string
	StorageDir   string
	CuriaHome    string
	Out          io.Writer
	ErrOut       io.Writer
	OpenBrowser  func(targetURL string, appMode bool) error
	OnListening  func(listenURL string)
}

func runUI(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{
			"no-open": true,
			"app":     true,
		},
		map[string]bool{
			"port":        true,
			"host":        true,
			"auth-token":  true,
			"daemon-url":  true,
			"dist-dir":    true,
			"storage-dir": true,
		},
		map[string]string{
			"-p": "port",
		},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "curia ui: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Print(uiHelpText)
		return 0
	}

	authToken := strings.TrimSpace(pa.values["auth-token"])
	if authToken == "" {
		authToken = strings.TrimSpace(os.Getenv("CURIA_UI_AUTH_TOKEN"))
	}

	opts := uiOptions{
		Host:       defaultUIHost,
		Port:       defaultUIPort,
		AuthToken:  authToken,
		NoOpen:     pa.bools["no-open"],
		AppMode:    pa.bools["app"],
		DaemonURL:  strings.TrimSpace(pa.values["daemon-url"]),
		DistDir:    strings.TrimSpace(pa.values["dist-dir"]),
		StorageDir: strings.TrimSpace(pa.values["storage-dir"]),
		CuriaHome:  config.DefaultHome(),
		Out:        os.Stdout,
		ErrOut:     os.Stderr,
	}

	if h := strings.TrimSpace(pa.values["host"]); h != "" {
		opts.Host = h
	}
	if pa.hasVal["port"] {
		p, perr := strconv.Atoi(strings.TrimSpace(pa.values["port"]))
		if perr != nil || p < 0 || p > 65535 {
			fmt.Fprintf(os.Stderr, "curia ui: invalid --port %q (expected 0..65535)\n", pa.values["port"])
			return 2
		}
		opts.Port = p
		opts.PortExplicit = true
	}

	if opts.DistDir != "" {
		st, statErr := os.Stat(opts.DistDir)
		if statErr != nil || !st.IsDir() {
			fmt.Fprintf(os.Stderr, "curia ui: --dist-dir %q is not a readable directory\n", opts.DistDir)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := serveUI(ctx, opts); err != nil {
		fmt.Fprintf(os.Stderr, "curia ui: %v\n", err)
		return 1
	}
	return 0
}

func serveUI(ctx context.Context, opts uiOptions) error {
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	errOut := opts.ErrOut
	if errOut == nil {
		errOut = io.Discard
	}
	openFn := opts.OpenBrowser
	if openFn == nil {
		openFn = launchBrowserURL
	}

	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = defaultUIHost
	}
	authToken := strings.TrimSpace(opts.AuthToken)
	isLoopback := workbench.IsLoopbackHost(host)
	if !isLoopback && authToken == "" {
		return fmt.Errorf("refusing to bind non-loopback host %q without --auth-token (or CURIA_UI_AUTH_TOKEN)", host)
	}

	// If default port is already serving a healthy Curia Workbench UI and the user did not
	// explicitly ask for a new server (--no-open, --dist-dir, --daemon-url, --port),
	// reuse the running UI server and open it directly.
	if isLoopback && authToken == "" && !opts.PortExplicit && !opts.NoOpen && opts.DistDir == "" && opts.DaemonURL == "" && opts.Port > 0 {
		existingURL := fmt.Sprintf("http://%s:%d", formatHostForURL(host), opts.Port)
		if probeWorkbenchUI(existingURL) {
			fmt.Fprintf(out, "Connected to running Curia Workbench UI at %s\n", existingURL)
			if opts.OnListening != nil {
				opts.OnListening(existingURL)
			}
			if err := openFn(existingURL, opts.AppMode); err != nil {
				fmt.Fprintf(errOut, "curia ui: open browser: %v\n", err)
			}
			return nil
		}
	}

	bindAddr := net.JoinHostPort(host, strconv.Itoa(opts.Port))
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		// If default port was occupied by an unrelated process and not explicitly requested,
		// fall back gracefully to an ephemeral free loopback port.
		if !opts.PortExplicit && opts.Port != 0 {
			ln, err = net.Listen("tcp", net.JoinHostPort(host, "0"))
		}
		if err != nil {
			return fmt.Errorf("listen %s: %w", bindAddr, err)
		}
	}

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return fmt.Errorf("unexpected listener address %v", ln.Addr())
	}
	listenURL := fmt.Sprintf("http://%s:%d", formatHostForURL(host), tcpAddr.Port)

	allowedHosts := append([]string(nil), opts.AllowedHosts...)
	if !isLoopback {
		allowedHosts = append(allowedHosts, host)
	}

	wb := workbench.NewService(workbench.ServiceOptions{
		CuriaHome:    opts.CuriaHome,
		StorageDir:   opts.StorageDir,
		DaemonURL:    opts.DaemonURL,
		DistDir:      opts.DistDir,
		Version:      Version,
		AuthToken:    authToken,
		AllowedHosts: allowedHosts,
	})
	defer wb.Close()

	srv := &http.Server{
		Handler:           wb.FullHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	assetsDesc := "embedded"
	if opts.DistDir != "" {
		if abs, absErr := filepath.Abs(opts.DistDir); absErr == nil {
			assetsDesc = "dir=" + abs
		} else {
			assetsDesc = "dir=" + opts.DistDir
		}
	}
	fmt.Fprintf(out, "Curia Workbench UI listening on %s (assets: %s)\n", listenURL, assetsDesc)
	if opts.OnListening != nil {
		opts.OnListening(listenURL)
	}

	serveErrCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			serveErrCh <- err
		}
		close(serveErrCh)
	}()

	if !opts.NoOpen {
		if err := openFn(listenURL, opts.AppMode); err != nil {
			fmt.Fprintf(errOut, "curia ui: failed to launch browser automatically (%v); open %s manually\n", err, listenURL)
		}
	}

	select {
	case err := <-serveErrCh:
		if err != nil {
			return err
		}
		return nil
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		<-serveErrCh
		return nil
	}
}

func formatHostForURL(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

func probeWorkbenchUI(baseURL string) bool {
	client := &http.Client{Timeout: 350 * time.Millisecond}
	resp, err := client.Get(baseURL + "/api/v1/workbench/info")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		OK   bool   `json:"ok"`
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false
	}
	return payload.OK && payload.Mode == "workbench-go"
}

// launchBrowserURL opens targetURL in either Chromium `--app=` PWA window mode or default browser.
func launchBrowserURL(targetURL string, appMode bool) error {
	var cmd *exec.Cmd
	if appMode {
		if bin := findChromiumBinary(); bin != "" {
			cmd = exec.Command(bin, "--app="+targetURL)
		}
	}
	if cmd == nil {
		switch runtime.GOOS {
		case "darwin":
			cmd = exec.Command("open", targetURL)
		case "windows":
			cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
		default:
			cmd = exec.Command("xdg-open", targetURL)
		}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func findChromiumBinary() string {
	if runtime.GOOS == "darwin" {
		macCandidates := []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
		}
		for _, c := range macCandidates {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				return c
			}
		}
	}
	for _, name := range []string{
		"chromium",
		"chromium-browser",
		"google-chrome",
		"google-chrome-stable",
		"microsoft-edge",
		"brave-browser",
	} {
		if p, err := exec.LookPath(name); err == nil && p != "" {
			return p
		}
	}
	return ""
}
