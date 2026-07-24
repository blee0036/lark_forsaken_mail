package io

import (
	"context"
	"errors"
	"fmt"
	"time"

	"lark-forsaken-mail/internal/db"
)

// ErrShuttingDown is returned by StartBroadcast when the broadcast mutex gate is
// already closed (StopBroadcasts has run). It signals that the service is
// shutting down, so NO job is created and NO "accepted" receipt is issued
// (requirement 13.6). The channel layer (task 14.4 / 14.6) maps this to a
// "服务关停中" receipt so the administrator learns the broadcast was refused
// rather than silently dropped.
var ErrShuttingDown = errors.New("io: shutting down")

// broadcastStatusAccepted is the transient status StartBroadcast returns for a
// freshly-accepted broadcast. It is NOT a persisted broadcast_job state (the
// persisted state machine is pending -> running -> done|failed|interrupted, see
// db package): "accepted" only tells the caller the job was queued and a worker
// launched. The channel layer renders it as the immediate "已受理" reply
// (requirement 13.4).
const broadcastStatusAccepted = "accepted"

// broadcastDBTimeout bounds every broadcast-related DB operation that must NOT
// be tied to bcCtx: creating/reading the job, the pending->running send gate,
// the recipient query, and the terminal finalize write. Using an independent
// context.Background() with this timeout (rather than bcCtx) is deliberate — a
// Stop cancel must be able to end in-flight *sends* early, but must not turn the
// recipient query into a spurious failure nor prevent the terminal write from
// landing while the DB is still open during shutdown (requirements 13.8, 13.9).
const broadcastDBTimeout = 5 * time.Second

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

// StartBroadcast queues an administrator broadcast under the broadcast mutex gate
// and launches its worker (requirements 13.6, 13.3, 13.13). The gate critical
// section — "check !bcClosed, create the job, and bcWG.Add(1)" — runs entirely
// under bcMu, the SAME lock StopBroadcasts uses to set bcClosed. Holding all
// three under one lock is what eliminates the Add/Wait race: a StopBroadcasts
// that has closed the gate can never observe a half-registered worker, and a
// StartBroadcast that adds to bcWG can never do so after the gate closed.
//
// Outcomes:
//   - gate closed  -> ErrShuttingDown, with NO job created and NO worker started;
//   - create error -> the error, no worker started;
//   - already exists (idempotent replay: double click / redelivered event /
//     restart replay) -> the FULL existing BroadcastResult (terminal counts +
//     error_summary), with NO resend (no worker started);
//   - freshly created -> {RequestID, Status:"accepted"}, worker launched.
//
// The job-creation DB call uses an independent bounded context (NOT bcCtx): the
// job must still be created / read back even as shutdown begins.
func (o *IO) StartBroadcast(reqID, msg string) (db.BroadcastResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer cancel()

	o.bcMu.Lock()
	if o.bcClosed {
		o.bcMu.Unlock()
		return db.BroadcastResult{}, ErrShuttingDown
	}
	created, cur, err := o.db.CreateBroadcastJob(ctx, reqID, msg)
	if err != nil {
		o.bcMu.Unlock()
		return db.BroadcastResult{}, err
	}
	if !created {
		// Idempotent replay: a job already exists. Return its full current
		// result (counts + error_summary) and resend nothing.
		o.bcMu.Unlock()
		return cur, nil
	}
	o.bcWG.Add(1)
	o.bcMu.Unlock()

	go func() {
		defer o.bcWG.Done()
		o.runBroadcast(reqID, msg)
	}()

	return db.BroadcastResult{RequestID: reqID, Status: broadcastStatusAccepted}, nil
}

// GetBroadcast returns the persisted status of a broadcast job by request_id,
// or db.ErrBroadcastNotFound when none exists. It is the read-only replay path
// the channel layer uses so a repeated / post-restart confirm echoes the
// existing status instead of resending (requirement 13.3 / 13.13). Like the
// other broadcast DB ops it uses an independent bounded context so a shutdown
// cancel cannot turn the read into a spurious failure.
func (o *IO) GetBroadcast(reqID string) (db.BroadcastResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer cancel()
	return o.db.GetBroadcast(ctx, reqID)
}

// runBroadcast is the broadcast worker goroutine body. It enforces the
// pending->running conditional send gate (requirement 13.12 / P1-1) BEFORE any
// send can happen, then fans out to every unique recipient, then hands the
// outcome to finalize for the single-linearization-point terminal write.
//
// The send gate is mandatory: only after MarkBroadcastRunning returns ok == true
// (RowsAffected == 1, exclusive ownership of a still-pending job) may sending
// begin. On a running-update error, the worker records the raw error, makes a
// best-effort pending->failed write, and returns WITHOUT sending. On ok == false
// (the job is no longer pending — concurrently owned or already terminal), it
// returns WITHOUT sending, defensively.
func (o *IO) runBroadcast(reqID, msg string) {
	// --- pending -> running send gate (P1-1) --------------------------------
	rctx, rcancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer rcancel()

	ok, err := o.db.MarkBroadcastRunning(rctx, reqID)
	if err != nil {
		// Raw error goes only to the log / aggregation, never to a card.
		o.recordBcErr(fmt.Errorf("%s mark running: %w", reqID, err))
		// Best-effort pending -> failed. If this write also fails the job stays
		// pending and startup recovery (RecoverInterruptedBroadcasts) will later
		// mark it interrupted.
		if _, ferr := o.db.MarkBroadcastFailed(rctx, reqID, broadcastStartupFailedSummary); ferr != nil {
			o.recordBcErr(fmt.Errorf("%s mark failed fallback: %w", reqID, ferr))
		}
		return // NEVER send
	}
	if !ok {
		// affected == 0: the job is not pending (already owned by a concurrent
		// worker, or already terminal). Defensive: NEVER send, never write back.
		return
	}

	// Ownership acquired. Fetch recipients on an INDEPENDENT bounded context so a
	// Stop cancel cannot turn the query into a spurious failure (only the send
	// loop below honors bcCtx).
	uctx, ucancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer ucancel()
	users, err := o.db.SelectAllUniqueLarkIDs(uctx)
	if err != nil {
		// Recipient query failed: finalize as failed (or interrupted if the gate
		// closed first) — NEVER done (requirement 13.9). The recipient count is
		// unknown on a query failure, so total stays 0 (P1-1). The raw cause is
		// recorded for diagnosis; only the safe summary reaches the card.
		o.finalize(reqID, db.BroadcastStatusFailed, 0, 0, 0, broadcastRecipientsFailedSummary,
			fmt.Errorf("select users: %w", err))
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
		if e := o.sender.SendText(o.bcCtx, uid, msg); e != nil {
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
	o.finalize(reqID, db.BroadcastStatusDone, total, sent, failed, summ, nil)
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
// FinishBroadcast is itself a conditional write (WHERE status='running'), so a
// late or duplicate finalize can never overwrite an already-terminal job, and an
// illegal pending->terminal jump matches zero rows.
//
// total is the resolved recipient count, persisted by FinishBroadcast so the
// BroadcastResult reports an accurate Total (P1-1). It is 0 only when the
// recipient count could not be resolved (the recipient query failed).
func (o *IO) finalize(reqID, desired string, total, sent, failed int, summary string, cause error) {
	o.bcMu.Lock()
	status := desired
	if o.bcClosed && desired == db.BroadcastStatusDone {
		status = db.BroadcastStatusInterrupted
	}
	o.bcMu.Unlock()

	cctx, cancel := context.WithTimeout(context.Background(), broadcastDBTimeout)
	defer cancel()
	if _, e := o.db.FinishBroadcast(cctx, reqID, status, total, sent, failed, summary); e != nil {
		o.recordBcErr(fmt.Errorf("%s finish(%s): %w", reqID, status, e))
	}
	if cause != nil {
		// Raw cause is aggregated / logged only — never persisted to
		// error_summary nor shown on a card (requirement 13.13).
		o.recordBcErr(fmt.Errorf("%s: %w", reqID, cause))
	}
}
