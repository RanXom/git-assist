package store

import (
	"context"
	"errors"
	"path/filepath"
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
	r2.UpdatedAt = FormatTime(t0.Add(3*time.Second))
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
