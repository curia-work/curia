package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/secretary"
	"github.com/curia-work/curia/internal/tuiui"
)

const startUsageText = `usage: curia start [-h] [--new] [--restart] [-d] [--secretary-agent {claude,agy}] [--host {tmux,daemon}] [--claude-arg ARG ...] [-- EXTRA_ARG ...]

Open or reload the secretary in its tmux session (default when 'curia' is run with no subcommand).

Options:
  --new                       start a fresh secretary conversation
  --restart                   reload prompt and hooks, keeping the conversation
  -d, --detach                don't switch or attach to tmux
  --secretary-agent AGENT     override secretary_agent (claude or agy)
  --host {tmux,daemon}        override host backend (tmux or daemon)
  --claude-arg ARG            extra argument passed through to the secretary CLI (repeatable)
  -- EXTRA_ARG ...            arguments after '--' are passed verbatim to the secretary CLI
  -h, --help                  show this help message and exit
`

// splitPassthrough splits argv at the first `--` separator.
func splitPassthrough(args []string) (before, after []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

// runStart implements `curia start` (and default `curia` with no subcommand).
func runStart(args []string) int {
	before, after := splitPassthrough(args)
	var opts secretary.StartOptions
	var extra []string

	for i := 0; i < len(before); i++ {
		a := before[i]
		switch {
		case a == "-h" || a == "--help":
			fmt.Print(startUsageText)
			return 0
		case a == "--new":
			opts.New = true
		case a == "--restart":
			opts.Restart = true
		case a == "-d" || a == "--detach":
			opts.Detach = true
		case a == "--secretary-agent":
			if i+1 >= len(before) {
				fmt.Fprintln(os.Stderr, "start: --secretary-agent requires a value (claude or agy)")
				return 2
			}
			i++
			opts.SecretaryAgent = before[i]
		case strings.HasPrefix(a, "--secretary-agent="):
			opts.SecretaryAgent = strings.TrimPrefix(a, "--secretary-agent=")
		case a == "--host":
			if i+1 >= len(before) {
				fmt.Fprintln(os.Stderr, "start: --host requires a value (tmux or daemon)")
				return 2
			}
			i++
			opts.Host = before[i]
		case strings.HasPrefix(a, "--host="):
			opts.Host = strings.TrimPrefix(a, "--host=")
		case a == "--claude-arg":
			if i+1 >= len(before) {
				fmt.Fprintln(os.Stderr, "start: --claude-arg requires a value")
				return 2
			}
			i++
			extra = append(extra, before[i])
		case strings.HasPrefix(a, "--claude-arg="):
			extra = append(extra, strings.TrimPrefix(a, "--claude-arg="))
		default:
			// Unrecognized flags before `--` are forwarded to the secretary CLI (matches bin/curia).
			extra = append(extra, a)
		}
	}
	opts.ExtraArgs = append(extra, after...)

	if opts.Host != "" && opts.Host != "tmux" && opts.Host != "daemon" {
		fmt.Fprintf(os.Stderr, "start: invalid --host %q (expected tmux or daemon)\n", opts.Host)
		return 2
	}

	ctrl := secretary.NewController(config.DefaultHome())
	if err := ctrl.Start(opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// runRun implements `curia run` (invoked inside the secretary's tmux pane).
func runRun(args []string) int {
	before, after := splitPassthrough(args)
	pa, err := parseFlexArgs(before,
		map[string]bool{"new": true, "replace": true, "auto-watch": true},
		map[string]bool{"secretary-agent": true, "wait-pid": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "run: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia run [--new] [--replace] [--secretary-agent {claude,agy}] [-- EXTRA_ARG ...]")
		return 0
	}
	ctrl := secretary.NewController(config.DefaultHome())
	opts := secretary.RunOptions{
		New:            pa.bools["new"],
		Replace:        pa.bools["replace"],
		AutoWatch:      pa.bools["auto-watch"],
		SecretaryAgent: pa.values["secretary-agent"],
		WaitPIDs:       pa.multi["wait-pid"],
		ExtraArgs:      append(pa.pos, after...),
	}
	if err := ctrl.Run(opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// runSilent implements `curia silent` for agy secretary silent turn termination.
func runSilent(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			fmt.Println("usage: curia silent  (end the current agy secretary turn silently with zero text output)")
			return 0
		}
	}
	_, err := secretary.MarkSilentFromEnv(secretary.SilentOptions{
		Home: config.DefaultHome(),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "silent: %v\n", err)
		return 1
	}
	return 0
}

// runDashboard implements `curia dashboard {on|off|layout|show|focus} [notices|queue|status|reminders]`.
func runDashboard(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"once": true, "no-color": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dashboard: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia dashboard {on|off|layout|show|focus} [notices|queue|status|reminders] [--once]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	ctrl := secretary.NewController(home)
	action := pa.pos[0]
	what := ""
	if len(pa.pos) > 1 {
		what = pa.pos[1]
	}
	if what != "" && !secretary.IsDashPane(what) {
		fmt.Fprintf(os.Stderr, "dashboard: invalid pane %q (expected notices|queue|status|reminders)\n", what)
		return 2
	}

	switch action {
	case "show":
		if what == "" {
			what = "status"
		}
		// If --once is requested or stdout is not a TTY, render one snapshot and exit cleanly.
		if pa.bools["once"] || !isStdoutTTY() {
			fmt.Print(ctrl.RenderDashboardPane(what))
			return 0
		}
		// For "status" pane, prefer push-based tuiui when Go daemon is reachable.
		if what == "status" {
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			if err := tuiui.RunDashboard(ctx, tuiui.ClientOptions{
				Home:    home,
				NoColor: pa.bools["no-color"] || os.Getenv("NO_COLOR") != "",
				Out:     os.Stdout,
			}); err == nil {
				return 0
			}
		}
		return runLivePaneLoop(func() string { return ctrl.RenderDashboardPane(what) }, 3*time.Second)

	case "focus":
		if ctrl.Tmux.HasSession(cfg.TmuxSession) {
			if sec := ctrl.Tmux.SecretaryPane(cfg.TmuxSession); sec != "" {
				nxt := ctrl.ToggleDashboardFocus(what, sec)
				if nxt == "" {
					nxt = "equal"
				}
				fmt.Printf("dashboard focus: %s\n", nxt)
			}
		}
		return 0

	case "on", "off":
		if err := ctrl.SetConfigBool("dashboard", action == "on"); err != nil {
			fmt.Fprintf(os.Stderr, "dashboard: %v\n", err)
			return 1
		}
		if ctrl.Tmux.HasSession(cfg.TmuxSession) {
			_ = ctrl.ArrangeDashboard(cfg.TmuxSession)
		}
		fmt.Printf("dashboard %s\n", action)
		return 0

	case "layout":
		if ctrl.Tmux.HasSession(cfg.TmuxSession) {
			_ = ctrl.ArrangeDashboard(cfg.TmuxSession)
			ctrl.ArrangeAllWorkerSidebars()
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "dashboard: unknown action %q (expected on|off|layout|show|focus)\n", action)
		return 2
	}
}

// runSidebar implements `curia sidebar {on|off|layout|show} [WORKER]`.
func runSidebar(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"once": true, "no-color": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sidebar: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia sidebar {on|off|layout|show} [WORKER] [--once]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	ctrl := secretary.NewController(home)
	action := pa.pos[0]
	workerName := ""
	if len(pa.pos) > 1 {
		workerName = pa.pos[1]
	}

	switch action {
	case "show":
		if workerName == "" {
			fmt.Fprintln(os.Stderr, "usage: curia sidebar show <worker>")
			return 2
		}
		if pa.bools["once"] || !isStdoutTTY() {
			fmt.Print(ctrl.RenderWorkerSidebar(workerName))
			return 0
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := tuiui.RunSidebar(ctx, tuiui.ClientOptions{
			Home:    home,
			Worker:  workerName,
			NoColor: pa.bools["no-color"] || os.Getenv("NO_COLOR") != "",
			Out:     os.Stdout,
		}); err == nil {
			return 0
		}
		return runLivePaneLoop(func() string { return ctrl.RenderWorkerSidebar(workerName) }, 3*time.Second)

	case "on", "off":
		if err := ctrl.SetConfigBool("worker_sidebar", action == "on"); err != nil {
			fmt.Fprintf(os.Stderr, "sidebar: %v\n", err)
			return 1
		}
		if ctrl.Tmux.HasSession(cfg.TmuxSession) {
			ctrl.ArrangeAllWorkerSidebars()
		}
		fmt.Printf("worker_sidebar %s\n", action)
		return 0

	case "layout":
		if ctrl.Tmux.HasSession(cfg.TmuxSession) {
			ctrl.ArrangeAllWorkerSidebars()
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "sidebar: unknown action %q (expected on|off|layout|show)\n", action)
		return 2
	}
}

func isStdoutTTY() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func runLivePaneLoop(render func() string, interval time.Duration) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	draw := func() {
		fmt.Print("\033[H\033[2J")
		fmt.Print(render())
	}
	draw()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-ticker.C:
			draw()
		}
	}
}

// Helper for strconv usage if needed by lifecycle commands.
func parseOptionalRunPID(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	return strconv.Atoi(strings.TrimSpace(raw))
}
