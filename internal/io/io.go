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
// (HandleMail), exposes the domain/block domain operations, and orchestrates
// administrator broadcasts under a mutex gate with a single linearization point
// (StartBroadcast / runBroadcast / finalize). This file defines the struct and
// its context / lifecycle methods only.
//
// Multi-App: IO holds NO Sender and NO upload hook of its own. Every outbound
// path resolves its Sender / Uploader from the AppRegistry by App_ID
// (requirements 8.3, 10.5, 11.1, 11.2), so there is structurally no "global
// sender" that could deliver one App's mail through another App's credentials.
// The App_ID always comes from the connection / row that owns the work, never
// from user-supplied payload.
//
// Unlike the Telegram reference this is ported from, IO carries NO snowflake ID
// generator: Lark card callbacks use structured values rather than a
// 64-byte-limited callback token, so there is nothing to mint.
type IO struct {
	cfg *config.Config
	db  *db.DB

	// registry replaces the former single `sender` field and `UploadHTMLFunc`
	// hook. Mail delivery and broadcasting obtain their per-App Sender /
	// Uploader through it, keyed by App_ID (requirements 8.3, 10.5, 11.1, 11.2).
	// A lookup miss is the requirement 8.8 / 10.11 case ("no Sender registered
	// for this App_ID"): the caller skips that group / rejects that broadcast and
	// logs an error — it never falls back to another App's Sender.
	//
	// It is populated during startup, strictly before the first WebSocket
	// connection and before the SMTP listener accepts anything (requirements
	// 9.5, 11.1), and is read-only afterwards.
	registry *AppRegistry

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
	// done-vs-interrupted.
	//
	// The gate stays a SINGLE PROCESS-WIDE gate and is deliberately NOT split
	// per App: it exists to make shutdown's "no broadcast starts after the gate
	// closes" decision atomic for the whole process, and a per-App gate would
	// multiply the linearization points without changing any observable
	// behaviour. Per-App isolation lives in the data (App_ID keyed rows, per-App
	// Sender, per-App pending capacity), not in this gate.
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

	// bcFinalizer is the terminal-state callback the channel layer uses to drop
	// the corresponding pending-broadcast staging entry so it stops counting
	// against that App's capacity (requirements 10.14, 10.18). It may be nil
	// (no channel layer wired, e.g. in io-only tests), so every call site must
	// nil-check. It is injected once during startup, before any broadcast worker
	// can exist, hence a plain field with no lock.
	bcFinalizer BroadcastFinalizer

	// domainMu guards domainUser, the in-memory domain -> Owner routing map
	// loaded at startup by Init (requirements 4.9, 11.8). Routing and domain
	// operations read / mutate it under this RWMutex.
	domainMu   sync.RWMutex
	domainUser map[string]Owner

	// domainWriteMu serializes the entire "DB mutation + in-memory map mutation"
	// sequence for Bind/BindDefault/RemoveDomain so the routing map and the DB
	// can never diverge (no ghost routes, no lost deliveries — P1-2). It is a
	// separate lock from domainMu: readers (lookupDomainOwner) still take only
	// domainMu.RLock and are never blocked by an in-flight domain write except
	// for the brief map-update critical section that write holds on domainMu.
	domainWriteMu sync.Mutex

	// blockCache memoizes the per-user block lists (sender / domain / receiver)
	// so HandleMail's hot-path block filtering does not hit the DB for every
	// message. Entries are keyed by (App_ID, category, open_id) — the key
	// carries the App_ID so two Apps' identically-named users can never share a
	// block list (requirement 12.2) — and hold the DB-ordered []string; Block /
	// RemoveBlock writes invalidate the affected key so the next read reloads.
	// The UI-facing GetBlocked* readers and the best-effort HandleMail
	// block-filter helpers share this one cache (they differ only in how a DB
	// error on a cache miss is handled — requirement 6.7). It is thread-safe
	// internally. A concurrent double-LOAD on a miss is still benign (both loads
	// produce the same list), but a stale list read just before a concurrent
	// invalidate must never be written back: the generation guard below
	// (blockCacheMu/blockGen) prevents that stale-fill race (P1-3).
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

// Owner is the User_Key of a domain binding: a user is identified by the PAIR
// (App_ID, open_id), never by open_id alone (requirement 4.9). It is the value
// type of the in-memory routing map and the grouping key of mail delivery, so
// the same open_id string under two different App_IDs is two distinct owners
// with separate domains, block lists and language preference.
//
// Both fields are compared byte-for-byte: no case folding, no trimming
// (requirement 4.14). Being a comparable all-string struct, Owner works as a map
// key and can be compared with ==.
type Owner struct {
	AppID  string
	LarkID string
}

// BroadcastFinalizer lets the channel layer drop the staging entry for a
// (App_ID, request_id) so it stops counting against that App's pending-broadcast
// capacity (requirements 10.14, 10.18).
//
// Call contract: a defer at the top of runBroadcast invokes it as the worker
// exits, so every ACCEPTED broadcast triggers EXACTLY ONE call — including the
// two defensive exits that never reach finalize (MarkBroadcastRunning failing,
// and the conditional terminal update affecting 0 rows). status is the terminal
// state this worker reached, or the empty string when no terminal state was
// reached; the entry MUST be removed in that case too, otherwise the capacity
// leaks. Implementations (lark.Manager) must therefore be idempotent: the removal
// is unconditional.
type BroadcastFinalizer interface {
	BroadcastFinalized(appID, requestID, status string)
}

// NewWithRegistry constructs an IO with its configuration, database and App
// registry. It replaces the former New: the registry is a construction-time
// dependency precisely so that no IO can exist without a way to resolve a
// per-App Sender (requirements 8.3, 11.1).
//
// The registry may still be EMPTY at this point — startup order is
// NewWithRegistry -> SetContexts -> Init -> SetBroadcastFinalizer -> Register
// every App -> start receiving — because the runtimes are built by the channel
// layer, which needs this IO as its core. All registrations complete before the
// first WebSocket connection and before the SMTP listener accepts anything
// (requirements 9.5, 11.1).
//
// A nil reg is replaced by an empty registry so lookups degrade to the "no
// Sender for this App_ID" path (requirements 8.8, 10.11) instead of panicking.
// The in-memory domain map is allocated empty here and populated by Init.
func NewWithRegistry(cfg *config.Config, database *db.DB, reg *AppRegistry) *IO {
	if reg == nil {
		reg = NewAppRegistry()
	}
	return &IO{
		cfg:        cfg,
		db:         database,
		registry:   reg,
		domainUser: make(map[string]Owner),
		blockCache: lrucache.New(blockCacheMaxKeys),
	}
}

// Registry returns the App registry this IO resolves Senders / Uploaders from.
// It is exposed so the startup sequence can register the per-App runtimes
// through the very same instance the core uses, and so tests can register fakes.
// It is never nil.
func (o *IO) Registry() *AppRegistry {
	return o.registry
}

// SetBroadcastFinalizer injects the terminal-state callback used to release
// pending-broadcast staging entries (requirements 10.14, 10.18). It is called
// once during startup — after the channel-layer Manager exists and before any
// broadcast can be accepted — so no synchronization is required: the write
// happens-before any broadcast worker goroutine that later reads it.
func (o *IO) SetBroadcastFinalizer(f BroadcastFinalizer) {
	o.bcFinalizer = f
}

// SetContexts stores the application context and derives the mail and broadcast
// contexts from it (design context tree: appCtx ⊃ {mailCtx, bcCtx}). It is
// called once during startup, before Init and before any mail / broadcast
// goroutine runs. mailCtx is cancelled by CancelMail (the SMTP hard-close path);
// bcCtx is cancelled by StopBroadcasts to make in-flight sends stop sooner.
//
// DEADLINES LIVE ONLY AT THE INNERMOST LEVEL (requirement 8.12). Neither
// mailCtx nor bcCtx carries a deadline — nor does the per-mail lifecycle context
// HandleMail derives from mailCtx. All three exist purely to propagate
// cancellation. The ONLY deadline is on each (App_ID, open_id) delivery group's
// own groupCtx, derived with context.WithTimeout per group. Consequently "one
// group burning its whole per-user budget" is structurally unrelated to how much
// budget the other groups have left, while cancelling mailCtx still cascades
// through the lifecycle context to every group that has not finished.
func (o *IO) SetContexts(appCtx context.Context) {
	o.appCtx = appCtx
	o.mailCtx, o.mailCancel = context.WithCancel(appCtx)
	o.bcCtx, o.bcCancel = context.WithCancel(appCtx)
}

// Init loads the domain -> Owner routing map into memory (requirements 4.9,
// 11.8) so inbound-mail routing resolves recipients without a per-message DB
// query. It reads EVERY binding via db.SelectAllDomainUser — including rows
// owned by an Orphan_App_ID (an App_ID present in the database but absent from
// the current configuration) — so mail for an orphaned domain resolves to a
// known owner and is reported as such, rather than looking like an unbound
// domain (requirement 5.10). It then atomically replaces the in-memory map.
//
// Init runs at startup after SetContexts; a DB read failure is returned so
// startup aborts with a non-zero exit code WITHOUT ever listening on SMTP
// (requirement 4.12).
func (o *IO) Init(ctx context.Context) error {
	bindings, err := o.db.SelectAllDomainUser(ctx)
	if err != nil {
		return fmt.Errorf("io: load domain map: %w", err)
	}
	m := make(map[string]Owner, len(bindings))
	for _, b := range bindings {
		m[b.Domain] = Owner{AppID: b.AppID, LarkID: b.LarkID}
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

// CancelMail cancels the mail context, signalling in-flight HandleMail work to
// stop. It is invoked by the shutdown sequence when the SMTP hard-close path is
// taken. Cancelling mailCtx does not affect bcCtx (its sibling under appCtx);
// it does cascade to every in-flight delivery group. It is safe to call before
// SetContexts (nil-guarded no-op).
func (o *IO) CancelMail() {
	if o.mailCancel != nil {
		o.mailCancel()
	}
}

// StopBroadcasts closes the broadcast mutex gate, cancels in-flight sends, waits
// for every broadcast worker to exit, and returns their aggregated finalize
// errors via errors.Join (requirements 13.6, 13.10). It closes the ONE
// process-wide gate, so it covers the workers of all Apps at once.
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
// error is ignored so callers need not guard at the call site.
func (o *IO) recordBcErr(err error) {
	if err == nil {
		return
	}
	o.bcErrMu.Lock()
	o.bcErrs = append(o.bcErrs, err)
	o.bcErrMu.Unlock()
}

// NOTE: StartBroadcast, runBroadcast, finalize and the terminal-state exit
// (terminal log + terminal notification + staging removal via bcFinalizer) live
// in broadcast.go. They build on the bc* fields, bcFinalizer and recordBcErr
// defined above.
