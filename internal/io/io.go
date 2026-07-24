package io

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/lrucache"
)

// IO is the core business module. It routes and delivers inbound mail
// (HandleMail, task 10.2), exposes the domain/block domain operations
// (task 10.3), and orchestrates administrator broadcasts under a mutex gate with
// a single linearization point (StartBroadcast / runBroadcast / finalize, task
// 10.4). This file (task 10.1) defines the struct and its context / lifecycle
// methods only.
//
// Unlike the Telegram reference this is ported from, IO carries NO snowflake ID
// generator: Lark card callbacks use structured values rather than a
// 64-byte-limited callback token, so there is nothing to mint.
type IO struct {
	cfg *config.Config
	db  *db.DB

	// sender delivers outbound messages to the chat platform (requirement 15.1).
	// It is injected via SetSender before event dispatch / mail handling begins
	// (task 15) and is a plain field because that single injection
	// happens-before any goroutine (mail handler, broadcast worker) reads it.
	sender Sender

	// UploadHTMLFunc is the optional HTML upload hook (requirement 12.1). It is
	// nil when no upload endpoint is configured, in which case HandleMail
	// (task 10.2) simply omits the "view in browser" button. It takes a context
	// so the upload honors deadlines / cancellation, and returns the stored uuid.
	UploadHTMLFunc func(ctx context.Context, html string) (string, error)

	// --- context tree (design lifecycle: appCtx ⊃ {mailCtx, bcCtx}) ---
	// appCtx is stored by SetContexts; mailCtx and bcCtx are derived from it
	// there. They stay nil until SetContexts is called, so CancelMail and
	// StopBroadcasts guard against a nil cancel func.
	appCtx     context.Context
	mailCtx    context.Context
	mailCancel context.CancelFunc

	// --- broadcast mutex gate (requirements 13.6, 13.8, 13.10) ---
	// bcMu serializes StartBroadcast's "check !bcClosed + create job + Add" with
	// StopBroadcasts's "set bcClosed", eliminating the Add/Wait race; it is also
	// the single linearization point at which a worker's finalize decides
	// done-vs-interrupted (task 10.4).
	bcMu     sync.Mutex
	bcClosed bool
	bcCtx    context.Context
	bcCancel context.CancelFunc
	bcWG     sync.WaitGroup

	// bcErrMu INDEPENDENTLY guards bcErrs so multiple broadcast workers can
	// record their finalize errors concurrently without racing (requirement
	// 13.10). It is deliberately a separate lock from bcMu: recordBcErr must
	// never contend with the gate / linearization critical section.
	bcErrMu sync.Mutex
	bcErrs  []error

	// domainMu guards domainUser, the in-memory domain->owner routing map loaded
	// at startup by Init (requirement 11.8). Routing (task 10.2) and domain
	// operations (task 10.3) read / mutate it under this RWMutex.
	domainMu   sync.RWMutex
	domainUser map[string]string

	// domainWriteMu serializes the entire "DB mutation + in-memory map mutation"
	// sequence for Bind/BindDefault/RemoveDomain so the routing map and the DB
	// can never diverge (no ghost routes, no lost deliveries — P1-2). It is a
	// separate lock from domainMu: readers (lookupDomainOwner) still take only
	// domainMu.RLock and are never blocked by an in-flight domain write except
	// for the brief map-update critical section that write holds on domainMu.
	domainWriteMu sync.Mutex

	// blockCache memoizes the per-user block lists (sender / domain / receiver)
	// so HandleMail's hot-path block filtering does not hit the DB for every
	// message (task 10.3). Entries are keyed by "<category>:<larkID>" and hold
	// the DB-ordered []string; Block / RemoveBlock writes invalidate the
	// affected key so the next read reloads. The UI-facing GetBlocked* readers
	// and the best-effort HandleMail block-filter helpers share this one cache
	// (they differ only in how a DB error on a cache miss is handled —
	// requirement 6.7). It is thread-safe internally. A concurrent double-LOAD
	// on a miss is still benign (both loads produce the same list), but a stale
	// list read just before a concurrent invalidate must never be written back:
	// the generation guard below (blockCacheMu/blockGen) prevents that
	// stale-fill race (P1-3).
	blockCache *lrucache.Cache

	// blockCacheMu guards blockGen and orders any reader's cache fill against ALL
	// concurrent invalidations via one monotonic counter (P1-3). blockGen is a
	// single generation counter that invalidateBlockCache bumps under this lock on
	// EVERY invalidate (of any key). A reader captures the counter BEFORE its DB
	// read and fills the cache only if the counter is unchanged; ANY intervening
	// invalidate bumps it, so a fill racing an invalidate is dropped. This is
	// pessimistic across keys (an invalidate of one key can drop an unrelated
	// key's in-flight fill) but strictly correct and O(1) memory — no per-key map
	// and no reset, so a captured value can never coincidentally re-match after an
	// intervening invalidate. The cross-key pessimism is acceptable because block
	// mutations are infrequent relative to mail-delivery reads and a dropped fill
	// just means the next read reloads.
	blockCacheMu sync.Mutex
	blockGen     uint64
}

// New constructs an IO with its configuration and database dependencies. The
// context tree is established separately via SetContexts, and the Sender is
// injected via SetSender — both before mail handling / event dispatch begins
// (task 15 order: New -> SetContexts -> Init -> SetSender). The in-memory domain
// map is allocated empty here and populated by Init.
func New(cfg *config.Config, database *db.DB) *IO {
	return &IO{
		cfg:        cfg,
		db:         database,
		domainUser: make(map[string]string),
		blockCache: lrucache.New(blockCacheMaxKeys),
	}
}

// SetContexts stores the application context and derives the mail and broadcast
// contexts from it (design context tree: appCtx ⊃ {mailCtx, bcCtx}). It is
// called once during startup, before Init and before any mail / broadcast
// goroutine runs. mailCtx is cancelled by CancelMail (the SMTP hard-close path,
// task 15 step ②); bcCtx is cancelled by StopBroadcasts to make in-flight sends
// stop sooner (task 10.4 / step ③).
func (o *IO) SetContexts(appCtx context.Context) {
	o.appCtx = appCtx
	o.mailCtx, o.mailCancel = context.WithCancel(appCtx)
	o.bcCtx, o.bcCancel = context.WithCancel(appCtx)
}

// Init loads the domain->user routing map into memory (requirement 11.8) so
// inbound-mail routing (task 10.2) resolves recipients without a per-message DB
// query. It reads every binding via db.SelectAllDomainUser and atomically
// replaces the in-memory map under the write lock. Init runs at startup after
// SetContexts; a DB read failure is returned so startup can abort.
func (o *IO) Init(ctx context.Context) error {
	bindings, err := o.db.SelectAllDomainUser(ctx)
	if err != nil {
		return fmt.Errorf("io: load domain map: %w", err)
	}
	m := make(map[string]string, len(bindings))
	for _, b := range bindings {
		m[b.Domain] = b.LarkID
	}
	// Init runs at startup before any handler, so there is no contention here;
	// taking domainWriteMu around the replace nonetheless preserves the invariant
	// that EVERY routing-map mutation happens under domainWriteMu (P1-2).
	o.domainWriteMu.Lock()
	o.domainMu.Lock()
	o.domainUser = m
	o.domainMu.Unlock()
	o.domainWriteMu.Unlock()
	return nil
}

// SetSender injects the outbound message sender (requirement 15.1). It is called
// once before bot.Start (task 15), so no synchronization is required: the write
// happens-before any goroutine that later reads it.
func (o *IO) SetSender(s Sender) {
	o.sender = s
}

// CancelMail cancels the mail context, signalling in-flight HandleMail work to
// stop. It is invoked by the shutdown sequence when the SMTP hard-close path is
// taken (task 15 step ②). Cancelling mailCtx does not affect bcCtx (its sibling
// under appCtx). It is safe to call before SetContexts (nil-guarded no-op).
func (o *IO) CancelMail() {
	if o.mailCancel != nil {
		o.mailCancel()
	}
}

// StopBroadcasts closes the broadcast mutex gate, cancels in-flight sends, waits
// for every broadcast worker to exit, and returns their aggregated finalize
// errors via errors.Join (requirements 13.6, 13.10).
//
// Ordering follows the design exactly: take bcMu and set bcClosed FIRST (this is
// the same lock the worker's finalize uses to decide done-vs-interrupted, so a
// worker that has not yet reached its linearization point observes the gate
// closed and finalizes as interrupted), THEN cancel bcCtx (which only makes
// in-flight sends stop sooner — not a state decision), and finally Wait OUTSIDE
// the lock so workers can take bcMu inside finalize.
//
// It is safe to call when no broadcasts ever ran: bcWG is zero, so Wait returns
// immediately and errors.Join(nil...) returns nil. The bcCancel nil-guard makes
// it safe even if SetContexts was never called.
func (o *IO) StopBroadcasts() error {
	o.bcMu.Lock()
	o.bcClosed = true
	o.bcMu.Unlock()

	if o.bcCancel != nil {
		o.bcCancel()
	}

	o.bcWG.Wait()

	o.bcErrMu.Lock()
	defer o.bcErrMu.Unlock()
	return errors.Join(o.bcErrs...)
}

// recordBcErr appends a broadcast worker error to the aggregation slice under the
// independent bcErrMu, so concurrent workers can record errors without a data
// race (requirement 13.10). StopBroadcasts joins these via errors.Join. A nil
// error is ignored so callers need not guard at the call site. It is used by
// task 10.4's runBroadcast / finalize.
func (o *IO) recordBcErr(err error) {
	if err == nil {
		return
	}
	o.bcErrMu.Lock()
	o.bcErrs = append(o.bcErrs, err)
	o.bcErrMu.Unlock()
}

// NOTE: StartBroadcast, runBroadcast, and finalize — the broadcast task group,
// its single linearization point, and the pending->running conditional-transition
// send gate — are implemented in task 10.4. They build on the bc* fields and
// recordBcErr defined above and are intentionally omitted here.
