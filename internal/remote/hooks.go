package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// SyncHooksOptions configures remote CLI hook installation and legacy migration over SFTP.
type SyncHooksOptions struct {
	// RemoteBin is the absolute path to the deployed remote `curia` binary
	// (e.g. "/home/dev/.curia-remote/bin/curia"). Required.
	RemoteBin string
	// Agents optionally limits which agent hook files to sync (values: "agy", "codex", "cursor").
	// When empty, "agy" is synced unconditionally and "codex"/"cursor" are synced if their
	// config directories (~/.codex, ~/.cursor) exist on the remote host.
	Agents []string
	// Now optionally overrides the clock used for backup timestamps (defaults to time.Now).
	Now func() time.Time
}

// SyncHooksResult summarizes remote hook synchronization and legacy cleanup.
type SyncHooksResult struct {
	Checked  []string `json:"checked,omitempty"`
	Updated  []string `json:"updated,omitempty"`
	Migrated []string `json:"migrated,omitempty"`
}

// SyncRemoteHooks installs or updates curia worker hooks on the remote host over SFTP
// (zero Python required) and migrates/removes legacy `agentsec-worker` / `AGENTSEC_WORKER`
// hook entries so remote workers trigger `curia hook ...` cleanly.
func SyncRemoteHooks(ctx context.Context, client *ssh.Client, opts SyncHooksOptions) (*SyncHooksResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	remoteBin := strings.TrimSpace(opts.RemoteBin)
	if remoteBin == "" {
		return nil, fmt.Errorf("sync remote hooks: RemoteBin must not be empty")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	sftpClient, sftpSess, err := newConcurrentSFTPClient(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("sync remote hooks: open SFTP subsystem: %w", err)
	}
	defer func() {
		_ = sftpSess.Close()
		_ = sftpClient.Close()
	}()
	stopCancel := context.AfterFunc(ctx, func() {
		_ = sftpSess.Close()
	})
	defer stopCancel()

	homeDir, err := sftpClient.Getwd()
	if err != nil || strings.TrimSpace(homeDir) == "" {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if out, rerr := runSSHExec(ctx, client, `printf '%s' "$HOME"`); rerr == nil && strings.TrimSpace(out) != "" {
			homeDir = strings.TrimSpace(out)
		} else {
			return nil, fmt.Errorf("sync remote hooks: resolve remote home: %w", err)
		}
	}

	explicit := map[string]bool{}
	for _, a := range opts.Agents {
		if s := strings.ToLower(strings.TrimSpace(a)); s != "" {
			explicit[s] = true
		}
	}
	wantAll := len(explicit) == 0

	res := &SyncHooksResult{}
	quotedBin := shellQuote(remoteBin)

	// 1. Antigravity CLI (~/.gemini/config/hooks.json)
	if wantAll || explicit["agy"] {
		agyPath := path.Join(homeDir, ".gemini", "config", "hooks.json")
		res.Checked = append(res.Checked, agyPath)
		changed, migrated, err := syncRemoteAgyHooks(sftpClient, agyPath, quotedBin, nowFn())
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			return res, fmt.Errorf("sync agy hooks (%s): %w", agyPath, err)
		}
		if changed {
			res.Updated = append(res.Updated, agyPath)
		}
		if migrated {
			res.Migrated = append(res.Migrated, "agy:agentsec-worker")
		}
	}

	// 2. Codex CLI (~/.codex/hooks.json)
	if explicit["codex"] || (wantAll && remoteSFTPDirExists(sftpClient, path.Join(homeDir, ".codex"))) {
		codexPath := path.Join(homeDir, ".codex", "hooks.json")
		res.Checked = append(res.Checked, codexPath)
		changed, migrated, err := syncRemoteGlobalHooks(
			sftpClient,
			codexPath,
			map[string]any{"hooks": map[string]any{}},
			map[string]string{
				"SessionStart":     "start",
				"UserPromptSubmit": "prompt",
				"Stop":             "stop",
			},
			"codex",
			quotedBin,
			func(event, command string) map[string]any {
				entry := map[string]any{"type": "command", "command": command}
				if event == "SessionStart" {
					entry["additionalContextLimit"] = 0
				}
				return map[string]any{"hooks": []any{entry}}
			},
			nowFn(),
		)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			return res, fmt.Errorf("sync codex hooks (%s): %w", codexPath, err)
		}
		if changed {
			res.Updated = append(res.Updated, codexPath)
		}
		if migrated {
			res.Migrated = append(res.Migrated, "codex:AGENTSEC_WORKER")
		}
	}

	// 3. Cursor CLI (~/.cursor/hooks.json)
	if explicit["cursor"] || (wantAll && remoteSFTPDirExists(sftpClient, path.Join(homeDir, ".cursor"))) {
		cursorPath := path.Join(homeDir, ".cursor", "hooks.json")
		res.Checked = append(res.Checked, cursorPath)
		changed, migrated, err := syncRemoteGlobalHooks(
			sftpClient,
			cursorPath,
			map[string]any{"version": 1, "hooks": map[string]any{}},
			map[string]string{
				"sessionStart":       "start",
				"beforeSubmitPrompt": "prompt",
				"stop":               "stop",
			},
			"cursor",
			quotedBin,
			func(_ string, command string) map[string]any {
				return map[string]any{"type": "command", "command": command}
			},
			nowFn(),
		)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			return res, fmt.Errorf("sync cursor hooks (%s): %w", cursorPath, err)
		}
		if changed {
			res.Updated = append(res.Updated, cursorPath)
		}
		if migrated {
			res.Migrated = append(res.Migrated, "cursor:AGENTSEC_WORKER")
		}
	}

	return res, nil
}

func remoteSFTPDirExists(sc *sftp.Client, dir string) bool {
	st, err := sc.Stat(dir)
	return err == nil && st.IsDir()
}

func readRemoteSFTPFile(sc *sftp.Client, p string) ([]byte, bool, error) {
	f, err := sc.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 2*1024*1024))
	if err != nil {
		return nil, true, err
	}
	return data, true, nil
}

func atomicWriteRemoteFileWithBackup(sc *sftp.Client, remotePath string, content []byte, existed bool, oldBytes []byte, now time.Time) (bool, error) {
	if existed && string(oldBytes) == string(content) {
		return false, nil
	}
	dir := path.Dir(remotePath)
	if err := sc.MkdirAll(dir); err != nil {
		return false, fmt.Errorf("mkdir %s: %w", dir, err)
	}
	if existed && len(oldBytes) > 0 {
		bakPath := fmt.Sprintf("%s.bak-curia-%s-%d", remotePath, now.Format("20060102-150405"), os.Getpid())
		if bf, err := sc.OpenFile(bakPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC); err == nil {
			_, _ = bf.Write(oldBytes)
			_ = bf.Close()
			_ = sc.Chmod(bakPath, 0o600)
		}
	}
	tmpPath := fmt.Sprintf("%s.curia-tmp.%d.%d", remotePath, os.Getpid(), now.UnixNano())
	f, err := sc.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		_ = sc.Remove(tmpPath)
		return false, err
	}
	if err := f.Close(); err != nil {
		_ = sc.Remove(tmpPath)
		return false, err
	}
	_ = sc.Chmod(tmpPath, 0o600)
	if err := atomicSFTPRename(sc, tmpPath, remotePath); err != nil {
		_ = sc.Remove(tmpPath)
		return false, err
	}
	return true, nil
}

func syncRemoteAgyHooks(sc *sftp.Client, hooksPath, quotedBin string, now time.Time) (changed bool, migrated bool, err error) {
	oldBytes, existed, err := readRemoteSFTPFile(sc, hooksPath)
	if err != nil {
		return false, false, err
	}
	conf := map[string]any{}
	if existed && strings.TrimSpace(string(oldBytes)) != "" {
		if jerr := json.Unmarshal(oldBytes, &conf); jerr != nil {
			return false, false, fmt.Errorf("parse %s: %w", hooksPath, jerr)
		}
	}
	if _, hasLegacy := conf["agentsec-worker"]; hasLegacy {
		delete(conf, "agentsec-worker")
		migrated = true
	}
	conf["curia-worker"] = map[string]any{
		"SessionStart": []any{
			map[string]any{
				"type":    "command",
				"command": fmt.Sprintf(`[ -z "${CURIA_WORKER:-}" ] || %s hook agent-start agy`, quotedBin),
			},
		},
		"PreInvocation": []any{
			map[string]any{
				"type":    "command",
				"command": fmt.Sprintf(`[ -z "${CURIA_WORKER:-}" ] || %s hook agent-prompt agy`, quotedBin),
			},
		},
		"Stop": []any{
			map[string]any{
				"type":    "command",
				"command": fmt.Sprintf(`[ -z "${CURIA_WORKER:-}" ] || %s hook agent-stop agy`, quotedBin),
			},
		},
	}
	out, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return false, migrated, err
	}
	out = append(out, '\n')
	changed, err = atomicWriteRemoteFileWithBackup(sc, hooksPath, out, existed, oldBytes, now)
	return changed, migrated, err
}

func syncRemoteGlobalHooks(
	sc *sftp.Client,
	hooksPath string,
	emptyTemplate map[string]any,
	hookEvents map[string]string,
	protocol string,
	quotedBin string,
	entryBuilder func(event, command string) map[string]any,
	now time.Time,
) (changed bool, migrated bool, err error) {
	oldBytes, existed, err := readRemoteSFTPFile(sc, hooksPath)
	if err != nil {
		return false, false, err
	}
	conf := map[string]any{}
	if existed && strings.TrimSpace(string(oldBytes)) != "" {
		if jerr := json.Unmarshal(oldBytes, &conf); jerr != nil {
			return false, false, fmt.Errorf("parse %s: %w", hooksPath, jerr)
		}
	} else {
		for k, v := range emptyTemplate {
			conf[k] = v
		}
	}

	hooks, _ := conf["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}

	for event, rawList := range hooks {
		items, ok := rawList.([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(items))
		for _, item := range items {
			b, _ := json.Marshal(item)
			s := string(b)
			if strings.Contains(s, "AGENTSEC_WORKER") {
				migrated = true
				continue
			}
			if strings.Contains(s, "CURIA_WORKER") {
				continue
			}
			kept = append(kept, item)
		}
		_, isCuriaEvent := hookEvents[event]
		if len(kept) > 0 || len(items) == 0 || isCuriaEvent {
			hooks[event] = kept
		} else {
			delete(hooks, event)
		}
	}

	events := make([]string, 0, len(hookEvents))
	for ev := range hookEvents {
		events = append(events, ev)
	}
	sort.Strings(events)
	for _, ev := range events {
		kind := hookEvents[ev]
		cmd := fmt.Sprintf(`[ -z "${CURIA_WORKER:-}" ] || %s hook %s %s`,
			quotedBin, shellQuote("agent-"+kind), shellQuote(protocol))
		existing, _ := hooks[ev].([]any)
		existing = append(existing, entryBuilder(ev, cmd))
		hooks[ev] = existing
	}
	conf["hooks"] = hooks

	out, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return false, migrated, err
	}
	out = append(out, '\n')
	changed, err = atomicWriteRemoteFileWithBackup(sc, hooksPath, out, existed, oldBytes, now)
	return changed, migrated, err
}
