package lark

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/testutil"
)

// These tests exercise the channel-layer broadcast orchestration (broadcast.go):
// the /send_all command entry (cmdSendAll), the confirm-card callback
// (cardBroadcastConfirm, reached through onCardAction), the server-side
// request_id generator (newRequestID), the bounded pending-broadcast registry
// (pendingBroadcastStore), and the state-machine receipt (broadcastReceipt).
// They reuse the commands_test.go harness (newCommandBot + recording Sender over
// a real in-memory IO) and the dispatch_test.go event builders (cardAction), so
// both the authorization decision and the resulting side effect / receipt can be
// asserted. Requirement coverage: 13.1 (server-side request_id + confirm card),
// 13.2 (admin re-check), 13.3 (idempotent replay, no resend), 13.4 (accepted
// receipt), 13.5 (empty / over-long rejection), 13.11 / 13.13 (state-machine
// receipt + safe summary). The exhaustive io/db broadcast property suite is task
// 18.4.

// --- newRequestID (requirement 13.1 / 17.2) --------------------------------

// TestNewRequestID checks the server-side request_id generator: it always
// produces a non-empty, "bc-"-prefixed id, and successive ids differ (it is
// crypto-random, never derived from client input). Uniqueness across many draws
// guards against an accidental constant / low-entropy source.
func TestNewRequestID(t *testing.T) {
	const n = 1000
	seen := make(map[string]struct{}, n)
	for i := 0; i < n; i++ {
		id, err := newRequestID()
		if err != nil {
			t.Fatalf("newRequestID returned an unexpected error: %v", err)
		}
		if id == "" {
			t.Fatal("newRequestID returned an empty id")
		}
		if !strings.HasPrefix(id, "bc-") {
			t.Fatalf("newRequestID = %q, want a %q prefix", id, "bc-")
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("newRequestID produced a duplicate id %q within %d draws", id, n)
		}
		seen[id] = struct{}{}
	}
}

// TestNewRequestIDRandomFailureIsError pins the fail-closed contract: when the
// entropy source cannot supply randomness, newRequestID returns an error and an
// EMPTY id rather than a predictable timestamp fallback, so a guessable /
// collision-prone token is never minted (requirement 13.1 / 17.2). The randRead
// seam is restored via defer; this test must not run in parallel with any other
// that mints a request_id (none in this package call t.Parallel).
func TestNewRequestIDRandomFailureIsError(t *testing.T) {
	defer func(orig func([]byte) (int, error)) { randRead = orig }(randRead)
	randRead = func([]byte) (int, error) { return 0, errTest }

	id, err := newRequestID()
	if err == nil {
		t.Fatal("newRequestID with a failing entropy source returned nil error, want error")
	}
	if id != "" {
		t.Errorf("newRequestID with a failing entropy source = %q, want empty id", id)
	}
}

// --- /send_all (requirement 13.1 / 13.2 / 13.5 / 8.2) ----------------------

func TestCmdSendAllNonAdminRejected(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.runCommand(context.Background(), "ou_notadmin", "en", parseCommand("/send_all hello"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("send_all non-admin: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("broadcast_forbidden", "en"); got != want {
		t.Errorf("non-admin reply = %q, want %q", got, want)
	}
	if n := pendingCount(b); n != 0 {
		t.Errorf("pending broadcasts after non-admin = %d, want 0", n)
	}
}

func TestCmdSendAllMissingMessage(t *testing.T) {
	b, rec := newCommandBot(t)
	if _, err := b.runCommand(context.Background(), testAdminOpenID, "en", parseCommand("/send_all")); err != nil {
		t.Fatalf("send_all missing: %v", err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("usage_send_all", "en"); got != want {
		t.Errorf("send_all missing reply = %q, want %q", got, want)
	}
	if n := pendingCount(b); n != 0 {
		t.Errorf("pending broadcasts after missing message = %d, want 0", n)
	}
}

func TestCmdSendAllTooLong(t *testing.T) {
	b, rec := newCommandBot(t)
	long := strings.Repeat("a", maxPreviewRunes+1)
	if _, err := b.runCommand(context.Background(), testAdminOpenID, "en", parseCommand("/send_all "+long)); err != nil {
		t.Fatalf("send_all too long: %v", err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("broadcast_too_long", "en"); got != want {
		t.Errorf("send_all too-long reply = %q, want %q", got, want)
	}
	if n := pendingCount(b); n != 0 {
		t.Errorf("pending broadcasts after too-long = %d, want 0", n)
	}
}

func TestCmdSendAllShowsConfirmAndStoresPending(t *testing.T) {
	b, rec := newCommandBot(t)
	const msg = "Hello everyone"
	oc, err := b.runCommand(context.Background(), testAdminOpenID, "en", parseCommand("/send_all "+msg))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("send_all valid: outcome=%v err=%v", oc, err)
	}

	last := rec.last(t)
	if last.MsgType != "interactive" {
		t.Fatalf("send_all confirm msg_type = %q, want interactive", last.MsgType)
	}
	if !strings.Contains(last.Content, actionBroadcastConfirm) {
		t.Errorf("confirm card missing the broadcast_confirm action: %s", last.Content)
	}

	// Exactly one pending broadcast is stored server-side, mapping the
	// request_id embedded in the card to the message (never carried in the card
	// value) — requirement 13.1 / 17.2.
	key, message, n := singlePending(t, b)
	if n != 1 {
		t.Fatalf("pending broadcasts = %d, want 1", n)
	}
	if message != msg {
		t.Errorf("pending message = %q, want %q", message, msg)
	}
	if !strings.Contains(last.Content, key) {
		t.Errorf("confirm card does not carry the stored request_id %q", key)
	}
}

// TestCmdSendAllRandomFailureFailsClosed proves /send_all fails closed when the
// entropy source cannot mint an unguessable request_id (requirement 13.1 /
// 17.2): the admin's otherwise-valid command returns a RETRYABLE backend error
// (dedup.Aborted + non-nil error) so the platform can redeliver, and it creates
// NO pending entry and NO broadcast-confirm card. randRead is restored via defer
// and the test is non-parallel, so the global seam stays clean for other tests.
func TestCmdSendAllRandomFailureFailsClosed(t *testing.T) {
	b, rec := newCommandBot(t)
	defer func(orig func([]byte) (int, error)) { randRead = orig }(randRead)
	randRead = func([]byte) (int, error) { return 0, errTest }

	oc, err := b.runCommand(context.Background(), testAdminOpenID, "en", parseCommand("/send_all hello everyone"))
	if oc != dedup.Aborted {
		t.Errorf("send_all with RNG failure outcome = %v, want Aborted (retryable)", oc)
	}
	if err == nil {
		t.Error("send_all with RNG failure returned nil error, want a retryable backend error")
	}
	// Fail closed: no server-side pending broadcast was created.
	if n := pendingCount(b); n != 0 {
		t.Errorf("pending broadcasts after RNG failure = %d, want 0", n)
	}
	// No broadcast-confirm card was sent (a generic backend-error reply, which
	// sends nothing, is acceptable — but there must be no confirm card).
	for _, m := range rec.all() {
		if m.MsgType == "interactive" && strings.Contains(m.Content, actionBroadcastConfirm) {
			t.Errorf("a broadcast-confirm card was sent despite RNG failure: %s", m.Content)
		}
	}
}

// --- confirm-card callback (requirement 13.1 / 13.2 / 13.3 / 13.4) ---------

func TestOnCardAction_BroadcastConfirmNonAdminRejected(t *testing.T) {
	b, _ := newCommandBot(t)
	putPending(t, b, "bc-x", "hello all")
	resp, oc, err := b.onCardAction(context.Background(), cardAction("ou_notadmin",
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-x"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("non-admin confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_forbidden", "en") {
		t.Fatalf("non-admin confirm toast = %v, want not-admin", resp)
	}
	// The pending broadcast must be untouched (not consumed) by a non-admin.
	if pendingCount(b) != 1 {
		t.Errorf("pending broadcasts after non-admin confirm = %d, want 1", pendingCount(b))
	}
}

func TestOnCardAction_BroadcastConfirmExpired(t *testing.T) {
	b, _ := newCommandBot(t)
	// Admin confirms an unknown/expired request_id: harmless, no broadcast.
	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-missing"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("expired confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_expired", "en") {
		t.Fatalf("expired confirm toast = %v, want expired", resp)
	}
}

func TestOnCardAction_BroadcastConfirmAdminStarts(t *testing.T) {
	b, _ := newCommandBot(t)
	t.Cleanup(func() { _ = b.io.StopBroadcasts() }) // drain the worker before the DB closes
	putPending(t, b, "bc-ok", "hello everyone")

	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-ok"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("admin confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("admin confirm must return a receipt toast, got %v", resp)
	}
	// Requirement 10.18: an ACCEPTED broadcast KEEPS its staging entry — it goes on
	// occupying this App's capacity until its worker reaches a terminal state — and
	// the single owed removal is performed by that worker's finalizer.
	if _, phase, ok := peekPending(b.pendingBc, b.AppID(), "bc-ok"); !ok || phase != phaseRunning {
		t.Fatalf("entry after accept = (phase=%d,present=%v), want present & running (req 10.18)", phase, ok)
	}
	waitForBroadcastStatus(t, b, "bc-ok", db.BroadcastStatusDone)
	waitForPendingGone(t, b, "bc-ok")
}

// TestOnCardAction_BroadcastConfirmRepeatedReplaysStatus is the P1-1 positive at
// the real onCardAction level: a SECOND admin confirm of an already-accepted
// request_id must ECHO the persisted broadcast_job status (via broadcastReceipt)
// instead of a spurious "expired", and must NOT trigger a second send
// (requirement 13.3 / 13.13). The first confirm accepts the broadcast (consuming
// the in-memory pending entry); once the worker finalizes to done (newCommandBot
// binds no recipients, so it completes quickly while StopBroadcasts has not run),
// the second confirm reaches claimMissing and replays the persisted done status.
func TestOnCardAction_BroadcastConfirmRepeatedReplaysStatus(t *testing.T) {
	b, rec := newCommandBot(t)
	t.Cleanup(func() { _ = b.io.StopBroadcasts() }) // drain the worker before the DB closes
	putPending(t, b, "bc-r", "hello everyone")

	// First confirm: accepted. The staging entry survives acceptance and is
	// released by the worker's terminal exit (requirement 10.18), which the two
	// polls below wait for.
	if _, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-r"})); oc != dedup.Committed || err != nil {
		t.Fatalf("first confirm: outcome=%v err=%v", oc, err)
	}

	// The worker finalizes to done quickly (no recipients bound). Polling the
	// persisted status and then the staging release makes the replay assertion
	// deterministic: the release is the LAST step of the worker's terminal exit,
	// so once it has happened the terminal notification has already been sent and
	// the recorded send count is stable.
	done := waitForBroadcastStatus(t, b, "bc-r", db.BroadcastStatusDone)
	waitForPendingGone(t, b, "bc-r")
	sendsAfterFirst := rec.count()

	// Second confirm of the SAME id: claimMissing -> replay the persisted status.
	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-r"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("repeated confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("repeated confirm must return a receipt toast, got %v", resp)
	}
	// It must echo the persisted done receipt (the replay receipt with this App's
	// counts), NOT a spurious "expired".
	if want := broadcastReceipt("bc-r", done, nil, "en"); resp.Toast.Content != want {
		t.Errorf("repeated confirm toast = %q, want persisted receipt %q", resp.Toast.Content, want)
	}
	if resp.Toast.Content == i18n.T("broadcast_expired", "en") {
		t.Error("repeated confirm falsely reported broadcast_expired")
	}
	// No second job / no resend: the persisted status is unchanged and no new
	// outbound message was produced by the replay.
	if after, _ := b.io.GetBroadcast(b.AppID(), "bc-r"); after != done {
		t.Errorf("job changed after replay = %+v, want unchanged %+v (no resend)", after, done)
	}
	if rec.count() != sendsAfterFirst {
		t.Errorf("sends after replay = %d, want unchanged %d (no resend)", rec.count(), sendsAfterFirst)
	}
	if pendingCount(b) != 0 {
		t.Errorf("pending after replay = %d, want 0", pendingCount(b))
	}
}

// TestOnCardAction_BroadcastConfirmPostRestartReplaysStatus is the restart-replay
// P1-1 case: the broadcast_job persists but the in-memory pending store is empty
// (as after a process restart). A click on the old confirm card must still echo
// the persisted status, never "expired" (requirement 13.13). The job is created
// directly via StartBroadcast and NO pending entry is ever put, simulating the
// job surviving a restart while the in-memory pending store did not.
func TestOnCardAction_BroadcastConfirmPostRestartReplaysStatus(t *testing.T) {
	b, _ := newCommandBot(t)
	t.Cleanup(func() { _ = b.io.StopBroadcasts() })

	// The job exists (persisted) but there is NO in-memory pending entry.
	if _, err := b.io.StartBroadcast(b.AppID(), "bc-x", "hi"); err != nil {
		t.Fatalf("seed StartBroadcast: %v", err)
	}
	done := waitForBroadcastStatus(t, b, "bc-x", db.BroadcastStatusDone)
	if pendingCount(b) != 0 {
		t.Fatalf("pending after direct StartBroadcast = %d, want 0 (no entry ever put)", pendingCount(b))
	}

	// A click on the old confirm card after "restart": claimMissing -> replay.
	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-x"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("post-restart confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("post-restart confirm must return a receipt toast, got %v", resp)
	}
	if want := broadcastReceipt("bc-x", done, nil, "en"); resp.Toast.Content != want {
		t.Errorf("post-restart confirm toast = %q, want persisted receipt %q", resp.Toast.Content, want)
	}
	if resp.Toast.Content == i18n.T("broadcast_expired", "en") {
		t.Error("post-restart confirm falsely reported broadcast_expired")
	}
}

// TestOnCardAction_BroadcastConfirmInFlightReportsProcessing is the P1-1
// concurrent-confirm case: when a first confirm has already CLAIMED the pending
// broadcast (phaseConfirming, its StartBroadcast in flight), a second confirm of
// the same id is told honestly that it is being processed — NOT "expired" — and
// the entry is left intact for the in-flight confirm to finish. No DB lookup is
// performed (the in-flight confirm's job row may not be committed yet).
func TestOnCardAction_BroadcastConfirmInFlightReportsProcessing(t *testing.T) {
	b, _ := newCommandBot(t)
	putPending(t, b, "bc-if", "mid-confirm broadcast")
	// Force phaseConfirming, as if a first confirm had claimed it and is blocked
	// inside StartBroadcast.
	if _, res := b.pendingBc.claim(b.AppID(), "bc-if"); res != claimOK {
		t.Fatalf("claim setup = %v, want claimOK", res)
	}

	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-if"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("in-flight confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_confirm_in_progress", "en") {
		t.Fatalf("in-flight confirm toast = %v, want broadcast_confirm_in_progress", resp)
	}
	// The entry must STILL be present and confirming (left for the in-flight confirm).
	if _, phase, ok := peekPending(b.pendingBc, b.AppID(), "bc-if"); !ok || phase != phaseConfirming {
		t.Errorf("entry after in-flight confirm = (phase=%d, present=%v), want present & confirming", phase, ok)
	}
}

// TestOnCardAction_BroadcastConfirmUnknownIDIsReadOnly proves the replay path is
// strictly read-only: an admin confirm of a truly-unknown request_id reports
// "expired" (GetBroadcast yields ErrBroadcastNotFound) and creates NO job, so a
// follow-up read is still NotFound. This complements TestOnCardAction_Broadcast-
// ConfirmExpired by asserting the replay never writes.
func TestOnCardAction_BroadcastConfirmUnknownIDIsReadOnly(t *testing.T) {
	b, _ := newCommandBot(t)
	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-nope"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("unknown-id confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_expired", "en") {
		t.Fatalf("unknown-id confirm toast = %v, want broadcast_expired", resp)
	}
	// Read-only: the replay lookup created no job, so the id is still NotFound.
	if _, gerr := b.io.GetBroadcast(b.AppID(), "bc-nope"); !errors.Is(gerr, db.ErrBroadcastNotFound) {
		t.Errorf("GetBroadcast after unknown-id confirm err = %v, want ErrBroadcastNotFound (replay is read-only)", gerr)
	}
}

func TestOnCardAction_BroadcastCancelDiscardsPending(t *testing.T) {
	b, _ := newCommandBot(t)
	putPending(t, b, "bc-c", "to be cancelled")
	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastCancel, "request_id": "bc-c"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("broadcast cancel: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("broadcast cancel must return a toast, got %v", resp)
	}
	if pendingCount(b) != 0 {
		t.Errorf("pending after cancel = %d, want 0", pendingCount(b))
	}
}

// TestOnCardAction_BroadcastCancelNonAdminDoesNotDelete is the P1-1 negative:
// cancelling a pending broadcast is an admin-only state change, so a NON-admin
// tapping the broadcast Cancel button (with a valid request_id in the untrusted
// value) is rejected with broadcast_forbidden and the admin's pending entry is
// left intact — a non-admin can no longer evict it and force a later "expired"
// (requirements 13.2, 17.2, 17.4).
func TestOnCardAction_BroadcastCancelNonAdminDoesNotDelete(t *testing.T) {
	b, _ := newCommandBot(t)
	putPending(t, b, "bc-n", "admin's pending broadcast")

	resp, oc, err := b.onCardAction(context.Background(), cardAction("ou_notadmin",
		map[string]interface{}{"action": actionBroadcastCancel, "request_id": "bc-n"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("non-admin broadcast cancel: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_forbidden", "en") {
		t.Fatalf("non-admin broadcast cancel toast = %v, want not-admin", resp)
	}
	// The pending entry must be untouched (still present as an open entry).
	if n := pendingCount(b); n != 1 {
		t.Errorf("pending after non-admin cancel = %d, want 1 (untouched)", n)
	}
	if msg, phase, ok := peekPending(b.pendingBc, b.AppID(), "bc-n"); !ok || phase != phaseOpen || msg != "admin's pending broadcast" {
		t.Errorf("pending entry was modified by a non-admin: peek = (%q,phase=%d,present=%v)", msg, phase, ok)
	}
}

// TestOnCardAction_GenericCancelNeverDeletesPending is the second P1-1 negative:
// the generic cancel button routes to the state-free cardCancel, which must NOT
// touch pending broadcasts even when its untrusted value smuggles a request_id.
// This holds for ANY operator (admin or not), so a generic cancel can never be
// used as a back door to evict a pending broadcast (requirement 17.4 / 17.5).
func TestOnCardAction_GenericCancelNeverDeletesPending(t *testing.T) {
	for _, operator := range []string{testAdminOpenID, "ou_notadmin"} {
		t.Run(operator, func(t *testing.T) {
			b, _ := newCommandBot(t)
			putPending(t, b, "bc-g", "still pending")

			resp, oc, err := b.onCardAction(context.Background(), cardAction(operator,
				map[string]interface{}{"action": actionCancel, "request_id": "bc-g"}))
			if oc != dedup.Committed || err != nil {
				t.Fatalf("generic cancel: outcome=%v err=%v", oc, err)
			}
			if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("dismiss_cancelled", "en") {
				t.Fatalf("generic cancel toast = %v, want dismiss_cancelled", resp)
			}
			// The pending broadcast must survive a generic cancel regardless of
			// who sent it or what request_id the value smuggled.
			if n := pendingCount(b); n != 1 {
				t.Errorf("pending after generic cancel = %d, want 1 (untouched)", n)
			}
		})
	}
}

// TestOnCardAction_BroadcastCancelUnknownRequestIDIsNoOp confirms an admin
// cancelling with a request_id that is not present is a harmless committed
// no-op that does NOT falsely claim a cancel happened: with nothing to discard
// (already consumed / cancelled / evicted), it reports "expired" instead of
// "cancelled".
func TestOnCardAction_BroadcastCancelUnknownRequestIDIsNoOp(t *testing.T) {
	b, _ := newCommandBot(t)
	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastCancel, "request_id": "bc-absent"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("admin cancel unknown id: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_expired", "en") {
		t.Fatalf("admin cancel unknown id toast = %v, want broadcast_expired", resp)
	}
	if n := pendingCount(b); n != 0 {
		t.Errorf("pending after no-op cancel = %d, want 0", n)
	}
}

// TestOnCardAction_BroadcastCancelInFlightCannotCancel is the P1-2 handler-level
// guard: once a confirm has CLAIMED the pending broadcast (phaseConfirming, its
// StartBroadcast in flight), an admin tapping Cancel is told honestly that it is
// being processed and can no longer be cancelled — NOT falsely told "cancelled"
// — and the entry is left intact for the in-flight confirm to finish.
func TestOnCardAction_BroadcastCancelInFlightCannotCancel(t *testing.T) {
	b, _ := newCommandBot(t)
	putPending(t, b, "bc-inflight", "mid-confirm broadcast")
	// Force the entry into phaseConfirming, as if a confirm had claimed it and is
	// blocked inside StartBroadcast.
	if _, res := b.pendingBc.claim(b.AppID(), "bc-inflight"); res != claimOK {
		t.Fatalf("claim setup = %v, want claimOK", res)
	}

	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastCancel, "request_id": "bc-inflight"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("in-flight cancel: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_cancel_in_progress", "en") {
		t.Fatalf("in-flight cancel toast = %v, want broadcast_cancel_in_progress", resp)
	}
	// The entry must STILL be present (the in-flight confirm still owns it).
	if _, phase, ok := peekPending(b.pendingBc, b.AppID(), "bc-inflight"); !ok || phase != phaseConfirming {
		t.Errorf("entry after in-flight cancel = (phase=%d, present=%v), want present & confirming", phase, ok)
	}
}

// --- broadcastReceipt (requirement 13.1 / 13.4 / 13.11 / 13.13) ------------

func TestBroadcastReceipt(t *testing.T) {
	summary := "12 封发送失败"
	const (
		appID = "app-a"
		reqID = "bc-receipt"
	)
	tests := []struct {
		name        string
		result      db.BroadcastResult
		err         error
		wantEqual   string   // exact match when non-empty
		wantSubstrs []string // required substrings otherwise
	}{
		{
			name:      "shutting down",
			err:       appio.ErrShuttingDown,
			wantEqual: i18n.T("broadcast_shutting_down", "en"),
		},
		{
			name:      "app not configured is app-agnostic",
			err:       appio.ErrAppNotConfigured,
			wantEqual: i18n.T("broadcast_app_unavailable", "en"),
		},
		{
			name:      "other error is generic",
			err:       errTest,
			wantEqual: i18n.T("toast_error", "en"),
		},
		{
			name:      "accepted",
			result:    db.BroadcastResult{Status: appio.BroadcastStatusAccepted},
			wantEqual: i18n.T("broadcast_accepted", "en"),
		},
		{
			name:      "pending maps to accepted",
			result:    db.BroadcastResult{Status: db.BroadcastStatusPending},
			wantEqual: i18n.T("broadcast_accepted", "en"),
		},
		{
			name:      "running replays the persisted counts",
			result:    db.BroadcastResult{RequestID: reqID, Status: db.BroadcastStatusRunning, Total: 5, Sent: 2},
			wantEqual: i18n.Tf("broadcast_replay", "en", reqID, db.BroadcastStatusRunning, 5, 2, 0),
		},
		{
			name:      "done with counts",
			result:    db.BroadcastResult{RequestID: reqID, Status: db.BroadcastStatusDone, Total: 4, Sent: 3, Failed: 1},
			wantEqual: i18n.Tf("broadcast_replay", "en", reqID, db.BroadcastStatusDone, 4, 3, 1),
		},
		{
			name:        "failed with summary",
			result:      db.BroadcastResult{RequestID: reqID, Status: db.BroadcastStatusFailed, ErrorSummary: summary},
			wantSubstrs: []string{reqID, i18n.T("broadcast_failed", "en"), summary},
		},
		{
			name:        "failed without summary",
			result:      db.BroadcastResult{RequestID: reqID, Status: db.BroadcastStatusFailed},
			wantSubstrs: []string{reqID, i18n.T("broadcast_failed", "en")},
		},
		{
			name:        "interrupted with summary",
			result:      db.BroadcastResult{RequestID: reqID, Status: db.BroadcastStatusInterrupted, ErrorSummary: summary},
			wantSubstrs: []string{reqID, i18n.T("broadcast_interrupted", "en"), summary},
		},
		{
			// A zero result carries no RequestID, so the receipt falls back to the
			// explicitly-passed request_id — the reason the identity is a parameter.
			name:        "empty result request_id falls back to the parameter",
			result:      db.BroadcastResult{Status: db.BroadcastStatusDone, Total: 1, Sent: 1},
			wantSubstrs: []string{reqID},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := broadcastReceipt(reqID, tt.result, tt.err, "en")
			// Requirement 10.9 / 13.2: a receipt never names an App.
			if strings.Contains(got, appID) {
				t.Errorf("broadcastReceipt = %q, must not expose the App_ID %q", got, appID)
			}
			if tt.wantEqual != "" {
				if got != tt.wantEqual {
					t.Errorf("broadcastReceipt = %q, want %q", got, tt.wantEqual)
				}
				return
			}
			for _, sub := range tt.wantSubstrs {
				if !strings.Contains(got, sub) {
					t.Errorf("broadcastReceipt = %q, want substring %q", got, sub)
				}
			}
		})
	}
}

// TestBroadcastReceiptClampsInconsistentCounts covers requirement 10.9's count
// invariant: a corrupt / partially written row whose delivered+failed exceeds the
// recorded total must never be rendered as an impossible tally. The reported total
// is raised to the sum so the receipt stays internally consistent.
//
// The invariant has two halves living in two places, so both are judged here:
// the pure renderer raises the reported total, and (*Bot).broadcastReceipt — the
// wrapper every production call site goes through — reports the anomaly through
// the single log exit, which is what makes the line selectable by `app=<App_ID>`
// (requirement 14.1).
//
// This is the RESIDENT judgement of that line's shape. Property 21 cannot host
// it: emitting the line needs a broadcast_job row with sent+failed>total plus a
// replay, and that property's fixture never writes a corrupt row.
func TestBroadcastReceiptClampsInconsistentCounts(t *testing.T) {
	const reqID = "bc-clamp"
	res := db.BroadcastResult{RequestID: reqID, Status: db.BroadcastStatusDone, Total: 1, Sent: 3, Failed: 2}
	want := i18n.Tf("broadcast_replay", "en", reqID, db.BroadcastStatusDone, 5, 3, 2)

	t.Run("renderer raises the reported total", func(t *testing.T) {
		if got := broadcastReceipt(reqID, res, nil, "en"); got != want {
			t.Errorf("broadcastReceipt with sent+failed>total = %q, want the clamped %q", got, want)
		}
	})

	// The App-aware wrapper renders the same clamped text AND attributes its
	// warning to this App. Attribution is judged by PARSING the line and
	// comparing values for equality, never by substring search: a valid App_ID
	// may be a single byte (requirement 15.26).
	t.Run("bot wrapper attributes the warning to its app", func(t *testing.T) {
		b := newTestBot(t)
		logs := testutil.CaptureLogs(t)

		if got := b.broadcastReceipt(reqID, res, nil, "en"); got != want {
			t.Errorf("(*Bot).broadcastReceipt with sent+failed>total = %q, want the clamped %q", got, want)
		}

		var found []string
		for _, l := range logs.Lines() {
			if strings.Contains(l, "broadcast counts inconsistent") {
				found = append(found, l)
			}
		}
		if len(found) != 1 {
			t.Fatalf("the corrupt-count replay logged %d anomaly warning(s), want exactly 1; captured: %v",
				len(found), logs.Lines())
		}
		line := found[0]

		if got := testutil.ParseLogFieldsMulti(line)["app"]; len(got) != 1 || got[0] != b.AppID() {
			t.Errorf("the count-anomaly warning parses out app=%v, want exactly one `app` key equal to %q"+
				" (requirement 14.1)\nline: %s", got, b.AppID(), line)
		}
		// Every element of the anomaly is readable back as a field, so the line
		// explains the corrupt row on its own.
		fields := testutil.ParseLogFields(line)
		for _, want := range []struct{ key, value string }{
			{"request_id", reqID},
			{"app_id", b.AppID()},
			{"sent", "3"},
			{"failed", "2"},
			{"total", "1"},
			{"reported_total", "5"},
		} {
			if got := fields[want.key]; got != want.value {
				t.Errorf("the count-anomaly warning parses out %s=%q, want %q\nline: %s",
					want.key, got, want.value, line)
			}
		}
	})
}

// TestBroadcastInconsistentCountsWarningCarriesAppKey is the bug condition of
// root cause B-R1: the count-anomaly warning of the idempotent replay receipt is
// the one App-context line that does not go through the single log exit
// ((*Bot).logf, i.e. App.LogTag()), so it cannot be selected by the `app=<App_ID>`
// filter every other App-attributed line answers to (requirements 14.1, 14.7).
//
// Attribution is judged by PARSING the line and comparing the `app` value for
// equality, never by substring search: a valid App_ID may be a single byte, so a
// substring test would pass on another App's line (requirement 15.26).
//
// Validates: Requirements 1.7, 2.7
func TestBroadcastInconsistentCountsWarningCarriesAppKey(t *testing.T) {
	// The warning is owned by the App-aware wrapper, so the trigger is a Bot —
	// the same object production holds when a replay reads a corrupt row.
	b := newTestBot(t)
	logs := testutil.CaptureLogs(t)

	const reqID = "bc-attr"
	appID := b.AppID()
	// A corrupt / partially written broadcast_job row: delivered + failed exceeds
	// the recorded total, which is what makes the replay emit the anomaly warning.
	res := db.BroadcastResult{RequestID: reqID, Status: db.BroadcastStatusDone, Total: 1, Sent: 3, Failed: 2}
	b.broadcastReceipt(reqID, res, nil, "en")

	var line string
	for _, l := range logs.Lines() {
		if strings.Contains(l, "broadcast counts inconsistent") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("the corrupt-count replay logged no anomaly warning at all; captured: %v", logs.Lines())
	}
	if got := testutil.ParseLogFieldsMulti(line)["app"]; len(got) != 1 || got[0] != appID {
		t.Errorf("the count-anomaly warning parses out app=%v, want exactly one `app` key equal to %q"+
			" (requirement 14.1): the line is written with a bare log.Printf and carries only"+
			" app_id=, so filtering on app=<App_ID> misses it entirely.\nline: %s", got, appID, line)
	}
}

// TestBroadcastSenderMissingRefusalLinesParseStrictly is the RESIDENT judgement
// of the two broadcast refusal lines task 5.1 repaired (F-076, F-086): the
// step ③ refusal of broadcastSenderReady, whose `(registered=%t)` used to glue a
// '(' to the key and a ')' to the value, and the step ⑤ refusal of
// cardBroadcastConfirm, whose `request_id=%s:` used to glue a ':' to the value.
// Property 21 cannot host either: its fixture registers a Sender for every App,
// so both branches are unreachable there by construction.
//
// Each line is judged three ways: testutil.ParseLogFieldsStrict reports zero
// anomalies, the repaired field reads back as the value that was formatted into
// it, and Property 21's whole line judgement (p21CheckLines) accepts the
// capture. Attribution is by parsed-value equality, never substring search.
//
// Validates: Requirements 2.13, 3.15
func TestBroadcastSenderMissingRefusalLinesParseStrictly(t *testing.T) {
	// refusal selects the single "broadcast refused" line of a capture and
	// judges its shape; the caller checks the field it is about.
	refusal := func(t *testing.T, logs *testutil.LogBuffer, b *Bot) map[string]string {
		t.Helper()
		var found []string
		for _, l := range logs.Lines() {
			if strings.Contains(l, "broadcast refused") {
				found = append(found, l)
			}
		}
		if len(found) != 1 {
			t.Fatalf("the refused confirm logged %d refusal line(s), want exactly 1; captured: %q",
				len(found), logs.Lines())
		}
		line := found[0]
		fields, anomalies := testutil.ParseLogFieldsStrict(line)
		for _, a := range anomalies {
			t.Errorf("the refusal line has a field the parse cannot read back: %s\nline: %q", a, line)
		}
		if got := testutil.ParseLogFieldsMulti(line)["app"]; len(got) != 1 || got[0] != b.AppID() {
			t.Errorf("the refusal line parses out app=%v, want exactly one `app` key equal to %q"+
				" (requirement 14.1)\nline: %q", got, b.AppID(), line)
		}
		if got := fields["app_id"]; got != b.AppID() {
			t.Errorf("the refusal line parses out app_id=%q, want %q\nline: %q", got, b.AppID(), line)
		}
		p21AssertLines(t, logs.Lines(), p21Want{appID: b.AppID(), name: b.app.Name})
		return fields
	}

	t.Run("step 3 refusal reads back registered", func(t *testing.T) {
		b := newTestBot(t) // its IO registry is empty: no Sender under this App_ID
		logs := testutil.CaptureLogs(t)

		resp, oc, err := b.cardBroadcastConfirm(context.Background(), b.app.AdminOpenID, "en", "bc-f086-step3")
		if oc != dedup.Committed || err != nil {
			t.Fatalf("confirm without a registered Sender: outcome=%v err=%v, want Committed, nil", oc, err)
		}
		if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_app_unavailable", "en") {
			t.Fatalf("confirm without a registered Sender answered %v, want the broadcast_app_unavailable toast", resp)
		}

		fields := refusal(t, logs, b)
		if got, ok := fields["registered"]; !ok || got != "false" {
			t.Errorf("the step ③ refusal parses out registered=%q (present=%t), want \"false\"", got, ok)
		}
	})

	t.Run("step 5 refusal reads back request_id", func(t *testing.T) {
		b, _ := newCommandBot(t)
		const reqID = "bc-f086-step5"
		putPending(t, b, reqID, "a broadcast whose sender vanishes")

		// The registration must pass step ③ and be gone by step ⑤ — the "vanished
		// between step ③ and here" case the production branch exists for. The
		// staging claim of step ④ reads the store's clock seam, which runs on this
		// goroutine between the two, so clearing the registered runtime's Sender
		// there is deterministic and race-free.
		rt, ok := b.io.Registry().Get(b.AppID())
		if !ok || rt.Sender == nil {
			t.Fatalf("fixture has no Sender registered for %q", b.AppID())
		}
		sender := rt.Sender
		t.Cleanup(func() { rt.Sender = sender })
		armed := true
		b.pendingBc.now = func() time.Time {
			if armed {
				armed = false
				rt.Sender = nil
			}
			return time.Now()
		}
		logs := testutil.CaptureLogs(t)

		resp, oc, err := b.cardBroadcastConfirm(context.Background(), testAdminOpenID, "en", reqID)
		if armed {
			t.Fatal("the confirm never reached the staging claim of step ④, so step ⑤ was not exercised")
		}
		if oc != dedup.Committed || err != nil {
			t.Fatalf("confirm whose Sender vanished: outcome=%v err=%v, want Committed, nil", oc, err)
		}
		if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_app_unavailable", "en") {
			t.Fatalf("confirm whose Sender vanished answered %v, want the broadcast_app_unavailable toast", resp)
		}

		fields := refusal(t, logs, b)
		if got := fields["request_id"]; got != reqID {
			t.Errorf("the step ⑤ refusal parses out request_id=%q, want %q", got, reqID)
		}
		// The step ③ line also reads "broadcast refused"; its registered= field
		// would mean the capture judged the wrong branch.
		if _, ok := fields["registered"]; ok {
			t.Errorf("the refusal line carries registered=, i.e. it is the step ③ refusal, not step ⑤")
		}
	})
}

// --- pendingBroadcastStore -------------------------------------------------

func TestPendingBroadcastStore(t *testing.T) {
	const app = "app-a"
	s := newPendingBroadcastStore(2, pendingBroadcastTTL)

	// put creates an open entry that claim can take.
	mustPut(t, s, app, "r1", "m1")
	if msg, res := s.claim(app, "r1"); res != claimOK || msg != "m1" {
		t.Fatalf("claim(r1) = (%q,%v), want (m1,claimOK)", msg, res)
	}
	// The entry is now confirming; consume removes it for good.
	s.consume(app, "r1")
	if _, res := s.claim(app, "r1"); res != claimMissing {
		t.Fatalf("claim(r1) after consume = %v, want claimMissing", res)
	}

	// Overwriting the same id does not grow the store and refreshes the message.
	mustPut(t, s, app, "k", "v1")
	mustPut(t, s, app, "k", "v2")
	if got := storeLen(s); got != 1 {
		t.Fatalf("store len after overwrite = %d, want 1", got)
	}
	if got := s.countValid(app); got != 1 {
		t.Fatalf("countValid after overwrite = %d, want 1", got)
	}
	if msg, res := s.claim(app, "k"); res != claimOK || msg != "v2" {
		t.Errorf("claim(k) = (%q,%v), want (v2,claimOK) (overwritten)", msg, res)
	}
	s.consume(app, "k")
}

// TestPendingBroadcastStoreStateMachine pins the atomic, conditional transitions
// that close the confirm/cancel business-state race (P1-2). Each case is fully
// deterministic (no goroutines, no sleeps): it drives the store through an exact
// sequence and asserts every transition result.
func TestPendingBroadcastStoreStateMachine(t *testing.T) {
	const app = "app-a"

	t.Run("claim then cancel is refused until released", func(t *testing.T) {
		s := newPendingBroadcastStore(4, pendingBroadcastTTL)
		mustPut(t, s, app, "id", "m")
		if msg, res := s.claim(app, "id"); res != claimOK || msg != "m" {
			t.Fatalf("claim = (%q,%v), want (m,claimOK)", msg, res)
		}
		// A cancel racing an in-flight confirm cannot discard the entry.
		if res := s.cancel(app, "id"); res != cancelInFlight {
			t.Fatalf("cancel while confirming = %v, want cancelInFlight", res)
		}
		if _, phase, ok := peekPending(s, app, "id"); !ok || phase != phaseConfirming {
			t.Fatalf("entry after refused cancel = (phase=%d,present=%v), want present & confirming", phase, ok)
		}
		// Once the confirm releases (its StartBroadcast failed), a cancel wins.
		s.release(app, "id")
		if res := s.cancel(app, "id"); res != cancelDone {
			t.Fatalf("cancel after release = %v, want cancelDone", res)
		}
		if _, _, ok := peekPending(s, app, "id"); ok {
			t.Fatal("entry should be gone after cancelDone")
		}
	})

	t.Run("cancel then claim never revives", func(t *testing.T) {
		s := newPendingBroadcastStore(4, pendingBroadcastTTL)
		mustPut(t, s, app, "id", "m")
		if res := s.cancel(app, "id"); res != cancelDone {
			t.Fatalf("cancel = %v, want cancelDone", res)
		}
		// A confirm that lost the race finds nothing.
		if _, res := s.claim(app, "id"); res != claimMissing {
			t.Fatalf("claim after cancel = %v, want claimMissing", res)
		}
		// A late failure-restore from that confirm must NOT recreate the entry.
		s.release(app, "id")
		if _, res := s.claim(app, "id"); res != claimMissing {
			t.Fatalf("claim after release = %v, want claimMissing (never revived)", res)
		}
		if _, _, ok := peekPending(s, app, "id"); ok {
			t.Fatal("release must not resurrect a cancelled entry")
		}
	})

	t.Run("consume then cancel is missing", func(t *testing.T) {
		s := newPendingBroadcastStore(4, pendingBroadcastTTL)
		mustPut(t, s, app, "id", "m")
		if _, res := s.claim(app, "id"); res != claimOK {
			t.Fatalf("claim = %v, want claimOK", res)
		}
		s.consume(app, "id") // broadcast accepted
		if res := s.cancel(app, "id"); res != cancelMissing {
			t.Fatalf("cancel after consume = %v, want cancelMissing", res)
		}
	})

	t.Run("double claim is in-flight", func(t *testing.T) {
		s := newPendingBroadcastStore(4, pendingBroadcastTTL)
		mustPut(t, s, app, "id", "m")
		if _, res := s.claim(app, "id"); res != claimOK {
			t.Fatalf("first claim = %v, want claimOK", res)
		}
		if _, res := s.claim(app, "id"); res != claimInFlight {
			t.Fatalf("second claim = %v, want claimInFlight", res)
		}
	})

	t.Run("accepted entry keeps its slot and cannot be cancelled", func(t *testing.T) {
		s := newPendingBroadcastStore(4, pendingBroadcastTTL)
		mustPut(t, s, app, "id", "m")
		if _, res := s.claim(app, "id"); res != claimOK {
			t.Fatalf("claim = %v, want claimOK", res)
		}
		if !s.markRunning(app, "id") {
			t.Fatal("markRunning = false, want true (confirming -> running)")
		}
		// Acceptance does NOT remove the entry: it goes on occupying capacity
		// until its terminal state (requirement 10.18).
		if _, phase, ok := peekPending(s, app, "id"); !ok || phase != phaseRunning {
			t.Fatalf("entry after markRunning = (phase=%d,present=%v), want present & running", phase, ok)
		}
		if got := s.countValid(app); got != 1 {
			t.Fatalf("countValid after markRunning = %d, want 1", got)
		}
		if _, res := s.claim(app, "id"); res != claimRunning {
			t.Fatalf("claim of a running entry = %v, want claimRunning", res)
		}
		if res := s.cancel(app, "id"); res != cancelRunning {
			t.Fatalf("cancel of a running entry = %v, want cancelRunning", res)
		}
		if _, _, ok := peekPending(s, app, "id"); !ok {
			t.Fatal("a refused cancel must leave the running entry in place")
		}
		// Only the worker's terminal removal frees the slot.
		s.consume(app, "id")
		if got := s.countValid(app); got != 0 {
			t.Fatalf("countValid after terminal consume = %d, want 0", got)
		}
	})
}

// TestPendingBroadcastStoreExpiry pins the lazy purge with an injected clock: an
// expired open entry frees its slot at the next entry point and a confirm that
// hits it is told the confirmation expired (requirements 10.13, 10.15), while a
// running entry survives any amount of elapsed time (requirement 10.18).
func TestPendingBroadcastStoreExpiry(t *testing.T) {
	const app = "app-a"
	ttl := 10 * time.Minute
	base := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	clock := base
	s := newPendingBroadcastStore(2, ttl)
	s.now = func() time.Time { return clock }

	mustPut(t, s, app, "old", "m")
	mustPut(t, s, app, "run", "m")
	if _, res := s.claim(app, "run"); res != claimOK {
		t.Fatalf("claim(run) = %v, want claimOK", res)
	}
	if !s.markRunning(app, "run") {
		t.Fatal("markRunning(run) = false, want true")
	}

	clock = base.Add(ttl) // exactly at the TTL: the open entry is expired
	if _, res := s.claim(app, "old"); res != claimExpired {
		t.Fatalf("claim of an expired entry = %v, want claimExpired", res)
	}
	if got := s.countValid(app); got != 1 {
		t.Fatalf("countValid after expiry = %d, want 1 (only the running entry)", got)
	}

	clock = base.Add(100 * ttl) // a long-running broadcast is still valid
	if _, phase, ok := peekPending(s, app, "run"); !ok || phase != phaseRunning {
		t.Fatalf("running entry after %v = (phase=%d,present=%v), want present & running", 100*ttl, phase, ok)
	}
	// The freed slot is reusable, so expired entries can never block the App.
	mustPut(t, s, app, "fresh", "m")
	if got := s.countValid(app); got != 2 {
		t.Fatalf("countValid after reuse = %d, want 2", got)
	}
}

// TestPendingBroadcastStoreConcurrentClaimVsCancel is the deterministic-outcome
// concurrency proof for P1-2: on a single fresh entry, a confirm's claim and an
// admin's cancel race with a common start barrier; EXACTLY ONE of {claim OK,
// cancel Done} may win each round, never both and never neither. Run over many
// rounds so `go test -race` exercises the store's locking and the invariant
// holds under real contention.
func TestPendingBroadcastStoreConcurrentClaimVsCancel(t *testing.T) {
	const rounds = 3000
	const app = "app-a"
	for i := 0; i < rounds; i++ {
		s := newPendingBroadcastStore(4, pendingBroadcastTTL)
		mustPut(t, s, app, "bc", "m")

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)

		var claimRes claimResult
		var cancelRes cancelResult
		go func() {
			defer wg.Done()
			<-start
			_, claimRes = s.claim(app, "bc")
		}()
		go func() {
			defer wg.Done()
			<-start
			cancelRes = s.cancel(app, "bc")
		}()
		close(start) // release both goroutines together
		wg.Wait()

		claimWon := claimRes == claimOK
		cancelWon := cancelRes == cancelDone
		if claimWon == cancelWon {
			// Both true (both won) or both false (neither won) are illegal: the
			// two transitions are mutually exclusive under the store lock.
			t.Fatalf("round %d: exactly one of claim/cancel must win, got claim=%v cancel=%v", i, claimRes, cancelRes)
		}
	}
}

// TestPendingBroadcastStoreRejectsWhenFull replaces the old "evict the oldest"
// test: the store now REJECTS a request from a full App instead of dropping an
// entry, because evicting would silently void a confirmation card the
// administrator just received (requirement 10.7). It also pins the per-App
// accounting: a full App does not affect another App's capacity.
func TestPendingBroadcastStoreRejectsWhenFull(t *testing.T) {
	const (
		capacity = 4
		appA     = "app-a"
		appB     = "app-b"
	)
	s := newPendingBroadcastStore(capacity, pendingBroadcastTTL)
	filled := []string{"k0", "k1", "k2", "k3"}
	for _, k := range filled {
		mustPut(t, s, appA, k, "m")
	}

	if err := s.put(appA, "k4", "m"); !errors.Is(err, ErrTooManyPending) {
		t.Fatalf("put on a full app = %v, want ErrTooManyPending", err)
	}
	// Nothing was evicted and the rejected key was not stored.
	for _, k := range filled {
		if _, _, ok := peekPending(s, appA, k); !ok {
			t.Errorf("key %q must survive a rejected put", k)
		}
	}
	if _, _, ok := peekPending(s, appA, "k4"); ok {
		t.Error("a rejected put must not store its entry")
	}
	if got := s.countValid(appA); got != capacity {
		t.Errorf("countValid(appA) = %d, want %d", got, capacity)
	}

	// Another App is unaffected, and the same request_id there is a distinct entry.
	mustPut(t, s, appB, "k0", "other app")
	if got := s.countValid(appB); got != 1 {
		t.Errorf("countValid(appB) = %d, want 1", got)
	}
	if msg, _, ok := peekPending(s, appA, "k0"); !ok || msg != "m" {
		t.Errorf("appA k0 = (%q,%v), want (m,true): App_IDs must not overwrite each other", msg, ok)
	}

	// Freeing one slot lets the App accept a new request again.
	s.consume(appA, "k0")
	mustPut(t, s, appA, "k4", "m")
}

// --- broadcast test helpers ------------------------------------------------

var errTest = &testError{"boom"}

type testError struct{ s string }

func (e *testError) Error() string { return e.s }

// pendingCount returns the number of staging entries held for b's OWN App_ID. It
// is App-scoped on purpose: the store is process-shared and bucketed per App
// (requirement 10.7), so a count over the whole map would make one App's
// broadcast look like another's.
func pendingCount(b *Bot) int { return storeLenFor(b.pendingBc, b.AppID()) }

// singlePending returns the single entry stored under b's App_ID together with
// that App's entry count, for asserting the /send_all confirm flow.
func singlePending(t *testing.T, b *Bot) (requestID, message string, n int) {
	t.Helper()
	b.pendingBc.mu.Lock()
	defer b.pendingBc.mu.Unlock()
	for k, v := range b.pendingBc.m {
		if k.appID != b.AppID() {
			continue
		}
		n++
		requestID, message = k.requestID, v.message
	}
	return requestID, message, n
}

// mustPut stores a pending broadcast for appID and fails the test if the store
// rejects it, so a test that only needs a pre-seeded entry does not silently
// proceed with an empty store.
func mustPut(t *testing.T, s *pendingBroadcastStore, appID, requestID, message string) {
	t.Helper()
	if err := s.put(appID, requestID, message); err != nil {
		t.Fatalf("put(%q,%q) = %v, want nil", appID, requestID, err)
	}
}

// putPending seeds an entry under the App_ID of the connection that would have
// delivered the /send_all — i.e. the Bot's OWN App_ID, which is the only App_ID
// the channel layer ever uses for a broadcast (requirement 10.1).
func putPending(t *testing.T, b *Bot, requestID, message string) {
	t.Helper()
	mustPut(t, b.pendingBc, b.AppID(), requestID, message)
}

func storeLen(s *pendingBroadcastStore) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// storeLenFor counts the entries of ONE App_ID, so a shared store's per-App
// buckets stay independently assertable.
func storeLenFor(s *pendingBroadcastStore, appID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k := range s.m {
		if k.appID == appID {
			n++
		}
	}
	return n
}

// peekPending returns the message and phase for id and whether it is present,
// under s.mu so tests never read s.m without the lock. It is read-only: it does
// not mutate any entry's state (unlike claim/cancel/consume).
func peekPending(s *pendingBroadcastStore, appID, id string) (message string, phase pendingPhase, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pb, ok := s.m[pendingKey{appID: appID, requestID: id}]
	return pb.message, pb.phase, ok
}

// waitForBroadcastStatus polls b.io.GetBroadcast until the job reaches want or
// the timeout elapses, then returns the persisted result. Polling the persisted
// status is the deterministic proof that the worker's finalize has already run
// (mirrors io/broadcast_test.go's waitForBroadcastStatus), so a status-dependent
// replay assertion is never racy. newCommandBot binds no recipients, so a worker
// finalizes to done quickly as long as StopBroadcasts has not run.
func waitForBroadcastStatus(t *testing.T, b *Bot, reqID, want string) db.BroadcastResult {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, err := b.io.GetBroadcast(b.AppID(), reqID)
		if err == nil && r.Status == want {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("app %s broadcast %q status = %q (err=%v), want %q within timeout",
				b.AppID(), reqID, r.Status, err, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitForPendingGone polls until the staging entry of (b's App_ID, reqID) has been
// released. The release is the LAST step of a worker's terminal exit — after the
// terminal log and the administrator notification — so once it has happened every
// observable side effect of that broadcast has landed, which is what makes a
// "nothing else was sent" assertion deterministic.
func waitForPendingGone(t *testing.T, b *Bot, reqID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, ok := peekPending(b.pendingBc, b.AppID(), reqID); !ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("app %s staging entry %q was not released within timeout (req 10.14/10.18)", b.AppID(), reqID)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
