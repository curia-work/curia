package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/worker"
)

func newWorkerManager(home string) *worker.Manager {
	if home == "" {
		home = config.DefaultHome()
	}
	return worker.NewManager(worker.Options{
		Home: home,
	})
}

func readStdinIfPiped() string {
	fi, err := os.Stdin.Stat()
	if err == nil && (fi.Mode()&os.ModeCharDevice) != 0 {
		return ""
	}
	b, err := io.ReadAll(os.Stdin)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func resolveCLIRelativePath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || filepath.IsAbs(trimmed) || trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		return p
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return abs
	}
	return p
}

// ---------- spawn ----------

func runSpawn(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"discuss": true, "no-wait": true},
		map[string]bool{
			"dir": true, "host": true, "model": true, "agent": true,
			"for": true, "budget": true, "effort": true, "task": true,
			"brief-file": true,
		},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spawn: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia spawn NAME [--dir DIR] [--host HOST] [--model MODEL] [--agent AGENT] [--discuss] [--for WORKER] [--budget USD] [--effort LEVEL] [--brief-file PATH]... [--no-wait] [TASK]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	var budgetUSD float64
	if pa.hasVal["budget"] {
		v, perr := strconv.ParseFloat(strings.TrimSpace(pa.values["budget"]), 64)
		if perr != nil {
			fmt.Fprintf(os.Stderr, "spawn: invalid --budget %q\n", pa.values["budget"])
			return 2
		}
		budgetUSD = v
	}

	task := strings.TrimSpace(pa.values["task"])
	if task == "" && len(pa.pos) > 1 {
		task = strings.TrimSpace(strings.Join(pa.pos[1:], " "))
	}
	if task == "" {
		task = readStdinIfPiped()
	}

	home := config.DefaultHome()
	host := pa.values["host"]
	dir := pa.values["dir"]
	if strings.TrimSpace(host) == "" {
		dir = resolveCLIRelativePath(dir)
	}
	var briefFiles []string
	if len(pa.multi["brief-file"]) > 0 {
		briefFiles = make([]string, len(pa.multi["brief-file"]))
		for i, bf := range pa.multi["brief-file"] {
			briefFiles[i] = resolveCLIRelativePath(bf)
		}
	}

	if resp, ok := tryUDSWithTimeout(home, "worker.spawn", map[string]any{
		"name":        pa.pos[0],
		"task":        task,
		"brief_files": briefFiles,
		"dir":         dir,
		"host":        host,
		"model":       pa.values["model"],
		"agent":       pa.values["agent"],
		"discuss":     pa.bools["discuss"],
		"for":         pa.values["for"],
		"budget":      budgetUSD,
		"effort":      pa.values["effort"],
		"no_wait":     pa.bools["no-wait"],
	}, 95*time.Second); ok {
		return emitUDSResult(resp)
	}

	mgr := newWorkerManager(home)
	defer mgr.Shutdown()

	res, err := mgr.Spawn(context.Background(), worker.SpawnOptions{
		Name:       pa.pos[0],
		Task:       task,
		BriefFiles: briefFiles,
		Dir:        dir,
		Host:       host,
		Model:      pa.values["model"],
		Agent:      pa.values["agent"],
		Discuss:    pa.bools["discuss"],
		ForWorker:  pa.values["for"],
		BudgetUSD:  budgetUSD,
		Effort:     pa.values["effort"],
		NoWait:     pa.bools["no-wait"],
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- shelve ----------

func runShelve(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"force": true, "handoff": true},
		map[string]bool{"note": true, "as": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "shelve: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia shelve NAME [--note TEXT] [--as NAME] [--force] [--handoff]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	home := config.DefaultHome()
	if resp, ok := tryUDSWithTimeout(home, "worker.shelve", map[string]any{
		"name":    pa.pos[0],
		"note":    pa.values["note"],
		"as":      pa.values["as"],
		"force":   pa.bools["force"],
		"handoff": pa.bools["handoff"],
	}, 45*time.Second); ok {
		return emitUDSResult(resp)
	}

	mgr := newWorkerManager(home)
	defer mgr.Shutdown()

	res, err := mgr.Shelve(context.Background(), worker.ShelveOptions{
		Name:    pa.pos[0],
		Note:    pa.values["note"],
		AsName:  pa.values["as"],
		Force:   pa.bools["force"],
		Handoff: pa.bools["handoff"],
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	if res.WindowKillFailed {
		if res.Warning != "" {
			fmt.Fprintln(os.Stderr, res.Warning)
		}
		return 1
	}
	return 0
}

// ---------- wake ----------

// normalizeWakeArgs handles `--brief` with optional path argument (`--brief`, `--brief PATH`, `--brief=PATH`).
func normalizeWakeArgs(args []string) (useBrief bool, briefPath string, rest []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if a == "--brief" {
			useBrief = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				// Only consume next arg as brief path if we already saw the worker name OR there is another positional later.
				// Count positional args before this point: if >=1, next non-flag is brief path.
				if countPositionals(rest) >= 1 {
					i++
					briefPath = args[i]
				}
			}
			continue
		}
		if strings.HasPrefix(a, "--brief=") {
			useBrief = true
			briefPath = strings.TrimPrefix(a, "--brief=")
			continue
		}
		rest = append(rest, a)
	}
	return useBrief, briefPath, rest
}

func countPositionals(args []string) int {
	valFlags := map[string]bool{"--model": true, "--dir": true, "--effort": true}
	n := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if valFlags[a] {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		n++
	}
	return n
}

func runWake(args []string) int {
	useBrief, briefPath, cleaned := normalizeWakeArgs(args)
	pa, err := parseFlexArgs(cleaned,
		map[string]bool{"no-wait": true, "quiet": true},
		map[string]bool{"model": true, "dir": true, "effort": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wake: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia wake NAME [--model MODEL] [--dir DIR] [--brief [PATH]] [--effort LEVEL] [--no-wait]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	instruction := ""
	if !pa.bools["quiet"] {
		instruction = readStdinIfPiped()
	}

	home := config.DefaultHome()
	resolvedBriefPath := resolveCLIRelativePath(briefPath)
	if resp, ok := tryUDSWithTimeout(home, "worker.wake", map[string]any{
		"name":        pa.pos[0],
		"model":       pa.values["model"],
		"dir":         pa.values["dir"],
		"brief":       useBrief,
		"brief_path":  resolvedBriefPath,
		"effort":      pa.values["effort"],
		"instruction": instruction,
		"quiet":       pa.bools["quiet"],
		"no_wait":     pa.bools["no-wait"],
	}, 95*time.Second); ok {
		return emitUDSResult(resp)
	}

	mgr := newWorkerManager(home)
	defer mgr.Shutdown()

	res, err := mgr.Wake(context.Background(), worker.WakeOptions{
		Name:        pa.pos[0],
		Model:       pa.values["model"],
		Dir:         pa.values["dir"],
		UseBrief:    useBrief,
		BriefPath:   resolvedBriefPath,
		Effort:      pa.values["effort"],
		Instruction: instruction,
		Quiet:       pa.bools["quiet"],
		NoWait:      pa.bools["no-wait"],
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- close ----------

func runClose(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"kill-leftovers": true, "force": true},
		nil,
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "close: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia close NAME [--kill-leftovers] [--force]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	home := config.DefaultHome()
	if resp, ok := tryUDSWithTimeout(home, "worker.close", map[string]any{
		"name":           pa.pos[0],
		"kill_leftovers": pa.bools["kill-leftovers"],
		"force":          pa.bools["force"],
	}, 45*time.Second); ok {
		return emitUDSResult(resp)
	}

	mgr := newWorkerManager(home)
	defer mgr.Shutdown()

	res, err := mgr.Close(context.Background(), worker.CloseOptions{
		Name:          pa.pos[0],
		KillLeftovers: pa.bools["kill-leftovers"],
		Force:         pa.bools["force"],
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	if res.WindowKillFailed {
		if res.Warning != "" {
			fmt.Fprintln(os.Stderr, res.Warning)
		}
		return 1
	}
	return 0
}

// ---------- leftovers ----------

func runLeftovers(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"kill": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "leftovers: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia leftovers [NAME] [--kill]")
		return 0
	}
	name := ""
	if len(pa.pos) > 0 {
		name = pa.pos[0]
	}

	home := config.DefaultHome()
	if resp, ok := tryUDSWithTimeout(home, "worker.leftovers", map[string]any{
		"name":             name,
		"kill":             pa.bools["kill"],
		"caller_tmux_pane": os.Getenv("TMUX_PANE"),
	}, 45*time.Second); ok {
		return emitUDSResult(resp)
	}

	mgr := newWorkerManager(home)
	defer mgr.Shutdown()

	res, err := mgr.Leftovers(worker.LeftoversOptions{
		Name:           name,
		Kill:           pa.bools["kill"],
		CallerTmuxPane: os.Getenv("TMUX_PANE"),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if res.Message != "" {
		fmt.Println(res.Message)
	}
	for _, w := range res.Warnings {
		fmt.Fprintln(os.Stderr, w)
	}
	if len(res.Errors) > 0 {
		for _, e := range res.Errors {
			fmt.Fprintln(os.Stderr, e)
		}
		return 1
	}
	return 0
}

// ---------- archive ----------

func runArchive(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"subagent": true},
		map[string]bool{"summary": true, "tags": true, "files": true, "task": true, "dir": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "archive: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia archive NAME [--summary TEXT] [--tags TAGS] [--files FILES] [--subagent] [--task TEXT] [--dir DIR]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	body := ""
	if pa.bools["subagent"] {
		b, rerr := io.ReadAll(os.Stdin)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "archive: read stdin: %v\n", rerr)
			return 1
		}
		body = string(b)
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Archive(worker.ArchiveOptions{
		Name:     pa.pos[0],
		Summary:  pa.values["summary"],
		Tags:     pa.multi["tags"],
		Files:    pa.multi["files"],
		Subagent: pa.bools["subagent"],
		Task:     pa.values["task"],
		Dir:      pa.values["dir"],
		Body:     body,
		Stderr:   os.Stderr,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}
