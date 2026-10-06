package io

import (
	"context"
	"database/sql"
	"errors"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/normalize"
)

// spySender is a Sender that counts every outbound call. The domain / block
// operations must NEVER send UI (requirement 18.4: "领域方法不发 UI"); the channel
// layer renders. Tests register ONE instance PER App (requirement 11.1) and
// assert every count stays zero across every domain/block method.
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
// DB under the full User_Key, and mirrored into the in-memory routing map; the
// normalized form is returned (requirements 6.3, 6.9).
func TestBindValidUpdatesDBAndMemory(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	got, err := o.Bind(ctx, appA, "ou_a", "Example.COM")
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if got != "example.com" {
		t.Fatalf("Bind returned %q, want normalized %q", got, "example.com")
	}

	// DB row exists and is owned by the FULL User_Key (appA, ou_a).
	gotApp, gotLark, found, err := o.db.SelectByDomain(ctx, "example.com")
	if err != nil || !found {
		t.Fatalf("SelectByDomain after Bind: found=%v err=%v", found, err)
	}
	if gotApp != appA || gotLark != "ou_a" {
		t.Errorf("DB owner = (%q,%q), want (%q,ou_a)", gotApp, gotLark, appA)
	}

	// In-memory routing map updated with the same User_Key.
	want := userKey(appA, "ou_a")
	if own, ok := o.lookupDomainOwner("example.com"); !ok || own != want {
		t.Errorf("lookupDomainOwner(example.com) = %+v,%v; want %+v,true", own, ok, want)
	}
}

// TestBindInvalidNoWriteNoMemory: an unnormalizable domain returns
// ErrInvalidDomain and writes nothing to the DB or the in-memory map
// (requirement 6.6).
func TestBindInvalidNoWriteNoMemory(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	_, err := o.Bind(ctx, appA, "ou_a", "not a domain!")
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

// TestBindInvalidAppIDRejectedBeforeSQL covers requirement 4.11: a malformed
// App_ID is rejected by the db layer before any SQL runs, so nothing is written
// and the routing map is untouched.
func TestBindInvalidAppIDRejectedBeforeSQL(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.Bind(ctx, "BAD APP", "ou_a", "example.com"); !errors.Is(err, db.ErrInvalidAppID) {
		t.Fatalf("Bind with a malformed App_ID err = %v, want db.ErrInvalidAppID", err)
	}
	if n, err := o.GetAllDomainCount(ctx); err != nil || n != 0 {
		t.Fatalf("domain count = %d (err %v), want 0 (no SQL may have run)", n, err)
	}
	if _, ok := o.lookupDomainOwner("example.com"); ok {
		t.Errorf("routing map gained an entry for a rejected App_ID")
	}
}

// TestBindCrossUserConflictPropagatesAndMemoryUnchanged: binding a domain owned
// by another User_Key returns db.ErrDomainBoundToOther, and the in-memory map
// still maps the domain to the ORIGINAL owner — proving memory is updated only on
// DB success (requirements 6.3, 6.5). The conflict is checked BOTH for another
// open_id of the same App and for the same open_id under another App: `domain` is
// globally unique, so a cross-App collision is a conflict too.
func TestBindCrossUserConflictPropagatesAndMemoryUnchanged(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.Bind(ctx, appA, "ou_owner", "shared.com"); err != nil {
		t.Fatalf("Bind owner: %v", err)
	}
	want := userKey(appA, "ou_owner")

	if _, err := o.Bind(ctx, appA, "ou_intruder", "shared.com"); !errors.Is(err, db.ErrDomainBoundToOther) {
		t.Fatalf("Bind by another open_id err = %v, want db.ErrDomainBoundToOther", err)
	}
	if _, err := o.Bind(ctx, appB, "ou_owner", "shared.com"); !errors.Is(err, db.ErrDomainBoundToOther) {
		t.Fatalf("Bind by the same open_id under another App err = %v, want db.ErrDomainBoundToOther", err)
	}
	if own, ok := o.lookupDomainOwner("shared.com"); !ok || own != want {
		t.Errorf("lookupDomainOwner(shared.com) = %+v,%v after conflict; want %+v,true", own, ok, want)
	}
}

// TestBindDefaultReturnsDomainAndUpdatesMemory: BindDefault allocates under THIS
// App's own default_mail_domain and mirrors the result into the routing map
// (requirement 6.7); it is idempotent per User_Key.
func TestBindDefaultReturnsDomainAndUpdatesMemory(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	domain, err := o.BindDefault(ctx, appA, "ou_qs")
	if err != nil {
		t.Fatalf("BindDefault: %v", err)
	}
	if !strings.HasSuffix(domain, ".example.com") {
		t.Fatalf("BindDefault domain = %q, want suffix .example.com (appA's default_mail_domain)", domain)
	}
	wantA := userKey(appA, "ou_qs")
	if own, ok := o.lookupDomainOwner(domain); !ok || own != wantA {
		t.Errorf("lookupDomainOwner(%q) = %+v,%v; want %+v,true", domain, own, ok, wantA)
	}

	// Idempotent: a second call returns the same domain.
	again, err := o.BindDefault(ctx, appA, "ou_qs")
	if err != nil {
		t.Fatalf("BindDefault (2nd): %v", err)
	}
	if again != domain {
		t.Errorf("BindDefault second call = %q, want same %q", again, domain)
	}

	// The SAME open_id under another App allocates under THAT App's own parent and
	// is a different user with its own default (requirements 6.7, 12.1).
	otherApp, err := o.BindDefault(ctx, appB, "ou_qs")
	if err != nil {
		t.Fatalf("BindDefault (appB): %v", err)
	}
	if !strings.HasSuffix(otherApp, ".b.example.com") {
		t.Fatalf("appB default domain = %q, want suffix .b.example.com", otherApp)
	}
	if otherApp == domain {
		t.Fatalf("appB got appA's default domain %q; the two Apps must allocate independently", domain)
	}
	wantB := userKey(appB, "ou_qs")
	if own, ok := o.lookupDomainOwner(otherApp); !ok || own != wantB {
		t.Errorf("lookupDomainOwner(%q) = %+v,%v; want %+v,true", otherApp, own, ok, wantB)
	}
}

// TestBindDefaultUnconfiguredAppRejected covers requirements 6.7 / 8.8: an App_ID
// absent from the configuration has no default_mail_domain to allocate under, so
// BindDefault returns ErrAppNotConfigured before touching the DB or the map.
func TestBindDefaultUnconfiguredAppRejected(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.BindDefault(ctx, "app-orphan", "ou_a"); !errors.Is(err, ErrAppNotConfigured) {
		t.Fatalf("BindDefault for an unconfigured App err = %v, want ErrAppNotConfigured", err)
	}
	if n, err := o.GetAllDomainCount(ctx); err != nil || n != 0 {
		t.Fatalf("domain count = %d (err %v), want 0 (nothing may be written)", n, err)
	}
}

// --- RemoveDomain ---

// TestRemoveDomainOwnershipScoped: only the owning User_Key can remove a domain;
// a successful remove clears the in-memory map, while a remove by another open_id
// or by the same open_id under another App leaves it (requirements 7.2, 7.3, 7.4).
func TestRemoveDomainOwnershipScoped(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.Bind(ctx, appA, "ou_a", "mine.com"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	want := userKey(appA, "ou_a")

	// Another open_id of the same App cannot remove it.
	removed, err := o.RemoveDomain(ctx, appA, "ou_b", "mine.com")
	if err != nil {
		t.Fatalf("RemoveDomain by non-owner: %v", err)
	}
	if removed {
		t.Fatalf("RemoveDomain by non-owner returned removed=true; must be scoped")
	}
	// The same open_id under ANOTHER App cannot remove it either.
	removed, err = o.RemoveDomain(ctx, appB, "ou_a", "mine.com")
	if err != nil {
		t.Fatalf("RemoveDomain by the same open_id under another App: %v", err)
	}
	if removed {
		t.Fatalf("RemoveDomain across App_IDs returned removed=true; the delete must be User_Key scoped")
	}
	if own, ok := o.lookupDomainOwner("mine.com"); !ok || own != want {
		t.Errorf("map after non-owner removes = %+v,%v; want %+v,true", own, ok, want)
	}

	// The owner can remove it, clearing the map.
	removed, err = o.RemoveDomain(ctx, appA, "ou_a", "MINE.com") // mixed case → normalized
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
// ErrInvalidDomain with no delete attempted (requirement 7.7).
func TestRemoveDomainInvalidNoWrite(t *testing.T) {
	o := newTestIO(t)
	_, err := o.RemoveDomain(context.Background(), appA, "ou_a", "bad domain!")
	if !errors.Is(err, ErrInvalidDomain) {
		t.Fatalf("RemoveDomain(invalid) err = %v, want ErrInvalidDomain", err)
	}
}

// TestRemoveDomainDefaultCascadesAndSelfHeals: removing a domain that is the
// User_Key's default cascades to default_domain (composite FK) and updates the
// map; a subsequent BindDefault then generates a fresh routable domain
// (requirements 7.5, 7.4, 6.7, 6.8).
//
// It runs the cycle twice, because "a fresh domain" means two different things
// depending on whether the removed name is still taken (design.md §5 F-119):
//
//   - round 1, the removed name is FREE: nothing requires the new default to
//     differ from it — 7.4 released it, and 6.7 / 6.8 only forbid a candidate
//     that collides with an EXISTING binding — so drawing the same petname again
//     (1 in 449 for the first tier) is legal and must pass. What the self-heal
//     does guarantee is asserted instead: the new default is under this App's
//     default_mail_domain, routable to this User_Key, and the User_Key's ONLY
//     default_domain row;
//   - round 2, the removed name is re-bound to ANOTHER User_Key (the same
//     open_id under appB) before the quick start: now the new default MUST
//     differ from it (4.1 global uniqueness, 6.8 regenerate on conflict), so the
//     "expected a fresh one" assertion holds deterministically, and the occupant
//     keeps its binding.
func TestRemoveDomainDefaultCascadesAndSelfHeals(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()
	want := userKey(appA, "ou_self")
	app, ok := o.cfg.App(appA)
	if !ok {
		t.Fatalf("fixture: %s absent from the configuration", appA)
	}

	def, err := o.BindDefault(ctx, appA, "ou_self")
	if err != nil {
		t.Fatalf("BindDefault: %v", err)
	}
	assertSelfHealedDefault(t, o, app, want, def, "initial quick start")

	// removeDefault unbinds the User_Key's current default and asserts the
	// cascade: the map entry is gone and default_domain holds no row for the
	// User_Key any more (7.4, 7.5).
	removeDefault := func(round, dom string) {
		t.Helper()
		removed, err := o.RemoveDomain(ctx, appA, "ou_self", dom)
		if err != nil {
			t.Fatalf("%s: RemoveDomain(default): %v", round, err)
		}
		if !removed {
			t.Fatalf("%s: RemoveDomain(default) removed=false, want true", round)
		}
		if _, ok := o.lookupDomainOwner(dom); ok {
			t.Errorf("%s: map still contains removed default %q", round, dom)
		}
		if rows := defaultDomainRows(t, o, appA, "ou_self"); len(rows) != 0 {
			t.Errorf("%s: default_domain rows for %+v after removing %q = %v, want none "+
				"(the composite FK must cascade the delete)", round, want, dom, rows)
		}
	}

	// Round 1: the removed default is free. Self-heal: default_domain was
	// cascade-cleared, so a new quick start yields a routable default — possibly
	// under the very name just released.
	removeDefault("round 1", def)
	healed, err := o.BindDefault(ctx, appA, "ou_self")
	if err != nil {
		t.Fatalf("round 1: BindDefault after unbind: %v", err)
	}
	assertSelfHealedDefault(t, o, app, want, healed, "round 1")
	if healed == def {
		// Legal (see above); logged so a repetition run can show the branch
		// that used to fail this test is now reached and passes.
		t.Logf("round 1: the quick start drew the released name %q again, which is allowed", def)
	}

	// Round 2: the removed default is taken by another User_Key before the quick
	// start, so the new default cannot be it.
	removeDefault("round 2", healed)
	occupant := userKey(appB, "ou_self")
	if _, err := o.Bind(ctx, occupant.AppID, occupant.LarkID, healed); err != nil {
		t.Fatalf("round 2: bind the released %q to %+v: %v", healed, occupant, err)
	}
	fresh, err := o.BindDefault(ctx, appA, "ou_self")
	if err != nil {
		t.Fatalf("round 2: BindDefault after unbind: %v", err)
	}
	if fresh == healed {
		t.Errorf("round 2: BindDefault after unbind returned the removed domain %q, now bound to %+v; "+
			"expected a fresh one", healed, occupant)
	}
	assertSelfHealedDefault(t, o, app, want, fresh, "round 2")
	if own, ok := o.lookupDomainOwner(healed); !ok || own != occupant {
		t.Errorf("round 2: %q routes to %+v,%v after the quick start, want its occupant %+v",
			healed, own, ok, occupant)
	}
	// Idempotence (6.7): the healed default is now THE default, so a repeated
	// quick start returns it unchanged.
	if again, err := o.BindDefault(ctx, appA, "ou_self"); err != nil || again != fresh {
		t.Errorf("round 2: repeated BindDefault = %q, %v; want the healed default %q", again, err, fresh)
	}
}

// assertSelfHealedDefault asserts what a (re)generated default domain dom of the
// User_Key own is guaranteed to be (requirements 6.7, 6.14, 7.4): a label under
// the App's own default_mail_domain, routable to own in the in-memory map, and
// own's ONLY default_domain row.
func assertSelfHealedDefault(t *testing.T, o *IO, app config.App, own Owner, dom, round string) {
	t.Helper()
	if label, ok := strings.CutSuffix(dom, "."+app.DefaultMailDomain); !ok || label == "" || strings.Contains(label, ".") {
		t.Errorf("%s: default %q is not one label under %s's default_mail_domain %q",
			round, dom, app.ID, app.DefaultMailDomain)
	}
	if got, ok := o.lookupDomainOwner(dom); !ok || got != own {
		t.Errorf("%s: default %q not routable to %+v (got %+v,%v)", round, dom, own, got, ok)
	}
	if rows := defaultDomainRows(t, o, own.AppID, own.LarkID); len(rows) != 1 || rows[0] != dom {
		t.Errorf("%s: default_domain rows for %+v = %v, want exactly [%s]", round, own, rows, dom)
	}
}

// defaultDomainRows reads the User_Key's default_domain rows through a SECOND
// connection pool to the same SQLite file: the db package exposes no reader for
// the table (its only reader is the quick-start fast path, which would allocate
// on a miss), and this test must observe the cascade directly rather than infer
// it from a later quick start. The io package itself never imports the driver;
// "sqlite" is registered by internal/db.
func defaultDomainRows(t *testing.T, o *IO, appID, larkID string) []string {
	t.Helper()
	raw, err := sql.Open("sqlite", o.cfg.DSN())
	if err != nil {
		t.Fatalf("open raw pool: %v", err)
	}
	defer func() { _ = raw.Close() }()
	rows, err := raw.QueryContext(context.Background(),
		`SELECT domain FROM default_domain WHERE app_id = ? AND lark_id = ? ORDER BY domain`, appID, larkID)
	if err != nil {
		t.Fatalf("select default_domain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatalf("scan default_domain: %v", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate default_domain: %v", err)
	}
	return out
}

// --- GetUserDomains / GetAllDomainCount ---

// TestGetUserDomainsScopedStable: GetUserDomains returns only the User_Key's own
// domains in stable ascending order, never another open_id's and never the same
// open_id's rows under a different App_ID (requirements 6.10, 12.1, 12.8).
func TestGetUserDomainsScopedStable(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	for _, d := range []string{"delta.com", "alpha.com", "charlie.com", "bravo.com"} {
		if _, err := o.Bind(ctx, appA, "ou_multi", d); err != nil {
			t.Fatalf("Bind %s: %v", d, err)
		}
	}
	if _, err := o.Bind(ctx, appA, "ou_other", "zeta.com"); err != nil {
		t.Fatalf("Bind other: %v", err)
	}
	// The same open_id under another App_ID is a different user entirely.
	if _, err := o.Bind(ctx, appB, "ou_multi", "omega.com"); err != nil {
		t.Fatalf("Bind other App: %v", err)
	}

	got, err := o.GetUserDomains(ctx, appA, "ou_multi")
	if err != nil {
		t.Fatalf("GetUserDomains: %v", err)
	}
	want := []string{"alpha.com", "bravo.com", "charlie.com", "delta.com"}
	if !equalStrings(got, want) {
		t.Errorf("GetUserDomains = %v, want %v", got, want)
	}

	gotB, err := o.GetUserDomains(ctx, appB, "ou_multi")
	if err != nil {
		t.Fatalf("GetUserDomains (appB): %v", err)
	}
	if !equalStrings(gotB, []string{"omega.com"}) {
		t.Errorf("GetUserDomains(appB, ou_multi) = %v, want [omega.com]", gotB)
	}
}

// TestGetAllDomainCount: counts all bindings across users AND Apps (whole-database
// stats, so it takes no App_ID).
func TestGetAllDomainCount(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if n, err := o.GetAllDomainCount(ctx); err != nil || n != 0 {
		t.Fatalf("GetAllDomainCount empty = %d (err %v), want 0", n, err)
	}
	for _, b := range []struct{ appID, uid, dom string }{
		{appA, "ou_1", "a.com"}, {appA, "ou_1", "b.com"}, {appB, "ou_2", "c.com"},
	} {
		if _, err := o.Bind(ctx, b.appID, b.uid, b.dom); err != nil {
			t.Fatalf("Bind %s: %v", b.dom, err)
		}
	}
	if n, err := o.GetAllDomainCount(ctx); err != nil || n != 3 {
		t.Errorf("GetAllDomainCount = %d (err %v), want 3", n, err)
	}
}

// --- Block normalization / idempotency ---

// TestBlockSenderNormalizesAndIsIdempotent: a mixed-case sender is stored
// normalized (lowercased), and re-blocking is idempotent (requirement 12.1).
func TestBlockSenderNormalizesAndIsIdempotent(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	got, err := o.BlockSender(ctx, appA, "ou_a", "Foo.Bar@Example.COM")
	if err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	if got != "foo.bar@example.com" {
		t.Fatalf("BlockSender returned %q, want normalized foo.bar@example.com", got)
	}

	// Idempotent: blocking again (same normalized target) does not error or dup.
	if _, err := o.BlockSender(ctx, appA, "ou_a", "foo.bar@example.com"); err != nil {
		t.Fatalf("BlockSender (idempotent): %v", err)
	}
	list, err := o.GetBlockedSenders(ctx, appA, "ou_a")
	if err != nil {
		t.Fatalf("GetBlockedSenders: %v", err)
	}
	if !equalStrings(list, []string{"foo.bar@example.com"}) {
		t.Errorf("GetBlockedSenders = %v, want single normalized entry", list)
	}
	// The same open_id under another App_ID has an independent, still-empty list
	// (requirements 12.1, 12.2).
	if other, err := o.GetBlockedSenders(ctx, appB, "ou_a"); err != nil || len(other) != 0 {
		t.Errorf("GetBlockedSenders(appB, ou_a) = %v (err %v), want empty", other, err)
	}
}

// TestBlockDomainNormalizesIDN: an IDN / mixed-case domain is stored in its
// normalized (punycode, lowercase) form — the stored value equals
// normalize.Domain(input) and differs from the raw input.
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

	got, err := o.BlockDomain(ctx, appA, "ou_a", raw)
	if err != nil {
		t.Fatalf("BlockDomain: %v", err)
	}
	if got != want {
		t.Fatalf("BlockDomain returned %q, want normalized %q", got, want)
	}
	list, err := o.GetBlockedDomains(ctx, appA, "ou_a")
	if err != nil {
		t.Fatalf("GetBlockedDomains: %v", err)
	}
	if !equalStrings(list, []string{want}) {
		t.Errorf("GetBlockedDomains = %v, want [%q]", list, want)
	}
}

// TestBlockInvalidTargetNoWrite: an unnormalizable target returns
// ErrInvalidTarget and writes nothing.
func TestBlockInvalidTargetNoWrite(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.BlockSender(ctx, appA, "ou_a", "no-at-sign"); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("BlockSender(invalid) err = %v, want ErrInvalidTarget", err)
	}
	if _, err := o.BlockReceiver(ctx, appA, "ou_a", ""); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("BlockReceiver(empty) err = %v, want ErrInvalidTarget", err)
	}
	if _, err := o.BlockDomain(ctx, appA, "ou_a", "bad domain!"); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("BlockDomain(invalid) err = %v, want ErrInvalidTarget", err)
	}
	// Nothing persisted.
	for _, get := range []func(context.Context, string, string) ([]string, error){
		o.GetBlockedSenders, o.GetBlockedDomains, o.GetBlockedReceivers,
	} {
		if list, err := get(ctx, appA, "ou_a"); err != nil || len(list) != 0 {
			t.Errorf("block list after invalid writes = %v (err %v), want empty", list, err)
		}
	}
}

// --- RemoveBlock ownership ---

// TestRemoveBlockOwnershipScoped: a User_Key can only unblock its own entries; a
// remove by another open_id — or by the same open_id under another App_ID —
// reports removed=false and leaves the owner's block intact (requirement 12.6).
func TestRemoveBlockOwnershipScoped(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.BlockReceiver(ctx, appA, "ou_a", "victim@example.com"); err != nil {
		t.Fatalf("BlockReceiver: %v", err)
	}

	// ou_b cannot remove ou_a's block.
	removed, err := o.RemoveBlockReceiver(ctx, appA, "ou_b", "victim@example.com")
	if err != nil {
		t.Fatalf("RemoveBlockReceiver by non-owner: %v", err)
	}
	if removed {
		t.Fatalf("non-owner RemoveBlockReceiver removed=true; must be ownership-scoped")
	}
	// The same open_id under another App_ID cannot remove it either.
	removed, err = o.RemoveBlockReceiver(ctx, appB, "ou_a", "victim@example.com")
	if err != nil {
		t.Fatalf("RemoveBlockReceiver across App_IDs: %v", err)
	}
	if removed {
		t.Fatalf("cross-App RemoveBlockReceiver removed=true; must be User_Key scoped")
	}
	if list, _ := o.GetBlockedReceivers(ctx, appA, "ou_a"); !equalStrings(list, []string{"victim@example.com"}) {
		t.Errorf("ou_a receivers after non-owner removes = %v, want intact", list)
	}

	// Owner removes it.
	removed, err = o.RemoveBlockReceiver(ctx, appA, "ou_a", "Victim@Example.com") // mixed case normalizes to match
	if err != nil {
		t.Fatalf("RemoveBlockReceiver by owner: %v", err)
	}
	if !removed {
		t.Fatalf("owner RemoveBlockReceiver removed=false, want true")
	}
	if list, _ := o.GetBlockedReceivers(ctx, appA, "ou_a"); len(list) != 0 {
		t.Errorf("ou_a receivers after owner remove = %v, want empty", list)
	}
}

// --- Cache invalidation ---

// TestBlockCacheInvalidationReflectedInFilterHelper primes the HandleMail filter
// helper's cache, then blocks and unblocks, asserting the helper reflects each
// write. This is the core cache-invalidation contract: a stale cached set must
// not survive a Block/RemoveBlock write (requirements 6.7, 12.3).
func TestBlockCacheInvalidationReflectedInFilterHelper(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()
	own := userKey(appA, "ou_a")

	// Prime the cache with the empty set (fills the (appA, receiver, ou_a) key).
	if s := o.blockedReceivers(ctx, own); len(s) != 0 {
		t.Fatalf("initial blockedReceivers = %v, want empty", s)
	}

	// Block → the previously cached empty set must be invalidated so the next
	// read reloads and sees the new entry.
	if _, err := o.BlockReceiver(ctx, own.AppID, own.LarkID, "r@example.com"); err != nil {
		t.Fatalf("BlockReceiver: %v", err)
	}
	if _, ok := o.blockedReceivers(ctx, own)["r@example.com"]; !ok {
		t.Fatalf("blockedReceivers did not reflect the block; cache not invalidated")
	}
	// The same open_id under another App_ID must NOT observe it (requirement 12.2).
	if s := o.blockedReceivers(ctx, userKey(appB, "ou_a")); len(s) != 0 {
		t.Fatalf("another App's cache slot observed the block: %v", s)
	}

	// Unblock → the cached set with the entry must be invalidated so the next
	// read reflects the removal.
	if _, err := o.RemoveBlockReceiver(ctx, own.AppID, own.LarkID, "r@example.com"); err != nil {
		t.Fatalf("RemoveBlockReceiver: %v", err)
	}
	if s := o.blockedReceivers(ctx, own); len(s) != 0 {
		t.Fatalf("blockedReceivers after unblock = %v, want empty; cache not invalidated", s)
	}
}

// TestGetBlockedAndFilterShareCache verifies the UI-facing GetBlocked* reader and
// the HandleMail filter helper share one cache + invalidation: a Block observed
// through one path is observed through the other.
func TestGetBlockedAndFilterShareCache(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()
	own := userKey(appA, "ou_a")

	// Prime via the UI reader.
	if list, err := o.GetBlockedSenders(ctx, own.AppID, own.LarkID); err != nil || len(list) != 0 {
		t.Fatalf("initial GetBlockedSenders = %v (err %v), want empty", list, err)
	}
	// Block via the domain op.
	if _, err := o.BlockSender(ctx, own.AppID, own.LarkID, "s@example.com"); err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	// Both the filter helper and the UI reader must now see it.
	if _, ok := o.blockedSenders(ctx, own)["s@example.com"]; !ok {
		t.Errorf("filter helper does not see the block after invalidation")
	}
	if list, err := o.GetBlockedSenders(ctx, own.AppID, own.LarkID); err != nil || !equalStrings(list, []string{"s@example.com"}) {
		t.Errorf("GetBlockedSenders = %v (err %v), want [s@example.com]", list, err)
	}
}

// TestGetBlockedReturnsDefensiveCopy: mutating the slice returned by GetBlocked*
// must not corrupt the cached list (a later read returns the unmutated value).
func TestGetBlockedReturnsDefensiveCopy(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	if _, err := o.BlockSender(ctx, appA, "ou_a", "b@example.com"); err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	if _, err := o.BlockSender(ctx, appA, "ou_a", "a@example.com"); err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	first, err := o.GetBlockedSenders(ctx, appA, "ou_a")
	if err != nil {
		t.Fatalf("GetBlockedSenders: %v", err)
	}
	// Corrupt the returned slice.
	for i := range first {
		first[i] = "MUTATED"
	}
	second, err := o.GetBlockedSenders(ctx, appA, "ou_a")
	if err != nil {
		t.Fatalf("GetBlockedSenders (2nd): %v", err)
	}
	want := []string{"a@example.com", "b@example.com"}
	if !equalStrings(second, want) {
		t.Errorf("cache corrupted by caller mutation: got %v, want %v", second, want)
	}
}

// TestBlockedHelperToleratesDBErrorButGetBlockedPropagates covers the deliberate
// contrast (requirement 6.7 vs the UI-facing read): with a broken DB and a cold
// cache, the HandleMail filter helper tolerates the error as an empty set, while
// the UI-facing GetBlocked* reader propagates it.
func TestBlockedHelperToleratesDBErrorButGetBlockedPropagates(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()

	// Break the DB so every read fails. The cache is cold for ou_fresh, so both
	// readers take the DB path.
	if err := o.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	// Best-effort filter helper: tolerated as empty + log (requirement 6.7).
	if s := o.blockedReceivers(ctx, userKey(appA, "ou_fresh")); len(s) != 0 {
		t.Errorf("blockedReceivers on broken DB = %v, want empty (tolerated)", s)
	}
	// UI-facing authoritative read: error propagates.
	if _, err := o.GetBlockedReceivers(ctx, appA, "ou_fresh"); err == nil {
		t.Errorf("GetBlockedReceivers on broken DB = nil error, want propagated error")
	}
}

// --- No UI from domain/block methods (requirement 18.4) ---

// TestDomainAndBlockOpsSendNoUI registers ONE spy Sender per App and exercises
// every domain / block method, asserting no App's sender is ever called: these
// methods return results, and the channel layer renders UI.
func TestDomainAndBlockOpsSendNoUI(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()
	spyA, spyB := &spySender{}, &spySender{}
	registerApp(t, o, appA, spyA, nil)
	registerApp(t, o, appB, spyB, nil)

	if _, err := o.Bind(ctx, appA, "ou_a", "d1.com"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if _, err := o.BindDefault(ctx, appA, "ou_a"); err != nil {
		t.Fatalf("BindDefault: %v", err)
	}
	if _, err := o.GetUserDomains(ctx, appA, "ou_a"); err != nil {
		t.Fatalf("GetUserDomains: %v", err)
	}
	if _, err := o.GetAllDomainCount(ctx); err != nil {
		t.Fatalf("GetAllDomainCount: %v", err)
	}
	if _, err := o.RemoveDomain(ctx, appA, "ou_a", "d1.com"); err != nil {
		t.Fatalf("RemoveDomain: %v", err)
	}
	if _, err := o.BlockSender(ctx, appA, "ou_a", "x@example.com"); err != nil {
		t.Fatalf("BlockSender: %v", err)
	}
	if _, err := o.BlockDomain(ctx, appA, "ou_a", "spam.com"); err != nil {
		t.Fatalf("BlockDomain: %v", err)
	}
	if _, err := o.BlockReceiver(ctx, appA, "ou_a", "y@example.com"); err != nil {
		t.Fatalf("BlockReceiver: %v", err)
	}
	if _, err := o.GetBlockedSenders(ctx, appA, "ou_a"); err != nil {
		t.Fatalf("GetBlockedSenders: %v", err)
	}
	if _, err := o.RemoveBlockSender(ctx, appA, "ou_a", "x@example.com"); err != nil {
		t.Fatalf("RemoveBlockSender: %v", err)
	}
	if _, err := o.RemoveBlockDomain(ctx, appA, "ou_a", "spam.com"); err != nil {
		t.Fatalf("RemoveBlockDomain: %v", err)
	}
	if _, err := o.RemoveBlockReceiver(ctx, appA, "ou_a", "y@example.com"); err != nil {
		t.Fatalf("RemoveBlockReceiver: %v", err)
	}
	if err := o.SetUserLang(ctx, appA, "ou_a", "en", db.LangSourceManual); err != nil {
		t.Fatalf("SetUserLang: %v", err)
	}
	if _, _, _, err := o.GetUserLang(ctx, appA, "ou_a"); err != nil {
		t.Fatalf("GetUserLang: %v", err)
	}

	if n := spyA.count(); n != 0 {
		t.Fatalf("domain/block ops sent %d UI message(s) through appA's Sender; must send none", n)
	}
	if n := spyB.count(); n != 0 {
		t.Fatalf("appB's Sender was called %d time(s) by appA's domain ops", n)
	}
}

// --- Property tests (math/rand, matching the repo convention) ---

// TestBlockOpsProperty applies a random sequence of Block / RemoveBlock across
// categories, User_Keys, and raw targets, and checks GetBlocked* against an
// in-memory model after every mutation: set semantics (idempotent add, scoped
// delete), stable sorted order, User_Key scoping — including the same open_id
// under two App_IDs, which must stay two independent lists (requirements 12.1,
// 12.2) — and cache consistency (the cached read always matches the model because
// writes invalidate the key).
func TestBlockOpsProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(101))

	// The third owner deliberately reuses the first one's open_id under the OTHER
	// App_ID, so every iteration also exercises cross-App isolation.
	owners := []Owner{
		userKey(appA, "ou_a"),
		userKey(appA, "ou_b"),
		userKey(appB, "ou_a"),
	}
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
	block := func(o *IO, ctx context.Context, cat blockCategory, own Owner, raw string) (string, error) {
		switch cat {
		case catSender:
			return o.BlockSender(ctx, own.AppID, own.LarkID, raw)
		case catDomain:
			return o.BlockDomain(ctx, own.AppID, own.LarkID, raw)
		default:
			return o.BlockReceiver(ctx, own.AppID, own.LarkID, raw)
		}
	}
	removeBlock := func(o *IO, ctx context.Context, cat blockCategory, own Owner, raw string) (bool, error) {
		switch cat {
		case catSender:
			return o.RemoveBlockSender(ctx, own.AppID, own.LarkID, raw)
		case catDomain:
			return o.RemoveBlockDomain(ctx, own.AppID, own.LarkID, raw)
		default:
			return o.RemoveBlockReceiver(ctx, own.AppID, own.LarkID, raw)
		}
	}
	get := func(o *IO, ctx context.Context, cat blockCategory, own Owner) ([]string, error) {
		switch cat {
		case catSender:
			return o.GetBlockedSenders(ctx, own.AppID, own.LarkID)
		case catDomain:
			return o.GetBlockedDomains(ctx, own.AppID, own.LarkID)
		default:
			return o.GetBlockedReceivers(ctx, own.AppID, own.LarkID)
		}
	}

	o := newTestIO(t)
	ctx := context.Background()

	// model[cat][owner] = set of normalized targets.
	model := map[blockCategory]map[Owner]map[string]struct{}{}
	for _, c := range cats {
		model[c] = map[Owner]map[string]struct{}{}
		for _, own := range owners {
			model[c][own] = map[string]struct{}{}
		}
	}

	for i := 0; i < 400; i++ {
		cat := cats[rng.Intn(len(cats))]
		own := owners[rng.Intn(len(owners))]
		raw := rawByCat[cat][rng.Intn(len(rawByCat[cat]))]
		norm, nerr := normFor(cat, raw)
		if nerr != nil {
			t.Fatalf("iter %d: normalize %q: %v", i, raw, nerr)
		}

		if rng.Intn(2) == 0 {
			// Block (idempotent add).
			target, err := block(o, ctx, cat, own, raw)
			if err != nil {
				t.Fatalf("iter %d: block %s/%+v/%q: %v", i, cat, own, raw, err)
			}
			if target != norm {
				t.Fatalf("iter %d: block returned %q, want normalized %q", i, target, norm)
			}
			model[cat][own][norm] = struct{}{}
		} else {
			// RemoveBlock (scoped delete). removed must match prior membership.
			_, existed := model[cat][own][norm]
			removed, err := removeBlock(o, ctx, cat, own, raw)
			if err != nil {
				t.Fatalf("iter %d: remove %s/%+v/%q: %v", i, cat, own, raw, err)
			}
			if removed != existed {
				t.Fatalf("iter %d: remove %s/%+v/%q removed=%v, want %v", i, cat, own, raw, removed, existed)
			}
			delete(model[cat][own], norm)
		}

		// Verify the mutated (cat, owner) list matches the model (order + members).
		want := setToSorted(model[cat][own])
		got, err := get(o, ctx, cat, own)
		if err != nil {
			t.Fatalf("iter %d: get %s/%+v: %v", i, cat, own, err)
		}
		if !equalStrings(got, want) {
			t.Fatalf("iter %d: get %s/%+v = %v, want %v", i, cat, own, got, want)
		}
	}

	// Final full check across every (cat, owner): scoping + stable order.
	for _, c := range cats {
		for _, own := range owners {
			want := setToSorted(model[c][own])
			got, err := get(o, ctx, c, own)
			if err != nil {
				t.Fatalf("final get %s/%+v: %v", c, own, err)
			}
			if !equalStrings(got, want) {
				t.Fatalf("final get %s/%+v = %v, want %v", c, own, got, want)
			}
		}
	}
}

// TestDomainBindRemoveProperty applies a random sequence of Bind / RemoveDomain
// and checks the DB and the in-memory routing map stay consistent with a model:
// a domain is owned by its first binder (cross-User_Key binds rejected, map
// unchanged — including across App_IDs, since `domain` is globally unique), an
// owner's remove clears the map, and lookups match ownership.
func TestDomainBindRemoveProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(202))

	owners := []Owner{
		userKey(appA, "ou_a"),
		userKey(appA, "ou_b"),
		userKey(appB, "ou_a"),
	}
	domains := []string{"da.com", "db.com", "dc.com", "dd.com"}

	o := newTestIO(t)
	ctx := context.Background()

	owner := map[string]Owner{} // normalized domain -> current owner (or absent)

	for i := 0; i < 400; i++ {
		own := owners[rng.Intn(len(owners))]
		dom := domains[rng.Intn(len(domains))]

		if rng.Intn(2) == 0 {
			// Bind.
			cur, bound := owner[dom]
			_, err := o.Bind(ctx, own.AppID, own.LarkID, dom)
			switch {
			case bound && cur != own:
				if !errors.Is(err, db.ErrDomainBoundToOther) {
					t.Fatalf("iter %d: bind %s by %+v (owned by %+v) err=%v, want ErrDomainBoundToOther", i, dom, own, cur, err)
				}
			default:
				if err != nil {
					t.Fatalf("iter %d: bind %s by %+v: %v", i, dom, own, err)
				}
				owner[dom] = own
			}
		} else {
			// RemoveDomain (User_Key scoped).
			cur, bound := owner[dom]
			removed, err := o.RemoveDomain(ctx, own.AppID, own.LarkID, dom)
			if err != nil {
				t.Fatalf("iter %d: remove %s by %+v: %v", i, dom, own, err)
			}
			wantRemoved := bound && cur == own
			if removed != wantRemoved {
				t.Fatalf("iter %d: remove %s by %+v removed=%v, want %v", i, dom, own, removed, wantRemoved)
			}
			if wantRemoved {
				delete(owner, dom)
			}
		}

		// The in-memory routing map must match the model exactly.
		gotOwner, ok := o.lookupDomainOwner(dom)
		wantOwner, wantOK := owner[dom]
		if ok != wantOK || (ok && gotOwner != wantOwner) {
			t.Fatalf("iter %d: lookup(%s) = %+v,%v; want %+v,%v", i, dom, gotOwner, ok, wantOwner, wantOK)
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

// domainBoundInDB reports whether domain is bound to own in the DB, the
// authoritative store the in-memory routing map must agree with.
func domainBoundInDB(ctx context.Context, o *IO, domain string, own Owner) (bool, error) {
	appID, larkID, found, err := o.db.SelectByDomain(ctx, domain)
	if err != nil {
		return false, err
	}
	return found && appID == own.AppID && larkID == own.LarkID, nil
}

// TestDomainWriteMapDBConsistencyConcurrent exercises P1-2: Bind and RemoveDomain
// for the SAME User_Key and domain run concurrently for many rounds.
// domainWriteMu serializes the whole "DB change + map change" of each op, so
// after every round the in-memory map and the DB MUST agree — map-has-route iff
// DB-has-binding — regardless of which op won. On the pre-fix code the two steps
// could interleave to leave a ghost route (map yes / DB no) or a lost delivery
// (DB yes / map no). The test does no unsynchronized shared access of its own, so
// it is race-safe under CI's -race run as well.
func TestDomainWriteMapDBConsistencyConcurrent(t *testing.T) {
	o := newTestIO(t)
	ctx := context.Background()
	own := userKey(appA, "ou_race")
	const domain = "race.example.com"

	for round := 0; round < 200; round++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			// Single User_Key, so a cross-user conflict is impossible: any error is
			// a real failure. (t.Errorf is safe to call from a goroutine.)
			if _, err := o.Bind(ctx, own.AppID, own.LarkID, domain); err != nil {
				t.Errorf("round %d: Bind: %v", round, err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := o.RemoveDomain(ctx, own.AppID, own.LarkID, domain); err != nil {
				t.Errorf("round %d: RemoveDomain: %v", round, err)
			}
		}()
		wg.Wait()

		_, inMap := o.lookupDomainOwner(domain)
		inDB, err := domainBoundInDB(ctx, o, domain, own)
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
	key := blockCacheKey(appA, catSender, "u1")

	// (a) capture the global generation counter.
	gen := o.blockGenSnapshot()
	// (b) simulate a concurrent write between the capture and the fill; this
	// bumps the global counter.
	o.invalidateBlockCache(appA, catSender, "u1")
	// (c) a fill with the now-stale counter must be dropped.
	o.fillBlockCache(appA, catSender, "u1", gen, []string{"stale@example.com"})

	if _, ok := o.blockCache.Get(key); ok {
		t.Fatalf("stale fill was cached despite an intervening invalidate (P1-3)")
	}
}

// TestBlockCacheFillGuardAllowsCurrentFill is the positive case: a fill whose
// captured counter still matches (no intervening invalidate) populates the cache.
func TestBlockCacheFillGuardAllowsCurrentFill(t *testing.T) {
	o := newTestIO(t)
	key := blockCacheKey(appA, catDomain, "u1")

	gen := o.blockGenSnapshot()
	o.fillBlockCache(appA, catDomain, "u1", gen, []string{"blocked.example"})

	v, ok := o.blockCache.Get(key)
	if !ok {
		t.Fatalf("current-generation fill was not cached")
	}
	list, ok := v.([]string)
	if !ok || !equalStrings(list, []string{"blocked.example"}) {
		t.Fatalf("cached value = %v, want [blocked.example]", v)
	}
}

// TestBlockCacheKeyIsAppScoped covers requirements 12.2 / 12.3: the App_ID is
// part of the cache key, so the same (category, open_id) under two App_IDs
// occupies two distinct slots and neither read can ever observe the other's list.
func TestBlockCacheKeyIsAppScoped(t *testing.T) {
	o := newTestIO(t)

	keyA := blockCacheKey(appA, catSender, "u1")
	keyB := blockCacheKey(appB, catSender, "u1")
	if keyA == keyB {
		t.Fatalf("cache keys collide across App_IDs: %q", keyA)
	}

	gen := o.blockGenSnapshot()
	o.fillBlockCache(appA, catSender, "u1", gen, []string{"a@example.com"})
	if _, ok := o.blockCache.Get(keyB); ok {
		t.Fatalf("appB's slot was filled by appA's fill")
	}
	v, ok := o.blockCache.Get(keyA)
	if !ok {
		t.Fatalf("appA's own slot was not filled")
	}
	if list, _ := v.([]string); !equalStrings(list, []string{"a@example.com"}) {
		t.Fatalf("appA cached value = %v, want [a@example.com]", v)
	}
}

// TestBlockCacheFillGuardCrossKeyPessimism documents the intentional tradeoff of
// the single global counter (P1-3): an invalidate of a DIFFERENT key still bumps
// the one counter, so an in-flight fill of an unrelated key captured before it is
// also dropped. This is pessimistic across keys (and across Apps) but strictly
// correct — a dropped fill just means the next read reloads.
func TestBlockCacheFillGuardCrossKeyPessimism(t *testing.T) {
	o := newTestIO(t)
	key := blockCacheKey(appA, catSender, "u1")

	// Capture the counter, then invalidate a DIFFERENT key/category/App.
	gen := o.blockGenSnapshot()
	o.invalidateBlockCache(appB, catDomain, "other")
	// The fill of the ORIGINAL key carries the now-stale counter and is dropped.
	o.fillBlockCache(appA, catSender, "u1", gen, []string{"blocked@example.com"})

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
	if list, err := o.loadBlockList(ctx, appA, catSender, "ou_p"); err != nil || len(list) != 0 {
		t.Fatalf("prime loadBlockList = %v (err %v), want empty", list, err)
	}
	// Add a block directly in the DB (bypassing BlockSender so the cache is not
	// auto-invalidated), then invalidate the key ourselves.
	if err := o.db.InsertBlockSender(ctx, appA, "ou_p", "x@example.com"); err != nil {
		t.Fatalf("InsertBlockSender: %v", err)
	}
	o.invalidateBlockCache(appA, catSender, "ou_p")

	got, err := o.loadBlockList(ctx, appA, catSender, "ou_p")
	if err != nil {
		t.Fatalf("loadBlockList after invalidate: %v", err)
	}
	if !equalStrings(got, []string{"x@example.com"}) {
		t.Fatalf("loadBlockList after invalidate = %v, want [x@example.com]", got)
	}
}
