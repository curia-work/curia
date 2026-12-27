package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/util"
)

// SendOptions configures Manager.Send.
type SendOptions struct {
	Name        string
	Text        string
	By          string // default "secretary"
	Force       bool
	SubmitDelay time.Duration // default 500ms
}

// SendResult describes the outcome of Manager.Send.
type SendResult struct {
	Worker            string   `json:"worker"`
	Via               string   `json:"via"` // "queued", "uds", "pty", "pasted", "remote_pasted"
	Busy              bool     `json:"busy"`
	Message           string   `json:"message"`
	SyncedAttachments []string `json:"synced_attachments,omitempty"`
	Warnings          []string `json:"warnings,omitempty"`
}

// Send delivers a message to a running worker with ZERO Python fallback.
// Covers Claude (UDS / PTY / tmux), Codex, Cursor, Agy (UMB watch queue / forced paste),
// external plugins, and remote SSH workers.
func (m *Manager) Send(ctx context.Context, opts SendOptions) (*SendResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name := m.ResolveName(opts.Name)
	w, err := m.Registry.Lookup(name, false)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, wrapErr(ErrNotFound, "no worker %s", name)
	}

	cfg := m.cfg()
	ag, err := m.agentForWorker(w)
	if err != nil {
		return nil, err
	}

	by := strings.TrimSpace(opts.By)
	if by == "" {
		by = "secretary"
	}

	if by == "secretary" && !ag.Spec().External && strings.EqualFold(cfg.SecretaryAgent, "claude") {
		return nil, wrapErr(ErrInvalidInput, "%s is a Claude Code worker: use SendMessage(to: %q)", name, name)
	}
	if w.String("status") == "SHELVED" {
		return nil, wrapErr(ErrPrecondition, "%s has no running agent (status SHELVED); `curia wake %s` it first", name, name)
	}

	trimmed := strings.TrimSpace(opts.Text)
	if trimmed == "" {
		return nil, wrapErr(ErrInvalidInput, "empty message: pass it on stdin")
	}
	if modelCmdRe.MatchString(trimmed) {
		return nil, wrapErr(ErrInvalidInput, "NOT SENT: a pasted /model doesn't switch a %s worker's model. Run `curia model %s <model>`: it restarts the agent on the new model, conversation kept.", ag.Spec().Label, name)
	}

	via, syncedAtts, warnings, err := m.deliverMessage(ctx, name, w, ag, cfg, trimmed, by, opts.Force, opts.SubmitDelay)
	if err != nil {
		return nil, err
	}

	m.removeWorkerFile(name, "stop-nag-count")
	m.markAnswered(name, trimmed)
	_ = m.Registry.Update(func(reg *registry.Registry) error {
		if by == "secretary" {
			reg.Focus = name
		}
		if rw := reg.Workers[name]; rw != nil {
			rw["last_sent_at"] = m.nowISO()
			if rw.String("status") == "NEED_DECISION" || rw.String("status") == "WAITING_PERMISSION" {
				rw["status"] = "PROGRESS"
				rw["pending_ask"] = nil
			}
		}
		return nil
	})

	busy := m.workerBusy(name, w, cfg)
	busySuffix := ""
	if busy && ag.Spec().SendBusy != "" {
		busySuffix = fmt.Sprintf(" (it is busy: %s)", ag.Spec().SendBusy)
	}
	var msg string
	switch via {
	case "queued":
		msg = fmt.Sprintf("sent to %s (queued for its own `curia watch`%s)", name, busySuffix)
	case "uds":
		msg = fmt.Sprintf("sent to %s (direct UDS%s)", name, busySuffix)
	default:
		msg = fmt.Sprintf("sent to %s%s", name, busySuffix)
	}
	return &SendResult{
		Worker:            name,
		Via:               via,
		Busy:              busy,
		Message:           msg,
		SyncedAttachments: syncedAtts,
		Warnings:          warnings,
	}, nil
}

func (m *Manager) messageHeader(cfg *config.Config, by string) string {
	switch by {
	case "", "secretary":
		return cfg.Tr(
			"[curia] 秘书转来的消息（不是用户在你窗口里打的字）：",
			"[curia] A message passed on by the secretary (not the user typing in your window):",
		)
	case "curia":
		return cfg.Tr(
			"[curia] curia 发来的系统消息（不是用户在你窗口里打的字）：",
			"[curia] A notice from curia itself (not the user typing in your window):",
		)
	default:
		return cfg.Tr(
			fmt.Sprintf("[curia] 委托你的 worker %s 发来的消息（不是用户在你窗口里打的字）：", by),
			fmt.Sprintf("[curia] A message from %s, the worker that delegated to you (not the user typing in your window):", by),
		)
	}
}

func (m *Manager) agyWorkerAllowsQueuedEvents(name string) bool {
	b, err := m.readWorkerFile(name, "prompt.md")
	if err != nil {
		// No prompt.md (unit test / fixture): allow UMB queued events per uds-control-rpc-v1.
		return true
	}
	return strings.Contains(string(b), "curia watch")
}

func (m *Manager) deliverMessage(ctx context.Context, name string, w registry.Worker, ag agents.Agent, cfg *config.Config, trimmed, by string, force bool, submitDelay time.Duration) (string, []string, []string, error) {
	var (
		syncedAtts []string
		warnings   []string
	)
	if w.String("host") != "" {
		trimmed, syncedAtts, warnings = m.rewriteRemoteMessageAttachments(ctx, w, trimmed, cfg)
	}
	fullText := m.messageHeader(cfg, by) + "\n" + trimmed

	// 1. Agy worker (local OR remote): enqueue to UMB for its background `curia watch`.
	if ag.Spec().Protocol == "agy" && cfg.AgyWorkerEventsEnabled() && !force && m.agyWorkerAllowsQueuedEvents(name) {
		st, err := m.umb()
		if err != nil {
			return "", syncedAtts, warnings, err
		}
		src := "secretary"
		if by == "curia" {
			src = "system"
		} else if by != "" && by != "secretary" {
			src = "worker:" + by
		}
		if _, _, err := st.Publish(fullText, umb.PublishOptions{
			Source:          src,
			Target:          "worker:" + name,
			Kind:            umb.MessageKind,
			Ring:            true,
			WriteLegacyFile: true,
			Zh:              cfg.IsZh(),
		}); err != nil {
			return "", syncedAtts, warnings, err
		}
		_ = m.AppendLog(name, by+"→worker", trimmed)
		return "queued", syncedAtts, warnings, nil
	}

	// 2. Opt-in Claude Code direct UDS peer messaging (`umb_claude_uds: true`).
	if !ag.Spec().External && !force && cfg.UmbClaudeUDS && w.String("host") == "" && w.String("session") != "" {
		if holder := m.liveHolder(w.String("session")); holder != nil && holder.MessagingSocketPath != "" {
			if err := m.sendViaClaudeUDS(holder, fullText, by); err == nil {
				_ = m.AppendLog(name, by+"→worker", trimmed)
				return "uds", syncedAtts, warnings, nil
			}
		}
	}

	// 3. Remote SSH worker: pure-Go SSH tmux bracketed paste.
	if w.String("host") != "" {
		opCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := m.remoteSendInput(opCtx, w, fullText, true, cfg); err != nil {
			return "", syncedAtts, warnings, err
		}
		_ = m.AppendLog(name, by+"→worker", trimmed)
		return "remote_pasted", syncedAtts, warnings, nil
	}

	// 4. Local embedded PTYHost session (if alive).
	if m.PTYHost != nil {
		if sess := m.PTYHost.GetSession(name); sess != nil && sess.IsAlive() {
			if err := sess.SendInput(fullText, true, true); err != nil {
				return "", syncedAtts, warnings, err
			}
			_ = m.AppendLog(name, by+"→worker", trimmed)
			return "pty", syncedAtts, warnings, nil
		}
	}

	// 5. Local tmux worker: bracketed paste + Enter.
	sock, target := m.Tmux.WorkerTarget(w, cfg.TmuxSocket)
	if target == "" {
		return "", syncedAtts, warnings, wrapErr(ErrPrecondition, "%s has no tmux pane target", name)
	}
	if submitDelay == 0 {
		submitDelay = 500 * time.Millisecond
	}
	if err := m.Tmux.BracketedPaste(sock, target, fullText, true, submitDelay); err != nil {
		return "", syncedAtts, warnings, err
	}
	_ = m.AppendLog(name, by+"→worker", trimmed)
	return "pasted", syncedAtts, warnings, nil
}

func (m *Manager) markAnswered(name, text string) {
	if !isUserDecision(text) {
		return
	}
	cfg := m.cfg()
	firstLine := strings.SplitN(strings.TrimLeft(text, " \t\r\n"), "\n", 2)[0]
	summary := util.TruncateRunes(cfg.Tr(
		fmt.Sprintf("已答，在处理：%s", firstLine),
		fmt.Sprintf("answered, working on it: %s", firstLine),
	), 200)
	_ = m.Registry.Update(func(reg *registry.Registry) error {
		w := reg.Workers[name]
		if w == nil {
			return nil
		}
		st := w.String("status")
		if st != "NEED_DECISION" && st != "BLOCKED" {
			return nil
		}
		w["status"] = "PROGRESS"
		w["pending_ask"] = nil
		w["last_summary"] = summary
		return nil
	})
}

// sendViaClaudeUDS writes peer-message frames directly to a live Claude Code session's UDS socket.
func (m *Manager) sendViaClaudeUDS(holder *ClaudeSession, text, sender string) error {
	if holder == nil || holder.MessagingSocketPath == "" {
		return fmt.Errorf("missing messagingSocketPath")
	}
	frames := make([]map[string]any, 0, 2)
	if tok := m.readClaudePeerToken(holder.PID); tok != "" {
		frames = append(frames, map[string]any{
			"type":  "auth",
			"token": tok,
		})
	}
	frames = append(frames, map[string]any{
		"type":       "message",
		"from":       sender,
		"sender":     sender,
		"session_id": holder.SessionID,
		"text":       text,
		"message":    text,
	})
	return writeClaudeSocketFrames(holder.MessagingSocketPath, frames)
}

func (m *Manager) readClaudePeerToken(pid int) string {
	if pid <= 0 {
		return ""
	}
	pattern := filepath.Join(m.claudeDir(), "sessions", fmt.Sprintf("%d.*.key", pid))
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return ""
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		return ""
	}
	var rec struct {
		PeerToken string `json:"peerToken"`
	}
	if json.Unmarshal(b, &rec) == nil {
		return rec.PeerToken
	}
	return ""
}

func writeClaudeSocketFrames(sockPath string, frames []map[string]any) error {
	conn, err := net.DialTimeout("unix", sockPath, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var sb strings.Builder
	for _, f := range frames {
		b, err := json.Marshal(f)
		if err != nil {
			return err
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	_, err = conn.Write([]byte(sb.String()))
	return err
}
