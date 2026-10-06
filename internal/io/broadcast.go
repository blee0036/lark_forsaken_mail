package io

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/i18n"
)

// ErrShuttingDown is returned by StartBroadcast when the broadcast mutex gate is
// already closed (StopBroadcasts has run). It signals that the service is
// shutting down, so NO job is created and NO "accepted" receipt is issued
// (requirement 13.6). The channel layer maps this to a "服务关停中" receipt so the
// administrator learns the broadcast was refused rather than silently dropped,
// and — because no worker was started — releases the staging entry itself.
var ErrShuttingDown = errors.New("io: shutting down")

// BroadcastStatusAccepted is the transient status StartBroadcast returns for a
// freshly-accepted broadcast. It is EXPORTED because it is the channel layer's
// single criterion for "was a worker started?": on this status — and only on this
// status — the staging entry is transferred to the running phase instead of being
// consumed (requirements 10.9, 10.18).
//
// It is NOT a persisted broadcast_job state and it NEVER reaches the database:
// the persisted state machine is pending -> running -> done|failed|interrupted
// (see the db package), and the row is still `pending` at the moment this value
// is returned — which is exactly why startup recovery (requirement 10.8) still
// covers such a job. The channel layer renders it as the immediate "已受理" reply
// (requirement 13.4).
const BroadcastStatusAccepted = "accepted"

// broadcastDBTimeout bounds every broadcast-related DB operation that must NOT
// be tied to bcCtx: creating/reading the job, the pending->running send gate,
// the recipient query, and the terminal finalize write. Using an independent
// context.Background() with this timeout (rather than bcCtx) is deliberate — a
// Stop cancel must be able to end in-flight *sends* early, but must not turn the
// recipient query into a spurious failure nor prevent the terminal write from
// landing while the DB is still open during shutdown (requirements 13.8, 13.9).
const broadcastDBTimeout = 5 * time.Second

// broadcastNotifyTimeout bounds the ONE send attempt the terminal notification
// makes (requirement 10.16). It follows exactly the same reasoning as
// broadcastDBTimeout: the context is derived from context.Background(), NOT from
// bcCtx. bcCancel means "let the in-flight fan-out sends end early"; it must not
// also cancel "tell the administrator how it ended".
//
// 5s also keeps the send SYNCHRONOUS inside the worker — and therefore inside
// bcWG — rather than in a goroutine of its own. A goroutine would escape bcWG's
// accounting and create the very window requirement 10.16 forbids: bcWG.Wait()
// returned, yet a send still running. Bounded-and-inside beats unbounded-and-
// outside: "must not block graceful shutdown" means "must not block it
// indefinitely", not "must leave the orchestration".
const broadcastNotifyTimeout = 5 * time.Second

// Safe, sanitized, length-bounded, human-facing broadcast summaries. Only values
// like these — or the "%d 封发送失败" count below — are ever persisted in
// error_summary or shown on a card (requirement 13.13). Raw DB / network errors,
// tokens, URLs and stack traces are recorded via recordBcErr (logs / aggregation)
// and NEVER placed here.
const (
	// broadcastStartupFailedSummary is the best-effort pending->failed summary
	// written when the worker cannot even acquire running ownership.
	broadcastStartupFailedSummary = "启动失败"
	// broadcastRecipientsFailedSummary is the summary written when the recipient
	// query fails, so the job is finalized failed rather than done (13.9).
	broadcastRecipientsFailedSummary = "获取收件人失败"
)

// bcTerminal is the terminal-state bookkeeping a worker accumulates on its own
// stack. Each of the worker's exit paths fills it in, and it is consumed exactly
// once per worker by emitBroadcastTerminal — the SINGLE TERMINAL EXIT (terminal
// log + terminal notification + staging removal through bcFinalizer) installed
// as a defer at the top of runBroadcast.
//
// Being a plain stack value with no lock is deliberate: it is written only by
// the one worker goroutine that owns it, and read only by that same goroutine's
// defer, so there is nothing to synchronize.
type bcTerminal struct {
	// status is the terminal state this worker drove the job to (done / failed /
	// interrupted). The empty string means this worker reached no terminal state.
	status string
	total  int
	sent   int
	failed int
	// transitioned reports whether THIS worker's conditional terminal update
	// affected exactly 1 row. It is the "at most one terminal notification per
	// (App_ID, request_id)" criterion (requirement 10.16): a conditional update
	// can win only once per key, so no sync.Once or extra "already notified" set
	// is needed.
	transitioned bool
}

// StartBroadcast queues an administrator broadcast for one App under the
// broadcast mutex gate and launches its worker (requirements 10.3, 10.4, 10.5,
// 10.11, 13.6, 13.13).
//
// The App runtime is resolved FIRST, before any DB work: an App_ID with no
// registered Sender is refused with ErrAppNotConfigured and no job row is ever
// created (requirement 10.11). The runtime resolved here is then captured and
// handed to the worker explicitly, so the whole run uses that one instance and
// can never reach for another App's Sender (requirement 10.5).
//
// The gate critical section — "check !bcClosed, create the job, and bcWG.Add(1)"
// — runs entirely under bcMu, the SAME lock StopBroadcasts uses to set bcClosed.
// Holding all three under one lock is what eliminates the Add/Wait race: a
// StopBroadcasts that has closed the gate can never observe a half-registered
// worker, and a StartBroadcast that adds to bcWG can never do so after the gate
// closed. bcMu stays a PROCESS-WIDE single gate — its meaning is "stop accepting
// new broadcasts while shutting down", which has no App dimension — so it is
// deliberately NOT split per App.
//
// Outcomes:
//   - no Sender for appID -> ErrAppNotConfigured, no job created, no worker;
//   - gate closed  -> ErrShuttingDown, with NO job created and NO worker started;
//   - create error -> the error, no worker started;
//   - already exists (idempotent replay under the (app_id, request_id) key:
//     double click / redelivered event / restart replay) -> the FULL existing
//     BroadcastResult (terminal counts + error_summary), with NO resend (no
//     worker started, requirement 10.4);
//   - freshly created -> {AppID, RequestID, Status: BroadcastStatusAccepted},
//     worker launched.
//
// The job-creation DB call uses an independent bounded context (NOT bcCtx): the
// job must still be created / read back even as shutdown begins.
func (o *IO) StartBroadcast(appID, reqID, msg string) (db.BroadcastResult, error) {
	// Requirement 10.11: resolve the per-App runtime BEFORE the job row exists.
	// A missing registration must leave no trace in the database.
	rt, ok := o.registry.Get(appID)
	if !ok || rt.Sender == nil {
		return db.BroadcastResult{}, fmt.Errorf("%w: %s", ErrAppNotConfigured, appID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer cancel()

	o.bcMu.Lock()
	if o.bcClosed {
		o.bcMu.Unlock()
		return db.BroadcastResult{}, ErrShuttingDown
	}
	created, cur, err := o.db.CreateBroadcastJob(ctx, appID, reqID, msg)
	if err != nil {
		o.bcMu.Unlock()
		return db.BroadcastResult{}, err
	}
	if !created {
		// Idempotent replay: a job already exists for this (app_id, request_id).
		// Return its full current result (counts + error_summary) and resend
		// nothing. No worker is started, so no terminal notification can be
		// produced a second time either.
		o.bcMu.Unlock()
		return cur, nil
	}
	o.bcWG.Add(1)
	o.bcMu.Unlock()

	go func() {
		defer o.bcWG.Done()
		// Hand the ALREADY RESOLVED runtime to the worker: runBroadcast is a
		// separate method running on its own goroutine, so rt is not otherwise
		// in its scope, and re-looking it up would add a second resolution point
		// for the Sender, the admin open_id and the log tag.
		o.runBroadcast(rt, appID, reqID, msg)
	}()

	return db.BroadcastResult{AppID: appID, RequestID: reqID, Status: BroadcastStatusAccepted}, nil
}

// GetBroadcast returns the persisted status of one App's broadcast job by
// request_id, or db.ErrBroadcastNotFound when none exists. It is the read-only
// replay path the channel layer uses so a repeated / post-restart confirm echoes
// the existing status instead of resending (requirements 10.4, 10.9). The appID
// scope is part of the key: the same request_id under a different App_ID is a
// different job and is never returned here. Like the other broadcast DB ops it
// uses an independent bounded context so a shutdown cancel cannot turn the read
// into a spurious failure.
func (o *IO) GetBroadcast(appID, reqID string) (db.BroadcastResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer cancel()
	return o.db.GetBroadcast(ctx, appID, reqID)
}

// runBroadcast is the broadcast worker goroutine body for ONE App. rt is the
// runtime captured at acceptance time (not a fresh registry lookup), which is
// what keeps the Sender, the administrator open_id and the log tag fixed for the
// whole run (requirement 10.5).
//
// It enforces the pending->running conditional send gate (requirement 13.12 /
// P1-1) BEFORE any send can happen, then fans out to every unique recipient OF
// THIS APP, then hands the outcome to finalize for the single-linearization-point
// terminal write.
//
// The send gate is mandatory: only after MarkBroadcastRunning returns ok == true
// (RowsAffected == 1, exclusive ownership of a still-pending job of this App) may
// sending begin. On a running-update error, the worker records the raw error,
// makes a best-effort pending->failed write, and returns WITHOUT sending. On
// ok == false (the job is no longer pending — concurrently owned or already
// terminal), it returns WITHOUT sending, defensively.
//
// An EMPTY recipient set is not a special case: the loop simply never runs, the
// Sender is never called, total/sent/failed all stay 0 and the job is finalized
// done (interrupted if the gate has closed). The administrator learns of the
// completion ONLY through the terminal notification emitted by
// emitBroadcastTerminal — no separate "finished" message is ever sent for the
// same (App_ID, request_id) (requirement 10.12), so an empty recipient set and a
// non-empty one produce the identical message count: one acceptance receipt
// (synchronous) plus one terminal notification (asynchronous).
func (o *IO) runBroadcast(rt *AppRuntime, appID, reqID, msg string) {
	// term accumulates what the terminal-state exit needs.
	var term bcTerminal

	// THE SINGLE TERMINAL EXIT. Installed as the FIRST defer, before any return
	// can be reached, so it structurally covers EVERY exit path of this worker —
	// the two normal finalize paths (send loop finished / recipient query failed)
	// AND the two defensive paths that never reach finalize (MarkBroadcastRunning
	// erroring into the fallback MarkBroadcastFailed, and the conditional update
	// matching 0 rows). Being the first defer also makes it the LAST to run
	// (defers are LIFO), so the DB-timeout cancels below have already fired by
	// then — harmless, because the exit derives its own independent context.
	//
	// This "one defer, all returns" shape is what makes requirement 10.18's last
	// sentence structural rather than reviewed: every ACCEPTED broadcast triggers
	// EXACTLY ONE staging release, because a worker exists iff the broadcast was
	// accepted and this defer runs exactly once per worker (requirement 10.14).
	// It is also why an idempotent replay can never produce a second terminal
	// notification: a replay starts no worker, so it never enters here at all.
	defer func() { o.emitBroadcastTerminal(rt, appID, reqID, &term) }()

	// --- pending -> running send gate (P1-1) --------------------------------
	rctx, rcancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer rcancel()

	ok, err := o.db.MarkBroadcastRunning(rctx, appID, reqID)
	if err != nil {
		// Raw error goes only to the log / aggregation, never to a card.
		o.recordBcErr(fmt.Errorf("%s %s mark running: %w", rt.App.LogTag(), reqID, err))
		// Best-effort pending -> failed. If this write also fails the job stays
		// pending and startup recovery (RecoverInterruptedBroadcasts) will later
		// mark it interrupted.
		failedOK, ferr := o.db.MarkBroadcastFailed(rctx, appID, reqID, broadcastStartupFailedSummary)
		if ferr != nil {
			o.recordBcErr(fmt.Errorf("%s %s mark failed fallback: %w", rt.App.LogTag(), reqID, ferr))
		}
		// Record only. MarkBroadcastFailed is itself a conditional update
		// (WHERE status='pending' AND app_id=?), so its affected count is this
		// path's `transitioned`: winning it means THIS worker owns the terminal
		// state and therefore owes the one terminal log + notification, which the
		// defer at the top emits.
		if failedOK {
			term.status = db.BroadcastStatusFailed
			term.transitioned = true
		}
		return // NEVER send
	}
	if !ok {
		// affected == 0: the job is not pending (already owned by a concurrent
		// worker of this App, or already terminal). Defensive: NEVER send, never
		// write back, and claim no terminal transition — whoever owns the
		// terminal state reports it.
		return
	}

	// Ownership acquired. Fetch THIS App's recipients on an INDEPENDENT bounded
	// context so a Stop cancel cannot turn the query into a spurious failure
	// (only the send loop below honors bcCtx). The appID scope is what makes the
	// recipient set exactly "the deduplicated open_ids owned by this App"
	// (requirement 10.3).
	uctx, ucancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer ucancel()
	users, err := o.db.SelectAllUniqueLarkIDs(uctx, appID)
	if err != nil {
		// Recipient query failed: finalize as failed (or interrupted if the gate
		// closed first) — NEVER done (requirement 13.9). The recipient count is
		// unknown on a query failure, so total stays 0 (P1-1). The raw cause is
		// recorded for diagnosis; only the safe summary reaches the card.
		o.finalize(rt, appID, reqID, db.BroadcastStatusFailed, 0, 0, 0,
			broadcastRecipientsFailedSummary, fmt.Errorf("select users: %w", err), &term)
		return
	}
	// total is the resolved recipient count. It is threaded into finalize so the
	// terminal write persists it (P1-1): CreateBroadcastJob inserts total = 0, so
	// without this the BroadcastResult would always report Total = 0.
	total := len(users)

	sent, failed := 0, 0
	for _, uid := range users {
		if o.bcCtx.Err() != nil {
			// bcCtx cancellation only stops sending sooner; it does NOT decide
			// the final state (that is finalize's job, under bcMu).
			break
		}
		// Only this App's Sender, for every recipient (requirement 10.5).
		if e := rt.Sender.SendText(o.bcCtx, uid, msg); e != nil {
			failed++
		} else {
			sent++
		}
	}

	summ := ""
	if failed > 0 {
		summ = fmt.Sprintf("%d 封发送失败", failed)
	}
	// "done" is only the intent; finalize decides done-vs-interrupted under bcMu.
	o.finalize(rt, appID, reqID, db.BroadcastStatusDone, total, sent, failed, summ, nil, &term)
}

// finalize is THE SINGLE LINEARIZATION POINT for a broadcast's terminal state
// (requirement 13.8). Acquiring bcMu — the same lock StopBroadcasts uses to set
// bcClosed — is the point at which done-vs-interrupted is decided EXACTLY ONCE:
//
//   - if finalize takes bcMu first and reads bcClosed == false, the job is done
//     (a Stop arriving afterwards legitimately loses the race — the broadcast had
//     already completed before shutdown began);
//   - if StopBroadcasts takes bcMu first (setting bcClosed == true), finalize
//     then reads true and downgrades a would-be "done" to "interrupted".
//
// The gate is process-wide, not per App: "we are shutting down" is a property of
// the process, so every App's in-flight broadcast is judged against the same
// bcClosed under the same lock.
//
// A "failed" outcome (recipient-query failure) is preserved as-is: only the
// done -> interrupted downgrade is gated on bcClosed.
//
// The decision is made under the lock; the DB write happens OUTSIDE it, on an
// INDEPENDENT cleanup context (context.Background() + timeout, NOT derived from
// bcCtx) so that bcCancel — which cancels in-flight sends — cannot stop the
// terminal write from landing while the DB is still open during shutdown. This
// deliberately does NOT use repeated unlocked bcCtx.Err() checks to decide the
// final state (that leaves a TOCTOU window; the lock does not).
//
// FinishBroadcast is itself a conditional write (WHERE status='running' AND
// app_id=?), so a late or duplicate finalize can never overwrite an
// already-terminal job, an illegal pending->terminal jump matches zero rows, and
// another App's job with the same request_id is not matched at all. Its affected
// count is recorded in *term as this worker's `transitioned` flag: winning that
// conditional update exactly once per key is what makes "at most one terminal
// notification" structural (requirement 10.16).
//
// total is the resolved recipient count, persisted by FinishBroadcast so the
// BroadcastResult reports an accurate Total (P1-1). It is 0 only when the
// recipient count could not be resolved (the recipient query failed).
//
// rt is the runtime captured at acceptance time; it is threaded through so the
// terminal-state exit reports under this App's own log tag and administrator.
func (o *IO) finalize(rt *AppRuntime, appID, reqID, desired string,
	total, sent, failed int, summary string, cause error, term *bcTerminal) {
	o.bcMu.Lock()
	status := desired
	if o.bcClosed && desired == db.BroadcastStatusDone {
		status = db.BroadcastStatusInterrupted
	}
	o.bcMu.Unlock()

	cctx, cancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer cancel()
	// These recorded values are consumed by emitBroadcastTerminal, the single
	// terminal exit deferred at the top of runBroadcast. They are recorded BEFORE
	// the write so a write error still leaves the decided status in *term; the
	// notification itself, however, is gated on `transitioned` below, so a failed
	// write notifies nobody.
	term.status = status
	term.total = total
	term.sent = sent
	term.failed = failed
	affected, e := o.db.FinishBroadcast(cctx, appID, reqID, status, total, sent, failed, summary)
	if e != nil {
		o.recordBcErr(fmt.Errorf("%s %s finish(%s): %w", rt.App.LogTag(), reqID, status, e))
	}
	term.transitioned = affected
	if cause != nil {
		// Raw cause is aggregated / logged only — never persisted to
		// error_summary nor shown on a card (requirement 13.13).
		o.recordBcErr(fmt.Errorf("%s %s: %w", rt.App.LogTag(), reqID, cause))
	}
}

// emitBroadcastTerminal is THE single implementation point of a broadcast
// worker's terminal wrap-up. It is invoked from the defer installed at the top of
// runBroadcast, so it runs EXACTLY ONCE per worker, on every exit path
// (requirement 10.18). It does three things, in this order:
//
//	① terminal log (requirement 14.11) — only when this worker actually reached
//	   the terminal state, so the same (App_ID, request_id) can never produce two
//	   terminal lines;
//	② terminal notification (requirement 10.16) — same condition, plus "this App
//	   has an administrator configured"; best-effort, never touching persisted
//	   state;
//	③ staging release (requirements 10.14, 10.18) — UNCONDITIONAL, including the
//	   defensive paths that reached no terminal state at all, because a staging
//	   entry that is never released keeps counting against that App's pending
//	   capacity forever. bcFinalizer is idempotent by contract, so an extra call
//	   is harmless while a missing one leaks capacity.
//
// The ordering matters only in that ③ must not be skipped by an early return in
// ① or ②: nothing here returns early, and ② swallows its own errors.
//
// term is taken by pointer because the defer captures it before the exit paths
// have filled it in; the values read here are the ones written by whichever path
// actually ran.
func (o *IO) emitBroadcastTerminal(rt *AppRuntime, appID, reqID string, term *bcTerminal) {
	// ① Terminal log. rt.App.LogTag() supplies `app=` (+ `app_name=` when a name
	// is configured), and the remaining keys carry request_id, the terminal
	// status value and the three counts. Only THIS App's identity and counts
	// appear — no other App_ID, open_id or count (requirement 14.11).
	if term.transitioned {
		log.Printf("io: %s request_id=%s broadcast_status=%s total=%d sent=%d failed=%d",
			rt.App.LogTag(), reqID, term.status, term.total, term.sent, term.failed)
	}

	// ② Terminal notification. Gated on the SAME `transitioned` flag as the log,
	// so the notification count and the terminal-log count are always equal. An
	// App with no admin_open_id has nowhere to send it (requirement 2.7 /
	// 10.6): broadcasting is unavailable for such an App, so this is unreachable
	// in practice and simply skipped rather than treated as an error.
	if term.transitioned && rt.App.HasAdmin() {
		o.notifyBroadcastTerminal(rt, appID, reqID, term)
	}

	// ③ Staging release. Unconditional (nil only when no channel layer is wired,
	// e.g. io-only tests). term.status is the empty string on the defensive path
	// that reached no terminal state — the entry must still be released, which is
	// precisely why the callback's contract is "remove unconditionally".
	if o.bcFinalizer != nil {
		o.bcFinalizer.BroadcastFinalized(appID, reqID, term.status)
	}
}

// notifyBroadcastTerminal pushes the one terminal notification for this
// (App_ID, request_id) to the App's own administrator (requirement 10.16).
//
// Every constraint of requirement 10.16 is met structurally:
//
//   - THIS App's Sender to THIS App's admin_open_id: both come from the runtime
//     captured at acceptance time, so no registry lookup happens here and another
//     App's Sender or administrator is unreachable (requirement 10.5);
//   - bounded context INDEPENDENT of the shutdown cancel: derived from
//     context.Background(), never from bcCtx / appCtx;
//   - does not block terminal persistence: it runs after FinishBroadcast (or
//     MarkBroadcastFailed) has already returned;
//   - does not block graceful shutdown: synchronous inside the worker, bounded by
//     broadcastNotifyTimeout, and deliberately NOT in a new goroutine (see that
//     const);
//   - does not change persisted state: this path executes NO SQL — it only reads
//     *term;
//   - failure is log-only: one line carrying App_ID (via LogTag), request_id and
//     the reason. No retry, no error propagated, no state change.
//
// During shutdown the `interrupted` notification will very likely fail: event
// receiving has already stopped and the platform connection is closing. That is
// EXPECTED degradation, not a defect — the terminal state is already persisted,
// so the administrator's next query for that request_id reads `interrupted`.
// Calling the send "best-effort" in requirement 10.16 exists to cover exactly
// this case.
func (o *IO) notifyBroadcastTerminal(rt *AppRuntime, appID, reqID string, term *bcTerminal) {
	ctx, cancel := context.WithTimeout(context.Background(), broadcastNotifyTimeout)
	defer cancel()

	text := o.formatBroadcastTerminal(appID, reqID, term)
	if err := rt.Sender.SendText(ctx, rt.App.AdminOpenID, text); err != nil {
		log.Printf("io: WARNING %s request_id=%s broadcast_status=%s notify admin failed: %v",
			rt.App.LogTag(), reqID, term.status, err)
	}
}

// formatBroadcastTerminal renders the terminal notification body (requirement
// 10.9): the terminal status value, the request_id, the App_ID, and the three
// persisted counts (recipient total / delivered / failed).
//
// The localized sentence comes from the i18n catalog, whose three terminal keys
// carry request_id plus the counts but deliberately no App_ID placeholder — a
// receipt must not read like an inventory of the deployment's Apps. Requirement
// 10.9 nonetheless requires the notification to identify its own App and to carry
// the machine-readable terminal status value, so a compact trailer supplies both.
// It names ONLY this App: no other App_ID, open_id or count can appear here,
// since every value is taken from this worker's own (appID, reqID, term).
//
// The language is Global_Config's default_lang rather than the administrator's
// stored preference: resolving that preference would mean a DB read, and this
// path must execute no SQL (requirement 10.16 — the notification must not be
// able to disturb, or be disturbed by, persistence).
//
// sent + failed <= total holds by construction: both counters are incremented in
// the same loop over the recipient slice whose length is total (requirement 10.9,
// last sentence).
func (o *IO) formatBroadcastTerminal(appID, reqID string, term *bcTerminal) string {
	var key string
	switch term.status {
	case db.BroadcastStatusFailed:
		key = "broadcast_terminal_failed"
	case db.BroadcastStatusInterrupted:
		key = "broadcast_terminal_interrupted"
	default: // db.BroadcastStatusDone — the only remaining terminal state
		key = "broadcast_terminal_done"
	}
	body := i18n.Tf(key, o.cfg.DefaultLang, reqID, term.total, term.sent, term.failed)
	return fmt.Sprintf("%s\napp_id=%s request_id=%s broadcast_status=%s",
		body, appID, reqID, term.status)
}
