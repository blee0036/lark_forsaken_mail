package lark

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
)

// This file is task 18.7: the exhaustive Lark event-lifecycle / readiness /
// startup / drain suite that bot_test.go deferred to ("The exhaustive
// readiness-CAS barrier and drain-ordering suite lives in task 18.7"). It builds
// on the same in-package seams bot_test.go uses (evLC, the readiness state
// machine, wrapEvent/wrapCardEvent, signalReady/failStartup/onWSError) and the
// newTestBot / newCommandBot / runWithTimeout helpers, driving every scenario
// deterministically with channels and barriers rather than a live WebSocket
// (New builds the WS client but never dials until Start).
//
// Requirement coverage: 2.2 (dependency-first injection), 2.3 (readiness state
// machine, OnReconnected), 2.7 (WS error classification), 2.8 (dedicated timer /
// long-lived wsCtx), 2.9 (single event-lifecycle owner), 2.10 (closed-admission
// retryable, not a success no-op), 2.13 (StopReceiving contract + drain before
// DB), 2.14 (CAS barrier, atomic startup rollback), 15.5 (the high-risk
// boundaries enumerated for this task).

// ---------------------------------------------------------------------------
// Minimal event builders (header-only): the lifecycle/guard machinery only
// needs a (possibly empty) event_id, so these carry just EventV2Base. The
// content-bearing builders (p2pMessage, botMenu, cardAction) live in
// dispatch_test.go and are reused where a handler actually inspects the event.
// ---------------------------------------------------------------------------

func lcMsg(id string) *larkim.P2MessageReceiveV1 {
	return &larkim.P2MessageReceiveV1{
		EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: id}},
	}
}

func lcMenu(id string) *larkapplication.P2BotMenuV6 {
	return &larkapplication.P2BotMenuV6{
		EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: id}},
	}
}

func lcCard(id string) *callback.CardActionTriggerEvent {
	return &callback.CardActionTriggerEvent{
		EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: id}},
	}
}

// ---------------------------------------------------------------------------
// Single owner of the event lifecycle (requirements 2.9, 15.5)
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
// Closed admission => retryable error, never a success no-op (req 2.10, 15.5)
// ---------------------------------------------------------------------------

// TestClosedAdmission_AllHandlerTypesReturnRetryableNotNoop asserts the exact
// contract for all three subscribed handler shapes: after event admission is
// closed, a new frame's handler returns errShuttingDown (message / menu) or
// (nil, errShuttingDown) (card) — never nil / (nil, nil), which the platform
// would treat as a successful delivery and not retry. In every case the
// underlying handler must not run.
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
// Drain ordering: DB closed only after the event WG hits zero (req 2.13, 15.5)
// ---------------------------------------------------------------------------

// TestGracefulDrain_DBClosedAfterEventWGZero asserts the invariant every
// shutdown trigger relies on. All three triggers in main.run()'s select — an OS
// signal (SIGINT/SIGTERM), a fatal Lark WebSocket error (bot.Errors()), and a
// fatal SMTP error (smtp.Errors()) — funnel into the SAME gracefulShutdown
// ordering: bot.StopReceiving() -> bot.WaitEventsZero() -> bot.Close() -> ... ->
// db.Close(). With a controllable blocking handler in flight, the event WG stays
// non-zero, so the DB close (modeled by a sentinel) cannot happen until the
// handler completes. The trigger only decides the process exit code, not the
// teardown ordering, so the same invariant is asserted for each.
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
				// main.gracefulShutdown step ① (stopBot) ... then eventually ④.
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

// ---------------------------------------------------------------------------
// Readiness state machine: bidirectional CAS barrier (req 2.3, 2.14, 15.5)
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
// startup-timeout cause), it returns the cause, closes event admission before
// returning, and drains the event WG to zero — so a subsequent DB close is safe.
// A late OnReconnected (signalReady) is then a no-op, and — crucially — events
// are NOT dispatched after the failed startup: a new frame gets a retryable
// error and the handler never runs (the "timeout 后重连成功 → 不分发事件" case).
func TestReadinessBarrier_FailWinsClosesAdmissionLateReconnectNotDispatched(t *testing.T) {
	b := newTestBot(t)

	if err := b.failStartup(ErrWSNotReady); !errors.Is(err, ErrWSNotReady) {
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
func TestReadinessBarrier_ConcurrentCAS(t *testing.T) {
	const iters = 400
	cfg := &config.Config{Platform: config.PlatformFeishu, AppID: "a", AppSecret: "b"}
	cause := errors.New("startup timeout")

	for i := 0; i < iters; i++ {
		b := New(context.Background(), cfg, appio.New(cfg, nil))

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

		b.dedupCache.Close() // stop the janitor (idempotent if failStartup already did)
	}
}

// ---------------------------------------------------------------------------
// Dependency-injection window (requirements 2.2, 15.5)
// ---------------------------------------------------------------------------

// TestDependencyInjectionWindow_ImmediateEventSeesReadyIO models main's
// dependency-first injection: the bot is fully wired (io + Sender) BEFORE
// readiness fires, exactly as main injects the Sender before bot.Start. When
// OnReady fires and an event arrives in the same instant, the handler must
// observe a fully-initialized IO — never nil / half-initialized — and perform
// its side effect without a nil dereference.
func TestDependencyInjectionWindow_ImmediateEventSeesReadyIO(t *testing.T) {
	b, rec := newCommandBot(t) // io + recording Sender already injected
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

	// The handler observed a working IO: the domain bind side effect landed and a
	// reply was sent (no nil-IO panic).
	domains, err := b.io.GetUserDomains(context.Background(), "ou_user")
	if err != nil || len(domains) != 1 || domains[0] != "example.com" {
		t.Fatalf("immediate event side effect: domains=%v err=%v", domains, err)
	}
	if rec.count() == 0 {
		t.Fatal("immediate event produced no reply")
	}

	runWithTimeout(t, time.Second, b.WaitEventsZero)
}

// ---------------------------------------------------------------------------
// WS error classification and reconnection timing (req 2.3, 2.7, 2.8, 15.5)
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
