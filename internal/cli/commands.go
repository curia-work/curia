package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/statusline"
	"github.com/curia-work/curia/internal/uds"
)

// ---------- statusline ----------

func runStatusline(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			fmt.Println("usage: curia statusline  (reads agy statusLine JSON from stdin)")
			return 0
		}
	}
	rawBytes, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if err != nil {
		return 0
	}
	raw := strings.TrimSpace(string(rawBytes))
	if raw == "" {
		return 0
	}

	home := config.DefaultHome()
	_, noColor := os.LookupEnv("NO_COLOR")
	ttl := 3
	if v := strings.TrimSpace(os.Getenv("CURIA_STATUSLINE_TTL")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			ttl = n
		}
	}
	worker := os.Getenv("CURIA_WORKER")
	bridgeSock := os.Getenv("CURIA_BRIDGE_SOCK")
	agyDataDir := os.Getenv("AGY_DATA_DIR")

	// 0. Remote worker mode: route directly over `~/.curia-remote/agent.sock` (zero Python).
	if code, handled := tryRemoteStatusline(raw, noColor, agyDataDir); handled {
		return code
	}

	// 1. Fast path: try UDS Control Server (~/.curia/daemon.sock) when running.
	sock := config.ControlSocketPath(home)
	if _, err := os.Stat(sock); err == nil {
		var payload map[string]any
		if json.Unmarshal([]byte(raw), &payload) == nil && len(payload) > 0 {
			params := map[string]any{
				"payload":      payload,
				"no_color":     noColor,
				"worker":       worker,
				"bridge_sock":  bridgeSock,
				"agy_data_dir": agyDataDir,
				"ttl_seconds":  ttl,
			}
			if cw := strings.TrimSpace(os.Getenv("CURIA_CTX_WARN_TOKENS")); cw != "" {
				if n, err := strconv.Atoi(cw); err == nil {
					params["ctx_warn_tokens"] = n
				}
			}
			if resp, err := uds.NewClient(sock).Call("statusline.render", params, uds.DefaultContext()); err == nil && resp.Error == nil {
				if m, ok := resp.Result.(map[string]any); ok {
					if out, ok := m["output"].(string); ok && out != "" {
						fmt.Print(out)
					}
				}
				return resp.ExitCode
			}
		}
	}

	// 2. Offline pure-Go fallback: direct SQLite WAL + quota + events-watch.lock + TTL cache.
	opts := statusline.Options{
		Home:       home,
		Worker:     worker,
		BridgeSock: bridgeSock,
		AgyDataDir: agyDataDir,
		NoColor:    noColor,
		TTLSeconds: ttl,
	}
	r := statusline.NewRenderer()
	res := r.RenderRaw(raw, opts, ttl > 0)
	if res.Output != "" {
		fmt.Print(res.Output)
	}
	return 0
}

// ---------- queue ----------

func runQueue(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("usage: curia queue {list|add|move|doctor|number|show} ...")
		return 0
	}
	home := config.DefaultHome()
	action := args[0]
	rest := args[1:]

	switch action {
	case "list":
		pa, err := parseFlexArgs(rest, map[string]bool{"all": true}, map[string]bool{"older": true}, map[string]string{"-a": "all"})
		if err != nil {
			fmt.Fprintf(os.Stderr, "queue list: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia queue list [--older DAYS] [-a|--all]")
			return 0
		}
		var older *int
		params := map[string]any{"all": pa.bools["all"]}
		if pa.hasVal["older"] {
			n, err := strconv.Atoi(pa.values["older"])
			if err != nil {
				fmt.Fprintf(os.Stderr, "queue list: invalid --older value: %s\n", pa.values["older"])
				return 2
			}
			older = &n
			params["older_days"] = n
		}
		if resp, ok := tryUDS(home, "queue.list", params); ok {
			return emitUDSResult(resp)
		}
		svc := uds.NewService(home)
		defer svc.Close()
		res, err := svc.QueueList(older, pa.bools["all"])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(res["stdout"].(string))
		return 0

	case "add":
		pa, err := parseFlexArgs(rest,
			map[string]bool{"asked": true, "later": true, "idea": true},
			map[string]bool{"worker": true, "priority": true},
			nil,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "queue add: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia queue add [--asked|--later|--idea] [--worker W] [--priority high|medium|low] TEXT...")
			return 0
		}
		flagCount := 0
		for _, k := range []string{"asked", "later", "idea"} {
			if pa.bools[k] {
				flagCount++
			}
		}
		if flagCount > 1 {
			fmt.Fprintln(os.Stderr, "queue add: one of --asked, --later, --idea")
			return 1
		}
		text := strings.TrimSpace(strings.Join(pa.pos, " "))
		if text == "" {
			fmt.Fprintln(os.Stderr, "queue add: what is the question?")
			return 1
		}
		sec := "todo"
		if pa.bools["asked"] {
			sec = "doing"
		} else if pa.bools["later"] {
			sec = "later"
		} else if pa.bools["idea"] {
			sec = "ideas"
		}
		params := map[string]any{
			"text":     text,
			"section":  sec,
			"worker":   pa.values["worker"],
			"priority": pa.values["priority"],
		}
		if resp, ok := tryUDS(home, "queue.add", params); ok {
			return emitUDSResult(resp)
		}
		svc := uds.NewService(home)
		defer svc.Close()
		res, err := svc.QueueAdd(text, sec, pa.values["worker"], pa.values["priority"])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(res["stdout"].(string))
		return 0

	case "move":
		pa, err := parseFlexArgs(rest, nil, map[string]bool{"note": true}, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "queue move: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia queue move NUMBER SECTION [--note NOTE]")
			return 0
		}
		if len(pa.pos) < 2 {
			fmt.Fprintln(os.Stderr, "usage: curia queue move NUMBER SECTION [--note NOTE]")
			return 2
		}
		numStr := strings.TrimPrefix(pa.pos[0], "#")
		num, err := strconv.Atoi(numStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "queue move: invalid item number %q\n", pa.pos[0])
			return 1
		}
		to := pa.pos[1]
		note := pa.values["note"]
		params := map[string]any{"num": num, "to": to, "note": note}
		if resp, ok := tryUDS(home, "queue.move", params); ok {
			return emitUDSResult(resp)
		}
		svc := uds.NewService(home)
		defer svc.Close()
		res, err := svc.QueueMove(num, to, note)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(res["stdout"].(string))
		return 0

	case "doctor":
		pa, err := parseFlexArgs(rest, map[string]bool{"fix": true}, nil, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "queue doctor: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia queue doctor [--fix]")
			return 0
		}
		if resp, ok := tryUDS(home, "queue.doctor", map[string]any{"fix": pa.bools["fix"]}); ok {
			return emitUDSResult(resp)
		}
		svc := uds.NewService(home)
		defer svc.Close()
		res, code, err := svc.QueueDoctor(pa.bools["fix"])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(res["stdout"].(string))
		return code

	case "number":
		if resp, ok := tryUDS(home, "queue.number", map[string]any{}); ok {
			return emitUDSResult(resp)
		}
		svc := uds.NewService(home)
		defer svc.Close()
		res, err := svc.QueueNumber()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(res["stdout"].(string))
		return 0

	case "show":
		return runShow(rest)

	default:
		fmt.Fprintf(os.Stderr, "queue: unknown action %q (expected list|add|move|doctor|number|show)\n", action)
		return 2
	}
}

// ---------- notice ----------

func runNotice(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("usage: curia notice {list|add|done} ...")
		return 0
	}
	home := config.DefaultHome()
	action := args[0]
	rest := args[1:]

	switch action {
	case "list":
		if resp, ok := tryUDS(home, "notice.list", map[string]any{}); ok {
			return emitUDSResult(resp)
		}
		svc := uds.NewService(home)
		defer svc.Close()
		res, err := svc.NoticeList()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(res["stdout"].(string))
		return 0

	case "add":
		pa, err := parseFlexArgs(rest, nil, map[string]bool{"from": true, "worker": true}, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "notice add: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia notice add [--from WORKER] TEXT...")
			return 0
		}
		from, text := resolveNoticeAddArgs(home, pa)
		if text == "" {
			fmt.Fprintln(os.Stderr, "notice add: what should the user do?")
			return 1
		}
		params := map[string]any{"text": text, "from": from}
		if resp, ok := tryUDS(home, "notice.add", params); ok {
			return emitUDSResult(resp)
		}
		svc := uds.NewService(home)
		defer svc.Close()
		res, err := svc.NoticeAdd(text, from)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(res["stdout"].(string))
		return 0

	case "done":
		pa, err := parseFlexArgs(rest, nil, nil, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "notice done: %v\n", err)
			return 2
		}
		if pa.bools["help"] || len(pa.pos) == 0 {
			fmt.Println("usage: curia notice done NUMBER")
			if pa.bools["help"] {
				return 0
			}
			return 2
		}
		num, err := strconv.Atoi(strings.TrimPrefix(pa.pos[0], "#"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "notice done: invalid number %q\n", pa.pos[0])
			return 1
		}
		if resp, ok := tryUDS(home, "notice.done", map[string]any{"num": num}); ok {
			return emitUDSResult(resp)
		}
		svc := uds.NewService(home)
		defer svc.Close()
		res, err := svc.NoticeDone(num)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(res["stdout"].(string))
		return 0

	default:
		fmt.Fprintf(os.Stderr, "notice: unknown action %q (expected list|add|done)\n", action)
		return 2
	}
}

// resolveNoticeAddArgs extracts (from, text) for `curia notice add`.
// Supports `--from WORKER` / `--worker WORKER`, as well as shorthand positional
// `curia notice add secretary "..."` or `curia notice add <worker> "..."` so the
// worker name is always formatted as `[worker]` in notices.md instead of leaking
// bare into the body text.
func resolveNoticeAddArgs(home string, pa *parsedArgs) (string, string) {
	from := strings.TrimSpace(pa.values["from"])
	if from == "" {
		from = strings.TrimSpace(pa.values["worker"])
	}
	pos := pa.pos
	if from == "" && len(pos) >= 2 {
		cand := strings.TrimSpace(pos[0])
		if strings.HasPrefix(cand, "[") && strings.HasSuffix(cand, "]") && !strings.ContainsAny(cand, " \t\r\n") {
			if inner := strings.Trim(cand, "[]"); inner != "" {
				from = inner
				pos = pos[1:]
			}
		} else if isNoticePositionalWorker(home, cand, pos) {
			from = cand
			pos = pos[1:]
		}
	}
	return from, strings.TrimSpace(strings.Join(pos, " "))
}

func isNoticePositionalWorker(home, cand string, pos []string) bool {
	if cand == "" || strings.ContainsAny(cand, " \t\r\n[]") {
		return false
	}
	if cand == "secretary" {
		return true
	}
	if home != "" {
		if reg, err := registry.New(home).Read(); err == nil && reg != nil {
			if _, ok := reg.Workers[cand]; ok {
				return true
			}
		}
	}
	// If invoked as `curia notice add <worker-slug> "<body text>"` with a clear
	// hyphen/underscore worker slug and a quoted/multi-token body, treat pos[0] as worker.
	if len(pos) == 2 && isNoticeWorkerSlug(cand) && looksLikeNoticeBody(pos[1]) {
		return true
	}
	return false
}

func isNoticeWorkerSlug(s string) bool {
	if len(s) < 2 || len(s) > 64 {
		return false
	}
	hasSep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return false
		}
		if c == '-' || c == '_' {
			hasSep = true
			continue
		}
		if !isAlphaNum {
			return false
		}
	}
	return hasSep
}

func looksLikeNoticeBody(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	if strings.ContainsAny(trimmed, " \t\n") || strings.Contains(trimmed, "://") {
		return true
	}
	for _, r := range trimmed {
		if r > 127 {
			return true
		}
	}
	return false
}

// ---------- show ----------

func runShow(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "show: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia show NUMBER")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	home := config.DefaultHome()
	if resp, ok := tryUDS(home, "queue.show", map[string]any{"number": pa.pos[0]}); ok {
		return emitUDSResult(resp)
	}
	svc := uds.NewService(home)
	defer svc.Close()
	res, err := svc.Show(pa.pos[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Print(res["stdout"].(string))
	return 0
}

// ---------- status ----------

func runStatus(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"all": true, "shelved": true, "active": true, "json": true},
		map[string]bool{"shelved-limit": true},
		map[string]string{"-a": "all"},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "status: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia status [-a|--all] [--shelved] [--shelved-limit N] [--active] [--json]")
		return 0
	}
	var shLimit *int
	if pa.hasVal["shelved-limit"] {
		n, err := strconv.Atoi(pa.values["shelved-limit"])
		if err != nil {
			fmt.Fprintf(os.Stderr, "status: invalid --shelved-limit %q\n", pa.values["shelved-limit"])
			return 2
		}
		shLimit = &n
	}
	format := "text"
	if pa.bools["json"] {
		format = "json"
	}
	home := config.DefaultHome()
	compact := strings.TrimSpace(os.Getenv("CURIA_SECRETARY")) != ""
	params := map[string]any{
		"all":         pa.bools["all"],
		"shelved":     pa.bools["shelved"],
		"active_only": pa.bools["active"],
		"compact":     compact,
		"format":      format,
	}
	if shLimit != nil {
		params["shelved_limit"] = *shLimit
	}
	if resp, ok := tryUDS(home, "status.query", params); ok {
		return emitUDSResult(resp)
	}
	svc := uds.NewService(home)
	defer svc.Close()
	res, errMsg, code := svc.Status(uds.StatusQueryOptions{
		All:          pa.bools["all"],
		Shelved:      pa.bools["shelved"],
		ShelvedLimit: shLimit,
		ActiveOnly:   pa.bools["active"],
		Compact:      compact,
		Format:       format,
	})
	if errMsg != "" {
		fmt.Fprintln(os.Stderr, errMsg)
		return code
	}
	fmt.Print(res["stdout"].(string))
	return code
}

// ---------- report ----------

func runReport(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "report: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia report NAME  (reads report body from stdin)")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	bodyBytes, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "report: read stdin: %v\n", err)
		return 1
	}
	convID := os.Getenv("CURSOR_CONVERSATION_ID")
	if convID == "" {
		convID = os.Getenv("ANTIGRAVITY_CONVERSATION_ID")
	}
	if code, handled := tryRemoteReport(pa.pos[0], string(bodyBytes), convID); handled {
		return code
	}
	home := config.DefaultHome()
	params := map[string]any{
		"name":    pa.pos[0],
		"body":    string(bodyBytes),
		"conv_id": convID,
	}
	if resp, ok := tryUDS(home, "report.submit", params); ok {
		return emitUDSResult(resp)
	}
	svc := uds.NewService(home)
	defer svc.Close()
	res, errCode, errMsg, code := svc.ReportSubmit(pa.pos[0], string(bodyBytes), convID)
	if errCode != "" {
		fmt.Fprintln(os.Stderr, errMsg)
		return code
	}
	fmt.Print(res["stdout"].(string))
	return code
}

// ---------- health & uds-serve ----------

func runHealth(args []string) int {
	pa, err := parseFlexArgs(args, nil, map[string]bool{"sock": true}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "health: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia health [--sock PATH]")
		return 0
	}
	if pa.values["sock"] == "" {
		if code, handled := tryRemoteHealth(); handled {
			return code
		}
	}
	home := config.DefaultHome()
	sock := pa.values["sock"]
	if sock == "" {
		sock = config.ControlSocketPath(home)
	}
	resp, err := uds.NewClient(sock).Call("health.ping", map[string]any{}, uds.DefaultContext())
	if err != nil {
		fmt.Fprintf(os.Stderr, "health: unreachable (%s): %v\n", sock, err)
		return 1
	}
	if resp.Error != nil {
		fmt.Fprintln(os.Stderr, resp.Error.Message)
		return 1
	}
	b, _ := json.MarshalIndent(resp.Result, "", "  ")
	fmt.Println(string(b))
	return 0
}

func runUDSServe(args []string) int {
	pa, err := parseFlexArgs(args, nil, map[string]bool{"sock": true}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uds-serve: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia uds-serve [--sock PATH]")
		return 0
	}
	home := config.DefaultHome()
	srv := uds.NewServer(home, pa.values["sock"])
	if err := srv.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "uds-serve: %v\n", err)
		return 1
	}
	defer srv.Close()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	return 0
}
