package io

import (
	"context"
	"errors"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/normalize"
)

// spySender is a Sender that counts every outbound call. The domain / block
// operations (task 10.3) must NEVER send UI (requirement 18.4: "领域方法不发
// UI"); the channel layer renders. Tests wire this in and assert the count stays
// zero across every domain/block method.
type spySender struct {
	calls int32
}

func (s *spySender) SendText(context.Context, string, string) error {
	atomic.AddInt32(&s.calls, 1)
	return nil
}
func (s *spySender) SendCard(context.Context, string, string) error {
	atomic.AddInt32(&s.calls, 1)
	return nil
}
func (s *spySender) SendFile(context.Context, string, string, []byte) error {
	atomic.AddInt32(&s.calls, 1)
	return nil
}

func (s *spySender) count() int32 { return atomic.LoadInt32(&s.calls) }

// sortedCopy returns a sorted copy of s so tests can compare against an ordered
// model without mutating the input.
func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// --- Bind ---

// TestBindValidUpdatesDBAndMemory: a valid domain is normalized, written to the
// DB, and mirrored into the in-memory routing map; the normalized form is
// returned (requirements 3.1, 3.7).
func TestBindValidUpdatesDBAndMemory(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	got, err := o.Bind(ctx, "ou_a", "Example.COM")
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if got != "example.com" {
		t.Fatalf("Bind returned %q, want normalized %q", got, "example.com")
	}

	// DB row exists and is owned by ou_a.
	owner, found, err := o.db.SelectByDomain(ctx, "example.com")
	if err != nil || !found {
		t.Fatalf("SelectByDomain after Bind: found=%v err=%v", found, err)
	}
	if owner != "ou_a" {
		t.Errorf("DB owner = %q, want ou_a", owner)
	}

	// In-memory routing map updated.
	if o2, ok := o.lookupDomainOwner("example.com"); !ok || o2 != "ou_a" {
		t.Errorf("lookupDomainOwner(example.com) = %q,%v; want ou_a,true", o2, ok)
	}
}

// TestBindInvalidNoWriteNoMemory: an unnormalizable domain returns
// ErrInvalidDomain and writes nothing to the DB or the in-memory map
// (requirement 3.2).
func TestBindInvalidNoWriteNoMemory(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	_, err := o.Bind(ctx, "ou_a", "not a domain!")
	if !errors.Is(err, ErrInvalidDomain) {
		t.Fatalf("Bind(invalid) err = %v, want ErrInvalidDomain", err)
	}
	if n, err := o.GetAllDomainCount(ctx); err != nil || n != 0 {
		t.Fatalf("domain count after invalid Bind = %d (err %v), want 0", n, err)
	}
	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	if len(o.domainUser) != 0 {
		t.Errorf("in-memory map has %d entries after invalid Bind, want 0", len(o.domainUser))
	}
}

// TestBindCrossUserConflictPropagatesAndMemoryUnchanged: binding a domain owned
// by another user returns db.ErrDomainBoundToOther, and the in-memory map still
// maps the domain to the ORIGINAL owner — proving memory is updated only on DB
// success (requirement 3.1/3.3).
func TestBindCrossUserConflictPropagatesAndMemoryUnchanged(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.Bind(ctx, "ou_owner", "shared.com"); err != nil {
		t.Fatalf("Bind owner: %v", err)
	}
	_, err := o.Bind(ctx, "ou_intruder", "shared.com")
	if !errors.Is(err, db.ErrDomainBoundToOther) {
		t.Fatalf("Bind cross-user err = %v, want db.ErrDomainBoundToOther", err)
	}
	if owner, ok := o.lookupDomainOwner("shared.com"); !ok || owner != "ou_owner" {
		t.Errorf("lookupDomainOwner(shared.com) = %q,%v after conflict; want ou_owner,true", owner, ok)
	}
}

// TestBindDefaultReturnsDomainAndUpdatesMemory: BindDefault returns a
// "<random>.<default_mail_domain>" domain and mirrors it into the routing map
// (requirement 3.5).
func TestBindDefaultReturnsDomainAndUpdatesMemory(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	domain, err := o.BindDefault(ctx, "ou_qs")
	if err != nil {
		t.Fatalf("BindDefault: %v", err)
	}
	if !strings.HasSuffix(domain, ".example.com") {
		t.Fatalf("BindDefault domain = %q, want suffix .example.com", domain)
	}
	if owner, ok := o.lookupDomainOwner(domain); !ok || owner != "ou_qs" {
		t.Errorf("lookupDomainOwner(%q) = %q,%v; want ou_qs,true", domain, owner, ok)
	}

	// Idempotent: a second call returns the same domain.
	again, err := o.BindDefault(ctx, "ou_qs")
	if err != nil {
		t.Fatalf("BindDefault (2nd): %v", err)
	}
	if again != domain {
		t.Errorf("BindDefault second call = %q, want same %q", again, domain)
	}
}

// --- RemoveDomain ---

// TestRemoveDomainOwnershipScoped: only the owner can remove a domain; a
// successful remove clears the in-memory map, a non-owner remove leaves it
// (requirements 3.4, 17.3).
func TestRemoveDomainOwnershipScoped(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.Bind(ctx, "ou_a", "mine.com"); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	// Another user cannot remove it.
	removed, err := o.RemoveDomain(ctx, "ou_b", "mine.com")
	if err != nil {
		t.Fatalf("RemoveDomain by non-owner: %v", err)
	}
	if removed {
		t.Fatalf("RemoveDomain by non-owner returned removed=true; must be scoped")
	}
	if owner, ok := o.lookupDomainOwner("mine.com"); !ok || owner != "ou_a" {
		t.Errorf("map after non-owner remove = %q,%v; want ou_a,true", owner, ok)
	}

	// The owner can remove it, clearing the map.
	removed, err = o.RemoveDomain(ctx, "ou_a", "MINE.com") // mixed case → normalized
	if err != nil {
		t.Fatalf("RemoveDomain by owner: %v", err)
	}
	if !removed {
		t.Fatalf("RemoveDomain by owner returned removed=false; want true")
	}
	if _, ok := o.lookupDomainOwner("mine.com"); ok {
		t.Errorf("map still contains mine.com after owner remove")
	}
}

// TestRemoveDomainInvalidNoWrite: an unnormalizable domain returns
// ErrInvalidDomain with no delete attempted.
func TestRemoveDomainInvalidNoWrite(t *testing.T) {
	o := newTestIO(t)
	_, err := o.RemoveDomain(context.Background(), "ou_a", "bad domain!")
	if !errors.Is(err, ErrInvalidDomain) {
		t.Fatalf("RemoveDomain(invalid) err = %v, want ErrInvalidDomain", err)
	}
}

// TestRemoveDomainDefaultCascadesAndSelfHeals: removing a domain that is the
// user's default cascades to default_domain (DB FK) and updates the map; a
// subsequent BindDefault then generates a fresh routable domain (requirement
// 3.4 self-heal).
func TestRemoveDomainDefaultCascadesAndSelfHeals(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	def, err := o.BindDefault(ctx, "ou_self")
	if err != nil {
		t.Fatalf("BindDefault: %v", err)
	}

	removed, err := o.RemoveDomain(ctx, "ou_self", def)
	if err != nil {
		t.Fatalf("RemoveDomain(default): %v", err)
	}
	if !removed {
		t.Fatalf("RemoveDomain(default) removed=false, want true")
	}
	if _, ok := o.lookupDomainOwner(def); ok {
		t.Errorf("map still contains removed default %q", def)
	}

	// Self-heal: default_domain was cascade-cleared, so a new quick start yields
	// a fresh domain that is routable in the map.
	fresh, err := o.BindDefault(ctx, "ou_self")
	if err != nil {
		t.Fatalf("BindDefault after unbind: %v", err)
	}
	if fresh == def {
		t.Errorf("BindDefault after unbind returned the removed domain %q; expected a fresh one", def)
	}
	if owner, ok := o.lookupDomainOwner(fresh); !ok || owner != "ou_self" {
		t.Errorf("fresh default %q not routable to ou_self (got %q,%v)", fresh, owner, ok)
	}
}

// --- GetUserDomains / GetAllDomainCount ---

// TestGetUserDomainsScopedStable: GetUserDomains returns only the user's domains
// in stable ascending order (requirements 3.6, 18.3).
func TestGetUserDomainsScopedStable(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	for _, d := range []string{"delta.com", "alpha.com", "charlie.com", "bravo.com"} {
		if _, err := o.Bind(ctx, "ou_multi", d); err != nil {
			t.Fatalf("Bind %s: %v", d, err)
		}
	}
	if _, err := o.Bind(ctx, "ou_other", "zeta.com"); err != nil {
		t.Fatalf("Bind other: %v", err)
	}

	got, err := o.GetUserDomains(ctx, "ou_multi")
	if err != nil {
		t.Fatalf("GetUserDomains: %v", err)
	}
	want := []string{"alpha.com", "bravo.com", "charlie.com", "delta.com"}
	if !equalStrings(got, want) {
		t.Errorf("GetUserDomains = %v, want %v", got, want)
	}
}

// TestGetAllDomainCount: counts all bindings across users.
func TestGetAllDomainCount(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if n, err := o.GetAllDomainCount(ctx); err != nil || n != 0 {
		t.Fatalf("GetAllDomainCount empty = %d (err %v), want 0", n, err)
	}
	for _, b := range []struct{ uid, dom string }{
		{"ou_1", "a.com"}, {"ou_1", "b.com"}, {"ou_2", "c.com"},
	} {
		if _, err := o.Bind(ctx, b.uid, b.dom); err != nil {
			t.Fatalf("Bind %s: %v", b.dom, err)
		}
	}
	if n, err := o.GetAllDomainCount(ctx); err != nil || n != 3 {
		t.Errorf("GetAllDomainCount = %d (err %v), want 3", n, err)
	}
}

// --- Block normalization / idempotency ---

// TestBlockSenderNormalizesAndIsIdempotent: a mixed-case sender is stored
// normalized (lowercased), and re-blocking is idempotent (requirements 6.2,
// 6.3).
func TestBlockSenderNormalizesAndIsIdempotent(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	got, err := o.BlockSender(ctx, "ou_a", "Foo.Bar@Example.COM")
	if err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	if got != "foo.bar@example.com" {
		t.Fatalf("BlockSender returned %q, want normalized foo.bar@example.com", got)
	}

	// Idempotent: blocking again (same normalized target) does not error or dup.
	if _, err := o.BlockSender(ctx, "ou_a", "foo.bar@example.com"); err != nil {
		t.Fatalf("BlockSender (idempotent): %v", err)
	}
	list, err := o.GetBlockedSenders(ctx, "ou_a")
	if err != nil {
		t.Fatalf("GetBlockedSenders: %v", err)
	}
	if !equalStrings(list, []string{"foo.bar@example.com"}) {
		t.Errorf("GetBlockedSenders = %v, want single normalized entry", list)
	}
}

// TestBlockDomainNormalizesIDN: an IDN / mixed-case domain is stored in its
// normalized (punycode, lowercase) form — the stored value equals
// normalize.Domain(input) and differs from the raw input (requirement 6.3/19).
func TestBlockDomainNormalizesIDN(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	const raw = "Bücher.EXAMPLE"
	want, nerr := normalize.Domain(raw)
	if nerr != nil {
		t.Fatalf("normalize.Domain(%q): %v", raw, nerr)
	}
	if want == raw {
		t.Fatalf("test setup: %q already normalized; pick an input that changes", raw)
	}

	got, err := o.BlockDomain(ctx, "ou_a", raw)
	if err != nil {
		t.Fatalf("BlockDomain: %v", err)
	}
	if got != want {
		t.Fatalf("BlockDomain returned %q, want normalized %q", got, want)
	}
	list, err := o.GetBlockedDomains(ctx, "ou_a")
	if err != nil {
		t.Fatalf("GetBlockedDomains: %v", err)
	}
	if !equalStrings(list, []string{want}) {
		t.Errorf("GetBlockedDomains = %v, want [%q]", list, want)
	}
}

// TestBlockInvalidTargetNoWrite: an unnormalizable target returns
// ErrInvalidTarget and writes nothing (requirement 6.5).
func TestBlockInvalidTargetNoWrite(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.BlockSender(ctx, "ou_a", "no-at-sign"); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("BlockSender(invalid) err = %v, want ErrInvalidTarget", err)
	}
	if _, err := o.BlockReceiver(ctx, "ou_a", ""); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("BlockReceiver(empty) err = %v, want ErrInvalidTarget", err)
	}
	if _, err := o.BlockDomain(ctx, "ou_a", "bad domain!"); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("BlockDomain(invalid) err = %v, want ErrInvalidTarget", err)
	}
	// Nothing persisted.
	for _, get := range []func(context.Context, string) ([]string, error){
		o.GetBlockedSenders, o.GetBlockedDomains, o.GetBlockedReceivers,
	} {
		if list, err := get(ctx, "ou_a"); err != nil || len(list) != 0 {
			t.Errorf("block list after invalid writes = %v (err %v), want empty", list, err)
		}
	}
}

// --- RemoveBlock ownership ---

// TestRemoveBlockOwnershipScoped: a user can only unblock their own entries; a
// non-owner remove reports removed=false and leaves the owner's block intact
// (requirements 6.4, 17.3).
func TestRemoveBlockOwnershipScoped(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.BlockReceiver(ctx, "ou_a", "victim@example.com"); err != nil {
		t.Fatalf("BlockReceiver: %v", err)
	}

	// ou_b cannot remove ou_a's block.
	removed, err := o.RemoveBlockReceiver(ctx, "ou_b", "victim@example.com")
	if err != nil {
		t.Fatalf("RemoveBlockReceiver by non-owner: %v", err)
	}
	if removed {
		t.Fatalf("non-owner RemoveBlockReceiver removed=true; must be ownership-scoped")
	}
	if list, _ := o.GetBlockedReceivers(ctx, "ou_a"); !equalStrings(list, []string{"victim@example.com"}) {
		t.Errorf("ou_a receivers after non-owner remove = %v, want intact", list)
	}

	// Owner removes it.
	removed, err = o.RemoveBlockReceiver(ctx, "ou_a", "Victim@Example.com") // mixed case normalizes to match
	if err != nil {
		t.Fatalf("RemoveBlockReceiver by owner: %v", err)
	}
	if !removed {
		t.Fatalf("owner RemoveBlockReceiver removed=false, want true")
	}
	if list, _ := o.GetBlockedReceivers(ctx, "ou_a"); len(list) != 0 {
		t.Errorf("ou_a receivers after owner remove = %v, want empty", list)
	}
}

// --- Cache invalidation ---

// TestBlockCacheInvalidationReflectedInFilterHelper primes the HandleMail filter
// helper's cache, then blocks and unblocks, asserting the helper reflects each
// write. This is the core cache-invalidation contract: a stale cached set must
// not survive a Block/RemoveBlock write (requirement 6.7 caching + 6.3/6.4).
func TestBlockCacheInvalidationReflectedInFilterHelper(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	// Prime the cache with the empty set (fills the "receiver:ou_a" key).
	if s := o.blockedReceivers(ctx, "ou_a"); len(s) != 0 {
		t.Fatalf("initial blockedReceivers = %v, want empty", s)
	}

	// Block → the previously cached empty set must be invalidated so the next
	// read reloads and sees the new entry.
	if _, err := o.BlockReceiver(ctx, "ou_a", "r@example.com"); err != nil {
		t.Fatalf("BlockReceiver: %v", err)
	}
	if _, ok := o.blockedReceivers(ctx, "ou_a")["r@example.com"]; !ok {
		t.Fatalf("blockedReceivers did not reflect the block; cache not invalidated")
	}

	// Unblock → the cached set with the entry must be invalidated so the next
	// read reflects the removal.
	if _, err := o.RemoveBlockReceiver(ctx, "ou_a", "r@example.com"); err != nil {
		t.Fatalf("RemoveBlockReceiver: %v", err)
	}
	if s := o.blockedReceivers(ctx, "ou_a"); len(s) != 0 {
		t.Fatalf("blockedReceivers after unblock = %v, want empty; cache not invalidated", s)
	}
}

// TestGetBlockedAndFilterShareCache verifies the UI-facing GetBlocked* reader and
// the HandleMail filter helper share one cache + invalidation: a Block observed
// through one path is observed through the other.
func TestGetBlockedAndFilterShareCache(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	// Prime via the UI reader.
	if list, err := o.GetBlockedSenders(ctx, "ou_a"); err != nil || len(list) != 0 {
		t.Fatalf("initial GetBlockedSenders = %v (err %v), want empty", list, err)
	}
	// Block via the domain op.
	if _, err := o.BlockSender(ctx, "ou_a", "s@example.com"); err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	// Both the filter helper and the UI reader must now see it.
	if _, ok := o.blockedSenders(ctx, "ou_a")["s@example.com"]; !ok {
		t.Errorf("filter helper does not see the block after invalidation")
	}
	if list, err := o.GetBlockedSenders(ctx, "ou_a"); err != nil || !equalStrings(list, []string{"s@example.com"}) {
		t.Errorf("GetBlockedSenders = %v (err %v), want [s@example.com]", list, err)
	}
}

// TestGetBlockedReturnsDefensiveCopy: mutating the slice returned by GetBlocked*
// must not corrupt the cached list (a later read returns the unmutated value).
func TestGetBlockedReturnsDefensiveCopy(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.BlockSender(ctx, "ou_a", "b@example.com"); err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	if _, err := o.BlockSender(ctx, "ou_a", "a@example.com"); err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	first, err := o.GetBlockedSenders(ctx, "ou_a")
	if err != nil {
		t.Fatalf("GetBlockedSenders: %v", err)
	}
	// Corrupt the returned slice.
	for i := range first {
		first[i] = "MUTATED"
	}
	second, err := o.GetBlockedSenders(ctx, "ou_a")
	if err != nil {
		t.Fatalf("GetBlockedSenders (2nd): %v", err)
	}
	want := []string{"a@example.com", "b@example.com"}
	if !equalStrings(second, want) {
		t.Errorf("cache corrupted by caller mutation: got %v, want %v", second, want)
	}
}

// TestBlockedHelperToleratesDBErrorButGetBlockedPropagates covers the deliberate
// contrast (requirement 6.6 vs 6.7): with a broken DB and a cold cache, the
// HandleMail filter helper tolerates the error as an empty set, while the
// UI-facing GetBlocked* reader propagates it.
func TestBlockedHelperToleratesDBErrorButGetBlockedPropagates(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	// Break the DB so every read fails. The cache is cold for ou_fresh, so both
	// readers take the DB path.
	if err := o.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	// Best-effort filter helper: tolerated as empty + log (requirement 6.7).
	if s := o.blockedReceivers(ctx, "ou_fresh"); len(s) != 0 {
		t.Errorf("blockedReceivers on broken DB = %v, want empty (tolerated)", s)
	}
	// UI-facing authoritative read: error propagates (requirement 6.6).
	if _, err := o.GetBlockedReceivers(ctx, "ou_fresh"); err == nil {
		t.Errorf("GetBlockedReceivers on broken DB = nil error, want propagated error")
	}
}

// --- No UI from domain/block methods (requirement 18.4) ---

// TestDomainAndBlockOpsSendNoUI wires a spy Sender and exercises every domain /
// block method, asserting the sender is never called: these methods return
// results, and the channel layer renders UI.
func TestDomainAndBlockOpsSendNoUI(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()
	spy := &spySender{}
	o.SetSender(spy)

	if _, err := o.Bind(ctx, "ou_a", "d1.com"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if _, err := o.BindDefault(ctx, "ou_a"); err != nil {
		t.Fatalf("BindDefault: %v", err)
	}
	if _, err := o.GetUserDomains(ctx, "ou_a"); err != nil {
		t.Fatalf("GetUserDomains: %v", err)
	}
	if _, err := o.GetAllDomainCount(ctx); err != nil {
		t.Fatalf("GetAllDomainCount: %v", err)
	}
	if _, err := o.RemoveDomain(ctx, "ou_a", "d1.com"); err != nil {
		t.Fatalf("RemoveDomain: %v", err)
	}
	if _, err := o.BlockSender(ctx, "ou_a", "x@example.com"); err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	if _, err := o.BlockDomain(ctx, "ou_a", "spam.com"); err != nil {
		t.Fatalf("BlockDomain: %v", err)
	}
	if _, err := o.BlockReceiver(ctx, "ou_a", "y@example.com"); err != nil {
		t.Fatalf("BlockReceiver: %v", err)
	}
	if _, err := o.GetBlockedSenders(ctx, "ou_a"); err != nil {
		t.Fatalf("GetBlockedSenders: %v", err)
	}
	if _, err := o.RemoveBlockSender(ctx, "ou_a", "x@example.com"); err != nil {
		t.Fatalf("RemoveBlockSender: %v", err)
	}
	if _, err := o.RemoveBlockDomain(ctx, "ou_a", "spam.com"); err != nil {
		t.Fatalf("RemoveBlockDomain: %v", err)
	}
	if _, err := o.RemoveBlockReceiver(ctx, "ou_a", "y@example.com"); err != nil {
		t.Fatalf("RemoveBlockReceiver: %v", err)
	}

	if n := spy.count(); n != 0 {
		t.Fatalf("domain/block ops sent %d UI message(s); must send none", n)
	}
}

// --- Property tests (math/rand, matching the repo convention) ---

// TestBlockOpsProperty applies a random sequence of Block / RemoveBlock across
// categories, users, and raw targets, and checks GetBlocked* against an
// in-memory model after every mutation: set semantics (idempotent add, scoped
// delete), stable sorted order, ownership scoping, and cache consistency (the
// cached read always matches the model because writes invalidate the key).
func TestBlockOpsProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(101))

	users := []string{"ou_a", "ou_b", "ou_c"}
	// Raw targets per category; each maps to a normalized form the model tracks.
	rawByCat := map[blockCategory][]string{
		catSender:   {"Alice@Example.com", "bob@EXAMPLE.com", "carol@mail.example"},
		catDomain:   {"Spam.com", "ADS.example", "Bücher.EXAMPLE"},
		catReceiver: {"me@Example.com", "team@corp.example", "ops@EXAMPLE.com"},
	}
	cats := []blockCategory{catSender, catDomain, catReceiver}

	normFor := func(cat blockCategory, raw string) (string, error) {
		if cat == catDomain {
			return normalize.Domain(raw)
		}
		return normalize.Email(raw)
	}
	block := func(o *IO, ctx context.Context, cat blockCategory, uid, raw string) (string, error) {
		switch cat {
		case catSender:
			return o.BlockSender(ctx, uid, raw)
		case catDomain:
			return o.BlockDomain(ctx, uid, raw)
		default:
			return o.BlockReceiver(ctx, uid, raw)
		}
	}
	removeBlock := func(o *IO, ctx context.Context, cat blockCategory, uid, raw string) (bool, error) {
		switch cat {
		case catSender:
			return o.RemoveBlockSender(ctx, uid, raw)
		case catDomain:
			return o.RemoveBlockDomain(ctx, uid, raw)
		default:
			return o.RemoveBlockReceiver(ctx, uid, raw)
		}
	}
	get := func(o *IO, ctx context.Context, cat blockCategory, uid string) ([]string, error) {
		switch cat {
		case catSender:
			return o.GetBlockedSenders(ctx, uid)
		case catDomain:
			return o.GetBlockedDomains(ctx, uid)
		default:
			return o.GetBlockedReceivers(ctx, uid)
		}
	}

	o := newTestIO(t)
	ctx := context.Background()

	// model[cat][uid] = set of normalized targets.
	model := map[blockCategory]map[string]map[string]struct{}{}
	for _, c := range cats {
		model[c] = map[string]map[string]struct{}{}
		for _, u := range users {
			model[c][u] = map[string]struct{}{}
		}
	}

	for i := 0; i < 400; i++ {
		cat := cats[rng.Intn(len(cats))]
		uid := users[rng.Intn(len(users))]
		raw := rawByCat[cat][rng.Intn(len(rawByCat[cat]))]
		norm, nerr := normFor(cat, raw)
		if nerr != nil {
			t.Fatalf("iter %d: normalize %q: %v", i, raw, nerr)
		}

		if rng.Intn(2) == 0 {
			// Block (idempotent add).
			target, err := block(o, ctx, cat, uid, raw)
			if err != nil {
				t.Fatalf("iter %d: block %s/%s/%q: %v", i, cat, uid, raw, err)
			}
			if target != norm {
				t.Fatalf("iter %d: block returned %q, want normalized %q", i, target, norm)
			}
			model[cat][uid][norm] = struct{}{}
		} else {
			// RemoveBlock (scoped delete). removed must match prior membership.
			_, existed := model[cat][uid][norm]
			removed, err := removeBlock(o, ctx, cat, uid, raw)
			if err != nil {
				t.Fatalf("iter %d: remove %s/%s/%q: %v", i, cat, uid, raw, err)
			}
			if removed != existed {
				t.Fatalf("iter %d: remove %s/%s/%q removed=%v, want %v", i, cat, uid, raw, removed, existed)
			}
			delete(model[cat][uid], norm)
		}

		// Verify the mutated (cat, uid) list matches the model (order + members).
		want := setToSorted(model[cat][uid])
		got, err := get(o, ctx, cat, uid)
		if err != nil {
			t.Fatalf("iter %d: get %s/%s: %v", i, cat, uid, err)
		}
		if !equalStrings(got, want) {
			t.Fatalf("iter %d: get %s/%s = %v, want %v", i, cat, uid, got, want)
		}
	}

	// Final full check across every (cat, uid): scoping + stable order.
	for _, c := range cats {
		for _, u := range users {
			want := setToSorted(model[c][u])
			got, err := get(o, ctx, c, u)
			if err != nil {
				t.Fatalf("final get %s/%s: %v", c, u, err)
			}
			if !equalStrings(got, want) {
				t.Fatalf("final get %s/%s = %v, want %v", c, u, got, want)
			}
		}
	}
}

// TestDomainBindRemoveProperty applies a random sequence of Bind / RemoveDomain
// and checks the DB and the in-memory routing map stay consistent with a model:
// a domain is owned by its first binder (cross-user binds rejected, map
// unchanged), an owner's remove clears the map, and lookups match ownership.
func TestDomainBindRemoveProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(202))

	users := []string{"ou_a", "ou_b", "ou_c"}
	domains := []string{"da.com", "db.com", "dc.com", "dd.com"}

	o := newTestIO(t)
	ctx := context.Background()

	owner := map[string]string{} // normalized domain -> current owner (or absent)

	for i := 0; i < 400; i++ {
		uid := users[rng.Intn(len(users))]
		dom := domains[rng.Intn(len(domains))]

		if rng.Intn(2) == 0 {
			// Bind.
			cur, bound := owner[dom]
			_, err := o.Bind(ctx, uid, dom)
			switch {
			case bound && cur != uid:
				if !errors.Is(err, db.ErrDomainBoundToOther) {
					t.Fatalf("iter %d: bind %s by %s (owned by %s) err=%v, want ErrDomainBoundToOther", i, dom, uid, cur, err)
				}
			default:
				if err != nil {
					t.Fatalf("iter %d: bind %s by %s: %v", i, dom, uid, err)
				}
				owner[dom] = uid
			}
		} else {
			// RemoveDomain (ownership scoped).
			cur, bound := owner[dom]
			removed, err := o.RemoveDomain(ctx, uid, dom)
			if err != nil {
				t.Fatalf("iter %d: remove %s by %s: %v", i, dom, uid, err)
			}
			wantRemoved := bound && cur == uid
			if removed != wantRemoved {
				t.Fatalf("iter %d: remove %s by %s removed=%v, want %v", i, dom, uid, removed, wantRemoved)
			}
			if wantRemoved {
				delete(owner, dom)
			}
		}

		// The in-memory routing map must match the model exactly.
		gotOwner, ok := o.lookupDomainOwner(dom)
		wantOwner, wantOK := owner[dom]
		if ok != wantOK || (ok && gotOwner != wantOwner) {
			t.Fatalf("iter %d: lookup(%s) = %q,%v; want %q,%v", i, dom, gotOwner, ok, wantOwner, wantOK)
		}
	}

	// The DB count equals the number of currently-bound domains.
	if n, err := o.GetAllDomainCount(ctx); err != nil || n != len(owner) {
		t.Fatalf("GetAllDomainCount = %d (err %v), want %d", n, err, len(owner))
	}
}

// setToSorted returns the members of set as a sorted slice, or nil when empty so
// it compares equal to a nil query result.
func setToSorted(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// --- P1-2: domain DB / routing-map atomicity ---

// domainBoundInDB reports whether domain is bound to larkID in the DB, the
// authoritative store the in-memory routing map must agree with.
func domainBoundInDB(ctx context.Context, o *IO, domain, larkID string) (bool, error) {
	owner, found, err := o.db.SelectByDomain(ctx, domain)
	if err != nil {
		return false, err
	}
	return found && owner == larkID, nil
}

// TestDomainWriteMapDBConsistencyConcurrent exercises P1-2: Bind and RemoveDomain
// for the SAME (larkID, domain) run concurrently for many rounds. domainWriteMu
// serializes the whole "DB change + map change" of each op, so after every round
// the in-memory map and the DB MUST agree — map-has-route iff DB-has-binding —
// regardless of which op won. On the pre-fix code the two steps could interleave
// to leave a ghost route (map yes / DB no) or a lost delivery (DB yes / map no).
// The test does no unsynchronized shared access of its own, so it is race-safe
// under CI's -race run as well.
func TestDomainWriteMapDBConsistencyConcurrent(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()
	const larkID = "ou_race"
	const domain = "race.example.com"

	for round := 0; round < 200; round++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			// Single user, so a cross-user conflict is impossible: any error is a
			// real failure. (t.Errorf is safe to call from a goroutine.)
			if _, err := o.Bind(ctx, larkID, domain); err != nil {
				t.Errorf("round %d: Bind: %v", round, err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := o.RemoveDomain(ctx, larkID, domain); err != nil {
				t.Errorf("round %d: RemoveDomain: %v", round, err)
			}
		}()
		wg.Wait()

		_, inMap := o.lookupDomainOwner(domain)
		inDB, err := domainBoundInDB(ctx, o, domain, larkID)
		if err != nil {
			t.Fatalf("round %d: read DB: %v", round, err)
		}
		if inMap != inDB {
			t.Fatalf("round %d: map/DB disagree: inMap=%v inDB=%v (ghost route or lost delivery)", round, inMap, inDB)
		}
	}
}

// --- P1-3: block-cache stale-fill generation guard ---

// TestBlockCacheFillGuardDropsStaleFill is the white-box P1-3 guard test: a fill
// carrying the global counter captured BEFORE a concurrent invalidate is dropped,
// so a stale list read just before that invalidate can never be written back.
func TestBlockCacheFillGuardDropsStaleFill(t *testing.T) {
	o := newTestIO(t)
	key := blockCacheKey(catSender, "u1")

	// (a) capture the global generation counter.
	gen := o.blockGenSnapshot()
	// (b) simulate a concurrent write between the capture and the fill; this
	// bumps the global counter.
	o.invalidateBlockCache(catSender, "u1")
	// (c) a fill with the now-stale counter must be dropped.
	o.fillBlockCache(key, gen, []string{"stale@example.com"})

	if _, ok := o.blockCache.Get(key); ok {
		t.Fatalf("stale fill was cached despite an intervening invalidate (P1-3)")
	}
}

// TestBlockCacheFillGuardAllowsCurrentFill is the positive case: a fill whose
// captured counter still matches (no intervening invalidate) populates the cache.
func TestBlockCacheFillGuardAllowsCurrentFill(t *testing.T) {
	o := newTestIO(t)
	key := blockCacheKey(catDomain, "u1")

	gen := o.blockGenSnapshot()
	o.fillBlockCache(key, gen, []string{"blocked.example"})

	v, ok := o.blockCache.Get(key)
	if !ok {
		t.Fatalf("current-generation fill was not cached")
	}
	list, ok := v.([]string)
	if !ok || !equalStrings(list, []string{"blocked.example"}) {
		t.Fatalf("cached value = %v, want [blocked.example]", v)
	}
}

// TestBlockCacheFillGuardCrossKeyPessimism documents the intentional tradeoff of
// the single global counter (P1-3): an invalidate of a DIFFERENT key still bumps
// the one counter, so an in-flight fill of an unrelated key captured before it is
// also dropped. This is pessimistic across keys but strictly correct — a dropped
// fill just means the next read reloads.
func TestBlockCacheFillGuardCrossKeyPessimism(t *testing.T) {
	o := newTestIO(t)
	key := blockCacheKey(catSender, "u1")

	// Capture the counter, then invalidate a DIFFERENT key/category.
	gen := o.blockGenSnapshot()
	o.invalidateBlockCache(catDomain, "other")
	// The fill of the ORIGINAL key carries the now-stale counter and is dropped.
	o.fillBlockCache(key, gen, []string{"blocked@example.com"})

	if _, ok := o.blockCache.Get(key); ok {
		t.Fatalf("fill survived a cross-key invalidate; the global counter should be conservative across keys (P1-3)")
	}
}

// TestLoadBlockListReflectsInvalidateAfterPrime is the higher-level P1-3 check:
// after a block is added and the cache primed, an invalidate makes the next
// loadBlockList observe the new DB state rather than the primed (now stale) list.
func TestLoadBlockListReflectsInvalidateAfterPrime(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	// Prime the cache with the empty set for the sender key.
	if list, err := o.loadBlockList(ctx, catSender, "ou_p"); err != nil || len(list) != 0 {
		t.Fatalf("prime loadBlockList = %v (err %v), want empty", list, err)
	}
	// Add a block directly in the DB (bypassing BlockSender so the cache is not
	// auto-invalidated), then invalidate the key ourselves.
	if err := o.db.InsertBlockSender(ctx, "ou_p", "x@example.com"); err != nil {
		t.Fatalf("InsertBlockSender: %v", err)
	}
	o.invalidateBlockCache(catSender, "ou_p")

	got, err := o.loadBlockList(ctx, catSender, "ou_p")
	if err != nil {
		t.Fatalf("loadBlockList after invalidate: %v", err)
	}
	if !equalStrings(got, []string{"x@example.com"}) {
		t.Fatalf("loadBlockList after invalidate = %v, want [x@example.com]", got)
	}
}
