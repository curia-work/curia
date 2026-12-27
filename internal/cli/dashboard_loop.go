package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/secretary"
)

const (
	dashRefreshInterval     = 2 * time.Second
	dashSpendRefreshTTL     = 60 * time.Second
	dashAliveRefreshTTL     = 9 * time.Second
	dashStatusAgeRefreshTTL = 20 * time.Second
	dashPaneCheckInterval   = 10 * time.Second
)

func getTerminalSize(fd int) (cols, rows int) {
	ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil || ws == nil || ws.Col == 0 || ws.Row == 0 {
		return 60, 12
	}
	return int(ws.Col), int(ws.Row)
}

func enableCbreak(fd int) (*unix.Termios, bool) {
	orig, err := unix.IoctlGetTermios(fd, termiosGetReq)
	if err != nil || orig == nil {
		return nil, false
	}
	raw := *orig
	raw.Lflag &^= unix.ICANON | unix.ECHO
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, termiosSetReq, &raw); err != nil {
		return nil, false
	}
	return orig, true
}

func restoreTermios(fd int, orig *unix.Termios) {
	if orig != nil {
		_ = unix.IoctlSetTermios(fd, termiosSetReq, orig)
	}
}

func appendFileStatSig(b *strings.Builder, path string) {
	st, err := os.Stat(path)
	if err != nil {
		b.WriteString("0|")
		return
	}
	b.WriteByte('1')
	b.WriteByte(':')
	b.WriteString(strconv.FormatInt(st.Size(), 10))
	b.WriteByte(':')
	b.WriteString(strconv.FormatInt(st.ModTime().UnixNano(), 10))
	b.WriteByte('|')
}

// dashboardWatchSig computes a lightweight stat-only fingerprint of the files backing a dashboard pane.
// When this signature (along with viewport size and interaction state) is unchanged, the loop skips
// re-reading and re-parsing large markdown/JSON files.
func dashboardWatchSig(home, what string) string {
	var b strings.Builder
	b.Grow(128)
	appendFileStatSig(&b, filepath.Join(home, "config.json"))
	switch what {
	case "notices":
		appendFileStatSig(&b, filepath.Join(home, "notices.md"))
	case "queue":
		appendFileStatSig(&b, filepath.Join(home, "queue.md"))
	case "reminders":
		appendFileStatSig(&b, filepath.Join(home, "reminders.json"))
	default: // "status"
		appendFileStatSig(&b, filepath.Join(home, "registry.json"))
		workersDir := filepath.Join(home, "workers")
		if entries, err := os.ReadDir(workersDir); err == nil {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				if e.IsDir() {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			for _, name := range names {
				b.WriteString(name)
				b.WriteByte('=')
				appendFileStatSig(&b, filepath.Join(workersDir, name, "busy"))
			}
		}
	}
	return b.String()
}

func workerSidebarWatchSig(home, workerName string) string {
	var b strings.Builder
	b.Grow(128)
	appendFileStatSig(&b, filepath.Join(home, "config.json"))
	appendFileStatSig(&b, filepath.Join(home, "registry.json"))
	appendFileStatSig(&b, filepath.Join(home, "workers", workerName, "busy"))
	appendFileStatSig(&b, filepath.Join(home, "reports", workerName+".log"))
	return b.String()
}

func openedMapSig(opened map[string]bool) string {
	if len(opened) == 0 {
		return ""
	}
	keys := make([]string, 0, len(opened))
	for k, v := range opened {
		if v {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	return strings.Join(keys, "\x00")
}

func equalBoolMap(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	if (a == nil) != (b == nil) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func cloneBoolMap(m map[string]bool) map[string]bool {
	if m == nil {
		return nil
	}
	cp := make(map[string]bool, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

// dashLoopEngine encapsulates dirty-detection and TTL throttling for a dashboard pane loop
// so unchanged backing files do not trigger full re-parse/re-render on every 2s tick.
type dashLoopEngine struct {
	home       string
	what       string
	noColor    bool
	renderFn   func(what string, opts secretary.DashRenderOptions) secretary.DashViewResult
	spendFn    func(now time.Time) string
	aliveFn    func() map[string]bool
	spendTTL   time.Duration
	aliveTTL   time.Duration
	statusAge  time.Duration

	lastFileSig   string
	lastCols      int
	lastRows      int
	lastTop       int
	lastOpenedSig string
	lastSpendLine string
	lastAliveWins map[string]bool
	lastRenderAt  time.Time
	lastFrame     string
	lastView      secretary.DashViewResult

	spendLine   string
	nextSpendAt time.Time
	aliveWins   map[string]bool
	nextAliveAt time.Time
}

func newDashLoopEngine(ctrl *secretary.Controller, what string, noColor bool) *dashLoopEngine {
	return &dashLoopEngine{
		home:      ctrl.Home,
		what:      what,
		noColor:   noColor,
		renderFn:  ctrl.RenderDashboardFrame,
		spendFn:   ctrl.SpendTodayLine,
		aliveFn:   ctrl.Tmux.AliveWindows,
		spendTTL:  dashSpendRefreshTTL,
		aliveTTL:  dashAliveRefreshTTL,
		statusAge: dashStatusAgeRefreshTTL,
	}
}

type dashStepResult struct {
	Rendered bool
	WriteOut bool
	Frame    string
	Top      int
	View     secretary.DashViewResult
}

func (e *dashLoopEngine) step(now time.Time, cols, rows, top int, opened map[string]bool, force bool) dashStepResult {
	if e.what == "status" {
		if e.spendFn != nil && (e.nextSpendAt.IsZero() || !now.Before(e.nextSpendAt)) {
			e.spendLine = e.spendFn(now)
			e.nextSpendAt = now.Add(e.spendTTL)
		}
		if e.aliveFn != nil && (e.nextAliveAt.IsZero() || !now.Before(e.nextAliveAt)) {
			e.aliveWins = e.aliveFn()
			e.nextAliveAt = now.Add(e.aliveTTL)
		}
	}

	fileSig := dashboardWatchSig(e.home, e.what)
	openedSig := openedMapSig(opened)
	ageDue := e.what == "status" && !e.lastRenderAt.IsZero() && now.Sub(e.lastRenderAt) >= e.statusAge

	dirty := force ||
		e.lastRenderAt.IsZero() ||
		fileSig != e.lastFileSig ||
		cols != e.lastCols ||
		rows != e.lastRows ||
		top != e.lastTop ||
		openedSig != e.lastOpenedSig ||
		(e.what == "status" && (e.spendLine != e.lastSpendLine || !equalBoolMap(e.aliveWins, e.lastAliveWins) || ageDue))

	if !dirty {
		return dashStepResult{
			Rendered: false,
			WriteOut: false,
			Top:      top,
			View:     e.lastView,
		}
	}

	res := e.renderFn(e.what, secretary.DashRenderOptions{
		Width:     cols,
		Height:    rows,
		NoColor:   e.noColor,
		Top:       top,
		Opened:    opened,
		Now:       now,
		SpendLine: e.spendLine,
		AliveWins: e.aliveWins,
	})

	writeOut := force || res.Frame != e.lastFrame || cols != e.lastCols || rows != e.lastRows
	e.lastFileSig = fileSig
	e.lastCols = cols
	e.lastRows = rows
	e.lastTop = res.Top
	e.lastOpenedSig = openedSig
	e.lastSpendLine = e.spendLine
	e.lastAliveWins = cloneBoolMap(e.aliveWins)
	e.lastRenderAt = now
	e.lastFrame = res.Frame
	e.lastView = res

	return dashStepResult{
		Rendered: true,
		WriteOut: writeOut,
		Frame:    res.Frame,
		Top:      res.Top,
		View:     res,
	}
}

func runDashboardPaneLoop(ctrl *secretary.Controller, what string, noColor bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	winchCh := make(chan os.Signal, 4)
	signal.Notify(winchCh, syscall.SIGWINCH)
	defer signal.Stop(winchCh)

	inFD := int(os.Stdin.Fd())
	outFD := int(os.Stdout.Fd())
	origTerm, hasTerm := enableCbreak(inFD)
	if hasTerm {
		defer restoreTermios(inFD, origTerm)
	}

	// Enter alternate screen buffer (zero tmux scrollback accumulation),
	// hide cursor, and enable SGR mouse reporting (prevents tmux copy-mode on wheel).
	fmt.Print("\x1b[?1049h\x1b[?25l\x1b[?1000h\x1b[?1006h")
	defer fmt.Print("\x1b[?1006l\x1b[?1000l\x1b[?25h\x1b[?1049l")

	inputCh := make(chan []byte, 16)
	if hasTerm {
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := os.Stdin.Read(buf)
				if n > 0 {
					cp := make([]byte, n)
					copy(cp, buf[:n])
					select {
					case inputCh <- cp:
					case <-ctx.Done():
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	}

	me := strings.TrimSpace(os.Getenv("TMUX_PANE"))
	sec := ""
	nextPaneCheck := time.Time{}

	var (
		top      int
		opened   = map[string]bool{}
		lastView secretary.DashViewResult
	)
	engine := newDashLoopEngine(ctrl, what, noColor)

	checkSecretaryAlive := func(now time.Time) bool {
		if me == "" {
			return true
		}
		if !nextPaneCheck.IsZero() && now.Before(nextPaneCheck) {
			return true
		}
		panes := ctrl.Tmux.WindowPanes(me)
		if len(panes) > 0 {
			found := ""
			for _, p := range panes {
				if p.Role == "secretary" {
					found = p.ID
					break
				}
			}
			if found == "" {
				return false
			}
			sec = found
		}
		nextPaneCheck = now.Add(dashPaneCheckInterval)
		return true
	}

	draw := func(force bool) bool {
		now := time.Now()
		if !checkSecretaryAlive(now) {
			return false
		}
		cols, rows := getTerminalSize(outFD)
		stepRes := engine.step(now, cols, rows, top, opened, force)
		top = stepRes.Top
		lastView = stepRes.View
		if stepRes.WriteOut {
			fmt.Print("\x1b[H" + stepRes.Frame)
		}
		return true
	}

	if !draw(true) {
		return 0
	}

	ticker := time.NewTicker(dashRefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return 0
		case <-winchCh:
			if !draw(true) {
				return 0
			}
		case <-ticker.C:
			if !draw(false) {
				return 0
			}
		case data := <-inputCh:
			_, rows := getTerminalSize(outFD)
			page := rows - 3
			if page < 1 {
				page = 1
			}
			act := secretary.ParseDashInput(data, page)
			if act.Quit {
				return 0
			}
			dirty := false
			if act.Scroll != 0 {
				top += act.Scroll
				if top < 0 {
					top = 0
				}
				dirty = true
			}
			if act.ToggleAll {
				allKeys := make([]string, 0, len(lastView.Blocks))
				allOpen := true
				for _, blk := range lastView.Blocks {
					if blk.Key == "" {
						continue
					}
					allKeys = append(allKeys, blk.Key)
					if !opened[blk.Key] {
						allOpen = false
					}
				}
				if allOpen {
					opened = map[string]bool{}
				} else {
					for _, k := range allKeys {
						opened[k] = true
					}
				}
				dirty = true
			}
			for _, row := range act.Clicks {
				dirty = true
				if row == 0 {
					if me != "" && sec != "" {
						ctrl.ToggleDashboardFocus(what, sec)
					}
					continue
				}
				if row < 0 || row >= len(lastView.RowMap) {
					continue
				}
				bodyIdx := lastView.RowMap[row]
				if bodyIdx < 0 || bodyIdx >= len(lastView.Keys) {
					continue
				}
				key := lastView.Keys[bodyIdx]
				if key == "" {
					continue
				}
				// Check if clicking below the title line of an unfolded worker block -> jump to its window.
				firstIdx := bodyIdx
				for firstIdx > 0 && lastView.Keys[firstIdx-1] == key {
					firstIdx--
				}
				if bodyIdx > firstIdx && strings.HasPrefix(key, "s:") {
					wName := strings.TrimPrefix(key, "s:")
					if win := lookupWorkerWindow(ctrl, wName); win != "" {
						_, _ = ctrl.Tmux.Run("select-window", "-t", win)
						continue
					}
				}
				if opened[key] {
					delete(opened, key)
				} else {
					opened[key] = true
				}
			}
			if len(act.Clicks) > 0 && me != "" && sec != "" {
				// Keep typing focus on the secretary pane after clicking a dashboard pane.
				_, _ = ctrl.Tmux.Run("select-pane", "-t", sec)
			}
			if dirty {
				if !draw(false) {
					return 0
				}
			}
		}
	}
}

func lookupWorkerWindow(ctrl *secretary.Controller, workerName string) string {
	reg, err := registry.New(ctrl.Home).Read()
	if err != nil || reg == nil {
		return ""
	}
	w, ok := reg.Workers[workerName]
	if !ok {
		return ""
	}
	win := w.String("window")
	if w.String("host") != "" {
		win = w.String("local_window")
	}
	if win == "" {
		return ""
	}
	if ctrl.Tmux.AliveWindows()[win] {
		return win
	}
	return ""
}

func runWorkerSidebarLoop(ctrl *secretary.Controller, workerName string, noColor bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	winchCh := make(chan os.Signal, 4)
	signal.Notify(winchCh, syscall.SIGWINCH)
	defer signal.Stop(winchCh)

	inFD := int(os.Stdin.Fd())
	outFD := int(os.Stdout.Fd())
	origTerm, hasTerm := enableCbreak(inFD)
	if hasTerm {
		defer restoreTermios(inFD, origTerm)
	}

	// Alternate screen + hidden cursor + SGR mouse reporting (zero scrollback, zero copy-mode).
	fmt.Print("\x1b[?1049h\x1b[?25l\x1b[?1000h\x1b[?1006h")
	defer fmt.Print("\x1b[?1006l\x1b[?1000l\x1b[?25h\x1b[?1049l")

	inputCh := make(chan []byte, 16)
	if hasTerm {
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := os.Stdin.Read(buf)
				if n > 0 {
					cp := make([]byte, n)
					copy(cp, buf[:n])
					select {
					case inputCh <- cp:
					case <-ctx.Done():
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	}

	me := strings.TrimSpace(os.Getenv("TMUX_PANE"))
	mainPane := ""
	nextPaneCheck := time.Time{}

	var (
		top          int
		lastFrame    string
		lastCols     int
		lastRows     int
		lastTop      int
		lastFileSig  string
		lastRenderAt time.Time
	)

	checkMainAlive := func(now time.Time) bool {
		if me == "" {
			return true
		}
		if !nextPaneCheck.IsZero() && now.Before(nextPaneCheck) {
			return true
		}
		panes := ctrl.Tmux.WindowPanes(me)
		if len(panes) > 0 {
			found := ""
			for _, p := range panes {
				if p.Role == secretary.WorkerMainRole {
					found = p.ID
					break
				}
			}
			if found == "" {
				for _, p := range panes {
					if p.Role != secretary.WorkerSidebarRole && p.ID != me {
						found = p.ID
						break
					}
				}
			}
			if found == "" {
				return false
			}
			mainPane = found
		}
		nextPaneCheck = now.Add(dashPaneCheckInterval)
		return true
	}

	draw := func(force bool) bool {
		now := time.Now()
		if !checkMainAlive(now) {
			return false
		}
		cols, rows := getTerminalSize(outFD)
		fileSig := workerSidebarWatchSig(ctrl.Home, workerName)
		ageDue := !lastRenderAt.IsZero() && now.Sub(lastRenderAt) >= dashStatusAgeRefreshTTL
		if !force && !lastRenderAt.IsZero() && fileSig == lastFileSig && cols == lastCols && rows == lastRows && top == lastTop && !ageDue {
			return true
		}
		res := ctrl.RenderWorkerSidebarFrame(workerName, secretary.DashRenderOptions{
			Width:   cols,
			Height:  rows,
			NoColor: noColor,
			Top:     top,
			Now:     now,
		})
		top = res.Top
		lastFileSig = fileSig
		lastTop = top
		lastRenderAt = now
		if force || res.Frame != lastFrame || cols != lastCols || rows != lastRows {
			fmt.Print("\x1b[H" + res.Frame)
			lastFrame = res.Frame
			lastCols = cols
			lastRows = rows
		}
		return true
	}

	if !draw(true) {
		return 0
	}

	ticker := time.NewTicker(dashRefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return 0
		case <-winchCh:
			if !draw(true) {
				return 0
			}
		case <-ticker.C:
			if !draw(false) {
				return 0
			}
		case data := <-inputCh:
			_, rows := getTerminalSize(outFD)
			page := rows - 3
			if page < 1 {
				page = 1
			}
			act := secretary.ParseDashInput(data, page)
			if act.Quit {
				return 0
			}
			if act.Scroll != 0 {
				top += act.Scroll
				if top < 0 {
					top = 0
				}
				if !draw(false) {
					return 0
				}
			}
			if len(act.Clicks) > 0 && me != "" && mainPane != "" {
				_, _ = ctrl.Tmux.Run("select-pane", "-t", mainPane)
			}
		}
	}
}
