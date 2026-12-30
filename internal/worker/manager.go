package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/history"
	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/usage"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
)

const (
	StartingMarker = "starting"
	AfterReport    = "after-report"
	MaxReadBytes   = 4 << 20 // 4 MiB safety cap for local state/brief reads
	MaxBriefBytes  = 1 << 20 // 1 MiB safety cap for wake --brief reads
)

var (
	// ValidWorkerNameRE matches Curia worker names: lowercase letters, digits, dashes,
	// starting with a letter or digit, up to 32 characters.
	ValidWorkerNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

	reportKeyRe   = regexp.MustCompile(`^([A-Z_]+):\s?(.*)$`)
	typeWordRe    = regexp.MustCompile(`^[A-Za-z_]+`)
	modelCmdRe    = regexp.MustCompile(`^/model\b`)
	terminalTypes = map[string]bool{
		"DONE":          true,
		"FAILED":        true,
		"BLOCKED":       true,
		"NEED_DECISION": true,
	}
	labelStatuses = map[string]bool{
		"WAITING_PERMISSION": true,
		"API_ERROR":          true,
		"WAITING":            true,
		"SHELVED":            true,
	}
)

// Domain errors mapped cleanly to HTTP status codes in daemon handlers and exit codes in CLI.
var (
	ErrInvalidInput = errors.New("invalid request")
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
	ErrPrecondition = errors.New("precondition failed")
	ErrBudgetFrozen = errors.New("budget frozen")
	ErrForbidden    = errors.New("forbidden")
)

// Error wraps a domain sentinel error with a human-readable message.
type Error struct {
	Kind error
	Msg  string
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Kind }

func wrapErr(kind error, format string, args ...any) error {
	return &Error{Kind: kind, Msg: fmt.Sprintf(format, args...)}
}

// ValidWorkerName reports whether name is a valid Curia worker identifier.
func ValidWorkerName(name string) bool {
	return ValidWorkerNameRE.MatchString(name)
}

// LogEntry represents one `=== <timestamp> <direction>` section in reports/<name>.log.
type LogEntry struct {
	Header    string
	Direction string
	Body      string
}

// RemoteTmuxWindow describes one tmux window reported on a remote host.
type RemoteTmuxWindow struct {
	ID   string
	Name string
	Dead bool
}

// Options configures a worker lifecycle Manager.
type Options struct {
	Home                string
	CuriaBin            string
	Registry            *registry.Store
	Agents              *agents.Registry
	History             *history.Store
	Runtime             *agents.RuntimeContext
	TmuxBridge          *tmuxcc.Client
	TmuxSocket          string
	TmuxSession         string
	TmuxTmpDir          string
	PTYHost             *ptyhost.Host
	UMB                 *umb.Store
	Now                 func() time.Time
	Sleep               func(time.Duration)
	SSHConfig           string // optional override path to ssh_config for tests
	StartDaemonFn       func(ctx context.Context) error
	VerifyRemoteSockFn  func(ctx context.Context, client any, sockPath string) error
	RemoteKillWindowFn  func(ctx context.Context, hc RemoteHostConfig, windowID string) error
	RemoteListWindowsFn func(ctx context.Context, hc RemoteHostConfig) ([]RemoteTmuxWindow, error)
	RemoteCleanupFn     func(ctx context.Context, hc RemoteHostConfig, workerName string) error
}

// Manager orchestrates the complete Pure-Go worker lifecycle across local tmux,
// embedded PTYHost, and remote SSH hosts using only the 4 built-in engines
// (claude, codex, agy, cursor) plus external plugin agents.
type Manager struct {
	Home                string
	CuriaBin            string
	Registry            *registry.Store
	Agents              *agents.Registry
	History             *history.Store
	Runtime             *agents.RuntimeContext
	Tmux                *TmuxRunner
	PTYHost             *ptyhost.Host
	Now                 func() time.Time
	Sleep               func(time.Duration)
	SSHConfig           string
	StartDaemonFn       func(ctx context.Context) error
	VerifyRemoteSockFn  func(ctx context.Context, client any, sockPath string) error
	RemoteKillWindowFn  func(ctx context.Context, hc RemoteHostConfig, windowID string) error
	RemoteListWindowsFn func(ctx context.Context, hc RemoteHostConfig) ([]RemoteTmuxWindow, error)
	RemoteCleanupFn     func(ctx context.Context, hc RemoteHostConfig, workerName string) error

	umbMu      sync.Mutex
	umbStore   *umb.Store
	umbOwned   bool
	tmuxBridge *tmuxcc.Client
}

// NewManager creates a worker lifecycle Manager with sensible defaults.
func NewManager(opts Options) *Manager {
	home := strings.TrimSpace(opts.Home)
	if home == "" {
		home = config.DefaultHome()
	}
	curiaBin, err := util.ResolveCuriaBin(opts.CuriaBin, false)
	if err != nil || curiaBin == "" {
		curiaBin = "curia"
	}
	reg := opts.Registry
	if reg == nil {
		reg = registry.New(home)
	}
	agReg := opts.Agents
	if agReg == nil {
		agReg = agents.NewRegistry()
		// Discover external plugin agents (non-fatal if none exist).
		_, _ = agReg.DiscoverPlugins(home)
	}
	cfg := config.Load(home)
	hist := opts.History
	if hist == nil {
		hist = history.NewStore(home, cfg)
	}
	rt := opts.Runtime
	if rt == nil {
		rt = agents.DefaultRuntimeContext()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = time.Sleep
	}
	sock := opts.TmuxSocket
	if sock == "" {
		sock = cfg.TmuxSocket
	}
	sess := opts.TmuxSession
	if sess == "" {
		sess = cfg.TmuxSession
	}
	tmuxTmp := opts.TmuxTmpDir
	if tmuxTmp == "" {
		tmuxTmp = os.Getenv("TMUX_TMPDIR")
	}

	m := &Manager{
		Home:       home,
		CuriaBin:   curiaBin,
		Registry:   reg,
		Agents:     agReg,
		History:    hist,
		Runtime:    rt,
		PTYHost:    opts.PTYHost,
		Now:                 nowFn,
		Sleep:               sleepFn,
		SSHConfig:           opts.SSHConfig,
		StartDaemonFn:       opts.StartDaemonFn,
		VerifyRemoteSockFn:  opts.VerifyRemoteSockFn,
		RemoteKillWindowFn:  opts.RemoteKillWindowFn,
		RemoteListWindowsFn: opts.RemoteListWindowsFn,
		RemoteCleanupFn:     opts.RemoteCleanupFn,
		umbStore:            opts.UMB,
		tmuxBridge:          opts.TmuxBridge,
	}
	m.Tmux = &TmuxRunner{
		Socket:  sock,
		Session: sess,
		TmpDir:  tmuxTmp,
		Bridge:  opts.TmuxBridge,
		Sleep:   sleepFn,
	}
	return m
}

// Shutdown releases any lazily opened resources (e.g. UMB SQLite handle).
func (m *Manager) Shutdown() error {
	m.umbMu.Lock()
	defer m.umbMu.Unlock()
	if m.umbStore != nil && m.umbOwned {
		err := m.umbStore.Close()
		m.umbStore = nil
		m.umbOwned = false
		return err
	}
	return nil
}

func (m *Manager) cfg() *config.Config {
	return config.Load(m.Home)
}

func (m *Manager) nowISO() string {
	return m.Now().Format(time.RFC3339)
}

func (m *Manager) umb() (*umb.Store, error) {
	m.umbMu.Lock()
	defer m.umbMu.Unlock()
	if m.umbStore != nil {
		return m.umbStore, nil
	}
	st, err := umb.Open(m.Home)
	if err != nil {
		return nil, err
	}
	m.umbStore = st
	m.umbOwned = true
	return st, nil
}

func (m *Manager) runtimeCtxFor(cfg *config.Config) *agents.RuntimeContext {
	rt := *m.Runtime
	if rt.ActiveWorkers == nil {
		rt.ActiveWorkers = func(agentID, exclude string) []string {
			reg, err := m.Registry.Read()
			if err != nil {
				return nil
			}
			var busy []string
			for n, w := range reg.Workers {
				if n == exclude {
					continue
				}
				if w.String("status") == "SHELVED" || w.String("host") != "" {
					continue
				}
				a := strings.ToLower(strings.TrimSpace(w.String("agent")))
				if a == "" {
					a = "claude"
				}
				if a != strings.ToLower(agentID) {
					continue
				}
				if m.workerAlive(w, cfg) {
					busy = append(busy, n)
				}
			}
			return busy
		}
	}
	return &rt
}

// ---------- Safe Root-Confined File IO & Locking ----------

func (m *Manager) readHomeFile(relPath string) ([]byte, error) {
	root, err := os.OpenRoot(m.Home)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", relPath)
	}
	return io.ReadAll(io.LimitReader(f, MaxReadBytes))
}

// readHomeFileFollowWorker reads a file inside Home where `workers/<name>` itself may be
// a symlink created by `curia rename` (pointing to another directory inside `workers/`),
// while still enforcing os.OpenRoot confinement within m.Home and O_NOFOLLOW on the leaf file.
func (m *Manager) readWorkerFile(name, fileName string) ([]byte, error) {
	if !ValidWorkerName(name) {
		return nil, wrapErr(ErrInvalidInput, "invalid worker name %q", name)
	}
	if strings.ContainsAny(fileName, `/\`) || fileName == "" || fileName == "." || fileName == ".." {
		return nil, wrapErr(ErrInvalidInput, "invalid worker file %q", fileName)
	}
	wDir := m.workerDir(name)
	realDir, err := filepath.EvalSymlinks(wDir)
	if err != nil {
		return nil, err
	}
	workersBase := filepath.Join(m.Home, "workers")
	realBase, err := filepath.EvalSymlinks(workersBase)
	if err != nil {
		realBase = workersBase
	}
	if realDir != realBase && !strings.HasPrefix(realDir, realBase+string(os.PathSeparator)) {
		return nil, wrapErr(ErrInvalidInput, "worker dir %q escapes workers root", name)
	}
	root, err := os.OpenRoot(realDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(fileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", fileName)
	}
	return io.ReadAll(io.LimitReader(f, MaxReadBytes))
}

func (m *Manager) writeWorkerFile(name, fileName string, data []byte, perm os.FileMode) error {
	if !ValidWorkerName(name) {
		return wrapErr(ErrInvalidInput, "invalid worker name %q", name)
	}
	if strings.ContainsAny(fileName, `/\`) || fileName == "" || fileName == "." || fileName == ".." {
		return wrapErr(ErrInvalidInput, "invalid worker file %q", fileName)
	}
	wDir := m.workerDir(name)
	if err := os.MkdirAll(wDir, 0o755); err != nil {
		return err
	}
	realDir, err := filepath.EvalSymlinks(wDir)
	if err != nil {
		return err
	}
	workersBase := filepath.Join(m.Home, "workers")
	realBase, err := filepath.EvalSymlinks(workersBase)
	if err != nil {
		realBase = workersBase
	}
	if realDir != realBase && !strings.HasPrefix(realDir, realBase+string(os.PathSeparator)) {
		return wrapErr(ErrInvalidInput, "worker dir %q escapes workers root", name)
	}
	return util.AtomicWriteFile(filepath.Join(realDir, fileName), data, perm, 0o755)
}

func (m *Manager) removeWorkerFile(name, fileName string) {
	if !ValidWorkerName(name) || strings.ContainsAny(fileName, `/\`) {
		return
	}
	_ = os.Remove(filepath.Join(m.workerDir(name), fileName))
}

func (m *Manager) workerFileExists(name, fileName string) bool {
	if !ValidWorkerName(name) || strings.ContainsAny(fileName, `/\`) {
		return false
	}
	fi, err := os.Stat(filepath.Join(m.workerDir(name), fileName))
	return err == nil && !fi.IsDir()
}

func (m *Manager) workerDir(name string) string {
	return filepath.Join(m.Home, "workers", name)
}

func (m *Manager) logPath(name string) string {
	return filepath.Join(m.Home, "reports", name+".log")
}

// withSpawnLock acquires a per-worker exclusive flock on workers/<name>/.spawn.lock.
func (m *Manager) withSpawnLock(name string, fn func() error) error {
	if !ValidWorkerName(name) {
		return wrapErr(ErrInvalidInput, "bad worker name %q: use lowercase letters, digits, dashes", name)
	}
	dir := m.workerDir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lockPath := filepath.Join(dir, ".spawn.lock")
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("open spawn lock: %w", err)
	}
	defer syscall.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		return fmt.Errorf("flock spawn lock: %w", err)
	}
	defer func() { _ = unix.Flock(fd, unix.LOCK_UN) }()
	return fn()
}

// ---------- Alias Resolution & Rename Settling ----------

// RenamedAliases returns the active `{oldName: currentName}` map stored in registry.json["renamed"].
func (m *Manager) RenamedAliases() map[string]string {
	reg, err := m.Registry.Read()
	if err != nil || reg == nil {
		return map[string]string{}
	}
	out := map[string]string{}
	if raw, ok := reg.Extra["renamed"].(map[string]any); ok {
		for k, v := range raw {
			if s, ok := v.(string); ok && s != "" {
				out[k] = s
			}
		}
	}
	return out
}

// ResolveName resolves a possibly-renamed worker name via both registry.json["renamed"]
// and aliases.json, with cycle protection.
func (m *Manager) ResolveName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	aliases := m.RenamedAliases()
	seen := map[string]bool{name: true}
	cur := name
	for {
		if next, ok := aliases[cur]; ok && next != "" && !seen[next] {
			seen[next] = true
			cur = next
			continue
		}
		resolved := m.Registry.Resolve(cur)
		if resolved != "" && resolved != cur && !seen[resolved] {
			seen[resolved] = true
			cur = resolved
			continue
		}
		return cur
	}
}

func formerNames(w registry.Worker) []string {
	if w == nil {
		return nil
	}
	raw, ok := w["renamed_from"].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			if n, ok := m["name"].(string); ok && n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// SettleRename removes stale rename aliases for name and moves a symlinked workers/<name>
// to its canonical directory once no process started under the old name is running.
func (m *Manager) SettleRename(name string) {
	aliases := m.RenamedAliases()
	hasAlias := false
	for _, target := range aliases {
		if target == name {
			hasAlias = true
			break
		}
	}
	if !hasAlias {
		return
	}
	base := filepath.Join(m.Home, "workers")
	_ = m.Registry.Update(func(reg *registry.Registry) error {
		if raw, ok := reg.Extra["renamed"].(map[string]any); ok {
			for old, target := range raw {
				if s, ok := target.(string); ok && s == name {
					delete(raw, old)
				}
			}
			if len(raw) == 0 {
				delete(reg.Extra, "renamed")
			}
		}
		link := filepath.Join(base, name)
		if fi, err := os.Lstat(link); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if realPath, err := filepath.EvalSymlinks(link); err == nil {
				realBase, _ := filepath.EvalSymlinks(base)
				_ = os.Remove(link)
				if st, err := os.Stat(realPath); err == nil && st.IsDir() && filepath.Dir(realPath) == realBase {
					_ = os.Rename(realPath, link)
				}
			}
		}
		return nil
	})
	m.syncAliasesFile()
}

func (m *Manager) syncAliasesFile() {
	aliases := m.RenamedAliases()
	aliasPath := filepath.Join(m.Home, "aliases.json")
	if len(aliases) == 0 {
		_ = os.Remove(aliasPath)
		return
	}
	if b, err := json.MarshalIndent(aliases, "", "  "); err == nil {
		_ = util.AtomicWriteFile(aliasPath, append(b, '\n'), 0o644, 0o755)
	}
}

// ---------- Logging & Reports ----------

// AppendLog appends one timestamped entry to reports/<name>.log.
func (m *Manager) AppendLog(name, direction, text string) error {
	if !ValidWorkerName(name) {
		return wrapErr(ErrInvalidInput, "invalid worker name %q", name)
	}
	dir := filepath.Join(m.Home, "reports")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "=== %s %s\n%s\n", m.nowISO(), direction, strings.TrimRight(text, " \t\r\n"))
	return err
}

// ReadLog reads and parses all entries from reports/<name>.log.
func (m *Manager) ReadLog(name string) []LogEntry {
	if !ValidWorkerName(name) {
		return nil
	}
	b, err := m.readHomeFile(filepath.Join("reports", name+".log"))
	if err != nil {
		return nil
	}
	type rawEntry struct {
		h string
		b []string
	}
	var entries []rawEntry
	for _, line := range util.SplitLines(string(b)) {
		if strings.HasPrefix(line, "=== ") {
			entries = append(entries, rawEntry{h: line[4:]})
		} else if len(entries) > 0 {
			entries[len(entries)-1].b = append(entries[len(entries)-1].b, line)
		}
	}
	out := make([]LogEntry, len(entries))
	for i, e := range entries {
		dir := ""
		if idx := strings.IndexByte(e.h, ' '); idx >= 0 {
			dir = strings.TrimSpace(e.h[idx+1:])
		}
		out[i] = LogEntry{
			Header:    e.h,
			Direction: dir,
			Body:      strings.Join(e.b, "\n"),
		}
	}
	return out
}

// ParseReport parses `KEY: value` blocks from a report body.
func ParseReport(text string) map[string]string {
	fields := map[string]string{}
	curKey := ""
	for _, line := range util.SplitLines(text) {
		if m := reportKeyRe.FindStringSubmatch(line); len(m) == 3 {
			curKey = m[1]
			fields[curKey] = m[2]
		} else if curKey != "" {
			fields[curKey] += "\n" + line
		}
	}
	for k, v := range fields {
		fields[k] = strings.TrimSpace(v)
	}
	return fields
}

// ReportType extracts the leading uppercase TYPE token or UNTYPED.
func ReportType(r map[string]string) string {
	if m := typeWordRe.FindString(strings.TrimSpace(r["TYPE"])); m != "" {
		return strings.ToUpper(m)
	}
	return "UNTYPED"
}

func (m *Manager) unfinishedProgress(name string) string {
	entries := m.ReadLog(name)
	for i := len(entries) - 1; i >= 0; i-- {
		if strings.HasSuffix(entries[i].Header, "worker→secretary") {
			typ := ReportType(ParseReport(entries[i].Body))
			if typ == "PROGRESS" || typ == "WAITING" {
				return entries[i].Body
			}
			return ""
		}
	}
	return ""
}

// ---------- Budget Guard ----------

func (m *Manager) checkBudgetFrozen(what string) error {
	bw := usage.LoadBudget(m.Home)
	if bw == nil {
		return nil
	}
	now := m.Now()
	if bw.Frozen {
		cfg := m.cfg()
		return wrapErr(ErrBudgetFrozen, "%s", cfg.Tr(
			fmt.Sprintf("%s：预算已冻结，不派新活。要继续：curia budget --add <美元> 或 --until <时间>，由用户决定。", what),
			fmt.Sprintf("%s: the budget is frozen; no new work. To go on: curia budget --add <USD> or --until <time>, the user's call.", what),
		))
	}
	startT, errS := time.Parse(time.RFC3339, bw.Start)
	untilT, errU := time.Parse(time.RFC3339, bw.Until)
	if errS == nil && now.Before(startT) {
		return nil
	}
	if errU == nil && !now.Before(untilT) {
		cfg := m.cfg()
		return wrapErr(ErrBudgetFrozen, "%s", cfg.Tr(
			fmt.Sprintf("%s：预算窗口已结束，不派新活。要继续：curia budget --until <时间>。", what),
			fmt.Sprintf("%s: the budget window ended; no new work. To go on: curia budget --until <time>.", what),
		))
	}
	if bw.USD != nil && *bw.USD > 0 {
		dec := usage.CheckBudget(m.Home, "", 0, 0, now)
		if dec.State == "exceeded" {
			return wrapErr(ErrBudgetFrozen, "%s: %s", what, dec.Reason)
		}
	}
	return nil
}

// ---------- Alerts & Secretary Liveness ----------

func (m *Manager) secretaryAlive() bool {
	if b, err := m.readHomeFile("secretary-agy.json"); err == nil {
		var rec map[string]any
		if json.Unmarshal(b, &rec) == nil {
			for _, k := range []string{"pid", "run_pid"} {
				if f, ok := rec[k].(float64); ok && util.PIDAlive(int(f)) {
					return true
				}
			}
		}
	}
	for _, fname := range []string{"watch.pid", "run.pid"} {
		if b, err := m.readHomeFile(fname); err == nil {
			var pid int
			if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &pid); err == nil && util.PIDAlive(pid) {
				return true
			}
		}
	}
	return false
}

func (m *Manager) raiseAlert(text, source, subtype string) {
	cfg := m.cfg()
	if cfg.SecretaryAgent == "agy" {
		if st, err := m.umb(); err == nil {
			_, _, _ = st.Publish(text, umb.PublishOptions{
				Source:          source,
				Target:          "secretary",
				Kind:            umb.AlertKind(text),
				Subtype:         subtype,
				Ring:            true,
				WriteLegacyFile: true,
				Zh:              cfg.IsZh(),
			})
			return
		}
	}
	dir := filepath.Join(m.Home, "alerts")
	_ = os.MkdirAll(dir, 0o755)
	fname := fmt.Sprintf("%d.txt", m.Now().UnixNano())
	_ = util.AtomicWriteFile(filepath.Join(dir, fname), []byte(text+"\n"), 0o644, 0o755)
}

func (m *Manager) receipt(line string) {
	if !m.secretaryAlive() {
		return
	}
	cfg := m.cfg()
	m.raiseAlert(cfg.Tr(
		fmt.Sprintf("[委托回执] %s", line),
		fmt.Sprintf("[delegation receipt] %s", line),
	), "system", "delegation_receipt")
}

// ---------- Worker Status / Liveness Helpers ----------

func settledStatus(status string) string {
	if status == "" || labelStatuses[status] {
		return "PROGRESS"
	}
	return status
}

func isExternalAgent(a agents.Agent) bool {
	return a != nil && a.Spec().External
}

func (m *Manager) agentForWorker(w registry.Worker) (agents.Agent, error) {
	return m.Agents.ResolveForWorker(map[string]any(w))
}

func (m *Manager) workerAlive(w registry.Worker, cfg *config.Config) bool {
	if w == nil || w.String("status") == "SHELVED" {
		return false
	}
	name := w.String("name")
	if m.PTYHost != nil && name != "" {
		if sess := m.PTYHost.GetSession(name); sess != nil && sess.IsAlive() {
			return true
		}
	}
	win := strings.TrimSpace(w.String("window"))
	if win == "" {
		return false
	}
	if host := strings.TrimSpace(w.String("host")); host != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return m.remoteWindowAlive(ctx, w, cfg)
	}
	sock := w.String("tmux_socket")
	if sock == "" && cfg != nil {
		sock = cfg.TmuxSocket
	}
	sess := w.String("tmux_session")
	if sess == "" && cfg != nil {
		sess = cfg.TmuxSession
	}
	alive := m.Tmux.AliveWindows(sock, sess)
	return alive[win]
}

func (m *Manager) workerBusy(name string, w registry.Worker, cfg *config.Config) bool {
	ag, err := m.agentForWorker(w)
	if err != nil {
		return false
	}
	if ag.Spec().External {
		if !m.workerFileExists(name, "busy") {
			return false
		}
		return m.workerAlive(w, cfg)
	}
	if holder := m.liveHolder(w.String("session")); holder != nil {
		st, _ := m.sessionStatus(holder)
		return st == "busy" || st == "waiting" || st == "background"
	}
	return false
}

func putAside(path string) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(path)
			return
		}
		ext := filepath.Ext(path)
		base := strings.TrimSuffix(filepath.Base(path), ext)
		dst := filepath.Join(filepath.Dir(path), fmt.Sprintf("%s.%d%s", base, time.Now().Unix(), ext))
		_ = os.Rename(path, dst)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func isUserDecision(text string) bool {
	s := strings.TrimLeft(text, " \t\r\n")
	return strings.HasPrefix(s, "用户决策") || strings.HasPrefix(s, "User decision")
}

func isClaudeModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" || m == "default" || m == "best" || m == "opusplan" {
		return true
	}
	for _, pref := range []string{"claude", "opus", "sonnet", "haiku", "fable", "mythos"} {
		if strings.HasPrefix(m, pref) {
			return true
		}
	}
	return false
}

func isJSONSafeInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	}
	return 0
}

func formatTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	cols := len(rows[0])
	widths := make([]int, cols)
	for _, r := range rows {
		for i := 0; i < cols && i < len(r); i++ {
			if w := util.DispWidth(r[i]); w > widths[i] {
				widths[i] = w
			}
		}
	}
	var sb bytes.Buffer
	for _, r := range rows {
		var line strings.Builder
		for i := 0; i < cols && i < len(r); i++ {
			if i > 0 {
				line.WriteString("  ")
			}
			cell := r[i]
			line.WriteString(cell)
			if i < cols-1 {
				pad := widths[i] - util.DispWidth(cell)
				if pad > 0 {
					line.WriteString(strings.Repeat(" ", pad))
				}
			}
		}
		sb.WriteString(strings.TrimRight(line.String(), " "))
		sb.WriteByte('\n')
	}
	return sb.String()
}
