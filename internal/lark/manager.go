package lark

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/upload"
)

// ---------------------------------------------------------------------------
// Bot_Manager (requirement 9) — the process-level owner of every App's Bot
// ---------------------------------------------------------------------------
//
// A Bot drives ONE App (bot.go). The Manager is the single component that knows
// there are SEVERAL of them, and it owns exactly the four cross-App concerns a
// Bot deliberately refuses to handle:
//
//  1. CONSTRUCTION ORDER — build every App's runtime, in App_ID ascending order,
//     with no component instance ever shared between two App_IDs (requirement
//     9.1). If any App fails to construct, NO App's WebSocket is started
//     (requirement 9.12).
//  2. STARTUP ORDER — construct all -> register all Senders/Uploaders in the
//     App_Registry -> start every App's WebSocket -> all ready. The registry is
//     complete before the first WebSocket opens (requirement 9.5), so an inbound
//     event can never find a missing Sender for a legitimately configured App.
//  3. ROLLBACK / SHUTDOWN ORDER — StopReceivingAll (never waiting for any single
//     App) -> WaitEventsZeroAll (ALL Apps' counters at zero) -> Close (shared
//     collaborators). Startup rollback uses the very same ordering as graceful
//     shutdown (requirements 9.9, 13.10).
//  4. FATAL ERROR FAN-IN — one forwarding goroutine per Bot funnels that App's
//     fatal WebSocket errors into ONE process-wide channel, stamped with the
//     App_ID; only the FIRST error is delivered (it triggers the single graceful
//     exit) and every later one is logged with its App_ID instead
//     (requirements 2.7, 2.13, 9.8).
//
// Required call order from main (a Manager does not enforce it, because the
// registration step in the middle belongs to the io layer):
//
//	m, err := NewManager(appCtx, cfg, core, gate)      // ① construct all
//	for _, rt := range m.Runtimes(uploadTimeout) {     // ② register all
//	    core.Registry().Register(rt)
//	}
//	core.SetBroadcastFinalizer(m)
//	err = m.StartAll()                                 // ③ start all WS + ready
//	// ... bind SMTP, then gate.Open()                  // ④ open Startup_Gate
//
// What is SHARED and what is PER-App is a deliberate, security-relevant split.
// Shared (built here, once): the dedup cache and the pending-broadcast store —
// both are already keyed by App_ID internally (dedupKey / pendingKey), so one
// App can never read another's event outcome or broadcast staging entry
// (requirements 9.4, 10.7). Per App (built by newBot, never reused): the API
// client, Sender, EventDispatcher and WebSocket client, i.e. every
// credential-bearing component (requirement 9.1).

// Manager owns every App's Bot plus the two process-shared collaborators.
//
// bots/ids are written once by NewManager and read-only afterwards, so Bot(),
// Runtimes(), StartAll() and the shutdown methods need no locking; the only
// mutable state is the shared stores' own internal locks, the fatalOne latch and
// the closeOnce latch.
type Manager struct {
	cfg  *config.Config
	gate *StartupGate

	// dedup and pendingBc are the process-SHARED collaborators injected into
	// every Bot as sharedDeps. The Manager creates them and is the ONLY component
	// allowed to close them — a Bot must not, because its peers are still using
	// them (see Bot.Close).
	dedup     *dedup.Cache
	pendingBc *pendingBroadcastStore

	// bots maps App_ID -> Bot; ids holds the same App_IDs in ascending byte
	// order, which is the single traversal order for construction, registration,
	// startup and the failure scan (requirements 9.1, 14.1).
	bots map[string]*Bot
	ids  []string

	// errCh is the ONE process-wide fatal error channel (Errors()). Capacity 1 is
	// sufficient and never blocks a forwarder, because fatalOne guarantees at
	// most one value is ever sent.
	errCh chan error
	// fatalOne makes the "trigger the graceful exit" side effect happen exactly
	// once no matter how many Apps report a fatal error, or how many times one
	// App does (requirements 2.13, 9.8).
	fatalOne sync.Once
	// fwdWG tracks the per-Bot forwarding goroutines so Close can prove none is
	// left running; done is what lets them return (a Bot's error channel is never
	// closed, since a Bot cannot know when the process is finished with it).
	fwdWG sync.WaitGroup
	done  chan struct{}
	// closeOnce keeps Close idempotent: it is reached from BOTH startup rollback
	// and graceful shutdown, and closing done twice would panic.
	closeOnce sync.Once
}

// NewManager builds one Bot per configured App, in App_ID ascending order, and
// starts the fatal-error forwarders. It does NOT dial any WebSocket and does NOT
// register anything in the App_Registry — those are StartAll and the caller's
// registration loop respectively, which is what keeps the "register all before
// the first WebSocket" ordering visible at the call site (requirement 9.5).
//
// Any single App's construction failure aborts the whole thing: the returned
// error names that App_ID and its cause, no App's WebSocket has been started
// (none is started here at all), and the shared dedup cache created moments
// earlier is closed again so its janitor goroutine does not outlive the failed
// startup (requirement 9.12). The caller then exits non-zero.
func NewManager(appCtx context.Context, cfg *config.Config, core *appio.IO, gate *StartupGate) (*Manager, error) {
	if cfg == nil || core == nil || gate == nil {
		return nil, fmt.Errorf("lark: new manager: %w", ErrMissingDeps)
	}
	apps := cfg.Apps()
	if len(apps) == 0 {
		return nil, fmt.Errorf("lark: new manager: no apps configured: %w", ErrMissingDeps)
	}

	m := &Manager{
		cfg:       cfg,
		gate:      gate,
		dedup:     dedup.New(dedupMaxEntries, dedupTTL),
		pendingBc: newPendingBroadcastStore(maxPendingPerApp, pendingBroadcastTTL),
		bots:      make(map[string]*Bot, len(apps)),
		ids:       make([]string, 0, len(apps)),
		errCh:     make(chan error, 1),
		done:      make(chan struct{}),
	}
	shared := sharedDeps{Dedup: m.dedup, PendingBc: m.pendingBc}

	// cfg.Apps() is already in App_ID byte order (config requirement 1.2), so
	// iterating it IS the ascending construction order.
	for _, app := range apps {
		if _, dup := m.bots[app.ID]; dup {
			// Defensive: config.Load rejects duplicate App_IDs. Were one to slip
			// through, silently overwriting the first Bot would give two Apps one
			// set of credentials, so fail startup instead.
			m.dedup.Close()
			return nil, fmt.Errorf("lark: app %s: duplicate app_id: %w", app.ID, ErrMissingDeps)
		}
		b, err := newBot(appCtx, cfg, app, core, gate, shared)
		if err != nil {
			// No WebSocket exists yet for ANY App (newBot never dials), so there is
			// nothing to stop; only the shared janitor needs releasing. The already
			// constructed Bots hold nothing but appCtx children, which the caller
			// cancels on its way out.
			m.dedup.Close()
			return nil, err
		}
		m.bots[app.ID] = b
		m.ids = append(m.ids, app.ID)
	}

	// Forwarders start before any WebSocket does, so no fatal error can arrive
	// unobserved. A fatal error raised during startup reaches BOTH the waiting
	// Start (via the Bot's initErr) and this fan-in; the fan-in copy is harmless
	// because StartAll's rollback runs regardless and the caller exits non-zero.
	for _, id := range m.ids {
		b := m.bots[id]
		m.fwdWG.Add(1)
		go m.forwardFatal(b)
	}
	return m, nil
}

// Runtimes returns one io.AppRuntime per App in App_ID ascending order, ready to
// be registered in the App_Registry (requirements 8.3, 9.5, 11.1, 11.2).
//
// Each runtime carries that App's own immutable config snapshot, that App's own
// Sender (available from newBot, i.e. before any WebSocket opens) and — only when
// the App actually configured an upload endpoint (App.HasUpload) — its own
// Uploader built from that App's upload_url / upload_token. An App without an
// upload endpoint gets a genuinely nil Uploader field, never a typed-nil
// interface, so the mail path's `Uploader == nil` test correctly means "omit the
// view-in-browser affordance" (requirements 8.6, 11.3).
//
// uploadTimeout bounds a single upload attempt and is a parameter rather than a
// package constant because the value is main's policy (upload is best-effort and
// must not pin a delivery goroutine).
func (m *Manager) Runtimes(uploadTimeout time.Duration) []*appio.AppRuntime {
	out := make([]*appio.AppRuntime, 0, len(m.ids))
	for _, id := range m.ids {
		b := m.bots[id]
		rt := &appio.AppRuntime{App: b.app, Sender: b.Sender()}
		if b.app.HasUpload() {
			// One independent Uploader instance per App: no HTTP client, URL or
			// token is ever shared between two App_IDs (requirements 11.1, 11.2).
			rt.Uploader = upload.New(b.app, uploadTimeout)
		}
		out = append(out, rt)
	}
	return out
}

// StartAll starts every App's WebSocket CONCURRENTLY and waits for all of them to
// settle. Concurrency is what makes each App's 30 second startup timeout its own
// (requirements 2.8, 9.7): the Apps do not queue behind one another, so a slow
// App cannot consume a later App's budget.
//
// On success every App is ready and the caller may proceed to bind the SMTP
// listener (requirement 9.6) and only then open the Startup_Gate (requirement
// 9.14).
//
// On failure the returned error is the first one in App_ID ascending order —
// deterministic rather than "whichever goroutine lost first" — already wrapped
// by the Bot with its App_ID and cause (requirement 9.7). Every other failure is
// logged with its own App_ID so a multi-App outage is fully diagnosable. Before
// returning, the FULL rollback runs over ALL constructed Apps, including the ones
// that did become ready, in the graceful-shutdown ordering (requirements 9.7,
// 13.10) — so when StartAll returns an error the Bot layer is already torn down
// and the caller only has to close the remaining subsystems and exit non-zero.
func (m *Manager) StartAll() error {
	errs := make([]error, len(m.ids))
	var wg sync.WaitGroup
	for i, id := range m.ids {
		idx, b := i, m.bots[id]
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[idx] = b.Start()
		}()
	}
	wg.Wait()

	var first error
	for i, err := range errs {
		if err == nil {
			continue
		}
		if first == nil {
			first = err
			continue
		}
		// Not the returned cause, but still worth naming: several Apps may have
		// failed for different reasons.
		log.Printf("lark: %s additional startup failure: %v", m.cfg.LogTag(m.ids[i]), err)
	}
	if first != nil {
		m.rollback()
		return first
	}
	return nil
}

// rollback tears the Bot layer down after a failed StartAll using EXACTLY the
// graceful-shutdown ordering (requirements 9.9, 13.10). Sharing the ordering with
// the happy path is deliberate: one code path means the "all Apps stopped
// receiving before any counter is awaited" invariant cannot drift between the two
// situations.
func (m *Manager) rollback() {
	m.StopReceivingAll()
	m.WaitEventsZeroAll()
	m.Close()
}

// StopReceivingAll closes event admission and the WebSocket for every App, one
// App after another, WITHOUT waiting for any single App's event counter
// (requirement 9.9). Waiting here would serialize the drains and let one slow
// App's in-flight handler delay every other App's stop.
//
// It is idempotent (Bot.StopReceiving is), so calling it from both a rollback and
// a subsequent shutdown is safe.
//
// A Bot whose startup FAILED is skipped: its own failure path (failStartup) has
// already stopped it, so stopping it again here would make that App the only
// one stopped by two responsible parties (remediation requirement 2.2,
// invariant RI9). Skipping changes only the call count, never the outcome — the
// failed App's admission is closed and its WebSocket torn down either way. The
// skip is sound because every caller reaches this point after the failure path
// has finished: StartAll rolls back only once every Bot's Start has returned,
// and main's own callers (registration failure, SMTP bind failure, graceful
// shutdown) only ever see Bots that are still starting or already ready.
func (m *Manager) StopReceivingAll() {
	for _, id := range m.ids {
		b := m.bots[id]
		if b.startupFailed() {
			continue
		}
		b.StopReceiving()
	}
}

// StopReceivingCalls returns, per App_ID, how many times StopReceiving has been
// invoked on that App's Bot (Bot.StopReceivingCalls). It is an observation seam
// for the rollback assertions of remediation requirements 2.2 / 2.33 — in
// internal/lark and in cmd/bot alike, which is why it is exported — and plays no
// part in any decision. The map is a fresh copy holding every configured App.
func (m *Manager) StopReceivingCalls() map[string]int {
	out := make(map[string]int, len(m.ids))
	for _, id := range m.ids {
		out[id] = m.bots[id].StopReceivingCalls()
	}
	return out
}

// WaitEventsZeroAll blocks until EVERY App's admitted event handlers have
// finished. It must be called only after StopReceivingAll, otherwise a new event
// could be admitted while an earlier App is being awaited. Only once this returns
// may the caller continue to the SMTP, broadcast and database shutdown steps
// (requirement 9.9).
func (m *Manager) WaitEventsZeroAll() {
	for _, id := range m.ids {
		m.bots[id].WaitEventsZero()
	}
}

// Close releases what the Manager owns: the per-Bot resources, the fatal-error
// forwarders and the process-SHARED dedup cache (its janitor goroutine).
//
// It MUST run after WaitEventsZeroAll: a handler still in flight may be holding a
// dedup entry, and closing the cache underneath it would break the three-state
// dedup contract. Ordering it last among the Bot-layer steps is precisely why a
// Bot never closes the shared collaborators itself.
//
// Close is idempotent. It does not touch the pending-broadcast store: that store
// holds no goroutine, and broadcast finalization (BroadcastFinalized) may still
// arrive from a worker while the io layer drains its own broadcasts, which
// happens after this step.
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		for _, id := range m.ids {
			m.bots[id].Close()
		}
		// Release the forwarders first, then wait for them, so no goroutine is
		// still selecting on a Bot's error channel when we return.
		close(m.done)
		m.fwdWG.Wait()
		m.dedup.Close()
	})
}

// Errors returns the single process-wide fatal error channel. Exactly one value
// is ever delivered on it — the FIRST fatal WebSocket error from any App, tagged
// with that App's App_ID — so a reader can treat "a value arrived" as "trigger
// the one graceful exit" without any further deduplication (requirements 2.7,
// 2.13, 9.8).
func (m *Manager) Errors() <-chan error {
	return m.errCh
}

// Bot returns the Bot for appID. It exists so a caller (main, tests) can reach a
// single App's channel driver without exposing the map; the lookup is plain byte
// equality on the App_ID, with no case folding or trimming (invariant I8).
func (m *Manager) Bot(appID string) (*Bot, bool) {
	b, ok := m.bots[appID]
	return b, ok
}

// forwardFatal is ONE App's fan-in goroutine: it moves that Bot's fatal
// WebSocket errors onto the process-wide channel, tagged with the App_ID
// (requirement 9.8). It exits when Close releases done — a Bot's error channel is
// never closed, because a Bot cannot know when the process is finished with it.
func (m *Manager) forwardFatal(b *Bot) {
	defer m.fwdWG.Done()
	src := b.Errors()
	for {
		select {
		case <-m.done:
			return
		case err, ok := <-src:
			if !ok {
				return
			}
			m.deliverFatal(b.AppID(), err)
		}
	}
}

// deliverFatal publishes the FIRST fatal error and only logs every later one.
//
// fatalOne is what makes the graceful exit happen exactly once even when several
// Apps fail at the same moment, or when one App reports repeatedly while the exit
// is already in progress (requirements 2.13, 9.8). The send inside the Once can
// never block: errCh has capacity 1 and at most one send ever reaches it.
func (m *Manager) deliverFatal(appID string, err error) {
	delivered := false
	m.fatalOne.Do(func() {
		select {
		case m.errCh <- fmt.Errorf("lark: app %s fatal websocket error: %w", appID, err):
			delivered = true
		case <-m.done:
			// Shutdown already finished; nobody will read the channel again.
		}
	})
	if delivered {
		log.Printf("lark: %s fatal websocket error, triggering graceful shutdown: %v", m.cfg.LogTag(appID), err)
		return
	}
	log.Printf("lark: %s fatal websocket error (shutdown already triggered, ignored): %v", m.cfg.LogTag(appID), err)
}

// BroadcastFinalized implements io.BroadcastFinalizer: it drops the staging entry
// for (appID, requestID) so the broadcast stops counting against that App's
// pending capacity (requirements 10.14, 10.18).
//
// The removal is UNCONDITIONAL and idempotent, which is the whole contract: a
// worker calls this from a single defer at its exit, so it fires for a terminal
// state and for every defensive exit alike. Making the removal conditional on the
// status would leak an entry — and therefore permanently shrink that App's
// broadcast capacity — for exactly the exits that need it most. status is
// therefore accepted for interface fidelity and callers' logs, but deliberately
// takes part in no decision here.
func (m *Manager) BroadcastFinalized(appID, requestID, status string) {
	m.pendingBc.consume(appID, requestID)
}

// Compile-time proof that the Manager is a usable BroadcastFinalizer, so a
// signature drift in io shows up here rather than at the single injection point
// in main.
var _ appio.BroadcastFinalizer = (*Manager)(nil)
