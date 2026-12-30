package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
)

type registeredProtectionSet struct {
	reg                  *registry.Registry
	names                map[string]bool
	localRegisteredNames map[string]bool
	localWinIDs          map[string]bool
	localPaneIDs         map[string]bool
	localTabNames        map[string]bool
	remoteWinIDs         map[string]map[string]bool
}

func remoteHostCanonKey(hc RemoteHostConfig) string {
	sess := hc.TmuxSession
	if sess == "" {
		sess = defaultRemoteTmuxSession
	}
	return fmt.Sprintf("%s|%d|%s", strings.TrimSpace(hc.Target), hc.Port, strings.TrimSpace(sess))
}

func (m *Manager) buildRegisteredProtectionSet(cfg *config.Config) *registeredProtectionSet {
	prot := &registeredProtectionSet{
		names:                map[string]bool{},
		localRegisteredNames: map[string]bool{},
		localWinIDs:          map[string]bool{},
		localPaneIDs:         map[string]bool{},
		localTabNames:        map[string]bool{},
		remoteWinIDs:         map[string]map[string]bool{},
	}
	addWorker := func(name string, w registry.Worker) {
		if name != "" {
			prot.names[name] = true
			prot.localTabNames[name] = true
		}
		if w == nil {
			return
		}
		for _, fn := range formerNames(w) {
			if fn != "" {
				prot.names[fn] = true
				prot.localTabNames[fn] = true
			}
		}
		if pid := strings.TrimSpace(w.String("pane_id")); pid != "" {
			prot.localPaneIDs[pid] = true
		}
		host := strings.TrimSpace(w.String("host"))
		if host == "" {
			if name != "" {
				prot.localRegisteredNames[name] = true
			}
			if win := strings.TrimSpace(w.String("window")); win != "" {
				prot.localWinIDs[win] = true
			}
			return
		}
		if lw := strings.TrimSpace(w.String("local_window")); lw != "" {
			prot.localWinIDs[lw] = true
		}
		if name != "" {
			tab := RemoteViewTabName(name, w.String("host_alias"), host)
			prot.localTabNames[tab] = true
		}
		if rwin := strings.TrimSpace(w.String("window")); rwin != "" {
			if hc, err := remoteHostFromWorker(w, cfg); err == nil {
				ck := remoteHostCanonKey(hc)
				if prot.remoteWinIDs[ck] == nil {
					prot.remoteWinIDs[ck] = map[string]bool{}
				}
				prot.remoteWinIDs[ck][rwin] = true
			}
			for _, rawHost := range []string{strings.TrimSpace(w.String("host_alias")), host} {
				if rawHost != "" {
					if prot.remoteWinIDs[rawHost] == nil {
						prot.remoteWinIDs[rawHost] = map[string]bool{}
					}
					prot.remoteWinIDs[rawHost][rwin] = true
				}
			}
		}
	}

	if reg, err := m.Registry.Read(); err == nil && reg != nil {
		prot.reg = reg
		for name, w := range reg.Workers {
			addWorker(name, w)
		}
	}

	// Also protect any workers mid-spawn (spawning.json) so we never race with `curia spawn`.
	if entries, err := os.ReadDir(filepath.Join(m.Home, "workers")); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			name := ent.Name()
			if staged := m.Registry.ReadSpawning(name); staged != nil {
				addWorker(name, staged)
			}
		}
	}
	return prot
}

func (p *registeredProtectionSet) isLocalWindowProtected(wd SessionWindowDetail) bool {
	if wd.IsSecretary {
		return true
	}
	if p.localWinIDs[wd.ID] {
		return true
	}
	for _, pid := range wd.PaneIDs {
		if p.localPaneIDs[pid] {
			return true
		}
	}
	if wd.Name != "" {
		if p.names[wd.Name] || p.localTabNames[wd.Name] {
			return true
		}
		if base, _, hasAt := strings.Cut(wd.Name, "@"); hasAt && base != "" && p.names[base] {
			return true
		}
	}
	return false
}

func (p *registeredProtectionSet) isRemoteWindowProtected(hc RemoteHostConfig, rw RemoteTmuxWindow) bool {
	if strings.EqualFold(strings.TrimSpace(rw.Name), "secretary") {
		return true
	}
	if rw.Name != "" && p.names[rw.Name] {
		return true
	}
	if m := p.remoteWinIDs[remoteHostCanonKey(hc)]; m != nil && m[rw.ID] {
		return true
	}
	if hc.Alias != "" {
		if m := p.remoteWinIDs[hc.Alias]; m != nil && m[rw.ID] {
			return true
		}
	}
	if hc.Target != "" {
		if m := p.remoteWinIDs[hc.Target]; m != nil && m[rw.ID] {
			return true
		}
	}
	return false
}

func collectRemoteHostConfigs(reg *registry.Registry, cfg *config.Config) []RemoteHostConfig {
	seen := map[string]bool{}
	var out []RemoteHostConfig
	add := func(hc RemoteHostConfig) {
		if strings.TrimSpace(hc.Target) == "" {
			return
		}
		if hc.TmuxSession == "" {
			hc.TmuxSession = defaultRemoteTmuxSession
		}
		ck := remoteHostCanonKey(hc)
		if seen[ck] {
			return
		}
		seen[ck] = true
		out = append(out, hc)
	}

	if cfg != nil && cfg.Raw != nil {
		if hostsMap, ok := cfg.Raw["hosts"].(map[string]any); ok {
			keys := make([]string, 0, len(hostsMap))
			for k := range hostsMap {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, alias := range keys {
				if hc, err := ResolveRemoteHost(alias, cfg); err == nil {
					add(hc)
				}
			}
		}
	}

	if reg != nil {
		names := make([]string, 0, len(reg.Workers))
		for n := range reg.Workers {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			w := reg.Workers[n]
			if w == nil || strings.TrimSpace(w.String("host")) == "" {
				continue
			}
			if hc, err := remoteHostFromWorker(w, cfg); err == nil {
				add(hc)
			}
		}
	}
	return out
}

func orphanWorkerKeyFromLocalWindowName(wname string) string {
	wname = strings.TrimSpace(wname)
	if wname == "" {
		return ""
	}
	if base, _, hasAt := strings.Cut(wname, "@"); hasAt {
		if ValidWorkerName(base) {
			return base
		}
	}
	if ValidWorkerName(wname) {
		return wname
	}
	return ""
}

func hasRemoteViewStartCmd(cmds []string) bool {
	for _, c := range cmds {
		if strings.Contains(c, "remote-view") {
			return true
		}
	}
	return false
}

func (m *Manager) hasKnownWorkerDir(name string) bool {
	if !ValidWorkerName(name) {
		return false
	}
	if _, err := os.Stat(filepath.Join(m.Home, "workers", name)); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(m.Home, "reports", name+".log")); err == nil {
		return true
	}
	return false
}

func sliceContains(xs []string, target string) bool {
	for _, x := range xs {
		if x == target {
			return true
		}
	}
	return false
}

func (m *Manager) scanOrphanTmuxWindows(ctx context.Context, cfg *config.Config, callerPane, nameFilter string) (map[string][]Leftover, []string, []string) {
	if ctx == nil {
		ctx = context.Background()
	}
	prot := m.buildRegisteredProtectionSet(cfg)
	out := map[string][]Leftover{}
	var warnings []string
	var localScanErrs []string

	// 1. Scan local tmux session (e.g. "curia"), strictly protecting secretary (%0) and registered workers.
	sock := firstNonEmpty(m.Tmux.Socket, cfg.TmuxSocket)
	sess := firstNonEmpty(m.Tmux.Session, cfg.TmuxSession)
	if sess != "" {
		details, err := m.Tmux.ListSessionWindowDetails(sock, sess)
		if err != nil {
			localScanErrs = append(localScanErrs, fmt.Sprintf("could not inspect local tmux session %q: %v", sess, err))
		} else {
			for _, wd := range details {
				if callerPane != "" && sliceContains(wd.PaneIDs, callerPane) {
					continue
				}
				if prot.isLocalWindowProtected(wd) {
					continue
				}
				wKey := orphanWorkerKeyFromLocalWindowName(wd.Name)
				if nameFilter != "" && wKey != nameFilter && wd.Name != nameFilter {
					continue
				}
				sure := true
				// Curia worker windows always disable automatic-rename (via NewWindow/RenameWindow).
				// Any live window still using automatic-rename without Curia markers (e.g. a user
				// opening a window with Ctrl-b c and running vim/htop/ssh/tail) must be treated as
				// unsure so `curia leftovers --kill` never kills user windows.
				if wd.AutoRenameOn && !wd.HasSidebar && !wd.AllDead &&
					!hasRemoteViewStartCmd(wd.StartCommands) && !m.hasKnownWorkerDir(wKey) {
					sure = false
				}
				why := cfg.Tr(
					fmt.Sprintf("本机 %s 会话中的孤儿窗口，已不在 registry.json", sess),
					fmt.Sprintf("orphan window in local %s session, not in registry.json", sess),
				)
				if wd.AllDead {
					why = cfg.Tr(
						fmt.Sprintf("本机 %s 会话中的已退出孤儿窗口，已不在 registry.json", sess),
						fmt.Sprintf("dead orphan window in local %s session, not in registry.json", sess),
					)
				}
				cnt := len(wd.PaneIDs)
				if cnt <= 0 {
					cnt = 1
				}
				out[wKey] = append(out[wKey], Leftover{
					Kind:        "tmux",
					ID:          wd.ID,
					TmuxSocket:  sock,
					TmuxSession: sess,
					WindowName:  wd.Name,
					What:        wd.Name,
					Why:         why,
					Sure:        sure,
					Count:       cnt,
				})
			}
		}
	}

	// 2. Scan remote hosts' curia-remote tmux sessions (skip if filtering a registered local worker).
	if nameFilter == "" || !prot.localRegisteredNames[nameFilter] {
		hosts := collectRemoteHostConfigs(prot.reg, cfg)
		if len(hosts) > 0 {
			type hostScanRes struct {
				hostLabel string
				hc        RemoteHostConfig
				wins      []RemoteTmuxWindow
				err       error
			}
			results := make([]hostScanRes, len(hosts))
			sem := make(chan struct{}, 4)
			var wg sync.WaitGroup
			for i, hc := range hosts {
				i, hc := i, hc
				wg.Add(1)
				go func() {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					hCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
					wins, err := m.remoteListTmuxWindows(hCtx, hc)
					cancel()
					label := hc.Alias
					if label == "" {
						label = hc.Target
					}
					results[i] = hostScanRes{
						hostLabel: label,
						hc:        hc,
						wins:      wins,
						err:       err,
					}
				}()
			}
			wg.Wait()

			for _, r := range results {
				if r.err != nil {
					warnings = append(warnings, fmt.Sprintf("warning: could not scan remote host [%s] (%s): %v", r.hostLabel, r.hc.Target, r.err))
					continue
				}
				for _, rw := range r.wins {
					if prot.isRemoteWindowProtected(r.hc, rw) {
						continue
					}
					wKey := ""
					if ValidWorkerName(rw.Name) {
						wKey = rw.Name
					}
					if nameFilter != "" && wKey != nameFilter && rw.Name != nameFilter {
						continue
					}
					why := cfg.Tr(
						fmt.Sprintf("远端 %s 会话中的孤儿窗口，已不在 registry.json", r.hc.TmuxSession),
						fmt.Sprintf("orphan window in remote %s session, not in registry.json", r.hc.TmuxSession),
					)
					if rw.Dead {
						why = cfg.Tr(
							fmt.Sprintf("远端 %s 会话中的已退出孤儿窗口，已不在 registry.json", r.hc.TmuxSession),
							fmt.Sprintf("dead orphan window in remote %s session, not in registry.json", r.hc.TmuxSession),
						)
					}
					out[wKey] = append(out[wKey], Leftover{
						Kind:        "remote_tmux",
						ID:          rw.ID,
						Host:        r.hostLabel,
						TmuxSession: r.hc.TmuxSession,
						WindowName:  rw.Name,
						What:        fmt.Sprintf("%s [%s]", rw.Name, r.hostLabel),
						Why:         why,
						Sure:        true,
						Count:       1,
					})
				}
			}
		}
	}

	return out, warnings, localScanErrs
}

func mergeOrphanTmuxGroups(existing []LeftoversGroup, orphanMap map[string][]Leftover) []LeftoversGroup {
	if len(orphanMap) == 0 {
		return existing
	}
	byWorker := map[string][]Leftover{}
	for _, g := range existing {
		byWorker[g.Worker] = append(byWorker[g.Worker], g.Items...)
	}
	for wKey, items := range orphanMap {
		byWorker[wKey] = append(byWorker[wKey], items...)
	}
	keys := make([]string, 0, len(byWorker))
	for k := range byWorker {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	merged := make([]LeftoversGroup, 0, len(keys))
	for _, k := range keys {
		merged = append(merged, LeftoversGroup{Worker: k, Items: byWorker[k]})
	}
	return merged
}

func (m *Manager) killOrphanTmuxLeftovers(ctx context.Context, items []Leftover, cfg *config.Config) (stopped []string, errs []string) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Fresh re-read of registry.json & spawning.json right before killing to eliminate TOCTOU races.
	prot := m.buildRegisteredProtectionSet(cfg)

	for _, it := range items {
		if !it.Sure {
			continue
		}
		switch it.Kind {
		case "tmux":
			sock := firstNonEmpty(it.TmuxSocket, m.Tmux.Socket, cfg.TmuxSocket)
			sess := firstNonEmpty(it.TmuxSession, m.Tmux.Session, cfg.TmuxSession)
			if m.Tmux.IsSecretaryWindow(sock, it.ID) {
				continue
			}
			if prot.isLocalWindowProtected(SessionWindowDetail{ID: it.ID, Name: it.WindowName}) {
				continue
			}
			err := m.Tmux.KillWindow(sock, sess, it.ID)
			if err != nil && !isLocalTmuxTargetGone(sock, err) {
				errs = append(errs, fmt.Sprintf("failed to kill local orphan tmux window %s (%s): %v", it.ID, it.WindowName, err))
				continue
			}
			stopped = append(stopped, fmt.Sprintf("tmux %s (%s)", it.ID, it.WindowName))

		case "remote_tmux":
			if strings.EqualFold(strings.TrimSpace(it.WindowName), "secretary") {
				continue
			}
			hc, err := ResolveRemoteHost(it.Host, cfg)
			if err != nil {
				errs = append(errs, fmt.Sprintf("failed to resolve remote host %q for orphan window %s: %v", it.Host, it.ID, err))
				continue
			}
			if strings.TrimSpace(it.TmuxSession) != "" {
				hc.TmuxSession = strings.TrimSpace(it.TmuxSession)
			}
			if prot.isRemoteWindowProtected(hc, RemoteTmuxWindow{ID: it.ID, Name: it.WindowName}) {
				continue
			}
			killCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			kerr := m.remoteKillTmuxWindowByHost(killCtx, hc, it.ID)
			cancel()
			if kerr != nil {
				errs = append(errs, fmt.Sprintf("failed to kill remote orphan tmux window %s (%s) on [%s]: %v", it.ID, it.WindowName, it.Host, kerr))
				continue
			}
			stopped = append(stopped, fmt.Sprintf("remote-tmux [%s] %s (%s)", it.Host, it.ID, it.WindowName))
		}
	}
	return stopped, errs
}
