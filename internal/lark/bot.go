package lark

import (
	"context"
	"errors"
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

// readyState is the WebSocket readiness state machine (requirement 2.3). It is
// stored in an atomic.Int32 and only ever advanced via CompareAndSwap so that a
// readiness signal and a startup failure that race can each be resolved by
// exactly one winner, and a failed startup can never later flip back to ready
// (requirement 2.14).
type readyState int32

const (
	// stStarting is the initial state: the WebSocket is connecting and the
	// startup timer is running. It is intentionally the zero value so a
	// freshly-constructed Bot begins in this state.
	stStarting readyState = iota
	// stReady means the WebSocket connected (or reconnected after a first-connect
	// failure) and event dispatch is live. Reached only via signalReady's
	// starting->ready CAS.
	stReady
	// stFailed means startup failed (initial fatal error or timeout). Reached
	// only via failStartup's starting->failed CAS. A failed Bot never becomes
	// ready.
	stFailed
)

// Bot-level errors. ErrWSNotReady is exported because main (task 15) surfaces it
// as the startup-failure cause. errShuttingDown / errRetryable / errOverloaded
// are package-local: they are returned to the SDK from event handlers to signal
// "please retry" so the platform re-delivers rather than treating the delivery
// as a successful no-op (requirements 2.10, 16.3, 16.9). errShuttingDown is
// deliberately distinct from io.ErrShuttingDown (a separate concern: broadcast
// admission) and is unexported.
var (
	// ErrWSNotReady is the startup cause when the WebSocket does not become
	// ready before the startup timeout elapses.
	ErrWSNotReady = errors.New("lark: websocket not ready before startup timeout")

	// errShuttingDown is returned by an event wrapper when event admission is
	// closed, so the platform retries the frame rather than seeing a success
	// no-op (requirement 2.10).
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
	// defaultStartupTimeout bounds how long Start waits for the WebSocket to
	// become ready before failing startup (requirement 2.8: a dedicated timer,
	// not the long-lived wsCtx).
	defaultStartupTimeout = 30 * time.Second

	// defaultAckDeadline bounds how long a duplicate-event handler waits to
	// mirror the outcome of the in-flight original (requirement 16.3). It is
	// kept short so a card callback still answers within the platform ack
	// window.
	defaultAckDeadline = 3 * time.Second

	// dedupMaxEntries and dedupTTL bound the dedup cache so a stream of unique
	// event ids cannot grow memory without limit (requirement 16.9 / P2-1).
	dedupMaxEntries = 100_000
	dedupTTL        = 10 * time.Minute

	// fatalErrBufferSize sizes the non-blocking fatal error channel returned by
	// Errors() (requirement 2.7). A small buffer is enough because main exits on
	// the first fatal error.
	fatalErrBufferSize = 4
)

// lifecycle is the event admission gate + counter for Lark event handlers
// (requirement 2.9). It is the SINGLE owner of event admission: enter() is
// invoked only by the outermost wrapper (wrapEvent / wrapCardEvent), never by
// the dedup guard, so an event is counted exactly once and an already-admitted
// event always runs to a definite result even if admission closes mid-flight.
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

// Bot is the Lark/Feishu channel layer's WebSocket driver and readiness owner.
//
// It wires the platform endpoints, the readiness state machine, the event
// lifecycle gate, and the dedup cache, and exposes the single StopReceiving
// stop contract used by both graceful shutdown and startup rollback
// (requirement 2.13). The outbound HTTP Sender is built at construction and is
// available before Start (requirement 2.2); it keeps working after the
// WebSocket receive loop is closed because it uses the independent HTTP API
// client.
type Bot struct {
	cfg *config.Config

	// io holds the injected core business module. Dependencies (Sender, upload,
	// config) are injected BEFORE Start opens event dispatch (requirement 2.2);
	// the concrete handler routing that reads io lands in task 14.5.
	io *appio.IO

	// apiClient is the shared HTTP API client (platform base URL applied). It
	// backs the Sender and is used by event handlers (task 14.5) for API calls;
	// it is independent of the WebSocket, so wsCli.Close() does not disable it.
	apiClient *larksdk.Client
	sender    *LarkSender

	// wsCli is the WebSocket long-connection client. wsCtx/wsCancel is a
	// long-lived context derived from appCtx (requirement 2.8): Start runs on
	// wsCtx, and StopReceiving cancels it. Readiness/timeout is governed by a
	// separate timer in Start, never by wsCtx.
	wsCli    *larkws.Client
	wsCtx    context.Context
	wsCancel context.CancelFunc

	// state is the readiness state machine (readyState), advanced only via CAS.
	state atomic.Int32
	// readyCh is closed exactly once by signalReady's winning CAS; Start selects
	// on it. initErr (buffered 1) carries the first fatal *ClientError to a
	// waiting Start. errCh is the buffered, non-blocking fatal channel exposed by
	// Errors() for the running phase.
	readyCh chan struct{}
	initErr chan error
	errCh   chan error

	// evLC is the SINGLE owner of event admission (requirement 2.9). dedupCache
	// provides three-state dedup with bounded memory (requirement 16).
	evLC       *lifecycle
	dedupCache *dedup.Cache

	// startupTimeout bounds Start's wait; ackDeadline bounds a duplicate's mirror
	// wait. Both are fields (seeded from constants) so tests can shorten them.
	startupTimeout time.Duration
	ackDeadline    time.Duration

	// adminOpenID is the sole broadcast administrator (requirement 13); used by
	// the card/command routing in later tasks.
	adminOpenID string

	// pendingBc holds admin broadcasts awaiting confirmation, keyed by the
	// generated request_id (commands.go). The broadcast message is stored
	// SERVER-SIDE here between the /send_all command (which shows the confirm
	// card) and the confirm-card callback, because the confirm card's callback
	// value carries only the request_id — never the message — per requirement
	// 13.1 / 17.2. The confirm handler (task 14.6) takes the message back out by
	// request_id and calls io.StartBroadcast.
	pendingBc *pendingBroadcastStore

	// stopOnce guarantees the WebSocket teardown (wsCancel + wsCli.Close) runs at
	// most once even though StopReceiving is called from both startup rollback
	// and graceful shutdown; it makes idempotency explicit rather than relying on
	// the SDK's own double-Close tolerance.
	stopOnce sync.Once
}

// New constructs a Bot: it builds the HTTP API client and Sender, derives the
// long-lived wsCtx from appCtx, initializes the readiness state machine, event
// lifecycle, and dedup cache, and constructs the WebSocket client with the
// platform endpoint and readiness/error callbacks.
//
// appCtx is taken as a parameter (rather than a later SetContexts) because wsCtx
// is a child of appCtx in the design's context tree and main (task 15) already
// holds appCtx; deriving it here keeps the "wsCtx is long-lived, cancelled by
// StopReceiving" invariant simple and explicit. New does NOT connect — the
// WebSocket dial happens only in Start — so it is safe to construct a Bot in
// tests without any network.
func New(appCtx context.Context, cfg *config.Config, ioRef *appio.IO) *Bot {
	apiClient := larksdk.NewClient(cfg.AppID, cfg.AppSecret, larksdk.WithOpenBaseUrl(cfg.APIBaseURL()))
	wsCtx, wsCancel := context.WithCancel(appCtx)

	b := &Bot{
		cfg:            cfg,
		io:             ioRef,
		apiClient:      apiClient,
		sender:         NewLarkSender(apiClient),
		wsCtx:          wsCtx,
		wsCancel:       wsCancel,
		readyCh:        make(chan struct{}),
		initErr:        make(chan error, 1),
		errCh:          make(chan error, fatalErrBufferSize),
		evLC:           newLifecycle(),
		dedupCache:     dedup.New(dedupMaxEntries, dedupTTL),
		startupTimeout: defaultStartupTimeout,
		ackDeadline:    defaultAckDeadline,
		adminOpenID:    cfg.AdminOpenID,
		pendingBc:      newPendingBroadcastStore(maxPendingBroadcasts),
	}
	// stStarting is the zero value, but store it explicitly to document intent.
	b.state.Store(int32(stStarting))

	b.wsCli = larkws.NewClient(
		cfg.AppID, cfg.AppSecret,
		larkws.WithEventHandler(b.buildDispatcher()),
		larkws.WithDomain(cfg.WSDomain()),
		// Readiness is signalled by OnReady (first-connect success) OR
		// OnReconnected (success after a first-connect failure); the SDK does not
		// re-fire OnReady in the latter case, so both feed signalReady, whose CAS
		// makes only the first starting->ready transition take effect
		// (requirement 2.3).
		larkws.WithOnReady(b.signalReady),
		larkws.WithOnReconnected(b.signalReady),
		larkws.WithOnError(b.onWSError),
		larkws.WithOnReconnecting(func() { log.Printf("lark: websocket reconnecting") }),
		larkws.WithOnDisconnected(func() { log.Printf("lark: websocket disconnected") }),
	)
	return b
}

// signalReady advances starting->ready exactly once and closes readyCh. It is
// the callback for both OnReady and OnReconnected. Its CompareAndSwap guard is
// what makes a late OnReady/OnReconnected a no-op after failStartup has won
// (requirement 2.14) and prevents a double close of readyCh.
func (b *Bot) signalReady() {
	if b.state.CompareAndSwap(int32(stStarting), int32(stReady)) {
		close(b.readyCh)
	}
}

// onWSError classifies a WebSocket error (requirement 2.7). Only a
// *larkws.ClientError is fatal: it is delivered non-blockingly to a waiting
// Start (initErr) and cached on the fatal channel (pushFatal) for the running
// phase. Every other error is transient — the SDK keeps reconnecting — so it is
// only logged.
func (b *Bot) onWSError(err error) {
	if errors.As(err, new(*larkws.ClientError)) {
		select {
		case b.initErr <- err:
		default:
		}
		b.pushFatal(err)
		return
	}
	log.Printf("lark: websocket error (non-fatal, will reconnect): %v", err)
}

// pushFatal publishes a fatal error to Errors() without ever blocking: if the
// buffer is full the error is dropped (main only needs the first one).
func (b *Bot) pushFatal(err error) {
	select {
	case b.errCh <- err:
	default:
	}
}

// Start opens event dispatch by running the WebSocket receive loop on the
// long-lived wsCtx, then waits — on a dedicated timer — for the readiness
// signal, the first fatal error, or the startup timeout.
//
// The RESULT is decided entirely by the state-machine CAS inside failStartup,
// not by which select branch fires (requirement 2.14): if signalReady already
// won (state==ready) failStartup returns nil and Start succeeds; otherwise
// failStartup wins the starting->failed CAS, closes event admission, tears down
// the WebSocket, drains in-flight events, and returns the cause.
func (b *Bot) Start() error {
	go func() {
		// Start blocks forever on success (the SDK's receive loop) and returns
		// only on a terminal failure; the fatal classification already happened
		// in onWSError, so here we only log the terminal return.
		if err := b.wsCli.Start(b.wsCtx); err != nil {
			log.Printf("lark: websocket start returned: %v", err)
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

// failStartup performs the starting->failed transition via CompareAndSwap — never
// an unconditional Store — so it cannot clobber a readiness that signalReady
// already committed (requirement 2.14).
//
//   - CAS succeeds (this side wins): run the full stop contract (close event
//     admission before returning, so a late frame from a dial that completed
//     after cancel cannot change state — the WebSocket dial ignores ctx), drain
//     events, stop the dedup janitor, and return the cause.
//   - CAS fails and state is ready (signalReady won): return nil so Start
//     succeeds; any cached *ClientError will be delivered to main via Errors()
//     and handled as a running-phase fatal, without rewriting ready.
//   - CAS fails and state is already failed (should not recur): return the cause.
func (b *Bot) failStartup(cause error) error {
	if b.state.CompareAndSwap(int32(stStarting), int32(stFailed)) {
		b.StopReceiving()
		b.WaitEventsZero()
		b.Close()
		return cause
	}
	if readyState(b.state.Load()) == stReady {
		return nil
	}
	return cause
}

// StopReceiving is the single stop contract (requirement 2.13): close event
// admission, cancel wsCtx, and close the WebSocket client. It is idempotent and
// is used identically by graceful shutdown and startup rollback. Closing event
// admission first ensures any frame still in flight (including one from a dial
// that completed after wsCancel, since the dial ignores ctx) is refused rather
// than processed as a success no-op.
func (b *Bot) StopReceiving() {
	b.evLC.closeAdmission()
	b.stopOnce.Do(func() {
		b.wsCancel()
		b.wsCli.Close()
	})
}

// CloseEventAdmission closes the event admission gate without tearing down the
// WebSocket. It is exposed for callers that want to stop admitting events as a
// discrete step; StopReceiving calls it too.
func (b *Bot) CloseEventAdmission() {
	b.evLC.closeAdmission()
}

// WaitEventsZero blocks until every admitted event handler has finished. It is
// called after StopReceiving (and before closing the DB) so no event handler can
// touch shared resources after shutdown (requirement 2.13).
func (b *Bot) WaitEventsZero() {
	b.evLC.waitZero()
}

// Close releases Bot-owned background resources (the dedup janitor). It must be
// called after WaitEventsZero so no in-flight handler is still using the cache,
// and it is idempotent (dedup.Close guards with a sync.Once). The graceful
// shutdown sequence (task 15) calls it after event drain; failStartup calls it
// on the rollback path.
func (b *Bot) Close() {
	b.dedupCache.Close()
}

// Errors returns the buffered, non-blocking channel on which a fatal WebSocket
// error (*larkws.ClientError) is reported to main during the running phase
// (requirement 2.7).
func (b *Bot) Errors() <-chan error {
	return b.errCh
}

// Sender returns the outbound message Sender. It is available immediately after
// New — before Start — so dependency injection (io.SetSender(bot.Sender())) can
// complete before event dispatch opens (requirement 2.2). The concrete type
// satisfies io.Sender.
func (b *Bot) Sender() appio.Sender {
	return b.sender
}

// buildDispatcher wires the three subscribed events (requirement 2.6) through the
// event lifecycle wrappers. The message and menu handlers return error and share
// the generic wrapEvent; the card callback returns (*response, error) and uses
// wrapCardEvent. Each wrapper is the SINGLE point that enters the event lifecycle
// (requirement 2.9); the dedup guard inside does not enter again.
func (b *Bot) buildDispatcher() *dispatcher.EventDispatcher {
	return dispatcher.NewEventDispatcher(b.cfg.VerificationToken, b.cfg.EncryptKey).
		OnP2MessageReceiveV1(wrapEvent(b, b.onMessage)).
		OnP2CardActionTrigger(b.wrapCardEvent(b.onCardAction)).
		OnP2BotMenuV6(wrapEvent(b, b.onBotMenu))
}

// wrapEvent adapts an error-returning handler (message, menu) to the SDK's typed
// handler signature while enforcing the event lifecycle as the single admission
// owner. It is a generic free function (Go methods cannot take type parameters)
// so both event types share one implementation; the concrete event type is
// inferred from the handler. If admission is closed the new frame gets a
// retryable errShuttingDown (never a success no-op, requirement 2.10); otherwise
// it is counted once and dispatched through the dedup guard.
func wrapEvent[E any](b *Bot, h func(context.Context, *E) (dedup.Outcome, error)) func(context.Context, *E) error {
	return func(ctx context.Context, ev *E) error {
		if !b.evLC.enter() {
			return errShuttingDown
		}
		defer b.evLC.leave()
		return b.guardErr(eventID(ev), func() (dedup.Outcome, error) { return h(ctx, ev) })
	}
}

// wrapCardEvent is the card-callback counterpart of wrapEvent. It preserves the
// (*callback.CardActionTriggerResponse, error) return shape and, when admission
// is closed, returns (nil, errShuttingDown) so the platform retries the callback
// rather than seeing a success no-op (requirement 2.10).
func (b *Bot) wrapCardEvent(h func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error)) func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	return func(ctx context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
		if !b.evLC.enter() {
			return nil, errShuttingDown
		}
		defer b.evLC.leave()
		return b.guardCard(eventID(ev), func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) { return h(ctx, ev) })
	}
}

// guardErr applies three-state dedup around an error-returning handler
// (requirement 16). It does NOT enter the event lifecycle — that is the
// wrapper's sole responsibility (requirement 2.9). It uses a named return so a
// panic can be turned into a retryable error after aborting the entry
// (requirement 16.7); an aborted entry never carries a nil outward error.
func (b *Bot) guardErr(id string, h func() (dedup.Outcome, error)) (err error) {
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
				log.Printf("lark: recovered panic in event handler (event_id=%q): %v\n%s", id, r, debug.Stack())
				b.dedupCache.Abort(id)
				err = errRetryable
			}
		}()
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
// panic it returns (nil, errRetryable) (requirements 16.3, 16.4, 16.7, 16.9).
func (b *Bot) guardCard(id string, h func() (*callback.CardActionTriggerResponse, dedup.Outcome, error)) (card *callback.CardActionTriggerResponse, err error) {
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
				log.Printf("lark: recovered panic in card handler (event_id=%q): %v\n%s", id, r, debug.Stack())
				b.dedupCache.Abort(id)
				card, err = nil, errRetryable
			}
		}()
		c, oc, e := h()
		if oc == dedup.Committed {
			b.dedupCache.Commit(id, c)
		} else {
			b.dedupCache.Abort(id)
		}
		return c, e
	}
}

// eventID extracts the event_id used for deduplication. All three subscribed
// event types embed *larkevent.EventV2Base, so the id lives at Header.EventID;
// a type switch keeps the generic wrapEvent free of a per-type accessor. An
// empty id (missing header) makes dedup.Begin treat the event as non-dedupable
// pass-through (requirement 16.8).
func eventID(ev any) string {
	switch e := ev.(type) {
	case *larkim.P2MessageReceiveV1:
		return baseEventID(e.EventV2Base)
	case *larkapplication.P2BotMenuV6:
		return baseEventID(e.EventV2Base)
	case *callback.CardActionTriggerEvent:
		return baseEventID(e.EventV2Base)
	default:
		return ""
	}
}

// baseEventID reads Header.EventID defensively (either the base or the header
// may be nil on a malformed frame).
func baseEventID(base *larkevent.EventV2Base) string {
	if base == nil || base.Header == nil {
		return ""
	}
	return base.Header.EventID
}

// onMessage, onBotMenu, and onCardAction — the concrete event routing that runs
// inside the guard for each of the three subscribed events — live in dispatch.go
// (task 14.5). bot.go owns only the lifecycle/guard machinery that invokes them:
// buildDispatcher wires them through wrapEvent/wrapCardEvent, which are the SINGLE
// owner of event admission (requirement 2.9); the handlers themselves never enter
// the lifecycle again.
