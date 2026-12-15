package lark

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	larksdk "github.com/larksuite/oapi-sdk-go/v3"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
)

// readyState is the PER-App WebSocket readiness state machine (requirements 2.3,
// 9.10). Each Bot owns its own atomic.Int32, so one App moving starting->ready or
// starting->failed can never rewrite another App's state value (requirement
// 9.10). Transitions only ever happen via CompareAndSwap so that a readiness
// signal and a startup failure that race are each resolved by exactly one
// winner, and a failed startup can never later flip back to ready
// (requirement 2.14).
type readyState int32

const (
	// stStarting is the initial state: the WebSocket is connecting and this App's
	// independently-timed startup timer is running. It is intentionally the zero
	// value so a freshly-constructed Bot begins in this state.
	stStarting readyState = iota
	// stReady means this App's WebSocket connected (or reconnected after a
	// first-connect failure) and event dispatch is live. Reached only via
	// signalReady's starting->ready CAS.
	stReady
	// stFailed means this App's startup failed (initial fatal error or timeout).
	// Reached only via failStartup's starting->failed CAS. A failed Bot never
	// becomes ready.
	stFailed
)

// Bot-level errors. ErrWSNotReady is exported because the Bot_Manager (task
// 15.4) and main surface it as a startup-failure cause. errShuttingDown /
// errRetryable / errOverloaded are package-local: they are returned to the SDK
// from event handlers to signal "please retry" so the platform re-delivers
// rather than treating the delivery as a successful no-op (requirements 2.10,
// 16.3, 16.9).
//
// errShuttingDown is deliberately distinct from errStartupGateClosed (gate.go —
// the PROCESS-level Startup_Gate refused the event) and from io.ErrShuttingDown
// (broadcast admission refused): three concerns, three sentinels, so a log
// reader can tell which gate refused an event (requirements 9.16, 14.5).
var (
	// ErrWSNotReady is the startup cause when an App's WebSocket does not become
	// ready before that App's startup timeout elapses (requirement 9.7).
	ErrWSNotReady = errors.New("lark: websocket not ready before startup timeout")

	// ErrMissingDeps is the construction cause when newBot is handed an
	// incomplete dependency set. It is a construction-time failure, so the
	// Manager must not start ANY App's WebSocket (requirement 9.12).
	ErrMissingDeps = errors.New("lark: bot construction dependencies missing")

	// errShuttingDown is returned by an event wrapper when THIS App's event
	// admission gate is closed, so the platform retries the frame rather than
	// seeing a success no-op (requirements 2.10, 13.9).
	errShuttingDown = errors.New("lark: event admission closed, retry later")

	// errRetryable is returned when the original processing of a duplicate event
	// did not complete (aborted / timed out) or a handler panicked, so the
	// caller must never report success (requirements 16.3, 16.7).
	errRetryable = errors.New("lark: event processing not completed, retry")

	// errOverloaded is returned when the dedup cache is at capacity and every
	// entry is in-flight, so no entry can be evicted without breaking dedup;
	// the frame is retryable (requirement 16.9).
	errOverloaded = errors.New("lark: event dedup at capacity, retry later")
)

// Tunables. These are constants rather than config fields because they are
// implementation details of the readiness / dedup machinery, not user-facing
// knobs.
const (
	// defaultStartupTimeout bounds how long one App's Start waits for its
	// WebSocket to become ready before failing startup. Every App times its own
	// 30 seconds independently (requirements 2.8, 9.7): the timer is a dedicated
	// one, never the long-lived wsCtx.
	defaultStartupTimeout = 30 * time.Second

	// defaultAckDeadline bounds how long a duplicate-event handler waits to
	// mirror the outcome of the in-flight original (requirement 16.3). It is
	// kept short so a card callback still answers within the platform ack
	// window.
	defaultAckDeadline = 3 * time.Second

	// dedupMaxEntries and dedupTTL bound the PROCESS-SHARED dedup cache so a
	// stream of unique event ids cannot grow memory without limit (requirement
	// 16.9 / P2-1). The cache is shared by every App because the dedup key is
	// already namespaced by App_ID (see dedupKey), so one cache cannot leak one
	// App's result to another (requirement 9.4). The Bot_Manager (task 15.4)
	// constructs it with these values and closes it exactly once.
	dedupMaxEntries = 100_000
	dedupTTL        = 10 * time.Minute

	// dedupKeySep separates the App_ID from the event_id in a dedup key. US
	// (unit separator, 0x1f) can never occur in a valid App_ID (ValidAppID
	// allows only [a-z0-9_-]), so no (App_ID, event_id) pair can collide with a
	// different pair (requirement 9.4).
	dedupKeySep = "\x1f"

	// fatalErrBufferSize sizes the non-blocking fatal error channel returned by
	// Errors() (requirement 2.7). A small buffer is enough because the Manager
	// forwards only the first fatal error per App into the process-wide channel.
	fatalErrBufferSize = 4
)

// appIDKey is the context key carrying the App_ID of the connection that
// delivered the current event. It is used for LOG ANNOTATION ONLY (design
// decision D4): business ownership always travels as an explicit App_ID
// parameter (io.Bind(ctx, appID, ...)), never as a context lookup, so a missing
// or wrong context value can never silently reassign data to another App
// (requirements 9.2, 12.7).
type appIDKey struct{}

// withAppID annotates ctx with the receiving connection's App_ID. It is called
// exactly once per event, by the event wrapper, with b.app.ID — a value fixed at
// construction time — so it can never be influenced by the event payload.
func withAppID(ctx context.Context, appID string) context.Context {
	return context.WithValue(ctx, appIDKey{}, appID)
}

// AppIDFrom returns the App_ID annotation placed by withAppID. It exists so log
// points in io/db that have no App_ID parameter can still print app=<App_ID>;
// callers MUST NOT use it to decide data ownership.
func AppIDFrom(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(appIDKey{}).(string)
	return v, ok
}

// dedupKey builds the event deduplication key from the App_ID of the connection
// that received the event and the platform event_id (requirement 9.4).
//
// Namespacing by App_ID is what makes two Apps that happen to receive the same
// event_id process it independently and never return each other's cached result.
// An empty event_id yields an empty key, which dedup.Begin treats as
// non-dedupable pass-through (requirement 16.8) — prefixing it with an App_ID
// would turn "no id" into a real, colliding key, so the empty case short-circuits
// before any concatenation.
func dedupKey(appID, eventID string) string {
	if eventID == "" {
		return ""
	}
	return appID + dedupKeySep + eventID
}

// lifecycle is the PER-App event admission gate + counter for Lark event
// handlers (requirements 2.9, 13.9). It is the SINGLE owner of event admission:
// enter() is invoked only by the outermost wrapper (wrapEvent / wrapCardEvent),
// never by the dedup guard, so an event is counted exactly once and an
// already-admitted event always runs to a definite result even if admission
// closes mid-flight.
//
// This gate moves open->closed (once). The process-level Startup_Gate moves
// closed->open (once). Keeping them independent, and checking them in a fixed
// order, is what makes a startup-phase rejection distinguishable from a
// shutdown-phase rejection (requirements 9.16, 14.5).
//
// It mirrors the SMTP dataLifecycle: the counter increment happens under the
// same lock as the closed check, so no event is admitted after closeAdmission
// returns and waitZero (called only after closeAdmission) never races an Add.
type lifecycle struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// newLifecycle returns an open lifecycle.
func newLifecycle() *lifecycle { return &lifecycle{} }

// enter reserves an event slot, returning false if admission is closed. The
// increment happens under the lock together with the closed check so no event
// is admitted after closeAdmission returns.
func (l *lifecycle) enter() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.wg.Add(1)
	return true
}

// leave releases a slot previously reserved by a successful enter.
func (l *lifecycle) leave() { l.wg.Done() }

// closeAdmission marks event admission closed. It is idempotent.
func (l *lifecycle) closeAdmission() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
}

// waitZero blocks until every admitted event handler has left.
func (l *lifecycle) waitZero() { l.wg.Wait() }

// sharedDeps carries the PROCESS-SHARED collaborators the Bot_Manager builds
// once and injects into every Bot (task 15.4). Everything NOT in this struct is
// constructed per App and must never be reused across App_IDs (requirement 9.1).
//
// Sharing is safe here only because both members are already keyed by App_ID
// internally: the dedup cache through dedupKey, the pending-broadcast store
// through its per-App_ID buckets and per-App_ID capacity ceiling. Sharing also
// buys a single janitor goroutine and a single memory ceiling for the whole
// process instead of one per App.
type sharedDeps struct {
	// Dedup is the shared three-state event dedup cache (requirement 9.4).
	Dedup *dedup.Cache
	// PendingBc is the shared pending-broadcast store (requirements 10.7, 10.18).
	PendingBc *pendingBroadcastStore
}

// valid reports whether every shared dependency was supplied.
func (d sharedDeps) valid() bool { return d.Dedup != nil && d.PendingBc != nil }

// Bot is ONE App's Lark/Feishu channel driver: its WebSocket, its readiness
// owner, and its event admission gate.
//
// Each Bot is bound to exactly one App, whose immutable configuration snapshot
// lives in the read-only app field (requirement 2.9). Every credential-bearing
// component — API client, Sender, EventDispatcher, WebSocket client — is built
// from that snapshot and is therefore never shared with another App_ID
// (requirement 9.1). The App_ID is fixed at construction, so an event's App
// ownership is decided by WHICH CONNECTION received it and never by anything in
// the payload (requirement 9.2).
//
// The outbound HTTP Sender is built at construction and is available before
// Start (requirements 2.2, 9.5); it keeps working after the WebSocket receive
// loop is closed because it uses the independent HTTP API client.
type Bot struct {
	cfg *config.Config

	// app is this Bot's App snapshot; app.ID is the App_ID. It is written once
	// by newBot and read-only afterwards, which is what lets every goroutine
	// read it without synchronization.
	app config.App

	// gate is the PROCESS-level Startup_Gate (gate.go), shared by every App's
	// Bot. It is the FIRST of the two checks in every event wrapper
	// (requirements 9.13, 9.16).
	gate *StartupGate

	// io holds the injected core business module. Dependencies (Senders, upload,
	// config) are registered for ALL Apps BEFORE any App's WebSocket starts
	// (requirements 2.2, 9.5).
	io *appio.IO

	// apiClient is THIS App's HTTP API client, built with this App's Lark_App_ID
	// / app_secret and the API base URL implied by this App's platform
	// (requirements 1.13, 9.1). It backs the Sender and is independent of the
	// WebSocket, so wsCli.Close() does not disable it.
	apiClient *larksdk.Client
	sender    *LarkSender

	// wsCli is THIS App's WebSocket long-connection client. wsCtx/wsCancel is a
	// long-lived context derived from appCtx (requirement 2.8): Start runs on
	// wsCtx, and this App's StopReceiving cancels it — never another App's.
	// Readiness/timeout is governed by a separate timer in Start, never by wsCtx.
	wsCli    *larkws.Client
	wsCtx    context.Context
	wsCancel context.CancelFunc

	// state is this App's readiness state machine (readyState), advanced only via
	// CAS and independent of every other App's state (requirement 9.10).
	state atomic.Int32
	// readyCh is closed exactly once by signalReady's winning CAS; Start selects
	// on it. initErr (buffered 1) carries the first fatal *ClientError to a
	// waiting Start. errCh is the buffered, non-blocking fatal channel exposed by
	// Errors() for the running phase; the Manager fans it into the process-wide
	// fatal channel together with this App's App_ID (requirement 9.8).
	readyCh chan struct{}
	initErr chan error
	errCh   chan error

	// evLC is the SINGLE owner of THIS App's event admission (requirements 2.9,
	// 13.9). dedupCache is the process-SHARED three-state dedup cache; keys are
	// namespaced by App_ID via dedupKey (requirement 9.4), and it is closed once
	// by the Manager — never by this Bot.
	evLC       *lifecycle
	dedupCache *dedup.Cache

	// startupTimeout bounds this App's Start wait; ackDeadline bounds a
	// duplicate's mirror wait. Both are fields (seeded from constants) so tests
	// can shorten them.
	startupTimeout time.Duration
	ackDeadline    time.Duration

	// pendingBc is the process-SHARED store of broadcasts awaiting confirmation,
	// bucketed per App_ID. The broadcast message is stored SERVER-SIDE here
	// between the /send_all command (which shows the confirm card) and the
	// confirm-card callback, because the confirm card's callback value carries
	// only the request_id — never the message — per requirements 10.1 / 17.2.
	pendingBc *pendingBroadcastStore

	// stopOnce guarantees the WebSocket teardown (wsCancel + wsCli.Close) runs at
	// most once even though StopReceiving is called from both startup rollback
	// and graceful shutdown; it makes idempotency explicit rather than relying on
	// the SDK's own double-Close tolerance.
	stopOnce sync.Once

	// stopCalls counts StopReceiving INVOCATIONS — every call, including one
	// whose effect is an idempotent no-op — so a caller can tell "stopped once"
	// from "stopped twice" (remediation requirements 2.2 / 2.33, invariant RI9).
	// It is deliberately incremented OUTSIDE stopOnce: a counter behind the Once
	// would read 1 no matter how many parties stopped the App, and could never
	// witness two responsible parties overlapping. It is a pure observation
	// seam: nothing in production reads it to make a decision.
	stopCalls atomic.Int64
}

// newBot constructs the Bot for ONE App: it builds that App's HTTP API client
// and Sender, derives the long-lived wsCtx from appCtx, initializes the
// per-App readiness state machine and event admission gate, adopts the injected
// shared collaborators, and constructs the WebSocket client with this App's
// credentials, this App's platform endpoint, and readiness/error callbacks.
//
// It is unexported on purpose: a Bot must only ever be created by the
// Bot_Manager (task 15.4), which is the component responsible for the App_ID
// ascending construction order, the App_Registry registration that must finish
// before the first WebSocket starts (requirement 9.5), and the cross-App
// rollback (requirement 9.7).
//
// appCtx is a parameter (rather than a later SetContexts) because wsCtx is a
// child of appCtx in the design's context tree; deriving it here keeps the
// "wsCtx is long-lived, cancelled by StopReceiving" invariant explicit. newBot
// does NOT connect — the WebSocket dial happens only in Start — so it is safe to
// construct a Bot in tests without any network.
//
// It returns an error instead of panicking when a dependency is missing or the
// App_ID is malformed, because such a construction failure must abort startup
// for the WHOLE process before any App's WebSocket opens, with the offending
// App_ID named in the error (requirement 9.12).
// HTTP timeouts of an App's Lark API clients. The SDK's default client has NO
// timeout (it falls back to http.DefaultClient), so without these a stalled
// connection to the open platform would pin a broadcast worker or a delivery
// until shutdown.
const (
	// apiReqTimeout bounds every ordinary API call: text and card messages,
	// card updates and the tenant_access_token fetch.
	apiReqTimeout = 10 * time.Second
	// fileUploadTimeout bounds one attachment upload (im/v1/files, up to about
	// 30 MB), which cannot be expected to finish within apiReqTimeout. It
	// matches the per-recipient delivery budget, which bounds it anyway.
	fileUploadTimeout = 2 * time.Minute
)

// newAppClients builds an App's two HTTP API clients, identical but for their
// timeouts: api for every ordinary call, file for attachment uploads only.
func newAppClients(larkAppID, appSecret, baseURL string, apiTimeout, fileTimeout time.Duration) (api, file *larksdk.Client) {
	api = larksdk.NewClient(larkAppID, appSecret,
		larksdk.WithOpenBaseUrl(baseURL), larksdk.WithReqTimeout(apiTimeout))
	file = larksdk.NewClient(larkAppID, appSecret,
		larksdk.WithOpenBaseUrl(baseURL), larksdk.WithReqTimeout(fileTimeout))
	return api, file
}

func newBot(appCtx context.Context, cfg *config.Config, app config.App, core *appio.IO, gate *StartupGate, shared sharedDeps) (*Bot, error) {
	if !config.ValidAppID(app.ID) {
		return nil, fmt.Errorf("lark: invalid app id %q: %w", app.ID, ErrMissingDeps)
	}
	if cfg == nil || core == nil || gate == nil || !shared.valid() {
		return nil, fmt.Errorf("lark: app %s: %w", app.ID, ErrMissingDeps)
	}

	// Per-App API clients: this App's credentials and this App's platform base
	// URL (requirements 1.13, 9.1). Nothing here is reused from another App.
	apiClient, fileClient := newAppClients(app.LarkAppID, app.AppSecret.Reveal(), app.APIBaseURL(),
		apiReqTimeout, fileUploadTimeout)
	wsCtx, wsCancel := context.WithCancel(appCtx)

	b := &Bot{
		cfg:            cfg,
		app:            app,
		gate:           gate,
		io:             core,
		apiClient:      apiClient,
		sender:         NewLarkSenderWithFileClient(apiClient, fileClient),
		wsCtx:          wsCtx,
		wsCancel:       wsCancel,
		readyCh:        make(chan struct{}),
		initErr:        make(chan error, 1),
		errCh:          make(chan error, fatalErrBufferSize),
		evLC:           newLifecycle(),
		dedupCache:     shared.Dedup,
		startupTimeout: defaultStartupTimeout,
		ackDeadline:    defaultAckDeadline,
		pendingBc:      shared.PendingBc,
	}
	// stStarting is the zero value, but store it explicitly to document intent.
	b.state.Store(int32(stStarting))

	b.wsCli = larkws.NewClient(
		app.LarkAppID, app.AppSecret.Reveal(),
		larkws.WithEventHandler(b.buildDispatcher()),
		larkws.WithDomain(app.WSDomain()),
		// Readiness is signalled by OnReady (first-connect success) OR
		// OnReconnected (success after a first-connect failure); the SDK does not
		// re-fire OnReady in the latter case, so both feed signalReady, whose CAS
		// makes only the first starting->ready transition take effect
		// (requirement 2.3).
		larkws.WithOnReady(b.signalReady),
		larkws.WithOnReconnected(b.signalReady),
		larkws.WithOnError(b.onWSError),
		larkws.WithOnReconnecting(func() { b.logf("websocket reconnecting") }),
		larkws.WithOnDisconnected(func() { b.logf("websocket disconnected") }),
	)
	return b, nil
}

// AppID returns this Bot's App_ID. It is the identity the Manager registers in
// the App_Registry and stamps onto fatal errors and log lines (requirements 9.1,
// 9.8, 14.1).
func (b *Bot) AppID() string { return b.app.ID }

// logf writes one log line prefixed with this App's log identity, so every line
// a Bot emits is attributable to an App_ID (requirements 14.1, 14.8). The tag is
// passed as an ARGUMENT rather than concatenated into the format string, so an
// App name containing a percent sign cannot corrupt the formatting.
func (b *Bot) logf(format string, args ...any) {
	log.Printf("lark: %s "+format, append([]any{b.app.LogTag()}, args...)...)
}

// logReject records that an event was refused, naming the App, the event type,
// and one of the mutually exclusive rejection reason identifiers from gate.go.
// Because the reasons are mutually exclusive, filtering logs on reject= uniquely
// selects one cause — that is what makes a startup-phase refusal
// (rejectStartupGate) distinguishable from a shutdown-phase refusal
// (rejectShuttingDown) (requirement 14.5).
//
// The key is `reject=`, the single field name the design's log-field table
// assigns to all five reasons, and the one logForeignPayload already emits for
// rejectForeignApp. Using one key everywhere is what lets an assertion (and an
// operator) select refusals by parsing `reject=<reason>` rather than by matching
// message text.
func (b *Bot) logReject(reason, eventType string) {
	b.logf("event rejected reject=%s event_type=%s", reason, eventType)
}

// signalReady advances starting->ready exactly once and closes readyCh. It is
// the callback for both OnReady and OnReconnected. Its CompareAndSwap guard is
// what makes a late OnReady/OnReconnected a no-op after failStartup has won
// (requirement 2.14) and prevents a double close of readyCh. It touches only
// THIS App's state (requirement 9.10).
func (b *Bot) signalReady() {
	if b.state.CompareAndSwap(int32(stStarting), int32(stReady)) {
		close(b.readyCh)
	}
}

// onWSError classifies a WebSocket error (requirement 2.7). Only a
// *larkws.ClientError is fatal: it is delivered non-blockingly to a waiting
// Start (initErr) and cached on the fatal channel (pushFatal) for the running
// phase, where the Manager attaches this App_ID before triggering the single
// process-wide graceful exit (requirement 9.8). Every other error is transient —
// the SDK keeps reconnecting — so it is only logged.
func (b *Bot) onWSError(err error) {
	if errors.As(err, new(*larkws.ClientError)) {
		select {
		case b.initErr <- err:
		default:
		}
		b.pushFatal(err)
		return
	}
	b.logf("websocket error (non-fatal, will reconnect): %v", err)
}

// pushFatal publishes a fatal error to Errors() without ever blocking: if the
// buffer is full the error is dropped (only the first one triggers the exit).
func (b *Bot) pushFatal(err error) {
	select {
	case b.errCh <- err:
	default:
	}
}

// Start opens THIS App's event dispatch by running its WebSocket receive loop on
// the long-lived wsCtx, then waits — on a dedicated, per-App timer — for the
// readiness signal, the first fatal error, or this App's startup timeout
// (requirements 2.8, 9.7).
//
// The RESULT is decided entirely by the state-machine CAS inside failStartup,
// not by which select branch fires (requirement 2.14): if signalReady already
// won (state==ready) failStartup returns nil and Start succeeds; otherwise
// failStartup wins the starting->failed CAS, closes this App's event admission,
// tears down this App's WebSocket, and returns the cause naming this App_ID.
// Rolling back the OTHER Apps is the Manager's job (requirement 9.7).
func (b *Bot) Start() error {
	go func() {
		// Start blocks forever on success (the SDK's receive loop) and returns
		// only on a terminal failure; the fatal classification already happened
		// in onWSError, so here we only log the terminal return.
		if err := b.wsCli.Start(b.wsCtx); err != nil {
			b.logf("websocket start returned: %v", err)
		}
	}()

	timer := time.NewTimer(b.startupTimeout)
	defer timer.Stop()

	select {
	case <-b.readyCh:
		return nil
	case err := <-b.initErr:
		return b.failStartup(err)
	case <-timer.C:
		return b.failStartup(ErrWSNotReady)
	}
}

// failStartup performs THIS App's starting->failed transition via CompareAndSwap
// — never an unconditional Store — so it cannot clobber a readiness that
// signalReady already committed (requirement 2.14).
//
//   - CAS succeeds (this side wins): stop this App's own receiving (close event
//     admission before returning, so a late frame from a dial that completed
//     after cancel cannot change state — the WebSocket dial ignores ctx) and
//     return the cause wrapped with this App_ID (requirement 9.7).
//   - CAS fails and state is ready (signalReady won): return nil so Start
//     succeeds; any cached *ClientError will be delivered to the Manager via
//     Errors() and handled as a running-phase fatal, without rewriting ready.
//   - CAS fails and state is already failed (should not recur): return the cause.
//
// It deliberately does NOT wait for event drain and does NOT close the shared
// dedup cache: draining every App's events and closing shared resources exactly
// once belongs to the Manager's rollback, which uses the same ordering as
// graceful shutdown (requirements 9.9, 13.10).
func (b *Bot) failStartup(cause error) error {
	if b.state.CompareAndSwap(int32(stStarting), int32(stFailed)) {
		b.StopReceiving()
		return b.startupErr(cause)
	}
	if readyState(b.state.Load()) == stReady {
		return nil
	}
	return b.startupErr(cause)
}

// startupErr wraps a startup cause with the failing App_ID so the error returned
// to main names both the App and the reason (requirements 9.7, 9.12). It wraps
// with %w, so errors.Is(err, ErrWSNotReady) still identifies the cause.
func (b *Bot) startupErr(cause error) error {
	return fmt.Errorf("lark: app %s startup failed: %w", b.app.ID, cause)
}

// StopReceiving is the single stop contract for ONE App (requirements 2.13,
// 9.7, 9.9): close this App's event admission, cancel its wsCtx, and close its
// WebSocket client. It is idempotent and is used identically by graceful
// shutdown and startup rollback. Closing event admission first ensures any frame
// still in flight (including one from a dial that completed after wsCancel, since
// the dial ignores ctx) is refused rather than processed as a success no-op.
//
// It never waits for the event counter: the Manager calls StopReceiving on every
// App first and only then waits for all counters to reach zero (requirement 9.9).
//
// Every call is counted in stopCalls (see StopReceivingCalls); the count has no
// effect on what the call does.
func (b *Bot) StopReceiving() {
	b.stopCalls.Add(1)
	b.evLC.closeAdmission()
	b.stopOnce.Do(func() {
		b.wsCancel()
		b.wsCli.Close()
	})
}

// StopReceivingCalls reports how many times StopReceiving has been invoked on
// THIS App's Bot. It counts calls, not effects: StopReceiving is idempotent, so
// a second call changes nothing about the Bot yet still adds one here — which
// is exactly what lets an assertion catch two responsible parties stopping the
// same App (remediation requirement 2.2: after a startup rollback every started
// App, the failed one included, reads exactly 1). Reading the count never
// changes it.
func (b *Bot) StopReceivingCalls() int {
	return int(b.stopCalls.Load())
}

// startupFailed reports whether THIS App's startup failed, i.e. failStartup won
// the starting->failed CAS. A Bot reaches stFailed ONLY inside failStartup, and
// failStartup stops that Bot itself (StopReceiving) before returning, so a Bot
// that reports true here is one whose own failure path already stopped it.
// That is the whole basis on which StopReceivingAll may skip it.
func (b *Bot) startupFailed() bool {
	return readyState(b.state.Load()) == stFailed
}

// CloseEventAdmission closes this App's event admission gate without tearing
// down the WebSocket. It is exposed for callers that want to stop admitting
// events as a discrete step; StopReceiving calls it too.
func (b *Bot) CloseEventAdmission() {
	b.evLC.closeAdmission()
}

// WaitEventsZero blocks until every event handler admitted by THIS App has
// finished. The Manager calls it for all Apps after StopReceivingAll, and only
// once every App reports zero does shutdown continue to SMTP, broadcasts, and
// the database (requirement 9.9).
func (b *Bot) WaitEventsZero() {
	b.evLC.waitZero()
}

// Close releases resources owned by THIS Bot alone. The dedup cache and the
// pending-broadcast store are process-SHARED (sharedDeps), so closing them here
// would tear down collaborators still in use by other Apps; the Manager closes
// them exactly once after every App's events have drained. Nothing else is
// per-Bot today, so Close is intentionally an idempotent no-op kept for symmetry
// with the Manager's close contract.
func (b *Bot) Close() {}

// Errors returns the buffered, non-blocking channel on which a fatal WebSocket
// error (*larkws.ClientError) for THIS App is reported during the running phase.
// The Manager forwards it, tagged with this App_ID, into the single process-wide
// fatal channel (requirements 2.7, 9.8).
func (b *Bot) Errors() <-chan error {
	return b.errCh
}

// Sender returns THIS App's outbound message Sender. It is available immediately
// after newBot — before Start — so the Manager can register a Sender for every
// App_ID in the App_Registry before the first WebSocket opens (requirements 2.2,
// 9.5). The concrete type satisfies io.Sender.
func (b *Bot) Sender() appio.Sender {
	return b.sender
}

// buildDispatcher wires the three subscribed events (requirement 2.6) through
// the event lifecycle wrappers, with THIS App's verification_token and
// encrypt_key (requirement 9.1); over WebSocket the SDK uses neither (they act
// on HTTP callbacks only), so cross-App isolation comes from each App's own
// authenticated connection plus payloadAppMatches. Message and menu handlers
// return error and share wrapEvent; the card callback returns (*response, error)
// and uses wrapCardEvent. Each wrapper is the SINGLE point that enters the event
// lifecycle (requirement 2.9); the dedup guard inside does not enter again.
func (b *Bot) buildDispatcher() *dispatcher.EventDispatcher {
	return dispatcher.NewEventDispatcher(b.app.VerificationToken.Reveal(), b.app.EncryptKey.Reveal()).
		OnP2MessageReceiveV1(wrapEvent(b, b.onMessage)).
		OnP2CardActionTrigger(b.wrapCardEvent(b.onCardAction)).
		OnP2BotMenuV6(wrapEvent(b, b.onBotMenu))
}

// wrapEvent adapts an error-returning handler (message, menu) to the SDK's typed
// handler signature while enforcing the two gates and the event lifecycle. It is
// a generic free function (Go methods cannot take type parameters) so both event
// types share one implementation; the concrete event type is inferred from the
// handler.
//
// The check order is FIXED (requirement 9.16):
//
//	① Startup_Gate  — closed ⇒ log reject=startup_gate_closed, return
//	                  errStartupGateClosed (requirements 9.13, 13.13)
//	② evLC.enter()  — closed ⇒ log reject=shutting_down, return errShuttingDown
//	                  (requirement 13.9)
//
// Neither path does ANY business processing and neither ever returns a success
// no-op, so the platform re-delivers the frame instead of believing it was
// handled. Only after both gates pass is the App_ID stamped onto ctx (for logs)
// and the event dispatched through the dedup guard under the App-namespaced key.
func wrapEvent[E any](b *Bot, h func(context.Context, *E) (dedup.Outcome, error)) func(context.Context, *E) error {
	return func(ctx context.Context, ev *E) error {
		if !b.gate.IsOpen() {
			b.logReject(rejectStartupGate, eventTypeOf(ev))
			return errStartupGateClosed
		}
		if !b.evLC.enter() {
			b.logReject(rejectShuttingDown, eventTypeOf(ev))
			return errShuttingDown
		}
		defer b.evLC.leave()

		ctx = withAppID(ctx, b.app.ID)
		return b.guardErr(dedupKey(b.app.ID, eventID(ev)), ev, func() (dedup.Outcome, error) { return h(ctx, ev) })
	}
}

// wrapCardEvent is the card-callback counterpart of wrapEvent. It preserves the
// (*callback.CardActionTriggerResponse, error) return shape and applies the same
// fixed gate order, returning (nil, errStartupGateClosed) while the Startup_Gate
// is closed and (nil, errShuttingDown) once this App's admission gate has closed
// — never a success no-op with a nil card (requirements 9.13, 13.13, 13.9).
func (b *Bot) wrapCardEvent(h func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error)) func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	return func(ctx context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
		if !b.gate.IsOpen() {
			b.logReject(rejectStartupGate, eventTypeOf(ev))
			return nil, errStartupGateClosed
		}
		if !b.evLC.enter() {
			b.logReject(rejectShuttingDown, eventTypeOf(ev))
			return nil, errShuttingDown
		}
		defer b.evLC.leave()

		ctx = withAppID(ctx, b.app.ID)
		return b.guardCard(dedupKey(b.app.ID, eventID(ev)), ev, func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
			return h(ctx, ev)
		})
	}
}

// guardErr applies three-state dedup around an error-returning handler
// (requirement 16). It does NOT enter the event lifecycle — that is the
// wrapper's sole responsibility (requirement 2.9). The id it receives is already
// namespaced by App_ID (dedupKey), so two Apps sharing one cache never observe
// each other's outcome (requirement 9.4).
//
// It uses a named return so a panic can be turned into a retryable error after
// aborting the entry (requirement 16.7); an aborted entry never carries a nil
// outward error.
func (b *Bot) guardErr(id string, ev any, h func() (dedup.Outcome, error)) (err error) {
	switch b.dedupCache.Begin(id) {
	case dedup.Done:
		return nil
	case dedup.InFlight:
		if b.dedupCache.Wait(id, b.ackDeadline).Outcome == dedup.Committed {
			return nil
		}
		return errRetryable
	case dedup.Overloaded:
		return errOverloaded
	default: // Acquired
		defer func() {
			if r := recover(); r != nil {
				// ONE line whose every element parses back as key=value
				// (requirement 2.10). The stack is what forces the shape:
				// debug.Stack() is inherently multi-line, and appending it raw
				// made the entry span dozens of continuation lines, none of
				// which carried the `app=` key the first line gets from
				// LogTag() — so requirement 14.1 failed on a line-by-line
				// reading. A %q-delimited value turns every newline and tab into
				// a two-byte escape: the entry is one line, the whitespace scan
				// cannot split the field, and strconv.Unquote restores the stack
				// byte for byte. The panic value gets the same treatment because
				// it is arbitrary text — a space would truncate a bare value and
				// an '=' of its own would invent a second field on the line.
				b.logf("recovered panic in event handler dedup_key=%q panic=%q stack=%q",
					id, fmt.Sprint(r), debug.Stack())
				b.dedupCache.Abort(id)
				err = errRetryable
			}
		}()
		// Payload identity check BEFORE any business processing (requirement 9.3).
		if !b.payloadAppMatches(ev) {
			b.logForeignPayload(ev)
			b.dedupCache.Commit(id, nil)
			return nil
		}
		oc, e := h()
		if oc == dedup.Committed {
			b.dedupCache.Commit(id, nil)
		} else {
			b.dedupCache.Abort(id)
		}
		return e
	}
}

// guardCard is the card-callback counterpart of guardErr. On Done it replays the
// cached response; on a committed in-flight it mirrors the cached card; on
// abort/timeout/overload it returns a retryable error with a nil card; and on
// panic it returns (nil, errRetryable) (requirements 16.3, 16.4, 16.7, 16.9). A
// foreign payload is finalized as done with a nil card, so a replay of the same
// key answers with the same refusal (requirement 9.3).
func (b *Bot) guardCard(id string, ev any, h func() (*callback.CardActionTriggerResponse, dedup.Outcome, error)) (card *callback.CardActionTriggerResponse, err error) {
	switch b.dedupCache.Begin(id) {
	case dedup.Done:
		return b.dedupCache.CardResponse(id), nil
	case dedup.InFlight:
		r := b.dedupCache.Wait(id, b.ackDeadline)
		if r.Outcome == dedup.Committed {
			return r.Card, nil
		}
		return nil, errRetryable
	case dedup.Overloaded:
		return nil, errOverloaded
	default: // Acquired
		defer func() {
			if r := recover(); r != nil {
				// Same single-line, all-key=value shape as guardErr's recovery
				// above, for the same reason (requirement 2.10).
				b.logf("recovered panic in card handler dedup_key=%q panic=%q stack=%q",
					id, fmt.Sprint(r), debug.Stack())
				b.dedupCache.Abort(id)
				card, err = nil, errRetryable
			}
		}()
		// Payload identity check BEFORE any business processing (requirement 9.3).
		if !b.payloadAppMatches(ev) {
			b.logForeignPayload(ev)
			b.dedupCache.Commit(id, nil)
			return nil, nil
		}
		c, oc, e := h()
		if oc == dedup.Committed {
			b.dedupCache.Commit(id, c)
		} else {
			b.dedupCache.Abort(id)
		}
		return c, e
	}
}

// payloadAppMatches reports whether the Lark application identifier carried by
// the event payload is consistent with the Lark_App_ID of the connection that
// received it (requirement 9.3).
//
// An EMPTY payload identifier is NOT a mismatch: the requirement is scoped to
// "non-empty and different", and a malformed or header-less frame must not be
// silently discarded on identity grounds. The comparison is exact — the payload
// value is never normalized, trimmed, or case-folded — because any such
// leniency would widen what counts as "this App's event".
//
// Note this is a defence in depth, not the ownership mechanism: ownership comes
// from b.app.ID, a construction-time constant. Even if this check were removed,
// no payload field could reassign an event to another App.
func (b *Bot) payloadAppMatches(ev any) bool {
	payload := eventLarkAppID(ev)
	return payload == "" || payload == b.app.LarkAppID
}

// logForeignPayload emits the mismatch warning required by requirement 9.3. It
// carries the receiving App_ID (via the log tag), the identifier found in the
// payload, the Lark_App_ID the connection belongs to, and the rejection reason,
// so the discarded event is fully explainable from one line. No database write,
// no Sender call, and no upload happens on this path.
func (b *Bot) logForeignPayload(ev any) {
	b.logf("WARN discarding event with foreign lark app id payload_lark_app_id=%s conn_lark_app_id=%s event_type=%s reject=%s",
		eventLarkAppID(ev), b.app.LarkAppID, eventTypeOf(ev), rejectForeignApp)
}

// eventBase returns the shared EventV2Base of any of the three subscribed event
// types, or nil for an unknown type. Centralizing the type switch here keeps the
// generic wrapEvent free of per-type accessors and guarantees eventID,
// eventLarkAppID, and eventTypeOf all read the very same header.
func eventBase(ev any) *larkevent.EventV2Base {
	switch e := ev.(type) {
	case *larkim.P2MessageReceiveV1:
		if e == nil {
			return nil
		}
		return e.EventV2Base
	case *larkapplication.P2BotMenuV6:
		if e == nil {
			return nil
		}
		return e.EventV2Base
	case *callback.CardActionTriggerEvent:
		if e == nil {
			return nil
		}
		return e.EventV2Base
	default:
		return nil
	}
}

// eventHeader reads the event header defensively: either the base or the header
// may be nil on a malformed frame.
func eventHeader(ev any) *larkevent.EventHeader {
	base := eventBase(ev)
	if base == nil {
		return nil
	}
	return base.Header
}

// eventID extracts the platform event_id. An empty id (missing header) makes
// dedupKey return an empty key, which dedup.Begin treats as non-dedupable
// pass-through (requirement 16.8).
func eventID(ev any) string {
	h := eventHeader(ev)
	if h == nil {
		return ""
	}
	return h.EventID
}

// eventLarkAppID reads the Lark application identifier carried by the payload
// header, or "" when the header is absent (design 2.4). "" is deliberately
// indistinguishable from "not carried" because requirement 9.3 treats both the
// same way: not a mismatch.
func eventLarkAppID(ev any) string {
	h := eventHeader(ev)
	if h == nil {
		return ""
	}
	return h.AppID
}

// eventTypeOf returns the event type for log lines (requirement 14.5). It
// prefers the type reported by the payload header and falls back to the static
// name of the subscribed event so a header-less frame is still logged with a
// meaningful, filterable type rather than an empty value.
func eventTypeOf(ev any) string {
	if h := eventHeader(ev); h != nil && h.EventType != "" {
		return h.EventType
	}
	switch ev.(type) {
	case *larkim.P2MessageReceiveV1:
		return "im.message.receive_v1"
	case *larkapplication.P2BotMenuV6:
		return "application.bot.menu_v6"
	case *callback.CardActionTriggerEvent:
		return "card.action.trigger"
	default:
		return "unknown"
	}
}

// onMessage, onBotMenu, and onCardAction — the concrete event routing that runs
// inside the guard for each of the three subscribed events — live in dispatch.go.
// bot.go owns only the gate/lifecycle/guard machinery that invokes them:
// buildDispatcher wires them through wrapEvent/wrapCardEvent, which are the SINGLE
// owner of event admission (requirement 2.9) and the only place the two gates are
// checked, in the fixed order Startup_Gate then evLC (requirement 9.16); the
// handlers themselves never enter the lifecycle again and never re-check a gate.
