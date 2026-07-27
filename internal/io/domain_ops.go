package io

import (
	"context"
	"fmt"

	"lark-forsaken-mail/internal/normalize"
)

// This file implements the domain and block "domain operations" (task 10.3).
//
// These methods return results / errors and NEVER send UI messages: the channel
// layer (task 14) renders success / error toasts and cards. DB errors propagate
// up (they are not swallowed) so the channel layer can surface a failure and
// avoid showing a false success (requirement 3.8).
//
// The three block lists are memoized behind IO.blockCache (an invalidatable
// LRU). Two readers share it:
//   - GetBlocked{Senders,Domains,Receivers}: the UI-facing "authoritative read".
//     A DB error on a cache miss PROPAGATES so the channel layer shows an error.
//   - blockedSenders/blockedDomains/blockedReceivers (handle.go): the best-effort
//     HandleMail filter. A DB error is tolerated as an empty set plus a log so a
//     broken block query never fails mail delivery (requirement 6.7).
// Block / RemoveBlock writes invalidate the affected cache key so the next read
// reloads from the DB.

// blockCacheMaxKeys bounds the block-list LRU. Keys are "<category>:<larkID>",
// so with three categories this comfortably covers on the order of a thousand
// distinct users before the least-recently-used user's lists are evicted (and
// simply reloaded on demand). It must be > 0: lrucache.New wraps a hashicorp LRU
// that requires a positive size.
const blockCacheMaxKeys = 4096

// ErrInvalidDomain is returned by Bind / RemoveDomain when the supplied domain
// cannot be normalized (requirement 3.2). The channel layer tests for it with
// errors.Is to render "域名格式无效" without writing anything to the DB.
var ErrInvalidDomain = fmt.Errorf("io: invalid domain format")

// ErrInvalidTarget is returned by the Block / RemoveBlock methods when the block
// target cannot be normalized (requirement 6.5). The channel layer tests for it
// with errors.Is to render a format error without writing anything.
var ErrInvalidTarget = fmt.Errorf("io: invalid block target format")

// --- Domain operations (requirements 3.1-3.8, 17.3) ---

// Bind normalizes rawDomain and binds it to larkID, writing the DB FIRST and
// only mirroring into the in-memory routing map on DB success (requirement 3.1).
// It returns the normalized domain for the channel layer's success message
// (which also shows the MX hint — requirement 3.7).
//
// On a normalization failure it returns ErrInvalidDomain and writes nothing
// (requirement 3.2). If the domain is already bound to a different user,
// db.InsertDomain's db.ErrDomainBoundToOther is propagated unchanged so the
// channel layer can show "unavailable" (requirement 3.3); any other DB error is
// propagated too so no success is shown (requirement 3.8). Because the in-memory
// map is updated only after a successful insert, a failed bind leaves routing
// state untouched.
//
// The DB insert and the in-memory map update run together under domainWriteMu,
// so the two steps are a single serialized sequence with respect to other
// domain writers (BindDefault/RemoveDomain): a concurrent unbind can never
// interleave between them to leave a ghost route or a lost delivery (P1-2).
func (o *IO) Bind(ctx context.Context, larkID, rawDomain string) (string, error) {
	domain, err := normalize.Domain(rawDomain)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidDomain, err)
	}
	// Serialize the whole "DB change + map change" under domainWriteMu (P1-2).
	// Normalization above and its invalid-input early return need no lock (no
	// DB/map work happens on invalid input).
	o.domainWriteMu.Lock()
	defer o.domainWriteMu.Unlock()
	// DB first (requirement 3.1). InsertDomain is idempotent for the same owner
	// and returns db.ErrDomainBoundToOther for a cross-user collision.
	if err := o.db.InsertDomain(ctx, domain, larkID); err != nil {
		return "", err
	}
	o.domainMu.Lock()
	o.domainUser[domain] = larkID
	o.domainMu.Unlock()
	return domain, nil
}

// BindDefault runs the "quick start" flow: it delegates to
// db.BindDefaultDomainTx (which atomically generates and persists a
// "<random>.<default_mail_domain>" default, returning the same domain for
// concurrent callers) and, on success, mirrors the returned domain into the
// in-memory routing map. It returns the bound domain (requirement 3.5). Any DB
// error is propagated and the map is left untouched.
//
// Allocation uses cfg.DefaultMailDomain (e.g. "example.com"), never
// cfg.MailDomain (e.g. "mx.example.com"): mail_domain is only the MX target /
// SMTP greeting host, so allocating under it would hand out addresses on the
// mail host itself instead of the domain reserved for user allocation.
//
// The DB transaction and the map mirror run together under domainWriteMu, so
// the "DB change + map change" sequence is serialized against other domain
// writers and the two can never diverge (P1-2).
func (o *IO) BindDefault(ctx context.Context, larkID string) (string, error) {
	// Serialize the DB tx + map mirror under domainWriteMu (P1-2).
	o.domainWriteMu.Lock()
	defer o.domainWriteMu.Unlock()
	domain, err := o.db.BindDefaultDomainTx(ctx, larkID, o.cfg.DefaultMailDomain)
	if err != nil {
		return "", err
	}
	o.domainMu.Lock()
	o.domainUser[domain] = larkID
	o.domainMu.Unlock()
	return domain, nil
}

// RemoveDomain normalizes rawDomain and removes the (domain, larkID) binding
// with an ownership-scoped delete, so a user can only unbind their own domain
// (requirements 3.4, 17.3). The FK ON DELETE CASCADE clears any matching
// default_domain row at the DB layer. On a successful delete (removed == true)
// the domain is removed from the in-memory routing map.
//
// A normalization failure returns ErrInvalidDomain with no write. removed is
// false (with a nil error) when nothing was deleted — the domain did not exist
// or was not owned by larkID — and the map is left untouched in that case.
//
// The DB delete and the in-memory map delete run together under domainWriteMu,
// so the "DB change + map change" sequence is serialized against other domain
// writers (Bind/BindDefault): a concurrent bind can never interleave between the
// delete and the map cleanup to resurrect a ghost route or drop a live one
// (P1-2).
func (o *IO) RemoveDomain(ctx context.Context, larkID, rawDomain string) (bool, error) {
	domain, err := normalize.Domain(rawDomain)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidDomain, err)
	}
	// Serialize the whole "DB delete + map delete" under domainWriteMu (P1-2).
	// Normalization above and its invalid-input early return need no lock.
	o.domainWriteMu.Lock()
	defer o.domainWriteMu.Unlock()
	removed, err := o.db.DeleteDomainOwned(ctx, domain, larkID)
	if err != nil {
		return false, err
	}
	if removed {
		o.domainMu.Lock()
		delete(o.domainUser, domain)
		o.domainMu.Unlock()
	}
	return removed, nil
}

// GetUserDomains returns all domains bound to larkID in the DB's stable order
// (requirements 3.6, 18.3). Errors propagate (requirement 3.8).
func (o *IO) GetUserDomains(ctx context.Context, larkID string) ([]string, error) {
	return o.db.SelectUserDomains(ctx, larkID)
}

// GetAllDomainCount returns the total number of domain bindings (for stats).
// Errors propagate.
func (o *IO) GetAllDomainCount(ctx context.Context) (int, error) {
	return o.db.CountAllDomains(ctx)
}

// --- Block-list cache internals (requirements 6.6, 6.7) ---

// blockCategory identifies one of the three block lists for cache keying and
// DB dispatch.
type blockCategory string

const (
	catSender   blockCategory = "sender"
	catDomain   blockCategory = "domain"
	catReceiver blockCategory = "receiver"
)

// blockCacheKey builds the LRU key for (category, larkID). The category prefix
// keeps the three lists for one user in distinct, non-colliding slots.
func blockCacheKey(cat blockCategory, larkID string) string {
	return string(cat) + ":" + larkID
}

// selectBlock dispatches to the DB read for one block category.
func (o *IO) selectBlock(ctx context.Context, cat blockCategory, larkID string) ([]string, error) {
	switch cat {
	case catSender:
		return o.db.SelectUserBlockSender(ctx, larkID)
	case catDomain:
		return o.db.SelectUserBlockDomain(ctx, larkID)
	case catReceiver:
		return o.db.SelectUserBlockReceiver(ctx, larkID)
	default:
		return nil, fmt.Errorf("io: invalid block category %q", cat)
	}
}

// blockGenSnapshot returns the current global block-cache generation counter
// under blockCacheMu (P1-3). A reader captures this BEFORE its DB read; fillBlockCache
// later compares against it and drops the fill if ANY invalidate has since bumped
// the counter. It is O(1) and takes no key: the single counter covers every key.
func (o *IO) blockGenSnapshot() uint64 {
	o.blockCacheMu.Lock()
	defer o.blockCacheMu.Unlock()
	return o.blockGen
}

// fillBlockCache writes list into the block cache for key ONLY if the global
// generation counter still equals gen — the value the caller captured BEFORE its
// DB read (P1-3). A mismatch means SOME invalidate (of any key) ran in between,
// so the fill is dropped rather than write back a possibly-stale list. The
// generation check and the cache Set happen together under blockCacheMu, and
// invalidateBlockCache bumps the counter and deletes the key under the SAME lock,
// so the two outcomes are: a fill that WINS the race (sets before the invalidate
// deletes) is immediately undone by that invalidate's subsequent Delete — both
// take blockCacheMu; a fill that LOSES (the counter has already moved) is
// dropped by the check. Either way no stale entry can survive. It is a no-op
// when the cache is not configured.
func (o *IO) fillBlockCache(key string, gen uint64, list []string) {
	if o.blockCache == nil {
		return
	}
	o.blockCacheMu.Lock()
	defer o.blockCacheMu.Unlock()
	if o.blockGen != gen {
		return // a concurrent invalidate bumped the counter: drop the fill.
	}
	o.blockCache.Set(key, list)
}

// loadBlockList returns the blocked targets for (cat, larkID), consulting the
// LRU cache first and loading from the DB on a miss. A successful load (including
// an empty list) is cached so subsequent reads avoid the DB until the key is
// invalidated by a write. A DB error is returned to the caller WITHOUT caching,
// so the caller decides whether to propagate it (GetBlocked*, UI-facing) or
// tolerate it as empty (the HandleMail filter helpers, requirement 6.7).
//
// On a miss the global generation counter is captured BEFORE the DB read and the
// fill is gated on it via fillBlockCache, so a list read just before a concurrent
// invalidate can never be written back stale (P1-3). The freshly-loaded list is
// returned to the caller regardless — the guard governs only what gets cached,
// not the correctness of THIS read. A concurrent double-LOAD is still benign
// (both loads produce the same list).
func (o *IO) loadBlockList(ctx context.Context, cat blockCategory, larkID string) ([]string, error) {
	key := blockCacheKey(cat, larkID)
	if o.blockCache != nil {
		if v, ok := o.blockCache.Get(key); ok {
			if list, ok := v.([]string); ok {
				return list, nil
			}
		}
	}
	// Capture the global counter BEFORE the DB read so any concurrent invalidate
	// that bumps it is detected and this read's result is not cached stale (P1-3).
	gen := o.blockGenSnapshot()
	list, err := o.selectBlock(ctx, cat, larkID)
	if err != nil {
		return nil, err
	}
	o.fillBlockCache(key, gen, list)
	return list, nil
}

// invalidateBlockCache bumps the global generation counter and drops the cached
// list for (cat, larkID) so the next read reloads from the DB. It is called after
// every successful Block / RemoveBlock write. Bumping the single counter under
// blockCacheMu is what lets fillBlockCache detect a read-then-invalidate
// interleaving and drop the stale fill (P1-3): every invalidate advances the
// counter, so any concurrent read that captured an earlier value has its fill
// invalidated. The counter is monotonic and never reset, so a captured value can
// never coincidentally re-match after an intervening invalidate.
func (o *IO) invalidateBlockCache(cat blockCategory, larkID string) {
	key := blockCacheKey(cat, larkID)
	o.blockCacheMu.Lock()
	defer o.blockCacheMu.Unlock()
	o.blockGen++
	if o.blockCache != nil {
		o.blockCache.Delete(key)
	}
}

// getBlockList is the UI-facing "authoritative read" backing GetBlocked*. Unlike
// the best-effort blockedX helpers it PROPAGATES a DB error (requirement 6.6 vs
// 6.7). It returns a defensive copy so a caller mutating the slice cannot corrupt
// the cached value.
func (o *IO) getBlockList(ctx context.Context, cat blockCategory, larkID string) ([]string, error) {
	list, err := o.loadBlockList(ctx, cat, larkID)
	if err != nil {
		return nil, err
	}
	return append([]string(nil), list...), nil
}

// --- Block operations (requirements 6.2-6.6, 17.3) ---

// BlockSender normalizes rawTarget as an email address and idempotently blocks
// that sender for larkID (ON CONFLICT DO NOTHING in the DB), then invalidates the
// sender block cache. It returns the normalized target for the channel layer's
// confirmation. A normalization failure returns ErrInvalidTarget with no write
// (requirement 6.5); DB errors propagate.
func (o *IO) BlockSender(ctx context.Context, larkID, rawTarget string) (string, error) {
	target, err := normalize.Email(rawTarget)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	if err := o.db.InsertBlockSender(ctx, larkID, target); err != nil {
		return "", err
	}
	o.invalidateBlockCache(catSender, larkID)
	return target, nil
}

// BlockDomain normalizes rawTarget as a domain and idempotently blocks that
// sender domain for larkID, then invalidates the domain block cache.
func (o *IO) BlockDomain(ctx context.Context, larkID, rawTarget string) (string, error) {
	target, err := normalize.Domain(rawTarget)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	if err := o.db.InsertBlockDomain(ctx, larkID, target); err != nil {
		return "", err
	}
	o.invalidateBlockCache(catDomain, larkID)
	return target, nil
}

// BlockReceiver normalizes rawTarget as an email address and idempotently blocks
// that receiver for larkID, then invalidates the receiver block cache.
func (o *IO) BlockReceiver(ctx context.Context, larkID, rawTarget string) (string, error) {
	target, err := normalize.Email(rawTarget)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	if err := o.db.InsertBlockReceiver(ctx, larkID, target); err != nil {
		return "", err
	}
	o.invalidateBlockCache(catReceiver, larkID)
	return target, nil
}

// RemoveBlockSender normalizes rawTarget and removes the sender block with an
// ownership-scoped delete (requirements 6.4, 17.3), then invalidates the sender
// block cache. removed reports whether a row was actually deleted. A
// normalization failure returns ErrInvalidTarget with no write; DB errors
// propagate.
func (o *IO) RemoveBlockSender(ctx context.Context, larkID, rawTarget string) (bool, error) {
	target, err := normalize.Email(rawTarget)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	removed, err := o.db.DeleteBlockSenderOwned(ctx, larkID, target)
	if err != nil {
		return false, err
	}
	o.invalidateBlockCache(catSender, larkID)
	return removed, nil
}

// RemoveBlockDomain normalizes rawTarget as a domain and removes the domain
// block with an ownership-scoped delete, then invalidates the domain block cache.
func (o *IO) RemoveBlockDomain(ctx context.Context, larkID, rawTarget string) (bool, error) {
	target, err := normalize.Domain(rawTarget)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	removed, err := o.db.DeleteBlockDomainOwned(ctx, larkID, target)
	if err != nil {
		return false, err
	}
	o.invalidateBlockCache(catDomain, larkID)
	return removed, nil
}

// RemoveBlockReceiver normalizes rawTarget as an email address and removes the
// receiver block with an ownership-scoped delete, then invalidates the receiver
// block cache.
func (o *IO) RemoveBlockReceiver(ctx context.Context, larkID, rawTarget string) (bool, error) {
	target, err := normalize.Email(rawTarget)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	removed, err := o.db.DeleteBlockReceiverOwned(ctx, larkID, target)
	if err != nil {
		return false, err
	}
	o.invalidateBlockCache(catReceiver, larkID)
	return removed, nil
}

// GetBlockedSenders returns larkID's blocked sender addresses in stable order
// (requirement 6.6), reading through the shared block cache. DB errors propagate
// (this is the UI-facing authoritative read).
func (o *IO) GetBlockedSenders(ctx context.Context, larkID string) ([]string, error) {
	return o.getBlockList(ctx, catSender, larkID)
}

// GetBlockedDomains returns larkID's blocked sender domains in stable order.
func (o *IO) GetBlockedDomains(ctx context.Context, larkID string) ([]string, error) {
	return o.getBlockList(ctx, catDomain, larkID)
}

// GetBlockedReceivers returns larkID's blocked receiver addresses in stable order.
func (o *IO) GetBlockedReceivers(ctx context.Context, larkID string) ([]string, error) {
	return o.getBlockList(ctx, catReceiver, larkID)
}
