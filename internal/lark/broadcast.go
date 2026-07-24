package lark

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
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

// maxPendingBroadcasts bounds the in-memory pending-broadcast registry. Only the
// single administrator can create pending broadcasts (send_all is admin-only),
// so this is generous; when full, the oldest pending entry is evicted so the map
// can never grow without bound.
const maxPendingBroadcasts = 64

// broadcastAcceptedStatus mirrors io's transient "accepted" status returned by
// StartBroadcast for a freshly-queued broadcast (it is NOT a persisted job
// state). It is duplicated here as a literal because io keeps its copy
// unexported; the receipt mapping renders it as the immediate "已受理" reply
// (requirement 13.4).
const broadcastAcceptedStatus = "accepted"

// ---------------------------------------------------------------------------
// /send_all command entry (requirement 13.1 / 13.2 / 13.5)
// ---------------------------------------------------------------------------

// cmdSendAll handles the administrator broadcast command (requirements 8.2, 13.1,
// 13.2, 13.5). It is admin-only and (being a text command) private-chat only.
// Authorization is by the trusted event-sender open_id, never a value from the
// payload (requirements 8.7, 13.2, 17.2). A missing message shows the usage hint
// (requirement 8.3); an over-long message is rejected (requirement 13.5). A valid
// message is stored server-side under a freshly generated request_id and a
// confirmation card is shown (requirement 13.1) — the broadcast is only started
// when the admin taps Confirm (cardBroadcastConfirm), so no send happens here.
func (b *Bot) cmdSendAll(ctx context.Context, operator, lang, arg string) (dedup.Outcome, error) {
	if !b.isAdmin(operator) {
		return b.reply(ctx, operator, i18n.T("broadcast_not_admin", lang))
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

	requestID, err := newRequestID()
	if err != nil {
		// Fail closed: without an unguessable id, create NO pending entry and NO
		// confirmation card; a retryable backend error lets the platform redeliver.
		return b.backendError(operator, err)
	}
	b.pendingBc.put(requestID, msg)

	card, err := buildBroadcastConfirmCard(requestID, msg, lang)
	if err != nil {
		b.pendingBc.consume(requestID) // roll back the freshly-put (open) entry on a build failure
		return b.backendError(operator, err)
	}
	outcome, serr := b.replyCard(ctx, operator, card)
	if outcome != dedup.Committed {
		// The confirmation could not be delivered; drop the pending entry so a
		// retry starts a clean confirmation under a fresh request_id.
		b.pendingBc.consume(requestID)
	}
	return outcome, serr
}

// ---------------------------------------------------------------------------
// Confirm-card callback (requirement 13.1 / 13.2 / 13.3 / 13.4)
// ---------------------------------------------------------------------------

// cardBroadcastConfirm starts an administrator broadcast (requirements 13.1,
// 13.2, 13.4). It re-checks the operator against admin_open_id (never trusting
// the value), CLAIMS the message stored server-side under request_id (reserving
// it before the blocking StartBroadcast so a concurrent cancel cannot discard
// it), and calls io.StartBroadcast.
//
//   - non-admin operator -> deterministic rejection (toast, committed);
//   - empty request_id -> "expired" (committed, no start);
//   - claimInFlight (another confirm — a double-click or a redelivery — already
//     owns this id and its StartBroadcast is in flight) -> the admin is told it
//     is being processed (committed); NO DB lookup (that confirm's job row may
//     not be committed yet) and NO second send;
//   - claimMissing (the in-memory pending entry is gone: already confirmed /
//     evicted / lost across a restart) -> replay the persisted broadcast_job
//     status (13.3 / 13.13); only a truly unknown id is expired;
//   - StartBroadcast ErrShuttingDown -> the entry is consumed (no retry) and the
//     admin is told "服务关停中" (deterministic);
//   - other StartBroadcast error -> the claim is released (confirming -> open) so
//     a redelivery can retry the (idempotent) broadcast, and the entry is
//     aborted;
//   - success -> the entry is consumed and the state-machine receipt (accepted /
//     running / done / failed / interrupted) is returned as a toast.
//
// The operator is admin-gated before any lookup, and request_id is an
// unguessable, server-generated token, so the replay can never echo another
// user's broadcast.
//
// Race safety: the claim reserves the entry as phaseConfirming BEFORE the
// (up-to-5s) StartBroadcast, so a cancel that arrives while StartBroadcast is in
// flight returns cancelInFlight and leaves the entry alone; the failure path
// then only releases (never re-creates) the entry, so a broadcast the admin was
// told was cancelled can never be resurrected.
//
// Idempotency (requirement 13.3): once a broadcast has been accepted the pending
// entry is consumed, so a double click / redelivered event / restart replay no
// longer finds a pending message. Were a caller nonetheless to reach
// io.StartBroadcast with an already-known request_id, the io/db layers return the
// existing terminal BroadcastResult and resend nothing — the receipt still
// reflects the persisted counts and summary.
func (b *Bot) cardBroadcastConfirm(ctx context.Context, operator, lang, rawRequestID string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	if !b.isAdmin(operator) { // requirement 13.2 / 17.4: trust the operator, not the value
		return cardToast(toastError, i18n.T("broadcast_not_admin", lang)), dedup.Committed, nil
	}
	requestID := strings.TrimSpace(rawRequestID)
	if requestID == "" {
		return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
	}
	msg, res := b.pendingBc.claim(requestID)
	switch res {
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
		return b.replayBroadcastStatus(requestID, lang)
	}
	// claimOK: this confirm now owns the entry; run the (blocking) StartBroadcast.

	result, err := b.io.StartBroadcast(requestID, msg)
	if err != nil {
		if errors.Is(err, appio.ErrShuttingDown) {
			// Deterministic during shutdown: no job created, do not retry.
			b.pendingBc.consume(requestID)
			return cardToast(toastWarning, i18n.T("broadcast_shutting_down", lang)), dedup.Committed, nil
		}
		// Retryable backend failure: no job was launched, so release the claim
		// (confirming -> open) and let the platform redeliver this confirmation.
		// release is a no-op if a cancel already removed the entry, so a cancelled
		// broadcast is never revived.
		b.pendingBc.release(requestID)
		return nil, dedup.Aborted, fmt.Errorf("lark: start broadcast %s: %w", requestID, err)
	}
	b.pendingBc.consume(requestID)
	return cardToast(toastSuccess, broadcastReceipt(result, nil, lang)), dedup.Committed, nil
}

// replayBroadcastStatus echoes the persisted status of an already-known
// broadcast when the in-memory pending entry is gone (a repeated confirm, a
// redelivery with a new event_id, or a click on the old card after a restart).
// If broadcast_job still holds the request_id, its current pending / running /
// done / failed / interrupted status is returned via broadcastReceipt — never a
// second send (requirement 13.3 / 13.13). A truly unknown id is genuinely
// expired; a backend read error is retryable.
func (b *Bot) replayBroadcastStatus(requestID, lang string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	result, err := b.io.GetBroadcast(requestID)
	if err != nil {
		if errors.Is(err, db.ErrBroadcastNotFound) {
			return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
		}
		return nil, dedup.Aborted, fmt.Errorf("lark: replay broadcast %s: %w", requestID, err)
	}
	return cardToast(toastInfo, broadcastReceipt(result, nil, lang)), dedup.Committed, nil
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
	if !b.isAdmin(operator) { // requirement 13.2 / 17.4: trust the operator, not the value
		return cardToast(toastError, i18n.T("broadcast_not_admin", lang)), dedup.Committed, nil
	}
	requestID := strings.TrimSpace(rawRequestID)
	if requestID == "" {
		return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
	}
	switch b.pendingBc.cancel(requestID) {
	case cancelDone:
		return cardToast(toastInfo, i18n.T("dismiss_cancelled", lang)), dedup.Committed, nil
	case cancelInFlight:
		// A confirm already claimed it; report honestly, do not fake a cancel.
		return cardToast(toastWarning, i18n.T("broadcast_cancel_in_progress", lang)), dedup.Committed, nil
	default: // cancelMissing
		return cardToast(toastError, i18n.T("broadcast_expired", lang)), dedup.Committed, nil
	}
}

// ---------------------------------------------------------------------------
// State-machine receipt (requirement 13.11 / 13.13)
// ---------------------------------------------------------------------------

// broadcastReceipt maps the outcome of io.StartBroadcast to a localized receipt
// (requirements 13.1, 13.4, 13.11, 13.13). When the service is shutting down
// StartBroadcast returns io.ErrShuttingDown and the admin is told "服务关停中"
// (requirement 13.1); any other error yields a generic error message (the caller
// treats a non-shutdown error as retryable and does not rely on this text).
// Otherwise the persisted status drives the receipt: accepted -> queued, running
// -> in progress, done -> delivered/failed counts, and the failed/interrupted
// terminal states tell the admin to start a NEW broadcast (the same request_id is
// never resent) and append the safe, sanitized ErrorSummary when present. Because
// ErrorSummary is persisted with the job, this receipt is reproducible after a
// restart (a replay still yields the counts and summary — requirement 13.13).
func broadcastReceipt(result db.BroadcastResult, startErr error, lang string) string {
	if errors.Is(startErr, appio.ErrShuttingDown) {
		return i18n.T("broadcast_shutting_down", lang)
	}
	if startErr != nil {
		return i18n.T("toast_error", lang)
	}
	switch result.Status {
	case broadcastAcceptedStatus, db.BroadcastStatusPending:
		return i18n.T("broadcast_accepted", lang)
	case db.BroadcastStatusRunning:
		return i18n.T("broadcast_running", lang)
	case db.BroadcastStatusDone:
		return i18n.Tf("broadcast_done", lang, result.Sent, result.Failed)
	case db.BroadcastStatusFailed:
		return withBroadcastSummary(i18n.T("broadcast_failed", lang), result.ErrorSummary, lang)
	case db.BroadcastStatusInterrupted:
		return withBroadcastSummary(i18n.T("broadcast_interrupted", lang), result.ErrorSummary, lang)
	default:
		return i18n.T("toast_error", lang)
	}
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

// pendingPhase is the lifecycle state of a single pending-broadcast entry. It
// turns the store into a small state machine so a confirm and a concurrent
// cancel cannot both "win": a confirm CLAIMS an entry (open -> confirming)
// before the blocking StartBroadcast, and a cancel can never discard an entry a
// confirm is already acting on (see pendingBroadcastStore).
type pendingPhase int

const (
	phaseOpen       pendingPhase = iota // created; awaiting confirm or cancel
	phaseConfirming                     // a confirm claimed it; StartBroadcast in-flight
)

// pendingBroadcast is a broadcast awaiting the administrator's confirmation. seq
// records the insertion order (a strictly increasing counter assigned under the
// store mutex) so the store can evict the oldest entry deterministically, oldest
// first, with no ties for Go's randomized map iteration order to resolve. phase
// tracks whether a confirm has already claimed the entry (so an eviction never
// removes an entry a confirm is mid-transaction on, and a cancel is honest about
// an in-flight confirm).
type pendingBroadcast struct {
	message string
	seq     uint64
	phase   pendingPhase
}

// claimResult reports the outcome of pendingBroadcastStore.claim: the confirm
// either takes ownership (claimOK), finds nothing (claimMissing), or finds that
// another confirm already owns the entry (claimInFlight).
type claimResult int

const (
	claimOK       claimResult = iota // entry was open; caller now owns it (confirming)
	claimMissing                     // no entry for the id (consumed / cancelled / evicted)
	claimInFlight                    // another confirm already claimed the entry
)

// cancelResult reports the outcome of pendingBroadcastStore.cancel: the cancel
// removed an open entry (cancelDone), found none (cancelMissing), or refused to
// touch an entry a confirm has already claimed (cancelInFlight).
type cancelResult int

const (
	cancelDone     cancelResult = iota // an open entry was removed
	cancelInFlight                     // a confirm already claimed it; not cancelled
	cancelMissing                      // no entry for the id (already consumed/cancelled/evicted)
)

// pendingBroadcastStore is a small, bounded, concurrency-safe registry mapping a
// request_id to the broadcast message awaiting confirmation. The message lives
// here between the /send_all command and the confirm-card callback so it is
// never carried in the (client-visible, untrusted) card value — which holds only
// the request_id (requirement 13.1 / 17.2). It is bounded (oldest-evicted) so a
// stream of unconfirmed broadcasts cannot grow memory without limit.
type pendingBroadcastStore struct {
	mu      sync.Mutex
	max     int
	m       map[string]pendingBroadcast
	nextSeq uint64 // next insertion sequence number; guarded by mu
}

// newPendingBroadcastStore returns a store bounded to max entries.
func newPendingBroadcastStore(max int) *pendingBroadcastStore {
	if max < 1 {
		max = 1
	}
	return &pendingBroadcastStore{max: max, m: make(map[string]pendingBroadcast)}
}

// put records a fresh pending broadcast in phaseOpen, evicting the oldest OPEN
// entry first when the store is at capacity so it stays bounded. A put for an
// existing id overwrites it back to phaseOpen with a new seq, so an overwrite
// refreshes recency (it becomes the newest entry) exactly as before.
func (s *pendingBroadcastStore) put(requestID, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.m[requestID]; !exists && len(s.m) >= s.max {
		s.evictOldestLocked()
	}
	// Assign a fresh, strictly increasing sequence number for both new inserts
	// and overwrites, so an overwrite refreshes recency (it becomes the newest
	// entry) exactly as the old timestamp did.
	s.m[requestID] = pendingBroadcast{message: message, seq: s.nextSeq, phase: phaseOpen}
	s.nextSeq++
}

// claim atomically takes ownership of a pending broadcast for a confirm. An
// open entry transitions to phaseConfirming and its message is returned with
// claimOK, so the caller can run the (blocking) StartBroadcast while the entry
// stays reserved. A missing id yields claimMissing; an entry another confirm
// already claimed yields claimInFlight — in both cases the caller must NOT
// start a broadcast. Because the transition is done under s.mu, a concurrent
// cancel either loses the race (the entry is already confirming, so cancel
// returns cancelInFlight) or wins it (the entry is gone, so claim returns
// claimMissing): they can never both succeed.
func (s *pendingBroadcastStore) claim(requestID string) (message string, res claimResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pb, ok := s.m[requestID]
	if !ok {
		return "", claimMissing
	}
	if pb.phase == phaseConfirming {
		return "", claimInFlight
	}
	pb.phase = phaseConfirming
	s.m[requestID] = pb
	return pb.message, claimOK
}

// release returns a claimed entry to phaseOpen so a redelivered confirm can
// retry it, but ONLY when it is still present and still confirming. It is a
// no-op otherwise, so it can NEVER recreate an entry a cancel or consume already
// removed (that is what closes the "cancelled broadcast revived" race: a
// confirm's failure-restore cannot resurrect an entry a concurrent cancel took).
func (s *pendingBroadcastStore) release(requestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if pb, ok := s.m[requestID]; ok && pb.phase == phaseConfirming {
		pb.phase = phaseOpen
		s.m[requestID] = pb
	}
}

// consume removes the entry for requestID unconditionally. It is used once a
// broadcast has been accepted (idempotent by request_id thereafter), when a
// shutdown means the confirm will not be retried, and for cmdSendAll's rollback
// of a freshly-put (open) entry.
func (s *pendingBroadcastStore) consume(requestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, requestID)
}

// cancel discards a pending broadcast on the admin's request. An open entry is
// removed and cancelDone is returned. If a confirm has already claimed the entry
// (phaseConfirming) it is left untouched and cancelInFlight is returned, so the
// admin is told honestly that it can no longer be cancelled rather than being
// falsely told it was. A missing id yields cancelMissing (already
// consumed/cancelled/evicted) so the caller does not claim a cancel happened.
func (s *pendingBroadcastStore) cancel(requestID string) cancelResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	pb, ok := s.m[requestID]
	if !ok {
		return cancelMissing
	}
	if pb.phase == phaseConfirming {
		return cancelInFlight
	}
	delete(s.m, requestID)
	return cancelDone
}

// evictOldestLocked removes the oldest entry that is still phaseOpen — the one
// with the smallest insertion seq among open entries. A phaseConfirming entry is
// never evicted, because a confirm is mid-transaction on it (evicting it would
// let a failure-restore or a redelivery resurrect an entry the store had
// silently dropped); if every entry is confirming, nothing is evicted. Because
// seq comes from a strictly increasing counter assigned under s.mu, the ordering
// is a strict total order with no ties, so the choice is deterministic and never
// depends on Go's randomized map iteration order. (At most s.max entries are
// ever live, so even a theoretical uint64 wraparound after 2^64 puts leaves
// relative ordering among live entries correct.) The caller must hold s.mu.
func (s *pendingBroadcastStore) evictOldestLocked() {
	var oldestKey string
	var oldestSeq uint64
	found := false
	for k, v := range s.m {
		if v.phase != phaseOpen {
			continue // never evict an entry a confirm is acting on
		}
		if !found || v.seq < oldestSeq {
			oldestKey, oldestSeq, found = k, v.seq, true
		}
	}
	if found {
		delete(s.m, oldestKey)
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

// isAdmin reports whether operator is the configured broadcast administrator
// (requirements 13.2, 13.4). It is false when no admin is configured, so
// broadcast administration is simply unavailable rather than open to everyone.
func (b *Bot) isAdmin(operator string) bool {
	return b.adminOpenID != "" && operator == b.adminOpenID
}
