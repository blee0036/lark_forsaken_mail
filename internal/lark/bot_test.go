package lark

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/testutil"
)

// These tests exercise ONE App's readiness state machine, its two event gates
// (the process-level Startup_Gate then that App's own admission gate) and the
// dedup guards WITHOUT opening a real WebSocket connection. newBot only
// constructs the WS client — no dial happens until Start — so a Bot can be built
// and its state-machine / lifecycle / guard logic driven directly by calling
// signalReady, failStartup, StopReceiving, and the wrappers. The exhaustive
// readiness-CAS barrier and drain-ordering suite lives in bot_lifecycle_test.go.
//
// This file also owns the fixtures every other test file in the package builds
// on: the two synthetic Apps, the shared-collaborator set the Bot_Manager would
// inject, the Bot constructors, and the header-only event builders.

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// The two synthetic Apps. Two of them — with different App_IDs AND different
// Lark_App_IDs — is the minimum needed to assert the App dimension: that one
// App's gate, readiness state and dedup outcome are never another App's
// (requirements 9.1, 9.4, 9.10).
const (
	testAppAID     = "app-a"
	testAppBID     = "app-b"
	testLarkAppIDA = "cli_a"
	testLarkAppIDB = "cli_b"
)

// testApp returns the immutable App snapshot for one App. Every
// credential-bearing value is derived from larkAppID, so no two Apps built here
// can accidentally share a credential (requirement 9.1).
func testApp(id, larkAppID, platform string) config.App {
	return config.App{
		ID:                id,
		Name:              id,
		Platform:          platform,
		MailDomain:        id + ".mx.test",
		DefaultMailDomain: id + ".alloc.test",
		LarkAppID:         larkAppID,
		AppSecret:         config.NewCredential(larkAppID + "-secret"),
		VerificationToken: config.NewCredential(larkAppID + "-token"),
		AdminOpenID:       "ou_admin_" + id,
	}
}

// newTestCfg returns a minimal Global_Config. The lark layer reads only global
// fields from it (the default language); every per-App value travels in the App
// snapshot handed to newBot, which is what makes an App's identity a
// construction-time constant rather than a lookup.
func newTestCfg() *config.Config {
	return &config.Config{DefaultLang: config.LangEN}
}

// newSharedDeps builds the PROCESS-SHARED collaborators the Bot_Manager creates
// once and injects into every Bot. Sharing them between the Bots of a test is
// the point: both are keyed by App_ID internally (dedupKey / pendingKey), so a
// shared instance is exactly what lets a test prove one App can never read
// another's outcome. The cache's janitor goroutine is stopped on cleanup.
func newSharedDeps(t *testing.T) sharedDeps {
	t.Helper()
	d := dedup.New(dedupMaxEntries, dedupTTL)
	t.Cleanup(d.Close)
	return sharedDeps{
		Dedup:     d,
		PendingBc: newPendingBroadcastStore(maxPendingPerApp, pendingBroadcastTTL),
	}
}

// newBotWith constructs one Bot for app against the given gate and shared
// collaborators, failing the test on a construction error. It is the single
// place tests reach newBot, so the "no component instance is shared between two
// App_IDs" split stays in one place.
func newBotWith(t *testing.T, app config.App, gate *StartupGate, shared sharedDeps) *Bot {
	t.Helper()
	cfg := newTestCfg()
	b, err := newBot(context.Background(), cfg, app, appio.NewWithRegistry(cfg, nil, appio.NewAppRegistry()), gate, shared)
	if err != nil {
		t.Fatalf("newBot(%s): %v", app.ID, err)
	}
	return b
}

// openGate returns an already-OPEN Startup_Gate, the state the process is in for
// the whole running phase. Tests that assert the startup-phase refusal build a
// closed gate with NewStartupGate instead.
func openGate() *StartupGate {
	g := NewStartupGate()
	g.Open()
	return g
}

// newTestBot builds the Bot of App "app-a" with the Startup_Gate already open,
// which is the running-phase configuration nearly every test wants: with the
// gate open, a refusal can only come from that App's own admission gate.
func newTestBot(t *testing.T) *Bot {
	t.Helper()
	return newBotWith(t, testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu), openGate(), newSharedDeps(t))
}

// newTestBotPair builds the Bots of App "app-a" and App "app-b" the way the
// Bot_Manager would: ONE Startup_Gate, ONE dedup cache and ONE
// pending-broadcast store shared by both, everything else per App. It is the
// fixture for every App-dimension assertion.
func newTestBotPair(t *testing.T) (*Bot, *Bot) {
	t.Helper()
	gate, shared := openGate(), newSharedDeps(t)
	a := newBotWith(t, testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu), gate, shared)
	b := newBotWith(t, testApp(testAppBID, testLarkAppIDB, config.PlatformLark), gate, shared)
	return a, b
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

// ---------------------------------------------------------------------------
// Header-only event builders. The gate / lifecycle / guard machinery only reads
// the event header (event_id, the payload's Lark app id, the event type), so
// these carry just EventV2Base. The content-bearing builders (p2pMessage,
// botMenu, cardAction) live in dispatch_test.go and are used where a handler
// actually inspects the event body.
// ---------------------------------------------------------------------------

func lcMsg(id string) *larkim.P2MessageReceiveV1 { return lcMsgFrom(id, "") }

func lcMenu(id string) *larkapplication.P2BotMenuV6 {
	return &larkapplication.P2BotMenuV6{
		EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: id}},
	}
}

func lcCard(id string) *callback.CardActionTriggerEvent { return lcCardFrom(id, "") }

// lcMsgFrom builds a message event whose payload header carries larkAppID. An
// empty value models a header-less / identifier-less frame, which requirement
// 9.3 deliberately does NOT treat as a mismatch.
func lcMsgFrom(id, larkAppID string) *larkim.P2MessageReceiveV1 {
	return &larkim.P2MessageReceiveV1{
		EventV2Base: &larkevent.EventV2Base{
			Header: &larkevent.EventHeader{EventID: id, AppID: larkAppID},
		},
	}
}

// lcCardFrom is the card-callback counterpart of lcMsgFrom.
func lcCardFrom(id, larkAppID string) *callback.CardActionTriggerEvent {
	return &callback.CardActionTriggerEvent{
		EventV2Base: &larkevent.EventV2Base{
			Header: &larkevent.EventHeader{EventID: id, AppID: larkAppID},
		},
	}
}

// ---------------------------------------------------------------------------
// Construction (requirements 9.1, 9.12)
// ---------------------------------------------------------------------------

func TestNewBot_BuildsForBothPlatformsWithSenderAvailable(t *testing.T) {
	for _, platform := range []string{config.PlatformFeishu, config.PlatformLark} {
		app := testApp(testAppAID, testLarkAppIDA, platform)
		b := newBotWith(t, app, openGate(), newSharedDeps(t))

		// The Bot is bound to exactly one App, and its App_ID is fixed at
		// construction (requirement 2.9).
		if b.AppID() != app.ID {
			t.Fatalf("platform %q: AppID() = %q, want %q", platform, b.AppID(), app.ID)
		}
		if b.app.LarkAppID != app.LarkAppID {
			t.Fatalf("platform %q: LarkAppID = %q, want %q", platform, b.app.LarkAppID, app.LarkAppID)
		}
		// Sender must be available before Start (requirements 2.2, 9.5) so the
		// App_Registry can be completed before the first WebSocket opens.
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

// TestNewBot_PerAppComponentsAreNeverShared locks requirement 9.1: every
// credential-bearing component is built from ONE App's snapshot and is never
// reused for another App_ID. The two Bots deliberately come from newTestBotPair,
// i.e. they DO share the gate and the two App-keyed stores — so the assertion
// below is specifically about the per-App instances.
func TestNewBot_PerAppComponentsAreNeverShared(t *testing.T) {
	a, b := newTestBotPair(t)

	if a.apiClient == b.apiClient {
		t.Error("the two Apps share one HTTP API client; each App must have its own (req 9.1)")
	}
	if a.sender == b.sender {
		t.Error("the two Apps share one Sender; each App must have its own (req 9.1)")
	}
	if a.wsCli == b.wsCli {
		t.Error("the two Apps share one WebSocket client; each App must have its own (req 9.1)")
	}
	if a.evLC == b.evLC {
		t.Error("the two Apps share one event admission gate; admission is per App (req 13.9)")
	}
	// ...while the process-shared collaborators ARE the same instances, because
	// both are keyed by App_ID internally.
	if a.dedupCache != b.dedupCache {
		t.Error("the dedup cache must be process-shared (req 9.4)")
	}
	if a.pendingBc != b.pendingBc {
		t.Error("the pending-broadcast store must be process-shared (req 10.7)")
	}
	if a.gate != b.gate {
		t.Error("the Startup_Gate must be process-level, shared by every App (req 9.13)")
	}
}

// TestNewBot_MissingDepsFailsConstructionNamingTheApp locks requirement 9.12: an
// incomplete dependency set or a malformed App_ID is a CONSTRUCTION failure that
// names the offending App_ID, so the Manager can abort before any App's
// WebSocket opens.
func TestNewBot_MissingDepsFailsConstructionNamingTheApp(t *testing.T) {
	cfg := newTestCfg()
	core := appio.NewWithRegistry(cfg, nil, appio.NewAppRegistry())
	app := testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu)
	shared := newSharedDeps(t)

	cases := []struct {
		name  string
		app   config.App
		cfg   *config.Config
		core  *appio.IO
		gate  *StartupGate
		share sharedDeps
	}{
		{"invalid app id", testApp("App-A", testLarkAppIDA, config.PlatformFeishu), cfg, core, openGate(), shared},
		{"nil config", app, nil, core, openGate(), shared},
		{"nil io", app, cfg, nil, openGate(), shared},
		{"nil gate", app, cfg, core, nil, shared},
		{"no dedup cache", app, cfg, core, openGate(), sharedDeps{PendingBc: shared.PendingBc}},
		{"no pending store", app, cfg, core, openGate(), sharedDeps{Dedup: shared.Dedup}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := newBot(context.Background(), tc.cfg, tc.app, tc.core, tc.gate, tc.share)
			if err == nil {
				t.Fatal("newBot succeeded; want ErrMissingDeps")
			}
			if !errors.Is(err, ErrMissingDeps) {
				t.Fatalf("newBot err = %v, want ErrMissingDeps", err)
			}
			if b != nil {
				t.Fatal("newBot returned a Bot alongside an error")
			}
			// The App_ID must be nameable from the error alone (requirement 9.12).
			if !strings.Contains(err.Error(), tc.app.ID) {
				t.Fatalf("newBot err = %v, want it to name app %q", err, tc.app.ID)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Readiness state machine (requirements 2.3, 2.14, 9.10)
// ---------------------------------------------------------------------------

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
	// (requirement 2.14). The cached fatal, if any, is handled by the Manager via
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

	err := b.failStartup(cause)
	if !errors.Is(err, cause) {
		t.Fatalf("failStartup = %v, want cause %v", err, cause)
	}
	// The startup error names the failing App_ID (requirement 9.7).
	if !strings.Contains(err.Error(), b.AppID()) {
		t.Fatalf("failStartup err = %v, want it to name app %q", err, b.AppID())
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

// TestReadinessAndAdmissionArePerApp locks requirement 9.10: one App's readiness
// transition and admission close touch only that App's own state.
func TestReadinessAndAdmissionArePerApp(t *testing.T) {
	a, b := newTestBotPair(t)

	if err := a.failStartup(ErrWSNotReady); !errors.Is(err, ErrWSNotReady) {
		t.Fatalf("app-a failStartup = %v, want ErrWSNotReady", err)
	}

	if readyState(b.state.Load()) != stStarting {
		t.Fatalf("app-b state = %d after app-a failed, want stStarting", b.state.Load())
	}
	if !b.evLC.enter() {
		t.Fatal("app-b event admission was closed by app-a's startup failure")
	}
	b.evLC.leave()

	// And the reverse direction: app-b becoming ready leaves app-a failed.
	b.signalReady()
	if readyState(b.state.Load()) != stReady {
		t.Fatalf("app-b state = %d, want stReady", b.state.Load())
	}
	if readyState(a.state.Load()) != stFailed {
		t.Fatalf("app-a state = %d after app-b became ready, want stFailed", a.state.Load())
	}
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

// TestStopReceivingCalls_CountsEveryCallNotEveryEffect pins, on ONE Bot, the
// counter seam behind remediation requirements 2.2 / 2.33 (invariant RI9).
//
// The counter counts StopReceiving CALLS. That is what makes it a witness: the
// EFFECT of StopReceiving is idempotent, so a counter of effects would read 1
// for an App stopped by two responsible parties, and "every App exactly once"
// would then hold vacuously. What must NOT add to the count is an idempotent
// second invocation that does not stop again — failStartup losing its CAS (the
// App already failed, or already became ready), a late readiness signal — and
// reading the counter itself.
//
// Validates: Requirements 2.2, 2.33, 3.12
func TestStopReceivingCalls_CountsEveryCallNotEveryEffect(t *testing.T) {
	// stoppedState asserts the effect of a stop: admission closed and the
	// long-lived wsCtx cancelled (the teardown behind stopOnce ran).
	stoppedState := func(t *testing.T, b *Bot) {
		t.Helper()
		if b.evLC.enter() {
			b.evLC.leave()
			t.Error("event admission is open, want closed after a stop")
		}
		if b.wsCtx.Err() == nil {
			t.Error("wsCtx is still live, want it cancelled after a stop")
		}
	}

	t.Run("a fresh bot reads zero and reading does not count", func(t *testing.T) {
		b := newTestBot(t)
		for i := 0; i < 2; i++ {
			if got := b.StopReceivingCalls(); got != 0 {
				t.Fatalf("read %d: StopReceivingCalls() = %d on a never-stopped Bot, want 0", i+1, got)
			}
		}
		if b.startupFailed() {
			t.Fatal("startupFailed() = true on a Bot that is still starting")
		}
	})

	t.Run("the failure path stops once and its idempotent second call adds nothing", func(t *testing.T) {
		b := newTestBot(t)
		if err := b.failStartup(ErrWSNotReady); !errors.Is(err, ErrWSNotReady) {
			t.Fatalf("failStartup = %v, want ErrWSNotReady", err)
		}
		if got := b.StopReceivingCalls(); got != 1 {
			t.Fatalf("StopReceivingCalls() = %d after the failure path, want 1: failStartup stops its own App", got)
		}
		if !b.startupFailed() {
			t.Fatal("startupFailed() = false after failStartup won the CAS")
		}
		stoppedState(t, b)

		// The second failStartup loses the CAS (state is already failed): it
		// still reports the cause, and it must not stop the App a second time.
		if err := b.failStartup(ErrWSNotReady); !errors.Is(err, ErrWSNotReady) {
			t.Fatalf("second failStartup = %v, want ErrWSNotReady", err)
		}
		// A late OnReady / OnReconnected is a no-op on a failed Bot.
		b.signalReady()
		if got := b.StopReceivingCalls(); got != 1 {
			t.Fatalf("StopReceivingCalls() = %d after an idempotent second failStartup and a late"+
				" signalReady, want still 1", got)
		}
		if !b.startupFailed() {
			t.Fatal("startupFailed() = false after a late signalReady; a failed Bot never becomes ready")
		}
		stoppedState(t, b)
	})

	t.Run("a failure that loses to readiness does not stop at all", func(t *testing.T) {
		b := newTestBot(t)
		b.signalReady()
		if err := b.failStartup(ErrWSNotReady); err != nil {
			t.Fatalf("failStartup after ready = %v, want nil", err)
		}
		if got := b.StopReceivingCalls(); got != 0 {
			t.Fatalf("StopReceivingCalls() = %d, want 0: readiness won, so nothing was stopped", got)
		}
		if b.startupFailed() {
			t.Fatal("startupFailed() = true on a Bot whose readiness won the CAS")
		}
	})

	t.Run("a direct second StopReceiving is counted but changes nothing", func(t *testing.T) {
		b := newTestBot(t)
		b.StopReceiving()
		if got := b.StopReceivingCalls(); got != 1 {
			t.Fatalf("StopReceivingCalls() = %d after one call, want 1", got)
		}
		stoppedState(t, b)

		// The overlap requirement 2.2 forbids: a second responsible party calls
		// StopReceiving on an App that is already stopped. The effect is
		// idempotent; the count is what makes the overlap visible.
		b.StopReceiving()
		if got := b.StopReceivingCalls(); got != 2 {
			t.Fatalf("StopReceivingCalls() = %d after two calls, want 2: the counter must count calls,"+
				" or two responsible parties stopping one App would read as one", got)
		}
		stoppedState(t, b)
		if b.startupFailed() {
			t.Fatal("startupFailed() = true: stopping a Bot is not a startup failure")
		}
	})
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

// ---------------------------------------------------------------------------
// Dedup key namespacing (requirements 9.4, 16.8)
// ---------------------------------------------------------------------------

func TestDedupKey_NamespacedByAppID(t *testing.T) {
	if got, want := dedupKey(testAppAID, "evt-1"), testAppAID+"\x1f"+"evt-1"; got != want {
		t.Errorf("dedupKey = %q, want %q", got, want)
	}
	// Two Apps observing the same platform event_id must produce two keys.
	if dedupKey(testAppAID, "evt-1") == dedupKey(testAppBID, "evt-1") {
		t.Error("dedupKey collided across App_IDs; the key must be App-namespaced (req 9.4)")
	}
	// An empty event_id stays empty rather than becoming a real, colliding key:
	// dedup.Begin treats it as non-dedupable pass-through (requirement 16.8).
	if got := dedupKey(testAppAID, ""); got != "" {
		t.Errorf("dedupKey(app, \"\") = %q, want empty", got)
	}
}

// ---------------------------------------------------------------------------
// Dedup guard: three-state machine + Overloaded backpressure (requirement 16)
// ---------------------------------------------------------------------------

func TestGuardErr_AcquiredCommitThenDoneReplay(t *testing.T) {
	b := newTestBot(t)
	calls := 0
	h := func() (dedup.Outcome, error) { calls++; return dedup.Committed, nil }
	ev := lcMsg("evt-1")
	key := dedupKey(b.AppID(), "evt-1")

	if err := b.guardErr(key, ev, h); err != nil {
		t.Fatalf("first guardErr = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}

	// Second call for the same key hits Done and must not run the handler again.
	if err := b.guardErr(key, ev, h); err != nil {
		t.Fatalf("second guardErr = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d after Done replay, want 1", calls)
	}
}

// TestGuardErr_SameEventIDUnderTwoAppsRunsIndependently is the App dimension of
// the dedup guard (requirement 9.4): the two Bots share ONE cache, yet the same
// platform event_id delivered to both connections is processed twice, because
// the key is namespaced by App_ID. Neither App ever returns the other's cached
// outcome.
func TestGuardErr_SameEventIDUnderTwoAppsRunsIndependently(t *testing.T) {
	a, b := newTestBotPair(t)
	const eventID = "shared-evt"

	aCalls, bCalls := 0, 0
	if err := a.guardErr(dedupKey(a.AppID(), eventID), lcMsg(eventID), func() (dedup.Outcome, error) {
		aCalls++
		return dedup.Committed, nil
	}); err != nil {
		t.Fatalf("app-a guardErr = %v, want nil", err)
	}
	if err := b.guardErr(dedupKey(b.AppID(), eventID), lcMsg(eventID), func() (dedup.Outcome, error) {
		bCalls++
		return dedup.Committed, nil
	}); err != nil {
		t.Fatalf("app-b guardErr = %v, want nil", err)
	}

	if aCalls != 1 || bCalls != 1 {
		t.Fatalf("handler calls = (app-a %d, app-b %d), want (1, 1): the shared cache must not deduplicate across Apps", aCalls, bCalls)
	}

	// ...and each App still deduplicates its OWN replay.
	if err := a.guardErr(dedupKey(a.AppID(), eventID), lcMsg(eventID), func() (dedup.Outcome, error) {
		aCalls++
		return dedup.Committed, nil
	}); err != nil {
		t.Fatalf("app-a replay guardErr = %v, want nil", err)
	}
	if aCalls != 1 {
		t.Fatalf("app-a handler calls = %d after its own replay, want 1", aCalls)
	}
}

func TestGuardErr_AbortedReturnsErrorAndAllowsRetry(t *testing.T) {
	b := newTestBot(t)
	boom := errors.New("handler failed")
	key := dedupKey(b.AppID(), "evt-2")

	err := b.guardErr(key, lcMsg("evt-2"), func() (dedup.Outcome, error) { return dedup.Aborted, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("guardErr = %v, want %v", err, boom)
	}

	// An aborted entry is removed, so the same key can be re-Acquired and succeed.
	retried := 0
	if err := b.guardErr(key, lcMsg("evt-2"), func() (dedup.Outcome, error) {
		retried++
		return dedup.Committed, nil
	}); err != nil {
		t.Fatalf("retry guardErr = %v, want nil", err)
	}
	if retried != 1 {
		t.Fatalf("retry handler calls = %d, want 1", retried)
	}
}

func TestGuardErr_PanicYieldsRetryableAndAllowsRetry(t *testing.T) {
	b := newTestBot(t)
	key := dedupKey(b.AppID(), "evt-3")

	err := b.guardErr(key, lcMsg("evt-3"), func() (dedup.Outcome, error) { panic("kaboom") })
	if !errors.Is(err, errRetryable) {
		t.Fatalf("panic guardErr = %v, want errRetryable", err)
	}

	// After a panic-abort the key must be re-Acquirable and succeed.
	if err := b.guardErr(key, lcMsg("evt-3"), func() (dedup.Outcome, error) {
		return dedup.Committed, nil
	}); err != nil {
		t.Fatalf("retry after panic = %v, want nil", err)
	}

	// The recovery entry itself: one line, every element a parseable field
	// (requirement 2.10). Judged for a named App and an unnamed one, because the
	// line's prefix differs between the two (requirement 14.9 / 3.17).
	for _, app := range panicRecoveryApps() {
		t.Run("recovery entry is one key=value line for "+panicRecoveryAppLabel(app), func(t *testing.T) {
			b := newBotWith(t, app, openGate(), newSharedDeps(t))
			logs := testutil.CaptureLogs(t)
			key := dedupKey(b.AppID(), "evt-3-log")

			err := b.guardErr(key, lcMsg("evt-3-log"), func() (dedup.Outcome, error) {
				panic(panicRecoveryValue)
			})
			if !errors.Is(err, errRetryable) {
				t.Fatalf("panic guardErr = %v, want errRetryable", err)
			}
			assertPanicRecoveryEntry(t, logs, b, "recovered panic in event handler", key, "(*Bot).guardErr")
		})
	}
}

func TestGuardErr_InFlightMirrorsCommittedOutcome(t *testing.T) {
	b := newTestBot(t)
	key := dedupKey(b.AppID(), "dup")

	started := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = b.guardErr(key, lcMsg("dup"), func() (dedup.Outcome, error) {
			close(started)
			<-release
			return dedup.Committed, nil
		})
	}()
	<-started // the original now owns the key (InFlight)

	result := make(chan error, 1)
	go func() {
		result <- b.guardErr(key, lcMsg("dup"), func() (dedup.Outcome, error) {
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
	// Replace the shared cache with a size-1 cache and occupy it with an
	// in-flight entry so the next Begin has nothing evictable and returns
	// Overloaded (requirement 16.9).
	b.dedupCache = dedup.New(1, time.Minute)
	t.Cleanup(b.dedupCache.Close)

	if got := b.dedupCache.Begin("occupied"); got != dedup.Acquired {
		t.Fatalf("Begin(occupied) = %v, want Acquired", got)
	}

	ran := false
	err := b.guardErr(dedupKey(b.AppID(), "other"), lcMsg("other"), func() (dedup.Outcome, error) {
		ran = true
		return dedup.Committed, nil
	})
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
	key := dedupKey(b.AppID(), "card-1")

	got, err := b.guardCard(key, lcCard("card-1"), func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		return resp, dedup.Committed, nil
	})
	if err != nil {
		t.Fatalf("first guardCard err = %v", err)
	}
	if got != resp {
		t.Fatalf("first guardCard response = %p, want %p", got, resp)
	}

	// Second call hits Done and replays the cached response without running h.
	got2, err := b.guardCard(key, lcCard("card-1"), func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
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

	got, err := b.guardCard(dedupKey(b.AppID(), "card-2"), lcCard("card-2"),
		func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) { panic("boom") })
	if got != nil {
		t.Fatalf("panic guardCard response = %v, want nil", got)
	}
	if !errors.Is(err, errRetryable) {
		t.Fatalf("panic guardCard err = %v, want errRetryable", err)
	}

	// Same single-line, all-key=value judgement as guardErr's recovery entry
	// (requirement 2.10): the two recovery points are separate format strings,
	// so each one is judged on its own.
	for _, app := range panicRecoveryApps() {
		t.Run("recovery entry is one key=value line for "+panicRecoveryAppLabel(app), func(t *testing.T) {
			b := newBotWith(t, app, openGate(), newSharedDeps(t))
			logs := testutil.CaptureLogs(t)
			key := dedupKey(b.AppID(), "card-2-log")

			got, err := b.guardCard(key, lcCard("card-2-log"),
				func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) { panic(panicRecoveryValue) })
			if got != nil || !errors.Is(err, errRetryable) {
				t.Fatalf("panic guardCard = (%v, %v), want (nil, errRetryable)", got, err)
			}
			assertPanicRecoveryEntry(t, logs, b, "recovered panic in card handler", key, "(*Bot).guardCard")
		})
	}
}

// panicRecoveryValue is what the recovery-entry tests panic with. It carries
// every byte class a bare log value cannot hold: a space (a bare value would be
// truncated there), an `app=` of its own (a bare value would inject a second
// `app` key and re-attribute the line to another App), and a newline plus a tab
// (a raw one would split the entry into continuation lines without `app=`).
const panicRecoveryValue = "kaboom app=intruder\n\tsecond line"

// panicRecoveryApps returns the two App shapes a recovery entry must be judged
// on: a named App, whose prefix carries app_name, and an unnamed one, whose
// prefix must omit app_name entirely (requirement 14.9 / 3.17).
func panicRecoveryApps() []config.App {
	unnamed := testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu)
	unnamed.Name = ""
	return []config.App{testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu), unnamed}
}

// panicRecoveryAppLabel names a subtest after the App shape it judges.
func panicRecoveryAppLabel(app config.App) string {
	if app.Name == "" {
		return "unnamed app"
	}
	return "named app"
}

// assertPanicRecoveryEntry judges the one entry a recovered handler panic logs
// (requirement 2.10): the entry is exactly one line, that line parses back with
// exactly one `app` key equal to the Bot's App_ID, it carries no field the
// strict parse can fault, and each of its three payload fields reads back as the
// value that was formatted into it — dedup_key and panic by equality, and the
// stack by a byte-for-byte round trip, because debug.Stack() is what made the
// entry multi-line in the first place.
//
// msg selects the entry by its fixed message text; frame is the guard method
// that must appear in the recovered stack, proving the field holds the real
// stack of the recovery point rather than a truncated fragment of it.
func assertPanicRecoveryEntry(t *testing.T, logs *testutil.LogBuffer, b *Bot, msg, wantKey, frame string) {
	t.Helper()

	var found []string
	for _, e := range logs.Entries() {
		if strings.Contains(e, msg) {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("a recovered panic logged %d %q entr(y/ies), want exactly 1; captured: %q",
			len(found), msg, logs.Entries())
	}
	entry := found[0]

	// One line: the stack's newlines must travel inside the value as escapes,
	// not as line breaks that start continuation lines.
	if n := strings.Count(entry, "\n") + 1; n != 1 || strings.ContainsRune(entry, '\r') {
		t.Errorf("the recovery entry spans %d lines, want exactly 1 (requirement 2.10)\nentry: %q", n, entry)
	}

	// The per-line reading Property 21 applies: EVERY captured line carries
	// exactly one `app` key equal to this App_ID. With a raw stack appended, the
	// continuation lines carry none (requirement 14.1).
	for _, line := range logs.Lines() {
		if got := testutil.ParseLogFieldsMulti(line)["app"]; len(got) != 1 || got[0] != b.AppID() {
			t.Errorf("captured line parses out app=%v, want exactly one `app` key equal to %q"+
				" (requirements 2.10, 14.1)\nline: %q", got, b.AppID(), line)
		}
	}

	// The `app=` prefix keeps its baseline bytes: key name, value and the single
	// space that ends it (requirement 3.15).
	if wantPrefix := "lark: app=" + b.AppID() + " "; !strings.HasPrefix(entry, wantPrefix) {
		t.Errorf("the recovery entry does not start with the baseline prefix %q (requirement 3.15)\nentry: %q",
			wantPrefix, entry)
	}

	fields, anomalies := testutil.ParseLogFieldsStrict(entry)
	for _, a := range anomalies {
		t.Errorf("the recovery entry has a field the parse cannot read back: %s\nentry: %q", a, entry)
	}

	// app_name is present exactly when the App has a name (requirement 3.17).
	names := testutil.ParseLogFieldsMulti(entry)["app_name"]
	if b.app.Name == "" {
		if len(names) != 0 {
			t.Errorf("an unnamed App's recovery entry parses out app_name=%q, want the key omitted"+
				" (requirement 3.17)\nentry: %q", names, entry)
		}
	} else if len(names) != 1 || names[0] != b.app.Name {
		t.Errorf("the recovery entry parses out app_name=%q, want exactly one equal to %q\nentry: %q",
			names, b.app.Name, entry)
	}

	if got := fields["dedup_key"]; got != wantKey {
		t.Errorf("the recovery entry parses out dedup_key=%q, want %q\nentry: %q", got, wantKey, entry)
	}
	if got := fields["panic"]; got != panicRecoveryValue {
		t.Errorf("the recovery entry parses out panic=%q, want %q\nentry: %q", got, panicRecoveryValue, entry)
	}

	// The stack comes back as the multi-line text debug.Stack() produced ...
	stack, ok := fields["stack"]
	if !ok {
		t.Fatalf("the recovery entry parses out no stack field\nentry: %q", entry)
	}
	if !strings.HasPrefix(stack, "goroutine ") || strings.Count(stack, "\n") < 2 ||
		!strings.Contains(stack, "\npanic(") || !strings.Contains(stack, frame) {
		t.Errorf("the parsed stack is not the multi-line stack of the recovery point"+
			" (want a goroutine header, a panic( frame and %s)\nstack: %q", frame, stack)
	}
	// ... and re-quoting the parsed value reproduces the line's bytes exactly,
	// so the %q delimiter lost and invented nothing.
	if !strings.HasSuffix(entry, " stack="+strconv.Quote(stack)) {
		t.Errorf("the recovery entry does not end with stack=%%q of its own parsed stack: the round trip"+
			" through the parse is not byte-for-byte\nentry: %q", entry)
	}
}

// ---------------------------------------------------------------------------
// Foreign payload Lark_App_ID (requirement 9.3)
// ---------------------------------------------------------------------------

// TestGuardErr_ForeignLarkAppIDDiscardedAndCommitted locks requirement 9.3: a
// payload Lark app identifier that is non-empty AND different from the receiving
// connection's is refused INSIDE the guard, before any business processing, and
// the entry is settled as Committed so a replay of the same event_id answers
// with the very same refusal instead of running the handler.
func TestGuardErr_ForeignLarkAppIDDiscardedAndCommitted(t *testing.T) {
	b := newTestBot(t) // connection belongs to Lark_App_ID cli_a
	key := dedupKey(b.AppID(), "foreign-1")
	ev := lcMsgFrom("foreign-1", testLarkAppIDB)

	ran := false
	h := func() (dedup.Outcome, error) { ran = true; return dedup.Committed, nil }

	if err := b.guardErr(key, ev, h); err != nil {
		t.Fatalf("foreign-payload guardErr = %v, want nil (deterministic refusal, no retry)", err)
	}
	if ran {
		t.Fatal("handler ran for an event carrying another App's lark_app_id (req 9.3)")
	}

	// Settled as Committed: the replay is answered from the cache, so the handler
	// still never runs and the refusal is stable.
	if err := b.guardErr(key, ev, h); err != nil {
		t.Fatalf("foreign-payload replay = %v, want nil", err)
	}
	if ran {
		t.Fatal("handler ran on the replay of a foreign-payload event")
	}
}

// TestGuardCard_ForeignLarkAppIDYieldsNilCard is the card-callback counterpart:
// the refusal is a nil card with no error, and it too is settled as Committed.
func TestGuardCard_ForeignLarkAppIDYieldsNilCard(t *testing.T) {
	b := newTestBot(t)
	key := dedupKey(b.AppID(), "foreign-card")
	ev := lcCardFrom("foreign-card", testLarkAppIDB)

	ran := false
	h := func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		ran = true
		return &callback.CardActionTriggerResponse{}, dedup.Committed, nil
	}

	card, err := b.guardCard(key, ev, h)
	if err != nil {
		t.Fatalf("foreign-payload guardCard err = %v, want nil", err)
	}
	if card != nil {
		t.Fatalf("foreign-payload guardCard card = %v, want nil", card)
	}
	if ran {
		t.Fatal("card handler ran for an event carrying another App's lark_app_id (req 9.3)")
	}

	card2, err := b.guardCard(key, ev, h)
	if err != nil || card2 != nil {
		t.Fatalf("foreign-payload card replay = (%v, %v), want (nil, nil)", card2, err)
	}
	if ran {
		t.Fatal("card handler ran on the replay of a foreign-payload event")
	}
}

// TestPayloadAppMatches_EmptyIsNotAMismatch pins the scope of requirement 9.3:
// only a NON-EMPTY, different identifier is a mismatch. A header-less or
// identifier-less frame must not be discarded on identity grounds, and the
// comparison is exact — never trimmed or case-folded.
func TestPayloadAppMatches_EmptyIsNotAMismatch(t *testing.T) {
	b := newTestBot(t)

	cases := []struct {
		payload string
		want    bool
	}{
		{"", true},                    // absent identifier: not a mismatch
		{testLarkAppIDA, true},        // exactly this connection's identifier
		{testLarkAppIDB, false},       // another App's identifier
		{" " + testLarkAppIDA, false}, // no trimming
		{"CLI_A", false},              // no case folding
	}
	for _, tc := range cases {
		if got := b.payloadAppMatches(lcMsgFrom("e", tc.payload)); got != tc.want {
			t.Errorf("payloadAppMatches(payload=%q) = %v, want %v", tc.payload, got, tc.want)
		}
	}
	// A frame with no header at all reaches the same "not a mismatch" verdict.
	if !b.payloadAppMatches(&larkim.P2MessageReceiveV1{}) {
		t.Error("a header-less frame must not be treated as a foreign-App mismatch")
	}
}

// ---------------------------------------------------------------------------
// The two gates, in their fixed order (requirements 9.13, 9.16, 13.9, 13.13)
// ---------------------------------------------------------------------------

// TestWrapEvent_ClosedStartupGateReturnsRetryableNotNoop locks requirements 9.13
// / 13.13: while the Startup_Gate is closed a frame is refused with a RETRYABLE
// error — never a success no-op — and no business processing happens, so the
// platform re-delivers once startup completes.
func TestWrapEvent_ClosedStartupGateReturnsRetryableNotNoop(t *testing.T) {
	gate := NewStartupGate() // closed: startup has not completed
	b := newBotWith(t, testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu), gate, newSharedDeps(t))

	ran := false
	wrapped := wrapEvent(b, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		ran = true
		return dedup.Committed, nil
	})

	err := wrapped(context.Background(), lcMsg("early"))
	if err == nil {
		t.Fatal("event during startup returned nil (success no-op); want a retryable error")
	}
	if !errors.Is(err, errStartupGateClosed) {
		t.Fatalf("event during startup = %v, want errStartupGateClosed", err)
	}
	if ran {
		t.Fatal("handler ran while the Startup_Gate was closed")
	}
	// The refusal must be distinguishable from a shutdown-phase refusal.
	if errors.Is(err, errShuttingDown) {
		t.Fatal("startup refusal must not be confusable with the shutdown sentinel (req 14.5)")
	}
	// The gate is one-way: once open, the same frame is processed normally.
	gate.Open()
	if err := wrapped(context.Background(), lcMsg("early")); err != nil {
		t.Fatalf("event after the gate opened = %v, want nil", err)
	}
	if !ran {
		t.Fatal("handler did not run after the Startup_Gate opened")
	}
}

// TestWrapCardEvent_ClosedStartupGateReturnsNilCardAndRetryable is the card
// counterpart: (nil, retryable) — never (nil, nil), which the platform would
// read as a handled callback.
func TestWrapCardEvent_ClosedStartupGateReturnsNilCardAndRetryable(t *testing.T) {
	b := newBotWith(t, testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu), NewStartupGate(), newSharedDeps(t))

	ran := false
	wrapped := b.wrapCardEvent(func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		ran = true
		return &callback.CardActionTriggerResponse{}, dedup.Committed, nil
	})

	card, err := wrapped(context.Background(), lcCard("early-card"))
	if card != nil {
		t.Fatalf("card during startup = %v, want nil", card)
	}
	if !errors.Is(err, errStartupGateClosed) {
		t.Fatalf("card during startup = %v, want errStartupGateClosed", err)
	}
	if ran {
		t.Fatal("card handler ran while the Startup_Gate was closed")
	}
}

// TestWrapEvent_StartupGateIsCheckedBeforeAdmission locks the FIXED order of
// requirement 9.16: with BOTH gates closed the answer is the startup sentinel,
// so a log reader can tell a startup-phase refusal from a shutdown-phase one.
func TestWrapEvent_StartupGateIsCheckedBeforeAdmission(t *testing.T) {
	b := newBotWith(t, testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu), NewStartupGate(), newSharedDeps(t))
	b.CloseEventAdmission()

	wrapped := wrapEvent(b, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		t.Error("handler must not run with both gates closed")
		return dedup.Committed, nil
	})

	err := wrapped(context.Background(), lcMsg("both-closed"))
	if !errors.Is(err, errStartupGateClosed) {
		t.Fatalf("both gates closed = %v, want errStartupGateClosed (Startup_Gate is checked first)", err)
	}
}

// TestStartupGate_IsProcessLevelAcrossApps locks requirement 9.13/9.14: the gate
// is one switch for the whole process, so opening it admits events on EVERY
// App's connection, and while it is closed no App processes anything.
func TestStartupGate_IsProcessLevelAcrossApps(t *testing.T) {
	gate, shared := NewStartupGate(), newSharedDeps(t)
	a := newBotWith(t, testApp(testAppAID, testLarkAppIDA, config.PlatformFeishu), gate, shared)
	c := newBotWith(t, testApp(testAppBID, testLarkAppIDB, config.PlatformLark), gate, shared)

	aRan, cRan := false, false
	wrapA := wrapEvent(a, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		aRan = true
		return dedup.Committed, nil
	})
	wrapC := wrapEvent(c, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		cRan = true
		return dedup.Committed, nil
	})

	if err := wrapA(context.Background(), lcMsg("a-early")); !errors.Is(err, errStartupGateClosed) {
		t.Fatalf("app-a during startup = %v, want errStartupGateClosed", err)
	}
	if err := wrapC(context.Background(), lcMsg("c-early")); !errors.Is(err, errStartupGateClosed) {
		t.Fatalf("app-b during startup = %v, want errStartupGateClosed", err)
	}
	if aRan || cRan {
		t.Fatal("a handler ran while the process-level Startup_Gate was closed")
	}

	gate.Open()
	if err := wrapA(context.Background(), lcMsg("a-late")); err != nil {
		t.Fatalf("app-a after the gate opened = %v, want nil", err)
	}
	if err := wrapC(context.Background(), lcMsg("c-late")); err != nil {
		t.Fatalf("app-b after the gate opened = %v, want nil", err)
	}
	if !aRan || !cRan {
		t.Fatalf("handlers ran = (app-a %v, app-b %v), want both true after one Open()", aRan, cRan)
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

	err := wrapped(context.Background(), lcMsg("late"))
	if !errors.Is(err, errShuttingDown) {
		t.Fatalf("wrapped event after close = %v, want errShuttingDown", err)
	}
	if ran {
		t.Fatal("handler must not run after event admission is closed")
	}
}

// TestWrapEvent_AdmissionCloseIsPerApp locks requirement 13.9's App dimension:
// closing one App's admission gate must not stop another App's events, even
// though the two share the process-level Startup_Gate.
func TestWrapEvent_AdmissionCloseIsPerApp(t *testing.T) {
	a, b := newTestBotPair(t)

	aRan, bRan := false, false
	wrapA := wrapEvent(a, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		aRan = true
		return dedup.Committed, nil
	})
	wrapB := wrapEvent(b, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		bRan = true
		return dedup.Committed, nil
	})

	a.CloseEventAdmission()

	if err := wrapA(context.Background(), lcMsg("a-evt")); !errors.Is(err, errShuttingDown) {
		t.Fatalf("app-a event after its own close = %v, want errShuttingDown", err)
	}
	if aRan {
		t.Fatal("app-a handler ran after app-a's admission closed")
	}
	if err := wrapB(context.Background(), lcMsg("b-evt")); err != nil {
		t.Fatalf("app-b event after app-a closed = %v, want nil", err)
	}
	if !bRan {
		t.Fatal("app-b handler did not run; admission is per App (req 13.9)")
	}
}

func TestWrapEvent_DispatchesThroughGuardAndDrains(t *testing.T) {
	b := newTestBot(t)
	calls := 0
	wrapped := wrapEvent(b, func(_ context.Context, _ *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		calls++
		return dedup.Committed, nil
	})

	ev := lcMsg("evt-1")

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

// TestWrapEvent_StampsReceivingAppIDOnContext locks design decision D4: the
// wrapper annotates ctx with the App_ID of the connection that received the
// event — b.app.ID, a construction-time constant — for log attribution, and the
// payload can never influence it.
func TestWrapEvent_StampsReceivingAppIDOnContext(t *testing.T) {
	b := newTestBot(t)
	var seen string
	var ok bool
	wrapped := wrapEvent(b, func(ctx context.Context, _ *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		seen, ok = AppIDFrom(ctx)
		return dedup.Committed, nil
	})

	// The payload claims to belong to this connection, so the guard admits it;
	// the annotation must still come from the connection, not the payload.
	if err := wrapped(context.Background(), lcMsgFrom("ctx-1", testLarkAppIDA)); err != nil {
		t.Fatalf("wrapped event = %v, want nil", err)
	}
	if !ok {
		t.Fatal("the receiving App_ID was not annotated on the handler context")
	}
	if seen != b.AppID() {
		t.Fatalf("context App_ID = %q, want the receiving connection's %q", seen, b.AppID())
	}
}

func TestWrapCardEvent_ClosedAdmissionReturnsShuttingDown(t *testing.T) {
	b := newTestBot(t)
	ran := false
	wrapped := b.wrapCardEvent(func(_ context.Context, _ *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		ran = true
		return nil, dedup.Committed, nil
	})

	b.CloseEventAdmission()

	got, err := wrapped(context.Background(), lcCard("late-card"))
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

// ---------------------------------------------------------------------------
// Event header accessors
// ---------------------------------------------------------------------------

func TestEventID_ReadsHeaderAcrossEventTypesAndHandlesNil(t *testing.T) {
	if got := eventID(lcMsg("m-1")); got != "m-1" {
		t.Errorf("eventID(message) = %q, want m-1", got)
	}
	if got := eventID(lcMenu("k-1")); got != "k-1" {
		t.Errorf("eventID(menu) = %q, want k-1", got)
	}
	if got := eventID(lcCard("c-1")); got != "c-1" {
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

// TestEventTypeOf_FallsBackToSubscribedName locks the log-annotation contract of
// requirement 14.5: a rejection is always logged with a filterable event type,
// even for a header-less frame.
func TestEventTypeOf_FallsBackToSubscribedName(t *testing.T) {
	cases := []struct {
		ev   any
		want string
	}{
		{&larkim.P2MessageReceiveV1{}, "im.message.receive_v1"},
		{&larkapplication.P2BotMenuV6{}, "application.bot.menu_v6"},
		{&callback.CardActionTriggerEvent{}, "card.action.trigger"},
		{"not an event", "unknown"},
	}
	for _, tc := range cases {
		if got := eventTypeOf(tc.ev); got != tc.want {
			t.Errorf("eventTypeOf(%T) = %q, want %q", tc.ev, got, tc.want)
		}
	}
	// A header that carries a type wins over the static fallback.
	ev := lcMsg("m")
	ev.EventV2Base.Header.EventType = "im.message.receive_v1.custom"
	if got := eventTypeOf(ev); got != "im.message.receive_v1.custom" {
		t.Errorf("eventTypeOf(header type) = %q, want the header value", got)
	}
}
