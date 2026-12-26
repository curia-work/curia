package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/secretary"
)

const (
	dashRefreshInterval   = 2 * time.Second
	dashSpendRefreshTTL   = 30 * time.Second
	dashAliveRefreshTTL   = 9 * time.Second
	dashPaneCheckInterval = 10 * time.Second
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
		top           int
		opened        = map[string]bool{}
		lastFrame     string
		lastCols      int
		lastRows      int
		lastView      secretary.DashViewResult
		spendLine     string
		nextSpendAt   time.Time
		aliveWins     map[string]bool
		nextAliveAt   time.Time
	)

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
		if what == "status" {
			if nextSpendAt.IsZero() || !now.Before(nextSpendAt) {
				spendLine = ctrl.SpendTodayLine(now)
				nextSpendAt = now.Add(dashSpendRefreshTTL)
			}
			if nextAliveAt.IsZero() || !now.Before(nextAliveAt) {
				aliveWins = ctrl.Tmux.AliveWindows()
				nextAliveAt = now.Add(dashAliveRefreshTTL)
			}
		}

		res := ctrl.RenderDashboardFrame(what, secretary.DashRenderOptions{
			Width:     cols,
			Height:    rows,
			NoColor:   noColor,
			Top:       top,
			Opened:    opened,
			Now:       now,
			SpendLine: spendLine,
			AliveWins: aliveWins,
		})
		top = res.Top
		lastView = res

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
		top       int
		lastFrame string
		lastCols  int
		lastRows  int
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
		res := ctrl.RenderWorkerSidebarFrame(workerName, secretary.DashRenderOptions{
			Width:   cols,
			Height:  rows,
			NoColor: noColor,
			Top:     top,
			Now:     now,
		})
		top = res.Top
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
