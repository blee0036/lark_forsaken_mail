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
// fan-out SendText entry on the entered channel and then blocks on release. That
// gate lets a test drive the worker to a precise point (parked mid-send) and
// control the ordering of StopBroadcasts vs finalize deterministically with
// channels rather than sleeps. SendText returns ctx.Err() so a cancelled bcCtx
// surfaces as a per-recipient failure, exactly as a real sender would.
//
// It counts the fan-out sends and the ONE terminal notification a worker pushes
// to its App's administrator (requirement 10.16) SEPARATELY, because they are two
// different obligations: the "no send happened" red lines below are about the
// fan-out, while the notification is expected whenever this worker won the
// conditional terminal update. The notification is also never gated — blocking it
// would deadlock every shutdown-ordering test, since it runs inside the worker and
// therefore inside bcWG.
type ctrlSender struct {
	mu         sync.Mutex
	fanoutText int
	adminText  int

	entered chan string   // non-nil => signal openID then block on release
	release chan struct{} // closed / sent-to by the test to unblock SendText
}

// newCountingSender returns a non-blocking sender that only counts SendText
// calls (used to prove sends did / did not happen).
func newCountingSender() *ctrlSender { return &ctrlSender{} }

// newBlockingSender returns a sender whose fan-out SendText signals entered then
// blocks on release, for deterministic linearization ordering.
func newBlockingSender() *ctrlSender {
	return &ctrlSender{entered: make(chan string), release: make(chan struct{})}
}

// count returns the number of BROADCAST FAN-OUT sends, i.e. every SendText except
// the terminal notification to this App's administrator.
func (s *ctrlSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fanoutText
}

// adminCount returns the number of terminal notifications sent to appA's
// configured administrator (requirement 10.16).
func (s *ctrlSender) adminCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.adminText
}

func (s *ctrlSender) SendText(ctx context.Context, openID, _ string) error {
	if openID == adminA {
		s.mu.Lock()
		s.adminText++
		s.mu.Unlock()
		return ctx.Err()
	}
	s.mu.Lock()
	s.fanoutText++
	s.mu.Unlock()
	if s.entered != nil {
		s.entered <- openID // signal "I'm sending" (blocks until test reads)
		<-s.release         // block until the test releases me
	}
	return ctx.Err()
}

func (s *ctrlSender) SendCard(context.Context, string, string) error         { return nil }
func (s *ctrlSender) SendFile(context.Context, string, string, []byte) error { return nil }

// finalizedCall is one recorded BroadcastFinalized invocation.
type finalizedCall struct {
	appID  string
	reqID  string
	status string
}

// fakeFinalizer is the injected BroadcastFinalizer. It records every call so the
// tests can assert the staging-release contract of requirements 10.14 / 10.18:
// EXACTLY ONE removal per ACCEPTED broadcast, on every worker exit path —
// including the two defensive ones that reach no terminal state, where status is
// the empty string and the entry must still be released or the App's pending
// capacity leaks.
type fakeFinalizer struct {
	mu    sync.Mutex
	calls []finalizedCall
}

func (f *fakeFinalizer) BroadcastFinalized(appID, reqID, status string) {
	f.mu.Lock()
	f.calls = append(f.calls, finalizedCall{appID: appID, reqID: reqID, status: status})
	f.mu.Unlock()
}

// count is the total number of staging releases observed.
func (f *fakeFinalizer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// statusesFor returns the terminal statuses reported for one (App_ID, request_id),
// in call order. Its length is the removal count for that key.
func (f *fakeFinalizer) statusesFor(appID, reqID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if c.appID == appID && c.reqID == reqID {
			out = append(out, c.status)
		}
	}
	return out
}

// assertOneRelease checks the requirement 10.18 invariant for one key: exactly one
// staging release, carrying wantStatus.
func assertOneRelease(t *testing.T, fin *fakeFinalizer, appID, reqID, wantStatus string) {
	t.Helper()
	got := fin.statusesFor(appID, reqID)
	if len(got) != 1 {
		t.Fatalf("staging releases for (%s,%s) = %v, want exactly 1", appID, reqID, got)
	}
	if got[0] != wantStatus {
		t.Fatalf("staging release status for (%s,%s) = %q, want %q", appID, reqID, got[0], wantStatus)
	}
}

// newBroadcastIO builds the broadcast fixture: an IO with contexts established, a
// fake BroadcastFinalizer injected, and one INDEPENDENT ctrlSender registered per
// App — the caller's sender for appA (the App every broadcast test drives, and the
// only one with an administrator configured) and a separate instance for appB,
// which must therefore never be touched (requirements 10.5, 11.1).
func newBroadcastIO(t *testing.T, sender *ctrlSender) (*IO, *fakeFinalizer) {
	t.Helper()
	o := newTestIO(t)
	return o, wireBroadcast(t, o, sender)
}

// wireBroadcast registers the per-App senders on an EXISTING IO and injects the
// fake finalizer. It is split out so the restart-replay tests can reuse it on a
// second IO opened against the same database file.
func wireBroadcast(t *testing.T, o *IO, sender *ctrlSender) *fakeFinalizer {
	t.Helper()
	registerApp(t, o, appA, sender, nil)
	registerApp(t, o, appB, newCountingSender(), nil)
	fin := &fakeFinalizer{}
	o.SetBroadcastFinalizer(fin)
	return fin
}

// seedUsers inserts n distinct domain->owner bindings OWNED BY appID so
// SelectAllUniqueLarkIDs(appID) returns n unique recipients, and returns those
// recipient open_ids. The generated open_ids are deliberately distinct from adminA
// so fan-out sends and the terminal notification stay countable apart.
func seedUsers(t *testing.T, o *IO, appID string, n int) []string {
	t.Helper()
	ctx := context.Background()
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		uid := fmt.Sprintf("ou_%d", i)
		dom := fmt.Sprintf("d%d.%s.example.com", i, appID)
		if err := o.db.InsertDomain(ctx, dom, appID, uid); err != nil {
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
//
// It proves NOTHING about the worker's deferred terminal wrap-up: the terminal
// log, the terminal notification and the staging release run in
// emitBroadcastTerminal AFTER FinishBroadcast has written the status. A test
// that started its worker through StartBroadcast therefore reads adminCount and
// the finalizer only after StopBroadcasts has drained bcWG (design.md §5 F-138);
// a synchronous o.runBroadcast call has already run the wrap-up when it returns.
func waitForBroadcastStatus(t *testing.T, o *IO, appID, reqID, want string) db.BroadcastResult {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, err := o.db.GetBroadcast(context.Background(), appID, reqID)
		if err == nil && r.Status == want {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("broadcast (%s,%s) status = %q (err=%v), want %q within timeout", appID, reqID, r.Status, err, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestStartBroadcastUnregisteredAppRefused covers requirement 10.11: an App_ID
// with no registered Sender is refused BEFORE any DB work, so no job row exists
// afterwards and no worker (hence no staging release) was created.
func TestStartBroadcastUnregisteredAppRefused(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	res, err := o.StartBroadcast("app-orphan", "req-noapp", "hello")
	if !errors.Is(err, ErrAppNotConfigured) {
		t.Fatalf("StartBroadcast for an unregistered App err = %v, want ErrAppNotConfigured", err)
	}
	if res != (db.BroadcastResult{}) {
		t.Fatalf("result = %+v, want zero", res)
	}
	if got := fin.count(); got != 0 {
		t.Fatalf("staging releases = %d, want 0 (no worker was started)", got)
	}
	if got := sender.count(); got != 0 {
		t.Fatalf("SendText calls = %d, want 0", got)
	}
}

// TestStartBroadcastGateClosedRefuses covers requirement 13.6: once the gate is
// closed (StopBroadcasts ran), StartBroadcast returns ErrShuttingDown WITHOUT
// creating a job or issuing an "accepted" receipt, and no send happens.
func TestStartBroadcastGateClosedRefuses(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	seedUsers(t, o, appA, 2) // users exist, to prove none are messaged

	// Close the gate first.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts (initial close) = %v, want nil", err)
	}

	res, err := o.StartBroadcast(appA, "req-closed", "hello")
	if !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("StartBroadcast after gate closed err = %v, want ErrShuttingDown", err)
	}
	if res != (db.BroadcastResult{}) {
		t.Fatalf("StartBroadcast after gate closed result = %+v, want zero", res)
	}

	// No job must have been created.
	if _, gerr := o.db.GetBroadcast(context.Background(), appA, "req-closed"); !errors.Is(gerr, db.ErrBroadcastNotFound) {
		t.Fatalf("GetBroadcast after refused start err = %v, want ErrBroadcastNotFound (no job created)", gerr)
	}
	if got := sender.count(); got != 0 {
		t.Fatalf("SendText calls = %d, want 0 when gate closed", got)
	}
	if got := sender.adminCount(); got != 0 {
		t.Fatalf("terminal notifications = %d, want 0 (no worker ever existed)", got)
	}
	// No worker was started, so the channel layer — not the core — releases the
	// staging entry (requirement 10.18).
	if got := fin.count(); got != 0 {
		t.Fatalf("staging releases = %d, want 0 for a refused broadcast", got)
	}
}

// TestStartBroadcastAcceptedThenDone covers requirements 10.3/10.9/13.4: a fresh
// StartBroadcast returns {Status:"accepted"}, the worker fans out to every unique
// recipient OF THIS APP, finalize records "done" with sent == number of users, one
// terminal notification reaches the administrator, and the staging entry is
// released exactly once. Polling to done before StopBroadcasts also exercises the
// finalize-before-Stop linearization case (a Stop arriving after completion
// legitimately loses).
func TestStartBroadcastAcceptedThenDone(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	users := seedUsers(t, o, appA, 3)
	// Recipients of ANOTHER App must never enter this broadcast's set.
	seedUsers(t, o, appB, 2)

	res, err := o.StartBroadcast(appA, "req-done", "hello everyone")
	if err != nil {
		t.Fatalf("StartBroadcast = %v, want nil", err)
	}
	if res.Status != BroadcastStatusAccepted || res.RequestID != "req-done" || res.AppID != appA {
		t.Fatalf("StartBroadcast result = %+v, want {AppID:%s, RequestID:req-done, Status:accepted}", res, appA)
	}

	got := waitForBroadcastStatus(t, o, appA, "req-done", db.BroadcastStatusDone)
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
		t.Fatalf("fan-out SendText calls = %d, want %d (one per unique user of THIS App)", c, len(users))
	}

	// finalize already ran (status is done); Stop now must NOT change it.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts after done = %v, want nil", err)
	}
	after := waitForBroadcastStatus(t, o, appA, "req-done", db.BroadcastStatusDone)
	if after.Status != db.BroadcastStatusDone {
		t.Fatalf("status after late Stop = %q, want done (Stop arriving after finalize loses)", after.Status)
	}
	// Exactly one terminal notification and exactly one staging release.
	if c := sender.adminCount(); c != 1 {
		t.Fatalf("terminal notifications = %d, want exactly 1", c)
	}
	assertOneRelease(t, fin, appA, "req-done", db.BroadcastStatusDone)
}

// TestStartBroadcastIdempotentReplayNoResend covers requirement 10.4: a second
// StartBroadcast for an already-done request_id returns the existing terminal
// BroadcastResult and does NOT resend (SendText count unchanged, no new worker
// launched) — so it can produce neither a second notification nor a second
// staging release.
//
// The three "the replay had no side effect" counters are read only AFTER
// StopBroadcasts has drained bcWG, the same order TestStartBroadcastAcceptedThenDone
// uses (design.md §5 F-138). The "done" that waitForBroadcastStatus observes is
// written by FinishBroadcast, while the terminal notification and the staging
// release run later, in the worker's deferred emitBroadcastTerminal — so reading
// them at "done" raced the first worker and reported 0 notifications under load.
// Once bcWG.Wait() has returned, every worker either StartBroadcast could have
// launched has fully exited: "exactly one notification and exactly one release"
// is then a deterministic requirement, and a worker wrongly started by the
// replay could no longer slip its release (or a send) in after the check.
func TestStartBroadcastIdempotentReplayNoResend(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	users := seedUsers(t, o, appA, 2)

	if _, err := o.StartBroadcast(appA, "req-replay", "msg"); err != nil {
		t.Fatalf("first StartBroadcast = %v, want nil", err)
	}
	waitForBroadcastStatus(t, o, appA, "req-replay", db.BroadcastStatusDone)
	countAfterFirst := sender.count()
	if countAfterFirst != len(users) {
		t.Fatalf("after first broadcast fan-out SendText = %d, want %d", countAfterFirst, len(users))
	}

	// Replay the same request_id: must return the done result, no resend.
	res, err := o.StartBroadcast(appA, "req-replay", "msg")
	if err != nil {
		t.Fatalf("replay StartBroadcast = %v, want nil", err)
	}
	if res.Status != db.BroadcastStatusDone {
		t.Fatalf("replay result status = %q, want done", res.Status)
	}
	if res.AppID != appA {
		t.Fatalf("replay result AppID = %q, want %q", res.AppID, appA)
	}
	if res.Sent != len(users) {
		t.Fatalf("replay result sent = %d, want %d (persisted terminal counts)", res.Sent, len(users))
	}
	// The idempotent-replay read-back must also carry the persisted Total (P1-1).
	if res.Total != len(users) {
		t.Fatalf("replay result total = %d, want %d (persisted recipient total)", res.Total, len(users))
	}

	// Drain every worker before reading the side-effect counters (F-138).
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts = %v, want nil", err)
	}
	if c := sender.count(); c != countAfterFirst {
		t.Fatalf("fan-out SendText calls after replay = %d, want unchanged %d (no resend)", c, countAfterFirst)
	}
	if c := sender.adminCount(); c != 1 {
		t.Fatalf("terminal notifications = %d, want 1 (a replay starts no worker)", c)
	}
	assertOneRelease(t, fin, appA, "req-replay", db.BroadcastStatusDone)
}

// TestRunBroadcastSendGateRowsZeroNoSend covers requirement 13.12 (P1-1): when
// MarkBroadcastRunning reports ok == false (the job is no longer pending), the
// worker must NOT send to anyone. The job is driven to "running" out of band so
// runBroadcast's own MarkBroadcastRunning matches zero rows. This is one of the
// two defensive exits that never reach finalize, so it claims no terminal
// transition (no log, no notification) yet MUST still release the staging entry.
func TestRunBroadcastSendGateRowsZeroNoSend(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	seedUsers(t, o, appA, 3) // users exist, to prove the gate (not an empty set) stops sending

	ctx := context.Background()
	created, _, err := o.db.CreateBroadcastJob(ctx, appA, "req-gate0", "msg")
	if err != nil || !created {
		t.Fatalf("CreateBroadcastJob created=%v err=%v, want created=true nil", created, err)
	}
	// Take the pending->running transition ourselves so the job is no longer
	// pending when the worker tries.
	ok, err := o.db.MarkBroadcastRunning(ctx, appA, "req-gate0")
	if err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v, want ok=true nil", ok, err)
	}

	// runBroadcast is unexported but callable from within package io. Production
	// hands it the runtime resolved at acceptance time, so the test does the same.
	o.runBroadcast(runtimeOf(t, o, appA), appA, "req-gate0", "msg")

	if c := sender.count(); c != 0 {
		t.Fatalf("fan-out SendText calls = %d, want 0 when send gate rows==0", c)
	}
	if c := sender.adminCount(); c != 0 {
		t.Fatalf("terminal notifications = %d, want 0 (this worker reached no terminal state)", c)
	}
	// The status stays running (worker never finalized on the !ok path).
	got, err := o.db.GetBroadcast(ctx, appA, "req-gate0")
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusRunning {
		t.Fatalf("status = %q, want running (worker must not write back on rows==0)", got.Status)
	}
	// Unconditional release, with the empty status (requirement 10.18).
	assertOneRelease(t, fin, appA, "req-gate0", "")
}

// TestRunBroadcastSendGateErrorNoSend covers requirement 13.12 (P1-1): when
// MarkBroadcastRunning errors, the worker records the error, attempts a
// best-effort pending->failed, and sends to NO ONE. The error is forced by
// closing the DB (a clean way to make the running update fail with the real
// sqlite driver). Because the DB is closed, "no done" is guaranteed
// structurally: runBroadcast returns immediately after the failed-marking
// attempt and never reaches finalize / FinishBroadcast. The staging entry is
// still released exactly once.
func TestRunBroadcastSendGateErrorNoSend(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	seedUsers(t, o, appA, 3)

	ctx := context.Background()
	if created, _, err := o.db.CreateBroadcastJob(ctx, appA, "req-gateerr", "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob created=%v err=%v, want created=true nil", created, err)
	}

	// Force MarkBroadcastRunning (and the fallback MarkBroadcastFailed) to error.
	if err := o.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	o.runBroadcast(runtimeOf(t, o, appA), appA, "req-gateerr", "msg")

	if c := sender.count(); c != 0 {
		t.Fatalf("fan-out SendText calls = %d, want 0 when send gate errors", c)
	}
	if c := sender.adminCount(); c != 0 {
		t.Fatalf("terminal notifications = %d, want 0 (the failed fallback write also failed)", c)
	}
	assertOneRelease(t, fin, appA, "req-gateerr", "")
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
// 0/0 counts. The administrator still learns of the completion through the ONE
// terminal notification, so an empty and a non-empty recipient set produce the
// same message count (requirement 10.12).
func TestRunBroadcastEmptyUsersDoneZero(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	// No users seeded for appA: SelectAllUniqueLarkIDs returns empty, not an error.
	seedUsers(t, o, appB, 2)

	if _, err := o.StartBroadcast(appA, "req-empty", "msg"); err != nil {
		t.Fatalf("StartBroadcast = %v, want nil", err)
	}

	got := waitForBroadcastStatus(t, o, appA, "req-empty", db.BroadcastStatusDone)
	if got.Sent != 0 || got.Failed != 0 {
		t.Fatalf("empty-users done sent=%d failed=%d, want 0/0", got.Sent, got.Failed)
	}
	if c := sender.count(); c != 0 {
		t.Fatalf("fan-out SendText calls = %d, want 0 for empty user set", c)
	}
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts = %v, want nil", err)
	}
	if c := sender.adminCount(); c != 1 {
		t.Fatalf("terminal notifications = %d, want exactly 1", c)
	}
	assertOneRelease(t, fin, appA, "req-empty", db.BroadcastStatusDone)
}

// TestLinearizationStopBeforeFinalizeInterrupted covers requirements 13.8/13.10:
// when StopBroadcasts sets bcClosed BEFORE the worker's finalize takes bcMu, the
// would-be "done" is downgraded to "interrupted". Ordering is made deterministic
// with channels (no sleeps): the sender signals it is mid-send and blocks; the
// test then triggers StopBroadcasts and WAITS for bcCtx to be cancelled (which
// happens strictly after bcClosed is set under bcMu) before releasing the send.
// That guarantees bcClosed == true by the time finalize reads it.
func TestLinearizationStopBeforeFinalizeInterrupted(t *testing.T) {
	sender := newBlockingSender()
	o, fin := newBroadcastIO(t, sender)
	seedUsers(t, o, appA, 1) // exactly one recipient so the worker parks in one send

	if _, err := o.StartBroadcast(appA, "req-interrupt", "msg"); err != nil {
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

	got, err := o.db.GetBroadcast(context.Background(), appA, "req-interrupt")
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusInterrupted {
		t.Fatalf("status = %q, want interrupted (Stop won the race to bcMu)", got.Status)
	}
	// The interrupted terminal state is still reported once, and the staging entry
	// released once (requirements 10.16, 10.18).
	if c := sender.adminCount(); c != 1 {
		t.Fatalf("terminal notifications = %d, want exactly 1", c)
	}
	assertOneRelease(t, fin, appA, "req-interrupt", db.BroadcastStatusInterrupted)
}

// TestLinearizationFinalizeBeforeStopDone covers requirements 13.8/13.10 from
// the other side: when finalize takes bcMu first (reading bcClosed == false),
// the job is "done" and a later StopBroadcasts legitimately loses. Determinism
// comes from polling the persisted status to done BEFORE calling Stop.
func TestLinearizationFinalizeBeforeStopDone(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	users := seedUsers(t, o, appA, 2)

	if _, err := o.StartBroadcast(appA, "req-finfirst", "msg"); err != nil {
		t.Fatalf("StartBroadcast = %v, want nil", err)
	}

	// finalize has run once the DB shows done.
	got := waitForBroadcastStatus(t, o, appA, "req-finfirst", db.BroadcastStatusDone)
	if got.Sent != len(users) {
		t.Fatalf("done sent=%d, want %d", got.Sent, len(users))
	}

	// Stop arrives after finalize; it must not rewrite the terminal state.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts = %v, want nil", err)
	}
	after, err := o.db.GetBroadcast(context.Background(), appA, "req-finfirst")
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if after.Status != db.BroadcastStatusDone {
		t.Fatalf("status after Stop = %q, want done", after.Status)
	}
	assertOneRelease(t, fin, appA, "req-finfirst", db.BroadcastStatusDone)
}

// TestMultiWorkerFinalizeFailuresAggregated covers requirement 13.10: several
// broadcast workers whose finalize DB write fails concurrently record their
// errors under the independent bcErrMu without a data race (verify under CI
// -race), and StopBroadcasts returns them aggregated via errors.Join. Each worker
// still releases its own staging entry exactly once (requirement 10.18).
//
// The finalize failure is forced deterministically with channels: every worker
// is parked mid-send (past MarkBroadcastRunning and SelectAllUniqueLarkIDs), the
// DB is then closed, and only then are the sends released so each worker's
// FinishBroadcast hits a closed DB.
func TestMultiWorkerFinalizeFailuresAggregated(t *testing.T) {
	sender := newBlockingSender()
	o, fin := newBroadcastIO(t, sender)
	seedUsers(t, o, appA, 1) // one recipient => each worker parks in exactly one send

	const workers = 4
	for i := 0; i < workers; i++ {
		reqID := fmt.Sprintf("req-multi-%d", i)
		if _, err := o.StartBroadcast(appA, reqID, "msg"); err != nil {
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
	// Every accepted broadcast released its staging entry exactly once, even
	// though none of them won a terminal transition.
	if got := fin.count(); got != workers {
		t.Fatalf("staging releases = %d, want %d (one per accepted broadcast)", got, workers)
	}
	for i := 0; i < workers; i++ {
		reqID := fmt.Sprintf("req-multi-%d", i)
		if got := fin.statusesFor(appA, reqID); len(got) != 1 {
			t.Fatalf("staging releases for %s = %v, want exactly 1", reqID, got)
		}
	}
	// A failed terminal write claims no transition, so nobody was notified.
	if c := sender.adminCount(); c != 0 {
		t.Fatalf("terminal notifications = %d, want 0 (no worker won its terminal update)", c)
	}
}
