package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/util"
)

const (
	remoteInspectorActiveTTL   = 5 * time.Second
	remoteInspectorIdleTTL     = 60 * time.Second
	remoteInspectorFailBackoff = 15 * time.Second
	remoteInspectorCallTimeout = 1500 * time.Millisecond
)

type remoteInspectorCacheEntry struct {
	sessionID      string
	steps          []transcript.LiveStep
	subtasks       []transcript.LiveSubtask
	initialMD      string
	hasInitial     bool
	fetchedAt      time.Time
	stepsFetchedAt time.Time
	failUntil      time.Time
	failures       int
}

func (d *Daemon) clearRemoteInspectorCache(name string) {
	if d == nil || name == "" {
		return
	}
	d.remoteInspectorMu.Lock()
	delete(d.remoteInspectorCache, name)
	d.remoteInspectorMu.Unlock()
}

func (d *Daemon) localStepsModTime(session string) (time.Time, bool) {
	if d == nil || d.Home == "" || session == "" ||
		strings.Contains(session, "..") || strings.ContainsAny(session, `/\`) {
		return time.Time{}, false
	}
	p := filepath.Join(d.Home, "workers", session, "steps.json")
	lfi, err := os.Lstat(p)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return time.Time{}, false
	}
	return lfi.ModTime(), true
}

func cloneLiveSteps(in []transcript.LiveStep) []transcript.LiveStep {
	if len(in) == 0 {
		return nil
	}
	out := make([]transcript.LiveStep, len(in))
	copy(out, in)
	return out
}

func cloneLiveSubtasks(in []transcript.LiveSubtask) []transcript.LiveSubtask {
	if len(in) == 0 {
		return nil
	}
	out := make([]transcript.LiveSubtask, len(in))
	copy(out, in)
	return out
}

func parseRemoteSubtasksFromAny(raw any) []transcript.LiveSubtask {
	if raw == nil {
		return nil
	}
	if sl, ok := raw.([]transcript.LiveSubtask); ok {
		return cloneLiveSubtasks(sl)
	}
	b, err := json.Marshal(raw)
	if err != nil || len(b) == 0 {
		return nil
	}
	var out []transcript.LiveSubtask
	if json.Unmarshal(b, &out) != nil || len(out) == 0 {
		return nil
	}
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}

func inspectorHasSteps(insp map[string]any) bool {
	if insp == nil {
		return false
	}
	switch v := insp["steps"].(type) {
	case []transcript.LiveStep:
		return len(v) > 0
	case []any:
		return len(v) > 0
	}
	return false
}

func inspectorHasSubtasks(insp map[string]any) bool {
	if insp == nil {
		return false
	}
	switch v := insp["subtasks"].(type) {
	case []transcript.LiveSubtask:
		return len(v) > 0
	case []any:
		return len(v) > 0
	}
	return false
}

func inspectorHasGoalFromInitial(insp map[string]any) bool {
	if insp == nil {
		return false
	}
	switch g := insp["goal"].(type) {
	case *transcript.InspectorGoal:
		return g != nil && (g.Source == "initial.md" || g.Source == "task.md" || g.Source == "remote_initial.md")
	case map[string]any:
		src, _ := g["source"].(string)
		return src == "initial.md" || src == "task.md" || src == "remote_initial.md"
	}
	return false
}

func applyCachedRemoteInspector(insp map[string]any, entry *remoteInspectorCacheEntry, localStepsModTime time.Time) {
	if insp == nil || entry == nil {
		return
	}
	if len(entry.steps) > 0 {
		stepsAt := entry.stepsFetchedAt
		if stepsAt.IsZero() {
			stepsAt = entry.fetchedAt
		}
		preserveLocal := inspectorHasSteps(insp) &&
			!localStepsModTime.IsZero() &&
			localStepsModTime.After(stepsAt)
		if !preserveLocal {
			insp["steps"] = cloneLiveSteps(entry.steps)
		}
	}
	if !inspectorHasSubtasks(insp) && len(entry.subtasks) > 0 {
		insp["subtasks"] = cloneLiveSubtasks(entry.subtasks)
	}
	if !inspectorHasGoalFromInitial(insp) && strings.TrimSpace(entry.initialMD) != "" {
		if g := transcript.ParseInspectorGoal(entry.initialMD, "remote_initial.md"); g != nil {
			insp["goal"] = g
		}
	}
}

func (d *Daemon) persistRemoteStepsCache(session string, steps []transcript.LiveStep) {
	if d.Home == "" || session == "" || len(steps) == 0 ||
		strings.Contains(session, "..") || strings.ContainsAny(session, `/\`) {
		return
	}
	b, err := json.Marshal(steps)
	if err != nil {
		return
	}
	_ = util.AtomicWriteFile(filepath.Join(d.Home, "workers", session, "steps.json"), append(b, '\n'), 0o600, 0o755)
}

func (d *Daemon) sendRemoteInspectorHostCmd(
	ctx context.Context,
	mux *remote.HostMux,
	hostKey, method string,
	params map[string]any,
) (*remote.MuxFrame, error) {
	if d.remoteInspectorCmdFn != nil {
		return d.remoteInspectorCmdFn(ctx, mux, hostKey, method, params)
	}
	if mux == nil || !mux.Connected() {
		return nil, errors.New("remote host mux disconnected")
	}
	return mux.SendHostCommand(ctx, method, params)
}

// enrichInspectorForRemote supplements a remote --host worker's inspector response with
// cached remote steps/subtasks and (when local initial.md is absent) remote initial.md
// over the existing persistent HostMux channel. Never opens ad-hoc SSH connections or
// queries the remote host on hot paths within the TTL / backoff window.
func (d *Daemon) enrichInspectorForRemote(ctx context.Context, session string, meta registry.Worker, insp map[string]any) {
	if d == nil || meta == nil || insp == nil || session == "" || session == "secretary" {
		return
	}
	if strings.TrimSpace(meta.String("host")) == "" {
		return
	}

	sid := strings.TrimSpace(meta.String("session"))
	if sid == "" {
		sid = strings.TrimSpace(meta.String("session_id"))
	}
	eng := strings.ToLower(strings.TrimSpace(meta.String("agent")))
	if eng == "" {
		eng = "claude"
	}
	needInitial := !inspectorHasGoalFromInitial(insp)
	now := time.Now()
	curTTL := remoteInspectorIdleTTL
	if lifecycle.IsActiveWorkerStatus(strings.ToUpper(strings.TrimSpace(meta.String("status")))) {
		curTTL = remoteInspectorActiveTTL
	}
	localStepsMT, _ := d.localStepsModTime(session)

	d.remoteInspectorMu.Lock()
	cached := d.remoteInspectorCache[session]
	if cached != nil {
		sessionChanged := cached.sessionID != "" && cached.sessionID != sid
		var (
			snap              remoteInspectorCacheEntry
			fresh             bool
			inBackoff         bool
			alreadyHasInitial bool
		)
		if !sessionChanged {
			// Apply whatever valid cached state we already have for this session.
			snap = *cached
			snap.steps = cloneLiveSteps(cached.steps)
			snap.subtasks = cloneLiveSubtasks(cached.subtasks)
			sameSession := cached.sessionID == sid
			fresh = sameSession && !cached.fetchedAt.IsZero() && now.Before(cached.fetchedAt.Add(curTTL))
			inBackoff = now.Before(cached.failUntil)
			alreadyHasInitial = cached.hasInitial
		}
		d.remoteInspectorMu.Unlock()

		if !sessionChanged {
			applyCachedRemoteInspector(insp, &snap, localStepsMT)
			if fresh || inBackoff {
				return
			}
			if alreadyHasInitial {
				needInitial = false
			}
		}
	} else {
		d.remoteInspectorMu.Unlock()
	}

	// Nothing to query if neither session_id nor remote initial.md nor fallback window is available.
	win := strings.TrimSpace(meta.String("window"))
	if sid == "" && !needInitial && !(eng == "agy" && win != "") {
		return
	}

	var mux *remote.HostMux
	var hostKey string
	if d.remoteInspectorCmdFn != nil {
		hostKey = workerHostSpec(meta)
	} else {
		mux, hostKey = d.lookupHostMuxForWorkerCached(meta)
		if mux == nil || !mux.Connected() {
			return
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, remoteInspectorCallTimeout)
	defer cancel()

	var (
		fetchedSteps    []transcript.LiveStep
		fetchedSubtasks []transcript.LiveSubtask
		fetchedInitial  string
		callFailed      bool
	)

	resp, err := d.sendRemoteInspectorHostCmd(callCtx, mux, hostKey, "worker.read_inspector_data", map[string]any{
		"worker":       session,
		"agent":        eng,
		"session_id":   sid,
		"need_initial": needInitial,
	})
	if err != nil || resp == nil || !resp.OK {
		isUnknownCmd := resp != nil && strings.Contains(strings.ToLower(resp.Error), "unknown host_cmd")
		if isUnknownCmd && eng == "agy" && win != "" && !inspectorHasSteps(insp) {
			// Backward-compatible fallback for older remote binaries without worker.read_inspector_data:
			// extract steps rendered by agy update_steps from a single cached capture_pane call.
			capResp, capErr := d.sendRemoteInspectorHostCmd(callCtx, mux, hostKey, "tmux.capture_pane", buildRemoteCapturePaneParams(meta, 80))
			if capErr == nil && capResp != nil && capResp.OK && capResp.Payload != nil {
				if screen, _ := capResp.Payload["output"].(string); screen != "" {
					fetchedSteps = transcript.ExtractAgyStepsFromScreen(screen)
				}
			} else {
				callFailed = true
			}
		} else {
			callFailed = true
		}
	} else if resp.Payload != nil {
		fetchedSteps = transcript.NormalizeLiveStepsFromAny(resp.Payload["steps"])
		fetchedSubtasks = parseRemoteSubtasksFromAny(resp.Payload["subtasks"])
		if rawInit, ok := resp.Payload["initial_md"].(string); ok && strings.TrimSpace(rawInit) != "" {
			fetchedInitial = rawInit
		}
	}

	d.remoteInspectorMu.Lock()
	if d.remoteInspectorCache == nil {
		d.remoteInspectorCache = map[string]*remoteInspectorCacheEntry{}
	}
	entry := d.remoteInspectorCache[session]
	if entry == nil {
		entry = &remoteInspectorCacheEntry{}
		d.remoteInspectorCache[session] = entry
	}
	if entry.sessionID != "" && entry.sessionID != sid {
		entry.steps = nil
		entry.subtasks = nil
		entry.initialMD = ""
		entry.hasInitial = false
		entry.fetchedAt = time.Time{}
		entry.stepsFetchedAt = time.Time{}
		entry.failures = 0
		entry.failUntil = time.Time{}
	}
	entry.sessionID = sid
	if callFailed {
		entry.failures++
		backoff := remoteInspectorFailBackoff * time.Duration(entry.failures)
		if backoff > remoteInspectorIdleTTL {
			backoff = remoteInspectorIdleTTL
		}
		entry.failUntil = now.Add(backoff)
	} else {
		entry.failures = 0
		entry.failUntil = time.Time{}
		entry.fetchedAt = now
		if len(fetchedSteps) > 0 {
			entry.steps = cloneLiveSteps(fetchedSteps)
			entry.stepsFetchedAt = now
		}
		if len(fetchedSubtasks) > 0 {
			entry.subtasks = cloneLiveSubtasks(fetchedSubtasks)
		}
		if fetchedInitial != "" {
			entry.initialMD = fetchedInitial
			entry.hasInitial = true
		} else if needInitial {
			// Remote initial.md didn't exist; don't keep requesting it on every refresh.
			entry.hasInitial = true
		}
	}
	snap := *entry
	snap.steps = cloneLiveSteps(entry.steps)
	snap.subtasks = cloneLiveSubtasks(entry.subtasks)
	d.remoteInspectorMu.Unlock()

	applyCachedRemoteInspector(insp, &snap, localStepsMT)
	if len(fetchedSteps) > 0 {
		d.persistRemoteStepsCache(session, fetchedSteps)
	}
}
