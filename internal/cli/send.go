package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/worker"
)

// runSend delivers a message from stdin to a running worker in pure Go (zero Python fallback).
// Supports Claude (direct UDS / tmux), Codex, Cursor, Agy (UMB watch queue / forced paste),
// external plugin agents, remote SSH workers, and remote-agent forwarded calls.
func runSend(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"force": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "send: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia send NAME [--force]  (reads message from stdin)")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	bodyBytes, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "send: read stdin: %v\n", err)
		return 1
	}

	// Remote worker mode: forward through remote-agent (zero Python; daemon enforces allowlist).
	if _, isRemote := remote.DetectRemoteEnv(); isRemote {
		code, _ := tryRemoteSend(pa.pos[0], string(bodyBytes), pa.bools["force"])
		return code
	}

	home := config.DefaultHome()
	mgr := newWorkerManager(home)
	defer mgr.Shutdown()

	// Fast path over local UDS Control Server ONLY for non-remote local workers when
	// Claude UDS peer messaging is not requested (so UDS daemon handles doorbell broadcast directly).
	cfg := config.Load(home)
	useUDS := true
	if w, lerr := mgr.Registry.Lookup(mgr.ResolveName(pa.pos[0]), false); lerr == nil && w != nil {
		if w.String("host") != "" {
			useUDS = false
		}
		agent := strings.ToLower(w.String("agent"))
		if (agent == "" || agent == "claude") && cfg.UmbClaudeUDS && !pa.bools["force"] {
			useUDS = false
		}
	}
	if useUDS {
		params := map[string]any{
			"name":  pa.pos[0],
			"text":  string(bodyBytes),
			"force": pa.bools["force"],
		}
		if resp, ok := tryUDS(home, "send.message", params); ok {
			return emitUDSResult(resp)
		}
	}

	res, err := mgr.Send(context.Background(), worker.SendOptions{
		Name:  pa.pos[0],
		Text:  string(bodyBytes),
		Force: pa.bools["force"],
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	fmt.Println(res.Message)
	return 0
}
