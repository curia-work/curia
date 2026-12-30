package umb

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/util"
)

const (
	EnvelopeVersion          = 2
	BlobOffloadBytes         = 32 * 1024
	CoalesceMaxBytes         = 36 * 1024
	CoalesceDefaultMs        = 200
	DoorbellFallbackPollSecs = 30
	MessageKind              = "message"
)

var (
	AlertPrefixError  = [2]string{"[curia 异常]", "[curia error]"}
	AlertPrefixNotice = [2]string{"[curia 通知]", "[curia notice]"}

	routineAlertTags = []string{
		"[定时任务", "[reminder", "[闲置]", "[idle]", "[巡检]", "[sweep]", "[漏问]",
		"[unasked]", "[委托回执]", "[delegation receipt]", "[预算]", "[budget]",
		"（通知）", "(a notice",
	}
	brokenAlertTags = []string{
		"[curia 异常]", "[curia error]", "[异常]", "[error]",
		"[残留]", "[leftovers]", "[花费]", "[spend]", "[卡死]", "[stall]", "[curia watchdog]",
	}
	brokenAlertPhrases = []string{
		"卡住", "卡在", "API 错误", "以错误结束", "agent 退出了", "仍没汇报就停下", "没能自动恢复",
		"has been stuck", "is stuck on a confirmation dialog", "broke off on an API error",
		"turn ended in an error", "agent exited", "stopped without reporting",
		"couldn't be brought back automatically", "last turn hung",
	}
)

// Event matches the UMB Envelope v2 structure shared between SQLite WAL and legacy events/NNNNNN.json.
type Event struct {
	ID              int64          `json:"id"`
	At              string         `json:"at"`
	CreatedAt       string         `json:"created_at,omitempty"`
	Kind            string         `json:"kind"`
	Status          string         `json:"status"`
	FP              string         `json:"fp"`
	Text            string         `json:"text"`
	EnvelopeVersion int            `json:"envelope_version"`
	From            string         `json:"from"`
	To              string         `json:"to"`
	Subtype         string         `json:"subtype"`
	Priority        string         `json:"priority"`
	WakePolicy      string         `json:"wake_policy"`
	Summary         string         `json:"summary"`
	PayloadRef      *string        `json:"payload_ref"`
	ConvID          string         `json:"conv_id,omitempty"`
	RetryCount      int            `json:"retry_count"`
	DeliveredAt     *string        `json:"delivered_at,omitempty"`
	AckedAt         *string        `json:"acked_at,omitempty"`
	LegacyFileID    *int64         `json:"legacy_file_id,omitempty"`
	Meta            map[string]any `json:"meta,omitempty"`
	Redelivered     bool           `json:"redelivered,omitempty"`
}

// Fingerprint computes the 24-hex-char SHA256 event fingerprint matching core/umb_store.py.
func Fingerprint(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:24]
}

// EventFingerprint strips leading alert headers before hashing, matching bin/curia.
func EventFingerprint(text string) string {
	s := strings.TrimSpace(text)
	for _, p := range []string{AlertPrefixError[0], AlertPrefixError[1], AlertPrefixNotice[0], AlertPrefixNotice[1]} {
		if strings.HasPrefix(s, p) {
			s = strings.TrimSpace(strings.TrimPrefix(s, p))
			break
		}
	}
	return Fingerprint(s)
}

// AlertKind classifies an alert text as "error" or "notice".
func AlertKind(text string) string {
	first := firstNonEmptyLine(text)
	for _, tag := range routineAlertTags {
		if strings.HasPrefix(first, tag) {
			return "notice"
		}
	}
	for _, tag := range brokenAlertTags {
		if strings.HasPrefix(first, tag) {
			return "error"
		}
	}
	for _, p := range brokenAlertPhrases {
		if strings.Contains(first, p) {
			return "error"
		}
	}
	return "notice"
}

func firstNonEmptyLine(text string) string {
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

func truncateRunes(s string, max int) string { return util.TruncateRunes(s, max) }

// OffloadLargePayload writes payloads exceeding limitBytes to <eventHome>/blobs/<id:06d>.md.
func OffloadLargePayload(text, eventHome string, eventID int64, limitBytes int, zh bool) (inlineText string, payloadRef *string, summary string) {
	summary = truncateRunes(firstNonEmptyLine(text), 200)
	if limitBytes <= 0 || len([]byte(text)) <= limitBytes || eventHome == "" {
		return text, nil, summary
	}
	blobsDir := filepath.Join(eventHome, "blobs")
	_ = os.MkdirAll(blobsDir, 0o755)
	blobPath := filepath.Join(blobsDir, fmt.Sprintf("%06d.md", eventID))
	tmp := filepath.Join(blobsDir, fmt.Sprintf(".%06d.md.%d.tmp", eventID, os.Getpid()))
	if err := os.WriteFile(tmp, []byte(text), 0o644); err == nil {
		if err := os.Rename(tmp, blobPath); err != nil {
			_ = os.Remove(tmp)
			return text, nil, summary
		}
	} else {
		return text, nil, summary
	}
	preview := strings.TrimRight(truncateRunes(text, 1500), " \t\r\n")
	kb := float64(len([]byte(text))) / 1024.0
	var note string
	if zh {
		note = fmt.Sprintf("\n\n[curia UMB] 正文共 %.1f KiB，超过 %d KiB 上限，已完整落盘：%s\n请按需读取该文件查看全文。", kb, limitBytes/1024, blobPath)
	} else {
		note = fmt.Sprintf("\n\n[curia UMB] Full payload (%.1f KiB) exceeded %d KiB and was saved to: %s\nRead that file for the complete content.", kb, limitBytes/1024, blobPath)
	}
	return preview + note, &blobPath, summary
}

// CheckACL enforces default Hub-and-Spoke worker communication boundaries.
func CheckACL(sender, target, delegatorOfSender, delegatorOfTarget string, allowPeer bool) (bool, string) {
	s := strings.TrimSpace(sender)
	t := strings.TrimSpace(target)
	if s == "" || t == "" {
		return false, "empty sender or target"
	}
	if s == "system" || strings.HasPrefix(s, "system:") {
		return true, "system"
	}
	if s == "secretary" || t == "secretary" {
		return true, "hub"
	}
	if strings.HasPrefix(s, "worker:") && strings.HasPrefix(t, "worker:") {
		sName := strings.TrimPrefix(s, "worker:")
		tName := strings.TrimPrefix(t, "worker:")
		if sName == tName {
			return true, "self"
		}
		if delegatorOfSender != "" && delegatorOfSender == tName {
			return true, "delegated_report"
		}
		if delegatorOfTarget != "" && delegatorOfTarget == sName {
			return true, "delegator_send"
		}
		if allowPeer {
			return true, "peer_allowed"
		}
		return false, fmt.Sprintf("peer worker-to-worker messaging denied by Hub-and-Spoke ACL (%s -> %s)", s, t)
	}
	return true, "default"
}

// IsDesktopUserEvent reports whether ev is a user-originated interactive message
// addressed to the secretary (e.g. from Curia Workbench desktop/Web chat, session send,
// review submit, or decision reply), as opposed to worker reports, watchdog alerts,
// or scheduled reminders.
func IsDesktopUserEvent(ev Event) bool {
	return IsDesktopUserMessage(ev.To, ev.From, ev.Kind)
}

// IsDesktopUserMessage classifies (target, source, kind) for secretary user-turn detection.
func IsDesktopUserMessage(target, source, kind string) bool {
	t := strings.TrimSpace(target)
	if t != "" && t != "secretary" {
		return false
	}
	src := strings.ToLower(strings.TrimSpace(source))
	k := strings.ToLower(strings.TrimSpace(kind))
	if src == "" || src == "system" || strings.HasPrefix(src, "system:") ||
		strings.HasPrefix(src, "worker:") || src == "hook" ||
		src == "plugin" || src == "lifecycle" || src == "heartbeat" ||
		src == "secretary" || strings.HasPrefix(src, "migrated:") {
		return false
	}
	if src != "user" && !strings.HasPrefix(src, "user:") {
		return false
	}
	switch k {
	case "", "user_message", "review_bundle", "review", "notice", "message":
		return true
	default:
		return false
	}
}

// FormatEvent formats a single event for `curia watch`, matching bin/curia format_event.
func FormatEvent(ev Event, more int, zh bool) string {
	if ev.Kind == MessageKind {
		return strings.TrimSpace(ev.Text) + "\n"
	}
	idx := 1
	if zh {
		idx = 0
	}
	isDesktopUser := ev.To == "secretary" &&
		(ev.Kind == "user_message" || ev.Kind == "review_bundle") &&
		(strings.HasPrefix(ev.From, "user:") || ev.From == "user")
	note := ""
	if more > 0 {
		if zh {
			note = fmt.Sprintf("（另有 %d 条未读；处理完这条后重挂监听，它会接着给）", more)
		} else {
			note = fmt.Sprintf(" (%d more unread; re-arm the watch after this one and it follows)", more)
		}
	}
	again := ""
	if ev.Redelivered {
		if zh {
			again = "（这一条可能上一轮已贴过一次，那时那一轮因 API 错误中断了）\n"
		} else {
			again = "(this one may have been shown once already, in a turn that broke off on an API error)\n"
		}
	}
	if isDesktopUser {
		if zh {
			return fmt.Sprintf("[curia] 用户从桌面端发来的消息%s：\n%s%s\n", note, again, strings.TrimSpace(ev.Text))
		}
		return fmt.Sprintf("[curia] User message from desktop%s:\n%s%s\n", note, again, strings.TrimSpace(ev.Text))
	}
	head := AlertPrefixNotice[idx]
	if ev.Kind == "error" {
		head = AlertPrefixError[idx]
	}
	return fmt.Sprintf("%s%s\n%s%s\n", head, note, again, strings.TrimSpace(ev.Text))
}

// FormatEventBatch formats a coalesced batch of events.
func FormatEventBatch(events []Event, more int, zh bool) string {
	if len(events) == 0 {
		return ""
	}
	if len(events) == 1 {
		return FormatEvent(events[0], more, zh)
	}
	parts := make([]string, 0, len(events))
	for i, ev := range events {
		m := 0
		if i == len(events)-1 {
			m = more
		}
		parts = append(parts, strings.TrimRight(FormatEvent(ev, m, zh), "\r\n"))
	}
	return strings.Join(parts, "\n\n") + "\n"
}

// SelectCoalescedBatch selects a contiguous prefix fitting within maxBytes.
func SelectCoalescedBatch(events []Event, maxBytes int) ([]Event, int) {
	if len(events) == 0 {
		return nil, 0
	}
	if maxBytes <= 0 {
		maxBytes = CoalesceMaxBytes
	}
	var batch []Event
	total := 0
	for _, ev := range events {
		size := len([]byte(ev.Text)) + 128
		if len(batch) > 0 && total+size > maxBytes {
			break
		}
		batch = append(batch, ev)
		total += size
	}
	return batch, len(events) - len(batch)
}

// DoorbellPath returns the AF_UNIX SOCK_DGRAM doorbell socket path for eventHome.
func DoorbellPath(eventHome string) string {
	resolved, err := filepath.Abs(eventHome)
	if err == nil {
		if r, err2 := filepath.EvalSymlinks(resolved); err2 == nil {
			resolved = r
		}
	} else {
		resolved = eventHome
	}
	cand := filepath.Join(resolved, ".umb.doorbell.sock")
	if len([]byte(cand)) < 100 {
		return cand
	}
	sum := sha256.Sum256([]byte(resolved))
	digest := hex.EncodeToString(sum[:])[:20]
	return filepath.Join(os.TempDir(), fmt.Sprintf("curia-db-%d-%s.sock", os.Getuid(), digest))
}

// RingDoorbell sends a non-blocking datagram to wake any local watcher on eventHome.
func RingDoorbell(eventHome string) bool {
	sockPath := DoorbellPath(eventHome)
	if _, err := os.Stat(sockPath); err != nil {
		return false
	}
	conn, err := net.DialTimeout("unixgram", sockPath, 100*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	_, err = conn.Write([]byte("1"))
	return err == nil
}

// DoorbellListener listens on AF_UNIX SOCK_DGRAM for <1ms wakeups.
type DoorbellListener struct {
	mu   sync.Mutex
	path string
	conn *net.UnixConn
}

// NewDoorbellListener binds the doorbell socket for eventHome.
func NewDoorbellListener(eventHome string) *DoorbellListener {
	p := DoorbellPath(eventHome)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.Remove(p)
	addr := &net.UnixAddr{Name: p, Net: "unixgram"}
	conn, err := net.ListenUnixgram("unixgram", addr)
	if err != nil {
		return &DoorbellListener{path: p}
	}
	_ = os.Chmod(p, 0o600)
	return &DoorbellListener{path: p, conn: conn}
}

// Active reports whether the doorbell socket is bound.
func (d *DoorbellListener) Active() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	active := d.conn != nil
	d.mu.Unlock()
	return active
}

// Wait blocks up to timeout waiting for a doorbell ring.
func (d *DoorbellListener) Wait(timeout time.Duration) bool {
	if timeout <= 0 {
		return false
	}
	if d == nil {
		time.Sleep(timeout)
		return false
	}
	d.mu.Lock()
	conn := d.conn
	d.mu.Unlock()
	if conn == nil {
		return false
	}
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 64)
	_, err := conn.Read(buf)
	if err != nil {
		return false
	}
	// Drain any queued datagrams.
	for {
		_ = conn.SetReadDeadline(time.Now().Add(1 * time.Millisecond))
		if _, err := conn.Read(buf); err != nil {
			break
		}
	}
	return true
}

// Close closes and removes the doorbell socket.
func (d *DoorbellListener) Close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	conn := d.conn
	d.conn = nil
	path := d.path
	d.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
		_ = os.Remove(path)
	}
}
