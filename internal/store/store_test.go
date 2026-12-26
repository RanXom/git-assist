package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "assistant.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

var t0 = time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

func newRun(id, key string, status Status) *Run {
	ts := FormatTime(t0)
	return &Run{
		ID:              id,
		IdempotencyKey:  key,
		RepoPath:        "/tmp/demo-repo",
		Branch:          "main",
		Status:          status,
		DiffFingerprint: "fp-" + id,
		DiffJSON:        `{"repo":"local/demo"}`,
		CreatedAt:       ts,
		UpdatedAt:       ts,
	}
}

func mustInsert(t *testing.T, st *Store, r *Run) {
	t.Helper()
	ok, err := st.InsertRun(context.Background(), r)
	if err != nil || !ok {
		t.Fatalf("InsertRun(%s): ok=%v err=%v", r.ID, ok, err)
	}
}

func TestOpenMigrateAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sub", "assistant.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	mustInsert(t, st, newRun("run-1", "key-1", StatusCollected))
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: migrations must be idempotent and data must persist.
	st2, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	got, err := st2.GetRun(ctx, "run-1")
	if err != nil {
		t.Fatalf("GetRun after reopen: %v", err)
	}
	if got.Status != StatusCollected || got.IdempotencyKey != "key-1" || got.Branch != "main" {
		t.Fatalf("unexpected run: %+v", got)
	}
	if err := st2.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestInsertIdempotencyAndList(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)

	r1 := newRun("run-1", "same-key", StatusCollected)
	mustInsert(t, st, r1)

	dup := newRun("run-2", "same-key", StatusCollected)
	ok, err := st.InsertRun(ctx, dup)
	if err != nil {
		t.Fatalf("insert dup: %v", err)
	}
	if ok {
		t.Fatal("duplicate idempotency key must not insert")
	}
	byKey, err := st.GetRunByIdempotencyKey(ctx, "same-key")
	if err != nil || byKey.ID != "run-1" {
		t.Fatalf("GetRunByIdempotencyKey = %+v, %v", byKey, err)
	}

	mustInsert(t, st, newRun("run-3", "key-3", StatusPendingApproval))
	if _, err := st.GetRun(ctx, "nope"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("GetRun unknown err = %v", err)
	}
	if _, err := st.GetRunByIdempotencyKey(ctx, "nope"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("GetRunByIdempotencyKey unknown err = %v", err)
	}

	all, err := st.ListRuns(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].ID != "run-3" || all[1].ID != "run-1" {
		t.Fatalf("ListRuns order = %v", ids(all))
	}
	pending, err := st.ListRuns(ctx, StatusPendingApproval, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != "run-3" {
		t.Fatalf("filtered runs = %v", ids(pending))
	}
	limited, err := st.ListRuns(ctx, "", 1)
	if err != nil || len(limited) != 1 {
		t.Fatalf("limit ignored: %v %v", ids(limited), err)
	}
}

func ids(runs []Run) []string {
	out := make([]string, len(runs))
	for i, r := range runs {
		out[i] = r.ID
	}
	return out
}

func TestRecordApprovalAndEvents(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	mustInsert(t, st, newRun("r1", "k1", StatusPendingApproval))

	run, err := st.RecordApproval(ctx, "r1", EventApprove, "feat: msg", "alice", "looks good", t0.Add(time.Minute))
	if err != nil {
		t.Fatalf("RecordApproval: %v", err)
	}
	if run.Status != StatusApproved || run.FinalCommitMessage == nil || *run.FinalCommitMessage != "feat: msg" {
		t.Fatalf("run after approve = %+v", run)
	}
	if run.UpdatedAt != FormatTime(t0.Add(time.Minute)) {
		t.Errorf("UpdatedAt = %q", run.UpdatedAt)
	}
	events, err := st.ListEvents(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Action != EventApprove || events[0].Actor != "alice" || events[0].Note == nil || *events[0].Note != "looks good" {
		t.Fatalf("events = %+v", events)
	}

	// Approving again is an invalid transition.
	_, err = st.RecordApproval(ctx, "r1", EventApprove, "x", "bob", "", t0)
	var ise *InvalidStateError
	if !errors.As(err, &ise) || ise.Status != StatusApproved {
		t.Fatalf("second approve err = %v", err)
	}

	// Edit-and-approve path.
	mustInsert(t, st, newRun("r2", "k2", StatusPendingApproval))
	run2, err := st.RecordApproval(ctx, "r2", EventEditAndApprove, "edited", "bob", "", t0)
	if err != nil {
		t.Fatalf("RecordApproval edit: %v", err)
	}
	if run2.Status != StatusEdited || run2.FinalCommitMessage == nil || *run2.FinalCommitMessage != "edited" {
		t.Fatalf("run2 = %+v", run2)
	}
	ev2, _ := st.ListEvents(ctx, "r2")
	if len(ev2) != 1 || ev2[0].Action != EventEditAndApprove || ev2[0].Note != nil {
		t.Fatalf("events2 = %+v", ev2)
	}

	// Unknown run.
	if _, err := st.RecordApproval(ctx, "missing", EventApprove, "x", "a", "", t0); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("unknown approve err = %v", err)
	}
	// Bad action.
	if _, err := st.RecordApproval(ctx, "r1", "APPROVE_MAYBE", "x", "a", "", t0); err == nil {
		t.Fatal("expected invalid action error")
	}
}

func TestRejectionIsTerminal(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)

	mustInsert(t, st, newRun("r1", "k1", StatusPendingApproval))
	run, err := st.RecordRejection(ctx, "r1", "carol", "not ready", t0.Add(time.Minute))
	if err != nil {
		t.Fatalf("RecordRejection: %v", err)
	}
	if run.Status != StatusRejected {
		t.Fatalf("status = %q", run.Status)
	}
	events, _ := st.ListEvents(ctx, "r1")
	if len(events) != 1 || events[0].Action != EventReject || events[0].Actor != "carol" || events[0].Note == nil || *events[0].Note != "not ready" {
		t.Fatalf("events = %+v", events)
	}

	var ise *InvalidStateError
	if _, err := st.RecordRejection(ctx, "r1", "carol", "again", t0); !errors.As(err, &ise) || ise.Status != StatusRejected {
		t.Fatalf("second reject err = %v", err)
	}
	if _, err := st.RecordApproval(ctx, "r1", EventApprove, "x", "carol", "", t0); !errors.As(err, &ise) || ise.Status != StatusRejected {
		t.Fatalf("approve after reject err = %v", err)
	}
	if _, _, err := st.AcquireExecution(ctx, "r1", t0); !errors.As(err, &ise) {
		t.Fatalf("acquire after reject err = %v", err)
	}

	// Cannot reject a run that was never pending.
	mustInsert(t, st, newRun("r2", "k2", StatusCollected))
	if _, err := st.RecordRejection(ctx, "r2", "carol", "", t0); !errors.As(err, &ise) {
		t.Fatalf("reject collected err = %v", err)
	}
	if _, err := st.RecordRejection(ctx, "missing", "carol", "", t0); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("reject unknown err = %v", err)
	}
}

func TestExecutionClaimLifecycle(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)

	// Pending run cannot be claimed.
	mustInsert(t, st, newRun("pending", "kp", StatusPendingApproval))
	var ise *InvalidStateError
	if _, _, err := st.AcquireExecution(ctx, "pending", t0); !errors.As(err, &ise) {
		t.Fatalf("acquire pending err = %v", err)
	}

	mustInsert(t, st, newRun("r1", "k1", StatusApproved))
	run, claimed, err := st.AcquireExecution(ctx, "r1", t0)
	if err != nil || !claimed || run.ExecLock == nil {
		t.Fatalf("AcquireExecution: claimed=%v err=%v run=%+v", claimed, err, run)
	}
	// Second claim while the lock is fresh is rejected.
	if _, claimed, err := st.AcquireExecution(ctx, "r1", t0.Add(time.Second)); !errors.Is(err, ErrExecutionInProgress) || claimed {
		t.Fatalf("second acquire: claimed=%v err=%v", claimed, err)
	}

	pr := "https://github.com/acme/demo/pull/9"
	note := "push failed: no remote"
	done, err := st.CompleteExecution(ctx, "r1", "chore/daily-update-20261226-abc1234", "deadbeef", &pr, "feat: msg", &note, t0.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("CompleteExecution: %v", err)
	}
	if done.Status != StatusCommitted || done.CommitSHA == nil || *done.CommitSHA != "deadbeef" {
		t.Fatalf("completed run = %+v", done)
	}
	if done.Branch != "chore/daily-update-20261226-abc1234" {
		t.Errorf("branch = %q, want commit branch", done.Branch)
	}
	if done.PRURL == nil || *done.PRURL != pr || done.ErrorMessage == nil || *done.ErrorMessage != note {
		t.Errorf("outcome fields wrong: %+v", done)
	}
	if done.ExecLock != nil {
		t.Error("exec lock not cleared")
	}

	// Replay after commit: claimed=false, no error, run returned.
	replay, claimed, err := st.AcquireExecution(ctx, "r1", t0.Add(3*time.Minute))
	if err != nil || claimed || replay.Status != StatusCommitted {
		t.Fatalf("replay acquire: claimed=%v err=%v status=%v", claimed, err, replay.Status)
	}
	// Complete/Fail after completion must not change terminal state.
	if _, err := st.FailExecution(ctx, "r1", "late failure", t0); err != nil {
		t.Fatalf("late FailExecution err = %v", err)
	}
	after, _ := st.GetRun(ctx, "r1")
	if after.Status != StatusCommitted {
		t.Fatalf("COMMITTED was overwritten: %q", after.Status)
	}
}

func TestExecutionFailureAndStaleLock(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)

	mustInsert(t, st, newRun("r1", "k1", StatusEdited))
	if _, claimed, err := st.AcquireExecution(ctx, "r1", t0); err != nil || !claimed {
		t.Fatalf("acquire: claimed=%v err=%v", claimed, err)
	}
	failed, err := st.FailExecution(ctx, "r1", "branch already exists", t0.Add(time.Second))
	if err != nil {
		t.Fatalf("FailExecution: %v", err)
	}
	if failed.Status != StatusFailed || failed.ErrorMessage == nil || *failed.ErrorMessage != "branch already exists" || failed.ExecLock != nil {
		t.Fatalf("failed run = %+v", failed)
	}
	var ise *InvalidStateError
	if _, _, err := st.AcquireExecution(ctx, "r1", t0.Add(2*time.Second)); !errors.As(err, &ise) {
		t.Fatalf("acquire failed run err = %v", err)
	}

	// Stale lock takeover.
	mustInsert(t, st, newRun("r2", "k2", StatusApproved))
	if _, claimed, err := st.AcquireExecution(ctx, "r2", t0); err != nil || !claimed {
		t.Fatalf("acquire r2: %v %v", claimed, err)
	}
	if _, claimed, err := st.AcquireExecution(ctx, "r2", t0.Add(ExecutionLockStale+time.Second)); err != nil || !claimed {
		t.Fatalf("stale lock not taken over: claimed=%v err=%v", claimed, err)
	}
}

func TestSavePrepareState(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)

	mustInsert(t, st, newRun("r1", "k1", StatusCollected))
	r, _ := st.GetRun(ctx, "r1")
	r.Status = StatusScanned
	r.DiffJSON = `{"redacted":true}`
	r.UpdatedAt = FormatTime(t0.Add(time.Second))
	if err := st.SavePrepareState(ctx, r); err != nil {
		t.Fatalf("SavePrepareState scanned: %v", err)
	}
	r.Status = StatusPendingApproval
	r.DraftJSON = `{"commit_message":"x"}`
	if err := st.SavePrepareState(ctx, r); err != nil {
		t.Fatalf("SavePrepareState pending: %v", err)
	}
	got, _ := st.GetRun(ctx, "r1")
	if got.Status != StatusPendingApproval || got.DiffJSON != `{"redacted":true}` || got.DraftJSON != `{"commit_message":"x"}` {
		t.Fatalf("run = %+v", got)
	}
	// Further prepare-stage updates are refused once pending.
	if err := st.SavePrepareState(ctx, r); err == nil {
		t.Fatal("expected InvalidStateError for pending run")
	}

	// FAILED runs (e.g. a failed execution or crashed prepare) can be reset by
	// re-preparing the same diff.
	mustInsert(t, st, newRun("r2", "k2", StatusScanned))
	st.FailPrepare(ctx, "r2", "boom", t0.Add(2*time.Second))
	got, _ = st.GetRun(ctx, "r2")
	if got.Status != StatusFailed || got.ErrorMessage == nil || *got.ErrorMessage != "boom" {
		t.Fatalf("after FailPrepare: %+v", got)
	}
	r2, _ := st.GetRun(ctx, "r2")
	r2.Status = StatusScanned
	r2.ErrorMessage = nil
	r2.UpdatedAt = FormatTime(t0.Add(3 * time.Second))
	if err := st.SavePrepareState(ctx, r2); err != nil {
		t.Fatalf("SavePrepareState on FAILED: %v", err)
	}
	got, _ = st.GetRun(ctx, "r2")
	if got.Status != StatusScanned || got.ErrorMessage != nil {
		t.Fatalf("retry reset failed: %+v", got)
	}
}

func TestConcurrentRecordApprovalOnlyOneWins(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	mustInsert(t, st, newRun("r1", "k1", StatusPendingApproval))

	var wg sync.WaitGroup
	results := make([]error, 8)
	for i := 0; i < len(results); i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i] = st.RecordApproval(ctx, "r1", EventApprove, "m", "actor", "", t0)
		}(i)
	}
	wg.Wait()

	success := 0
	invalid := 0
	for _, err := range results {
		switch {
		case err == nil:
			success++
		default:
			var ise *InvalidStateError
			if errors.As(err, &ise) {
				invalid++
			} else {
				t.Errorf("unexpected error: %v", err)
			}
		}
	}
	if success != 1 || invalid != len(results)-1 {
		t.Fatalf("success=%d invalid=%d (want 1 / %d)", success, invalid, len(results)-1)
	}
	events, _ := st.ListEvents(ctx, "r1")
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 event, got %d", len(events))
	}
}

func TestMigrationV2UpgradesLegacyDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")

	// Hand-build a v1 database (schema without mode/commits_json/autopilot_state).
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.ExecContext(ctx, migrationV1); err != nil {
		t.Fatalf("apply v1: %v", err)
	}
	if _, err := raw.ExecContext(ctx, "PRAGMA user_version = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO update_runs (id, idempotency_key, repo_path, branch, status, created_at, updated_at)
		VALUES ('legacy-1', 'legacy-key', '/tmp/r', 'main', 'COMMITTED', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	raw.Close()

	st, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer st.Close()

	var version int
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("user_version = %d, err=%v; want 2", version, err)
	}
	legacy, err := st.GetRun(ctx, "legacy-1")
	if err != nil {
		t.Fatalf("GetRun legacy: %v", err)
	}
	if legacy.Mode != ModeManual {
		t.Errorf("legacy run mode = %q, want manual", legacy.Mode)
	}
	if legacy.CommitsJSON != "" {
		t.Errorf("legacy run commits_json = %q, want empty", legacy.CommitsJSON)
	}
	// New table exists and is usable.
	if a, err := st.GetAutopilotState(ctx, "/tmp/r"); err != nil || a != nil {
		t.Fatalf("autopilot state on upgraded db = %+v, %v", a, err)
	}
	// Reopening is idempotent.
	_ = st.Close()
	st2, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	if _, err := st2.GetRun(ctx, "legacy-1"); err != nil {
		t.Fatalf("GetRun after reopen: %v", err)
	}
}

func TestCompleteAutoRunAndEvents(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)

	ar := newRun("auto-1", "auto-key-1", StatusSummarized)
	ar.Mode = ModeAuto
	mustInsert(t, st, ar)

	commitsJSON := `[{"message":"feat: a","sha":"tipsha","files":["a.txt"]}]`
	errNote := "push failed: no remote"
	done, err := st.CompleteAutoRun(ctx, "auto-1", "main", "tipsha", commitsJSON, "feat: a", "verdict=COMMIT; pushed=origin/autosave/main", &errNote, t0.Add(time.Minute))
	if err != nil {
		t.Fatalf("CompleteAutoRun: %v", err)
	}
	if done.Status != StatusCommitted || done.Mode != ModeAuto {
		t.Fatalf("status=%q mode=%q", done.Status, done.Mode)
	}
	if done.Branch != "main" || done.CommitSHA == nil || *done.CommitSHA != "tipsha" {
		t.Errorf("branch/sha wrong: %+v", done)
	}
	if done.CommitsJSON != commitsJSON {
		t.Errorf("commits_json = %q", done.CommitsJSON)
	}
	if done.FinalCommitMessage == nil || *done.FinalCommitMessage != "feat: a" {
		t.Errorf("final message = %v", done.FinalCommitMessage)
	}
	if done.ErrorMessage == nil || *done.ErrorMessage != errNote {
		t.Errorf("error note = %v", done.ErrorMessage)
	}
	events, err := st.ListEvents(ctx, "auto-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Action != EventAutoCommit || events[0].Actor != "autopilot" {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Note == nil || !strings.Contains(*events[0].Note, "verdict=COMMIT") {
		t.Errorf("event note = %v", events[0].Note)
	}

	// A manual run can never be completed through the auto path.
	mustInsert(t, st, newRun("manual-1", "manual-key-1", StatusSummarized))
	var ise *InvalidStateError
	if _, err := st.CompleteAutoRun(ctx, "manual-1", "main", "x", "[]", "m", "", nil, t0); !errors.As(err, &ise) {
		t.Fatalf("manual run auto-complete err = %v, want InvalidStateError", err)
	}
	// Unknown run.
	if _, err := st.CompleteAutoRun(ctx, "nope", "main", "x", "[]", "m", "", nil, t0); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("unknown run err = %v", err)
	}
}

func TestFailAutoRunAndPrepareReset(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)

	ar := newRun("auto-1", "auto-key-1", StatusSummarized)
	ar.Mode = ModeAuto
	ar.CommitsJSON = `[{"message":"stale"}]`
	mustInsert(t, st, ar)

	st.FailAutoRun(ctx, "auto-1", "git commit failed", t0.Add(time.Second))
	failed, _ := st.GetRun(ctx, "auto-1")
	if failed.Status != StatusFailed || failed.ErrorMessage == nil || *failed.ErrorMessage != "git commit failed" {
		t.Fatalf("after FailAutoRun: %+v", failed)
	}
	// Failing a manual run through the auto path is a no-op.
	mustInsert(t, st, newRun("manual-1", "manual-key-1", StatusSummarized))
	st.FailAutoRun(ctx, "manual-1", "x", t0)
	if m, _ := st.GetRun(ctx, "manual-1"); m.Status != StatusSummarized {
		t.Errorf("manual run changed by FailAutoRun: %q", m.Status)
	}

	// Re-preparing the FAILED auto run resets outcome fields (including commits_json).
	failed.Status = StatusScanned
	failed.DiffJSON = `{"fresh":true}`
	failed.UpdatedAt = FormatTime(t0.Add(2 * time.Second))
	if err := st.SavePrepareState(ctx, failed); err != nil {
		t.Fatalf("SavePrepareState on failed auto run: %v", err)
	}
	got, _ := st.GetRun(ctx, "auto-1")
	if got.Status != StatusScanned || got.ErrorMessage != nil || got.CommitsJSON != "" || got.Mode != ModeAuto {
		t.Fatalf("after reset: %+v", got)
	}

	// FailAutoRun never overwrites a COMMITTED auto run.
	done := newRun("auto-2", "auto-key-2", StatusSummarized)
	done.Mode = ModeAuto
	mustInsert(t, st, done)
	if _, err := st.CompleteAutoRun(ctx, "auto-2", "main", "sha", "[]", "msg", "", nil, t0); err != nil {
		t.Fatal(err)
	}
	st.FailAutoRun(ctx, "auto-2", "late", t0.Add(time.Second))
	if c, _ := st.GetRun(ctx, "auto-2"); c.Status != StatusCommitted {
		t.Errorf("COMMITTED auto run overwritten: %q", c.Status)
	}
}

func TestAutopilotStateRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)

	if got, err := st.GetAutopilotState(ctx, "/tmp/demo"); err != nil || got != nil {
		t.Fatalf("missing state = %+v, %v; want nil, nil", got, err)
	}

	want := &AutopilotState{
		RepoPath:             "/tmp/demo",
		Paused:               true,
		LastTickAt:           FormatTime(t0),
		LastFingerprint:      "fp-1",
		StableSince:          FormatTime(t0.Add(-time.Minute)),
		CyclesSeen:           3,
		WaitStreak:           2,
		LastVerdict:          "WAIT",
		LastReason:           "checks failing",
		LastError:            "boom",
		LastRunID:            "run-1",
		LastCommitSHA:        "abc1234",
		LastCommitAt:         FormatTime(t0.Add(-time.Hour)),
		EscalatedFingerprint: "fp-esc",
		UpdatedAt:            FormatTime(t0),
	}
	if err := st.SaveAutopilotState(ctx, want); err != nil {
		t.Fatalf("SaveAutopilotState: %v", err)
	}
	got, err := st.GetAutopilotState(ctx, "/tmp/demo")
	if err != nil || got == nil {
		t.Fatalf("GetAutopilotState: %+v, %v", got, err)
	}
	if *got != *want {
		t.Fatalf("state mismatch:\n got=%+v\nwant=%+v", *got, *want)
	}

	// Upsert path: pause flag flips.
	want.Paused = false
	want.LastVerdict = "IDLE"
	if err := st.SaveAutopilotState(ctx, want); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	got, _ = st.GetAutopilotState(ctx, "/tmp/demo")
	if got.Paused || got.LastVerdict != "IDLE" {
		t.Fatalf("upsert not applied: %+v", got)
	}

	// A second repo is independent.
	other := &AutopilotState{RepoPath: "/tmp/other", UpdatedAt: FormatTime(t0)}
	if err := st.SaveAutopilotState(ctx, other); err != nil {
		t.Fatal(err)
	}
	if a, _ := st.GetAutopilotState(ctx, "/tmp/demo"); a == nil || a.RepoPath != "/tmp/demo" {
		t.Errorf("first repo state lost: %+v", a)
	}
}
