package umb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    target TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT 'system',
    kind TEXT NOT NULL DEFAULT 'report',
    subtype TEXT NOT NULL DEFAULT '',
    priority TEXT NOT NULL DEFAULT 'normal',
    wake_policy TEXT NOT NULL DEFAULT 'coalesce',
    fp TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'new',
    summary TEXT NOT NULL DEFAULT '',
    text TEXT NOT NULL,
    payload_ref TEXT,
    conv_id TEXT NOT NULL DEFAULT '',
    retry_count INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    delivered_at TEXT,
    acked_at TEXT,
    legacy_file_id INTEGER,
    meta_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_events_target_status ON events(target, status, id);
CREATE INDEX IF NOT EXISTS idx_events_target_fp ON events(target, fp);
CREATE UNIQUE INDEX IF NOT EXISTS idx_events_target_legacy ON events(target, legacy_file_id)
    WHERE legacy_file_id IS NOT NULL;
`

// PublishOptions configures Store.Publish.
type PublishOptions struct {
	Source            string
	Target            string
	Kind              string
	Subtype           string
	Priority          string
	WakePolicy        string
	Key               string
	ConvID            string
	Meta              map[string]any
	EnforceACL        bool
	DelegatorOfSender string
	DelegatorOfTarget string
	AllowPeer         bool
	Ring              bool
	WriteLegacyFile   bool
	Zh                bool
	LegacyFileID      *int64
}

type subscriber struct {
	id     uint64
	target string // "" matches all targets
	fn     func(Event)
}

type fileSig struct {
	mtimeNS int64
	size    int64
}

type pendingLegacyFile struct {
	path    string
	sig     fileSig
	settled bool
}

type legacySyncState struct {
	dirSig      fileSig
	dirSettled  bool
	maxSeenID   int64
	ackedSigs   map[int64]fileSig
	pendingFile map[int64]pendingLegacyFile
}

// Store is a thread-safe SQLite WAL UMB store compatible with core/umb_store.py and legacy events/*.json.
type Store struct {
	Home           string
	DBPath         string
	BlobLimitBytes int

	mu         sync.Mutex
	db         *sql.DB
	legacySync map[string]*legacySyncState
	subMu      sync.RWMutex
	nextSub    uint64
	subs       []subscriber
}

// Open initializes (or opens) <home>/umb.db in SQLite WAL mode.
func Open(home string) (*Store, error) {
	return OpenPath(home, filepath.Join(home, "umb.db"))
}

// OpenPath opens an explicit SQLite path in WAL mode.
func OpenPath(home, dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if _, err := db.Exec("PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000;"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{
		Home:           home,
		DBPath:         dbPath,
		BlobLimitBytes: BlobOffloadBytes,
		db:             db,
		legacySync:     map[string]*legacySyncState{},
	}, nil
}

// Close closes the underlying SQLite handle.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		err := s.db.Close()
		s.db = nil
		return err
	}
	return nil
}

// JournalMode returns the active SQLite journal mode (expected: "wal").
func (s *Store) JournalMode() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return "", err
	}
	return strings.ToLower(mode), nil
}

// Subscribe registers an in-process 0ms callback for new events matching target ("" for all).
func (s *Store) Subscribe(target string, fn func(Event)) func() {
	s.subMu.Lock()
	s.nextSub++
	id := s.nextSub
	s.subs = append(s.subs, subscriber{id: id, target: target, fn: fn})
	s.subMu.Unlock()
	return func() {
		s.subMu.Lock()
		for i, sub := range s.subs {
			if sub.id == id {
				s.subs = append(s.subs[:i], s.subs[i+1:]...)
				break
			}
		}
		s.subMu.Unlock()
	}
}

func (s *Store) notify(ev Event) {
	s.subMu.RLock()
	subs := append([]subscriber(nil), s.subs...)
	s.subMu.RUnlock()
	for _, sub := range subs {
		if sub.target != "" && sub.target != ev.To {
			continue
		}
		sub.fn(ev)
	}
}

// EventHome returns the directory holding events/ and events-watch.lock for target.
func (s *Store) EventHome(target string) string {
	if target == "" || target == "secretary" {
		return s.Home
	}
	name := strings.TrimPrefix(target, "worker:")
	return filepath.Join(s.Home, "workers", name)
}

func utcNowISO() string {
	return time.Now().Format(time.RFC3339)
}

func scanEvent(scanner interface{ Scan(...any) error }) (Event, error) {
	var (
		ev           Event
		payloadRef   sql.NullString
		deliveredAt  sql.NullString
		ackedAt      sql.NullString
		legacyFileID sql.NullInt64
		metaJSON     string
	)
	err := scanner.Scan(
		&ev.ID,
		&ev.To,
		&ev.From,
		&ev.Kind,
		&ev.Subtype,
		&ev.Priority,
		&ev.WakePolicy,
		&ev.FP,
		&ev.Status,
		&ev.Summary,
		&ev.Text,
		&payloadRef,
		&ev.ConvID,
		&ev.RetryCount,
		&ev.CreatedAt,
		&deliveredAt,
		&ackedAt,
		&legacyFileID,
		&metaJSON,
	)
	if err != nil {
		return Event{}, err
	}
	ev.At = ev.CreatedAt
	ev.EnvelopeVersion = EnvelopeVersion
	if payloadRef.Valid {
		v := payloadRef.String
		ev.PayloadRef = &v
	}
	if deliveredAt.Valid {
		v := deliveredAt.String
		ev.DeliveredAt = &v
	}
	if ackedAt.Valid {
		v := ackedAt.String
		ev.AckedAt = &v
	}
	if legacyFileID.Valid {
		v := legacyFileID.Int64
		ev.LegacyFileID = &v
	}
	ev.Meta = map[string]any{}
	if metaJSON != "" && metaJSON != "{}" {
		_ = json.Unmarshal([]byte(metaJSON), &ev.Meta)
	}
	return ev, nil
}

const selectEventCols = `id, target, source, kind, subtype, priority, wake_policy, fp, status, summary, text, payload_ref, conv_id, retry_count, created_at, delivered_at, acked_at, legacy_file_id, meta_json`

// acquireEventsLock acquires an exclusive flock on <eventHome>/events.lock (same lock as Python events_locked).
// Lock ordering invariant across all methods: ALWAYS acquire events.lock BEFORE s.mu / SQLite BEGIN IMMEDIATE.
func acquireEventsLock(eventHome string) (*os.File, error) {
	if err := os.MkdirAll(eventHome, 0o755); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(filepath.Join(eventHome, "events.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX); err != nil {
		_ = lf.Close()
		return nil, err
	}
	return lf, nil
}

func releaseEventsLock(lf *os.File) {
	if lf == nil {
		return
	}
	_ = unix.Flock(int(lf.Fd()), unix.LOCK_UN)
	_ = lf.Close()
}

// Publish persists an event atomically inside a SQLite BEGIN IMMEDIATE transaction with dedup,
// optional lock-coordinated legacy dual-write (zero duplicate window with SyncFromLegacyEvents),
// doorbell ring, and 0ms in-process Pub/Sub notification.
func (s *Store) Publish(text string, opts PublishOptions) (Event, bool, error) {
	if opts.Source == "" {
		opts.Source = "system"
	}
	if opts.Target == "" {
		opts.Target = "secretary"
	}
	if opts.Kind == "" {
		opts.Kind = AlertKind(text)
	}
	if opts.EnforceACL {
		if ok, why := CheckACL(opts.Source, opts.Target, opts.DelegatorOfSender, opts.DelegatorOfTarget, opts.AllowPeer); !ok {
			return Event{}, false, errors.New(why)
		}
	}
	switch opts.Priority {
	case "urgent", "normal", "low":
	default:
		opts.Priority = "normal"
	}
	switch opts.WakePolicy {
	case "immediate", "coalesce", "silent_batch":
	default:
		if opts.Kind == "error" || opts.Priority == "urgent" {
			opts.WakePolicy = "immediate"
		} else {
			opts.WakePolicy = "coalesce"
		}
	}

	fp := opts.Key
	if fp == "" {
		fp = Fingerprint(text)
	}
	createdAt := utcNowISO()
	metaBytes := []byte("{}")
	if len(opts.Meta) > 0 {
		if b, err := json.Marshal(opts.Meta); err == nil {
			metaBytes = b
		}
	}

	eventHome := s.EventHome(opts.Target)

	// Lock ordering: acquire events.lock BEFORE s.mu & SQLite BEGIN IMMEDIATE so concurrent
	// SyncFromLegacyEvents can NEVER observe an uncommitted legacy file without its legacy_file_id.
	var evLock *os.File
	if opts.WriteLegacyFile {
		var err error
		evLock, err = acquireEventsLock(eventHome)
		if err != nil {
			return Event{}, false, err
		}
		defer releaseEventsLock(evLock)
	}

	var ev Event
	inserted := false

	s.mu.Lock()
	err := func() error {
		conn, err := s.db.Conn(context.Background())
		if err != nil {
			return err
		}
		defer conn.Close()

		if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			return err
		}
		committed := false
		defer func() {
			if !committed {
				_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
			}
		}()

		if opts.LegacyFileID != nil {
			row := conn.QueryRowContext(context.Background(), "SELECT "+selectEventCols+" FROM events WHERE target = ? AND legacy_file_id = ? LIMIT 1", opts.Target, *opts.LegacyFileID)
			if existing, err := scanEvent(row); err == nil {
				ev = existing
				if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
					return err
				}
				committed = true
				return nil
			}
		}

		var dupRow *sql.Row
		if opts.Key != "" {
			dupRow = conn.QueryRowContext(context.Background(), "SELECT "+selectEventCols+" FROM events WHERE target = ? AND fp = ? ORDER BY id DESC LIMIT 1", opts.Target, fp)
		} else {
			dupRow = conn.QueryRowContext(context.Background(), "SELECT "+selectEventCols+" FROM events WHERE target = ? AND fp = ? AND status IN ('new', 'delivered') ORDER BY id DESC LIMIT 1", opts.Target, fp)
		}
		if dup, err := scanEvent(dupRow); err == nil {
			if opts.LegacyFileID != nil && dup.LegacyFileID == nil {
				_, _ = conn.ExecContext(context.Background(), "UPDATE events SET legacy_file_id = ? WHERE id = ?", *opts.LegacyFileID, dup.ID)
				idCopy := *opts.LegacyFileID
				dup.LegacyFileID = &idCopy
			}
			ev = dup
			if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
				return err
			}
			committed = true
			return nil
		}

		var legacyArg any
		if opts.LegacyFileID != nil {
			legacyArg = *opts.LegacyFileID
		}
		res, err := conn.ExecContext(context.Background(), `
			INSERT INTO events (
				target, source, kind, subtype, priority, wake_policy, fp,
				status, summary, text, payload_ref, conv_id, retry_count,
				created_at, legacy_file_id, meta_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, 'new', '', ?, NULL, ?, 0, ?, ?, ?)`,
			opts.Target, opts.Source, opts.Kind, opts.Subtype, opts.Priority, opts.WakePolicy, fp,
			text, opts.ConvID, createdAt, legacyArg, string(metaBytes),
		)
		if err != nil {
			return err
		}
		evID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		inlineText, payloadRef, summary := OffloadLargePayload(text, eventHome, evID, s.BlobLimitBytes, opts.Zh)
		var refArg any
		if payloadRef != nil {
			refArg = *payloadRef
		}

		// Write legacy file INSIDE the events.lock + BEGIN IMMEDIATE window so legacy_file_id
		// is committed atomically in the exact same transaction as the row itself.
		var writtenLegacyID *int64
		if opts.WriteLegacyFile {
			tmpEv := Event{
				ID:              evID,
				At:              createdAt,
				CreatedAt:       createdAt,
				Kind:            opts.Kind,
				Status:          "new",
				FP:              fp,
				Text:            inlineText,
				EnvelopeVersion: EnvelopeVersion,
				From:            opts.Source,
				To:              opts.Target,
				Subtype:         opts.Subtype,
				Priority:        opts.Priority,
				WakePolicy:      opts.WakePolicy,
				Summary:         summary,
				PayloadRef:      payloadRef,
				RetryCount:      0,
			}
			if lid, lerr := writeLegacyEventFileLocked(eventHome, tmpEv); lerr == nil && lid > 0 {
				writtenLegacyID = &lid
			}
		}

		if writtenLegacyID != nil {
			if _, err := conn.ExecContext(context.Background(), "UPDATE events SET text = ?, payload_ref = ?, summary = ?, legacy_file_id = ? WHERE id = ?", inlineText, refArg, summary, *writtenLegacyID, evID); err != nil {
				return err
			}
		} else {
			if _, err := conn.ExecContext(context.Background(), "UPDATE events SET text = ?, payload_ref = ?, summary = ? WHERE id = ?", inlineText, refArg, summary, evID); err != nil {
				return err
			}
		}

		row := conn.QueryRowContext(context.Background(), "SELECT "+selectEventCols+" FROM events WHERE id = ?", evID)
		loaded, err := scanEvent(row)
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
			return err
		}
		committed = true
		ev = loaded
		inserted = true
		return nil
	}()
	s.mu.Unlock()
	if err != nil {
		return Event{}, false, err
	}

	if inserted {
		if opts.Ring {
			RingDoorbell(eventHome)
		}
		s.notify(ev)
	}
	return ev, inserted, nil
}

// ListEvents queries events filtered by target, status, and sinceID.
func (s *Store) ListEvents(target string, statuses []string, sinceID int64, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 100
	}
	clauses := []string{"id > ?"}
	args := []any{sinceID}
	if target != "" {
		clauses = append(clauses, "target = ?")
		args = append(args, target)
	}
	if len(statuses) > 0 {
		ph := make([]string, len(statuses))
		for i, st := range statuses {
			ph[i] = "?"
			args = append(args, st)
		}
		clauses = append(clauses, "status IN ("+strings.Join(ph, ",")+")")
	}
	query := "SELECT " + selectEventCols + " FROM events WHERE " + strings.Join(clauses, " AND ") + " ORDER BY id ASC LIMIT ?"
	args = append(args, limit)

	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Event
	for rows.Next() {
		ev, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// MarkDelivered transitions 'new' events to 'delivered' in SQLite and mirrors to legacy files under events.lock.
func (s *Store) MarkDelivered(ids []int64, convID string) (int64, error) {
	return s.markDelivered(ids, convID, "")
}

// MarkDeliveredForOwner transitions 'new' events belonging strictly to `owner` (events.target = owner)
// to 'delivered', preventing cross-worker / cross-owner event spoofing via forged event_ids.
func (s *Store) MarkDeliveredForOwner(owner string, ids []int64, convID string) (int64, error) {
	if strings.TrimSpace(owner) == "" {
		return 0, errors.New("owner must not be empty")
	}
	return s.markDelivered(ids, convID, owner)
}

func (s *Store) markDelivered(ids []int64, convID, owner string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	ts := utcNowISO()
	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids)+3)
	args = append(args, ts, convID)
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	ownerClause := ""
	if owner != "" {
		ownerClause = " AND target = ?"
		args = append(args, owner)
	}

	var affected int64
	var toMirror []Event
	s.mu.Lock()
	res, err := s.db.Exec(
		"UPDATE events SET status = 'delivered', delivered_at = ?, conv_id = COALESCE(NULLIF(?, ''), conv_id) WHERE id IN ("+strings.Join(ph, ",")+") AND status = 'new'"+ownerClause,
		args...,
	)
	if err == nil {
		affected, _ = res.RowsAffected()
		qArgs := make([]any, 0, len(ids)+1)
		for _, id := range ids {
			qArgs = append(qArgs, id)
		}
		qOwnerClause := ""
		if owner != "" {
			qOwnerClause = " AND target = ?"
			qArgs = append(qArgs, owner)
		}
		rows, qErr := s.db.Query("SELECT "+selectEventCols+" FROM events WHERE id IN ("+strings.Join(ph, ",")+")"+qOwnerClause, qArgs...)
		if qErr == nil {
			for rows.Next() {
				if ev, err := scanEvent(rows); err == nil {
					toMirror = append(toMirror, ev)
				}
			}
			_ = rows.Close()
		}
	}
	s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	for _, ev := range toMirror {
		if ev.LegacyFileID != nil {
			s.updateLegacyFileStatus(ev.To, *ev.LegacyFileID, "delivered", ts, convID)
		}
	}
	return affected, nil
}

// MarkAcked transitions 'new'/'delivered' events to 'acked' in SQLite and mirrors to legacy files under events.lock.
func (s *Store) MarkAcked(ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	ts := utcNowISO()
	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, ts)
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	var affected int64
	var toMirror []Event
	s.mu.Lock()
	res, err := s.db.Exec(
		"UPDATE events SET status = 'acked', acked_at = ? WHERE id IN ("+strings.Join(ph, ",")+") AND status IN ('new', 'delivered')",
		args...,
	)
	if err == nil {
		affected, _ = res.RowsAffected()
		qArgs := make([]any, len(ids))
		for i, id := range ids {
			qArgs[i] = id
		}
		rows, qErr := s.db.Query("SELECT "+selectEventCols+" FROM events WHERE id IN ("+strings.Join(ph, ",")+")", qArgs...)
		if qErr == nil {
			for rows.Next() {
				if ev, err := scanEvent(rows); err == nil {
					toMirror = append(toMirror, ev)
				}
			}
			_ = rows.Close()
		}
	}
	s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	for _, ev := range toMirror {
		if ev.LegacyFileID != nil {
			s.updateLegacyFileStatus(ev.To, *ev.LegacyFileID, "acked", ts, "")
		}
	}
	return affected, nil
}

// RequeueEvents moves 'delivered' rows back to 'new' in SQLite (incrementing retry_count).
// Used by hooks to requeue UMB-only events (legacy_file_id IS NULL) on turn error/cancel.
func (s *Store) RequeueEvents(ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	s.mu.Lock()
	res, err := s.db.Exec(
		"UPDATE events SET status = 'new', delivered_at = NULL, acked_at = NULL, conv_id = '', retry_count = retry_count + 1 WHERE id IN ("+strings.Join(ph, ",")+") AND status = 'delivered'",
		args...,
	)
	s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// SyncStatusByLegacyID updates ONLY the SQLite `events` row matching (target, legacyFileID)
// across all three states ("new", "delivered", "acked") without touching legacy files or
// acquiring events.lock. Callers that already updated the legacy file use this to keep umb.db
// in sync without lock re-entry or clobbering legacy-only fields like `delivered_via: "turn"`.
func (s *Store) SyncStatusByLegacyID(target string, legacyFileID int64, status, convID string) (int64, error) {
	if strings.TrimSpace(target) == "" || legacyFileID <= 0 {
		return 0, nil
	}
	ts := utcNowISO()
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		res sql.Result
		err error
	)
	switch status {
	case "delivered":
		res, err = s.db.Exec(
			"UPDATE events SET status = 'delivered', delivered_at = ?, conv_id = COALESCE(NULLIF(?, ''), conv_id) WHERE target = ? AND legacy_file_id = ? AND status = 'new'",
			ts, convID, target, legacyFileID,
		)
	case "acked":
		res, err = s.db.Exec(
			"UPDATE events SET status = 'acked', acked_at = ? WHERE target = ? AND legacy_file_id = ? AND status IN ('new', 'delivered')",
			ts, target, legacyFileID,
		)
	case "new":
		res, err = s.db.Exec(
			"UPDATE events SET status = 'new', delivered_at = NULL, acked_at = NULL, conv_id = '', retry_count = retry_count + 1 WHERE target = ? AND legacy_file_id = ? AND status = 'delivered'",
			target, legacyFileID,
		)
	default:
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// SyncFromLegacyEvents incrementally imports legacy events/NNNNNN.json files into umb.db.
// Uses dir_sig + acked_sigs + pending_files tracking with a 50ms racy-mtime guard so steady-state
// polling is O(1) without rescanning historical acked files, and coordinates via events.lock so
// concurrent Publish(WriteLegacyFile: true) never creates duplicate rows.
func (s *Store) SyncFromLegacyEvents(eventHome, target string) (int, error) {
	if eventHome == "" {
		eventHome = s.EventHome(target)
	}
	if target == "" {
		target = "secretary"
	}
	evDir := filepath.Join(eventHome, "events")
	dirSt, err := os.Stat(evDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	if !dirSt.IsDir() {
		return 0, nil
	}

	const racyWindow = int64(50 * time.Millisecond)
	dirSig := fileSig{mtimeNS: dirSt.ModTime().UnixNano(), size: dirSt.Size()}
	realDir := evDir
	if r, err := filepath.EvalSymlinks(evDir); err == nil {
		realDir = r
	}
	dirKey := realDir + "\x00" + target
	nowNS := time.Now().UnixNano()
	dirRacy := abs64(nowNS-dirSig.mtimeNS) < racyWindow

	// Fast O(1) check before taking events.lock: if dir_sig settled & unchanged and no pending files, return immediately!
	s.mu.Lock()
	st := s.legacySync[dirKey]
	if st != nil && st.dirSettled && st.dirSig == dirSig && !dirRacy && len(st.pendingFile) == 0 {
		s.mu.Unlock()
		return 0, nil
	}
	s.mu.Unlock()

	// Acquire events.lock BEFORE s.mu to maintain strict lock ordering with Publish(WriteLegacyFile: true).
	evLock, err := acquireEventsLock(eventHome)
	if err != nil {
		return 0, err
	}
	defer releaseEventsLock(evLock)

	// Re-stat directory under lock for exact snapshot consistency.
	dirSt, err = os.Stat(evDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	dirSig = fileSig{mtimeNS: dirSt.ModTime().UnixNano(), size: dirSt.Size()}
	nowNS = time.Now().UnixNano()
	dirRacy = abs64(nowNS-dirSig.mtimeNS) < racyWindow

	s.mu.Lock()
	defer s.mu.Unlock()

	st = s.legacySync[dirKey]
	if st == nil {
		st = &legacySyncState{
			ackedSigs:   map[int64]fileSig{},
			pendingFile: map[int64]pendingLegacyFile{},
		}
		s.legacySync[dirKey] = st
	}

	type fileEntry struct {
		id   int64
		path string
		sig  fileSig
	}

	var toProcess []fileEntry
	if st.dirSettled && st.dirSig == dirSig && !dirRacy {
		// Directory unchanged: only stat tracked non-acked / unsettled files.
		for lid, pf := range st.pendingFile {
			fst, err := os.Stat(pf.path)
			if err != nil {
				delete(st.pendingFile, lid)
				continue
			}
			sig := fileSig{mtimeNS: fst.ModTime().UnixNano(), size: fst.Size()}
			fileRacy := abs64(nowNS-sig.mtimeNS) < racyWindow
			if !pf.settled || pf.sig != sig || fileRacy {
				toProcess = append(toProcess, fileEntry{id: lid, path: pf.path, sig: sig})
			}
		}
		if len(toProcess) == 0 {
			return 0, nil
		}
		sort.Slice(toProcess, func(i, j int) bool { return toProcess[i].id < toProcess[j].id })
	} else {
		// Scan directory, skipping already-settled acked/pending files with unchanged sig.
		entries, err := os.ReadDir(evDir)
		if err != nil {
			return 0, err
		}
		var scanned []fileEntry
		present := map[int64]bool{}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), ".json")
			id, err := strconv.ParseInt(stem, 10, 64)
			if err != nil {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			sig := fileSig{mtimeNS: info.ModTime().UnixNano(), size: info.Size()}
			scanned = append(scanned, fileEntry{id: id, path: filepath.Join(evDir, e.Name()), sig: sig})
			present[id] = true
		}
		for lid := range st.pendingFile {
			if !present[lid] {
				delete(st.pendingFile, lid)
			}
		}
		sort.Slice(scanned, func(i, j int) bool { return scanned[i].id < scanned[j].id })
		for _, fe := range scanned {
			fileRacy := abs64(nowNS-fe.sig.mtimeNS) < racyWindow
			if fe.id <= st.maxSeenID && !fileRacy {
				if asig, ok := st.ackedSigs[fe.id]; ok && asig == fe.sig {
					continue
				}
				if pf, ok := st.pendingFile[fe.id]; ok && pf.settled && pf.sig == fe.sig {
					continue
				}
			}
			toProcess = append(toProcess, fe)
		}
		if len(scanned) > 0 && scanned[len(scanned)-1].id > st.maxSeenID {
			st.maxSeenID = scanned[len(scanned)-1].id
		}
		st.dirSig = dirSig
		st.dirSettled = abs64(time.Now().UnixNano()-dirSig.mtimeNS) >= racyWindow
	}

	if len(toProcess) == 0 {
		return 0, nil
	}

	imported := 0
	for _, f := range toProcess {
		b, err := os.ReadFile(f.path)
		if err != nil {
			continue
		}
		var rec map[string]any
		if json.Unmarshal(b, &rec) != nil || rec == nil {
			continue
		}
		evTarget := strField(rec, "to", target)
		recStatus := strField(rec, "status", "new")
		recConv := strField(rec, "conv", strField(rec, "conv_id", ""))
		recDelivered := nullStrField(rec, "delivered_at")
		recAcked := nullStrField(rec, "acked_at")
		recRetry := intField(rec, "retry_count")

		var exID int64
		var exStatus, exConv string
		var exDel, exAck sql.NullString
		var exRetry int
		err = s.db.QueryRow(
			"SELECT id, status, delivered_at, acked_at, conv_id, retry_count FROM events WHERE target = ? AND legacy_file_id = ?",
			evTarget, f.id,
		).Scan(&exID, &exStatus, &exDel, &exAck, &exConv, &exRetry)
		if err == nil {
			effConv := recConv
			if effConv == "" {
				effConv = exConv
			}
			if exStatus != recStatus || exDel != recDelivered || exAck != recAcked || exConv != effConv || exRetry != recRetry {
				_, _ = s.db.Exec(
					"UPDATE events SET status = ?, delivered_at = ?, acked_at = ?, conv_id = ?, retry_count = ? WHERE id = ?",
					recStatus, recDelivered, recAcked, effConv, recRetry, exID,
				)
			}
		} else {
			text := strField(rec, "text", "")
			summary := strField(rec, "summary", truncateRunes(firstNonEmptyLine(text), 200))
			fp := strField(rec, "fp", Fingerprint(text))
			res, err := s.db.Exec(`
				INSERT OR IGNORE INTO events (
					target, source, kind, subtype, priority, wake_policy, fp,
					status, summary, text, payload_ref, conv_id, retry_count,
					created_at, delivered_at, acked_at, legacy_file_id, meta_json
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}')`,
				evTarget,
				strField(rec, "from", "system"),
				strField(rec, "kind", "report"),
				strField(rec, "subtype", ""),
				strField(rec, "priority", "normal"),
				strField(rec, "wake_policy", "coalesce"),
				fp,
				recStatus,
				summary,
				text,
				nullStrField(rec, "payload_ref"),
				recConv,
				recRetry,
				strField(rec, "at", utcNowISO()),
				recDelivered,
				recAcked,
				f.id,
			)
			if err == nil {
				if n, _ := res.RowsAffected(); n > 0 {
					imported++
				}
			}
		}

		settled := abs64(time.Now().UnixNano()-f.sig.mtimeNS) >= racyWindow
		if recStatus == "acked" && settled {
			delete(st.pendingFile, f.id)
			st.ackedSigs[f.id] = f.sig
		} else {
			delete(st.ackedSigs, f.id)
			st.pendingFile[f.id] = pendingLegacyFile{path: f.path, sig: f.sig, settled: settled}
		}
	}
	return imported, nil
}

// writeLegacyEventFileLocked writes events/NNNNNN.json while the caller holds events.lock.
func writeLegacyEventFileLocked(eventHome string, ev Event) (int64, error) {
	evDir := filepath.Join(eventHome, "events")
	if err := os.MkdirAll(evDir, 0o755); err != nil {
		return 0, err
	}

	var seq, acked int64
	statePath := filepath.Join(eventHome, "events-state.json")
	if b, err := os.ReadFile(statePath); err == nil {
		var st map[string]any
		if json.Unmarshal(b, &st) == nil {
			seq = int64(intField(st, "seq"))
			acked = int64(intField(st, "acked"))
		}
	}
	var maxDisk int64
	if entries, err := os.ReadDir(evDir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				if id, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), ".json"), 10, 64); err == nil && id > maxDisk {
					maxDisk = id
				}
			}
		}
	}
	nextID := seq
	if maxDisk > nextID {
		nextID = maxDisk
	}
	nextID++
	for {
		if _, err := os.Stat(filepath.Join(evDir, fmt.Sprintf("%06d.json", nextID))); os.IsNotExist(err) {
			break
		}
		nextID++
	}
	stateData, _ := json.Marshal(map[string]any{"seq": nextID, "acked": acked})
	_ = atomicWriteBytes(statePath, stateData)

	doc := map[string]any{
		"id":               nextID,
		"at":               ev.At,
		"kind":             ev.Kind,
		"status":           ev.Status,
		"fp":               ev.FP,
		"text":             ev.Text,
		"envelope_version": EnvelopeVersion,
		"from":             ev.From,
		"to":               ev.To,
		"subtype":          ev.Subtype,
		"priority":         ev.Priority,
		"wake_policy":      ev.WakePolicy,
		"summary":          ev.Summary,
		"payload_ref":      ev.PayloadRef,
		"retry_count":      ev.RetryCount,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return 0, err
	}
	if err := atomicWriteBytes(filepath.Join(evDir, fmt.Sprintf("%06d.json", nextID)), append(b, '\n')); err != nil {
		return 0, err
	}
	return nextID, nil
}

func (s *Store) updateLegacyFileStatus(target string, legacyID int64, status, ts, convID string) {
	home := s.EventHome(target)
	evLock, err := acquireEventsLock(home)
	if err != nil {
		return
	}
	defer releaseEventsLock(evLock)

	path := filepath.Join(home, "events", fmt.Sprintf("%06d.json", legacyID))
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var rec map[string]any
	if json.Unmarshal(b, &rec) != nil || rec == nil {
		return
	}
	rec["status"] = status
	if status == "delivered" {
		rec["delivered_at"] = ts
		if curVia, _ := rec["delivered_via"].(string); strings.TrimSpace(curVia) == "" {
			rec["delivered_via"] = "watch"
		}
		rec["flushed"] = true
		rec["delivered_pid"] = os.Getpid()
		if convID != "" {
			rec["conv"] = convID
		}
	} else if status == "acked" {
		rec["acked_at"] = ts
	}
	if out, err := json.MarshalIndent(rec, "", "  "); err == nil {
		_ = atomicWriteBytes(path, append(out, '\n'))
	}
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

func strField(m map[string]any, key, def string) string {
	if s := util.StrVal(m[key]); s != "" {
		return s
	}
	return def
}

func nullStrField(m map[string]any, key string) sql.NullString {
	v, ok := m[key]
	if !ok || v == nil {
		return sql.NullString{}
	}
	if s, ok := v.(string); ok {
		return sql.NullString{String: s, Valid: true}
	}
	return sql.NullString{}
}

func intField(m map[string]any, key string) int {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func atomicWriteBytes(path string, data []byte) error {
	return util.AtomicWriteFile(path, data, 0o644, 0o755)
}
