package state

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Event kinds recorded during a run, for the run report.
const (
	EventCopied   = "copied"
	EventUpdated  = "updated"
	EventSkipped  = "skipped"
	EventFailed   = "failed"
	EventConflict = "conflict"
	// EventDeleted notes a source deletion that was not mirrored.
	EventDeleted = "deleted-at-source"
	EventWarning = "warning"
)

// Run outcomes.
const (
	OutcomeRunning     = ""
	OutcomeCompleted   = "completed"
	OutcomeInterrupted = "interrupted"
	OutcomeFailed      = "failed"
)

// Run is one sync run of one service.
type Run struct {
	ID      int64
	Service string
	Started time.Time
	Ended   time.Time // zero while running, or if the process died
	Outcome string
	Counts  RunCounts
}

// RunCounts are a run's totals.
type RunCounts struct {
	Copied, Updated, Skipped, Failed, Conflicts int
}

// Event is one line of a run's report.
type Event struct {
	At     time.Time
	Kind   string
	SrcID  string
	Name   string
	Detail string
}

// StartRun records the start of a run and returns its ID.
func (s *DB) StartRun(ctx context.Context, service string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO runs (service, started) VALUES (?, ?)`, service, s.stamp())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AddEvent appends a report line to a run and bumps its matching counter.
func (s *DB) AddEvent(ctx context.Context, runID int64, e Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (run_id, at, kind, src_id, name, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		runID, s.stamp(), e.Kind, e.SrcID, e.Name, e.Detail); err != nil {
		return err
	}
	col := map[string]string{
		EventCopied: "copied", EventUpdated: "updated", EventSkipped: "skipped",
		EventFailed: "failed", EventConflict: "conflicts",
	}[e.Kind]
	if col != "" {
		// col comes from the fixed map above, never from input.
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET `+col+` = `+col+` + 1 WHERE id = ?`, runID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EndRun records how a run finished.
func (s *DB) EndRun(ctx context.Context, runID int64, outcome string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET ended = ?, outcome = ? WHERE id = ?`, s.stamp(), outcome, runID)
	return err
}

// GetRun returns one run.
func (s *DB) GetRun(ctx context.Context, runID int64) (*Run, error) {
	r := Run{ID: runID}
	var started int64
	var ended sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT service, started, ended, outcome, copied, updated, skipped, failed, conflicts
		 FROM runs WHERE id = ?`, runID).
		Scan(&r.Service, &started, &ended, &r.Outcome,
			&r.Counts.Copied, &r.Counts.Updated, &r.Counts.Skipped, &r.Counts.Failed, &r.Counts.Conflicts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.Started = time.UnixMilli(started)
	if ended.Valid {
		r.Ended = time.UnixMilli(ended.Int64)
	}
	return &r, nil
}

// LastRun returns the most recent run of a service, or ErrNotFound.
func (s *DB) LastRun(ctx context.Context, service string) (*Run, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM runs WHERE service = ? ORDER BY id DESC LIMIT 1`, service).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetRun(ctx, id)
}

// Events returns a run's report lines in order.
func (s *DB) Events(ctx context.Context, runID int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT at, kind, src_id, name, detail FROM events WHERE run_id = ? ORDER BY rowid`, runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&at, &e.Kind, &e.SrcID, &e.Name, &e.Detail); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at)
		out = append(out, e)
	}
	return out, rows.Err()
}
