package io

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/normalize"
)

// This file implements the domain and block "domain operations".
//
// These methods return results / errors and NEVER send UI messages: the channel
// layer renders success / error toasts and cards. DB errors propagate up (they
// are not swallowed) so the channel layer can surface a failure and avoid
// showing a false success (requirements 6.11, 7.8).
//
// EVERY user-scoped operation here takes the App_ID as its first identity
// argument. The pair (App_ID, open_id) — Owner / User_Key — is the ONLY identity
// the data layer accepts (requirements 6.1, 12.1): the same open_id under two
// different App_IDs is two different users with independent domains, block lists
// and language preference. The App_ID always comes from the connection that
// received the event, never from card values, form values or menu keys
// (requirement 6.2 is enforced by the channel layer; this layer simply never
// offers an open_id-only entry point).
//
// The three block lists are memoized behind IO.blockCache (an invalidatable
// LRU) keyed by (App_ID, category, open_id), so two Apps' identically-named
// users can never share a cached list (requirements 12.2, 12.3). Two readers
// share it:
//   - GetBlocked{Senders,Domains,Receivers}: the UI-facing "authoritative read".
//     A DB error on a cache miss PROPAGATES so the channel layer shows an error.
//   - blockedSenders/blockedDomains/blockedReceivers (handle.go): the best-effort
//     HandleMail filter. A DB error is tolerated as an empty set plus a log so a
//     broken block query never fails mail delivery.
// Block / RemoveBlock writes invalidate the affected cache key so the next read
// reloads from the DB.

// blockCacheMaxKeys bounds the block-list LRU. Keys are
// "<App_ID>\x1f<category>\x1f<open_id>", so with three categories this
// comfortably covers on the order of a thousand distinct users (summed across
// Apps) before the least-recently-used user's lists are evicted (and simply
// reloaded on demand). It must be > 0: lrucache.New wraps a hashicorp LRU that
// requires a positive size. It is deliberately NOT scaled per App: the bound is
// a process-wide memory budget, and eviction only ever costs a reload.
const blockCacheMaxKeys = 4096

// blockCacheKeySep separates the three components of a block-cache key. U+001F
// (UNIT SEPARATOR) can appear in neither a valid App_ID (requirement 2.1 shape)
// nor an open_id nor a category, so no two distinct triples can ever collapse
// onto the same key — which is what keeps one App's list out of another App's
// slot (requirement 12.2).
const blockCacheKeySep = "\x1f"

var (
	// ErrInvalidDomain is returned by Bind / RemoveDomain when the supplied
	// domain cannot be normalized (requirements 6.6, 7.7). The channel layer
	// tests for it with errors.Is to render "域名格式无效" without writing
	// anything to the DB and without touching the in-memory routing map.
	ErrInvalidDomain = errors.New("io: invalid domain format")

	// ErrInvalidTarget is returned by the Block / RemoveBlock methods when the
	// block target cannot be normalized. The channel layer tests for it with
	// errors.Is to render a format error without writing anything.
	ErrInvalidTarget = errors.New("io: invalid block target format")

	// ErrDefaultDomainUnavailable is the domain-level expression of
	// db.ErrNoDefaultDomainAvailable: every one of the bounded candidate
	// generations collided with an existing domain, so no default domain could be
	// allocated (requirements 6.8, 6.12). The DB is left exactly as it was and
	// the routing map is untouched. The underlying db error stays wrapped, so
	// errors.Is matches both sentinels.
	ErrDefaultDomainUnavailable = errors.New("io: default domain temporarily unavailable")

	// ErrAppNotConfigured is returned when the supplied App_ID is absent from the
	// current configuration / App_Registry (requirements 8.8, 10.11). On this
	// path nothing is read or written: an App that is not configured has no
	// default_mail_domain to allocate under and no Sender to deliver through, and
	// falling back to another App's configuration is never acceptable. It is
	// defensive here — the normal path passes the Bot's own App_ID.
	ErrAppNotConfigured = errors.New("io: app not configured")

	// ErrDomainOwnershipMismatch is the domain-level expression of the database
	// refusing a default_domain row whose (domain, app_id, lark_id) triple does
	// not match the domain_user row it points at (requirement 6.14, enforced by
	// the composite foreign key of requirement 4.3). It is unreachable on the
	// normal path — db.BindDefaultDomainTx writes the identical triple — so it
	// exists so that such a violation surfaces as a NAMED failure instead of an
	// anonymous constraint error, and never as a success receipt. The underlying
	// error stays wrapped.
	ErrDomainOwnershipMismatch = errors.New("io: default domain ownership mismatch")
)

// --- Domain operations (requirements 6.1-6.14, 7.1-7.8) ---

// Bind normalizes rawDomain and binds it to the User_Key (appID, larkID),
// writing the DB FIRST and only mirroring into the in-memory routing map on DB
// success (requirement 6.3). It returns the normalized domain for the channel
// layer's success message (which also shows the App's own mail_domain as the MX
// hint — requirement 6.9).
//
// On a normalization failure it returns ErrInvalidDomain and writes nothing
// (requirement 6.6). If the domain is already bound to any OTHER User_Key —
// including the same open_id under a different App_ID — db.InsertDomain's
// db.ErrDomainBoundToOther is propagated (wrapped, so errors.Is still matches)
// so the channel layer can show "unavailable" without disclosing the occupant
// (requirement 6.5); re-binding one's own domain is an idempotent success
// (requirement 6.4). Any other DB error is propagated WITH the App_ID in the
// message so no success is shown (requirement 6.11). Because the in-memory map
// is updated only after a successful insert, a failed bind leaves routing state
// untouched (requirement 13.2).
//
// The DB insert and the in-memory map update run together under domainWriteMu,
// so the two steps are a single serialized sequence with respect to other
// domain writers (BindDefault/RemoveDomain): a concurrent unbind can never
// interleave between them to leave a ghost route or a lost delivery (P1-2).
func (o *IO) Bind(ctx context.Context, appID, larkID, rawDomain string) (string, error) {
	domain, err := normalize.Domain(rawDomain)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidDomain, err)
	}
	// Serialize the whole "DB change + map change" under domainWriteMu (P1-2).
	// Normalization above and its invalid-input early return need no lock (no
	// DB/map work happens on invalid input).
	o.domainWriteMu.Lock()
	defer o.domainWriteMu.Unlock()
	// DB first (requirement 6.3). InsertDomain is idempotent for the same
	// User_Key and returns db.ErrDomainBoundToOther for any cross-User_Key
	// collision. requireAppID inside the db layer rejects a malformed App_ID
	// before any SQL runs (requirement 4.11).
	if err := o.db.InsertDomain(ctx, domain, appID, larkID); err != nil {
		return "", fmt.Errorf("io: bind domain for app %s: %w", appID, err)
	}
	o.domainMu.Lock()
	o.domainUser[domain] = Owner{AppID: appID, LarkID: larkID}
	o.domainMu.Unlock()
	return domain, nil
}

// BindDefault runs the "quick start" flow for the User_Key (appID, larkID): it
// delegates to db.BindDefaultDomainTx (which atomically generates and persists a
// "<random>.<default_mail_domain>" default, returning the same domain for
// concurrent callers of the same User_Key) and, on success, mirrors the returned
// domain into the in-memory routing map. It returns the bound domain
// (requirement 6.7). Any DB error is propagated and the map is left untouched.
//
// The allocation parent comes from cfg.App(appID).DefaultMailDomain — this App's
// own default_mail_domain (requirement 6.7), never another App's and never
// mail_domain, which is only the MX target / SMTP greeting host (requirements
// 1.4, 1.5). An App_ID absent from the configuration therefore has nothing to
// allocate under and returns ErrAppNotConfigured before any DB work; this is
// defensive, since the normal path passes the Bot's own App_ID.
//
// Error translation (both keep the underlying db error wrapped):
//   - db.ErrNoDefaultDomainAvailable -> ErrDefaultDomainUnavailable
//     (requirement 6.12)
//   - a composite-FK rejection of the (domain, app_id, lark_id) triple ->
//     ErrDomainOwnershipMismatch (requirement 6.14)
//
// The DB transaction and the map mirror run together under domainWriteMu, so
// the "DB change + map change" sequence is serialized against other domain
// writers and the two can never diverge (P1-2).
func (o *IO) BindDefault(ctx context.Context, appID, larkID string) (string, error) {
	// Resolve the App's allocation parent BEFORE taking any lock: an unconfigured
	// App_ID must touch neither the DB nor the routing map.
	app, ok := o.cfg.App(appID)
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrAppNotConfigured, appID)
	}
	// Serialize the DB tx + map mirror under domainWriteMu (P1-2).
	o.domainWriteMu.Lock()
	defer o.domainWriteMu.Unlock()
	domain, err := o.db.BindDefaultDomainTx(ctx, appID, larkID, app.DefaultMailDomain)
	if err != nil {
		return "", classifyBindDefaultErr(appID, err)
	}
	o.domainMu.Lock()
	o.domainUser[domain] = Owner{AppID: appID, LarkID: larkID}
	o.domainMu.Unlock()
	return domain, nil
}

// classifyBindDefaultErr maps a db.BindDefaultDomainTx failure onto this
// package's sentinels and always carries the App_ID in the message
// (requirement 6.11). The original error is wrapped in every branch, so callers
// can match either the domain-level sentinel or the db-level cause.
func classifyBindDefaultErr(appID string, err error) error {
	switch {
	case errors.Is(err, db.ErrNoDefaultDomainAvailable):
		return fmt.Errorf("%w: app %s: %w", ErrDefaultDomainUnavailable, appID, err)
	case isForeignKeyViolation(err):
		return fmt.Errorf("%w: app %s: %w", ErrDomainOwnershipMismatch, appID, err)
	default:
		return fmt.Errorf("io: bind default domain for app %s: %w", appID, err)
	}
}

// isForeignKeyViolation reports whether err is SQLite's foreign-key constraint
// rejection. The db layer does not expose a sentinel for it (the constraint is
// declared in the schema, not raised by Go code), and this package deliberately
// does not import the SQLite driver, so the classification is by message. It is
// used ONLY to give requirement 6.14's unreachable-by-construction case a name:
// a false negative degrades to the generic wrapped error, never to a success.
func isForeignKeyViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "foreign key constraint")
}

// RemoveDomain normalizes rawDomain and removes the binding with a delete scoped
// to the full User_Key (appID, larkID), so a user can only unbind a domain that
// is theirs IN THIS App (requirements 7.1, 7.2, 7.3). The composite FK's
// ON DELETE CASCADE clears any matching default_domain row at the DB layer
// (requirement 7.5). On a successful delete (removed == true) the domain is
// removed from the in-memory routing map (requirement 7.4).
//
// A normalization failure returns ErrInvalidDomain with no write (requirement
// 7.7). removed is false (with a nil error) when nothing was deleted — the
// domain does not exist, belongs to another App_ID, or belongs to another
// open_id of this App — and the map is left untouched in that case; the caller's
// receipt must not disclose the owner (requirements 7.2, 7.3). DB errors
// propagate with the App_ID in the message (requirement 7.8).
//
// The DB delete and the in-memory map delete run together under domainWriteMu,
// so the "DB change + map change" sequence is serialized against other domain
// writers (Bind/BindDefault): a concurrent bind can never interleave between the
// delete and the map cleanup to resurrect a ghost route or drop a live one
// (P1-2).
func (o *IO) RemoveDomain(ctx context.Context, appID, larkID, rawDomain string) (bool, error) {
	domain, err := normalize.Domain(rawDomain)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidDomain, err)
	}
	// Serialize the whole "DB delete + map delete" under domainWriteMu (P1-2).
	// Normalization above and its invalid-input early return need no lock.
	o.domainWriteMu.Lock()
	defer o.domainWriteMu.Unlock()
	removed, err := o.db.DeleteDomainOwned(ctx, domain, appID, larkID)
	if err != nil {
		return false, fmt.Errorf("io: remove domain for app %s: %w", appID, err)
	}
	if removed {
		o.domainMu.Lock()
		delete(o.domainUser, domain)
		o.domainMu.Unlock()
	}
	return removed, nil
}

// GetUserDomains returns all domains bound to the User_Key (appID, larkID) in
// the DB's stable ascending order (requirement 6.10). Rows of another App_ID —
// including those of the same open_id under a different App — are never visible
// (requirements 12.1, 12.8). Errors propagate.
func (o *IO) GetUserDomains(ctx context.Context, appID, larkID string) ([]string, error) {
	return o.db.SelectUserDomains(ctx, appID, larkID)
}

// GetAllDomainCount returns the total number of domain bindings across every
// App_ID (whole-database stats, so it takes no App_ID). Errors propagate.
func (o *IO) GetAllDomainCount(ctx context.Context) (int, error) {
	return o.db.CountAllDomains(ctx)
}

// --- Block-list cache internals (requirements 12.2, 12.3) ---

// blockCategory identifies one of the three block lists for cache keying and
// DB dispatch.
type blockCategory string

const (
	catSender   blockCategory = "sender"
	catDomain   blockCategory = "domain"
	catReceiver blockCategory = "receiver"
)

// blockCacheKey builds the LRU key for (appID, category, larkID). The App_ID is
// part of the key — not a prefix bolted on by callers — so the same open_id
// under two App_IDs occupies two distinct slots and no read can ever observe
// another App's list (requirements 12.2, 12.3, 4.14: byte equality, no folding).
func blockCacheKey(appID string, cat blockCategory, larkID string) string {
	return appID + blockCacheKeySep + string(cat) + blockCacheKeySep + larkID
}

// selectBlock dispatches to the DB read for one block category of one User_Key.
func (o *IO) selectBlock(ctx context.Context, appID string, cat blockCategory, larkID string) ([]string, error) {
	switch cat {
	case catSender:
		return o.db.SelectUserBlockSender(ctx, appID, larkID)
	case catDomain:
		return o.db.SelectUserBlockDomain(ctx, appID, larkID)
	case catReceiver:
		return o.db.SelectUserBlockReceiver(ctx, appID, larkID)
	default:
		return nil, fmt.Errorf("io: invalid block category %q", cat)
	}
}

// blockGenSnapshot returns the current global block-cache generation counter
// under blockCacheMu (P1-3). A reader captures this BEFORE its DB read; fillBlockCache
// later compares against it and drops the fill if ANY invalidate has since bumped
// the counter. It is O(1) and takes no key: the single counter covers every key
// of every App.
func (o *IO) blockGenSnapshot() uint64 {
	o.blockCacheMu.Lock()
	defer o.blockCacheMu.Unlock()
	return o.blockGen
}

// fillBlockCache writes list into the block cache for (appID, cat, larkID) ONLY
// if the global generation counter still equals gen — the value the caller
// captured BEFORE its DB read (P1-3). A mismatch means SOME invalidate (of any
// key, of any App) ran in between, so the fill is dropped rather than write back
// a possibly-stale list. The generation check and the cache Set happen together
// under blockCacheMu, and invalidateBlockCache bumps the counter and deletes the
// key under the SAME lock, so the two outcomes are: a fill that WINS the race
// (sets before the invalidate deletes) is immediately undone by that invalidate's
// subsequent Delete — both take blockCacheMu; a fill that LOSES (the counter has
// already moved) is dropped by the check. Either way no stale entry can survive.
// It is a no-op when the cache is not configured.
//
// blockGen stays a SINGLE GLOBAL counter rather than one per App: it is a
// correctness guard, not an isolation mechanism (isolation lives in the key), and
// a cross-App false drop only costs one reload.
func (o *IO) fillBlockCache(appID string, cat blockCategory, larkID string, gen uint64, list []string) {
	if o.blockCache == nil {
		return
	}
	o.blockCacheMu.Lock()
	defer o.blockCacheMu.Unlock()
	if o.blockGen != gen {
		return // a concurrent invalidate bumped the counter: drop the fill.
	}
	o.blockCache.Set(blockCacheKey(appID, cat, larkID), list)
}

// loadBlockList returns the blocked targets for (appID, cat, larkID), consulting
// the LRU cache first and loading from the DB on a miss. A successful load
// (including an empty list) is cached so subsequent reads avoid the DB until the
// key is invalidated by a write. A DB error is returned to the caller WITHOUT
// caching, so the caller decides whether to propagate it (GetBlocked*, UI-facing)
// or tolerate it as empty (the HandleMail filter helpers).
//
// On a miss the global generation counter is captured BEFORE the DB read and the
// fill is gated on it via fillBlockCache, so a list read just before a concurrent
// invalidate can never be written back stale (P1-3). The freshly-loaded list is
// returned to the caller regardless — the guard governs only what gets cached,
// not the correctness of THIS read. A concurrent double-LOAD is still benign
// (both loads produce the same list).
func (o *IO) loadBlockList(ctx context.Context, appID string, cat blockCategory, larkID string) ([]string, error) {
	if o.blockCache != nil {
		if v, ok := o.blockCache.Get(blockCacheKey(appID, cat, larkID)); ok {
			if list, ok := v.([]string); ok {
				return list, nil
			}
		}
	}
	// Capture the global counter BEFORE the DB read so any concurrent invalidate
	// that bumps it is detected and this read's result is not cached stale (P1-3).
	gen := o.blockGenSnapshot()
	list, err := o.selectBlock(ctx, appID, cat, larkID)
	if err != nil {
		return nil, err
	}
	o.fillBlockCache(appID, cat, larkID, gen, list)
	return list, nil
}

// invalidateBlockCache bumps the global generation counter and drops the cached
// list for THAT ONE key (appID, cat, larkID) so the next read of it reloads from
// the DB. It is called after every successful Block / RemoveBlock write. Only the
// written key is deleted: another App's (or another user's) list is never
// discarded by a write it has nothing to do with (requirement 12.3).
//
// Bumping the single counter under blockCacheMu is what lets fillBlockCache
// detect a read-then-invalidate interleaving and drop the stale fill (P1-3):
// every invalidate advances the counter, so any concurrent read that captured an
// earlier value has its fill invalidated. The counter is monotonic and never
// reset, so a captured value can never coincidentally re-match after an
// intervening invalidate.
func (o *IO) invalidateBlockCache(appID string, cat blockCategory, larkID string) {
	o.blockCacheMu.Lock()
	defer o.blockCacheMu.Unlock()
	o.blockGen++
	if o.blockCache != nil {
		o.blockCache.Delete(blockCacheKey(appID, cat, larkID))
	}
}

// getBlockList is the UI-facing "authoritative read" backing GetBlocked*. Unlike
// the best-effort blockedX helpers it PROPAGATES a DB error. It returns a
// defensive copy so a caller mutating the slice cannot corrupt the cached value.
func (o *IO) getBlockList(ctx context.Context, appID string, cat blockCategory, larkID string) ([]string, error) {
	list, err := o.loadBlockList(ctx, appID, cat, larkID)
	if err != nil {
		return nil, err
	}
	return append([]string(nil), list...), nil
}

// --- Block operations (requirements 12.1, 12.2, 12.3, 12.6, 12.8) ---

// BlockSender normalizes rawTarget as an email address and idempotently blocks
// that sender for the User_Key (appID, larkID) (ON CONFLICT DO NOTHING in the
// DB), then invalidates that one block-cache key. It returns the normalized
// target for the channel layer's confirmation. A normalization failure returns
// ErrInvalidTarget with no write; DB errors propagate.
func (o *IO) BlockSender(ctx context.Context, appID, larkID, rawTarget string) (string, error) {
	target, err := normalize.Email(rawTarget)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	if err := o.db.InsertBlockSender(ctx, appID, larkID, target); err != nil {
		return "", err
	}
	o.invalidateBlockCache(appID, catSender, larkID)
	return target, nil
}

// BlockDomain normalizes rawTarget as a domain and idempotently blocks that
// sender domain for (appID, larkID), then invalidates the domain block cache key.
func (o *IO) BlockDomain(ctx context.Context, appID, larkID, rawTarget string) (string, error) {
	target, err := normalize.Domain(rawTarget)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	if err := o.db.InsertBlockDomain(ctx, appID, larkID, target); err != nil {
		return "", err
	}
	o.invalidateBlockCache(appID, catDomain, larkID)
	return target, nil
}

// BlockReceiver normalizes rawTarget as an email address and idempotently blocks
// that receiver for (appID, larkID), then invalidates the receiver block cache
// key.
func (o *IO) BlockReceiver(ctx context.Context, appID, larkID, rawTarget string) (string, error) {
	target, err := normalize.Email(rawTarget)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	if err := o.db.InsertBlockReceiver(ctx, appID, larkID, target); err != nil {
		return "", err
	}
	o.invalidateBlockCache(appID, catReceiver, larkID)
	return target, nil
}

// RemoveBlockSender normalizes rawTarget and removes the sender block with a
// delete scoped to the full User_Key, so one App's user can never unblock
// another App's entry (requirement 12.6), then invalidates that one cache key.
// removed reports whether a row was actually deleted. A normalization failure
// returns ErrInvalidTarget with no write; DB errors propagate.
func (o *IO) RemoveBlockSender(ctx context.Context, appID, larkID, rawTarget string) (bool, error) {
	target, err := normalize.Email(rawTarget)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	removed, err := o.db.DeleteBlockSenderOwned(ctx, appID, larkID, target)
	if err != nil {
		return false, err
	}
	o.invalidateBlockCache(appID, catSender, larkID)
	return removed, nil
}

// RemoveBlockDomain normalizes rawTarget as a domain and removes the domain block
// with a User_Key-scoped delete, then invalidates the domain block cache key.
func (o *IO) RemoveBlockDomain(ctx context.Context, appID, larkID, rawTarget string) (bool, error) {
	target, err := normalize.Domain(rawTarget)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	removed, err := o.db.DeleteBlockDomainOwned(ctx, appID, larkID, target)
	if err != nil {
		return false, err
	}
	o.invalidateBlockCache(appID, catDomain, larkID)
	return removed, nil
}

// RemoveBlockReceiver normalizes rawTarget as an email address and removes the
// receiver block with a User_Key-scoped delete, then invalidates the receiver
// block cache key.
func (o *IO) RemoveBlockReceiver(ctx context.Context, appID, larkID, rawTarget string) (bool, error) {
	target, err := normalize.Email(rawTarget)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	removed, err := o.db.DeleteBlockReceiverOwned(ctx, appID, larkID, target)
	if err != nil {
		return false, err
	}
	o.invalidateBlockCache(appID, catReceiver, larkID)
	return removed, nil
}

// GetBlockedSenders returns the blocked sender addresses of the User_Key
// (appID, larkID) in stable order (requirement 12.8), reading through the shared
// block cache. DB errors propagate (this is the UI-facing authoritative read).
func (o *IO) GetBlockedSenders(ctx context.Context, appID, larkID string) ([]string, error) {
	return o.getBlockList(ctx, appID, catSender, larkID)
}

// GetBlockedDomains returns the blocked sender domains of (appID, larkID) in
// stable order.
func (o *IO) GetBlockedDomains(ctx context.Context, appID, larkID string) ([]string, error) {
	return o.getBlockList(ctx, appID, catDomain, larkID)
}

// GetBlockedReceivers returns the blocked receiver addresses of (appID, larkID)
// in stable order.
func (o *IO) GetBlockedReceivers(ctx context.Context, appID, larkID string) ([]string, error) {
	return o.getBlockList(ctx, appID, catReceiver, larkID)
}
