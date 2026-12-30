package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/umb"
	"golang.org/x/sys/unix"
)

const defaultWatchTimeout = 24 * 3600

func runWatch(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"once": true, "batch": true},
		map[string]bool{"timeout": true, "coalesce-ms": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "watch: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia watch [--timeout SECS] [--once] [--batch] [--coalesce-ms MS]")
		return 0
	}

	timeoutSec := defaultWatchTimeout
	if pa.hasVal["timeout"] {
		n, err := strconv.Atoi(pa.values["timeout"])
		if err != nil || n < 0 {
			fmt.Fprintf(os.Stderr, "watch: invalid --timeout %q\n", pa.values["timeout"])
			return 2
		}
		timeoutSec = n
	}

	home := config.DefaultHome()
	cfg := config.Load(home)

	coalesceMs := cfg.WatchCoalesceMs
	if pa.bools["batch"] {
		coalesceMs = umb.CoalesceDefaultMs
	}
	if pa.hasVal["coalesce-ms"] {
		n, err := strconv.Atoi(pa.values["coalesce-ms"])
		if err != nil || n < 0 {
			fmt.Fprintf(os.Stderr, "watch: invalid --coalesce-ms %q\n", pa.values["coalesce-ms"])
			return 2
		}
		coalesceMs = n
	}

	// 0. Remote worker mode: stream watch.subscribe + watch.ack over `~/.curia-remote/agent.sock` (zero Python).
	if code, handled := tryRemoteWatch(timeoutSec, pa.bools["once"], pa.bools["batch"], coalesceMs, strings.TrimSpace(os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))); handled {
		return code
	}

	owner, why := resolveWatchOwner(home, cfg)
	if why != "" {
		fmt.Fprintln(os.Stderr, why)
		return 1
	}

	convID := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))
	if convID == "" && owner == "secretary" {
		convID = resolveSecretaryWatchConvID(home)
	}

	// 1. Fast path: try UDS Control Server streaming watch.subscribe + watch.ack (0ms in-memory wakeup!).
	sock := config.ControlSocketPath(home)
	if _, err := os.Stat(sock); err == nil {
		res, err := uds.NewClient(sock).WatchSubscribe(map[string]any{
			"owner":       owner,
			"timeout_sec": timeoutSec,
			"once":        pa.bools["once"],
			"batch":       pa.bools["batch"],
			"coalesce_ms": coalesceMs,
			"pid":         os.Getpid(),
			"ppid":        os.Getppid(),
			"conv_id":     convID,
		}, uds.DefaultContext(), func(formatted string) error {
			_, wErr := os.Stdout.WriteString(formatted)
			return wErr
		})
		if err == nil && res != nil {
			if res.Stderr != "" {
				fmt.Fprint(os.Stderr, res.Stderr)
			}
			return res.ExitCode
		}
		if res != nil && res.Reason == "broken_pipe" {
			return 1
		}
		// Dial/connection failed -> fall through to direct SQLite WAL watch.
	}

	// 2. Offline direct SQLite WAL + legacy events/*.json + doorbell watch.
	return runWatchOffline(home, cfg, owner, convID, timeoutSec, pa.bools["once"], coalesceMs)
}

func resolveWatchOwner(home string, cfg *config.Config) (owner string, errMsg string) {
	regSt := registry.New(home)
	workerEnv := strings.TrimSpace(os.Getenv("CURIA_WORKER"))
	if workerEnv != "" {
		name := regSt.Resolve(workerEnv)
		if w, err := regSt.Lookup(name, true); err == nil && w != nil {
			if strings.ToLower(w.String("agent")) != "agy" {
				return "", fmt.Sprintf("curia watch is for an agy session; %s runs %s, which is woken by its own tmux window.", name, w.String("agent"))
			}
			return "worker:" + name, ""
		}
	}
	if cfg.SecretaryAgent != "agy" {
		return "", `curia watch is for an agy session: an agy secretary (config "secretary_agent": "agy"), or an agy worker's own turn. A Claude Code secretary is woken by its asyncRewake watcher instead (` + "`curia hook secretary-watch`" + `).`
	}
	return "secretary", ""
}

func resolveSecretaryWatchConvID(home string) string {
	for _, fname := range []string{"agy-secretary-state.json", "secretary-agy.json"} {
		b, err := os.ReadFile(filepath.Join(home, fname))
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if sid, ok := m["session_id"].(string); ok && strings.TrimSpace(sid) != "" {
				return strings.TrimSpace(sid)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(home, "secretary.session")); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	return ""
}

func runWatchOffline(home string, cfg *config.Config, owner, convID string, timeoutSec int, once bool, coalesceMs int) int {
	st, err := umb.Open(home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "watch: open umb: %v\n", err)
		return 1
	}
	defer st.Close()

	eventHome := st.EventHome(owner)
	if err := os.MkdirAll(eventHome, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "watch: mkdir: %v\n", err)
		return 1
	}

	lockPath := filepath.Join(eventHome, "events-watch.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "watch: open lock: %v\n", err)
		return 1
	}
	defer lockFile.Close()

	locked := false
	for attempt := 0; attempt < 4; attempt++ {
		err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			locked = true
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			fmt.Fprintf(os.Stderr, "watch: flock: %v\n", err)
			return 1
		}
		if attempt < 3 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !locked {
		if convID != "" && takeoverForeignWatch(lockPath, convID) {
			for attempt := 0; attempt < 10; attempt++ {
				if unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
					locked = true
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	if !locked {
		// Another watch is already waiting; exit 0 with empty stdout.
		return 0
	}
	defer func() { _ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN) }()

	meta := map[string]any{"pid": os.Getpid(), "ppid": os.Getppid(), "who": owner}
	if convID != "" {
		meta["conv"] = convID
	}
	if mb, err := json.Marshal(meta); err == nil {
		_ = lockFile.Truncate(0)
		_, _ = lockFile.Seek(0, 0)
		_, _ = lockFile.Write(append(mb, '\n'))
	}

	doorbell := umb.NewDoorbellListener(eventHome)
	defer doorbell.Close()

	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	zh := cfg.IsZh()

	for {
		if holdUntil := readEventHoldUntil(eventHome); holdUntil > float64(time.Now().Unix()) {
			remHold := time.Until(time.Unix(int64(holdUntil), 0))
			if time.Now().Add(remHold).After(deadline) {
				return watchTimeoutExit(cfg, owner, once)
			}
			waitFor := remHold
			if waitFor > time.Second {
				waitFor = time.Second
			}
			doorbell.Wait(waitFor)
			continue
		}

		_, _ = st.SyncFromLegacyEvents(eventHome, owner)
		evs, err := st.ListEvents(owner, []string{"new"}, 0, 50)
		if err == nil && len(evs) > 0 {
			var toDeliver []umb.Event
			more := 0
			first := evs[0]
			if coalesceMs > 0 && first.WakePolicy != "immediate" && first.Priority != "urgent" {
				winEnd := time.Now().Add(time.Duration(coalesceMs) * time.Millisecond)
				if winEnd.After(deadline) {
					winEnd = deadline
				}
				for time.Now().Before(winEnd) {
					rem := time.Until(winEnd)
					if rem <= 0 {
						break
					}
					doorbell.Wait(rem)
				}
				_, _ = st.SyncFromLegacyEvents(eventHome, owner)
				evs, _ = st.ListEvents(owner, []string{"new"}, 0, 50)
				toDeliver, more = umb.SelectCoalescedBatch(evs, umb.CoalesceMaxBytes)
			} else {
				toDeliver = []umb.Event{first}
				more = len(evs) - 1
			}

			if len(toDeliver) > 0 {
				formatted := umb.FormatEventBatch(toDeliver, more, zh)
				// Flush stdout BEFORE marking delivered (crash/broken-pipe safe).
				if _, err := os.Stdout.WriteString(formatted); err != nil {
					return 1
				}
				ids := make([]int64, len(toDeliver))
				for i, e := range toDeliver {
					ids[i] = e.ID
				}
				_, _ = st.MarkDelivered(ids, convID)
				return 0
			}
		}

		rem := time.Until(deadline)
		if rem <= 0 {
			return watchTimeoutExit(cfg, owner, once)
		}
		waitStep := 250 * time.Millisecond
		if rem < waitStep {
			waitStep = rem
		}
		doorbell.Wait(waitStep)
	}
}

func watchTimeoutExit(cfg *config.Config, owner string, once bool) int {
	if once {
		return 1
	}
	if owner != "secretary" {
		fmt.Fprintln(os.Stderr, cfg.Tr(
			"[curia] 监听到期重挂：没有新消息，这不是任务，不用回复，直接结束这一轮。",
			"[curia] The watch timed out and is being re-armed: no new messages, this is not a task, don't reply; just end this turn.",
		))
	} else {
		fmt.Fprintln(os.Stderr, cfg.Tr(
			"[curia] 监听到期重挂：没有新事件，这不是任务，不用回复，直接结束这一轮（结束时会自动重挂）。",
			"[curia] The event watch timed out and is being re-armed: no new events, this is not a task, don't reply; just end this turn (ending it re-arms the watch).",
		))
	}
	return 0
}

func readEventHoldUntil(eventHome string) float64 {
	b, err := os.ReadFile(filepath.Join(eventHome, "events-hold.json"))
	if err != nil {
		return 0
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return 0
	}
	if v, ok := m["quiet_until"].(float64); ok {
		return v
	}
	return 0
}

func takeoverForeignWatch(lockPath, newConv string) bool {
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return false
	}
	var meta map[string]any
	if json.Unmarshal(b, &meta) != nil || meta == nil {
		return false
	}
	oldConv, _ := meta["conv"].(string)
	if oldConv == "" {
		oldConv, _ = meta["conversation_id"].(string)
	}
	oldConv = strings.TrimSpace(oldConv)
	if oldConv == "" || oldConv == newConv {
		return false
	}
	pidF, ok := meta["pid"].(float64)
	if !ok {
		return false
	}
	pid := int(pidF)
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}
