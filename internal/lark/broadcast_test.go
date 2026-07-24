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
	if got, want := textOf(t, rec.last(t)), i18n.T("broadcast_not_admin", "en"); got != want {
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
	b.pendingBc.put("bc-x", "hello all")
	resp, oc, err := b.onCardAction(context.Background(), cardAction("ou_notadmin",
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-x"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("non-admin confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_not_admin", "en") {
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
	b.pendingBc.put("bc-ok", "hello everyone")

	resp, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-ok"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("admin confirm: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("admin confirm must return a receipt toast, got %v", resp)
	}
	// The pending entry is consumed once the broadcast is accepted (idempotent
	// by request_id thereafter).
	if pendingCount(b) != 0 {
		t.Errorf("pending broadcasts after accept = %d, want 0", pendingCount(b))
	}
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
	b.pendingBc.put("bc-r", "hello everyone")

	// First confirm: accepted; the pending entry is consumed.
	if _, oc, err := b.onCardAction(context.Background(), cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": "bc-r"})); oc != dedup.Committed || err != nil {
		t.Fatalf("first confirm: outcome=%v err=%v", oc, err)
	}
	if pendingCount(b) != 0 {
		t.Fatalf("pending after first confirm = %d, want 0 (consumed on accept)", pendingCount(b))
	}

	// The worker finalizes to done quickly (no recipients bound). Polling the
	// persisted status makes the replay assertion deterministic.
	done := waitForBroadcastStatus(t, b, "bc-r", db.BroadcastStatusDone)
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
	// It must echo the persisted done receipt (broadcast_done 0/0 here), NOT a
	// spurious "expired".
	if want := broadcastReceipt(done, nil, "en"); resp.Toast.Content != want {
		t.Errorf("repeated confirm toast = %q, want persisted receipt %q", resp.Toast.Content, want)
	}
	if resp.Toast.Content == i18n.T("broadcast_expired", "en") {
		t.Error("repeated confirm falsely reported broadcast_expired")
	}
	// No second job / no resend: the persisted status is unchanged and no new
	// outbound message was produced by the replay.
	if after, _ := b.io.GetBroadcast("bc-r"); after != done {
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
	if _, err := b.io.StartBroadcast("bc-x", "hi"); err != nil {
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
	if want := broadcastReceipt(done, nil, "en"); resp.Toast.Content != want {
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
	b.pendingBc.put("bc-if", "mid-confirm broadcast")
	// Force phaseConfirming, as if a first confirm had claimed it and is blocked
	// inside StartBroadcast.
	if _, res := b.pendingBc.claim("bc-if"); res != claimOK {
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
	if _, phase, ok := peekPending(b.pendingBc, "bc-if"); !ok || phase != phaseConfirming {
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
	if _, gerr := b.io.GetBroadcast("bc-nope"); !errors.Is(gerr, db.ErrBroadcastNotFound) {
		t.Errorf("GetBroadcast after unknown-id confirm err = %v, want ErrBroadcastNotFound (replay is read-only)", gerr)
	}
}

func TestOnCardAction_BroadcastCancelDiscardsPending(t *testing.T) {
	b, _ := newCommandBot(t)
	b.pendingBc.put("bc-c", "to be cancelled")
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
// value) is rejected with broadcast_not_admin and the admin's pending entry is
// left intact — a non-admin can no longer evict it and force a later "expired"
// (requirements 13.2, 17.2, 17.4).
func TestOnCardAction_BroadcastCancelNonAdminDoesNotDelete(t *testing.T) {
	b, _ := newCommandBot(t)
	b.pendingBc.put("bc-n", "admin's pending broadcast")

	resp, oc, err := b.onCardAction(context.Background(), cardAction("ou_notadmin",
		map[string]interface{}{"action": actionBroadcastCancel, "request_id": "bc-n"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("non-admin broadcast cancel: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_not_admin", "en") {
		t.Fatalf("non-admin broadcast cancel toast = %v, want not-admin", resp)
	}
	// The pending entry must be untouched (still present as an open entry).
	if n := pendingCount(b); n != 1 {
		t.Errorf("pending after non-admin cancel = %d, want 1 (untouched)", n)
	}
	if msg, phase, ok := peekPending(b.pendingBc, "bc-n"); !ok || phase != phaseOpen || msg != "admin's pending broadcast" {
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
			b.pendingBc.put("bc-g", "still pending")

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
	b.pendingBc.put("bc-inflight", "mid-confirm broadcast")
	// Force the entry into phaseConfirming, as if a confirm had claimed it and is
	// blocked inside StartBroadcast.
	if _, res := b.pendingBc.claim("bc-inflight"); res != claimOK {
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
	if _, phase, ok := peekPending(b.pendingBc, "bc-inflight"); !ok || phase != phaseConfirming {
		t.Errorf("entry after in-flight cancel = (phase=%d, present=%v), want present & confirming", phase, ok)
	}
}

// --- broadcastReceipt (requirement 13.1 / 13.4 / 13.11 / 13.13) ------------

func TestBroadcastReceipt(t *testing.T) {
	summary := "12 封发送失败"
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
			name:      "other error is generic",
			err:       errTest,
			wantEqual: i18n.T("toast_error", "en"),
		},
		{
			name:      "accepted",
			result:    db.BroadcastResult{Status: broadcastAcceptedStatus},
			wantEqual: i18n.T("broadcast_accepted", "en"),
		},
		{
			name:      "pending maps to accepted",
			result:    db.BroadcastResult{Status: db.BroadcastStatusPending},
			wantEqual: i18n.T("broadcast_accepted", "en"),
		},
		{
			name:      "running",
			result:    db.BroadcastResult{Status: db.BroadcastStatusRunning},
			wantEqual: i18n.T("broadcast_running", "en"),
		},
		{
			name:      "done with counts",
			result:    db.BroadcastResult{Status: db.BroadcastStatusDone, Sent: 3, Failed: 1},
			wantEqual: i18n.Tf("broadcast_done", "en", 3, 1),
		},
		{
			name:        "failed with summary",
			result:      db.BroadcastResult{Status: db.BroadcastStatusFailed, ErrorSummary: summary},
			wantSubstrs: []string{i18n.T("broadcast_failed", "en"), summary},
		},
		{
			name:      "failed without summary",
			result:    db.BroadcastResult{Status: db.BroadcastStatusFailed},
			wantEqual: i18n.T("broadcast_failed", "en"),
		},
		{
			name:        "interrupted with summary",
			result:      db.BroadcastResult{Status: db.BroadcastStatusInterrupted, ErrorSummary: summary},
			wantSubstrs: []string{i18n.T("broadcast_interrupted", "en"), summary},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := broadcastReceipt(tt.result, tt.err, "en")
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

// --- pendingBroadcastStore -------------------------------------------------

func TestPendingBroadcastStore(t *testing.T) {
	s := newPendingBroadcastStore(2)

	// put creates an open entry that claim can take.
	s.put("r1", "m1")
	if msg, res := s.claim("r1"); res != claimOK || msg != "m1" {
		t.Fatalf("claim(r1) = (%q,%v), want (m1,claimOK)", msg, res)
	}
	// The entry is now confirming; consume removes it for good.
	s.consume("r1")
	if _, res := s.claim("r1"); res != claimMissing {
		t.Fatalf("claim(r1) after consume = %v, want claimMissing", res)
	}

	// Overwriting the same id does not grow the store and refreshes the message.
	s.put("k", "v1")
	s.put("k", "v2")
	if got := storeLen(s); got != 1 {
		t.Fatalf("store len after overwrite = %d, want 1", got)
	}
	if msg, res := s.claim("k"); res != claimOK || msg != "v2" {
		t.Errorf("claim(k) = (%q,%v), want (v2,claimOK) (overwritten)", msg, res)
	}
	s.consume("k")

	// Exceeding capacity evicts the oldest OPEN entry (bounded memory).
	s.put("a", "va")
	s.put("b", "vb")
	s.put("c", "vc") // evicts "a"
	if _, _, ok := peekPending(s, "a"); ok {
		t.Error("oldest entry a should have been evicted")
	}
	if _, _, ok := peekPending(s, "b"); !ok {
		t.Error("b should still be present")
	}
	if _, _, ok := peekPending(s, "c"); !ok {
		t.Error("c should still be present")
	}
}

// TestPendingBroadcastStoreStateMachine pins the atomic, conditional transitions
// that close the confirm/cancel business-state race (P1-2). Each case is fully
// deterministic (no goroutines, no sleeps): it drives the store through an exact
// sequence and asserts every transition result.
func TestPendingBroadcastStoreStateMachine(t *testing.T) {
	t.Run("claim then cancel is refused until released", func(t *testing.T) {
		s := newPendingBroadcastStore(4)
		s.put("id", "m")
		if msg, res := s.claim("id"); res != claimOK || msg != "m" {
			t.Fatalf("claim = (%q,%v), want (m,claimOK)", msg, res)
		}
		// A cancel racing an in-flight confirm cannot discard the entry.
		if res := s.cancel("id"); res != cancelInFlight {
			t.Fatalf("cancel while confirming = %v, want cancelInFlight", res)
		}
		if _, phase, ok := peekPending(s, "id"); !ok || phase != phaseConfirming {
			t.Fatalf("entry after refused cancel = (phase=%d,present=%v), want present & confirming", phase, ok)
		}
		// Once the confirm releases (its StartBroadcast failed), a cancel wins.
		s.release("id")
		if res := s.cancel("id"); res != cancelDone {
			t.Fatalf("cancel after release = %v, want cancelDone", res)
		}
		if _, _, ok := peekPending(s, "id"); ok {
			t.Fatal("entry should be gone after cancelDone")
		}
	})

	t.Run("cancel then claim never revives", func(t *testing.T) {
		s := newPendingBroadcastStore(4)
		s.put("id", "m")
		if res := s.cancel("id"); res != cancelDone {
			t.Fatalf("cancel = %v, want cancelDone", res)
		}
		// A confirm that lost the race finds nothing.
		if _, res := s.claim("id"); res != claimMissing {
			t.Fatalf("claim after cancel = %v, want claimMissing", res)
		}
		// A late failure-restore from that confirm must NOT recreate the entry.
		s.release("id")
		if _, res := s.claim("id"); res != claimMissing {
			t.Fatalf("claim after release = %v, want claimMissing (never revived)", res)
		}
		if _, _, ok := peekPending(s, "id"); ok {
			t.Fatal("release must not resurrect a cancelled entry")
		}
	})

	t.Run("consume then cancel is missing", func(t *testing.T) {
		s := newPendingBroadcastStore(4)
		s.put("id", "m")
		if _, res := s.claim("id"); res != claimOK {
			t.Fatalf("claim = %v, want claimOK", res)
		}
		s.consume("id") // broadcast accepted
		if res := s.cancel("id"); res != cancelMissing {
			t.Fatalf("cancel after consume = %v, want cancelMissing", res)
		}
	})

	t.Run("double claim is in-flight", func(t *testing.T) {
		s := newPendingBroadcastStore(4)
		s.put("id", "m")
		if _, res := s.claim("id"); res != claimOK {
			t.Fatalf("first claim = %v, want claimOK", res)
		}
		if _, res := s.claim("id"); res != claimInFlight {
			t.Fatalf("second claim = %v, want claimInFlight", res)
		}
	})
}

// TestPendingBroadcastStoreConcurrentClaimVsCancel is the deterministic-outcome
// concurrency proof for P1-2: on a single fresh entry, a confirm's claim and an
// admin's cancel race with a common start barrier; EXACTLY ONE of {claim OK,
// cancel Done} may win each round, never both and never neither. Run over many
// rounds so `go test -race` exercises the store's locking and the invariant
// holds under real contention.
func TestPendingBroadcastStoreConcurrentClaimVsCancel(t *testing.T) {
	const rounds = 3000
	for i := 0; i < rounds; i++ {
		s := newPendingBroadcastStore(4)
		s.put("bc", "m")

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)

		var claimRes claimResult
		var cancelRes cancelResult
		go func() {
			defer wg.Done()
			<-start
			_, claimRes = s.claim("bc")
		}()
		go func() {
			defer wg.Done()
			<-start
			cancelRes = s.cancel("bc")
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

// TestPendingBroadcastStoreEvictsFirstInsertedDeterministically pins the
// eviction tie-break. Entries inserted back-to-back share a coarse wall-clock
// tick, so a timestamp-based "oldest" would tie and fall back to Go's randomized
// map iteration order, evicting an arbitrary entry. Eviction must instead follow
// the strictly increasing insertion sequence: filling the store to capacity and
// putting one more always evicts the FIRST-inserted key and keeps every later
// one. Repeating over many fresh stores proves the choice does not depend on map
// iteration order (the pre-fix code fails this within a handful of trials).
func TestPendingBroadcastStoreEvictsFirstInsertedDeterministically(t *testing.T) {
	const (
		capacity = 4
		trials   = 2000
	)
	for i := 0; i < trials; i++ {
		s := newPendingBroadcastStore(capacity)
		// Insert exactly `capacity` entries back-to-back (same clock tick); the
		// insertion order is fixed, so "k0" is the oldest. All are phaseOpen.
		for _, k := range []string{"k0", "k1", "k2", "k3"} {
			s.put(k, "m")
		}
		// One put over capacity must evict the first-inserted OPEN key, "k0".
		s.put("k4", "m")

		if _, _, ok := peekPending(s, "k0"); ok {
			t.Fatalf("trial %d: first-inserted key k0 should have been evicted", i)
		}
		for _, k := range []string{"k1", "k2", "k3", "k4"} {
			if _, _, ok := peekPending(s, k); !ok {
				t.Fatalf("trial %d: key %q should still be present", i, k)
			}
		}
	}
}

// --- broadcast test helpers ------------------------------------------------

var errTest = &testError{"boom"}

type testError struct{ s string }

func (e *testError) Error() string { return e.s }

// pendingCount returns the number of pending broadcasts held by b.
func pendingCount(b *Bot) int { return storeLen(b.pendingBc) }

// singlePending returns the single stored (requestID, message) pair and the
// count, for asserting the /send_all confirm flow.
func singlePending(t *testing.T, b *Bot) (requestID, message string, n int) {
	t.Helper()
	b.pendingBc.mu.Lock()
	defer b.pendingBc.mu.Unlock()
	n = len(b.pendingBc.m)
	for k, v := range b.pendingBc.m {
		requestID, message = k, v.message
	}
	return requestID, message, n
}

func storeLen(s *pendingBroadcastStore) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// peekPending returns the message and phase for id and whether it is present,
// under s.mu so tests never read s.m without the lock. It is read-only: it does
// not mutate any entry's state (unlike claim/cancel/consume).
func peekPending(s *pendingBroadcastStore, id string) (message string, phase pendingPhase, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pb, ok := s.m[id]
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
		r, err := b.io.GetBroadcast(reqID)
		if err == nil && r.Status == want {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("broadcast %q status = %q (err=%v), want %q within timeout", reqID, r.Status, err, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
