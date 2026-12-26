package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/umb"
	"golang.org/x/sys/unix"
)

const (
	eventsDirName  = "events"
	eventStateFile = "events-state.json"
	eventLockFile  = "events.lock"
	eventWatchLock = "events-watch.lock"
	eventHoldFile  = "events-hold.json"
	eventTurnFile  = "events-turn.json"
)

// EventRecord represents a legacy events/<id>.json file on disk.
type EventRecord map[string]any

func (ev EventRecord) ID() int {
	return intField(ev, "id")
}

func (ev EventRecord) Status() string {
	return asStr(ev["status"])
}

func (ev EventRecord) Conv() string {
	return asStr(ev["conv"])
}

func (ev EventRecord) Kind() string {
	return asStr(ev["kind"])
}

func (ev EventRecord) Text() string {
	return asStr(ev["text"])
}

func acquireFileLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func releaseFileLock(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

// EventHome returns the event root for a worker (or HOME when who=="").
func (e *Engine) EventHome(who string) string {
	if who == "" {
		return e.Home
	}
	return filepath.Join(e.Home, "workers", e.Registry.Resolve(who))
}

func (e *Engine) eventsRoot(who string) string {
	return filepath.Join(e.EventHome(who), eventsDirName)
}

func (e *Engine) readEvent(path string) EventRecord {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil
	}
	if intField(m, "id") <= 0 {
		return nil
	}
	return EventRecord(m)
}

// AllEvents lists all valid events/<id>.json records sorted by filename.
func (e *Engine) AllEvents(who string) []EventRecord {
	d := e.eventsRoot(who)
	entries, err := os.ReadDir(d)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, en := range entries {
		if !en.IsDir() && strings.HasSuffix(en.Name(), ".json") && !strings.HasPrefix(en.Name(), ".") {
			names = append(names, en.Name())
		}
	}
	sort.Strings(names)
	var out []EventRecord
	for _, n := range names {
		if ev := e.readEvent(filepath.Join(d, n)); ev != nil {
			out = append(out, ev)
		}
	}
	return out
}

func (e *Engine) writeEvent(ev EventRecord, who string) {
	d := e.eventsRoot(who)
	_ = os.MkdirAll(d, 0o755)
	p := filepath.Join(d, fmt.Sprintf("%06d.json", ev.ID()))
	if b, err := json.Marshal(ev); err == nil {
		_ = atomicWriteFile(p, b, 0o644)
	}
	if ev.Status() == "new" {
		umb.RingDoorbell(e.EventHome(who))
	}
}

func (e *Engine) eventState(who string) (seq, acked int) {
	b, err := os.ReadFile(filepath.Join(e.EventHome(who), eventStateFile))
	if err != nil {
		return 0, 0
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return 0, 0
	}
	return intField(m, "seq"), intField(m, "acked")
}

func (e *Engine) saveEventState(seq, acked int, who string) {
	b, _ := json.Marshal(map[string]int{"seq": seq, "acked": acked})
	_ = atomicWriteFile(filepath.Join(e.EventHome(who), eventStateFile), b, 0o644)
}

// RecordEvent publishes an event to both SQLite UMB and legacy events/*.json + doorbell.
func (e *Engine) RecordEvent(text, kind, key, who, source string) string {
	target := "secretary"
	if who != "" {
		target = "worker:" + e.Registry.Resolve(who)
	}
	if source == "" {
		if who != "" {
			source = "secretary"
		} else {
			source = "system"
		}
	}
	if kind == "" {
		kind = umb.AlertKind(text)
	}
	st, err := umb.Open(e.Home)
	if err == nil {
		defer st.Close()
		ev, _, pErr := st.Publish(text, umb.PublishOptions{
			Source:          source,
			Target:          target,
			Kind:            kind,
			Key:             key,
			Ring:            true,
			WriteLegacyFile: true,
			Zh:              e.cfg().IsZh(),
		})
		if pErr == nil {
			if ev.LegacyFileID != nil && *ev.LegacyFileID > 0 {
				return fmt.Sprintf("%06d", *ev.LegacyFileID)
			}
			return fmt.Sprintf("%06d", ev.ID)
		}
	}

	// Fallback direct legacy write if SQLite UMB cannot be opened.
	eh := e.EventHome(who)
	_ = os.MkdirAll(eh, 0o755)
	lf, err := acquireFileLock(filepath.Join(eh, eventLockFile))
	if err == nil {
		defer releaseFileLock(lf)
	}
	fp := key
	if fp == "" {
		fp = umb.EventFingerprint(text)
	}
	existing := e.AllEvents(who)
	top := 0
	for _, ev := range existing {
		if ev.ID() > top {
			top = ev.ID()
		}
		if asStr(ev["fp"]) == fp && (ev.Status() == "new" || ev.Status() == "delivered" || key != "") {
			return fmt.Sprintf("%06d", ev.ID())
		}
	}
	seq, acked := e.eventState(who)
	nextID := seq
	if top > nextID {
		nextID = top
	}
	nextID++
	e.saveEventState(nextID, acked, who)
	ev := EventRecord{
		"id":      nextID,
		"at":      e.nowISO(),
		"kind":    kind,
		"fp":      fp,
		"text":    text,
		"status":  "new",
		"source":  source,
		"target":  target,
		"version": 2,
	}
	e.writeEvent(ev, who)
	umb.RingDoorbell(eh)
	return fmt.Sprintf("%06d", nextID)
}

func (e *Engine) readTurnEvents(who string) map[string][]int {
	b, err := os.ReadFile(filepath.Join(e.EventHome(who), eventTurnFile))
	if err != nil {
		return map[string][]int{}
	}
	var raw map[string][]int
	if json.Unmarshal(b, &raw) != nil || raw == nil {
		return map[string][]int{}
	}
	return raw
}

func (e *Engine) saveTurnEvents(turnMap map[string][]int, who string) {
	p := filepath.Join(e.EventHome(who), eventTurnFile)
	if len(turnMap) == 0 {
		_ = os.Remove(p)
		return
	}
	if b, err := json.Marshal(turnMap); err == nil {
		_ = atomicWriteFile(p, b, 0o644)
	}
}

// TurnClaimedIDs returns sorted unique event IDs currently claimed by conv.
func (e *Engine) TurnClaimedIDs(conv, who string) []int {
	raw := e.readTurnEvents(who)[conv]
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var out []int
	for _, id := range raw {
		k := strconv.Itoa(id)
		if !seen[k] {
			seen[k] = true
			out = append(out, id)
		}
	}
	sort.Ints(out)
	return out
}

// ConvOf extracts the agy conversation ID from hook payload / env, with secretary fallback.
func (e *Engine) ConvOf(data map[string]any, secretary bool) string {
	cid := firstNonEmpty(
		asStr(data["conversationId"]),
		asStr(data["conversation_id"]),
		e.getenv("ANTIGRAVITY_CONVERSATION_ID"),
	)
	if cid == "" && secretary {
		recorded := strings.TrimSpace(asStr(e.ReadAgySecretaryState()["session_id"]))
		if recorded != "" {
			hasUnscoped := false
			hasRecorded := false
			for _, ev := range e.AllEvents("") {
				if ev.Status() != "delivered" {
					continue
				}
				if ev.Conv() == "" {
					hasUnscoped = true
				} else if ev.Conv() == recorded {
					hasRecorded = true
				}
			}
			turnMap := e.readTurnEvents("")
			if _, ok := turnMap[recorded]; ok {
				hasRecorded = true
			}
			if hasRecorded && !hasUnscoped {
				return recorded
			}
		}
	}
	return cid
}

func convMatches(evConv, conv string) bool {
	return evConv == conv
}

func clearDeliveryFields(ev EventRecord) {
	for _, k := range []string{
		"delivered_at", "turn_released_at", "conv", "delivered_via", "flushed",
		"delivered_pid", "delivered_proc_start", "turn_claimed",
	} {
		delete(ev, k)
	}
}

func deliveryProcessDead(ev EventRecord) bool {
	pid := intField(ev, "delivered_pid")
	if pid <= 0 {
		return true
	}
	return !ProcessAlive(pid, asStr(ev["delivered_proc_start"]))
}

func parseEventTS(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func (e *Engine) watchDeliveryFresh(ev EventRecord) bool {
	ts, ok := parseEventTS(asStr(ev["turn_released_at"]))
	if !ok {
		ts, ok = parseEventTS(asStr(ev["delivered_at"]))
	}
	if !ok {
		return false
	}
	diff := e.now().Sub(ts).Seconds()
	return diff >= -5 && diff <= WatchClaimWindowSec
}

// HoldEvents sets or clears the quiet_until backoff timer in events-hold.json.
func (e *Engine) HoldEvents(secs int, who string) {
	p := filepath.Join(e.EventHome(who), eventHoldFile)
	if secs <= 0 {
		_ = os.Remove(p)
		return
	}
	b, _ := json.Marshal(map[string]float64{"quiet_until": float64(e.now().Unix()) + float64(secs)})
	_ = atomicWriteFile(p, b, 0o644)
}

type umbStatusSync struct {
	legacyID int
	status   string
	conv     string
}

// PrepareTurnEvents implements the PreInvocation event bookkeeping & watch claim state machine.
func (e *Engine) PrepareTurnEvents(who, conv string, firstInTurn, takeNew bool, limit int) (leaked []EventRecord, armed bool) {
	if limit <= 0 {
		limit = 5
	}
	eh := e.EventHome(who)
	_ = os.MkdirAll(eh, 0o755)
	var pendingSync []umbStatusSync

	lf, err := acquireFileLock(filepath.Join(eh, eventLockFile))
	armed = e.WatcherArmed(who, conv)
	turnMap := e.readTurnEvents(who)
	var claimedIDs []int
	if !firstInTurn {
		claimedIDs = append(claimedIDs, turnMap[conv]...)
	}
	_, hasTurnEntry := turnMap[conv]

	for _, ev := range e.AllEvents(who) {
		if ev.Status() != "delivered" {
			continue
		}
		sameConv := convMatches(ev.Conv(), conv)
		dead := deliveryProcessDead(ev)
		flushed, _ := ev["flushed"].(bool)
		turnClaimed, _ := ev["turn_claimed"].(bool)
		freshWatch := asStr(ev["delivered_via"]) == "watch" &&
			flushed &&
			!turnClaimed &&
			(e.watchDeliveryFresh(ev) || (!firstInTurn && hasTurnEntry))

		if sameConv && freshWatch {
			ev["turn_claimed"] = true
			e.writeEvent(ev, who)
			claimedIDs = append(claimedIDs, ev.ID())
		} else if firstInTurn {
			requeue := false
			if sameConv {
				if turnClaimed {
					requeue = true
				} else if !armed {
					staleWatch := asStr(ev["delivered_via"]) == "watch" && !e.watchDeliveryFresh(ev)
					if !flushed || dead || staleWatch {
						requeue = true
					}
				} else if dead {
					if !flushed || !e.watchDeliveryFresh(ev) {
						requeue = true
					}
				}
			} else if !armed && ev.Conv() == "" && !flushed && dead {
				requeue = true
			}
			if requeue {
				ev["status"] = "new"
				ev["redelivered"] = intField(ev, "redelivered") + 1
				clearDeliveryFields(ev)
				e.writeEvent(ev, who)
				pendingSync = append(pendingSync, umbStatusSync{legacyID: ev.ID(), status: "new"})
			}
		}
	}

	if !armed && takeNew {
		_, procStart, _ := ProcessStat(os.Getpid())
		count := 0
		for _, ev := range e.AllEvents(who) {
			if ev.Status() != "new" {
				continue
			}
			if count >= limit {
				break
			}
			ev["status"] = "delivered"
			ev["delivered_at"] = e.nowISO()
			ev["delivered_via"] = "turn"
			ev["flushed"] = true
			ev["delivered_pid"] = os.Getpid()
			ev["turn_claimed"] = true
			if procStart != "" {
				ev["delivered_proc_start"] = procStart
			}
			if conv != "" {
				ev["conv"] = conv
			}
			e.writeEvent(ev, who)
			pendingSync = append(pendingSync, umbStatusSync{legacyID: ev.ID(), status: "delivered", conv: conv})
			leaked = append(leaked, ev)
			claimedIDs = append(claimedIDs, ev.ID())
			count++
		}
	}

	turnMap[conv] = dedupSortInts(claimedIDs)
	e.saveTurnEvents(turnMap, who)
	if err == nil {
		releaseFileLock(lf)
	}

	e.syncEventsStatusToUMB(who, pendingSync)
	return leaked, armed
}

// AckEvents settles events that match conv and were confirmed flushed/claimed by this turn.
func (e *Engine) AckEvents(who, conv string, clearHold, keepEmptyTurn bool) {
	eh := e.EventHome(who)
	_ = os.MkdirAll(eh, 0o755)
	var pendingSync []umbStatusSync

	lf, err := acquireFileLock(filepath.Join(eh, eventLockFile))
	turnMap := e.readTurnEvents(who)
	allowedSlice, hasTurn := turnMap[conv]
	delete(turnMap, conv)
	allowed := make(map[int]bool, len(allowedSlice))
	for _, id := range allowedSlice {
		allowed[id] = true
	}

	for _, ev := range e.AllEvents(who) {
		if ev.Status() != "delivered" {
			continue
		}
		if !convMatches(ev.Conv(), conv) {
			continue
		}
		flushed, _ := ev["flushed"].(bool)
		if !flushed {
			continue
		}
		turnClaimed, _ := ev["turn_claimed"].(bool)
		if hasTurn {
			if !allowed[ev.ID()] {
				if asStr(ev["delivered_via"]) == "watch" && !turnClaimed {
					ev["turn_released_at"] = e.nowISO()
					e.writeEvent(ev, who)
				}
				continue
			}
		} else if asStr(ev["delivered_via"]) == "watch" && !turnClaimed {
			if asStr(ev["turn_released_at"]) != "" || (!e.watchDeliveryFresh(ev) && deliveryProcessDead(ev)) {
				continue
			}
		}
		ev["status"] = "acked"
		ev["acked_at"] = e.nowISO()
		e.writeEvent(ev, who)
		pendingSync = append(pendingSync, umbStatusSync{legacyID: ev.ID(), status: "acked", conv: conv})
	}

	if keepEmptyTurn {
		turnMap[conv] = []int{}
		e.saveTurnEvents(turnMap, who)
	} else if hasTurn {
		e.saveTurnEvents(turnMap, who)
	}

	seq, acked := e.eventState(who)
	for _, ev := range e.AllEvents(who) {
		if ev.Status() == "acked" && ev.ID() > acked {
			acked = ev.ID()
		}
	}
	e.saveEventState(seq, acked, who)
	if err == nil {
		releaseFileLock(lf)
	}

	e.syncEventsStatusToUMB(who, pendingSync)
	if clearHold {
		e.HoldEvents(0, who)
	}
}

// RequeueDeliveredEvents moves delivered events for conv (or all convs) back to "new".
func (e *Engine) RequeueDeliveredEvents(holdSecs int, who, conv string, allConvs, setHold bool) {
	eh := e.EventHome(who)
	_ = os.MkdirAll(eh, 0o755)
	var pendingSync []umbStatusSync

	lf, err := acquireFileLock(filepath.Join(eh, eventLockFile))
	requeued := 0
	for _, ev := range e.AllEvents(who) {
		if ev.Status() == "delivered" && (allConvs || convMatches(ev.Conv(), conv)) {
			ev["status"] = "new"
			ev["redelivered"] = intField(ev, "redelivered") + 1
			ev["retry_count"] = intField(ev, "retry_count") + 1
			clearDeliveryFields(ev)
			e.writeEvent(ev, who)
			pendingSync = append(pendingSync, umbStatusSync{legacyID: ev.ID(), status: "new"})
			requeued++
		}
	}
	turnMap := e.readTurnEvents(who)
	if allConvs {
		turnMap = map[string][]int{}
	} else {
		delete(turnMap, conv)
	}
	e.saveTurnEvents(turnMap, who)
	if err == nil {
		releaseFileLock(lf)
	}

	e.syncEventsStatusToUMB(who, pendingSync)
	if allConvs || requeued > 0 || setHold {
		e.HoldEvents(holdSecs, who)
	}
	if requeued > 0 && holdSecs == 0 {
		umb.RingDoorbell(eh)
	}
}

func (e *Engine) syncEventsStatusToUMB(who string, updates []umbStatusSync) {
	if len(updates) == 0 || !fileExists(filepath.Join(e.Home, "umb.db")) {
		return
	}
	target := "secretary"
	if who != "" {
		target = "worker:" + e.Registry.Resolve(who)
	}
	st, err := umb.Open(e.Home)
	if err != nil {
		return
	}
	defer st.Close()
	for _, u := range updates {
		if u.legacyID <= 0 {
			continue
		}
		_, _ = st.SyncStatusByLegacyID(target, int64(u.legacyID), u.status, u.conv)
	}
}

func (e *Engine) formatEvent(ev EventRecord, more int) string {
	zh := e.cfg().IsZh()
	if ev.Kind() == umb.MessageKind {
		return strings.TrimSpace(ev.Text()) + "\n"
	}
	head := "[curia 通知]"
	if !zh {
		head = "[curia notice]"
	}
	if ev.Kind() == "error" {
		if zh {
			head = "[curia 异常]"
		} else {
			head = "[curia error]"
		}
	}
	note := ""
	if more > 0 {
		if zh {
			note = fmt.Sprintf("（另有 %d 条未读；处理完这条后重挂监听，它会接着给）", more)
		} else {
			note = fmt.Sprintf(" (%d more unread; re-arm the watch after this one and it follows)", more)
		}
	}
	again := ""
	if intField(ev, "redelivered") > 0 {
		if zh {
			again = "（这一条可能上一轮已贴过一次，那时那一轮因 API 错误中断了）\n"
		} else {
			again = "(this one may have been shown once already, in a turn that broke off on an API error)\n"
		}
	}
	return fmt.Sprintf("%s%s\n%s%s\n", head, note, again, strings.TrimSpace(ev.Text()))
}

func (e *Engine) formatEventsForTurn(events []EventRecord, armHint string) string {
	cfg := e.cfg()
	hint := armHint
	if hint == "" {
		hint = cfg.Tr("处理完这一轮结束前记得挂上 `curia watch`：", "Arm `curia watch` before this turn ends:")
	}
	lines := []string{
		cfg.Tr(
			"[curia 事件] 这些是后台监听没送到、直接放进这一轮的事件（不是用户说的话）；按开头处理，这些轮次不弹 `ask_question`。"+hint,
			"[curia events] These events reached no armed watch and are put into this turn directly (the user didn't say them); handle each by its heading, and don't show a choice box in these turns. "+hint,
		),
	}
	for _, ev := range events {
		lines = append(lines, strings.TrimRight(e.formatEvent(ev, 0), "\n"))
	}
	return strings.Join(lines, "\n")
}

// ---------- Agy silent-turn marker ----------

// AgySilentMarker represents agy-silent-turn.json.
type AgySilentMarker struct {
	Mode       string  `json:"mode"`
	Conv       string  `json:"conv"`
	At         float64 `json:"at"`
	FromStop   bool    `json:"from_stop"`
	ClaimedIDs []int   `json:"claimed_ids"`
}

// MarkAgySilent arms the one-shot silent turn termination marker consumed by PostInvocation.
func (e *Engine) MarkAgySilent(mode, conv string, fromStop bool, claimedIDs []int) {
	if mode == "" {
		mode = "explicit"
	}
	if claimedIDs == nil {
		claimedIDs = e.TurnClaimedIDs(conv, "")
	} else {
		claimedIDs = dedupSortInts(claimedIDs)
	}
	if claimedIDs == nil {
		claimedIDs = []int{}
	}
	payload := AgySilentMarker{
		Mode:       mode,
		Conv:       conv,
		At:         float64(e.now().UnixNano()) / 1e9,
		FromStop:   fromStop,
		ClaimedIDs: claimedIDs,
	}
	if b, err := json.Marshal(payload); err == nil {
		_ = atomicWriteFile(filepath.Join(e.Home, AgySilentFile), b, 0o644)
	}
}

// ClearAgySilent deletes agy-silent-turn.json.
func (e *Engine) ClearAgySilent() {
	_ = os.Remove(filepath.Join(e.Home, AgySilentFile))
}

// ReadAgySilent reads and validates agy-silent-turn.json for conv (TTL 120s, strict conv match).
func (e *Engine) ReadAgySilent(conv string) *AgySilentMarker {
	p := filepath.Join(e.Home, AgySilentFile)
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var m AgySilentMarker
	if json.Unmarshal(b, &m) != nil {
		e.ClearAgySilent()
		return nil
	}
	nowSec := float64(e.now().UnixNano()) / 1e9
	if nowSec-m.At > AgySilentTTL.Seconds() || m.At > nowSec+30.0 {
		e.ClearAgySilent()
		return nil
	}
	if conv != "" && m.Conv != conv {
		return nil
	}
	return &m
}

// WatcherArmed reports whether an active watch process is armed for who ("" = secretary) and conv.
func (e *Engine) WatcherArmed(who, conv string) bool {
	if e.WatcherArmedFn != nil {
		return e.WatcherArmedFn(who, conv)
	}
	if who != "" || strings.EqualFold(e.cfg().SecretaryAgent, "agy") {
		p := filepath.Join(e.EventHome(who), eventWatchLock)
		if !fileExists(p) {
			return false
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0o644)
		if err != nil {
			return false
		}
		defer f.Close()
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				if conv != "" {
					if mb, err := os.ReadFile(p); err == nil {
						var meta map[string]any
						if json.Unmarshal(mb, &meta) == nil {
							hc := firstNonEmpty(asStr(meta["conv"]), asStr(meta["conversation_id"]))
							if hc != "" && hc != conv {
								return false
							}
						}
					}
				}
				return true
			}
			return false
		}
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		return false
	}

	b, err := os.ReadFile(filepath.Join(e.Home, WatchPIDFile))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 || !ProcessAlive(pid, "") {
		return false
	}
	if cmd, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
		return strings.Contains(string(cmd), "secretary-watch")
	}
	return true
}

func (e *Engine) waitWatcherArmed(conv string) bool {
	if e.WaitWatcherArmedFn != nil {
		return e.WaitWatcherArmedFn(conv, e.WatchWaitTimeout)
	}
	if e.WatcherArmed("", conv) {
		return true
	}
	timeout := e.WatchWaitTimeout
	if timeout <= 0 {
		return false
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		e.sleep(50 * time.Millisecond)
		if e.WatcherArmed("", conv) {
			return true
		}
	}
	return false
}

// ---------- Claude secretary alert batch & again helpers ----------

type alertEntry struct {
	Kind string
	Text string
}

type skippedAlert struct {
	Name  string
	First string
}

func (e *Engine) alertsAgain(alertsDir string) map[string]bool {
	res := make(map[string]bool)
	b, err := os.ReadFile(filepath.Join(alertsDir, WatchAgainFile))
	if err != nil {
		return res
	}
	var names []string
	if json.Unmarshal(b, &names) == nil {
		for _, n := range names {
			res[n] = true
		}
	}
	return res
}

func (e *Engine) saveAlertsAgain(alertsDir string, names map[string]bool) {
	sorted := make([]string, 0, len(names))
	for k := range names {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	if b, err := json.Marshal(sorted); err == nil {
		_ = atomicWriteFile(filepath.Join(alertsDir, WatchAgainFile), b, 0o644)
	}
}

func (e *Engine) alertPayload(entries []alertEntry) string {
	zh := e.cfg().IsZh()
	var blocks []string
	for _, kind := range []string{"error", "notice"} {
		var texts []string
		for _, en := range entries {
			if en.Kind == kind {
				texts = append(texts, en.Text)
			}
		}
		if len(texts) > 0 {
			head := "[curia 通知]"
			if !zh {
				head = "[curia notice]"
			}
			if kind == "error" {
				if zh {
					head = "[curia 异常]"
				} else {
					head = "[curia error]"
				}
			}
			blocks = append(blocks, strings.Join(append([]string{head}, texts...), "\n"))
		}
	}
	return strings.Join(blocks, "\n\n")
}

func (e *Engine) skippedAlertEntries(shown []skippedAlert, doneDir string) []alertEntry {
	cfg := e.cfg()
	groups := map[string][]string{"error": nil, "notice": nil}
	for _, s := range shown {
		k := umb.AlertKind(s.First)
		groups[k] = append(groups[k], fmt.Sprintf("- %s: %s", s.Name, truncateRunes(s.First, 200)))
	}
	var out []alertEntry
	for _, kind := range []string{"error", "notice"} {
		if len(groups[kind]) == 0 {
			continue
		}
		listing := strings.Join(groups[kind], "\n")
		out = append(out, alertEntry{
			Kind: kind,
			Text: cfg.Tr(
				fmt.Sprintf("另有 %d 条在此前某一轮已贴过全文（全文在 %s/，这次不重复贴）：\n%s", len(groups[kind]), doneDir, listing),
				fmt.Sprintf("%d more were already shown in full in an earlier turn (full text in %s/; not repeating it here):\n%s", len(groups[kind]), doneDir, listing),
			),
		})
	}
	return out
}

func (e *Engine) watchBeat(delivered bool) {
	_, start, _ := ProcessStat(os.Getpid())
	nowSec := float64(e.now().UnixNano()) / 1e9
	data := map[string]any{
		"pid":        os.Getpid(),
		"proc_start": start,
		"at":         nowSec,
	}
	if delivered {
		data["delivered_at"] = nowSec
	} else if b, err := os.ReadFile(filepath.Join(e.Home, WatchBeatFile)); err == nil {
		var old map[string]any
		if json.Unmarshal(b, &old) == nil {
			if prev, ok := old["delivered_at"]; ok {
				data["delivered_at"] = prev
			}
		}
	}
	if b, err := json.Marshal(data); err == nil {
		_ = atomicWriteFile(filepath.Join(e.Home, WatchBeatFile), b, 0o644)
	}
}

func dedupSortInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(in))
	out := make([]int, 0, len(in))
	for _, n := range in {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}
