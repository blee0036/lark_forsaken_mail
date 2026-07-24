package io

// This file adds the task-18.4 broadcast coverage that broadcast_test.go does
// NOT already exercise, focusing on the terminal-state contract of the broadcast
// state machine (requirements 13.8, 13.9, 13.11, 13.12, 13.13):
//
//   - SelectAllUniqueLarkIDs failure -> finalize FAILED (never done), with a
//     safe, sanitized error_summary persisted and the raw cause only aggregated
//     (never persisted / never on a card);
//   - a FAILED outcome is preserved even when the gate is closed (the
//     done->interrupted downgrade is scoped to desired=="done");
//   - an illegal pending->done finalize is refused by the running-only
//     conditional write and leaves the job pending;
//   - an empty recipient list combined with a closed gate finalizes interrupted
//     (the "whoever wins bcMu" rule, Stop-first side);
//   - failed and done replays are idempotent both in-process AND after a
//     simulated restart (the persisted error_summary makes the receipt
//     reproducible), and neither resends.
//
// It reuses the helpers already defined in the package's other test files
// (newTestIO, newTestDB, newCountingSender, seedUsers, waitForBroadcastStatus)
// and the unexported broadcast constants, so it only adds the genuinely missing
// scenarios rather than duplicating existing ones.

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
)

// openIOOn opens a fresh DB against cfg and wires an IO with contexts
// established. Reusing the SAME cfg (whose DSN points at a fixed file) is how the
// restart-replay tests simulate a process restart: a brand-new IO with fresh
// in-memory broadcast state (bcClosed=false, empty bcErrs) reads the previously
// persisted broadcast_job rows back. The cleanup drains broadcast workers BEFORE
// closing the DB, matching the shutdown ordering so no worker ever touches a
// closed DB.
func openIOOn(t *testing.T, cfg *config.Config) *IO {
	t.Helper()
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New (reopen): %v", err)
	}
	o := New(cfg, database)
	o.SetContexts(context.Background())
	t.Cleanup(func() {
		_ = o.StopBroadcasts()
		_ = database.Close()
	})
	return o
}

// dropDomainUserTable drops the domain_user table through a SECOND connection
// pool to the same SQLite file. After this, an IO's own pool observes the schema
// change, so SelectAllUniqueLarkIDs (which reads domain_user) starts failing,
// while every broadcast_job operation (create / mark-running / finish) keeps
// working. That is exactly the "recipient query failed but the job store is
// healthy" condition needed to prove a failed status is actually PERSISTED
// (requirement 13.9) — closing the whole DB instead would also break the
// terminal write and leave the job pending.
func dropDomainUserTable(t *testing.T, cfg *config.Config) {
	t.Helper()
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		t.Fatalf("open raw pool: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(context.Background(), `DROP TABLE domain_user`); err != nil {
		t.Fatalf("drop domain_user: %v", err)
	}
}

// assertBroadcastResult compares a BroadcastResult against the expected value.
// BroadcastResult is a plain comparable struct, so == is exact across all fields
// (status, counts, summary), which is what "identical receipt content" means.
func assertBroadcastResult(t *testing.T, ctxName string, got, want db.BroadcastResult) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: BroadcastResult = %+v, want %+v", ctxName, got, want)
	}
}

// TestRunBroadcastRecipientQueryFailureFinalizesFailed covers requirements
// 13.9/13.13: when SelectAllUniqueLarkIDs fails, the worker finalizes the job as
// FAILED (never done), persists only the safe summary "获取收件人失败", sends to
// no one, and records the raw cause solely in the aggregation (never in the
// persisted summary). The failure is injected by dropping domain_user through a
// second pool so broadcast_job stays healthy and the failed status can persist.
func TestRunBroadcastRecipientQueryFailureFinalizesFailed(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-selfail"
	if created, _, err := o.db.CreateBroadcastJob(ctx, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob created=%v err=%v, want created=true nil", created, err)
	}

	dropDomainUserTable(t, o.cfg)

	// Precondition: the recipient query now errors on io's OWN pool. If this ever
	// returns nil the schema change was not visible and the assertions below
	// would be meaningless, so fail loudly right here.
	if _, err := o.db.SelectAllUniqueLarkIDs(ctx); err == nil {
		t.Fatalf("precondition: SelectAllUniqueLarkIDs must error after DROP TABLE domain_user")
	}

	// Run the worker synchronously: pending->running succeeds, the recipient
	// query errors, so finalize must land failed — never done.
	o.runBroadcast(reqID, "msg")

	got, err := o.db.GetBroadcast(ctx, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusFailed {
		t.Fatalf("status = %q, want failed (a recipient-query failure must NEVER be done)", got.Status)
	}
	if got.Total != 0 {
		t.Fatalf("total = %d, want 0 (recipient count is unknown when the recipient query fails, P1-1)", got.Total)
	}
	if got.ErrorSummary != broadcastRecipientsFailedSummary {
		t.Fatalf("error_summary = %q, want the safe summary %q", got.ErrorSummary, broadcastRecipientsFailedSummary)
	}
	// The raw driver cause must never reach the persisted summary (nor a card).
	for _, leak := range []string{"no such table", "select users", "domain_user"} {
		if strings.Contains(got.ErrorSummary, leak) {
			t.Fatalf("error_summary leaked raw cause %q: %q", leak, got.ErrorSummary)
		}
	}
	if c := sender.count(); c != 0 {
		t.Fatalf("SendText calls = %d, want 0 (no send when the recipient query fails)", c)
	}

	// The raw cause is aggregated (logs / aggregation) and surfaced by
	// StopBroadcasts via errors.Join — it carries both the request id and the
	// wrapped cause, exactly what must be kept OUT of the persisted summary.
	joined := o.StopBroadcasts()
	if joined == nil {
		t.Fatal("StopBroadcasts = nil, want the aggregated recipient-query cause")
	}
	if !strings.Contains(joined.Error(), "select users") || !strings.Contains(joined.Error(), reqID) {
		t.Fatalf("aggregated error %q, want it to include the raw cause and request id", joined.Error())
	}
}

// TestFinalizeFailedNotDowngradedWhenGateClosed covers requirement 13.8: the
// done->interrupted downgrade is gated on desired=="done", so a FAILED outcome
// must remain failed even when the gate is already closed. If the condition were
// mistakenly widened to "gate closed alone", a recipient-query failure that
// happened to coincide with shutdown would be mislabeled interrupted and its
// safe summary lost.
func TestFinalizeFailedNotDowngradedWhenGateClosed(t *testing.T) {
	o := newTestIO(t)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-failclosed"
	if created, _, err := o.db.CreateBroadcastJob(ctx, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob: created=%v err=%v", created, err)
	}
	if ok, err := o.db.MarkBroadcastRunning(ctx, reqID); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning: ok=%v err=%v", ok, err)
	}

	// Close the gate first, then finalize with a failed intent.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts: %v", err)
	}
	o.finalize(reqID, db.BroadcastStatusFailed, 0, 0, 0, broadcastRecipientsFailedSummary, nil)

	got, err := o.db.GetBroadcast(ctx, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusFailed {
		t.Fatalf("status = %q, want failed (failed must NOT be downgraded to interrupted)", got.Status)
	}
	if got.ErrorSummary != broadcastRecipientsFailedSummary {
		t.Fatalf("error_summary = %q, want %q", got.ErrorSummary, broadcastRecipientsFailedSummary)
	}
}

// TestFinalizeIllegalPendingToDoneLeavesPending covers requirement 13.12: even
// though finalize decides "done" under bcMu, the terminal write is conditional
// (FinishBroadcast ... WHERE status='running'), so an illegal pending->done jump
// (the job never acquired running ownership) matches zero rows and leaves the
// job pending. This is what makes it safe for finalize to ignore FinishBroadcast's
// ok result: the DB refuses the out-of-declaration transition.
func TestFinalizeIllegalPendingToDoneLeavesPending(t *testing.T) {
	o := newTestIO(t)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-illegaljump"
	if created, _, err := o.db.CreateBroadcastJob(ctx, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob: created=%v err=%v", created, err)
	}

	// Job is still pending (never marked running). finalize -> FinishBroadcast
	// must refuse the pending->done jump.
	o.finalize(reqID, db.BroadcastStatusDone, 7, 7, 0, "", nil)

	got, err := o.db.GetBroadcast(ctx, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusPending {
		t.Fatalf("status = %q, want pending (illegal pending->done must not change state)", got.Status)
	}
	if got.Sent != 0 {
		t.Fatalf("sent = %d, want 0 (no terminal counts written on a refused transition)", got.Sent)
	}
	// A refused 0-row transition (ok=false, err=nil) records no aggregated error.
	if joined := o.StopBroadcasts(); joined != nil {
		t.Fatalf("StopBroadcasts = %v, want nil (a refused 0-row transition is not an error)", joined)
	}
}

// TestRunBroadcastEmptyUsersGateClosedInterrupted covers requirement 13.8's
// "empty user list + cancel -> decided by whoever gets bcMu first", Stop-first
// side. broadcast_test.go's TestRunBroadcastEmptyUsersDoneZero covers the
// finalize-first (done) side; this covers the complement. With an empty list
// there is no send to park on, so ordering is made deterministic by closing the
// gate BEFORE finalize runs: finalize reads bcClosed==true and downgrades the
// would-be "done" to interrupted.
func TestRunBroadcastEmptyUsersGateClosedInterrupted(t *testing.T) {
	o := newTestIO(t)
	sender := newCountingSender()
	o.SetSender(sender)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-emptyint"
	// No users seeded: SelectAllUniqueLarkIDs returns empty, not an error.
	if created, _, err := o.db.CreateBroadcastJob(ctx, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob: created=%v err=%v", created, err)
	}

	// Close the gate first (models Stop winning the race to bcMu). StopBroadcasts
	// only sets bcClosed + cancels bcCtx here (bcWG is zero), so it returns at
	// once; runBroadcast below still runs to completion because it does not
	// consult the gate (only StartBroadcast does).
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts: %v", err)
	}
	o.runBroadcast(reqID, "msg")

	got, err := o.db.GetBroadcast(ctx, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusInterrupted {
		t.Fatalf("status = %q, want interrupted (empty list, gate closed before finalize)", got.Status)
	}
	if c := sender.count(); c != 0 {
		t.Fatalf("SendText calls = %d, want 0 for an empty user set", c)
	}
}

// TestFailedReplayInProcessAndAfterRestartNoResend covers requirements
// 13.3/13.11/13.13: a persisted FAILED job replays to the SAME BroadcastResult
// (status + safe summary) both in-process and after a simulated restart, and
// neither replay resends. broadcast_test.go only covers the done in-process
// replay, so both the failed status and the after-restart path are new here.
func TestFailedReplayInProcessAndAfterRestartNoResend(t *testing.T) {
	db1, cfg := newTestDB(t)
	ctx := context.Background()

	io1 := New(cfg, db1)
	io1.SetContexts(ctx)
	sender1 := newCountingSender()
	io1.SetSender(sender1)
	t.Cleanup(func() { _ = io1.StopBroadcasts() })

	const reqID = "req-failreplay"
	// Produce a persisted failed job through the real finalize path (cause=nil so
	// nothing is aggregated and FinishBroadcast lands failed + the safe summary).
	if created, _, err := io1.db.CreateBroadcastJob(ctx, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob: created=%v err=%v", created, err)
	}
	if ok, err := io1.db.MarkBroadcastRunning(ctx, reqID); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning: ok=%v err=%v", ok, err)
	}
	io1.finalize(reqID, db.BroadcastStatusFailed, 0, 0, 0, broadcastRecipientsFailedSummary, nil)

	want := db.BroadcastResult{
		RequestID:    reqID,
		Status:       db.BroadcastStatusFailed,
		ErrorSummary: broadcastRecipientsFailedSummary,
	}

	// In-process replay: StartBroadcast for the failed request_id returns the
	// persisted result and launches no worker (no resend).
	inProc, err := io1.StartBroadcast(reqID, "msg")
	if err != nil {
		t.Fatalf("in-process replay StartBroadcast: %v", err)
	}
	assertBroadcastResult(t, "in-process failed replay", inProc, want)
	if c := sender1.count(); c != 0 {
		t.Fatalf("in-process replay SendText = %d, want 0 (no resend)", c)
	}

	// Simulate a restart: drain + close db1, then reopen a fresh DB + IO on the
	// SAME file. The persisted error_summary must make the receipt reproducible.
	if err := io1.StopBroadcasts(); err != nil {
		t.Fatalf("io1 StopBroadcasts: %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close db1: %v", err)
	}

	io2 := openIOOn(t, cfg)
	sender2 := newCountingSender()
	io2.SetSender(sender2)

	afterRestart, err := io2.StartBroadcast(reqID, "msg")
	if err != nil {
		t.Fatalf("after-restart replay StartBroadcast: %v", err)
	}
	assertBroadcastResult(t, "after-restart failed replay", afterRestart, want)
	if c := sender2.count(); c != 0 {
		t.Fatalf("after-restart replay SendText = %d, want 0 (no resend)", c)
	}

	// In-process and after-restart receipts must be byte-for-byte identical.
	if inProc != afterRestart {
		t.Fatalf("replay receipts differ: in-process=%+v after-restart=%+v", inProc, afterRestart)
	}
}

// TestDoneReplayAfterRestartNoResend covers requirement 13.13's after-restart
// half for a done job: a real broadcast is run to done, the DB is closed and
// reopened (restart), and replaying the same request_id returns identical counts
// and resends nothing. broadcast_test.go covers the in-process done replay; this
// proves the persisted terminal counts survive a restart.
func TestDoneReplayAfterRestartNoResend(t *testing.T) {
	db1, cfg := newTestDB(t)
	ctx := context.Background()

	io1 := New(cfg, db1)
	io1.SetContexts(ctx)
	sender1 := newCountingSender()
	io1.SetSender(sender1)
	t.Cleanup(func() { _ = io1.StopBroadcasts() })

	users := seedUsers(t, io1, 3)
	const reqID = "req-donereplay"
	if _, err := io1.StartBroadcast(reqID, "hello"); err != nil {
		t.Fatalf("StartBroadcast: %v", err)
	}
	done := waitForBroadcastStatus(t, io1, reqID, db.BroadcastStatusDone)
	if done.Sent != len(users) || done.Failed != 0 {
		t.Fatalf("done sent=%d failed=%d, want sent=%d failed=0", done.Sent, done.Failed, len(users))
	}

	// Simulate a restart: drain + close db1, reopen on the same file.
	if err := io1.StopBroadcasts(); err != nil {
		t.Fatalf("io1 StopBroadcasts: %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close db1: %v", err)
	}

	io2 := openIOOn(t, cfg)
	sender2 := newCountingSender()
	io2.SetSender(sender2)

	replay, err := io2.StartBroadcast(reqID, "hello")
	if err != nil {
		t.Fatalf("after-restart replay StartBroadcast: %v", err)
	}
	want := db.BroadcastResult{RequestID: reqID, Status: db.BroadcastStatusDone, Total: len(users), Sent: len(users)}
	assertBroadcastResult(t, "after-restart done replay", replay, want)
	// The after-restart receipt must equal the original terminal result.
	if replay != done {
		t.Fatalf("after-restart replay=%+v, want identical to original done=%+v", replay, done)
	}
	if c := sender2.count(); c != 0 {
		t.Fatalf("after-restart replay SendText = %d, want 0 (no resend)", c)
	}
}
