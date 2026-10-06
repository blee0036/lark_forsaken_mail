package lark

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	appio "lark-forsaken-mail/internal/io"
)

// ---------------------------------------------------------------------------
// Broadcast orchestration (requirement 13) — the channel layer's SINGLE home
// ---------------------------------------------------------------------------
//
// This file owns the administrator-broadcast flow for the Lark channel layer,
// end to end: generating the server-side request_id, storing the pending
// message between the /send_all command and its confirm-card callback, the
// admin re-check, the call into io.StartBroadcast, and the state-machine receipt
// that turns a db.BroadcastResult into localized user-facing text. It is the
// counterpart of the io broadcast task group (internal/io/broadcast.go, which
// owns the mutex gate, the pending->running send gate, and the single
// linearization point) and the db state machine (internal/db/broadcast.go).
//
// Layering / entry points: the two entry points stay where they naturally sit
// and simply CALL INTO this file (they are single dispatch cases):
//   - commands.go's runCommand routes "/send_all" to cmdSendAll (below);
//   - dispatch.go's onCardAction routes actionBroadcastConfirm to
//     cardBroadcastConfirm (below), and actionBroadcastCancel to
//     cardBroadcastCancel (below), which re-checks admin_open_id (exactly like
//     confirm) before discarding the pending entry; the generic actionCancel
//     routes to the state-free cardCancel in dispatch.go.
// Neither entry point touches the event lifecycle or the dedup gate — that is
// the wrapper's job (requirement 2.9); like every other handler these return the
// dedup.Outcome the guard uses to Commit or Abort.
//
// Security invariants enforced here:
//   - the request_id is generated SERVER-SIDE with crypto/rand and is never
//     taken from the client; the confirm card carries only the request_id, never
//     the message (requirements 13.1, 17.2);
//   - the confirm is authorized by the trusted event-sender open_id against
//     admin_open_id, never by any value in the callback payload (requirements
//     13.2, 17.2, 17.4);
//   - only the safe, length-bounded, sanitized ErrorSummary produced by the io /
//     db layers is ever shown on a card; raw errors / tokens / stacks stay in
//     logs (requirement 13.13).

const (
	// pendingBroadcastTTL is how long a pending entry stays valid after creation
	// (requirement 10.7). It bounds only open/confirming entries — an accepted
	// (running) broadcast never expires (requirement 10.18).
	pendingBroadcastTTL = 10 * time.Minute
	// maxPendingPerApp is the valid-entry ceiling PER App_ID (requirements 10.7,
	// 10.18). Because running entries count too, it simultaneously bounds a
	// single App's number of concurrently in-flight broadcasts.
	maxPendingPerApp = 100
)

// ErrTooManyPending reports that an App_ID has reached maxPendingPerApp valid
// entries even after the lazy purge, so a new broadcast request is REJECTED
// (requirement 10.7). The store deliberately evicts nothing: dropping the
// oldest entry would silently void a confirmation card the administrator just
// received (design decision D10).
var ErrTooManyPending = errors.New("lark: too many pending broadcasts for this app")

// Event type identifiers passed to requireBroadcastAdmin so a refusal is logged
// with the same event_type value the generic event wrappers use (requirement
// 14.5). They mirror bot.go's eventTypeOf fallbacks; they are duplicated as
// constants here because a broadcast entry point receives only the already
// decoded operator / lang / payload fields, not the raw SDK event.
const (
	// evTypeMessage is the /send_all administrator command entry (commands.go).
	evTypeMessage = "im.message.receive_v1"
	// evTypeCardAction is the confirm / cancel card callback entry (cards.go,
	// dispatch.go).
	evTypeCardAction = "card.action.trigger"
	// evTypeBotMenu is the bot-menu entry (menu.go). It is declared here — next
	// to the other two — because requireBroadcastAdmin is the single place all
	// three entries funnel through; task 15.8 passes it.
	evTypeBotMenu = "application.bot.menu_v6"
)

// ---------------------------------------------------------------------------
// /send_all command entry (requirement 13.1 / 13.2 / 13.5)
// ---------------------------------------------------------------------------

// cmdSendAll handles the administrator broadcast command for THIS App
// (requirements 8.2, 10.1, 10.6, 10.7, 10.11, 10.17, 13.1, 13.5). It is
// admin-only and (being a text command) private-chat only.
//
// The App the request belongs to is ALWAYS b.app.ID — the App that owns the
// connection which delivered the command. It is never read from the message
// text, a card value, a form value or a menu event_key (requirement 10.1), which
// is why no appID parameter exists: an entry point that cannot be told an App_ID
// cannot be tricked into using another App's.
//
// Every broadcast entry point walks the SAME five steps in the SAME order:
//
//	① admin configured?       requireBroadcastAdmin -> broadcast_no_admin       (10.6, 10.17)
//	② operator IS that admin? requireBroadcastAdmin -> broadcast_forbidden      (10.2)
//	③ Sender registered?      broadcastSenderReady  -> broadcast_app_unavailable (10.11)
//	④ staging                 pendingBc.put         -> broadcast_too_many_pending (10.7)
//	⑤ start                   (confirm only) io.StartBroadcast                  (10.4, 10.5)
//
// A missing message shows the usage hint (requirement 8.3); an over-long message
// is rejected (requirement 13.5). A valid message is stored SERVER-SIDE under a
// freshly generated request_id and a confirmation card is shown (requirement
// 13.1) — the broadcast is only started when the admin taps Confirm
// (cardBroadcastConfirm), so no send happens here.
func (b *Bot) cmdSendAll(ctx context.Context, operator, lang, arg string) (dedup.Outcome, error) {
	appID := b.app.ID // the receiving connection's App — never user input (10.1)

	// ① + ② in that fixed order (requirement 10.17).
	if reason, ok := b.requireBroadcastAdmin(operator, lang, evTypeMessage); !ok {
		return b.reply(ctx, operator, reason)
	}
	msg := strings.TrimSpace(arg)
	if msg == "" {
		return b.reply(ctx, operator, i18n.T("usage_send_all", lang))
	}
	// Cap at the preview length so the confirmation card shows the full message
	// (what the admin confirms is exactly what will be sent).
	if utf8.RuneCountInString(msg) > maxPreviewRunes {
		return b.reply(ctx, operator, i18n.T("broadcast_too_long", lang))
	}
	// ③ requirement 10.11: an App with no usable Sender cannot broadcast, so it
	// must not even reach the staging store — refuse before any state is created.
	if !b.broadcastSenderReady() {
		return b.reply(ctx, operator, i18n.T("broadcast_app_unavailable", lang))
	}

	requestID, err := newRequestID()
	if err != nil {
		// Fail closed: without an unguessable id, create NO pending entry and NO
		// confirmation card; a retryable backend error lets the platform redeliver.
		return b.backendError(operator, err)
	}
	// ④ staging, keyed by (App_ID, request_id): the same request_id under another
	// App_ID is a different entry and can never overwrite this one (10.7).
	if err := b.pendingBc.put(appID, requestID, msg); err != nil {
		if errors.Is(err, ErrTooManyPending) {
			// The App is at its valid-entry ceiling even after the purge: reject
			// this request and leave every existing valid entry intact (10.7).
			return b.reply(ctx, operator, i18n.T("broadcast_too_many_pending", lang))
		}
		return b.backendError(operator, err)
	}

	card, err := buildBroadcastConfirmCard(requestID, msg, lang)
	if err != nil {
		b.pendingBc.consume(appID, requestID) // roll back the freshly-put (open) entry on a build failure
		return b.backendError(operator, err)
	}
	outcome, serr := b.replyCard(ctx, operator, card)
	if outcome != dedup.Committed {
		// The confirmation could not be delivered; drop the pending entry so a
		// retry starts a clean confirmation under a fresh request_id.
		b.pendingBc.consume(appID, requestID)
	}
	return outcome, serr
}

// ---------------------------------------------------------------------------
// Confirm-card callback (requirement 13.1 / 13.2 / 13.3 / 13.4)
// ---------------------------------------------------------------------------

// cardBroadcastConfirm starts an administrator broadcast for THIS App
// (requirements 10.1, 10.2, 10.4, 10.5, 10.6, 10.10, 10.11, 10.13, 10.14, 10.15,
// 10.17, 10.18, 13.1, 13.4). It walks cmdSendAll's five steps ① .. ⑤ in the same
// fixed order, CLAIMS the message stored server-side under (App_ID, request_id)
// — reserving it before the blocking StartBroadcast so a concurrent cancel cannot
// discard it — and calls io.StartBroadcast with the App_ID of the connection that
// delivered the callback, never a value from the card payload.
//
// Before any lookup:
//
//   - no administrator configured for this App -> broadcast_no_admin, nothing
//     touched (requirements 10.6, 10.17);
//   - operator is not this App's administrator -> broadcast_forbidden, nothing
//     touched, no hint that other Apps exist (requirement 10.2);
//   - no Sender registered for this App -> broadcast_app_unavailable plus an
//     error log naming the App_ID (requirement 10.11);
//   - empty request_id -> "expired" (committed, no start).
//
// Then the claim decides, and only claimOK may start a broadcast:
//
//   - claimExpired -> the entry had outlived its TTL and this call's purge removed
//     it: no job, no send, "expired, start a new one" (requirements 10.10, 10.15);
//   - claimRunning -> already accepted and still sending: the persisted status is
//     replayed, Sender is not called, and the entry is left to its worker
//     (requirements 10.4, 10.18);
//   - claimInFlight (another confirm — a double-click or a redelivery — already
//     owns this id and its StartBroadcast is in flight) -> the admin is told it
//     is being processed (committed); NO DB lookup (that confirm's job row may
//     not be committed yet) and NO second send;
//   - claimMissing (the entry is gone: finalized / cancelled / lost across a
//     restart) -> replay the persisted broadcast_job status of THIS App
//     (requirements 10.4, 13.3, 13.13); only an id unknown to this App is
//     reported as expired.
//
// After StartBroadcast a SINGLE exit decides the staging transfer, keyed on
// "did a worker start?" — see the comment at that exit.
//
// The operator is admin-gated before any lookup, request_id is an unguessable,
// server-generated token, and every store / DB access is scoped to this App's
// App_ID, so a replay can never echo another user's or another App's broadcast.
//
// Race safety: the claim reserves the entry as phaseConfirming BEFORE the
// (up-to-5s) StartBroadcast, so a cancel that arrives while StartBroadcast is in
// flight returns cancelInFlight and leaves the entry alone; the worker-less exit
// then only removes (never re-creates) the entry, so a broadcast the admin was
// told was cancelled can never be resurrected.
//
// Idempotency (requirements 10.4, 13.3): the (App_ID, request_id) pair is the
// database idempotency key, so a double click / redelivered event / restart
// replay that still reaches io.StartBroadcast finds the existing job, resends
// nothing, and yields the replay receipt with the persisted counts and summary.
func (b *Bot) cardBroadcastConfirm(ctx context.Context, operator, lang, rawRequestID string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	appID := b.app.ID // the receiving connection's App — never the card value (10.1)

	// ① + ② in that fixed order (requirement 10.17): "nobody may broadcast here"
	// is answered before "you specifically may not", and neither answer mentions
	// that other Apps exist.
	if reason, ok := b.requireBroadcastAdmin(operator, lang, evTypeCardAction); !ok {
		return cardToast(toastError, reason), dedup.Committed, nil
	}
	// ③ requirement 10.11: refuse before the staging entry is claimed, so a
	// missing Sender leaves both the store and the database untouched.
	if !b.broadcastSenderReady() {
		return cardToast(toastError, i18n.T("broadcast_app_unavailable", lang)), dedup.Committed, nil
	}
	requestID := strings.TrimSpace(rawRequestID)
	if requestID == "" {
		return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
	}
	// ④ staging.
	msg, res := b.pendingBc.claim(appID, requestID)
	switch res {
	case claimExpired:
		// The confirm arrived after the entry's TTL; claim's purge already removed
		// it. Create no job, send nothing, tell the admin to start a new broadcast
		// (requirements 10.15, 10.10).
		return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
	case claimRunning:
		// Already accepted and still sending: replay the persisted status instead
		// of sending a second time, and leave the entry to its own worker
		// (requirements 10.4, 10.18).
		return b.replayBroadcastStatus(appID, requestID, lang)
	case claimInFlight:
		// Another confirm (double-click / redelivery) already owns this id and its
		// StartBroadcast is in flight. Report "being processed" and do NOT start a
		// second send. Deliberately no DB lookup here: that confirm's job row may
		// not be committed yet, so a replay could momentarily read "not found".
		return cardToast(toastInfo, i18n.T("broadcast_confirm_in_progress", lang)), dedup.Committed, nil
	case claimMissing:
		// The in-memory pending message is gone (already confirmed / evicted /
		// lost across a restart). Echo the persisted broadcast_job status rather
		// than a spurious "expired" (requirement 13.3 / 13.13).
		return b.replayBroadcastStatus(appID, requestID, lang)
	}
	// claimOK: this confirm now owns the entry; run the (blocking) StartBroadcast.

	// ⑤ start. The Sender used is the one the App_Registry indexes under THIS
	// App_ID and no other (requirement 10.5); io resolves it from appID.
	result, err := b.io.StartBroadcast(appID, requestID, msg)

	// ---- the SINGLE exit: "did a worker start?" decides the staging transfer --
	//
	// A worker started IF AND ONLY IF err == nil AND the status is the transient
	// "accepted". Every other combination means NO worker exists, therefore no
	// BroadcastFinalizer call will ever arrive for this (App_ID, request_id), so
	// this is the only place that can release the entry — hence one consume
	// covering all four worker-less outcomes: ErrShuttingDown, ErrAppNotConfigured,
	// a job-creation/read failure, and an idempotent replay (requirements 10.14,
	// 10.18). Conversely the accepted path must NOT consume: an accepted broadcast
	// keeps occupying its App's capacity until its terminal state, and its single
	// removal is owed by the worker's finalizer (requirement 10.18).
	if err != nil || result.Status != appio.BroadcastStatusAccepted {
		b.pendingBc.consume(appID, requestID)
		switch {
		case err == nil:
			// Idempotent replay: a job for this (App_ID, request_id) already
			// existed, so nothing was sent (Sender calls 0) and the persisted
			// status + totals are echoed back (requirements 10.4, 10.9).
			return cardToast(toastInfo, b.broadcastReceipt(requestID, result, nil, lang)), dedup.Committed, nil
		case errors.Is(err, appio.ErrShuttingDown):
			// Deterministic during shutdown: no job created, do not retry.
			return cardToast(toastWarning, i18n.T("broadcast_shutting_down", lang)), dedup.Committed, nil
		case errors.Is(err, appio.ErrAppNotConfigured):
			// Requirement 10.11: the registration vanished between step ③ and here.
			// The diagnosis (App_ID + missing-Sender reason) goes to the log only;
			// the admin sees the app-agnostic "temporarily unavailable" text.
			b.logf("ERROR broadcast refused request_id=%s app_id=%s has no registered sender: %v", requestID, appID, err)
			return cardToast(toastError, i18n.T("broadcast_app_unavailable", lang)), dedup.Committed, nil
		default:
			// Job creation / read-back failed, so nothing was launched and nothing
			// was sent. Retryable for the platform; the entry is gone, so a
			// redelivery starts from a clean state rather than a stale claim.
			return nil, dedup.Aborted, fmt.Errorf("lark: app %s: start broadcast %s: %w", appID, requestID, err)
		}
	}
	// Accepted: hand the entry over to the worker (open/confirming -> running).
	// markRunning is a no-op only if the entry has already disappeared, which
	// means some other path already performed the one owed removal.
	if !b.pendingBc.markRunning(appID, requestID) {
		b.logf("WARNING broadcast request_id=%s accepted but its staging entry was already gone", requestID)
	}
	return cardToast(toastSuccess, b.broadcastReceipt(requestID, result, nil, lang)), dedup.Committed, nil
}

// replayBroadcastStatus echoes the persisted status of an already-known
// broadcast when the in-memory pending entry is gone (a repeated confirm, a
// redelivery with a new event_id, or a click on the old card after a restart).
// If broadcast_job still holds the request_id, its current pending / running /
// done / failed / interrupted status is returned via broadcastReceipt — never a
// second send (requirement 13.3 / 13.13). A truly unknown id is genuinely
// expired; a backend read error is retryable.
// The lookup is scoped to appID, so a request_id that exists under a DIFFERENT
// App_ID reads as "not found" here and can never leak another App's status or
// counts (requirements 10.4, 10.9).
func (b *Bot) replayBroadcastStatus(appID, requestID, lang string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	result, err := b.io.GetBroadcast(appID, requestID)
	if err != nil {
		if errors.Is(err, db.ErrBroadcastNotFound) {
			// Genuinely unknown under THIS App: nothing was created, nothing sent
			// — tell the admin to start a new broadcast (requirement 10.10).
			return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
		}
		return nil, dedup.Aborted, fmt.Errorf("lark: app %s: replay broadcast %s: %w", appID, requestID, err)
	}
	return cardToast(toastInfo, b.broadcastReceipt(requestID, result, nil, lang)), dedup.Committed, nil
}

// cardBroadcastCancel cancels a pending administrator broadcast (requirements
// 13.2, 17.2, 17.4). Cancelling a pending broadcast is an admin-only state
// change, so — exactly like cardBroadcastConfirm — it authorizes against the
// trusted event-sender open_id, NEVER a value from the (client-visible,
// untrusted) callback payload:
//
//   - non-admin operator -> deterministic rejection (toast, committed) with the
//     pending entry left UNCHANGED (it never touches the store), so a non-admin
//     who can see or forge the card value can no longer evict the admin's pending
//     confirmation and force a later "expired";
//   - empty request_id -> "expired" (committed), nothing to cancel;
//   - admin, entry still open (cancelDone) -> discard it and confirm with the
//     cancelled toast;
//   - admin, a confirm already claimed it (cancelInFlight) -> the entry is left
//     for the in-flight confirm and the admin is told honestly that it is being
//     processed and can no longer be cancelled — it NEVER falsely reports a
//     cancel while a confirm's StartBroadcast is in flight, which is what let a
//     "cancelled" broadcast still go out;
//   - admin, no such entry (cancelMissing) -> "expired" (committed): it was
//     already consumed / cancelled / evicted, so do NOT claim a cancel happened.
func (b *Bot) cardBroadcastCancel(ctx context.Context, operator, lang, rawRequestID string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	appID := b.app.ID // the receiving connection's App — never the card value (10.1)

	// ① + ② in that fixed order (requirement 10.17). Cancelling is an admin-only
	// state change, so it is gated exactly like confirm.
	if reason, ok := b.requireBroadcastAdmin(operator, lang, evTypeCardAction); !ok {
		return cardToast(toastError, reason), dedup.Committed, nil
	}
	// Step ③ is deliberately skipped: a cancel sends nothing, so it needs no
	// Sender and must stay available even for an App whose Sender is missing.
	requestID := strings.TrimSpace(rawRequestID)
	if requestID == "" {
		return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
	}
	switch b.pendingBc.cancel(appID, requestID) {
	case cancelDone:
		return cardToast(toastInfo, i18n.T("dismiss_cancelled", lang)), dedup.Committed, nil
	case cancelInFlight, cancelRunning:
		// A confirm already claimed it, or it is already accepted and sending:
		// report honestly, do not fake a cancel (requirement 10.14).
		return cardToast(toastWarning, i18n.T("broadcast_cancel_in_progress", lang)), dedup.Committed, nil
	default: // cancelMissing
		return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
	}
}

// ---------------------------------------------------------------------------
// State-machine receipt (requirement 13.11 / 13.13)
// ---------------------------------------------------------------------------

// broadcastReceipt maps the outcome of io.StartBroadcast (or of a status replay)
// to a localized receipt for ONE App's broadcast (requirements 10.4, 10.9, 13.1,
// 13.4, 13.11, 13.13).
//
// It is PURE: it renders text and logs nothing, which is why it needs no App_ID.
// The one line this rendering used to emit — requirement 10.9's count anomaly —
// now belongs to (*Bot).broadcastReceipt, the thin wrapper every production call
// site goes through, so that line can carry this App's identity through the
// single log exit (requirement 14.1). Callers that only need the text (an
// assertion computing the receipt a handler must have produced) use this
// function directly.
//
// requestID is the request_id of the request, passed explicitly because the
// error paths carry a ZERO db.BroadcastResult and would otherwise have no
// identity to report at all.
//
// Two receipt shapes exist (requirement 10.9):
//
//   - the ACCEPTANCE receipt, returned right after a new job is queued: the
//     transient "accepted" status (not persisted) and the persisted "pending"
//     both render it;
//   - the IDEMPOTENT-REPLAY receipt, returned when a job for this (App_ID,
//     request_id) already exists: it names the request_id, the current status and
//     the recipient total / delivered / failed counts, and nothing is re-sent.
//
// The App_ID is intentionally absent from the user-visible wording (see the
// i18n catalog): it identifies the receipt in the LOGS, while a receipt itself
// must never expose another App's identifiers. failed / interrupted additionally
// append the "start a new broadcast" guidance plus the safe, sanitized
// ErrorSummary when present. Because ErrorSummary and the counts are persisted
// with the job, a receipt stays reproducible after a restart (requirement 13.13).
//
// Error precedence: shutdown -> "服务关停中" (requirement 13.1), a missing App
// registration -> the app-agnostic "temporarily unavailable" text (requirement
// 10.11), anything else -> a generic error (the caller treats a non-shutdown
// error as retryable and does not rely on this text).
func broadcastReceipt(requestID string, result db.BroadcastResult, startErr error, lang string) string {
	switch {
	case errors.Is(startErr, appio.ErrShuttingDown):
		return i18n.T("broadcast_shutting_down", lang)
	case errors.Is(startErr, appio.ErrAppNotConfigured):
		return i18n.T("broadcast_app_unavailable", lang)
	case startErr != nil:
		return i18n.T("toast_error", lang)
	}
	if result.Status == appio.BroadcastStatusAccepted || result.Status == db.BroadcastStatusPending {
		return i18n.T("broadcast_accepted", lang)
	}
	if broadcastStatusReplays(result.Status) {
		return broadcastReplayReceipt(requestID, result, lang)
	}
	return i18n.T("toast_error", lang)
}

// broadcastReceipt is the thin App-aware wrapper around the pure renderer of the
// same name, and is what every production call site uses.
//
// Its only added behaviour is requirement 10.9's count-anomaly report, emitted
// through (*Bot).logf — i.e. App.LogTag() — so the line carries app=<App_ID> and
// answers to the same `app=` filter as every other App-attributed line
// (requirements 14.1, 14.7). The warning used to be written with a bare
// log.Printf carrying only app_id=, which that filter misses entirely.
//
// The report is emitted only where the anomaly is actually rendered — the replay
// path, whose counts come from a persisted row — so the acceptance and error
// receipts stay as silent as they were before.
func (b *Bot) broadcastReceipt(requestID string, result db.BroadcastResult, startErr error, lang string) string {
	if startErr == nil && broadcastStatusReplays(result.Status) {
		if reported, inconsistent := broadcastCountsInconsistent(result); inconsistent {
			b.logf("WARNING broadcast counts inconsistent request_id=%s app_id=%s sent=%d failed=%d total=%d reported_total=%d",
				broadcastReceiptID(requestID, result), b.app.ID,
				result.Sent, result.Failed, result.Total, reported)
		}
	}
	return broadcastReceipt(requestID, result, startErr, lang)
}

// broadcastStatusReplays reports whether status is one of the four PERSISTED
// states that render the idempotent-replay receipt, as opposed to the transient
// "accepted" / persisted "pending" pair that render the acceptance receipt.
//
// It is the single source of that list, so the renderer and the wrapper's anomaly
// report can never disagree about which results carry counts worth judging.
func broadcastStatusReplays(status string) bool {
	switch status {
	case db.BroadcastStatusRunning, db.BroadcastStatusDone,
		db.BroadcastStatusFailed, db.BroadcastStatusInterrupted:
		return true
	default:
		return false
	}
}

// broadcastCountsInconsistent is the pure predicate behind requirement 10.9's
// count invariant: delivered + failed must never be reported as greater than the
// recipient total. It returns the total a receipt reports — the sum when the row
// violates the invariant, the recorded total otherwise — together with whether
// the violation happened, so the rendered text and the logged warning derive
// from ONE judgement rather than two copies of the comparison.
//
// A violating result can only come from a corrupt / partially written row: a
// worker writes total before it starts sending and sent / failed from the same
// tally, so the sum can never legitimately outgrow it.
func broadcastCountsInconsistent(result db.BroadcastResult) (reportedTotal int, inconsistent bool) {
	if sum := result.Sent + result.Failed; sum > result.Total {
		return sum, true
	}
	return result.Total, false
}

// broadcastReceiptID is the request_id a receipt reports: the persisted one when
// the row carries it, the explicitly passed identity when the result is zero. The
// renderer and the anomaly warning share it so the id in the log line and the id
// in the receipt cannot drift apart.
func broadcastReceiptID(requestID string, result db.BroadcastResult) string {
	if result.RequestID != "" {
		return result.RequestID
	}
	return requestID
}

// broadcastReplayReceipt renders the idempotent-replay receipt: request_id,
// current status and the three persisted counts (requirements 10.4, 10.9).
//
// It enforces requirement 10.9's count invariant on the way out — delivered +
// failed must never be reported as greater than the recipient total — by
// reporting broadcastCountsInconsistent's total, which raises an impossible tally
// to the sum and keeps the receipt internally consistent. Rendering stays pure:
// the anomaly WARNING that accompanies the clamp belongs to
// (*Bot).broadcastReceipt, which owns this App's log identity.
func broadcastReplayReceipt(requestID string, result db.BroadcastResult, lang string) string {
	id := broadcastReceiptID(requestID, result)
	total, _ := broadcastCountsInconsistent(result)
	text := i18n.Tf("broadcast_replay", lang, id, result.Status, total, result.Sent, result.Failed)
	switch result.Status {
	case db.BroadcastStatusFailed:
		text += "\n" + i18n.T("broadcast_failed", lang)
	case db.BroadcastStatusInterrupted:
		text += "\n" + i18n.T("broadcast_interrupted", lang)
	}
	return withBroadcastSummary(text, result.ErrorSummary, lang)
}

// withBroadcastSummary appends a safe, sanitized error summary to a base receipt
// when one is present (requirement 13.13). The summary is already length-bounded
// and cleaned by the DB layer; raw errors / tokens / stacks never reach here.
func withBroadcastSummary(base, summary, lang string) string {
	s := strings.TrimSpace(summary)
	if s == "" {
		return base
	}
	return base + "\n" + i18n.Tf("broadcast_summary", lang, s)
}

// ---------------------------------------------------------------------------
// Pending-broadcast registry (requirement 13.1 / 17.2)
// ---------------------------------------------------------------------------

// pendingKey is the store key. Keying by (App_ID, request_id) is what makes the
// same request_id under two different App_IDs two distinct entries that can
// never overwrite one another (requirement 10.7).
type pendingKey struct {
	appID     string
	requestID string
}

// pendingPhase is the lifecycle state of a single pending-broadcast entry
// (requirement 10.18):
//
//	phaseOpen       created; awaiting confirm or cancel; subject to the TTL purge
//	phaseConfirming a confirm owns it, StartBroadcast has not returned; subject
//	                to the TTL purge (no worker exists yet that would finalize it)
//	phaseRunning    accepted: a worker is running and has not reached a terminal
//	                state; NEVER removed by the TTL purge (requirement 10.13)
//
// The state machine also keeps a confirm and a concurrent cancel from both
// "winning": a confirm CLAIMS an entry (open -> confirming) before the blocking
// StartBroadcast, and a cancel can never discard an entry a confirm is already
// acting on (see pendingBroadcastStore).
type pendingPhase int

const (
	phaseOpen       pendingPhase = iota // created; awaiting confirm or cancel
	phaseConfirming                     // a confirm claimed it; StartBroadcast in-flight
	phaseRunning                        // accepted; worker running, terminal state pending
)

// pendingBroadcast is a broadcast awaiting the administrator's confirmation or
// already accepted and in flight. createdAt drives the TTL purge (age >= ttl,
// requirement 10.7); phase decides whether the purge may touch the entry at all.
type pendingBroadcast struct {
	message   string
	createdAt time.Time
	phase     pendingPhase
	// acceptedAt is when the entry moved to phaseRunning. It takes part in NO
	// decision (running entries never expire) and exists only for diagnosing a
	// broadcast that has not finalized for a long time.
	acceptedAt time.Time
}

// claimResult reports the outcome of pendingBroadcastStore.claim.
type claimResult int

const (
	claimOK       claimResult = iota // entry was open; caller now owns it (confirming)
	claimMissing                     // no entry for the key (finalized / cancelled / never existed)
	claimInFlight                    // another confirm already claimed the entry
	claimExpired                     // this call's purge just removed the key (requirement 10.15)
	claimRunning                     // the entry is phaseRunning: already accepted, still sending
)

// cancelResult reports the outcome of pendingBroadcastStore.cancel.
type cancelResult int

const (
	cancelDone     cancelResult = iota // an open entry was removed
	cancelInFlight                     // a confirm already claimed it; not cancelled
	cancelMissing                      // no entry for the key (already removed / expired / never existed)
	cancelRunning                      // the entry is already accepted and sending; cancel cannot take effect
)

// pendingBroadcastStore is a single, concurrency-safe registry shared by every
// App but accounted PER App_ID. It maps (App_ID, request_id) to the broadcast
// message awaiting confirmation — the message lives here between the /send_all
// command and the confirm-card callback so it is never carried in the
// (client-visible, untrusted) card value, which holds only the request_id
// (requirement 13.1 / 17.2).
//
// Bounding is per App and REJECTS rather than evicts (requirement 10.7): each
// App_ID may hold at most maxPerApp valid entries, and a request that arrives
// when the App is full gets ErrTooManyPending while every existing entry stays
// put. Liveness comes from the lazy purge instead of a background timer: all
// four entry points (put / get / claim / cancel) purge the App's expired
// open/confirming entries BEFORE counting, so a batch of abandoned
// confirmations can never block the App forever (requirement 10.13).
//
// A phaseRunning entry counts towards the limit and is never purged, so the
// ceiling also bounds the App's concurrently in-flight broadcasts
// (requirement 10.18). That is only leak-free because every accepted broadcast
// is removed exactly once, by the single defer at its worker's exit.
type pendingBroadcastStore struct {
	mu        sync.Mutex
	ttl       time.Duration
	maxPerApp int
	// now is the clock seam. Tests inject a fake clock so expiry is
	// deterministic instead of wall-clock dependent.
	now    func() time.Time
	m      map[pendingKey]pendingBroadcast
	perApp map[string]int // App_ID -> valid entry count, for the O(1) capacity test
}

// newPendingBroadcastStore returns a store admitting at most maxPerApp valid
// entries per App_ID, each valid for ttl (running entries excepted).
func newPendingBroadcastStore(maxPerApp int, ttl time.Duration) *pendingBroadcastStore {
	if maxPerApp < 1 {
		maxPerApp = 1
	}
	if ttl <= 0 {
		ttl = pendingBroadcastTTL
	}
	return &pendingBroadcastStore{
		ttl:       ttl,
		maxPerApp: maxPerApp,
		now:       time.Now,
		m:         make(map[pendingKey]pendingBroadcast),
		perApp:    make(map[string]int),
	}
}

// ---- the four entry points: each purges the App before doing anything else ---

// put records a fresh pending broadcast in phaseOpen for appID. It first purges
// that App's expired open/confirming entries; if the App STILL holds maxPerApp
// valid entries it returns ErrTooManyPending and removes nothing (requirement
// 10.7) — the caller must then create no confirmation card.
//
// A put on a key that already exists overwrites the message in place and leaves
// the App's count untouched (it is still one entry). A phaseRunning key is the
// one exception: it is left strictly alone, because a worker owes it exactly one
// removal and resetting it to open would break that accounting. request_ids are
// unguessable 128-bit tokens, so neither case occurs in practice.
func (s *pendingBroadcastStore) put(appID, requestID, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeAppLocked(appID)

	key := pendingKey{appID: appID, requestID: requestID}
	if cur, exists := s.m[key]; !exists {
		if s.perApp[appID] >= s.maxPerApp {
			return ErrTooManyPending
		}
		s.perApp[appID]++
	} else if cur.phase == phaseRunning {
		return ErrTooManyPending
	}
	s.m[key] = pendingBroadcast{message: message, createdAt: s.now(), phase: phaseOpen}
	return nil
}

// get is the read-only lookup used by status receipts. It purges first (so an
// expired entry is reported as absent, requirement 10.13) but never changes the
// phase of an entry it returns.
func (s *pendingBroadcastStore) get(appID, requestID string) (pendingBroadcast, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeAppLocked(appID)
	pb, ok := s.m[pendingKey{appID: appID, requestID: requestID}]
	return pb, ok
}

// claim atomically takes ownership of a pending broadcast for a confirm. ONLY a
// phaseOpen entry transitions (to phaseConfirming) and returns its message with
// claimOK, so the caller can run the blocking StartBroadcast while the entry
// stays reserved. Every other outcome forbids starting a broadcast:
//
//	claimInFlight — another confirm owns it and its StartBroadcast is in flight;
//	claimRunning  — the entry was already accepted and is still sending, so the
//	                caller must replay the persisted state, not send again
//	                (requirements 10.4, 10.18) and must NOT touch the entry;
//	claimExpired  — this call's own purge just removed the key, i.e. the confirm
//	                arrived after the TTL: the entry is gone and the caller
//	                reports "expired, start a new one" (requirements 10.15, 10.10);
//	claimMissing  — there was no such key to begin with (finalized / cancelled /
//	                lost across a restart).
//
// Because the transition happens under s.mu, a concurrent cancel either loses
// the race (the entry is already confirming, so cancel returns cancelInFlight)
// or wins it (the entry is gone, so claim returns claimMissing): never both.
func (s *pendingBroadcastStore) claim(appID, requestID string) (message string, res claimResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	purged := s.purgeAppLocked(appID)

	key := pendingKey{appID: appID, requestID: requestID}
	pb, ok := s.m[key]
	if !ok {
		if _, expired := purged[requestID]; expired {
			return "", claimExpired
		}
		return "", claimMissing
	}
	switch pb.phase {
	case phaseConfirming:
		return "", claimInFlight
	case phaseRunning:
		return "", claimRunning
	}
	pb.phase = phaseConfirming
	s.m[key] = pb
	return pb.message, claimOK
}

// cancel discards a pending broadcast on the admin's request (requirement
// 10.14). An open entry is removed and cancelDone is returned. A phaseConfirming
// entry is left untouched with cancelInFlight, and a phaseRunning entry is left
// untouched with cancelRunning — cancelling is only meaningful before a
// broadcast has been accepted, and reporting honestly beats claiming a cancel
// that cannot take effect. A missing (or just-expired) key yields cancelMissing,
// so the caller does not claim a cancel happened.
func (s *pendingBroadcastStore) cancel(appID, requestID string) cancelResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeAppLocked(appID)

	key := pendingKey{appID: appID, requestID: requestID}
	pb, ok := s.m[key]
	if !ok {
		return cancelMissing
	}
	switch pb.phase {
	case phaseConfirming:
		return cancelInFlight
	case phaseRunning:
		return cancelRunning
	}
	s.removeLocked(key)
	return cancelDone
}

// ---- transitions that are not entry points (no purge of their own) ----------

// markRunning moves a claimed entry from phaseConfirming to phaseRunning. It is
// called ONLY after StartBroadcast has actually launched a worker, and it
// deliberately KEEPS the entry: an accepted broadcast goes on occupying its
// App's capacity until it reaches a terminal state (requirement 10.18). It
// reports whether the transition happened (it is a no-op if the entry is gone
// or is no longer confirming).
func (s *pendingBroadcastStore) markRunning(appID, requestID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := pendingKey{appID: appID, requestID: requestID}
	pb, ok := s.m[key]
	if !ok || pb.phase != phaseConfirming {
		return false
	}
	pb.phase = phaseRunning
	pb.acceptedAt = s.now()
	s.m[key] = pb
	return true
}

// release returns a claimed entry to phaseOpen, but ONLY when it is still
// present and still confirming. It is a no-op otherwise, so it can NEVER recreate
// an entry a cancel or consume already removed (that is what closes the
// "cancelled broadcast revived" race: a confirm's failure-restore cannot
// resurrect an entry a concurrent cancel took).
//
// No production path calls it any more: cardBroadcastConfirm's single exit
// CONSUMES the entry on every worker-less outcome instead of releasing it,
// because a released entry would keep occupying the App's capacity with no worker
// owing its removal (requirements 10.7, 10.18). It is retained as the inverse of
// claim so the phase machine stays total and directly testable.
func (s *pendingBroadcastStore) release(appID, requestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := pendingKey{appID: appID, requestID: requestID}
	if pb, ok := s.m[key]; ok && pb.phase == phaseConfirming {
		pb.phase = phaseOpen
		s.m[key] = pb
	}
}

// consume removes the entry unconditionally and keeps the App's count in sync.
// It is idempotent. Exactly three situations trigger it:
//
//  1. the broadcast worker exits (its single defer), i.e. a terminal state or
//     one of the defensive exits (requirements 10.14, 10.18);
//  2. the administrator cancels (from cancel, above);
//  3. StartBroadcast returns WITHOUT having launched a worker — no worker means
//     no finalize, so the entry would otherwise occupy capacity forever.
//
// Acceptance is NOT in that list: an accepted broadcast goes through
// markRunning and keeps its entry (requirement 10.18).
func (s *pendingBroadcastStore) consume(appID, requestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(pendingKey{appID: appID, requestID: requestID})
}

// countValid returns the App's valid entry count after purging it: running
// entries plus open/confirming entries younger than the TTL. It is the
// observable form of the accounting invariant that put's O(1) capacity test
// depends on.
func (s *pendingBroadcastStore) countValid(appID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeAppLocked(appID)
	return s.perApp[appID]
}

// purgeAppLocked removes every entry of appID whose age has reached the TTL and
// whose phase is NOT phaseRunning, keeping perApp in sync. A running entry is
// never purged: a broadcast that has been sending for more than the TTL is
// normal, and dropping it would leave its worker's terminal removal with nothing
// to remove and make the accounting diverge from the real concurrency
// (requirements 10.13, 10.18).
//
// It returns the set of request_ids purged by THIS call, which is what lets
// claim distinguish "hit an entry that had just expired" (claimExpired,
// requirement 10.15) from "there was never such an entry" (claimMissing).
//
// Because all four entry points purge before they count, an expired
// open/confirming entry can never hold capacity permanently — this is the
// liveness requirement 10.13 asks for, without any background timer. The scan
// is over the whole map, which is bounded by maxPerApp times the number of Apps.
// The caller must hold s.mu.
func (s *pendingBroadcastStore) purgeAppLocked(appID string) map[string]struct{} {
	var purged map[string]struct{}
	now := s.now()
	for k, v := range s.m {
		if k.appID != appID || v.phase == phaseRunning {
			continue
		}
		if now.Sub(v.createdAt) < s.ttl {
			continue
		}
		s.removeLocked(k)
		if purged == nil {
			purged = make(map[string]struct{})
		}
		purged[k.requestID] = struct{}{}
	}
	return purged
}

// removeLocked deletes one entry and decrements its App's count, dropping the
// counter entirely at zero so perApp does not accumulate keys for Apps with no
// pending broadcasts. It is a no-op for an absent key, which is what makes
// consume idempotent. The caller must hold s.mu.
func (s *pendingBroadcastStore) removeLocked(k pendingKey) {
	if _, ok := s.m[k]; !ok {
		return
	}
	delete(s.m, k)
	if n := s.perApp[k.appID]; n <= 1 {
		delete(s.perApp, k.appID)
	} else {
		s.perApp[k.appID] = n - 1
	}
}

// ---------------------------------------------------------------------------
// request_id generation (requirement 13.1 / 17.2)
// ---------------------------------------------------------------------------

// randRead is the entropy source used by newRequestID. It is a package-level
// seam (defaulting to crypto/rand.Read) so a test can force an RNG failure —
// crypto/rand.Read never fails in practice. Tests reassign it and restore it via
// defer; production never rebinds it.
var randRead = rand.Read

// newRequestID generates an unguessable broadcast request_id used both as the
// broadcast_job primary key (DB-level idempotency, requirement 13.3) and as the
// confirm-card value. It draws 128 bits from crypto/rand and fails CLOSED: if the
// entropy source fails it returns an error rather than a predictable fallback, so
// a request_id is never guessable or collision-prone (a predictable id would
// break the unguessable-token contract and let put() overwrite one confirmation
// card's message with another). It is generated server-side and never taken from
// the client (requirements 13.1, 17.2).
func newRequestID() (string, error) {
	var buf [16]byte
	if _, err := randRead(buf[:]); err != nil {
		return "", fmt.Errorf("lark: generate request_id: %w", err)
	}
	return "bc-" + hex.EncodeToString(buf[:]), nil
}

// ---------------------------------------------------------------------------
// Admin authorization (requirement 13.2 / 13.4)
// ---------------------------------------------------------------------------

// requireBroadcastAdmin is the SINGLE authorization gate every broadcast entry
// point goes through: the /send_all command (commands.go), the confirm / cancel
// card callbacks (this file, via dispatch.go) and the bot menu (menu.go).
//
// Tasks 15.7 (commands.go) and 15.8 (cards.go / menu.go) MUST call this instead
// of testing isAdmin themselves, so the two rejections stay distinguishable on
// every entry (requirement 10.17).
//
// The judgement order is FIXED and must not be reordered (requirements 10.6,
// 10.17):
//
//	① b.app.HasAdmin()   — does THIS App have an administrator at all?
//	                       no ⇒ reject=no_admin      + broadcast_no_admin
//	② b.isAdmin(operator) — is the trusted event sender that administrator?
//	                       no ⇒ reject=unauthorized  + broadcast_forbidden
//
// Checking ① first is what keeps "nobody may broadcast through this app" from
// being reported as "you specifically may not" when no admin_open_id is
// configured (requirement 10.17).
//
// Both refusal texts are app-agnostic by construction: broadcast_forbidden says
// only that the action is administrator-only and broadcast_no_admin says only
// that this app has no administrator. Neither reveals that other Apps exist,
// names an App_ID or an admin_open_id, nor acknowledges that the operator is the
// administrator of some OTHER App — even when they are (requirement 10.2). The
// diagnostic detail lives in the log line, which carries this App's identity plus
// one of gate.go's mutually exclusive reason identifiers (requirement 14.5).
//
// On success it returns ("", true); on refusal ("<localized text>", false), and
// the caller must return that text unchanged through whatever channel it owns
// (text reply, card toast) without starting a broadcast, creating a job or
// touching the staging store.
func (b *Bot) requireBroadcastAdmin(operator, lang, evType string) (msg string, ok bool) {
	if !b.app.HasAdmin() { // ① requirement 10.6
		b.logReject(rejectNoAdmin, evType)
		return i18n.T("broadcast_no_admin", lang), false
	}
	if !b.isAdmin(operator) { // ② requirement 10.2
		b.logReject(rejectUnauthorized, evType)
		return i18n.T("broadcast_forbidden", lang), false
	}
	return "", true
}

// isAdmin reports whether operator is THIS App's configured broadcast
// administrator (requirements 10.1, 10.2, 13.2).
//
// The comparison is against b.app.AdminOpenID — the admin of the App that owns
// the connection which delivered the event — and is EXACT: byte-for-byte,
// case-sensitive, with no trimming and no Unicode normalization, so an open_id
// that differs only in case or surrounding whitespace is NOT the administrator
// (requirement 10.1). An operator who is the administrator of a DIFFERENT App
// therefore fails here, because that App's admin_open_id is never consulted
// (requirement 10.2).
//
// It is false when no admin is configured, so broadcast administration is
// unavailable rather than open to everyone. That fallback is a safety net only:
// isAdmin MUST NOT be used as the first check, because "no admin configured" and
// "not the admin" require DIFFERENT answers (requirements 10.6, 10.17). Callers
// go through requireBroadcastAdmin, which orders the two checks correctly.
func (b *Bot) isAdmin(operator string) bool {
	return b.app.AdminOpenID != "" && operator == b.app.AdminOpenID
}

// broadcastSenderReady is step ③ of every broadcast-starting entry point: it
// reports whether the App_Registry has a usable Sender registered under THIS
// App_ID (requirements 10.5, 10.11).
//
// The lookup is by b.app.ID only — a missing registration is never satisfied by
// falling back to another App's Sender. On failure it emits an error log naming
// the App_ID and the missing-Sender reason, while the caller shows the
// app-agnostic broadcast_app_unavailable text (requirement 10.11).
//
// It runs BEFORE the staging store is touched and before any job row could be
// created, so a broadcast refused for a missing Sender leaves no trace in either
// (requirement 10.11).
func (b *Bot) broadcastSenderReady() bool {
	rt, ok := b.io.Registry().Get(b.app.ID)
	if ok && rt != nil && rt.Sender != nil {
		return true
	}
	b.logf("ERROR broadcast refused: app_id=%s has no sender registered in the app registry registered=%t", b.app.ID, ok)
	return false
}
