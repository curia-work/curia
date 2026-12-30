package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/uds"
)

// Version is set at build time via -ldflags.
var Version = "1.0.0-go"

const helpText = `usage: curia [-h] [-V]
             {init,setup,install,doctor,config,sync,start,daemon,ui,run,spawn,host,host-check,remote-agent,remote-mux,view,attach,status,statusline,health,uds-serve,budget,cost,log,interrupt,close,leftovers,peek,sessions,adopt,shelve,wake,redir,rename,remind,watchdog,watch,silent,slim,show,stale,dnd,discuss,notice,queue,dashboard,sidebar,review,distill,report,send,model,delegate,wait,lifecycle,archive,history,memory,insights,sim,lesson,resurrect-hook,hook,plugin}
             ...

curia — Attention is all you need. (Go single static binary)

Native Go commands (zero Python runtime):
  curia [start] [--new|--restart|-d] [--secretary-agent {claude,agy}]  open or reload the secretary in tmux
  curia init|setup|install [--non-interactive] [--skip-trust] [--json]  initialize ~/.curia and workspace
  curia doctor [--json]             check state dir, config, tools, agents, plugins, and workspace trust
  curia config {show|path|get|set|unset|validate}  inspect or update config.json
  curia sync [init|status|push|pull]  sync personal handbook, memory, notes & queues via private Git repo
  curia plugin {list|info|doctor|install|remove|grant|revoke|NAME ...}  manage external plugins (<home>/plugins/)
  curia daemon {start|stop|status|run|restart}  unified Go HTTP/WS/UDS daemon + embedded Workbench UI
  curia ui [--port P] [--no-open] [--app] [--daemon-url URL] [--dist-dir DIR]  launch Web/PWA Workbench UI
  curia dashboard {on|off|layout|show|focus} [notices|queue|status|reminders]  secretary tmux dashboard panes
  curia sidebar {on|off|layout|show} [WORKER]   worker tmux sidebar pane
  curia silent                      end the current agy secretary turn silently with zero text output
  curia slim [--max-bytes N] [--head N] [--tail N] [--label NAME] [-- CMD ...]  slim noisy command output with full-log offload
  curia remind [WHEN TARGET TEXT...] [--every P|--cron E|--list|--cancel ID|--move ID WHEN]
  curia watchdog [--repair|--once|--json]  check/repair background checker & run watchdog tick
  curia lifecycle {shelve-all|wake-all|reminders} [RUN_PID]  secretary lifecycle jobs
  curia stale [--json]              find potentially out-of-date queue and to-do items
  curia dnd [on|off]                toggle do-not-disturb mode
  curia review [--print]            start daily review worker or print its brief
  curia distill [--since 7d] [--dump-only] [--output PATH] [--dry-run]  distill pure secretary dialogs into personal handbook proposals
  curia status [--all|--shelved|--shelved-limit N|--active|--json]
  curia statusline                  render agy statusLine from stdin (also via argv[0]=curia-agy-statusline)
  curia queue {list|add|move|doctor|number|show} ...
  curia notice {list|add|done} ...
  curia history {search|tail|show|reindex} ...
  curia memory {search|doctor|brief|rebuild} ...
  curia insights [--json]           analyze user communication habits & attention efficiency
  curia lesson TYPE SITUATION CORRECTION  record a secretary lesson into lessons.md
  curia resurrect-hook [SAVE_FILE|--check]  rewrite tmux-resurrect pane commands to resume agent chats
  curia sim ENGINE [SCENARIO] [--name NAME]   launch zero-subscription Go simulated worker
  curia show N                      show full item #N from queue.md or notices.md
  curia report NAME                 submit worker report from stdin
  curia send NAME [--force]         send message from stdin to worker (pure Go, local & remote)
  curia spawn NAME [options]        spawn a local or remote worker (pure Go)
  curia wake NAME [options]         wake a shelved worker (pure Go)
  curia shelve NAME [options]       shelve a worker (pure Go)
  curia close NAME [options]        close a worker with leftover detection (pure Go)
  curia rename OLD NEW              rename a worker across registry/tmux/queue/reminders
  curia redir OLD NEW               redirect worker dirs after a directory move
  curia interrupt NAME              send interrupt key to a running worker
  curia peek NAME [-n N] [--raw]    capture recent pane output and live state
  curia log NAME [-n N]             show recent worker report log entries
  curia model NAME MODEL            switch a worker's model (shelve + quiet wake)
  curia discuss NAME [on|off]       query or toggle worker discussion mode
  curia sessions / adopt SESSION    list or adopt unmanaged Claude Code sessions
  curia delegate BOSS --name NAME   delegate a scoped task to an external worker
  curia wait NAME [--timeout S]     wait for a delegated worker's terminal report
  curia leftovers [NAME] [--kill]   inspect or kill worker leftover processes/containers
  curia archive NAME [options]      archive worker or --subagent record to sharded history
  curia view NAME                   focus a worker's window
  curia watch [--timeout S] [--once] [--batch] [--coalesce-ms MS]
  curia hook EVENT [NAME]           pure-Go hook handler for all active worker/agent/secretary hooks
  curia budget [--until T] [--from T] [--usd N] [--add N] [--off] [--worker NAME]
  curia cost [NAME] [--today] [--since T] [--until T]
  curia health                      ping UDS control server (~/.curia/daemon.sock)
  curia uds-serve [--sock PATH]     run local UDS control server (curia.uds.control-rpc.v1)
  curia remote-agent [--stdio]      run host-wide remote proxy (~/.curia-remote/agent.sock, zero Python)
  curia remote-mux {status|connect|sync-bin}  manage host-level Go SSH multiplexer & SFTP binary sync
  curia host {list|show|add|remove|check|sync}  manage & check remote SSH hosts (zero Python)
  curia host-check TARGET [--dir DIR] [--json]  alias for 'curia host check'
  curia go-daemon {start|stop|status|run}     alias for native Go daemon
  curia tui-dashboard [--once] [--no-color]   pure-push thin TUI dashboard (0 polling/fork)
  curia tui-sidebar [WORKER] [--once]         pure-push thin TUI worker sidebar (0 polling/fork)

Options:
  -h, --help        show this help message and exit
  -V, --version     show curia version and exit
  --version-json    print machine-readable version & protocol JSON
  --self-hash       print SHA-256 hex digest of this curia binary
`

// Run executes the Curia CLI with os.Args-style argv and returns the process exit code.
func Run(argv []string) int {
	if len(argv) == 0 {
		fmt.Print(helpText)
		return 0
	}

	// argv[0] == curia-agy-statusline auto-enters statusline mode (symlink-friendly).
	if filepath.Base(argv[0]) == "curia-agy-statusline" {
		return runStatusline(argv[1:])
	}

	if len(argv) == 1 {
		// No subcommand: `curia` opens the secretary (`start`) natively in Go.
		return runStart(nil)
	}

	cmd := argv[1]
	rest := argv[2:]

	switch cmd {
	case "-h", "--help", "help":
		fmt.Print(helpText)
		return 0
	case "-V", "--version", "version":
		fmt.Printf("curia %s (go)\n", Version)
		return 0
	case "--version-json":
		return runVersionJSON()
	case "--self-hash":
		return runSelfHash()
	case "init", "setup", "install":
		return runInit(rest)
	case "doctor":
		return runDoctor(rest)
	case "config":
		return runConfig(rest)
	case "sync":
		return runSync(rest)
	case "plugin":
		return runPlugin(rest)
	case "start":
		return runStart(rest)
	case "run":
		return runRun(rest)
	case "silent":
		return runSilent(rest)
	case "slim":
		return runSlim(rest)
	case "dashboard":
		return runDashboard(rest)
	case "sidebar":
		return runSidebar(rest)
	case "remind":
		return runRemind(rest)
	case "watchdog":
		return runWatchdog(rest)
	case "lifecycle":
		return runLifecycle(rest)
	case "stale":
		return runStale(rest)
	case "dnd":
		return runDND(rest)
	case "review":
		return runReview(rest)
	case "distill":
		return runDistill(rest)
	case "statusline":
		return runStatusline(rest)
	case "queue":
		return runQueue(rest)
	case "notice":
		return runNotice(rest)
	case "show":
		return runShow(rest)
	case "status":
		return runStatus(rest)
	case "report":
		return runReport(rest)
	case "send":
		return runSend(rest)
	case "spawn":
		return runSpawn(rest)
	case "shelve":
		return runShelve(rest)
	case "wake":
		return runWake(rest)
	case "close":
		return runClose(rest)
	case "rename":
		return runRename(rest)
	case "redir":
		return runRedir(rest)
	case "interrupt":
		return runInterrupt(rest)
	case "peek":
		return runPeek(rest)
	case "log":
		return runLog(rest)
	case "model":
		return runModel(rest)
	case "adopt":
		return runAdopt(rest)
	case "sessions":
		return runSessions(rest)
	case "discuss":
		return runDiscuss(rest)
	case "delegate":
		return runDelegate(rest)
	case "wait":
		return runWait(rest)
	case "leftovers":
		return runLeftovers(rest)
	case "archive":
		return runArchive(rest)
	case "view", "attach":
		return runView(rest)
	case "watch":
		return runWatch(rest)
	case "hook":
		return runHook(rest)
	case "budget":
		return runBudget(rest)
	case "cost":
		return runCost(rest)
	case "health":
		return runHealth(rest)
	case "uds-serve":
		return runUDSServe(rest)
	case "remote-agent":
		return runRemoteAgent(rest)
	case "remote-mux":
		return runRemoteMux(rest)
	case "remote-view":
		return runRemoteView(rest)
	case "host":
		return runHost(rest)
	case "host-check":
		return runHostCheck(rest)
	case "ui":
		return runUI(rest)
	case "memory":
		return runMemory(rest)
	case "history":
		return runHistory(rest)
	case "insights":
		return runInsights(rest)
	case "lesson":
		return runLesson(rest)
	case "resurrect-hook":
		return runResurrectHook(rest)
	case "sim":
		return runSim(rest)
	case "daemon":
		return runDaemon(rest)
	case "go-daemon":
		return runGoDaemon(rest)
	case "tui-dashboard":
		return runTUIDashboard(rest)
	case "tui-sidebar":
		return runTUISidebar(rest)
	default:
		// Leading flags such as `curia --new`, `curia --restart`, `curia -d` route to `start`.
		if len(cmd) > 0 && cmd[0] == '-' {
			return runStart(argv[1:])
		}
		fmt.Fprintf(os.Stderr, "curia: unknown command %q (run 'curia --help' for usage)\n", cmd)
		return 2
	}
}

// tryUDS attempts a fast UDS RPC call if daemon.sock is present.
// Returns (resp, true) when the server responded, or (nil, false) for offline fallback.
func tryUDS(home, method string, params map[string]any) (*uds.Response, bool) {
	sock := config.ControlSocketPath(home)
	if _, err := os.Stat(sock); err != nil {
		return nil, false
	}
	resp, err := uds.NewClient(sock).Call(method, params, uds.DefaultContext())
	if err != nil {
		return nil, false
	}
	return resp, true
}

// tryUDSWithTimeout attempts a UDS RPC call with an explicit timeout (for operations that
// may perform tmux or SSH calls inside the unsandboxed daemon). Returns (nil, false) ONLY
// when daemon.sock is absent/unreachable (dial failure) or when the running daemon does not
// support method yet. Post-connect errors (such as execution timeout) return an error
// response with ok=true so the caller does not duplicate side-effecting operations locally.
func tryUDSWithTimeout(home, method string, params map[string]any, timeout time.Duration) (*uds.Response, bool) {
	sock := config.ControlSocketPath(home)
	if _, err := os.Stat(sock); err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := uds.NewClient(sock).CallContext(ctx, method, params, uds.DefaultContext())
	if err != nil {
		if errors.Is(err, uds.ErrDial) {
			return nil, false
		}
		code := uds.ErrInternalError
		if errors.Is(err, context.DeadlineExceeded) {
			code = uds.ErrTimeout
		}
		return &uds.Response{
			Error: &uds.RPCError{
				Code:    code,
				Message: fmt.Sprintf("daemon UDS %s failed after connecting (not falling back to local execution): %v", method, err),
			},
			ExitCode: 1,
		}, true
	}
	if resp.Error != nil && resp.Error.Code == uds.ErrMethodNotFound {
		return nil, false
	}
	return resp, true
}

func emitUDSResult(resp *uds.Response) int {
	if resp.Error != nil {
		fmt.Fprintln(os.Stderr, resp.Error.Message)
		if resp.ExitCode != 0 {
			return resp.ExitCode
		}
		return 1
	}
	if m, ok := resp.Result.(map[string]any); ok {
		if out, ok := m["stdout"].(string); ok && out != "" {
			fmt.Print(out)
		}
		if errOut, ok := m["stderr"].(string); ok && errOut != "" {
			fmt.Fprint(os.Stderr, errOut)
		}
	}
	if resp.Stderr != "" {
		fmt.Fprint(os.Stderr, resp.Stderr)
	}
	return resp.ExitCode
}
