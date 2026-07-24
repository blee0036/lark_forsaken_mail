package lark

import (
	"context"
	"errors"
	"testing"
	"time"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
)

// These tests exercise the readiness state machine, the event lifecycle gate,
// and the dedup guards WITHOUT opening a real WebSocket connection. New only
// constructs the WS client (no dial happens until Start), so a Bot can be built
// and its state-machine / lifecycle / guard logic driven directly by calling
// signalReady, failStartup, StopReceiving, and the wrappers. The exhaustive
// readiness-CAS barrier and drain-ordering suite lives in task 18.7.

// newTestBot builds a Bot with a minimal config and no real network. The dedup
// janitor started by New is stopped on cleanup so the test does not leak a
// goroutine.
func newTestBot(t *testing.T) *Bot {
	t.Helper()
	cfg := &config.Config{
		Platform:  config.PlatformFeishu,
		AppID:     "test-app-id",
		AppSecret: "test-app-secret",
	}
	b := New(context.Background(), cfg, appio.New(cfg, nil))
	t.Cleanup(func() { b.dedupCache.Close() })
	return b
}

// runWithTimeout runs fn in a goroutine and fails the test if it does not return
// within d. It is used to assert that WaitEventsZero / lifecycle.waitZero return
// promptly rather than deadlocking.
func runWithTimeout(t *testing.T, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatal("operation did not complete within timeout")
	}
}

func TestNew_BuildsForBothPlatformsWithSenderAvailable(t *testing.T) {
	for _, platform := range []string{config.PlatformFeishu, config.PlatformLark} {
		cfg := &config.Config{Platform: platform, AppID: "a", AppSecret: "b"}
		b := New(context.Background(), cfg, appio.New(cfg, nil))
		t.Cleanup(func() { b.dedupCache.Close() })

		// Sender must be available before Start (requirement 2.2) so dependency
		// injection can complete before event dispatch opens.
		if b.Sender() == nil {
			t.Fatalf("platform %q: Sender() must be non-nil before Start", platform)
		}
		if b.wsCli == nil {
			t.Fatalf("platform %q: WebSocket client must be constructed", platform)
		}
		if readyState(b.state.Load()) != stStarting {
			t.Fatalf("platform %q: initial state = %d, want stStarting", platform, b.state.Load())
		}
	}
}

func TestSignalReady_TransitionsOnceAndClosesReadyCh(t *testing.T) {
	b := newTestBot(t)

	select {
	case <-b.readyCh:
		t.Fatal("readyCh must not be closed before signalReady")
	default:
	}

	b.signalReady()

	if readyState(b.state.Load()) != stReady {
		t.Fatalf("state = %d, want stReady", b.state.Load())
	}
	select {
	case <-b.readyCh:
	default:
		t.Fatal("readyCh must be closed after signalReady")
	}

	// A second signalReady must be a no-op: if the CAS guard were missing this
	// would panic on a double close of readyCh.
	b.signalReady()
	if readyState(b.state.Load()) != stReady {
		t.Fatalf("state after second signalReady = %d, want stReady", b.state.Load())
	}
}

func TestFailStartup_ReadyWinsReturnsNil(t *testing.T) {
	b := newTestBot(t)

	// signalReady wins the race first.
	b.signalReady()

	// failStartup must NOT clobber ready: it returns nil and leaves state ready
	// (requirement 2.14). The cached fatal, if any, is handled by main via
	// Errors() in the running phase.
	if err := b.failStartup(errors.New("boom")); err != nil {
		t.Fatalf("failStartup after ready = %v, want nil", err)
	}
	if readyState(b.state.Load()) != stReady {
		t.Fatalf("state = %d, want stReady (ready must win)", b.state.Load())
	}
}

func TestFailStartup_FailWinsClosesAdmissionAndLateReadyIsNoop(t *testing.T) {
	b := newTestBot(t)
	cause := errors.New("startup failure")

	if err := b.failStartup(cause); !errors.Is(err, cause) {
		t.Fatalf("failStartup = %v, want cause %v", err, cause)
	}
	if readyState(b.state.Load()) != stFailed {
		t.Fatalf("state = %d, want stFailed", b.state.Load())
	}

	// Start returns before this point only after event admission is closed
	// (requirement 2.14): a late frame must be refused.
	if b.evLC.enter() {
		t.Fatal("event admission must be closed after failStartup wins")
	}
	// readyCh must never be closed on the failed path.
	select {
	case <-b.readyCh:
		t.Fatal("readyCh must not be closed when startup failed")
	default:
	}

	// A late OnReady/OnReconnected must be a no-op once failed.
	b.signalReady()
	if readyState(b.state.Load()) != stFailed {
		t.Fatalf("late signalReady changed state to %d, want stFailed", b.state.Load())
	}
	select {
	case <-b.readyCh:
		t.Fatal("late signalReady must not close readyCh after failed")
	default:
	}

	// Event WG must already be zero (no admitted events), so the drain in the
	// failed path returns promptly.
	runWithTimeout(t, time.Second, b.WaitEventsZero)
}

func TestStopReceiving_IsIdempotent(t *testing.T) {
	b := newTestBot(t)

	b.StopReceiving()
	// A second call must not panic (double wsCancel / wsCli.Close are guarded).
	b.StopReceiving()

	if b.evLC.enter() {
		t.Fatal("event admission must be closed after StopReceiving")
	}
}

func TestLifecycle_EnterLeaveCloseWait(t *testing.T) {
	lc := newLifecycle()

	if !lc.enter() {
		t.Fatal("enter must succeed while open")
	}

	// waitZero must block while one entry is outstanding.
	done := make(chan struct{})
	go func() { lc.waitZero(); close(done) }()
	select {
	case <-done:
		t.Fatal("waitZero returned while an entry is still outstanding")
	case <-time.After(50 * time.Millisecond):
	}

	lc.leave()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waitZero did not return after leave")
	}

	// After closeAdmission, enter is refused; closeAdmission is idempotent.
	lc.closeAdmission()
	lc.closeAdmission()
	if lc.enter() {
		t.Fatal("enter must be refused after closeAdmission")
	}
}

func TestGuardErr_AcquiredCommitThenDoneReplay(t *testing.T) {
	b := newTestBot(t)
	calls := 0
	h := func() (dedup.Outcome, error) { calls++; return dedup.Committed, nil }

	if err := b.guardErr("id-1", h); err != nil {
		t.Fatalf("first guardErr = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}

	// Second call for the same id hits Done and must not run the handler again.
	if err := b.guardErr("id-1", h); err != nil {
		t.Fatalf("second guardErr = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d after Done replay, want 1", calls)
	}
}

func TestGuardErr_AbortedReturnsErrorAndAllowsRetry(t *testing.T) {
	b := newTestBot(t)
	boom := errors.New("handler failed")

	err := b.guardErr("id-2", func() (dedup.Outcome, error) { return dedup.Aborted, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("guardErr = %v, want %v", err, boom)
	}

	// An aborted entry is removed, so the same id can be re-Acquired and succeed.
	retried := 0
	if err := b.guardErr("id-2", func() (dedup.Outcome, error) { retried++; return dedup.Committed, nil }); err != nil {
		t.Fatalf("retry guardErr = %v, want nil", err)
	}
	if retried != 1 {
		t.Fatalf("retry handler calls = %d, want 1", retried)
	}
}

func TestGuardErr_PanicYieldsRetryableAndAllowsRetry(t *testing.T) {
	b := newTestBot(t)

	err := b.guardErr("id-3", func() (dedup.Outcome, error) { panic("kaboom") })
	if !errors.Is(err, errRetryable) {
		t.Fatalf("panic guardErr = %v, want errRetryable", err)
	}

	// After a panic-abort the id must be re-Acquirable and succeed.
	if err := b.guardErr("id-3", func() (dedup.Outcome, error) { return dedup.Committed, nil }); err != nil {
		t.Fatalf("retry after panic = %v, want nil", err)
	}
}

func TestGuardErr_InFlightMirrorsCommittedOutcome(t *testing.T) {
	b := newTestBot(t)

	started := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = b.guardErr("dup", func() (dedup.Outcome, error) {
			close(started)
			<-release
			return dedup.Committed, nil
		})
	}()
	<-started // the original now owns "dup" (InFlight)

	result := make(chan error, 1)
	go func() {
		result <- b.guardErr("dup", func() (dedup.Outcome, error) {
			t.Error("duplicate handler must not run while original is in flight")
			return dedup.Committed, nil
		})
	}()

	// Let the original commit; the duplicate waiter mirrors Committed -> nil.
	close(release)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("mirrored in-flight guardErr = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("duplicate waiter did not resolve")
	}
}

func TestGuardErr_OverloadedReturnsRetryableWithoutRunningHandler(t *testing.T) {
	b := newTestBot(t)
	// Replace the default cache with a size-1 cache and occupy it with an
	// in-flight entry so the next Begin has nothing evictable and returns
	// Overloaded (requirement 16.9).
	b.dedupCache.Close()
	b.dedupCache = dedup.New(1, time.Minute)
	t.Cleanup(func() { b.dedupCache.Close() })

	if got := b.dedupCache.Begin("occupied"); got != dedup.Acquired {
		t.Fatalf("Begin(occupied) = %v, want Acquired", got)
	}

	ran := false
	err := b.guardErr("other", func() (dedup.Outcome, error) { ran = true; return dedup.Committed, nil })
	if !errors.Is(err, errOverloaded) {
		t.Fatalf("guardErr under overload = %v, want errOverloaded", err)
	}
	if ran {
		t.Fatal("handler must not run when the cache is overloaded")
	}
}

func TestGuardCard_CommitThenDoneReplaysCachedResponse(t *testing.T) {
	b := newTestBot(t)
	resp := &callback.CardActionTriggerResponse{}

	got, err := b.guardCard("card-1", func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		return resp, dedup.Committed, nil
	})
	if err != nil {
		t.Fatalf("first guardCard err = %v", err)
	}
	if got != resp {
		t.Fatalf("first guardCard response = %p, want %p", got, resp)
	}

	// Second call hits Done and replays the cached response without running h.
	got2, err := b.guardCard("card-1", func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		t.Error("card handler must not run for a Done entry")
		return nil, dedup.Committed, nil
	})
	if err != nil {
		t.Fatalf("Done-replay guardCard err = %v", err)
	}
	if got2 != resp {
		t.Fatalf("Done-replay response = %p, want cached %p", got2, resp)
	}
}

func TestGuardCard_PanicYieldsNilResponseAndRetryable(t *testing.T) {
	b := newTestBot(t)

	got, err := b.guardCard("card-2", func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		panic("boom")
	})
	if got != nil {
		t.Fatalf("panic guardCard response = %v, want nil", got)
	}
	if !errors.Is(err, errRetryable) {
		t.Fatalf("panic guardCard err = %v, want errRetryable", err)
	}
}

func TestWrapEvent_ClosedAdmissionReturnsShuttingDownWithoutRunningHandler(t *testing.T) {
	b := newTestBot(t)
	ran := false
	wrapped := wrapEvent(b, func(_ context.Context, _ *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		ran = true
		return dedup.Committed, nil
	})

	b.CloseEventAdmission()

	err := wrapped(context.Background(), &larkim.P2MessageReceiveV1{})
	if !errors.Is(err, errShuttingDown) {
		t.Fatalf("wrapped event after close = %v, want errShuttingDown", err)
	}
	if ran {
		t.Fatal("handler must not run after event admission is closed")
	}
}

func TestWrapEvent_DispatchesThroughGuardAndDrains(t *testing.T) {
	b := newTestBot(t)
	calls := 0
	wrapped := wrapEvent(b, func(_ context.Context, _ *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		calls++
		return dedup.Committed, nil
	})

	ev := &larkim.P2MessageReceiveV1{
		EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: "evt-1"}},
	}

	if err := wrapped(context.Background(), ev); err != nil {
		t.Fatalf("wrapped event = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}

	// Same event_id again is deduplicated (Done) and must not run the handler.
	if err := wrapped(context.Background(), ev); err != nil {
		t.Fatalf("duplicate wrapped event = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d after duplicate, want 1", calls)
	}

	// Every admitted event left, so the counter is back to zero.
	runWithTimeout(t, time.Second, b.WaitEventsZero)
}

func TestWrapCardEvent_ClosedAdmissionReturnsShuttingDown(t *testing.T) {
	b := newTestBot(t)
	ran := false
	wrapped := b.wrapCardEvent(func(_ context.Context, _ *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		ran = true
		return nil, dedup.Committed, nil
	})

	b.CloseEventAdmission()

	got, err := wrapped(context.Background(), &callback.CardActionTriggerEvent{})
	if got != nil {
		t.Fatalf("card response after close = %v, want nil", got)
	}
	if !errors.Is(err, errShuttingDown) {
		t.Fatalf("wrapped card after close = %v, want errShuttingDown", err)
	}
	if ran {
		t.Fatal("card handler must not run after event admission is closed")
	}
}

func TestEventID_ReadsHeaderAcrossEventTypesAndHandlesNil(t *testing.T) {
	msg := &larkim.P2MessageReceiveV1{
		EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: "m-1"}},
	}
	if got := eventID(msg); got != "m-1" {
		t.Errorf("eventID(message) = %q, want m-1", got)
	}

	card := &callback.CardActionTriggerEvent{
		EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: "c-1"}},
	}
	if got := eventID(card); got != "c-1" {
		t.Errorf("eventID(card) = %q, want c-1", got)
	}

	// A missing base / header must yield an empty id (non-dedupable), not panic.
	if got := eventID(&larkim.P2MessageReceiveV1{}); got != "" {
		t.Errorf("eventID(no base) = %q, want empty", got)
	}
	if got := eventID("not an event"); got != "" {
		t.Errorf("eventID(unknown) = %q, want empty", got)
	}
}
