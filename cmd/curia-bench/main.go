package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	benchSchemaVersion = "curia.bench.v2"
)

type cliOptions struct {
	curiaBin        string
	samples         int
	httpRequests    int
	httpConcurrency int
	wsConcurrency   int
	wsIterations    int
	ptySamples      int
	idleSecs        int
	comparePath     string
	jsonOut         string
	mdOut           string
	format          string
}

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	var opts cliOptions
	fs := flag.NewFlagSet("curia-bench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.curiaBin, "curia-bin", "", "path to compiled Go curia binary (defaults to PATH or sibling ./curia)")
	fs.IntVar(&opts.samples, "samples", 15, "number of measured samples per CLI command")
	fs.IntVar(&opts.httpRequests, "http-requests", 200, "total concurrent HTTP requests against Go Daemon")
	fs.IntVar(&opts.httpConcurrency, "http-concurrency", 16, "number of concurrent HTTP worker goroutines")
	fs.IntVar(&opts.wsConcurrency, "ws-concurrency", 8, "number of concurrent WebSocket client goroutines")
	fs.IntVar(&opts.wsIterations, "ws-iterations", 32, "total WebSocket handshake+hello round-trips")
	fs.IntVar(&opts.ptySamples, "pty-samples", 15, "number of /ws/pty keystroke echo samples when tmux is available (0 to skip)")
	fs.IntVar(&opts.idleSecs, "idle-secs", 5, "seconds to sample Go Daemon idle RSS and CPU%")
	fs.StringVar(&opts.comparePath, "compare", "", "path to legacy/baseline benchmark JSON (v1 or v2) for side-by-side comparison")
	fs.StringVar(&opts.jsonOut, "json-out", "", "optional file path to write JSON benchmark report")
	fs.StringVar(&opts.mdOut, "md-out", "", "optional file path to write Markdown benchmark report")
	fs.StringVar(&opts.format, "format", "both", "stdout output format: json | markdown | both")

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	curiaBin, err := resolveCuriaBin(opts.curiaBin)
	if err != nil {
		fmt.Fprintf(stderr, "curia-bench: %v\n", err)
		return 1
	}
	opts.curiaBin = curiaBin

	ctx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSig()

	report, err := executeBenchmark(ctx, opts)
	if err != nil {
		fmt.Fprintf(stderr, "curia-bench: %v\n", err)
		return 1
	}

	if opts.comparePath != "" {
		comp, cerr := CompareWithBaseline(opts.comparePath, report)
		if cerr != nil {
			fmt.Fprintf(stderr, "curia-bench: compare failed: %v\n", cerr)
			return 1
		}
		report.Comparison = comp
	}

	jsonBytes, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "curia-bench: marshal JSON: %v\n", err)
		return 1
	}
	jsonBytes = append(jsonBytes, '\n')
	mdText := RenderMarkdown(report)

	if opts.jsonOut != "" {
		if err := writeOutputFile(opts.jsonOut, jsonBytes); err != nil {
			fmt.Fprintf(stderr, "curia-bench: write --json-out: %v\n", err)
			return 1
		}
	}
	if opts.mdOut != "" {
		if err := writeOutputFile(opts.mdOut, []byte(mdText)); err != nil {
			fmt.Fprintf(stderr, "curia-bench: write --md-out: %v\n", err)
			return 1
		}
	}

	switch strings.ToLower(strings.TrimSpace(opts.format)) {
	case "json":
		_, _ = stdout.Write(jsonBytes)
	case "markdown", "md":
		_, _ = io.WriteString(stdout, mdText)
	default:
		_, _ = io.WriteString(stdout, mdText)
		_, _ = io.WriteString(stdout, "---\n\n```json\n")
		_, _ = stdout.Write(jsonBytes)
		_, _ = io.WriteString(stdout, "```\n")
	}
	return 0
}

func resolveCuriaBin(explicit string) (string, error) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		if st, err := os.Stat(abs); err != nil || st.IsDir() {
			return "", fmt.Errorf("curia binary not found: %s", abs)
		}
		return abs, nil
	}
	if envBin := strings.TrimSpace(os.Getenv("CURIA_BIN")); envBin != "" {
		if st, err := os.Stat(envBin); err == nil && !st.IsDir() {
			return envBin, nil
		}
	}
	if exe, err := os.Executable(); err == nil {
		sib := filepath.Join(filepath.Dir(exe), "curia")
		if st, err := os.Stat(sib); err == nil && !st.IsDir() {
			return sib, nil
		}
	}
	if p, err := exec.LookPath("curia"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("could not locate curia binary (pass --curia-bin /path/to/curia)")
}

func writeOutputFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func benchRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func isolatedBenchEnv(curiaHome, homeDir, tmuxTmpDir string, extra map[string]string) []string {
	strip := map[string]bool{
		"TMUX":                             true,
		"TMUX_PANE":                        true,
		"CURIA_WORKER":                     true,
		"CURIA_SECRETARY":                  true,
		"CURIA_BRIDGE_SOCK":                true,
		"CURIA_BRIDGE_TOKEN":               true,
		"CURIA_REMOTE_BRIDGE":              true,
		"AGENTSEC_BRIDGE_SOCK":             true,
		"AGENTSEC_BRIDGE_TOKEN":            true,
		"AGENTSEC_WORKER":                  true,
		"AGENTSEC_SECRETARY":               true,
		"CURSOR_CONVERSATION_ID":           true,
		"ANTIGRAVITY_CONVERSATION_ID":      true,
		"ANTIGRAVITY_ROOT_CONVERSATION_ID": true,
	}
	overrides := map[string]string{
		"HOME":        homeDir,
		"CURIA_HOME":  curiaHome,
		"TMUX_TMPDIR": tmuxTmpDir,
		"NO_COLOR":    "1",
	}
	for k, v := range extra {
		overrides[k] = v
	}
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	seen := map[string]bool{}
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || strip[k] {
			continue
		}
		if v, has := overrides[k]; has {
			out = append(out, k+"="+v)
			seen[k] = true
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if !seen[k] {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func executeBenchmark(ctx context.Context, opts cliOptions) (*BenchReport, error) {
	if opts.samples < 1 {
		opts.samples = 1
	}
	if opts.httpRequests < 1 {
		opts.httpRequests = 1
	}
	if opts.httpConcurrency < 1 {
		opts.httpConcurrency = 1
	}
	if opts.wsConcurrency < 1 {
		opts.wsConcurrency = 1
	}
	if opts.wsIterations < 1 {
		opts.wsIterations = 1
	}
	if opts.idleSecs < 1 {
		opts.idleSecs = 1
	}

	binMetrics, err := inspectBinary(opts.curiaBin)
	if err != nil {
		return nil, fmt.Errorf("inspect curia binary: %w", err)
	}

	root, err := os.MkdirTemp("", "curia-go-bench-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)

	curiaHome := filepath.Join(root, "curia-home")
	homeDir := filepath.Join(root, "home")
	tmuxTmpDir := filepath.Join(root, "tmux-tmp")
	for _, d := range []string{curiaHome, homeDir, tmuxTmpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	_ = os.Chmod(tmuxTmpDir, 0o700)

	tmuxSocket := fmt.Sprintf("cb-%s", benchRandHex(3))
	tmuxSession := "curia-bench"
	realTmux, tmuxErr := exec.LookPath("tmux")
	hasTmux := tmuxErr == nil && realTmux != ""

	// Wrap `tmux` in a tiny PATH shim for the bench daemon so `tmux -CC` always targets
	// our isolated `tmuxTmpDir` even when `tmuxcc.IsolatedEnv("")` resets TMUX_TMPDIR.
	wrapBin := filepath.Join(root, "wrap-bin")
	daemonExtraEnv := map[string]string{}
	if hasTmux {
		if err := os.MkdirAll(wrapBin, 0o755); err != nil {
			return nil, err
		}
		shimScript := fmt.Sprintf("#!/bin/sh\nTMUX_TMPDIR=%s exec %s \"$@\"\n",
			shellSingleQuote(tmuxTmpDir), shellSingleQuote(realTmux))
		if err := os.WriteFile(filepath.Join(wrapBin, "tmux"), []byte(shimScript), 0o755); err != nil {
			return nil, err
		}
		daemonExtraEnv["PATH"] = wrapBin + string(os.PathListSeparator) + os.Getenv("PATH")
	}

	// Ensure isolated tmux server is torn down strictly on our unique socket.
	defer func() {
		if hasTmux {
			cmd := exec.Command(realTmux, "-L", tmuxSocket, "kill-server")
			cmd.Env = isolatedBenchEnv(curiaHome, homeDir, tmuxTmpDir, nil)
			_ = cmd.Run()
		}
	}()

	port, err := pickFreePort()
	if err != nil {
		return nil, fmt.Errorf("pick port: %w", err)
	}

	var winID, paneID string
	if hasTmux && opts.ptySamples > 0 {
		cmd := exec.CommandContext(ctx, realTmux, "-L", tmuxSocket, "new-session", "-d",
			"-s", tmuxSession, "-n", "bench-pty", "-P", "-F", "#{window_id} #{pane_id}",
			`/bin/sh -c 'stty -echo 2>/dev/null || true; while IFS= read -r l; do printf "ECHO:%s\n" "$l"; done'`)
		cmd.Env = isolatedBenchEnv(curiaHome, homeDir, tmuxTmpDir, nil)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("create isolated tmux bench-pty session failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		fields := strings.Fields(strings.TrimSpace(string(out)))
		if len(fields) < 2 {
			return nil, fmt.Errorf("unexpected tmux new-session output: %q", strings.TrimSpace(string(out)))
		}
		winID, paneID = fields[0], fields[1]
	}

	if err := seedBenchmarkState(curiaHome, port, tmuxSession, tmuxSocket, winID, paneID); err != nil {
		return nil, fmt.Errorf("seed bench state: %w", err)
	}

	// Register daemon cleanup BEFORE starting daemon or reading daemon.json so any
	// startup failure or SIGINT/SIGTERM still stops and reaps the isolated Go Daemon.
	daemonEnv := isolatedBenchEnv(curiaHome, homeDir, tmuxTmpDir, daemonExtraEnv)
	var daemonPID int
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stopCmd := exec.CommandContext(stopCtx, opts.curiaBin, "daemon", "stop")
		stopCmd.Env = daemonEnv
		stopErr := stopCmd.Run()

		pid := daemonPID
		if pid <= 0 {
			if p, _, err := readDaemonMeta(curiaHome); err == nil && p > 0 {
				pid = p
			}
		}
		if pid > 0 && (stopErr != nil || processAlive(pid)) {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	}()

	// Start isolated Go Daemon process (with --tmux-cc when tmux is available so `/ws/pty` works).
	startArgs := []string{"daemon", "start", "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", port)}
	if hasTmux && winID != "" {
		startArgs = append(startArgs, "--tmux-cc")
	}
	startCmd := exec.CommandContext(ctx, opts.curiaBin, startArgs...)
	startCmd.Env = daemonEnv
	if out, err := startCmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("start go daemon failed: %v\n%s", err, string(out))
	}

	var daemonToken string
	daemonPID, daemonToken, err = readDaemonMeta(curiaHome)
	if err != nil {
		return nil, fmt.Errorf("read daemon metadata: %w", err)
	}

	// 1. CLI cold-start benchmarks.
	benchCLI := func(args []string, stdinText string, extraEnv map[string]string, warmup int) (LatencySummary, error) {
		env := isolatedBenchEnv(curiaHome, homeDir, tmuxTmpDir, extraEnv)
		for i := 0; i < warmup; i++ {
			cmd := exec.CommandContext(ctx, opts.curiaBin, args...)
			cmd.Env = env
			if stdinText != "" {
				cmd.Stdin = strings.NewReader(stdinText)
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				return LatencySummary{}, fmt.Errorf("warmup %v failed: %v (%s)", args, err, strings.TrimSpace(string(out)))
			}
		}
		vals := make([]float64, 0, opts.samples)
		for i := 0; i < opts.samples; i++ {
			t0 := time.Now()
			cmd := exec.CommandContext(ctx, opts.curiaBin, args...)
			cmd.Env = env
			if stdinText != "" {
				cmd.Stdin = strings.NewReader(stdinText)
			}
			out, err := cmd.CombinedOutput()
			dt := float64(time.Since(t0).Nanoseconds()) / 1e6
			if err != nil {
				return LatencySummary{}, fmt.Errorf("cmd %v failed: %v (%s)", args, err, strings.TrimSpace(string(out)))
			}
			vals = append(vals, dt)
		}
		return Summarize(vals, 0, 0), nil
	}

	helpLat, err := benchCLI([]string{"--help"}, "", nil, 1)
	if err != nil {
		return nil, err
	}
	statusLat, err := benchCLI([]string{"status"}, "", nil, 1)
	if err != nil {
		return nil, err
	}

	slPayload := `{"conversation_id":"bench-sl","cycle_mode":"auto","model":{"id":"gemini-4-neon-high","display_name":"Gemini 4 Neon"},"task_count":1,"terminal_width":120,"context_window":{"used_percentage":24,"context_window_size":1000000,"current_usage":{"input_tokens":30000,"output_tokens":5000,"cache_read_input_tokens":210000},"total_input_tokens":80000,"total_output_tokens":15000},"cost":{"total_usd":0.55}}`
	slColdLat, err := benchCLI([]string{"statusline"}, slPayload, map[string]string{"CURIA_STATUSLINE_TTL": "0"}, 1)
	if err != nil {
		return nil, err
	}
	slWarmLat, err := benchCLI([]string{"statusline"}, slPayload, map[string]string{"CURIA_STATUSLINE_TTL": "60"}, 1)
	if err != nil {
		return nil, err
	}
	queueLat, err := benchCLI([]string{"queue", "list"}, "", nil, 1)
	if err != nil {
		return nil, err
	}
	historyLat, err := benchCLI([]string{"history", "search", "benchmark"}, "", nil, 1)
	if err != nil {
		return nil, err
	}
	memoryLat, err := benchCLI([]string{"memory", "search", "benchmark"}, "", nil, 1)
	if err != nil {
		return nil, err
	}

	// 2. Concurrent HTTP benchmark against Go Daemon (/api/health & authenticated /api/shells).
	httpLat := benchConcurrentHTTP(ctx, port, daemonToken, opts.httpRequests, opts.httpConcurrency)

	// 3. Concurrent WebSocket /ws/events handshake+hello benchmark.
	wsLat := benchConcurrentWS(ctx, port, daemonToken, opts.wsIterations, opts.wsConcurrency)

	// 4. `/ws/pty` keystroke echo benchmark over isolated tmux pane (fail loudly on error when enabled).
	var ptyLat *LatencySummary
	if winID != "" && paneID != "" && opts.ptySamples > 0 {
		res, perr := benchWSPtyEcho(ctx, port, daemonToken, opts.ptySamples)
		if perr != nil {
			return nil, fmt.Errorf("measure /ws/pty echo latency: %w", perr)
		}
		if res.Samples == 0 {
			return nil, fmt.Errorf("measure /ws/pty echo latency: collected 0 samples")
		}
		ptyLat = &res
	}

	// 5. Daemon idle RSS & CPU% sampling with 1 realistic idle /ws/events subscriber attached.
	idleMetrics, err := measureDaemonIdle(ctx, port, daemonToken, daemonPID, time.Duration(opts.idleSecs)*time.Second)
	if err != nil {
		return nil, fmt.Errorf("measure daemon idle: %w", err)
	}

	report := &BenchReport{
		SchemaVersion: benchSchemaVersion,
		TimestampUTC:  time.Now().UTC().Format(time.RFC3339),
		Environment: BenchEnvironment{
			OS:        runtime.GOOS,
			Arch:      runtime.GOARCH,
			GoVersion: runtime.Version(),
			CPUModel:  readCPUModel(),
			CPUCores:  runtime.NumCPU(),
			CuriaBin:  opts.curiaBin,
		},
		Config: BenchConfig{
			CLISamples:      opts.samples,
			HTTPRequests:    opts.httpRequests,
			HTTPConcurrency: opts.httpConcurrency,
			WSConcurrency:   opts.wsConcurrency,
			WSIterations:    opts.wsIterations,
			PTYSamples:      opts.ptySamples,
			IdleWindowSec:   idleMetrics.WindowSec,
		},
		Binary: binMetrics,
		Metrics: BenchMetrics{
			CLIHelpMs:          helpLat,
			CLIStatusMs:        statusLat,
			StatuslineColdMs:   slColdLat,
			StatuslineWarmMs:   slWarmLat,
			CLIQueueListMs:     queueLat,
			CLIHistorySearchMs: historyLat,
			CLIMemorySearchMs:  memoryLat,
			HTTPConcurrentMs:   httpLat,
			WSConcurrentMs:     wsLat,
			WSPtyEchoMs:        ptyLat,
			DaemonIdle:         idleMetrics,
		},
	}
	return report, nil
}

func seedBenchmarkState(curiaHome string, port int, tmuxSess, tmuxSock, winID, paneID string) error {
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":     "en",
		"daemon_host":  "127.0.0.1",
		"daemon_port":  port,
		"tmux_session": tmuxSess,
		"tmux_socket":  tmuxSock,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(curiaHome, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		return err
	}

	workers := map[string]any{}
	if winID != "" && paneID != "" {
		workers["bench-pty"] = map[string]any{
			"name":         "bench-pty",
			"window":       winID,
			"pane_id":      paneID,
			"tmux_session": tmuxSess,
			"tmux_socket":  tmuxSock,
			"dir":          curiaHome,
			"model":        "deepseek-chat",
			"task":         "Benchmark idle and PTY echo worker",
			"agent":        "claude",
			"mode":         "task",
			"status":       "PROGRESS",
			"started_at":   time.Now().UTC().Format(time.RFC3339),
			"last_summary": "Benchmarking",
		}
	}
	regBytes, _ := json.MarshalIndent(map[string]any{
		"focus":   "bench-pty",
		"workers": workers,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(curiaHome, "registry.json"), append(regBytes, '\n'), 0o644); err != nil {
		return err
	}

	// Seed queue.md for `curia queue list`
	queueMD := "## Todo\n\n- [ ] Verify Go static binary benchmark latency\n- [ ] Compare Python baseline vs Pure-Go daemon\n\n## Waiting\n\n- [ ] Review PR-09 benchmark report\n"
	if err := os.WriteFile(filepath.Join(curiaHome, "queue.md"), []byte(queueMD), 0o644); err != nil {
		return err
	}

	// Seed history/ for `curia history search`
	histMonth := filepath.Join(curiaHome, "history", "2026-12")
	if err := os.MkdirAll(histMonth, 0o755); err != nil {
		return err
	}
	histIndex := "- 2026-12-26 · curia · bench-worker · DONE · Pure-Go benchmark baseline verified · #benchmark #go\n"
	if err := os.WriteFile(filepath.Join(curiaHome, "history", "INDEX.md"), []byte(histIndex), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(histMonth, "INDEX.md"), []byte(histIndex), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(histMonth, "2026-12-26-bench-worker.md"), []byte("---\ndate: \"2026-12-26\"\nworker: \"bench-worker\"\nstatus: \"DONE\"\n---\n\n## Result\nBenchmark verified.\n"), 0o644); err != nil {
		return err
	}

	// Seed memory/ for `curia memory search`
	memDir := filepath.Join(curiaHome, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		return err
	}
	memEntry := "---\nname: benchmark-architecture\ndescription: Pure-Go benchmark architecture and cold-start metrics\ntype: project\ntags: [benchmark, performance, go]\n---\n\nCuria migrated from Python to a single static Go binary to eliminate startup overhead and idle RSS.\n"
	if err := os.WriteFile(filepath.Join(memDir, "project_benchmark.md"), []byte(memEntry), 0o644); err != nil {
		return err
	}
	return nil
}

func readDaemonMeta(curiaHome string) (int, string, error) {
	var meta struct {
		PID int `json:"pid"`
	}
	raw, err := os.ReadFile(filepath.Join(curiaHome, "daemon.json"))
	if err != nil {
		return 0, "", err
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return 0, "", err
	}
	tokBytes, err := os.ReadFile(filepath.Join(curiaHome, "daemon.token"))
	if err != nil {
		return 0, "", err
	}
	return meta.PID, strings.TrimSpace(string(tokBytes)), nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func benchConcurrentHTTP(ctx context.Context, port int, token string, totalReqs, concurrency int) LatencySummary {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
		},
	}
	defer client.CloseIdleConnections()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	jobs := make(chan int, totalReqs)
	for i := 0; i < totalReqs; i++ {
		jobs <- i
	}
	close(jobs)

	var mu sync.Mutex
	latencies := make([]float64, 0, totalReqs)
	errCount := 0
	tStart := time.Now()

	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					return
				}
				ep := "/api/shells"
				if idx%2 == 0 {
					ep = "/api/health"
				}
				t0 := time.Now()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+ep, nil)
				if err != nil {
					mu.Lock()
					errCount++
					mu.Unlock()
					continue
				}
				req.Header.Set("Authorization", "Bearer "+token)
				resp, err := client.Do(req)
				if err != nil {
					mu.Lock()
					errCount++
					mu.Unlock()
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				dt := float64(time.Since(t0).Nanoseconds()) / 1e6
				mu.Lock()
				if resp.StatusCode == http.StatusOK {
					latencies = append(latencies, dt)
				} else {
					errCount++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return Summarize(latencies, errCount, time.Since(tStart))
}

func benchConcurrentWS(ctx context.Context, port int, token string, totalConns, concurrency int) LatencySummary {
	wsPath := "/ws/events?token=" + url.QueryEscape(token)
	jobs := make(chan int, totalConns)
	for i := 0; i < totalConns; i++ {
		jobs <- i
	}
	close(jobs)

	var mu sync.Mutex
	latencies := make([]float64, 0, totalConns)
	errCount := 0
	tStart := time.Now()

	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				if ctx.Err() != nil {
					return
				}
				t0 := time.Now()
				ws, err := dialWS("127.0.0.1", port, wsPath, 5*time.Second)
				if err != nil {
					mu.Lock()
					errCount++
					mu.Unlock()
					continue
				}
				_, rerr := ws.recvJSON(5 * time.Second)
				ws.close()
				dt := float64(time.Since(t0).Nanoseconds()) / 1e6
				mu.Lock()
				if rerr == nil {
					latencies = append(latencies, dt)
				} else {
					errCount++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return Summarize(latencies, errCount, time.Since(tStart))
}

func benchWSPtyEcho(ctx context.Context, port int, token string, samples int) (LatencySummary, error) {
	wsPath := fmt.Sprintf("/ws/pty/bench-pty?token=%s&cols=80&rows=24", url.QueryEscape(token))
	ws, err := dialWS("127.0.0.1", port, wsPath, 5*time.Second)
	if err != nil {
		return LatencySummary{}, err
	}
	defer ws.close()

	// Wait for initial snapshot.
	if _, err := ws.recvJSON(5 * time.Second); err != nil {
		return LatencySummary{}, err
	}

	latencies := make([]float64, 0, samples)
	for i := 0; i < samples+2; i++ {
		if err := ctx.Err(); err != nil {
			return LatencySummary{}, err
		}
		marker := fmt.Sprintf("PING_%04d", i)
		expected := "ECHO:" + marker
		t0 := time.Now()
		if err := ws.sendJSON(map[string]any{"type": "input", "data": marker + "\n"}); err != nil {
			return LatencySummary{}, err
		}
		var acc bytes.Buffer
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(acc.String(), expected) {
			rem := time.Until(deadline)
			if rem <= 0 {
				return LatencySummary{}, fmt.Errorf("pty echo timeout waiting for %s", expected)
			}
			msg, err := ws.recvJSON(rem)
			if err != nil {
				return LatencySummary{}, err
			}
			if typ, _ := msg["type"].(string); typ == "output" || typ == "snapshot" {
				if data, _ := msg["data"].(string); data != "" {
					acc.WriteString(data)
				}
			}
		}
		dt := float64(time.Since(t0).Nanoseconds()) / 1e6
		if i >= 2 {
			latencies = append(latencies, dt)
		}
	}
	return Summarize(latencies, 0, 0), nil
}

func measureDaemonIdle(ctx context.Context, port int, token string, pid int, window time.Duration) (IdleMetrics, error) {
	// Attach 1 idle /ws/events subscriber to match realistic Workbench idle state.
	ws, err := dialWS("127.0.0.1", port, "/ws/events?token="+url.QueryEscape(token), 5*time.Second)
	if err != nil {
		return IdleMetrics{}, err
	}
	defer ws.close()
	_, _ = ws.recvJSON(3 * time.Second)
	time.Sleep(300 * time.Millisecond)

	rss0, err := ReadProcRSSKiB(pid)
	if err != nil {
		return IdleMetrics{}, err
	}
	rssSamples := []int64{rss0}
	cpuSelf0, cpuChild0, cpuErr0 := ReadProcCPUSec(pid)

	t0 := time.Now()
	deadline := t0.Add(window)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		step := 500 * time.Millisecond
		if rem < step {
			step = rem
		}
		select {
		case <-ctx.Done():
			return IdleMetrics{}, ctx.Err()
		case <-time.After(step):
		}
		if r, rerr := ReadProcRSSKiB(pid); rerr == nil {
			rssSamples = append(rssSamples, r)
		}
	}
	elapsed := time.Since(t0).Seconds()
	if elapsed < 0.001 {
		elapsed = 0.001
	}
	cpuSelf1, cpuChild1, cpuErr1 := ReadProcCPUSec(pid)

	var sumRSS, peakRSS int64
	for _, r := range rssSamples {
		sumRSS += r
		if r > peakRSS {
			peakRSS = r
		}
	}
	meanRSS := float64(sumRSS) / float64(len(rssSamples))

	var selfPct, childPct float64
	if cpuErr0 == nil && cpuErr1 == nil {
		selfPct = round3(((cpuSelf1 - cpuSelf0) / elapsed) * 100.0)
		childPct = round3(((cpuChild1 - cpuChild0) / elapsed) * 100.0)
	}

	return IdleMetrics{
		WindowSec:      round2(elapsed),
		RSSStartMiB:    round2(float64(rssSamples[0]) / 1024.0),
		RSSMeanMiB:     round2(meanRSS / 1024.0),
		RSSPeakMiB:     round2(float64(peakRSS) / 1024.0),
		RSSEndMiB:      round2(float64(rssSamples[len(rssSamples)-1]) / 1024.0),
		DaemonCPUPct:   selfPct,
		ChildrenCPUPct: childPct,
		TotalCPUPct:    round3(selfPct + childPct),
	}, nil
}
