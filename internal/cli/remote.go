package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/uds"
)

func runSelfHash() int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "self-hash: %v\n", err)
		return 1
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	sum, _, err := remote.FileSHA256(exe)
	if err != nil {
		fmt.Fprintf(os.Stderr, "self-hash: %v\n", err)
		return 1
	}
	fmt.Println(sum)
	return 0
}

func runVersionJSON() int {
	out := map[string]any{
		"version":  Version,
		"os":       runtime.GOOS,
		"arch":     runtime.GOARCH,
		"protocol": remote.ProtocolID,
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, err2 := filepath.EvalSymlinks(exe); err2 == nil {
			exe = resolved
		}
		if sum, _, err2 := remote.FileSHA256(exe); err2 == nil {
			out["sha256"] = sum
		}
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
	return 0
}

// ---------- remote-agent ----------

func runRemoteAgent(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"stdio": true},
		map[string]bool{"sock": true, "remote-dir": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-agent: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia remote-agent [--stdio] [--sock PATH] [--remote-dir DIR]")
		return 0
	}

	ag := remote.NewRemoteAgent(remote.RemoteAgentOptions{
		RemoteDir:  pa.values["remote-dir"],
		SocketPath: pa.values["sock"],
		In:         os.Stdin,
		Out:        os.Stdout,
		Version:    Version,
	})
	if err := ag.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "remote-agent: %v\n", err)
		return 1
	}
	defer ag.Close()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	done := make(chan struct{})
	go func() {
		ag.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-sigCh:
		_ = ag.Close()
		<-done
	}
	return 0
}

// ---------- remote-view ----------

func runRemoteView(args []string) int {
	pa, err := parseFlexArgs(args, nil, map[string]bool{"retry-delay": true}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-view: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia remote-view NAME [--retry-delay SECS]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	retryDelay := 2 * time.Second
	if pa.hasVal["retry-delay"] {
		secs, perr := strconv.ParseFloat(strings.TrimSpace(pa.values["retry-delay"]), 64)
		if perr != nil || secs < 0 {
			fmt.Fprintf(os.Stderr, "remote-view: invalid --retry-delay %q\n", pa.values["retry-delay"])
			return 2
		}
		retryDelay = time.Duration(secs * float64(time.Second))
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := mgr.RunRemoteView(ctx, pa.pos[0], retryDelay); err != nil {
		fmt.Fprintf(os.Stderr, "remote-view: %v\n", err)
		return 1
	}
	return 0
}

// ---------- remote-mux ----------

func runRemoteMux(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("usage: curia remote-mux {status|connect|sync-bin} ...")
		return 0
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "status":
		return runRemoteMuxStatus(rest)
	case "connect":
		return runRemoteMuxConnect(rest)
	case "sync-bin":
		return runRemoteMuxSyncBin(rest)
	default:
		fmt.Fprintf(os.Stderr, "remote-mux: unknown action %q (expected status|connect|sync-bin)\n", action)
		return 2
	}
}

func runRemoteMuxStatus(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, map[string]bool{"ssh-config": true}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-mux status: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia remote-mux status [TARGET] [--ssh-config PATH] [--json]")
		return 0
	}
	var sshCfg *remote.SSHConfig
	if pa.values["ssh-config"] != "" {
		sshCfg = remote.LoadSSHConfigFile(pa.values["ssh-config"], "")
	} else {
		sshCfg = remote.LoadDefaultSSHConfig()
	}

	var targets []string
	if len(pa.pos) > 0 {
		targets = pa.pos
	} else {
		cfg := config.Load(config.DefaultHome())
		if rawHosts, ok := cfg.Raw["hosts"].(map[string]any); ok {
			for k, v := range rawHosts {
				if hm, ok := v.(map[string]any); ok {
					if t, _ := hm["ssh_target"].(string); t != "" {
						targets = append(targets, t)
						continue
					}
					if t, _ := hm["host"].(string); t != "" {
						targets = append(targets, t)
						continue
					}
				}
				targets = append(targets, k)
			}
		}
	}

	entries := make([]map[string]any, 0, len(targets))
	for _, t := range targets {
		resolved, err := sshCfg.Resolve(t)
		if err != nil {
			entries = append(entries, map[string]any{"target": t, "error": err.Error()})
			continue
		}
		entries = append(entries, map[string]any{
			"target":                t,
			"host_key":              resolved.CanonicalHostKey(),
			"address":               resolved.Address(),
			"user":                  resolved.User,
			"identity_files":        resolved.IdentityFiles,
			"proxy_jump":            resolved.ProxyJump,
			"server_alive_interval": resolved.ServerAliveInterval.String(),
			"strict_host_key":       resolved.StrictHostKeyChecking,
		})
	}
	b, _ := json.MarshalIndent(map[string]any{
		"protocol": remote.ProtocolID,
		"hosts":    entries,
	}, "", "  ")
	fmt.Println(string(b))
	return 0
}

func runRemoteMuxSyncBin(args []string) int {
	pa, err := parseFlexArgs(args,
		nil,
		map[string]bool{"remote-dir": true, "bin": true, "ssh-config": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-mux sync-bin: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia remote-mux sync-bin TARGET [--remote-dir DIR] [--bin PATH] [--ssh-config PATH]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	target := pa.pos[0]
	var sshCfg *remote.SSHConfig
	if pa.values["ssh-config"] != "" {
		sshCfg = remote.LoadSSHConfigFile(pa.values["ssh-config"], "")
	} else {
		sshCfg = remote.LoadDefaultSSHConfig()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	bundle, _, err := remote.DialSSH(ctx, target, remote.DialOptions{SSHConfig: sshCfg})
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-mux sync-bin: dial %s: %v\n", target, err)
		return 1
	}
	defer bundle.Close()

	var provider remote.BinaryProvider = remote.DefaultBinaryProvider{}
	if binPath := pa.values["bin"]; binPath != "" {
		provider = remote.BinaryProviderFunc(func(_, _ string) (string, error) {
			return binPath, nil
		})
	}
	res, err := remote.EnsureRemoteBinary(ctx, bundle.Client, remote.DeployOptions{
		RemoteDir: pa.values["remote-dir"],
		Version:   Version,
		Provider:  provider,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-mux sync-bin: %v\n", err)
		return 1
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
	return 0
}

func runRemoteMuxConnect(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"deploy": true, "tmux": true, "no-reconnect": true},
		map[string]bool{"remote-dir": true, "remote-bin": true, "remote-sock": true, "tmux-session": true, "ssh-config": true, "sock": true, "worker": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-mux connect: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia remote-mux connect TARGET [--deploy] [--tmux] [--tmux-session NAME] [--remote-dir DIR] [--remote-bin PATH] [--remote-sock PATH] [--ssh-config PATH]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	target := pa.pos[0]
	var sshCfg *remote.SSHConfig
	if pa.values["ssh-config"] != "" {
		sshCfg = remote.LoadSSHConfigFile(pa.values["ssh-config"], "")
	} else {
		sshCfg = remote.LoadDefaultSSHConfig()
	}

	home := config.DefaultHome()
	srv := uds.NewServer(home, pa.values["sock"])
	if err := srv.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "remote-mux connect: start local UDS server: %v\n", err)
		return 1
	}
	defer srv.Close()

	var deployOpts *remote.DeployOptions
	if pa.bools["deploy"] {
		deployOpts = &remote.DeployOptions{
			RemoteDir: pa.values["remote-dir"],
			Version:   Version,
		}
	}

	mux, err := remote.NewHostMux(remote.HostMuxOptions{
		Target:            target,
		Dial:              remote.DialOptions{SSHConfig: sshCfg},
		Dispatcher:        &remote.LocalUDSDispatcher{Server: srv},
		Deploy:            deployOpts,
		RemoteDir:         pa.values["remote-dir"],
		RemoteBinaryPath:  pa.values["remote-bin"],
		RemoteAgentSock:   pa.values["remote-sock"],
		EnableChannel2:    pa.bools["tmux"],
		RemoteTmuxSession: pa.values["tmux-session"],
		AutoReconnect:     !pa.bools["no-reconnect"],
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-mux connect: %v\n", err)
		return 1
	}
	defer mux.Close()

	if spec := pa.values["worker"]; spec != "" {
		w, tok, ok := strings.Cut(spec, "=")
		if !ok || w == "" || tok == "" {
			fmt.Fprintln(os.Stderr, "remote-mux connect: --worker must be NAME=TOKEN")
			return 2
		}
		if err := mux.Auth().RegisterWorker(w, tok); err != nil {
			fmt.Fprintf(os.Stderr, "remote-mux connect: %v\n", err)
			return 1
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = mux.Connect(ctx)
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote-mux connect: %v\n", err)
		return 1
	}

	b, _ := json.Marshal(mux.Status())
	fmt.Println(string(b))

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	<-sigCh
	return 0
}

// ---------- Remote-Mode CLI Routing (Zero Python on Remote Host) ----------

func emitMuxFrame(resp *remote.MuxFrame) int {
	if resp == nil {
		fmt.Fprintln(os.Stderr, "remote-agent: empty response")
		return 1
	}
	if resp.Stdout != "" {
		fmt.Print(resp.Stdout)
	}
	if resp.Stderr != "" {
		fmt.Fprint(os.Stderr, resp.Stderr)
	}
	if !resp.OK {
		if resp.Error != "" && !strings.Contains(resp.Stderr, resp.Error) {
			fmt.Fprintln(os.Stderr, resp.Error)
		}
		if resp.ReturnCode != 0 {
			return resp.ReturnCode
		}
		return 1
	}
	return resp.ReturnCode
}

func tryRemoteReport(name, body, convID string) (int, bool) {
	env, ok := remote.DetectRemoteEnv()
	if !ok {
		return 0, false
	}
	worker := env.Worker
	if worker == "" {
		worker = name
	}
	client := remote.NewAgentClient(env.SocketPath, worker, env.Token)
	params := map[string]any{
		"name":    name,
		"body":    body,
		"conv_id": convID,
	}
	retryDelays := []time.Duration{500 * time.Millisecond, 1000 * time.Millisecond}
	var (
		resp *remote.MuxFrame
		err  error
	)
	for attempt := 0; attempt <= len(retryDelays); attempt++ {
		resp, err = client.Call("report", params)
		if err == nil || !remote.IsDialError(err) {
			break
		}
		if attempt < len(retryDelays) {
			time.Sleep(retryDelays[attempt])
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "report (remote-agent): %v\nhint: remote bridge socket %s is unreachable (the local `curia daemon` / HostMux may not be running). Run `curia daemon start` on the local machine, then retry `curia report %s`.\n",
			err, env.SocketPath, worker)
		return 1, true
	}
	rc := emitMuxFrame(resp)
	if rc == 0 && resp != nil && resp.OK {
		markRemoteTurnReported(env.SocketPath, worker, body)
	}
	return rc, true
}

func remoteWorkerStateDir(socketPath, worker string) string {
	if strings.TrimSpace(socketPath) == "" || strings.TrimSpace(worker) == "" {
		return ""
	}
	if err := remote.ValidateWorkerName(worker); err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(socketPath), "workers", worker)
}

func markRemoteTurnReported(socketPath, worker, body string) {
	wDir := remoteWorkerStateDir(socketPath, worker)
	if wDir == "" {
		return
	}
	typ := uds.ReportType(uds.ParseReport(body))
	switch typ {
	case "DONE", "FAILED", "BLOCKED", "NEED_DECISION", "WAITING":
		_ = os.MkdirAll(wDir, 0o700)
		_ = os.WriteFile(filepath.Join(wDir, "reported"), []byte(typ+"\n"), 0o600)
		_ = os.Remove(filepath.Join(wDir, "offline-stop-nags"))
	}
}

func remoteOfflineStopFallback(env *remote.RemoteEnv, event, protoArg, worker string, rawStdin []byte, dialErr error) (int, bool) {
	if env == nil || (event != "agent-stop" && event != "worker-stop" && event != "cursor-stop") {
		return 0, false
	}
	wDir := remoteWorkerStateDir(env.SocketPath, worker)
	if wDir != "" {
		repPath := filepath.Join(wDir, "reported")
		if _, err := os.Stat(repPath); err == nil {
			_ = os.Remove(repPath)
			_ = os.Remove(filepath.Join(wDir, "offline-stop-nags"))
			fmt.Println("{}")
			return 0, true
		}
	}

	var payload map[string]any
	if len(strings.TrimSpace(string(rawStdin))) > 0 {
		_ = json.Unmarshal(rawStdin, &payload)
	}
	// Do not nag on subagents or explicit error/cancel stops.
	if payload != nil {
		cid, _ := payload["conversationId"].(string)
		root, _ := payload["rootConversationId"].(string)
		if cid != "" && root != "" && cid != root {
			fmt.Println("{}")
			return 0, true
		}
		if reason, _ := payload["terminationReason"].(string); reason == "ERROR" || reason == "USER_CANCELED" {
			fmt.Println("{}")
			return 0, true
		}
		if st, _ := payload["status"].(string); st != "" && st != "completed" {
			fmt.Println("{}")
			return 0, true
		}
	}

	proto := strings.ToLower(strings.TrimSpace(protoArg))
	if event == "cursor-stop" {
		proto = "cursor"
	} else if event == "worker-stop" {
		proto = "claude"
	}
	if proto == "" || proto == worker {
		proto = "agy"
	}

	nagged := 0
	if payload != nil {
		switch v := payload["executionNum"].(type) {
		case float64:
			nagged = int(v)
		case int:
			nagged = v
		}
		if b, _ := payload["continuationActive"].(bool); b && nagged < 1 {
			nagged = 1
		}
		if b, _ := payload["stop_hook_active"].(bool); b && nagged < 1 {
			nagged = 1
		}
		switch v := payload["loop_count"].(type) {
		case float64:
			if int(v) > nagged {
				nagged = int(v)
			}
		case int:
			if v > nagged {
				nagged = v
			}
		}
	}
	nagFile := ""
	if wDir != "" {
		nagFile = filepath.Join(wDir, "offline-stop-nags")
		if b, err := os.ReadFile(nagFile); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > nagged {
				nagged = n
			}
		}
	}

	// Allow at most 1 offline retry so we never loop when the bridge stays down.
	if nagged >= 1 {
		if nagFile != "" {
			_ = os.Remove(nagFile)
		}
		fmt.Println("{}")
		return 0, true
	}
	if nagFile != "" {
		_ = os.MkdirAll(wDir, 0o700)
		_ = os.WriteFile(nagFile, []byte(strconv.Itoa(nagged+1)), 0o600)
	}

	curiaBin := "curia"
	if exe, err := os.Executable(); err == nil && exe != "" {
		curiaBin = exe
	}
	reason := fmt.Sprintf(
		"结束本轮前必须执行 `%s report %s`（stdin 传入汇报正文，TYPE 为 DONE / FAILED / BLOCKED / NEED_DECISION / WAITING 之一）。当前检测到远端回传通道临时不可达（%v），请立即重试执行 `curia report %s`；若仍失败，请在最终回复中明确写明回传失败及任务结果。",
		curiaBin, worker, dialErr, worker,
	)
	var reply map[string]any
	switch proto {
	case "agy":
		reply = map[string]any{"decision": "continue", "reason": reason}
	case "cursor":
		reply = map[string]any{"followup_message": reason}
	default:
		reply = map[string]any{"decision": "block", "reason": reason}
	}
	if b, err := json.Marshal(reply); err == nil {
		fmt.Println(string(b))
	}
	return 0, true
}

func clearRemoteTurnMarkers(socketPath, worker string) {
	if wDir := remoteWorkerStateDir(socketPath, worker); wDir != "" {
		_ = os.Remove(filepath.Join(wDir, "reported"))
		_ = os.Remove(filepath.Join(wDir, "offline-stop-nags"))
	}
}

func stopResponseAllowedTurnEnd(resp *remote.MuxFrame) bool {
	if resp == nil || !resp.OK {
		return false
	}
	trimmed := strings.TrimSpace(resp.Stdout)
	if trimmed == "" || trimmed == "{}" {
		return true
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(trimmed), &parsed) != nil || parsed == nil {
		return false
	}
	if d, _ := parsed["decision"].(string); d == "block" || d == "continue" {
		return false
	}
	if fm, _ := parsed["followup_message"].(string); strings.TrimSpace(fm) != "" {
		return false
	}
	return true
}

func shouldClearRemoteMarkersOnHook(event, protoArg string, rawStdin []byte, resp *remote.MuxFrame) bool {
	switch event {
	case "agent-start", "worker-session-start", "cursor-session-start", "cursor-prompt":
		return true
	case "agent-prompt":
		p := strings.ToLower(strings.TrimSpace(protoArg))
		if p == "codex" || p == "cursor" {
			return true
		}
		// For agy PreInvocation, only clear on invocationNum == 0 (start of a fresh turn),
		// never mid-turn (invocationNum >= 1) right after calling `curia report`.
		var payload map[string]any
		if len(strings.TrimSpace(string(rawStdin))) > 0 && json.Unmarshal(rawStdin, &payload) == nil && payload != nil {
			if rawInv, exists := payload["invocationNum"]; exists {
				switch v := rawInv.(type) {
				case float64:
					return int(v) == 0
				case int:
					return v == 0
				}
			}
		}
		return false
	case "agent-stop", "worker-stop", "cursor-stop":
		return stopResponseAllowedTurnEnd(resp)
	default:
		return false
	}
}

func tryRemoteHook(event, name string, rawStdin []byte) (int, bool) {
	env, ok := remote.DetectRemoteEnv()
	if !ok {
		return 0, false
	}
	worker := env.Worker
	if worker == "" {
		worker = name
	}
	params := map[string]any{
		"event": event,
		"name":  worker,
		"stdin": string(rawStdin),
	}
	if name != "" && name != worker {
		// Preserve protocol argument (e.g. `curia hook agent-start agy`) without clobbering worker identity.
		params["protocol"] = name
	}
	if rc := os.Getenv("CURIA_RC"); rc != "" {
		params["rc"] = rc
	}
	if len(strings.TrimSpace(string(rawStdin))) > 0 {
		var stdinJSON map[string]any
		if json.Unmarshal(rawStdin, &stdinJSON) == nil {
			if (event == "agent-prompt" || event == "agent-stop") &&
				(strings.EqualFold(strings.TrimSpace(name), "agy") || stdinJSON["conversationId"] != nil) {
				sid := ""
				for _, k := range []string{"conversationId", "session_id", "conversation_id"} {
					if s, ok := stdinJSON[k].(string); ok && strings.TrimSpace(s) != "" {
						sid = strings.TrimSpace(s)
						break
					}
				}
				if sid != "" {
					if steps, _ := transcript.ExtractAgyLiveStepsBySessionID("", sid); len(steps) > 0 {
						if len(steps) > 50 {
							steps = steps[:50]
						}
						stdinJSON["curia_live_steps"] = steps
					}
				}
			}
			params["stdin_json"] = stdinJSON
		}
	}
	client := remote.NewAgentClient(env.SocketPath, worker, env.Token)
	resp, err := client.Call("hook", params)
	if err != nil {
		if code, handled := remoteOfflineStopFallback(env, event, name, worker, rawStdin, err); handled {
			return code, true
		}
		fmt.Fprintf(os.Stderr, "hook (remote-agent): %v\n", err)
		return 1, true
	}
	if shouldClearRemoteMarkersOnHook(event, name, rawStdin, resp) {
		clearRemoteTurnMarkers(env.SocketPath, worker)
	}
	return emitMuxFrame(resp), true
}

func tryRemoteWatch(timeoutSec int, once, batch bool, coalesceMs int, convID string) (int, bool) {
	env, ok := remote.DetectRemoteEnv()
	if !ok {
		return 0, false
	}
	client := remote.NewAgentClient(env.SocketPath, env.Worker, env.Token)
	outcome, err := client.WatchSubscribe(map[string]any{
		"owner":       "worker:" + env.Worker,
		"timeout_sec": timeoutSec,
		"once":        once,
		"batch":       batch,
		"coalesce_ms": coalesceMs,
		"conv_id":     convID,
	}, func(formatted string) error {
		clearRemoteTurnMarkers(env.SocketPath, env.Worker)
		_, werr := os.Stdout.WriteString(formatted)
		return werr
	})
	if err != nil {
		if outcome != nil && outcome.Reason == "broken_pipe" {
			return 1, true
		}
		fmt.Fprintf(os.Stderr, "watch (remote-agent): %v\n", err)
		return 1, true
	}
	if outcome != nil {
		if outcome.Stderr != "" {
			fmt.Fprint(os.Stderr, outcome.Stderr)
		}
		return outcome.ExitCode, true
	}
	return 0, true
}

func tryRemoteSend(name, text string, force bool) (int, bool) {
	env, ok := remote.DetectRemoteEnv()
	if !ok {
		return 0, false
	}
	client := remote.NewAgentClient(env.SocketPath, env.Worker, env.Token)
	resp, err := client.Call("send.message", map[string]any{
		"name":  name,
		"text":  text,
		"force": force,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "send (remote-agent): %v\n", err)
		return 1, true
	}
	return emitMuxFrame(resp), true
}

func tryRemoteStatusline(raw string, noColor bool, agyDataDir string) (int, bool) {
	env, ok := remote.DetectRemoteEnv()
	if !ok {
		return 0, false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil || len(payload) == 0 {
		return 0, true
	}
	client := remote.NewAgentClient(env.SocketPath, env.Worker, env.Token)
	resp, err := client.Call("statusline.query", map[string]any{
		"payload":      payload,
		"worker":       env.Worker,
		"no_color":     noColor,
		"agy_data_dir": agyDataDir,
	})
	if err != nil {
		return 0, true
	}
	if resp.Stdout != "" {
		fmt.Print(resp.Stdout)
	}
	return resp.ReturnCode, true
}

func tryRemoteHealth() (int, bool) {
	env, ok := remote.DetectRemoteEnv()
	if !ok {
		return 0, false
	}
	client := remote.NewAgentClient(env.SocketPath, env.Worker, env.Token)
	resp, err := client.Call("health.ping", map[string]any{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "health (remote-agent): %v\n", err)
		return 1, true
	}
	if !resp.OK {
		fmt.Fprintln(os.Stderr, resp.Error)
		return 1, true
	}
	b, _ := json.MarshalIndent(resp.Payload, "", "  ")
	fmt.Println(string(b))
	return 0, true
}
