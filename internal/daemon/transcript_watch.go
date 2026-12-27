package daemon

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/registry"
)

const defaultTranscriptPollInterval = 2 * time.Second

type transcriptFileSig struct {
	exists          bool
	size            int64
	modTimeUnixNano int64
}

func statTranscriptFile(path string) transcriptFileSig {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return transcriptFileSig{}
	}
	return transcriptFileSig{
		exists:          true,
		size:            fi.Size(),
		modTimeUnixNano: fi.ModTime().UnixNano(),
	}
}

func normalizeWatchPath(path string) string {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." {
		return ""
	}
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	return clean
}

func (d *Daemon) recordViewedSession(session string) {
	s := strings.TrimSpace(session)
	if s == "" {
		return
	}
	d.transcriptWatchMu.Lock()
	if d.viewedSessions == nil {
		d.viewedSessions = map[string]struct{}{}
	}
	d.viewedSessions[s] = struct{}{}
	d.transcriptWatchMu.Unlock()
}

func (d *Daemon) registerTranscriptWatch(sessionName, rawPath string) {
	abs := normalizeWatchPath(rawPath)
	if abs == "" || sessionName == "" {
		return
	}
	pathsToWatch := []string{abs}
	if realP, err := filepath.EvalSymlinks(abs); err == nil {
		realAbs := normalizeWatchPath(realP)
		if realAbs != "" && realAbs != abs {
			pathsToWatch = append(pathsToWatch, realAbs)
		}
	}

	var newlyAdded []string
	d.transcriptWatchMu.Lock()
	if d.watchedTranscripts == nil {
		d.watchedTranscripts = map[string]map[string]bool{}
	}
	if d.transcriptStats == nil {
		d.transcriptStats = map[string]transcriptFileSig{}
	}
	for _, p := range pathsToWatch {
		sessSet := d.watchedTranscripts[p]
		if sessSet == nil {
			sessSet = map[string]bool{}
			d.watchedTranscripts[p] = sessSet
			newlyAdded = append(newlyAdded, p)
		}
		sessSet[sessionName] = true
		if _, ok := d.transcriptStats[p]; !ok {
			d.transcriptStats[p] = statTranscriptFile(p)
		}
	}
	d.transcriptWatchMu.Unlock()

	if d.FSWatch != nil {
		for _, p := range newlyAdded {
			_ = d.FSWatch.AddTranscriptLazy(p)
		}
	}
}

// ensureSessionTranscriptWatch records session as viewed and attaches an fswatch rule
// for its resolved transcript path (if any).
func (d *Daemon) ensureSessionTranscriptWatch(session, engine string, meta registry.Worker) {
	d.recordViewedSession(session)
	resolver, ok := d.Providers.Transcript.(TranscriptPathResolver)
	if !ok {
		return
	}
	if p := resolver.ResolveTranscriptPath(d.Home, session, engine, meta); p != "" {
		d.registerTranscriptWatch(session, p)
	}
}

// syncTranscriptWatches resolves and registers watches for secretary, active workers,
// and any sessions recently opened by Workbench clients.
func (d *Daemon) syncTranscriptWatches() {
	if d.isStopped() {
		return
	}
	resolver, ok := d.Providers.Transcript.(TranscriptPathResolver)
	if !ok {
		return
	}
	cfg := config.Load(d.Home)
	secMeta := d.secretaryMeta(cfg)
	if p := resolver.ResolveTranscriptPath(d.Home, "secretary", secMeta.String("agent"), secMeta); p != "" {
		d.registerTranscriptWatch("secretary", p)
	}

	reg, _ := d.Registry.Read()
	d.transcriptWatchMu.Lock()
	viewed := make([]string, 0, len(d.viewedSessions))
	for s := range d.viewedSessions {
		if s != "secretary" {
			viewed = append(viewed, s)
		}
	}
	d.transcriptWatchMu.Unlock()

	seen := map[string]bool{"secretary": true}
	if reg != nil {
		for name, w := range reg.Workers {
			st := strings.ToUpper(strings.TrimSpace(w.String("status")))
			if !lifecycle.IsActiveWorkerStatus(st) && st != "IDLE" && st != "WAITING" {
				continue
			}
			eng := w.String("agent")
			if eng == "" {
				eng = "claude"
			}
			seen[name] = true
			if p := resolver.ResolveTranscriptPath(d.Home, name, eng, w); p != "" {
				d.registerTranscriptWatch(name, p)
			}
		}
	}
	for _, sname := range viewed {
		if seen[sname] {
			continue
		}
		meta, eng := d.sessionMetaAndEngine(sname)
		if p := resolver.ResolveTranscriptPath(d.Home, sname, eng, meta); p != "" {
			d.registerTranscriptWatch(sname, p)
		}
	}
}

func (d *Daemon) handleTranscriptBatch(paths []string) {
	if d.isStopped() || len(paths) == 0 {
		return
	}
	affected := map[string]string{} // session -> path

	d.transcriptWatchMu.Lock()
	for _, raw := range paths {
		p := normalizeWatchPath(raw)
		if p == "" {
			continue
		}
		sig := statTranscriptFile(p)
		d.transcriptStats[p] = sig
		if sessions, ok := d.watchedTranscripts[p]; ok {
			for sname := range sessions {
				affected[sname] = p
			}
		}
		if realP, err := filepath.EvalSymlinks(p); err == nil {
			realAbs := normalizeWatchPath(realP)
			if realAbs != "" && realAbs != p {
				d.transcriptStats[realAbs] = sig
				if sessions, ok := d.watchedTranscripts[realAbs]; ok {
					for sname := range sessions {
						affected[sname] = realAbs
					}
				}
			}
		}
	}
	d.transcriptWatchMu.Unlock()

	if len(affected) == 0 {
		return
	}
	d.broadcastTurnsUpdated(affected, "fswatch")
}

func (d *Daemon) broadcastTurnsUpdated(affected map[string]string, reason string) {
	if d.isStopped() || len(affected) == 0 {
		return
	}
	names := make([]string, 0, len(affected))
	for sname := range affected {
		names = append(names, sname)
	}
	sort.Strings(names)
	for _, sname := range names {
		d.Events.Broadcast("turns.updated", map[string]any{
			"session": sname,
			"path":    affected[sname],
			"reason":  reason,
		}, sname)
	}
	d.broadcastStateAsync(false, "transcript.updated", true)
}

func (d *Daemon) pollWatchedTranscriptStats() {
	if d.isStopped() || d.Events.ClientCount() == 0 {
		return
	}
	d.syncTranscriptWatches()

	d.transcriptWatchMu.Lock()
	snapshot := make(map[string][]string, len(d.watchedTranscripts))
	prevSigs := make(map[string]transcriptFileSig, len(d.watchedTranscripts))
	for p, sessSet := range d.watchedTranscripts {
		list := make([]string, 0, len(sessSet))
		for sname := range sessSet {
			list = append(list, sname)
		}
		snapshot[p] = list
		prevSigs[p] = d.transcriptStats[p]
	}
	d.transcriptWatchMu.Unlock()

	affected := map[string]string{}
	var newlyCreated []string
	updatedSigs := map[string]transcriptFileSig{}

	for p, sessions := range snapshot {
		cur := statTranscriptFile(p)
		prev := prevSigs[p]
		if cur == prev {
			continue
		}
		updatedSigs[p] = cur
		if cur.exists && !prev.exists {
			newlyCreated = append(newlyCreated, p)
		}
		if cur.exists || prev.exists {
			for _, sname := range sessions {
				affected[sname] = p
			}
		}
	}

	if len(updatedSigs) > 0 {
		d.transcriptWatchMu.Lock()
		for p, sig := range updatedSigs {
			d.transcriptStats[p] = sig
		}
		d.transcriptWatchMu.Unlock()
	}
	if d.FSWatch != nil {
		for _, p := range newlyCreated {
			_ = d.FSWatch.AddTranscriptLazy(p)
		}
	}
	if len(affected) > 0 {
		d.broadcastTurnsUpdated(affected, "stat")
	}
}

func (d *Daemon) transcriptWatchInterval() time.Duration {
	if d.opts.TranscriptPollInterval > 0 {
		return d.opts.TranscriptPollInterval
	}
	return defaultTranscriptPollInterval
}

func (d *Daemon) transcriptWatchLoop() {
	defer d.wg.Done()
	ticker := time.NewTicker(d.transcriptWatchInterval())
	defer ticker.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			d.pollWatchedTranscriptStats()
		}
	}
}
