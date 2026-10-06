package lark

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/dedup"
)

// This file is the exhaustive Lark event-lifecycle / readiness / startup / drain
// suite that bot_test.go defers to. It builds on the same in-package seams
// bot_test.go uses (evLC, the readiness state machine, wrapEvent/wrapCardEvent,
// signalReady/failStartup/onWSError) and the newTestBot / newTestBotPair /
// newCommandBot / runWithTimeout helpers, driving every scenario
// deterministically with channels and barriers rather than a live WebSocket
// (newBot builds the WS client but never dials until Start).
//
// Requirement coverage: 2.2 (dependency-first injection), 2.3 (readiness state
// machine, OnReconnected), 2.7 (WS error classification), 2.8 (dedicated timer /
// long-lived wsCtx), 2.9 (single event-lifecycle owner), 2.10 (closed-admission
// retryable, not a success no-op), 2.13 (StopReceiving contract + drain before
// DB), 2.14 (CAS barrier, atomic startup rollback), 9.9 / 9.10 / 13.9 (the
// per-App dimension of all of the above).
//
// The header-only event builders (lcMsg / lcMenu / lcCard) live in bot_test.go
// next to the rest of the fixtures.

// ---------------------------------------------------------------------------
// Single owner of the event lifecycle (requirement 2.9)
// ---------------------------------------------------------------------------

// TestWrapEvent_AdmittedEventRunsToCompletionDespiteMidFlightClose proves the
// single-owner contract: once the outermost wrapper's enter() succeeds, closing
// admission mid-flight refuses only NEW frames — the already-admitted event runs
// to a definite result. It also proves the guard/dedup layer does NOT enter the
// lifecycle a second time: exactly one leave() brings the counter to zero, so
// WaitEventsZero returns after the single handler finishes (a double count would
// hang it).
func TestWrapEvent_AdmittedEventRunsToCompletionDespiteMidFlightClose(t *testing.T) {
	b := newTestBot(t)

	started := make(chan struct{})
	release := make(chan struct{})
	wrapped := wrapEvent(b, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		close(started)
		<-release
		return dedup.Committed, nil
	})

	res := make(chan error, 1)
	go func() { res <- wrapped(context.Background(), lcMsg("live-1")) }()
	<-started // the event is admitted: the event WG is now 1

	// Close admission WHILE the event is in flight. This must refuse only future
	// frames; the in-flight event is untouched (requirement 2.9).
	b.CloseEventAdmission()

	// WaitEventsZero must block while the single admitted event is outstanding.
	waitDone := make(chan struct{})
	go func() { b.WaitEventsZero(); close(waitDone) }()
	select {
	case <-waitDone:
		t.Fatal("WaitEventsZero returned while an event was still in flight")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	// The admitted event completes to a definite result — never silently dropped.
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("admitted event result = %v, want nil (definite result)", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("admitted event did not run to completion after admission closed")
	}

	// Exactly ONE leave() brings the counter to zero. If the guard had entered
	// the lifecycle a second time (double count), WaitEventsZero would never
	// return and this would time out.
	runWithTimeout(t, time.Second, func() { <-waitDone })
}

// ---------------------------------------------------------------------------
// Closed admission => retryable error, never a success no-op (req 2.10)
// ---------------------------------------------------------------------------

// TestClosedAdmission_AllHandlerTypesReturnRetryableNotNoop asserts the exact
// contract for all three subscribed handler shapes: after event admission is
// closed, a new frame's handler returns errShuttingDown (message / menu) or
// (nil, errShuttingDown) (card) — never nil / (nil, nil), which the platform
// would treat as a successful delivery and not retry. In every case the
// underlying handler must not run. The Startup_Gate is open throughout, so the
// refusal can only be the shutdown-phase one (requirements 9.16, 14.5).
func TestClosedAdmission_AllHandlerTypesReturnRetryableNotNoop(t *testing.T) {
	t.Run("message", func(t *testing.T) {
		b := newTestBot(t)
		ran := false
		wrapped := wrapEvent(b, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
			ran = true
			return dedup.Committed, nil
		})
		b.CloseEventAdmission()

		err := wrapped(context.Background(), lcMsg("m"))
		if err == nil {
			t.Fatal("message handler returned nil after close (success no-op); want a retryable error")
		}
		if !errors.Is(err, errShuttingDown) {
			t.Fatalf("message err = %v, want errShuttingDown", err)
		}
		if ran {
			t.Fatal("message handler ran after admission closed")
		}
	})

	t.Run("menu", func(t *testing.T) {
		b := newTestBot(t)
		ran := false
		wrapped := wrapEvent(b, func(context.Context, *larkapplication.P2BotMenuV6) (dedup.Outcome, error) {
			ran = true
			return dedup.Committed, nil
		})
		b.CloseEventAdmission()

		err := wrapped(context.Background(), lcMenu("k"))
		if err == nil {
			t.Fatal("menu handler returned nil after close (success no-op); want a retryable error")
		}
		if !errors.Is(err, errShuttingDown) {
			t.Fatalf("menu err = %v, want errShuttingDown", err)
		}
		if ran {
			t.Fatal("menu handler ran after admission closed")
		}
	})

	t.Run("card", func(t *testing.T) {
		b := newTestBot(t)
		ran := false
		wrapped := b.wrapCardEvent(func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
			ran = true
			return &callback.CardActionTriggerResponse{}, dedup.Committed, nil
		})
		b.CloseEventAdmission()

		resp, err := wrapped(context.Background(), lcCard("c"))
		if resp != nil {
			t.Fatalf("card response after close = %v, want nil (never a success no-op)", resp)
		}
		if !errors.Is(err, errShuttingDown) {
			t.Fatalf("card err = %v, want errShuttingDown", err)
		}
		if ran {
			t.Fatal("card handler ran after admission closed")
		}
	})
}

// ---------------------------------------------------------------------------
// Drain ordering: DB closed only after the event WG hits zero (req 2.13)
// ---------------------------------------------------------------------------

// TestGracefulDrain_DBClosedAfterEventWGZero asserts the invariant every
// shutdown trigger relies on. All three triggers in main.run()'s select — an OS
// signal (SIGINT/SIGTERM), a fatal Lark WebSocket error (Manager.Errors()), and
// a fatal SMTP error (smtp.Errors()) — funnel into the SAME gracefulShutdown
// ordering: StopReceivingAll -> WaitEventsZeroAll -> Close -> ... -> db.Close().
// With a controllable blocking handler in flight, the event WG stays non-zero, so
// the DB close (modeled by a sentinel) cannot happen until the handler completes.
// The trigger only decides the process exit code, not the teardown ordering, so
// the same invariant is asserted for each.
func TestGracefulDrain_DBClosedAfterEventWGZero(t *testing.T) {
	for _, trigger := range []string{"os-signal", "lark-ws-fatal", "smtp-fatal"} {
		t.Run(trigger, func(t *testing.T) {
			b := newTestBot(t)

			started := make(chan struct{})
			release := make(chan struct{})
			wrapped := wrapEvent(b, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
				close(started)
				<-release
				return dedup.Committed, nil
			})

			evtDone := make(chan error, 1)
			go func() { evtDone <- wrapped(context.Background(), lcMsg("drain-"+trigger)) }()
			<-started // event admitted: event WG == 1

			var dbClosed atomic.Bool
			shutdownDone := make(chan struct{})
			go func() {
				// main.gracefulShutdown step ① (stop the Bot layer) ... then ④.
				b.StopReceiving()
				b.WaitEventsZero()
				b.Close()
				dbClosed.Store(true) // stand-in for database.Close()
				close(shutdownDone)
			}()

			// While the event is in flight the DB must NOT be closed.
			time.Sleep(50 * time.Millisecond)
			if dbClosed.Load() {
				t.Fatal("DB closed before the in-flight event drained")
			}

			close(release)

			if err := <-evtDone; err != nil {
				t.Fatalf("in-flight event result = %v, want nil (definite result)", err)
			}
			select {
			case <-shutdownDone:
			case <-time.After(2 * time.Second):
				t.Fatal("shutdown did not complete after the event drained")
			}
			if !dbClosed.Load() {
				t.Fatal("DB not closed after the event WG reached zero")
			}
		})
	}
}

// TestGracefulDrain_EveryAppStopsBeforeAnyCounterIsAwaited is the multi-App
// dimension of the shutdown ordering (requirement 9.9): the Manager closes
// admission on EVERY App first and only then waits for the counters, so one
// App's slow in-flight handler cannot delay another App's stop — and the DB
// close still waits for both.
func TestGracefulDrain_EveryAppStopsBeforeAnyCounterIsAwaited(t *testing.T) {
	a, b := newTestBotPair(t)

	// One long-running event in flight on app-a only.
	started := make(chan struct{})
	release := make(chan struct{})
	wrapA := wrapEvent(a, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		close(started)
		<-release
		return dedup.Committed, nil
	})
	evtDone := make(chan error, 1)
	go func() { evtDone <- wrapA(context.Background(), lcMsg("a-slow")) }()
	<-started

	// Step ①: stop receiving on every App. This must not block on app-a's
	// in-flight handler, so app-b's stop is observable immediately.
	runWithTimeout(t, time.Second, func() {
		a.StopReceiving()
		b.StopReceiving()
	})
	if b.evLC.enter() {
		t.Fatal("app-b admission is still open after StopReceivingAll")
	}

	// Step ②: only now are the counters awaited, and app-a's is still non-zero.
	var drained atomic.Bool
	done := make(chan struct{})
	go func() {
		a.WaitEventsZero()
		b.WaitEventsZero()
		drained.Store(true)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	if drained.Load() {
		t.Fatal("WaitEventsZeroAll returned while app-a still had an event in flight")
	}

	close(release)
	if err := <-evtDone; err != nil {
		t.Fatalf("app-a in-flight event = %v, want nil (definite result)", err)
	}
	runWithTimeout(t, 2*time.Second, func() { <-done })
	if !drained.Load() {
		t.Fatal("WaitEventsZeroAll did not return after every App drained")
	}
}

// ---------------------------------------------------------------------------
// Readiness state machine: bidirectional CAS barrier (req 2.3, 2.14, 9.10)
// ---------------------------------------------------------------------------

// TestReadinessBarrier_ReadyWinsKeepsAdmissionOpen is direction (a): when
// signalReady wins the starting->ready CAS first, a racing failStartup (here the
// timeout cause) must LOSE — it returns nil, does not clobber ready, and leaves
// event admission OPEN so events keep dispatching. readyCh being closed is what
// makes Start return success.
func TestReadinessBarrier_ReadyWinsKeepsAdmissionOpen(t *testing.T) {
	b := newTestBot(t)

	b.signalReady() // OnReady / OnReconnected wins first
	if readyState(b.state.Load()) != stReady {
		t.Fatalf("state after signalReady = %d, want stReady", b.state.Load())
	}

	if err := b.failStartup(ErrWSNotReady); err != nil {
		t.Fatalf("failStartup after ready = %v, want nil (must not clobber ready)", err)
	}
	if readyState(b.state.Load()) != stReady {
		t.Fatalf("state = %d, want stReady (ready must win)", b.state.Load())
	}

	// The ready path must NOT close event admission.
	if !b.evLC.enter() {
		t.Fatal("event admission must remain open when ready wins")
	}
	b.evLC.leave()

	select {
	case <-b.readyCh:
	default:
		t.Fatal("readyCh must be closed when ready wins (Start returns nil)")
	}
}

// TestReadinessBarrier_FailWinsClosesAdmissionLateReconnectNotDispatched is
// direction (b): when failStartup wins the starting->failed CAS first (here the
// startup-timeout cause), it returns the cause naming this App, closes event
// admission before returning, and drains the event WG to zero — so a subsequent
// DB close is safe. A late OnReconnected (signalReady) is then a no-op, and —
// crucially — events are NOT dispatched after the failed startup: a new frame
// gets a retryable error and the handler never runs (the "timeout 后重连成功 →
// 不分发事件" case).
func TestReadinessBarrier_FailWinsClosesAdmissionLateReconnectNotDispatched(t *testing.T) {
	b := newTestBot(t)

	err := b.failStartup(ErrWSNotReady)
	if !errors.Is(err, ErrWSNotReady) {
		t.Fatalf("failStartup = %v, want ErrWSNotReady", err)
	}
	if readyState(b.state.Load()) != stFailed {
		t.Fatalf("state = %d, want stFailed", b.state.Load())
	}

	// Start returns only after event admission is closed (requirement 2.14).
	if b.evLC.enter() {
		t.Fatal("event admission must be closed once failStartup wins")
	}
	// The event WG is already zero, so the failed-path drain returns promptly and
	// a DB close afterwards is safe.
	runWithTimeout(t, time.Second, b.WaitEventsZero)
	select {
	case <-b.readyCh:
		t.Fatal("readyCh must not be closed on the failed path")
	default:
	}

	// A late OnReconnected after the timeout is a no-op (requirements 2.3/2.14).
	b.signalReady()
	if readyState(b.state.Load()) != stFailed {
		t.Fatalf("late reconnect changed state to %d, want stFailed", b.state.Load())
	}
	select {
	case <-b.readyCh:
		t.Fatal("late reconnect must not close readyCh after failed startup")
	default:
	}

	// Reconnect success after the timeout must NOT resume dispatch: a new frame
	// gets a retryable error and the handler never runs.
	ran := false
	wrapped := wrapEvent(b, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		ran = true
		return dedup.Committed, nil
	})
	if err := wrapped(context.Background(), lcMsg("post-fail")); !errors.Is(err, errShuttingDown) {
		t.Fatalf("event after failed startup = %v, want errShuttingDown", err)
	}
	if ran {
		t.Fatal("handler ran after failed startup + late reconnect (events must not dispatch)")
	}
}

// TestReadinessBarrier_ConcurrentCAS races signalReady against failStartup on
// fresh bots under the race detector. Exactly one side must win, and the outcome
// must be internally consistent: if ready wins, failStartup returns nil, readyCh
// is closed, and admission stays open; if fail wins, failStartup returns the
// cause, readyCh stays open, and admission is closed. The state must never be
// left as starting.
//
// Every iteration builds a fresh Bot but reuses ONE process-shared dedup cache
// and pending store — the state machine touches neither, and reusing them keeps
// the loop from starting (and having to stop) 400 janitor goroutines.
func TestReadinessBarrier_ConcurrentCAS(t *testing.T) {
	const iters = 400
	gate, shared := openGate(), newSharedDeps(t)
	app := testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu)
	cause := errors.New("startup timeout")

	for i := 0; i < iters; i++ {
		b := newBotWith(t, app, gate, shared)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var failRet error
		wg.Add(2)
		go func() { defer wg.Done(); <-start; b.signalReady() }()
		go func() { defer wg.Done(); <-start; failRet = b.failStartup(cause) }()
		close(start)
		wg.Wait() // happens-before: failRet is safe to read now

		switch st := readyState(b.state.Load()); st {
		case stReady:
			if failRet != nil {
				t.Fatalf("iter %d: ready won but failStartup returned %v, want nil", i, failRet)
			}
			select {
			case <-b.readyCh:
			default:
				t.Fatalf("iter %d: ready won but readyCh is not closed", i)
			}
			if !b.evLC.enter() {
				t.Fatalf("iter %d: ready won but event admission was closed", i)
			}
			b.evLC.leave()
		case stFailed:
			if !errors.Is(failRet, cause) {
				t.Fatalf("iter %d: fail won but failStartup returned %v, want the cause", i, failRet)
			}
			select {
			case <-b.readyCh:
				t.Fatalf("iter %d: fail won but readyCh was closed", i)
			default:
			}
			if b.evLC.enter() {
				t.Fatalf("iter %d: fail won but event admission is still open", i)
			}
		default:
			t.Fatalf("iter %d: final state = %d, want ready or failed", i, st)
		}
	}
}

// TestReadinessBarrier_ConcurrentCASAcrossApps races the two directions on TWO
// Apps at once, on Bots that share the process-level gate and stores. Whatever
// each App's winner is, one App's resolution must never leave the other App in
// an inconsistent state — the state machine and the admission gate are per App
// (requirement 9.10).
func TestReadinessBarrier_ConcurrentCASAcrossApps(t *testing.T) {
	const iters = 200
	gate, shared := openGate(), newSharedDeps(t)
	appA := testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu)
	appB := testApp(testAppBID, testLarkAppIDB, config.PlatformLark)
	cause := errors.New("startup timeout")

	for i := 0; i < iters; i++ {
		a := newBotWith(t, appA, gate, shared)
		b := newBotWith(t, appB, gate, shared)

		var wg sync.WaitGroup
		start := make(chan struct{})
		var aFail, bFail error
		wg.Add(4)
		go func() { defer wg.Done(); <-start; a.signalReady() }()
		go func() { defer wg.Done(); <-start; aFail = a.failStartup(cause) }()
		go func() { defer wg.Done(); <-start; b.signalReady() }()
		go func() { defer wg.Done(); <-start; bFail = b.failStartup(cause) }()
		close(start)
		wg.Wait()

		for _, c := range []struct {
			bot     *Bot
			failRet error
		}{{a, aFail}, {b, bFail}} {
			switch st := readyState(c.bot.state.Load()); st {
			case stReady:
				if c.failRet != nil {
					t.Fatalf("iter %d app %s: ready won but failStartup returned %v", i, c.bot.AppID(), c.failRet)
				}
				if !c.bot.evLC.enter() {
					t.Fatalf("iter %d app %s: ready won but admission was closed", i, c.bot.AppID())
				}
				c.bot.evLC.leave()
			case stFailed:
				if !errors.Is(c.failRet, cause) {
					t.Fatalf("iter %d app %s: fail won but failStartup returned %v", i, c.bot.AppID(), c.failRet)
				}
				if c.bot.evLC.enter() {
					t.Fatalf("iter %d app %s: fail won but admission is still open", i, c.bot.AppID())
				}
			default:
				t.Fatalf("iter %d app %s: final state = %d, want ready or failed", i, c.bot.AppID(), st)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Dependency-injection window (requirement 2.2, 9.5)
// ---------------------------------------------------------------------------

// TestDependencyInjectionWindow_ImmediateEventSeesReadyIO models the Manager's
// dependency-first injection: the Bot is fully wired (io + a Sender registered
// in the App_Registry for its App_ID) BEFORE readiness fires, exactly as the
// Manager registers every App's runtime before the first WebSocket opens
// (requirement 9.5). When OnReady fires and an event arrives in the same
// instant, the handler must observe a fully-initialized IO — never nil /
// half-initialized — and perform its side effect against ITS OWN App's data
// without a nil dereference.
func TestDependencyInjectionWindow_ImmediateEventSeesReadyIO(t *testing.T) {
	b, rec := newCommandBot(t) // io + registered per-App Sender already injected
	if b.io == nil {
		t.Fatal("io must be injected before Start (dependency-first)")
	}

	// OnReady fires...
	b.signalReady()
	if readyState(b.state.Load()) != stReady {
		t.Fatalf("state = %d, want stReady", b.state.Load())
	}

	// ...and an event arrives immediately, dispatched through the real wrapper +
	// guard + handler, just as the SDK would.
	wrapped := wrapEvent(b, b.onMessage)
	if err := wrapped(context.Background(), p2pMessage("ou_user", "/bind example.com")); err != nil {
		t.Fatalf("immediate event on ready = %v, want nil", err)
	}

	// The handler observed a working IO: the domain bind side effect landed under
	// THIS App's App_ID and a reply was sent (no nil-IO panic).
	domains, err := b.io.GetUserDomains(context.Background(), b.AppID(), "ou_user")
	if err != nil || len(domains) != 1 || domains[0] != "example.com" {
		t.Fatalf("immediate event side effect for app %s: domains=%v err=%v", b.AppID(), domains, err)
	}
	if rec.count() == 0 {
		t.Fatal("immediate event produced no reply")
	}

	runWithTimeout(t, time.Second, b.WaitEventsZero)
}

// ---------------------------------------------------------------------------
// WS error classification and reconnection timing (req 2.3, 2.7, 2.8, 9.8)
// ---------------------------------------------------------------------------

// TestOrdinaryErrorThenReconnectBeforeTimeoutBecomesReady covers "first ordinary
// (non-fatal) error, then OnReconnected before the startup timeout -> Start
// succeeds". An ordinary WS error is only logged: it must not change state, must
// not be queued to initErr (which would trip Start's failStartup branch) or to
// Errors() (the running-phase fatal channel), and must not close readyCh. A
// following OnReconnected then signals readiness, so Start returns nil.
func TestOrdinaryErrorThenReconnectBeforeTimeoutBecomesReady(t *testing.T) {
	b := newTestBot(t)

	b.onWSError(errors.New("dial tcp: connection refused"))
	if readyState(b.state.Load()) != stStarting {
		t.Fatalf("ordinary error changed state to %d, want stStarting", b.state.Load())
	}
	if len(b.initErr) != 0 {
		t.Fatalf("ordinary error queued to initErr (len=%d); it must be logged only", len(b.initErr))
	}
	if len(b.errCh) != 0 {
		t.Fatalf("ordinary error queued to Errors() (len=%d); it must be logged only", len(b.errCh))
	}
	select {
	case <-b.readyCh:
		t.Fatal("ordinary error must not close readyCh")
	default:
	}

	// OnReconnected before the timeout -> ready (Start would return nil).
	b.signalReady()
	if readyState(b.state.Load()) != stReady {
		t.Fatalf("state after reconnect = %d, want stReady", b.state.Load())
	}
	select {
	case <-b.readyCh:
	default:
		t.Fatal("readyCh must be closed after OnReconnected")
	}
}

// TestFatalClientErrorQueuedToInitErrAndErrors verifies WS error classification
// (requirement 2.7): a *larkws.ClientError is fatal, so it is delivered to a
// waiting Start via initErr (which drives failStartup) AND cached for the
// running phase on Errors() (pushFatal). errors.As on the concrete pointer type
// is the classification rule.
func TestFatalClientErrorQueuedToInitErrAndErrors(t *testing.T) {
	b := newTestBot(t)
	fatal := larkws.NewClientError(1, "invalid app credentials")

	b.onWSError(fatal)

	select {
	case got := <-b.initErr:
		if !errors.Is(got, fatal) {
			t.Fatalf("initErr = %v, want the fatal ClientError", got)
		}
	default:
		t.Fatal("fatal *ClientError was not queued to initErr")
	}
	select {
	case got := <-b.Errors():
		if !errors.Is(got, fatal) {
			t.Fatalf("Errors() = %v, want the fatal ClientError", got)
		}
	default:
		t.Fatal("fatal *ClientError was not queued to Errors()")
	}
}

// TestFatalClientErrorIsPerApp locks the App dimension of requirement 9.8: a
// fatal error on one App's WebSocket lands on THAT App's channel only. Stamping
// it with the App_ID and collapsing several Apps' failures into one process-wide
// exit is the Manager's job, so a Bot must not leak the error sideways.
func TestFatalClientErrorIsPerApp(t *testing.T) {
	a, b := newTestBotPair(t)

	a.onWSError(larkws.NewClientError(1, "invalid app credentials"))

	if len(b.errCh) != 0 {
		t.Fatalf("app-b Errors() received app-a's fatal error (len=%d)", len(b.errCh))
	}
	if len(b.initErr) != 0 {
		t.Fatalf("app-b initErr received app-a's fatal error (len=%d)", len(b.initErr))
	}
	select {
	case got := <-a.Errors():
		if got == nil {
			t.Fatal("app-a Errors() delivered a nil error")
		}
	default:
		t.Fatal("app-a did not receive its own fatal error")
	}
}
