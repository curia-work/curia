package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/simagent"
)

const simCmdHelp = `usage: curia sim ENGINE [SCENARIO] [--name NAME] [--task TASK] [--socket SOCK] [--tmux-session SESS] [--scenario-file PATH] [--emit-reports] [--step-delay S] [--retry-delay S] [--json]
       curia sim exec [curia-sim flags...]

Launch a zero-subscription pure-Go simulated worker in tmux (claude|agy|codex|cursor).

Built-in scenarios:
  normal_lifecycle
  agy_trust_dialog
  claude_permission_gui_approve
  inline_batch_review_roundtrip
  api_retry_recovery
`

func runSim(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(simCmdHelp)
		return 0
	}

	// Internal self-exec mode so single-binary `curia` can run the simulator process
	// directly even when `curia-sim` is not separately installed.
	if args[0] == "exec" {
		return simagent.RunCLI(append([]string{"curia-sim"}, args[1:]...))
	}

	pa, err := parseFlexArgs(args,
		map[string]bool{"json": true, "emit-reports": true},
		map[string]bool{
			"name":          true,
			"task":          true,
			"socket":        true,
			"tmux-session":  true,
			"scenario-file": true,
			"step-delay":    true,
			"retry-delay":   true,
			"sim-bin":       true,
		},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "curia sim: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Print(simCmdHelp)
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	engine := pa.pos[0]
	scenario := "normal_lifecycle"
	if len(pa.pos) >= 2 {
		scenario = pa.pos[1]
	}

	home := config.DefaultHome()
	cfg := config.Load(home)

	tmuxSess := pa.values["tmux-session"]
	if tmuxSess == "" {
		tmuxSess = cfg.TmuxSession
	}
	tmuxSock := pa.values["socket"]
	if tmuxSock == "" {
		tmuxSock = strings.TrimSpace(os.Getenv("CURIA_SIM_TMUX_SOCKET"))
	}
	if tmuxSock == "" {
		tmuxSock = cfg.TmuxSocket
	}

	var stepDelay, retryDelay time.Duration
	if pa.hasVal["step-delay"] {
		if f, err := strconv.ParseFloat(pa.values["step-delay"], 64); err == nil && f >= 0 {
			stepDelay = time.Duration(f * float64(time.Second))
		}
	}
	if pa.hasVal["retry-delay"] {
		if f, err := strconv.ParseFloat(pa.values["retry-delay"], 64); err == nil && f >= 0 {
			retryDelay = time.Duration(f * float64(time.Second))
		}
	}

	curiaBin, _ := os.Executable()
	res, err := simagent.LaunchWorker(context.Background(), simagent.LaunchOptions{
		Home:         home,
		Engine:       engine,
		Scenario:     scenario,
		ScenarioFile: pa.values["scenario-file"],
		Name:         pa.values["name"],
		Task:         pa.values["task"],
		TmuxSession:  tmuxSess,
		TmuxSocket:   tmuxSock,
		TmuxTmpDir:   os.Getenv("TMUX_TMPDIR"),
		SimBin:       pa.values["sim-bin"],
		CuriaBin:     curiaBin,
		EmitReports:  pa.bools["emit-reports"],
		StepDelay:    stepDelay,
		RetryDelay:   retryDelay,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "curia sim: %v\n", err)
		return 1
	}

	if pa.bools["json"] {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return 0
	}

	fmt.Println(cfg.Tr(
		fmt.Sprintf("已启动零订阅模拟 worker：%s（engine=%s, scenario=%s）", res.Session, res.Engine, res.Scenario),
		fmt.Sprintf("Simulated worker started: %s (engine=%s, scenario=%s)", res.Session, res.Engine, res.Scenario),
	))
	win := res.Window
	if win == "" {
		win = "-"
	}
	pane := res.PaneID
	if pane == "" {
		pane = "-"
	}
	fmt.Printf("- tmux: %s:%s (%s / %s)\n", res.TmuxSession, res.Session, win, pane)
	sockFlag := ""
	if res.TmuxSocket != "" {
		sockFlag = fmt.Sprintf("-L %s ", res.TmuxSocket)
	}
	fmt.Printf("- attach: tmux %sattach -t %s:%s\n", sockFlag, res.TmuxSession, res.Session)
	return 0
}
