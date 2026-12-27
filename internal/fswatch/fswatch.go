package fswatch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Category identifies a logical domain of watched Curia files.
type Category string

const (
	CategoryRegistry   Category = "registry"
	CategoryQueue      Category = "queue"
	CategoryNotices    Category = "notices"
	CategoryReminders  Category = "reminders"
	CategoryTranscript Category = "transcript"
	CategoryAgyWAL     Category = "agy_wal"
	CategoryEvents     Category = "events"
	CategorySecretary  Category = "secretary"
	CategoryQuota      Category = "quota"
	CategoryOther      Category = "other"
)

// BatchEvent is a debounced, coalesced batch of filesystem changes.
type BatchEvent struct {
	Categories map[Category]bool
	Paths      []string
	At         time.Time
}

// Has reports whether the batch includes category c.
func (b BatchEvent) Has(c Category) bool {
	return b.Categories[c]
}

type dirRule struct {
	dir      string
	match    func(base string) (Category, bool)
	category Category
}

type subscriber struct {
	id uint64
	fn func(BatchEvent)
}

// Watcher wraps fsnotify (Linux inotify / macOS kqueue) with debounce coalescing,
// maxWait anti-starvation flushing, automatic directory delete/recreate recovery,
// and zero-CPU idle sleep (no periodic polling timers when no events arrive).
type Watcher struct {
	debounce time.Duration
	maxWait  time.Duration

	fsw *fsnotify.Watcher

	mu            sync.Mutex
	closed        bool
	desiredDirs   map[string]bool // target dirs we want watched (may be recreated or created lazily)
	watchedDirs   map[string]bool // target dirs currently registered with fsw
	parentWatches map[string]bool // parent dirs watched to detect creation/recreation of desiredDirs
	fileRules     map[string]Category
	dirRules      map[string][]dirRule
	nextSubID     uint64
	subs          []subscriber

	closeCh chan struct{}
	wg      sync.WaitGroup
}

// Options configures a Watcher.
type Options struct {
	// Debounce controls coalescing of bursts of fsnotify events. Default 50ms.
	Debounce time.Duration
	// MaxWait bounds total coalescing delay under continuous write storms so flush()
	// is never starved. Default max(5*Debounce, 250ms).
	MaxWait time.Duration
}

// New creates and starts a new event-driven filesystem watcher.
func New(opts Options) (*Watcher, error) {
	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = 50 * time.Millisecond
	}
	maxWait := opts.MaxWait
	if maxWait <= 0 {
		maxWait = 5 * debounce
		if maxWait < 250*time.Millisecond {
			maxWait = 250 * time.Millisecond
		}
	}
	if maxWait < debounce {
		maxWait = debounce
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &Watcher{
		debounce:      debounce,
		maxWait:       maxWait,
		fsw:           fsw,
		desiredDirs:   map[string]bool{},
		watchedDirs:   map[string]bool{},
		parentWatches: map[string]bool{},
		fileRules:     map[string]Category{},
		dirRules:      map[string][]dirRule{},
		closeCh:       make(chan struct{}),
	}
	w.wg.Add(1)
	go w.loop()
	return w, nil
}

// WatchCuriaHome watches the core Curia state files inside home:
// registry.json, queue.md, notices.md, reminders.json, plus events/ (even if created lazily).
// Because Curia writes atomically via temp file + rename, watching the parent
// directory ensures every rename/create/write is reliably delivered.
func (w *Watcher) WatchCuriaHome(home string) error {
	absHome, err := filepath.Abs(home)
	if err != nil {
		absHome = home
	}
	if err := os.MkdirAll(absHome, 0o755); err != nil {
		return err
	}
	if err := w.AddFile(filepath.Join(absHome, "registry.json"), CategoryRegistry); err != nil {
		return err
	}
	if err := w.AddFile(filepath.Join(absHome, "queue.md"), CategoryQueue); err != nil {
		return err
	}
	if err := w.AddFile(filepath.Join(absHome, "notices.md"), CategoryNotices); err != nil {
		return err
	}
	if err := w.AddFile(filepath.Join(absHome, "reminders.json"), CategoryReminders); err != nil {
		return err
	}
	_ = w.AddFile(filepath.Join(absHome, "agy-quota.json"), CategoryQuota)
	for _, fname := range []string{
		"agy-secretary-state.json",
		"secretary-agy.json",
		"secretary.session",
		"watch.pid",
		"run.pid",
		"events-watch.lock",
		"watch.lock",
	} {
		_ = w.AddFile(filepath.Join(absHome, fname), CategorySecretary)
	}
	// Register events/ lazily so if it doesn't exist yet (or is deleted & recreated),
	// creating it later automatically attaches an inotify/kqueue watch.
	evDir := filepath.Join(absHome, "events")
	_ = w.AddDirLazy(evDir, func(base string) (Category, bool) {
		if strings.HasSuffix(base, ".json") && !strings.HasPrefix(base, ".") {
			return CategoryEvents, true
		}
		return "", false
	})
	return nil
}

func absClean(p string) string {
	c := filepath.Clean(p)
	if abs, err := filepath.Abs(c); err == nil {
		return abs
	}
	return c
}

// ensureDirWatchLocked registers dir as a desired watch, watches its parent directory so
// delete/recreate or delayed creation is detected, and (re-)adds dir to fsw if it exists.
func (w *Watcher) ensureDirWatchLocked(absDir string, requireExist bool) error {
	w.desiredDirs[absDir] = true

	// Watch parent directory (best-effort) so Remove+MkdirAll or delayed creation triggers re-attach.
	parent := filepath.Dir(absDir)
	if parent != "" && parent != absDir {
		if fi, err := os.Stat(parent); err == nil && fi.IsDir() {
			if err := w.fsw.Add(parent); err == nil {
				w.parentWatches[parent] = true
			}
		}
	}

	fi, statErr := os.Stat(absDir)
	if statErr != nil || !fi.IsDir() {
		delete(w.watchedDirs, absDir)
		if requireExist {
			if statErr != nil {
				return statErr
			}
			return os.ErrNotExist
		}
		return nil
	}
	// Always call fsw.Add(absDir) so re-invoking AddDir/AddFile heals any invalidated OS watch.
	if err := w.fsw.Add(absDir); err != nil {
		delete(w.watchedDirs, absDir)
		if requireExist {
			return err
		}
		return nil
	}
	w.watchedDirs[absDir] = true
	return nil
}

// AddFile registers an exact file path (by watching its parent directory so atomic
// renames and initial creations are captured without missing inodes).
func (w *Watcher) AddFile(path string, cat Category) error {
	abs := absClean(path)
	parent := filepath.Dir(abs)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return fsnotify.ErrClosed
	}
	w.fileRules[abs] = cat
	return w.ensureDirWatchLocked(parent, true)
}

// AddFileLazy registers an exact file path without creating its parent directory if it
// does not yet exist. If the parent exists (or is created later), its directory is watched
// so writes, creates, and atomic renames to path trigger events.
func (w *Watcher) AddFileLazy(path string, cat Category) error {
	abs := absClean(path)
	parent := filepath.Dir(abs)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return fsnotify.ErrClosed
	}
	w.fileRules[abs] = cat
	return w.ensureDirWatchLocked(parent, false)
}

// AddTranscript watches a JSONL transcript file (or its parent directory).
func (w *Watcher) AddTranscript(path string) error {
	return w.AddFile(path, CategoryTranscript)
}

// AddTranscriptLazy watches a JSONL transcript file without creating missing parent directories.
func (w *Watcher) AddTranscriptLazy(path string) error {
	return w.AddFileLazy(path, CategoryTranscript)
}

// AddTranscriptDir watches a directory for *.jsonl transcript changes.
func (w *Watcher) AddTranscriptDir(dir string) error {
	return w.AddDir(dir, func(base string) (Category, bool) {
		if strings.HasSuffix(strings.ToLower(base), ".jsonl") {
			return CategoryTranscript, true
		}
		return "", false
	})
}

// AddAgyDBDir watches an Antigravity conversations directory for *.db / *.db-wal writes.
func (w *Watcher) AddAgyDBDir(dir string) error {
	return w.AddDir(dir, func(base string) (Category, bool) {
		low := strings.ToLower(base)
		if strings.HasSuffix(low, ".db-wal") || strings.HasSuffix(low, ".db") {
			return CategoryAgyWAL, true
		}
		return "", false
	})
}

// AddDir creates dir if needed, watches it, and classifies changed filenames using match.
func (w *Watcher) AddDir(dir string, match func(base string) (Category, bool)) error {
	absDir := absClean(dir)
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return fsnotify.ErrClosed
	}
	w.dirRules[absDir] = append(w.dirRules[absDir], dirRule{
		dir:   absDir,
		match: match,
	})
	return w.ensureDirWatchLocked(absDir, true)
}

// AddDirLazy registers a directory watch rule without creating dir if it does not yet exist.
// Its parent directory is watched so delayed creation or delete+recreate automatically attaches.
func (w *Watcher) AddDirLazy(dir string, match func(base string) (Category, bool)) error {
	absDir := absClean(dir)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return fsnotify.ErrClosed
	}
	w.dirRules[absDir] = append(w.dirRules[absDir], dirRule{
		dir:   absDir,
		match: match,
	})
	return w.ensureDirWatchLocked(absDir, false)
}

// Subscribe registers a callback invoked with each debounced BatchEvent.
// Returns an unsubscribe function.
func (w *Watcher) Subscribe(fn func(BatchEvent)) func() {
	w.mu.Lock()
	w.nextSubID++
	id := w.nextSubID
	w.subs = append(w.subs, subscriber{id: id, fn: fn})
	w.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			for i, s := range w.subs {
				if s.id == id {
					w.subs = append(w.subs[:i], w.subs[i+1:]...)
					break
				}
			}
		})
	}
}

// WatchedDirCount returns the number of OS-level directories currently watched.
func (w *Watcher) WatchedDirCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.watchedDirs)
}

// Close stops the watcher and waits for its goroutine to exit cleanly.
func (w *Watcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	close(w.closeCh)
	err := w.fsw.Close()
	w.mu.Unlock()
	w.wg.Wait()
	return err
}

// RunUntilContext closes the watcher when ctx is cancelled.
func (w *Watcher) RunUntilContext(ctx context.Context) {
	go func() {
		select {
		case <-ctx.Done():
			_ = w.Close()
		case <-w.closeCh:
		}
	}()
}

func (w *Watcher) classify(name string) (Category, bool) {
	cleaned := filepath.Clean(name)
	abs, err := filepath.Abs(cleaned)
	if err == nil {
		cleaned = abs
	}
	base := filepath.Base(cleaned)
	// Ignore atomic temp files created alongside state files (e.g. .registry.json.*.tmp).
	if strings.HasPrefix(base, ".") && strings.HasSuffix(base, ".tmp") {
		return "", false
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if cat, ok := w.fileRules[cleaned]; ok {
		return cat, true
	}
	dir := filepath.Dir(cleaned)
	if rules, ok := w.dirRules[dir]; ok {
		for _, r := range rules {
			if r.match != nil {
				if cat, matched := r.match(base); matched {
					return cat, true
				}
			}
		}
	}
	return "", false
}

// handleDirLifecycle maintains watch integrity when watched directories are removed,
// renamed, recreated, or created lazily. Returns any newly attached directories so the
// caller can scan files written during the tiny MkdirAll->Add race window.
func (w *Watcher) handleDirLifecycle(ev fsnotify.Event) []string {
	cleaned := absClean(ev.Name)
	var reattached []string

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}

	if ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
		prefix := cleaned + string(os.PathSeparator)
		for d := range w.watchedDirs {
			if d == cleaned || strings.HasPrefix(d, prefix) {
				_ = w.fsw.Remove(d)
				delete(w.watchedDirs, d)
			}
		}
	}

	if ev.Op&(fsnotify.Create|fsnotify.Rename) != 0 {
		prefix := cleaned + string(os.PathSeparator)
		for d := range w.desiredDirs {
			if w.watchedDirs[d] {
				continue
			}
			if d == cleaned || strings.HasPrefix(d, prefix) {
				if fi, err := os.Stat(d); err == nil && fi.IsDir() {
					if err := w.fsw.Add(d); err == nil {
						w.watchedDirs[d] = true
						reattached = append(reattached, d)
					}
					parent := filepath.Dir(d)
					if parent != "" && parent != d && !w.parentWatches[parent] {
						if pfi, perr := os.Stat(parent); perr == nil && pfi.IsDir() {
							if err := w.fsw.Add(parent); err == nil {
								w.parentWatches[parent] = true
							}
						}
					}
				}
			}
		}
	}
	return reattached
}

func (w *Watcher) loop() {
	defer w.wg.Done()

	var (
		timer        *time.Timer
		timerC       <-chan time.Time
		pendingCat   map[Category]bool
		pendingP     map[string]struct{}
		firstPending time.Time
	)

	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerC = nil
		}
	}
	defer stopTimer()

	flush := func() {
		stopTimer()
		firstPending = time.Time{}
		if len(pendingCat) == 0 {
			return
		}
		paths := make([]string, 0, len(pendingP))
		for p := range pendingP {
			paths = append(paths, p)
		}
		batch := BatchEvent{
			Categories: pendingCat,
			Paths:      paths,
			At:         time.Now().UTC(),
		}
		pendingCat = nil
		pendingP = nil

		w.mu.Lock()
		subs := append([]subscriber(nil), w.subs...)
		w.mu.Unlock()

		for _, s := range subs {
			func() {
				defer func() { _ = recover() }()
				s.fn(batch)
			}()
		}
	}

	recordMatch := func(cat Category, path string) {
		now := time.Now()
		if pendingCat == nil {
			pendingCat = map[Category]bool{}
			pendingP = map[string]struct{}{}
			firstPending = now
		}
		pendingCat[cat] = true
		pendingP[path] = struct{}{}

		elapsed := now.Sub(firstPending)
		if elapsed >= w.maxWait {
			flush()
			return
		}
		delay := w.debounce
		if rem := w.maxWait - elapsed; rem < delay {
			delay = rem
		}
		if timer == nil {
			timer = time.NewTimer(delay)
			timerC = timer.C
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(delay)
		}
	}

	for {
		select {
		case <-w.closeCh:
			return
		case ev, ok := <-w.fsw.Events:
			if !ok {
				return
			}
			// Ignore pure chmod noise; care about write/create/rename/remove.
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) == 0 {
				continue
			}
			if reattached := w.handleDirLifecycle(ev); len(reattached) > 0 {
				for _, d := range reattached {
					if entries, err := os.ReadDir(d); err == nil {
						for _, entry := range entries {
							if entry.IsDir() {
								continue
							}
							childPath := filepath.Join(d, entry.Name())
							if cat, matched := w.classify(childPath); matched {
								recordMatch(cat, childPath)
							}
						}
					}
				}
			}
			cat, matched := w.classify(ev.Name)
			if !matched {
				continue
			}
			recordMatch(cat, ev.Name)
		case _, ok := <-w.fsw.Errors:
			if !ok {
				return
			}
			// Swallow transient fsnotify errors so watcher keeps running.
		case <-timerC:
			flush()
		}
	}
}
