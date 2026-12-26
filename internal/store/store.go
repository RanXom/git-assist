// Package store persists runs, approval events and the enforced state machine
// in SQLite (pure-Go modernc.org/sqlite driver, WAL mode).
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"git-assist/internal/schema"
)

// Run statuses.
type Status string

const (
	StatusCollected       Status = "COLLECTED"
	StatusScanned         Status = "SCANNED"
	StatusSummarized      Status = "SUMMARIZED"
	StatusPendingApproval Status = "PENDING_APPROVAL"
	StatusApproved        Status = "APPROVED"
	StatusEdited          Status = "EDITED"
	StatusRejected        Status = "REJECTED"
	StatusCommitted       Status = "COMMITTED"
	StatusFailed          Status = "FAILED"
)

// Approval event actions.
const (
	EventApprove        = "APPROVE"
	EventEditAndApprove = "EDIT_AND_APPROVE"
	EventReject         = "REJECT"
	// EventAutoCommit records an autonomous autopilot commit (no human gate).
	EventAutoCommit = "AUTO_COMMIT"
)

// Run modes.
const (
	ModeManual = "manual"
	ModeAuto   = "auto"
)

// ExecutionLockStale is how long an execution claim may sit before another
// process may take it over (covers a crashed approve command).
const ExecutionLockStale = 5 * time.Minute

// TimeLayout is ISO-8601 UTC with millisecond precision.
const TimeLayout = "2006-01-02T15:04:05.000Z"

// FormatTime renders t in the canonical DB/JSON timestamp format.
func FormatTime(t time.Time) string { return t.UTC().Format(TimeLayout) }

// IsValid reports whether s is a known status.
func (s Status) IsValid() bool {
	switch s {
	case StatusCollected, StatusScanned, StatusSummarized, StatusPendingApproval,
		StatusApproved, StatusEdited, StatusRejected, StatusCommitted, StatusFailed:
		return true
	}
	return false
}

// Terminal reports whether no further transitions are allowed.
func (s Status) Terminal() bool {
	return s == StatusRejected || s == StatusCommitted
}

// Errors returned by the store.
var (
	ErrRunNotFound         = errors.New("run not found")
	ErrExecutionInProgress = errors.New("run execution already in progress")
)

// InvalidStateError is returned when a state transition is not allowed.
type InvalidStateError struct {
	RunID  string
	Status Status
	Action string
}

func (e *InvalidStateError) Error() string {
	return fmt.Sprintf("run %s is %s; cannot %s", e.RunID, e.Status, e.Action)
}

// Run mirrors one row of update_runs.
type Run struct {
	ID                 string  `json:"id"`
	IdempotencyKey     string  `json:"idempotency_key"`
	RepoPath           string  `json:"repo_path"`
	Branch             string  `json:"branch"`
	Status             Status  `json:"status"`
	DiffFingerprint    string  `json:"-"`
	Staged             bool    `json:"staged"`
	DiffJSON           string  `json:"-"`
	VerificationJSON   string  `json:"-"`
	DraftJSON          string  `json:"-"`
	FinalCommitMessage *string `json:"final_commit_message"`
	CommitSHA          *string `json:"commit_sha"`
	PRURL              *string `json:"pr_url"`
	ErrorMessage       *string `json:"error_message"`
	ExecLock           *string `json:"-"`
	CreatedAt          string  `json:"created_at"`
	UpdatedAt          string  `json:"updated_at"`
	Mode               string  `json:"mode"` // manual | auto
	CommitsJSON        string  `json:"-"`
}

// ApprovalEvent mirrors one row of approval_events.
type ApprovalEvent struct {
	ID        int64   `json:"id"`
	RunID     string  `json:"run_id"`
	Action    string  `json:"action"`
	Actor     string  `json:"actor"`
	Note      *string `json:"note"`
	CreatedAt string  `json:"created_at"`
}

// DiffPayload returns the parsed (already redacted) diff, or nil if absent.
func (r *Run) DiffPayload() (*schema.DiffPayload, error) {
	if strings.TrimSpace(r.DiffJSON) == "" || r.DiffJSON == "null" {
		return nil, nil
	}
	var p schema.DiffPayload
	if err := json.Unmarshal([]byte(r.DiffJSON), &p); err != nil {
		return nil, fmt.Errorf("run %s: invalid diff_json: %w", r.ID, err)
	}
	return &p, nil
}

// Verification returns the parsed verification report, or nil if absent.
func (r *Run) Verification() (*schema.VerificationReport, error) {
	if strings.TrimSpace(r.VerificationJSON) == "" || r.VerificationJSON == "null" {
		return nil, nil
	}
	var v schema.VerificationReport
	if err := json.Unmarshal([]byte(r.VerificationJSON), &v); err != nil {
		return nil, fmt.Errorf("run %s: invalid verification_json: %w", r.ID, err)
	}
	if v.RedactedPaths == nil {
		v.RedactedPaths = []string{}
	}
	return &v, nil
}

// Draft returns the parsed draft, or nil if absent.
func (r *Run) Draft() (*schema.UpdateDraft, error) {
	if strings.TrimSpace(r.DraftJSON) == "" || r.DraftJSON == "null" {
		return nil, nil
	}
	var d schema.UpdateDraft
	if err := json.Unmarshal([]byte(r.DraftJSON), &d); err != nil {
		return nil, fmt.Errorf("run %s: invalid draft_json: %w", r.ID, err)
	}
	return &d, nil
}

// Store wraps the SQLite database handle. A single connection is used per
// process; cross-process access is coordinated with WAL + busy_timeout.
type Store struct {
	db *sql.DB
}

// Open opens (creating if necessary) the SQLite database at path and applies
// migrations. Use ":memory:" for tests.
func Open(ctx context.Context, path string) (*Store, error) {
	var dsn string
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	} else {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve db path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
		dsn = "file:" + filepath.ToSlash(abs) +
			"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	ctxPing, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctxPing); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

// Ping verifies the database is reachable.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

const migrationV1 = `
CREATE TABLE IF NOT EXISTS update_runs (
  id TEXT PRIMARY KEY,
  idempotency_key TEXT NOT NULL UNIQUE,
  repo_path TEXT NOT NULL,
  branch TEXT NOT NULL,
  status TEXT NOT NULL,
  diff_fingerprint TEXT NOT NULL DEFAULT '',
  staged INTEGER NOT NULL DEFAULT 0,
  diff_json TEXT NOT NULL DEFAULT '',
  verification_json TEXT NOT NULL DEFAULT '',
  draft_json TEXT NOT NULL DEFAULT '',
  final_commit_message TEXT,
  commit_sha TEXT,
  pr_url TEXT,
  error_message TEXT,
  exec_lock TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_update_runs_status ON update_runs(status);
CREATE INDEX IF NOT EXISTS idx_update_runs_created ON update_runs(created_at);
CREATE TABLE IF NOT EXISTS approval_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id TEXT NOT NULL REFERENCES update_runs(id),
  action TEXT NOT NULL,
  actor TEXT NOT NULL,
  note TEXT,
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_approval_events_run ON approval_events(run_id);
`

// migrationV2 adds autopilot support: run mode, multi-commit details and the
// per-repository autopilot state table.
const migrationV2 = `
ALTER TABLE update_runs ADD COLUMN mode TEXT NOT NULL DEFAULT 'manual';
ALTER TABLE update_runs ADD COLUMN commits_json TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_update_runs_mode ON update_runs(mode);
CREATE TABLE IF NOT EXISTS autopilot_state (
  repo_path TEXT PRIMARY KEY,
  paused INTEGER NOT NULL DEFAULT 0,
  last_tick_at TEXT NOT NULL DEFAULT '',
  last_fingerprint TEXT NOT NULL DEFAULT '',
  stable_since TEXT NOT NULL DEFAULT '',
  cycles_seen INTEGER NOT NULL DEFAULT 0,
  wait_streak INTEGER NOT NULL DEFAULT 0,
  last_verdict TEXT NOT NULL DEFAULT '',
  last_reason TEXT NOT NULL DEFAULT '',
  last_error TEXT NOT NULL DEFAULT '',
  last_run_id TEXT NOT NULL DEFAULT '',
  last_commit_sha TEXT NOT NULL DEFAULT '',
  last_commit_at TEXT NOT NULL DEFAULT '',
  escalated_fingerprint TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
`

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	apply := func(v int, sqlText string) error {
		if version >= v {
			return nil
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, sqlText); err != nil {
			return fmt.Errorf("apply migration v%d: %w", v, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
			return fmt.Errorf("set schema version %d: %w", v, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		version = v
		return nil
	}
	if err := apply(1, migrationV1); err != nil {
		return err
	}
	return apply(2, migrationV2)
}

func nullStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func ptrStr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

const runColumns = `id, idempotency_key, repo_path, branch, status, diff_fingerprint, staged,
	diff_json, verification_json, draft_json, final_commit_message, commit_sha, pr_url,
	error_message, exec_lock, created_at, updated_at, mode, commits_json`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRun(sc rowScanner) (*Run, error) {
	var r Run
	var staged int
	var status string
	var finalMsg, commitSHA, prURL, errMsg, execLock sql.NullString
	err := sc.Scan(&r.ID, &r.IdempotencyKey, &r.RepoPath, &r.Branch, &status, &r.DiffFingerprint, &staged,
		&r.DiffJSON, &r.VerificationJSON, &r.DraftJSON, &finalMsg, &commitSHA, &prURL,
		&errMsg, &execLock, &r.CreatedAt, &r.UpdatedAt, &r.Mode, &r.CommitsJSON)
	if err != nil {
		return nil, err
	}
	r.Status = Status(status)
	r.Staged = staged != 0
	if r.Mode == "" {
		r.Mode = ModeManual
	}
	r.FinalCommitMessage = ptrStr(finalMsg)
	r.CommitSHA = ptrStr(commitSHA)
	r.PRURL = ptrStr(prURL)
	r.ErrorMessage = ptrStr(errMsg)
	r.ExecLock = ptrStr(execLock)
	return &r, nil
}

// InsertRun inserts r unless a run with the same idempotency key already
// exists. It reports whether the row was inserted.
func (s *Store) InsertRun(ctx context.Context, r *Run) (bool, error) {
	mode := r.Mode
	if mode == "" {
		mode = ModeManual
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO update_runs (id, idempotency_key, repo_path, branch, status, diff_fingerprint, staged,
			diff_json, verification_json, draft_json, final_commit_message, commit_sha, pr_url,
			error_message, exec_lock, created_at, updated_at, mode, commits_json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(idempotency_key) DO NOTHING`,
		r.ID, r.IdempotencyKey, r.RepoPath, r.Branch, string(r.Status), r.DiffFingerprint, boolInt(r.Staged),
		r.DiffJSON, r.VerificationJSON, r.DraftJSON, nullStr(r.FinalCommitMessage), nullStr(r.CommitSHA),
		nullStr(r.PRURL), nullStr(r.ErrorMessage), nullStr(r.ExecLock), r.CreatedAt, r.UpdatedAt,
		mode, r.CommitsJSON)
	if err != nil {
		return false, fmt.Errorf("insert run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// GetRun loads a run by id.
func (s *Store) GetRun(ctx context.Context, id string) (*Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM update_runs WHERE id = ?`, id)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRunNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get run: %w", err)
	}
	return r, nil
}

// GetRunByIdempotencyKey loads a run by its idempotency key.
func (s *Store) GetRunByIdempotencyKey(ctx context.Context, key string) (*Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM update_runs WHERE idempotency_key = ?`, key)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRunNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get run by key: %w", err)
	}
	return r, nil
}

// ListRuns lists runs newest first, optionally filtered by status.
func (s *Store) ListRuns(ctx context.Context, status Status, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 100
	}
	var (
		rows *sql.Rows
		err  error
	)
	if status == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+runColumns+` FROM update_runs ORDER BY rowid DESC LIMIT ?`, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+runColumns+` FROM update_runs WHERE status = ? ORDER BY rowid DESC LIMIT ?`, string(status), limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// SavePrepareState updates the mutable prepare-stage fields of a run. It is
// only allowed while the run is in a prepare state (or FAILED, for retry).
func (s *Store) SavePrepareState(ctx context.Context, r *Run) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE update_runs SET
			status = ?, branch = ?, repo_path = ?, staged = ?, diff_fingerprint = ?,
			diff_json = ?, verification_json = ?, draft_json = ?,
			final_commit_message = NULL, commit_sha = NULL, pr_url = NULL,
			error_message = NULL, exec_lock = NULL, commits_json = '', updated_at = ?
		WHERE id = ? AND status IN ('COLLECTED','SCANNED','SUMMARIZED','FAILED')`,
		string(r.Status), r.Branch, r.RepoPath, boolInt(r.Staged), r.DiffFingerprint,
		r.DiffJSON, r.VerificationJSON, r.DraftJSON, r.UpdatedAt, r.ID)
	if err != nil {
		return fmt.Errorf("save prepare state: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		cur, gerr := s.GetRun(ctx, r.ID)
		if gerr != nil {
			return gerr
		}
		return &InvalidStateError{RunID: r.ID, Status: cur.Status, Action: "update prepare state"}
	}
	return nil
}

// RecordApproval atomically transitions PENDING_APPROVAL -> APPROVED or EDITED
// and records the approval event.
func (s *Store) RecordApproval(ctx context.Context, runID, action, finalMessage, actor, note string, now time.Time) (*Run, error) {
	var newStatus Status
	switch action {
	case EventApprove:
		newStatus = StatusApproved
	case EventEditAndApprove:
		newStatus = StatusEdited
	default:
		return nil, fmt.Errorf("invalid approval action %q", action)
	}
	ts := FormatTime(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	cur, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+runColumns+` FROM update_runs WHERE id = ?`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRunNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if cur.Status != StatusPendingApproval {
		return nil, &InvalidStateError{RunID: runID, Status: cur.Status, Action: "approve"}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE update_runs SET status = ?, final_commit_message = ?, updated_at = ?
		WHERE id = ? AND status = 'PENDING_APPROVAL'`,
		string(newStatus), finalMessage, ts, runID)
	if err != nil {
		return nil, fmt.Errorf("update run: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, &InvalidStateError{RunID: runID, Status: cur.Status, Action: "approve"}
	}
	var noteArg any
	if strings.TrimSpace(note) != "" {
		noteArg = note
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO approval_events (run_id, action, actor, note, created_at) VALUES (?,?,?,?,?)`,
		runID, action, actor, noteArg, ts); err != nil {
		return nil, fmt.Errorf("insert approval event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetRun(ctx, runID)
}

// RecordRejection atomically transitions PENDING_APPROVAL -> REJECTED and
// records the rejection event.
func (s *Store) RecordRejection(ctx context.Context, runID, actor, note string, now time.Time) (*Run, error) {
	ts := FormatTime(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	cur, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+runColumns+` FROM update_runs WHERE id = ?`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRunNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	if cur.Status != StatusPendingApproval {
		return nil, &InvalidStateError{RunID: runID, Status: cur.Status, Action: "reject"}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE update_runs SET status = 'REJECTED', updated_at = ?
		WHERE id = ? AND status = 'PENDING_APPROVAL'`, ts, runID)
	if err != nil {
		return nil, fmt.Errorf("update run: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, &InvalidStateError{RunID: runID, Status: cur.Status, Action: "reject"}
	}
	var noteArg any
	if strings.TrimSpace(note) != "" {
		noteArg = note
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO approval_events (run_id, action, actor, note, created_at) VALUES (?,?,?,?,?)`,
		runID, EventReject, actor, noteArg, ts); err != nil {
		return nil, fmt.Errorf("insert approval event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetRun(ctx, runID)
}

// AcquireExecution claims the right to execute an approved run. It returns
// the current run and claimed=true on success. When claimed=false the run is
// either already COMMITTED (idempotent replay) or locked by another process
// (ErrExecutionInProgress); a stale lock (older than ExecutionLockStale) may
// be taken over.
func (s *Store) AcquireExecution(ctx context.Context, runID string, now time.Time) (*Run, bool, error) {
	ts := FormatTime(now)
	cutoff := FormatTime(now.Add(-ExecutionLockStale))
	res, err := s.db.ExecContext(ctx, `
		UPDATE update_runs SET exec_lock = ?, updated_at = ?
		WHERE id = ? AND status IN ('APPROVED','EDITED')
		  AND (exec_lock IS NULL OR exec_lock = '' OR exec_lock < ?)`,
		ts, ts, runID, cutoff)
	if err != nil {
		return nil, false, fmt.Errorf("acquire execution: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		r, err := s.GetRun(ctx, runID)
		if err != nil {
			return nil, false, err
		}
		return r, true, nil
	}
	r, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, false, err
	}
	if r.Status == StatusCommitted {
		return r, false, nil
	}
	if r.ExecLock != nil && *r.ExecLock != "" {
		return r, false, ErrExecutionInProgress
	}
	return r, false, &InvalidStateError{RunID: runID, Status: r.Status, Action: "execute"}
}

// CompleteExecution records a successful commit (optionally with a note about
// a failed push/PR) and transitions the run to COMMITTED. The run's branch is
// updated to the branch the commit actually landed on.
func (s *Store) CompleteExecution(ctx context.Context, runID, branch, commitSHA string, prURL *string, finalMessage string, errNote *string, now time.Time) (*Run, error) {
	ts := FormatTime(now)
	res, err := s.db.ExecContext(ctx, `
		UPDATE update_runs SET status = 'COMMITTED', branch = ?, commit_sha = ?, pr_url = ?,
			error_message = ?, final_commit_message = ?, exec_lock = NULL, updated_at = ?
		WHERE id = ? AND exec_lock IS NOT NULL`,
		branch, commitSHA, nullStr(prURL), nullStr(errNote), finalMessage, ts, runID)
	if err != nil {
		return nil, fmt.Errorf("complete execution: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		cur, gerr := s.GetRun(ctx, runID)
		if gerr != nil {
			return nil, gerr
		}
		return nil, &InvalidStateError{RunID: runID, Status: cur.Status, Action: "complete execution"}
	}
	return s.GetRun(ctx, runID)
}

// FailExecution marks a claimed run as FAILED (nothing was committed).
func (s *Store) FailExecution(ctx context.Context, runID, errMsg string, now time.Time) (*Run, error) {
	ts := FormatTime(now)
	if _, err := s.db.ExecContext(ctx, `
		UPDATE update_runs SET status = 'FAILED', error_message = ?, exec_lock = NULL, updated_at = ?
		WHERE id = ? AND exec_lock IS NOT NULL`, errMsg, ts, runID); err != nil {
		return nil, fmt.Errorf("fail execution: %w", err)
	}
	return s.GetRun(ctx, runID)
}

// FailPrepare marks an in-progress prepare stage as FAILED.
func (s *Store) FailPrepare(ctx context.Context, runID, errMsg string, now time.Time) {
	_, _ = s.db.ExecContext(ctx, `
		UPDATE update_runs SET status = 'FAILED', error_message = ?, updated_at = ?
		WHERE id = ? AND status IN ('COLLECTED','SCANNED','SUMMARIZED','FAILED')`,
		errMsg, FormatTime(now), runID)
}

// ListEvents returns the audit trail for a run, oldest first.
func (s *Store) ListEvents(ctx context.Context, runID string) ([]ApprovalEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, run_id, action, actor, note, created_at
		FROM approval_events WHERE run_id = ? ORDER BY id ASC`, runID)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()
	out := []ApprovalEvent{}
	for rows.Next() {
		var e ApprovalEvent
		var note sql.NullString
		if err := rows.Scan(&e.ID, &e.RunID, &e.Action, &e.Actor, &note, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Note = ptrStr(note)
		out = append(out, e)
	}
	return out, rows.Err()
}

// CompleteAutoRun records an autonomous autopilot commit: it moves an auto-mode
// run in a prepare state to COMMITTED, stores the list of commits and inserts
// an AUTO_COMMIT audit event (actor "autopilot"). commitSHA is the tip commit.
func (s *Store) CompleteAutoRun(ctx context.Context, runID, branch, commitSHA, commitsJSON, finalMessage, note string, errNote *string, now time.Time) (*Run, error) {
	ts := FormatTime(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		UPDATE update_runs SET status = 'COMMITTED', branch = ?, commit_sha = ?, commits_json = ?,
			final_commit_message = ?, error_message = ?, exec_lock = NULL, updated_at = ?
		WHERE id = ? AND mode = 'auto' AND status IN ('COLLECTED','SCANNED','SUMMARIZED')`,
		branch, commitSHA, commitsJSON, finalMessage, nullStr(errNote), ts, runID)
	if err != nil {
		return nil, fmt.Errorf("complete auto run: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		cur, gerr := scanRun(tx.QueryRowContext(ctx, `SELECT `+runColumns+` FROM update_runs WHERE id = ?`, runID))
		if errors.Is(gerr, sql.ErrNoRows) {
			return nil, ErrRunNotFound
		}
		if gerr != nil {
			return nil, gerr
		}
		return nil, &InvalidStateError{RunID: runID, Status: cur.Status, Action: "complete auto run"}
	}
	var noteArg any
	if strings.TrimSpace(note) != "" {
		noteArg = note
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO approval_events (run_id, action, actor, note, created_at) VALUES (?,?,?,?,?)`,
		runID, EventAutoCommit, "autopilot", noteArg, ts); err != nil {
		return nil, fmt.Errorf("insert auto commit event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetRun(ctx, runID)
}

// FailAutoRun marks an auto-mode run that never reached COMMITTED as FAILED.
func (s *Store) FailAutoRun(ctx context.Context, runID, errMsg string, now time.Time) {
	_, _ = s.db.ExecContext(ctx, `
		UPDATE update_runs SET status = 'FAILED', error_message = ?, updated_at = ?
		WHERE id = ? AND mode = 'auto' AND status IN ('COLLECTED','SCANNED','SUMMARIZED')`,
		errMsg, FormatTime(now), runID)
}

// AutopilotState is the persisted per-repository autopilot state.
type AutopilotState struct {
	RepoPath             string
	Paused               bool
	LastTickAt           string
	LastFingerprint      string
	StableSince          string
	CyclesSeen           int
	WaitStreak           int
	LastVerdict          string
	LastReason           string
	LastError            string
	LastRunID            string
	LastCommitSHA        string
	LastCommitAt         string
	EscalatedFingerprint string
	UpdatedAt            string
}

// GetAutopilotState returns the stored state for repoPath, or (nil, nil) when
// no cycle has ever run for it.
func (s *Store) GetAutopilotState(ctx context.Context, repoPath string) (*AutopilotState, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT repo_path, paused, last_tick_at, last_fingerprint, stable_since, cycles_seen, wait_streak,
			last_verdict, last_reason, last_error, last_run_id, last_commit_sha, last_commit_at,
			escalated_fingerprint, updated_at
		FROM autopilot_state WHERE repo_path = ?`, repoPath)
	var a AutopilotState
	var paused int
	err := row.Scan(&a.RepoPath, &paused, &a.LastTickAt, &a.LastFingerprint, &a.StableSince, &a.CyclesSeen,
		&a.WaitStreak, &a.LastVerdict, &a.LastReason, &a.LastError, &a.LastRunID, &a.LastCommitSHA,
		&a.LastCommitAt, &a.EscalatedFingerprint, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get autopilot state: %w", err)
	}
	a.Paused = paused != 0
	return &a, nil
}

// SaveAutopilotState upserts the autopilot state for a repository.
func (s *Store) SaveAutopilotState(ctx context.Context, a *AutopilotState) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO autopilot_state (
			repo_path, paused, last_tick_at, last_fingerprint, stable_since, cycles_seen, wait_streak,
			last_verdict, last_reason, last_error, last_run_id, last_commit_sha, last_commit_at,
			escalated_fingerprint, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(repo_path) DO UPDATE SET
			paused = excluded.paused,
			last_tick_at = excluded.last_tick_at,
			last_fingerprint = excluded.last_fingerprint,
			stable_since = excluded.stable_since,
			cycles_seen = excluded.cycles_seen,
			wait_streak = excluded.wait_streak,
			last_verdict = excluded.last_verdict,
			last_reason = excluded.last_reason,
			last_error = excluded.last_error,
			last_run_id = excluded.last_run_id,
			last_commit_sha = excluded.last_commit_sha,
			last_commit_at = excluded.last_commit_at,
			escalated_fingerprint = excluded.escalated_fingerprint,
			updated_at = excluded.updated_at`,
		a.RepoPath, boolInt(a.Paused), a.LastTickAt, a.LastFingerprint, a.StableSince, a.CyclesSeen, a.WaitStreak,
		a.LastVerdict, a.LastReason, a.LastError, a.LastRunID, a.LastCommitSHA, a.LastCommitAt,
		a.EscalatedFingerprint, a.UpdatedAt)
	if err != nil {
		return fmt.Errorf("save autopilot state: %w", err)
	}
	return nil
}
