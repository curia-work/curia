package cli

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/worker"
)

// ---------- rename ----------

func runRename(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rename: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) < 2 {
		fmt.Println("usage: curia rename OLD NEW")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Rename(context.Background(), pa.pos[0], pa.pos[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- redir ----------

func runRedir(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "redir: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) < 2 {
		fmt.Println("usage: curia redir OLD NEW")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Redir(pa.pos[0], pa.pos[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- interrupt ----------

func runInterrupt(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "interrupt: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia interrupt NAME")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Interrupt(context.Background(), pa.pos[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- peek ----------

func runPeek(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"raw": true},
		map[string]bool{"lines": true},
		map[string]string{"-n": "lines"},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "peek: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia peek NAME [-n LINES] [--raw]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	n := 15
	if strings.TrimSpace(os.Getenv("CURIA_SECRETARY")) != "" {
		n = 12
	}
	if pa.hasVal["lines"] {
		v, perr := strconv.Atoi(strings.TrimSpace(pa.values["lines"]))
		if perr != nil || v <= 0 {
			fmt.Fprintf(os.Stderr, "peek: invalid -n %q\n", pa.values["lines"])
			return 2
		}
		n = v
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Peek(context.Background(), pa.pos[0], n, pa.bools["raw"])
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- log ----------

func runLog(args []string) int {
	pa, err := parseFlexArgs(args,
		nil,
		map[string]bool{"lines": true},
		map[string]string{"-n": "lines"},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "log: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia log NAME [-n COUNT]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	n := 3
	if pa.hasVal["lines"] {
		v, perr := strconv.Atoi(strings.TrimSpace(pa.values["lines"]))
		if perr != nil || v <= 0 {
			fmt.Fprintf(os.Stderr, "log: invalid -n %q\n", pa.values["lines"])
			return 2
		}
		n = v
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	out := mgr.Log(pa.pos[0], n)
	if out != "" {
		fmt.Print(out)
	}
	return 0
}

// ---------- model ----------

func runModel(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"force": true, "no-wait": true},
		map[string]bool{"effort": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "model: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) < 2 {
		fmt.Println("usage: curia model NAME MODEL [--force] [--effort LEVEL] [--no-wait]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Model(context.Background(), worker.ModelOptions{
		Name:   pa.pos[0],
		Model:  pa.pos[1],
		Force:  pa.bools["force"],
		Effort: pa.values["effort"],
		NoWait: pa.bools["no-wait"],
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- discuss ----------

func runDiscuss(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "discuss: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia discuss NAME [on|off]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	state := ""
	if len(pa.pos) >= 2 {
		state = pa.pos[1]
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Discuss(context.Background(), pa.pos[0], state)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- sessions ----------

func runSessions(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sessions: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia sessions")
		return 0
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	_, msg := mgr.Sessions()
	fmt.Println(msg)
	return 0
}

// ---------- adopt ----------

func runAdopt(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"wait": true, "no-wait": true},
		map[string]bool{"as": true, "model": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "adopt: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia adopt SESSION [--as NAME] [--model MODEL] [--wait]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Adopt(context.Background(), worker.AdoptOptions{
		Session: pa.pos[0],
		AsName:  pa.values["as"],
		Model:   pa.values["model"],
		Wait:    pa.bools["wait"],
		NoWait:  pa.bools["no-wait"],
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- delegate ----------

func runDelegate(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"no-wait": true},
		map[string]bool{"name": true, "dir": true, "model": true, "agent": true, "ack": true, "budget": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "delegate: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 || !pa.hasVal["name"] {
		fmt.Println("usage: curia delegate BOSS --name NAME [--dir DIR] [--model MODEL] [--agent AGENT] [--ack REASON] [--no-wait]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	var budgetPtr *float64
	if pa.hasVal["budget"] {
		v, perr := strconv.ParseFloat(strings.TrimSpace(pa.values["budget"]), 64)
		if perr != nil {
			fmt.Fprintf(os.Stderr, "delegate: invalid --budget %q\n", pa.values["budget"])
			return 2
		}
		budgetPtr = &v
	}

	task := readStdinIfPiped()

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	res, err := mgr.Delegate(context.Background(), worker.DelegateOptions{
		Boss:      pa.pos[0],
		Name:      pa.values["name"],
		Task:      task,
		Dir:       pa.values["dir"],
		Model:     pa.values["model"],
		Agent:     pa.values["agent"],
		Ack:       pa.values["ack"],
		BudgetUSD: budgetPtr,
		NoWait:    pa.bools["no-wait"],
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(res.Message)
	return 0
}

// ---------- wait ----------

func runWait(args []string) int {
	pa, err := parseFlexArgs(args, nil, map[string]bool{"timeout": true}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wait: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia wait NAME [--timeout SECS]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	timeout := 4 * time.Hour
	if pa.hasVal["timeout"] {
		secs, perr := strconv.Atoi(strings.TrimSpace(pa.values["timeout"]))
		if perr != nil || secs <= 0 {
			fmt.Fprintf(os.Stderr, "wait: invalid --timeout %q\n", pa.values["timeout"])
			return 2
		}
		timeout = time.Duration(secs) * time.Second
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	out, err := mgr.Wait(context.Background(), worker.WaitOptions{
		Name:    pa.pos[0],
		Timeout: timeout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(out)
	return 0
}

// ---------- view / attach ----------

func runView(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "view: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia view NAME")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	mgr := newWorkerManager(config.DefaultHome())
	defer mgr.Shutdown()

	msg, err := mgr.View(context.Background(), pa.pos[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Println(msg)
	return 0
}
