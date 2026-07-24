package io

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"lark-forsaken-mail/internal/db"
)

// ctrlSender is a controllable Sender for broadcast tests. It counts SendText
// calls and, when running in "blocking" mode (entered != nil), signals each
// SendText entry on the entered channel and then blocks on release. That gate
// lets a test drive the worker to a precise point (parked mid-send) and control
// the ordering of StopBroadcasts vs finalize deterministically with channels
// rather than sleeps. SendText returns ctx.Err() so a cancelled bcCtx surfaces
// as a per-recipient failure, exactly as a real sender would.
type ctrlSender struct {
	mu        sync.Mutex
	textCount int

	entered chan string   // non-nil => signal openID then block on release
	release chan struct{} // closed / sent-to by the test to unblock SendText
}

// newCountingSender returns a non-blocking sender that only counts SendText
// calls (used to prove sends did / did not happen).
func newCountingSender() *ctrlSender { return &ctrlSender{} }

// newBlockingSender returns a sender whose SendText signals entered then blocks
// on release, for deterministic linearization ordering.
func newBlockingSender() *ctrlSender {
	return &ctrlSender{entered: make(chan string), release: make(chan struct{})}
}

func (s *ctrlSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.textCount
}

func (s *ctrlSender) SendText(ctx context.Context, openID, _ string) error {
	s.mu.Lock()
	s.textCount++
	s.mu.Unlock()
	if s.entered != nil {
		s.entered <- openID // signal "I'm sending" (blocks until test reads)
		<-s.release         // block until the test releases me
	}
	return ctx.Err()
}

func (s *ctrlSender) SendCard(context.Context, string, string) error         { return nil }
func (s *ctrlSender) SendFile(context.Context, string, string, []byte) error { return nil }

// seedUsers inserts n distinct domain->owner bindings so SelectAllUniqueLarkIDs
// returns n unique recipients, and returns those recipient open_ids.
func seedUsers(t *testing.T, o *IO, n int) []string {
	t.Helper()
	ctx := context.Background()
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		uid := fmt.Sprintf("ou_%d", i)
		dom := fmt.Sprintf("d%d.example.com", i)
		if err := o.db.InsertDomain(ctx, dom, uid); err != nil {
			t.Fatalf("seed InsertDomain(%s): %v", dom, err)
		}
		ids[i] = uid
	}
	return ids
}

// waitForBroadcastStatus polls GetBroadcast until the job reaches want or the
// timeout elapses. Polling the persisted status is the deterministic proof that
// finalize has already run: once the DB shows a terminal status, finalize has
// completed its bcMu-guarded decision. This is used (not sleeps) to establish
// the "finalize ran before Stop" ordering for the done linearization case.
func waitForBroadcastStatus(t *testing.T, o *IO, reqID, want string) db.BroadcastResult {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, err := o.db.GetBroadcast(context.Background(), reqID)
		if err == nil && r.Status == want {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("broadcast %q status = %q (err=%v), want %q within timeout", reqID, r.Status, err, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestStartBroadcastGateClosedRefuses covers requirement 13.6: once the gate is
// closed (StopBroadcasts ran), StartBroadcast returns ErrShuttingDown WITHOUT
// creating a job or issuing an "accepted" receipt, and no send happens.
func TestStartBroadcastGateClosedRefuses(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	seedUsers(t, o, 2) // users exist, to prove none are messaged

	// Close the gate first.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts (initial close) = %v, want nil", err)
	}

	res, err := o.StartBroadcast("req-closed", "hello")
	if !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("StartBroadcast after gate closed err = %v, want ErrShuttingDown", err)
	}
	if res != (db.BroadcastResult{}) {
		t.Fatalf("StartBroadcast after gate closed result = %+v, want zero", res)
	}

	// No job must have been created.
	if _, gerr := o.db.GetBroadcast(context.Background(), "req-closed"); !errors.Is(gerr, db.ErrBroadcastNotFound) {
		t.Fatalf("GetBroadcast after refused start err = %v, want ErrBroadcastNotFound (no job created)", gerr)
	}
	if got := sender.count(); got != 0 {
		t.Fatalf("SendText calls = %d, want 0 when gate closed", got)
	}
}

// TestStartBroadcastAcceptedThenDone covers requirements 13.4/13.11/13.13: a
// fresh StartBroadcast returns {Status:"accepted"}, the worker fans out to every
// unique recipient, and finalize records "done" with sent == number of users.
// Polling to done before StopBroadcasts also exercises the finalize-before-Stop
// linearization case (a Stop arriving after completion legitimately loses).
func TestStartBroadcastAcceptedThenDone(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	users := seedUsers(t, o, 3)

	res, err := o.StartBroadcast("req-done", "hello everyone")
	if err != nil {
		t.Fatalf("StartBroadcast = %v, want nil", err)
	}
	if res.Status != broadcastStatusAccepted || res.RequestID != "req-done" {
		t.Fatalf("StartBroadcast result = %+v, want {RequestID:req-done, Status:accepted}", res)
	}

	got := waitForBroadcastStatus(t, o, "req-done", db.BroadcastStatusDone)
	if got.Sent != len(users) || got.Failed != 0 {
		t.Fatalf("done result sent=%d failed=%d, want sent=%d failed=0", got.Sent, got.Failed, len(users))
	}
	// Total must equal the unique recipient count and, since the loop ran to
	// completion, Sent+Failed must equal Total (P1-1).
	if got.Total != len(users) {
		t.Fatalf("done result total=%d, want %d (unique recipient count, P1-1)", got.Total, len(users))
	}
	if got.Sent+got.Failed != got.Total {
		t.Fatalf("sent+failed=%d != total=%d for an uninterrupted broadcast", got.Sent+got.Failed, got.Total)
	}
	if c := sender.count(); c != len(users) {
		t.Fatalf("SendText calls = %d, want %d (one per unique user)", c, len(users))
	}

	// finalize already ran (status is done); Stop now must NOT change it.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts after done = %v, want nil", err)
	}
	after := waitForBroadcastStatus(t, o, "req-done", db.BroadcastStatusDone)
	if after.Status != db.BroadcastStatusDone {
		t.Fatalf("status after late Stop = %q, want done (Stop arriving after finalize loses)", after.Status)
	}
}

// TestStartBroadcastIdempotentReplayNoResend covers requirements 13.3/13.11: a
// second StartBroadcast for an already-done request_id returns the existing
// terminal BroadcastResult and does NOT resend (SendText count unchanged, no new
// worker launched).
func TestStartBroadcastIdempotentReplayNoResend(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	users := seedUsers(t, o, 2)

	if _, err := o.StartBroadcast("req-replay", "msg"); err != nil {
		t.Fatalf("first StartBroadcast = %v, want nil", err)
	}
	waitForBroadcastStatus(t, o, "req-replay", db.BroadcastStatusDone)
	countAfterFirst := sender.count()
	if countAfterFirst != len(users) {
		t.Fatalf("after first broadcast SendText = %d, want %d", countAfterFirst, len(users))
	}

	// Replay the same request_id: must return the done result, no resend.
	res, err := o.StartBroadcast("req-replay", "msg")
	if err != nil {
		t.Fatalf("replay StartBroadcast = %v, want nil", err)
	}
	if res.Status != db.BroadcastStatusDone {
		t.Fatalf("replay result status = %q, want done", res.Status)
	}
	if res.Sent != len(users) {
		t.Fatalf("replay result sent = %d, want %d (persisted terminal counts)", res.Sent, len(users))
	}
	// The idempotent-replay read-back must also carry the persisted Total (P1-1).
	if res.Total != len(users) {
		t.Fatalf("replay result total = %d, want %d (persisted recipient total)", res.Total, len(users))
	}
	if c := sender.count(); c != countAfterFirst {
		t.Fatalf("SendText calls after replay = %d, want unchanged %d (no resend)", c, countAfterFirst)
	}

	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts = %v, want nil", err)
	}
}

// TestRunBroadcastSendGateRowsZeroNoSend covers requirement 13.12 (P1-1): when
// MarkBroadcastRunning reports ok == false (the job is no longer pending), the
// worker must NOT send to anyone. The job is driven to "running" out of band so
// runBroadcast's own MarkBroadcastRunning matches zero rows.
func TestRunBroadcastSendGateRowsZeroNoSend(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	seedUsers(t, o, 3) // users exist, to prove the gate (not an empty set) stops sending

	ctx := context.Background()
	created, _, err := o.db.CreateBroadcastJob(ctx, "req-gate0", "msg")
	if err != nil || !created {
		t.Fatalf("CreateBroadcastJob created=%v err=%v, want created=true nil", created, err)
	}
	// Take the pending->running transition ourselves so the job is no longer
	// pending when the worker tries.
	ok, err := o.db.MarkBroadcastRunning(ctx, "req-gate0")
	if err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v, want ok=true nil", ok, err)
	}

	// runBroadcast is unexported but callable from within package io.
	o.runBroadcast("req-gate0", "msg")

	if c := sender.count(); c != 0 {
		t.Fatalf("SendText calls = %d, want 0 when send gate rows==0", c)
	}
	// The status stays running (worker never finalized on the !ok path).
	got, err := o.db.GetBroadcast(ctx, "req-gate0")
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusRunning {
		t.Fatalf("status = %q, want running (worker must not write back on rows==0)", got.Status)
	}
}

// TestRunBroadcastSendGateErrorNoSend covers requirement 13.12 (P1-1): when
// MarkBroadcastRunning errors, the worker records the error, attempts a
// best-effort pending->failed, and sends to NO ONE. The error is forced by
// closing the DB (a clean way to make the running update fail with the real
// sqlite driver). Because the DB is closed, "no done" is guaranteed
// structurally: runBroadcast returns immediately after the failed-marking
// attempt and never reaches finalize / FinishBroadcast.
func TestRunBroadcastSendGateErrorNoSend(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	seedUsers(t, o, 3)

	ctx := context.Background()
	if created, _, err := o.db.CreateBroadcastJob(ctx, "req-gateerr", "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob created=%v err=%v, want created=true nil", created, err)
	}

	// Force MarkBroadcastRunning (and the fallback MarkBroadcastFailed) to error.
	if err := o.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	o.runBroadcast("req-gateerr", "msg")

	if c := sender.count(); c != 0 {
		t.Fatalf("SendText calls = %d, want 0 when send gate errors", c)
	}
	// Both the running-update error and the failed-fallback error are recorded;
	// StopBroadcasts surfaces them via errors.Join.
	joined := o.StopBroadcasts()
	if joined == nil {
		t.Fatal("StopBroadcasts = nil, want aggregated send-gate errors")
	}
	if got := len(o.bcErrs); got < 2 {
		t.Fatalf("recorded %d broadcast errors, want >= 2 (mark running + failed fallback)", got)
	}
}

// TestRunBroadcastEmptyUsersDoneZero covers requirement 13.9's complement: an
// empty recipient set is NOT an error, so the broadcast finalizes done with
// 0/0 counts.
func TestRunBroadcastEmptyUsersDoneZero(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	// No users seeded: SelectAllUniqueLarkIDs returns empty, not an error.

	if _, err := o.StartBroadcast("req-empty", "msg"); err != nil {
		t.Fatalf("StartBroadcast = %v, want nil", err)
	}

	got := waitForBroadcastStatus(t, o, "req-empty", db.BroadcastStatusDone)
	if got.Sent != 0 || got.Failed != 0 {
		t.Fatalf("empty-users done sent=%d failed=%d, want 0/0", got.Sent, got.Failed)
	}
	if c := sender.count(); c != 0 {
		t.Fatalf("SendText calls = %d, want 0 for empty user set", c)
	}
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts = %v, want nil", err)
	}
}

// TestLinearizationStopBeforeFinalizeInterrupted covers requirements 13.8/13.10:
// when StopBroadcasts sets bcClosed BEFORE the worker's finalize takes bcMu, the
// would-be "done" is downgraded to "interrupted". Ordering is made deterministic
// with channels (no sleeps): the sender signals it is mid-send and blocks; the
// test then triggers StopBroadcasts and WAITS for bcCtx to be cancelled (which
// happens strictly after bcClosed is set under bcMu) before releasing the send.
// That guarantees bcClosed == true by the time finalize reads it.
func TestLinearizationStopBeforeFinalizeInterrupted(t *testing.T) {
	o := newTestIO(t)
	sender := newBlockingSender()
	o.SetSender(sender)
	seedUsers(t, o, 1) // exactly one recipient so the worker parks in one send

	if _, err := o.StartBroadcast("req-interrupt", "msg"); err != nil {
		t.Fatalf("StartBroadcast = %v, want nil", err)
	}

	// Wait until the worker is parked inside SendText.
	<-sender.entered

	// Trigger StopBroadcasts concurrently; it sets bcClosed under bcMu, then
	// cancels bcCtx, then waits on the worker.
	stopErr := make(chan error, 1)
	go func() { stopErr <- o.StopBroadcasts() }()

	// bcCancel() runs strictly after bcClosed=true, so observing bcCtx.Done()
	// proves the gate is already closed. Only then release the send.
	<-o.bcCtx.Done()
	close(sender.release)

	if err := <-stopErr; err != nil {
		t.Fatalf("StopBroadcasts = %v, want nil", err)
	}

	got, err := o.db.GetBroadcast(context.Background(), "req-interrupt")
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusInterrupted {
		t.Fatalf("status = %q, want interrupted (Stop won the race to bcMu)", got.Status)
	}
}

// TestLinearizationFinalizeBeforeStopDone covers requirements 13.8/13.10 from
// the other side: when finalize takes bcMu first (reading bcClosed == false),
// the job is "done" and a later StopBroadcasts legitimately loses. Determinism
// comes from polling the persisted status to done BEFORE calling Stop.
func TestLinearizationFinalizeBeforeStopDone(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	users := seedUsers(t, o, 2)

	if _, err := o.StartBroadcast("req-finfirst", "msg"); err != nil {
		t.Fatalf("StartBroadcast = %v, want nil", err)
	}

	// finalize has run once the DB shows done.
	got := waitForBroadcastStatus(t, o, "req-finfirst", db.BroadcastStatusDone)
	if got.Sent != len(users) {
		t.Fatalf("done sent=%d, want %d", got.Sent, len(users))
	}

	// Stop arrives after finalize; it must not rewrite the terminal state.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts = %v, want nil", err)
	}
	after, err := o.db.GetBroadcast(context.Background(), "req-finfirst")
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if after.Status != db.BroadcastStatusDone {
		t.Fatalf("status after Stop = %q, want done", after.Status)
	}
}

// TestMultiWorkerFinalizeFailuresAggregated covers requirement 13.10: several
// broadcast workers whose finalize DB write fails concurrently record their
// errors under the independent bcErrMu without a data race (verify under CI
// -race), and StopBroadcasts returns them aggregated via errors.Join.
//
// The finalize failure is forced deterministically with channels: every worker
// is parked mid-send (past MarkBroadcastRunning and SelectAllUniqueLarkIDs), the
// DB is then closed, and only then are the sends released so each worker's
// FinishBroadcast hits a closed DB.
func TestMultiWorkerFinalizeFailuresAggregated(t *testing.T) {
	o := newTestIO(t)
	sender := newBlockingSender()
	o.SetSender(sender)
	seedUsers(t, o, 1) // one recipient => each worker parks in exactly one send

	const workers = 4
	for i := 0; i < workers; i++ {
		reqID := fmt.Sprintf("req-multi-%d", i)
		if _, err := o.StartBroadcast(reqID, "msg"); err != nil {
			t.Fatalf("StartBroadcast %s = %v, want nil", reqID, err)
		}
	}

	// Wait until every worker has parked in SendText. Reaching here means all
	// workers already passed MarkBroadcastRunning and SelectAllUniqueLarkIDs, so
	// closing the DB now only affects the terminal FinishBroadcast write.
	for i := 0; i < workers; i++ {
		<-sender.entered
	}
	if err := o.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	// Release all workers; each proceeds to finalize -> FinishBroadcast (fails).
	close(sender.release)

	joined := o.StopBroadcasts()
	if joined == nil {
		t.Fatal("StopBroadcasts = nil, want aggregated finalize errors")
	}
	if got := len(o.bcErrs); got != workers {
		t.Fatalf("recorded %d finalize errors, want %d (one per worker)", got, workers)
	}
}
