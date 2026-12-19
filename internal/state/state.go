// Package state is a profile's sync state: one SQLite file per profile that
// records which source items have been copied, where each sync cursor is,
// and what each run did.
//
// It is what makes a run resumable and incremental. It is not the only
// record of what has been copied: every copy also carries its source ID in
// the new account (Drive appProperties, Gmail Message-ID, and so on), so a
// lost state file can be rebuilt by scanning the destination.
//
// The driver is modernc.org/sqlite, which is pure Go, so builds need no C
// toolchain.
package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// FileName is the state file's name inside the profile directory.
const FileName = "state.db"

// Service names used as keys.
const (
	Gmail = "gmail"
	Drive = "drive"
	// GmailLabel maps old-account label IDs (SrcID) to new-account label
	// IDs (DstID).
	GmailLabel = "gmail-label"
)

// Status of one item.
type Status string

// Item statuses.
const (
	// StatusDone means the copy exists in the new account and matches the
	// source version recorded with it.
	StatusDone Status = "done"
	// StatusFailed means the last attempt failed; the next run retries it.
	StatusFailed Status = "failed"
	// StatusSkipped means the item is deliberately not copied (for example
	// a Drive file the person does not own). It is not retried.
	StatusSkipped Status = "skipped"
	// StatusConflict means the source changed but the copy was edited in
	// the new account too, so it was left alone.
	StatusConflict Status = "conflict"
)

// Item is the mapping of one source item to its copy.
type Item struct {
	Service string
	SrcID   string
	DstID   string
	// SrcVersion is whatever the service uses to notice a source change
	// (Drive modifiedTime or md5, a Calendar etag).
	SrcVersion string
	// DstVersion is the copy's version when it was made, to notice edits
	// in the new account.
	DstVersion string
	Status     Status
	Attempts   int
	LastError  string
	Updated    time.Time
}

// DB is an open state file.
type DB struct {
	db  *sql.DB
	now func() time.Time
}

// schema is applied in order; schema[i] moves the database to version i+1.
var schema = []string{
	`CREATE TABLE items (
		service     TEXT NOT NULL,
		src_id      TEXT NOT NULL,
		dst_id      TEXT NOT NULL DEFAULT '',
		src_version TEXT NOT NULL DEFAULT '',
		dst_version TEXT NOT NULL DEFAULT '',
		status      TEXT NOT NULL,
		attempts    INTEGER NOT NULL DEFAULT 0,
		last_error  TEXT NOT NULL DEFAULT '',
		updated     INTEGER NOT NULL,
		PRIMARY KEY (service, src_id)
	) WITHOUT ROWID;
	CREATE INDEX items_status ON items (service, status);
	CREATE TABLE cursors (
		service TEXT PRIMARY KEY,
		value   TEXT NOT NULL,
		updated INTEGER NOT NULL
	);
	CREATE TABLE runs (
		id        INTEGER PRIMARY KEY,
		service   TEXT NOT NULL,
		started   INTEGER NOT NULL,
		ended     INTEGER,
		outcome   TEXT NOT NULL DEFAULT '',
		copied    INTEGER NOT NULL DEFAULT 0,
		updated   INTEGER NOT NULL DEFAULT 0,
		skipped   INTEGER NOT NULL DEFAULT 0,
		failed    INTEGER NOT NULL DEFAULT 0,
		conflicts INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE events (
		run_id  INTEGER NOT NULL REFERENCES runs (id),
		at      INTEGER NOT NULL,
		kind    TEXT NOT NULL,
		src_id  TEXT NOT NULL DEFAULT '',
		name    TEXT NOT NULL DEFAULT '',
		detail  TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX events_run ON events (run_id);`,
	`CREATE TABLE meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);`,
	// Temporary Drive shares: a row is written before the share is made
	// and removed once it is gone, so a crash in between leaves a record.
	`CREATE TABLE shares (
		file_id   TEXT PRIMARY KEY,
		perm_id   TEXT NOT NULL DEFAULT '',
		src_email TEXT NOT NULL,
		created   INTEGER NOT NULL
	);`,
}

// Open opens (or creates) the state file in a profile directory.
func Open(profileDir string) (*DB, error) {
	return OpenPath(filepath.Join(profileDir, FileName))
}

// OpenPath opens (or creates) a state file at an explicit path.
func OpenPath(path string) (*DB, error) {
	// WAL keeps the file consistent if the process is killed mid-write;
	// busy_timeout covers the GUI and a scheduled run overlapping.
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: SQLite serialises writers anyway, and this avoids
	// SQLITE_BUSY between our own goroutines.
	db.SetMaxOpenConns(1)
	s := &DB{db: db, now: time.Now}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *DB) Close() error { return s.db.Close() }

func (s *DB) migrate(ctx context.Context) error {
	var v int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > len(schema) {
		return fmt.Errorf("state file is from a newer version of gmigrate (schema %d, this build knows %d)", v, len(schema))
	}
	for ; v < len(schema); v++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, schema[v]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("schema %d: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, v+1)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *DB) stamp() int64 { return s.now().UnixMilli() }

// ErrNotFound is returned when an item or cursor is not recorded.
var ErrNotFound = errors.New("not found")

// Get returns the recorded item, or ErrNotFound.
func (s *DB) Get(ctx context.Context, service, srcID string) (*Item, error) {
	it := Item{Service: service, SrcID: srcID}
	var updated int64
	err := s.db.QueryRowContext(ctx,
		`SELECT dst_id, src_version, dst_version, status, attempts, last_error, updated
		 FROM items WHERE service = ? AND src_id = ?`, service, srcID).
		Scan(&it.DstID, &it.SrcVersion, &it.DstVersion, &it.Status, &it.Attempts, &it.LastError, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	it.Updated = time.UnixMilli(updated)
	return &it, nil
}

// Put records an item as it now stands, replacing any earlier record.
// Attempts is reset to zero unless the status is StatusFailed, in which case
// use Fail instead.
func (s *DB) Put(ctx context.Context, it Item) error {
	if it.Status == "" {
		return errors.New("state: item has no status")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO items (service, src_id, dst_id, src_version, dst_version, status, attempts, last_error, updated)
		 VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)
		 ON CONFLICT (service, src_id) DO UPDATE SET
		   dst_id = excluded.dst_id, src_version = excluded.src_version,
		   dst_version = excluded.dst_version, status = excluded.status,
		   attempts = 0, last_error = excluded.last_error, updated = excluded.updated`,
		it.Service, it.SrcID, it.DstID, it.SrcVersion, it.DstVersion, it.Status, it.LastError, s.stamp())
	return err
}

// Fail records a failed attempt, keeping any earlier destination mapping and
// counting attempts. It returns the new attempt count.
func (s *DB) Fail(ctx context.Context, service, srcID string, cause error) (int, error) {
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	var n int
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO items (service, src_id, status, attempts, last_error, updated)
		 VALUES (?, ?, 'failed', 1, ?, ?)
		 ON CONFLICT (service, src_id) DO UPDATE SET
		   status = 'failed', attempts = attempts + 1,
		   last_error = excluded.last_error, updated = excluded.updated
		 RETURNING attempts`,
		service, srcID, msg, s.stamp()).Scan(&n)
	return n, err
}

// Block records that an item could not be tried this run (for example its
// folder is missing). It is listed by Failed but uses up no attempt.
func (s *DB) Block(ctx context.Context, service, srcID, why string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO items (service, src_id, status, attempts, last_error, updated)
		 VALUES (?, ?, 'failed', 0, ?, ?)
		 ON CONFLICT (service, src_id) DO UPDATE SET
		   status = 'failed', last_error = excluded.last_error, updated = excluded.updated`,
		service, srcID, why, s.stamp())
	return err
}

// Copied lists items that have a copy in the new account and are still
// HasItems reports whether anything was recorded for service yet, such as
// by an interrupted first run.
func (s *DB) HasItems(ctx context.Context, service string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM items WHERE service = ?)`, service).Scan(&n)
	return n == 1, err
}

// tracked (done, or failed on a later update).
func (s *DB) Copied(ctx context.Context, service string) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT src_id, dst_id, src_version, dst_version, status, attempts, last_error, updated
		 FROM items WHERE service = ? AND dst_id != '' AND status IN ('done', 'failed') ORDER BY src_id`, service)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Item
	for rows.Next() {
		it := Item{Service: service}
		var updated int64
		if err := rows.Scan(&it.SrcID, &it.DstID, &it.SrcVersion, &it.DstVersion, &it.Status, &it.Attempts, &it.LastError, &updated); err != nil {
			return nil, err
		}
		it.Updated = time.UnixMilli(updated)
		out = append(out, it)
	}
	return out, rows.Err()
}

// Failed lists items whose last attempt failed and that have been tried
// fewer than maxAttempts times (0 means no limit).
func (s *DB) Failed(ctx context.Context, service string, maxAttempts int) ([]Item, error) {
	q := `SELECT src_id, dst_id, src_version, dst_version, attempts, last_error, updated
	      FROM items WHERE service = ? AND status = 'failed'`
	args := []any{service}
	if maxAttempts > 0 {
		q += ` AND attempts < ?`
		args = append(args, maxAttempts)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY src_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Item
	for rows.Next() {
		it := Item{Service: service, Status: StatusFailed}
		var updated int64
		if err := rows.Scan(&it.SrcID, &it.DstID, &it.SrcVersion, &it.DstVersion, &it.Attempts, &it.LastError, &updated); err != nil {
			return nil, err
		}
		it.Updated = time.UnixMilli(updated)
		out = append(out, it)
	}
	return out, rows.Err()
}

// Counts returns how many items of a service are in each status.
func (s *DB) Counts(ctx context.Context, service string) (map[Status]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT status, COUNT(*) FROM items WHERE service = ? GROUP BY status`, service)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[Status]int{}
	for rows.Next() {
		var st Status
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// Cursor returns a service's saved sync cursor (a Gmail historyId or a
// Drive page token), or ErrNotFound before the first complete run.
func (s *DB) Cursor(ctx context.Context, service string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM cursors WHERE service = ?`, service).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

// SetCursor saves a service's sync cursor. Callers advance it only after
// every item it covers is recorded, so a crash repeats at most that work.
func (s *DB) SetCursor(ctx context.Context, service, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO cursors (service, value, updated) VALUES (?, ?, ?)
		 ON CONFLICT (service) DO UPDATE SET value = excluded.value, updated = excluded.updated`,
		service, value, s.stamp())
	return err
}

// ErrOtherAccounts is returned by BindAccounts when the state file belongs
// to a different pair of accounts.
type ErrOtherAccounts struct{ WasOld, WasNew string }

func (e *ErrOtherAccounts) Error() string {
	return fmt.Sprintf("this profile's sync records are for %s -> %s; use a separate profile (--profile) for other accounts", e.WasOld, e.WasNew)
}

// BindAccounts ties the state file to one pair of accounts: the first call
// records them, and later calls with a different pair fail, because the
// records say what has been copied into that particular new account.
// Addresses are compared case-insensitively.
func (s *DB) BindAccounts(ctx context.Context, oldEmail, newEmail string) error {
	pair := strings.ToLower(oldEmail) + " " + strings.ToLower(newEmail)
	var cur string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'accounts'`).Scan(&cur)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = s.db.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('accounts', ?)`, pair)
		return err
	case err != nil:
		return err
	case cur != pair:
		was := strings.SplitN(cur, " ", 2)
		if len(was) < 2 {
			was = append(was, "")
		}
		return &ErrOtherAccounts{WasOld: was[0], WasNew: was[1]}
	}
	return nil
}

// ClearCursor forgets a service's cursor, forcing a full listing next run.
func (s *DB) ClearCursor(ctx context.Context, service string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM cursors WHERE service = ?`, service)
	return err
}
