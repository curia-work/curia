package tuiui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/util"
)

// ClientOptions configures the push-based thin TUI client (0 local polling/fork).
type ClientOptions struct {
	Home    string
	URL     string // optional override, defaults to daemon.json url
	Token   string // optional override, defaults to daemon.token
	Worker  string // target worker for sidebar mode
	Width   int
	Height  int
	NoColor bool
	Once    bool      // render initial snapshot and exit immediately
	Out     io.Writer // output writer
}

// ResolveEndpoint discovers daemon HTTP URL and token from options or $CURIA_HOME.
func ResolveEndpoint(opts ClientOptions) (string, string, error) {
	home := opts.Home
	if home == "" {
		home = config.DefaultHome()
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.URL), "/")
	token := strings.TrimSpace(opts.Token)
	if baseURL == "" {
		info, err := daemon.ReadDaemonInfo(home)
		if err != nil {
			return "", "", fmt.Errorf("daemon not running in %s: %w", home, err)
		}
		baseURL = strings.TrimRight(info.URL, "/")
	}
	if token == "" {
		token = daemon.ReadDaemonToken(home)
	}
	if token == "" {
		return "", "", errors.New("daemon.token not found")
	}
	return baseURL, token, nil
}

// FetchState performs a single HTTP GET /api/state to seed the TUI view.
func FetchState(ctx context.Context, baseURL, token string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/state", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	cli := &http.Client{Timeout: 5 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /api/state returned %d", resp.StatusCode)
	}
	var state map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		return nil, err
	}
	return state, nil
}

// RenderDashboard renders a pure-push ANSI dashboard frame from a daemon state snapshot.
func RenderDashboard(state map[string]any, width int, noColor bool) string {
	if width <= 0 {
		width = 96
	}
	bold := func(s string) string {
		if noColor {
			return s
		}
		return "\x1b[1m" + s + "\x1b[0m"
	}
	dim := func(s string) string {
		if noColor {
			return s
		}
		return "\x1b[2m" + s + "\x1b[0m"
	}
	cyan := func(s string) string {
		if noColor {
			return s
		}
		return "\x1b[36m" + s + "\x1b[0m"
	}
	yellow := func(s string) string {
		if noColor {
			return s
		}
		return "\x1b[33m" + s + "\x1b[0m"
	}
	green := func(s string) string {
		if noColor {
			return s
		}
		return "\x1b[32m" + s + "\x1b[0m"
	}

	var b strings.Builder
	srv, _ := state["server"].(map[string]any)
	host := strField(srv, "hostname")
	if host == "" {
		host = "local"
	}
	ver := strField(srv, "version")
	b.WriteString(bold(cyan("CURIA DASHBOARD")) + " " + dim(fmt.Sprintf("[%s · %s · push]", host, ver)) + "\n")
	b.WriteString(strings.Repeat("─", minInt(width, 96)) + "\n")

	// Workers section
	workers := sliceMaps(state["workers"])
	b.WriteString(bold(fmt.Sprintf("Workers (%d)", len(workers))) + "\n")
	if len(workers) == 0 {
		b.WriteString("  " + dim("(no active workers)") + "\n")
	} else {
		for _, w := range workers {
			name := strField(w, "name")
			status := strField(w, "status")
			model := strField(w, "model")
			summary := strField(w, "last_summary")
			if summary == "" {
				summary = strField(w, "task")
			}
			summary = truncateStr(strings.ReplaceAll(summary, "\n", " "), maxInt(20, width-42))
			stLabel := status
			switch strings.ToUpper(status) {
			case "DONE":
				stLabel = green(status)
			case "NEED_DECISION", "BLOCKED", "WAITING_PERMISSION":
				stLabel = yellow(status)
			}
			fmt.Fprintf(&b, "  %-16s %-14s %-16s %s\n", name, stLabel, truncateStr(model, 16), summary)
		}
	}

	// Queue / Decisions section
	qMap, _ := state["queue"].(map[string]any)
	todo := sliceMaps(qMap["todo"])
	doing := sliceMaps(qMap["doing"])
	b.WriteString("\n" + bold(fmt.Sprintf("Decisions (doing:%d · todo:%d)", len(doing), len(todo))) + "\n")
	if len(doing) == 0 && len(todo) == 0 {
		b.WriteString("  " + dim("(queue empty)") + "\n")
	} else {
		for _, it := range append(doing, todo...) {
			num := fmtNum(it["num"])
			txt := truncateStr(strField(it, "text"), maxInt(20, width-12))
			fmt.Fprintf(&b, "  %s %s\n", yellow(num), txt)
		}
	}

	// Notices section
	nMap, _ := state["notices"].(map[string]any)
	openNotices := sliceMaps(nMap["open"])
	b.WriteString("\n" + bold(fmt.Sprintf("Notices (%d open)", len(openNotices))) + "\n")
	if len(openNotices) == 0 {
		b.WriteString("  " + dim("(no open notices)") + "\n")
	} else {
		for _, it := range openNotices {
			num := fmtNum(it["num"])
			txt := truncateStr(strField(it, "text"), maxInt(20, width-12))
			fmt.Fprintf(&b, "  %s %s\n", cyan(num), txt)
		}
	}

	// Reminders section
	rems := sliceMaps(state["reminders"])
	if len(rems) > 0 {
		b.WriteString("\n" + bold(fmt.Sprintf("Reminders (%d)", len(rems))) + "\n")
		for _, r := range rems {
			fmt.Fprintf(&b, "  %s %s → %s  %s\n", strField(r, "id"), strField(r, "due"), strField(r, "target"), truncateStr(strField(r, "text"), maxInt(16, width-36)))
		}
	}

	return b.String()
}

// RenderSidebar renders a pure-push narrow sidebar focused on one worker from daemon state.
func RenderSidebar(state map[string]any, workerName string, width int, noColor bool) string {
	if width <= 0 {
		width = 40
	}
	bold := func(s string) string {
		if noColor {
			return s
		}
		return "\x1b[1m" + s + "\x1b[0m"
	}
	dim := func(s string) string {
		if noColor {
			return s
		}
		return "\x1b[2m" + s + "\x1b[0m"
	}
	cyan := func(s string) string {
		if noColor {
			return s
		}
		return "\x1b[36m" + s + "\x1b[0m"
	}

	var b strings.Builder
	title := workerName
	if title == "" {
		title = "overview"
	}
	b.WriteString(bold(cyan("SIDEBAR · "+title)) + "\n")
	b.WriteString(strings.Repeat("─", minInt(width, 60)) + "\n")

	var target map[string]any
	workers := sliceMaps(state["workers"])
	for _, w := range workers {
		if workerName != "" && strField(w, "name") == workerName {
			target = w
			break
		}
	}
	if target != nil {
		fmt.Fprintf(&b, "Status : %s\n", strField(target, "status"))
		fmt.Fprintf(&b, "Model  : %s\n", strField(target, "model"))
		fmt.Fprintf(&b, "Mode   : %s\n", strField(target, "mode"))
		fmt.Fprintf(&b, "Dir    : %s\n", truncateStr(strField(target, "dir"), maxInt(12, width-10)))
		if sum := strField(target, "last_summary"); sum != "" {
			fmt.Fprintf(&b, "Latest : %s\n", truncateStr(strings.ReplaceAll(sum, "\n", " "), maxInt(12, width-10)))
		}
	} else if workerName != "" {
		b.WriteString(dim(fmt.Sprintf("worker %q not registered", workerName)) + "\n")
	} else {
		fmt.Fprintf(&b, "Active workers: %d\n", len(workers))
		for _, w := range workers {
			fmt.Fprintf(&b, " • %s [%s]\n", strField(w, "name"), strField(w, "status"))
		}
	}

	// Open notices & decisions counts
	qMap, _ := state["queue"].(map[string]any)
	nMap, _ := state["notices"].(map[string]any)
	b.WriteString("\n" + dim(fmt.Sprintf("Queue: %d todo / %d doing · Notices: %d",
		len(sliceMaps(qMap["todo"])), len(sliceMaps(qMap["doing"])), len(sliceMaps(nMap["open"])))) + "\n")
	return b.String()
}

// RunStream connects to daemon `/ws/events`, renders initial state, and re-renders
// ONLY on pushed events (0 local polling, 0 local forks) until ctx is cancelled.
func RunStream(ctx context.Context, opts ClientOptions, render func(state map[string]any) string) error {
	baseURL, token, err := ResolveEndpoint(opts)
	if err != nil {
		return err
	}
	out := opts.Out
	if out == nil {
		return errors.New("output writer is required")
	}

	state, err := FetchState(ctx, baseURL, token)
	if err != nil {
		return err
	}
	if !opts.Once && !opts.NoColor {
		_, _ = io.WriteString(out, "\x1b[?1049h\x1b[?25l")
		defer func() {
			_, _ = io.WriteString(out, "\x1b[?25h\x1b[?1049l")
		}()
	}
	lastFrame := ""
	writeFrame := func(st map[string]any) {
		body := render(st)
		if !opts.Once && body == lastFrame {
			return
		}
		lastFrame = body
		if !opts.Once && !opts.NoColor {
			_, _ = io.WriteString(out, "\x1b[H"+strings.ReplaceAll(strings.TrimRight(body, "\n"), "\n", "\x1b[K\r\n")+"\x1b[K\x1b[J")
			return
		}
		_, _ = io.WriteString(out, body)
	}
	writeFrame(state)
	if opts.Once {
		return nil
	}

	wsURL, err := httpToWSURL(baseURL, "/ws/events?token="+url.QueryEscape(token))
	if err != nil {
		return err
	}
	ws, err := DialWS(ctx, wsURL, nil)
	if err != nil {
		return err
	}
	defer ws.Close()

	// Cancel watcher closes WS immediately when ctx cancels.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.Close()
		case <-done:
		}
	}()

	for ctx.Err() == nil {
		ev, err := ws.ReadJSON(2 * time.Second)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		evType := strField(ev, "type")
		payload, _ := ev["payload"].(map[string]any)
		switch evType {
		case "state.updated":
			if nextState, ok := payload["state"].(map[string]any); ok {
				state = nextState
				writeFrame(state)
			}
		case "queue.updated":
			if q, ok := payload["queue"].(map[string]any); ok {
				state["queue"] = q
			}
			if n, ok := payload["notices"].(map[string]any); ok {
				state["notices"] = n
			}
			writeFrame(state)
		case "todo_done", "decision_answered", "worker_shelved", "reminder_cancelled", "reminder.fired":
			if refreshed, rerr := FetchState(ctx, baseURL, token); rerr == nil {
				state = refreshed
				writeFrame(state)
			}
		}
	}
	return nil
}

// RunDashboard runs the pure-push Curia Dashboard client.
func RunDashboard(ctx context.Context, opts ClientOptions) error {
	return RunStream(ctx, opts, func(state map[string]any) string {
		return RenderDashboard(state, opts.Width, opts.NoColor)
	})
}

// RunSidebar runs the pure-push Curia Sidebar client.
func RunSidebar(ctx context.Context, opts ClientOptions) error {
	return RunStream(ctx, opts, func(state map[string]any) string {
		return RenderSidebar(state, opts.Worker, opts.Width, opts.NoColor)
	})
}

func httpToWSURL(baseURL, pathWithQuery string) (string, error) {
	u, err := url.Parse(util.HTTPToWSURL(baseURL))
	if err != nil {
		return "", err
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		u.Scheme = "ws"
	}
	pq, err := url.Parse(pathWithQuery)
	if err != nil {
		return "", err
	}
	u.Path = pq.Path
	u.RawQuery = pq.RawQuery
	return u.String(), nil
}

func strField(m map[string]any, key string) string { return util.MapStr(m, key) }

func sliceMaps(v any) []map[string]any {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func fmtNum(v any) string {
	if v == nil {
		return "·"
	}
	switch t := v.(type) {
	case float64:
		return fmt.Sprintf("#%d", int(t))
	case int:
		return fmt.Sprintf("#%d", t)
	default:
		return fmt.Sprintf("#%v", t)
	}
}

func truncateStr(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
