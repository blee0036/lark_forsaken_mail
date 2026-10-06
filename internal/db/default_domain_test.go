package db

import (
	"context"
	"database/sql"
	"errors"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// seqGenerator returns a random-name generator that yields the given labels in
// order and repeats the last one thereafter. It is safe for concurrent use so
// it can be injected into DB.randName for deterministic tests, including forcing
// a domain_user collision on the first label.
func seqGenerator(labels ...string) func() string {
	var mu sync.Mutex
	i := 0
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		s := labels[i]
		if i < len(labels)-1 {
			i++
		}
		return s
	}
}

// defaultDomainOf reads the User_Key's default_domain row directly. The lookup
// carries app_id because (app_id, lark_id) is the primary key: the same open_id
// under two Apps has two independent defaults (requirement 4.3).
func defaultDomainOf(t *testing.T, d *DB, appID, larkID string) (string, bool) {
	t.Helper()
	var dom string
	err := d.db.QueryRow(
		`SELECT domain FROM default_domain WHERE app_id = ? AND lark_id = ?`, appID, larkID,
	).Scan(&dom)
	if err == sql.ErrNoRows {
		return "", false
	}
	if err != nil {
		t.Fatalf("query default_domain for %s/%s: %v", appID, larkID, err)
	}
	return dom, true
}

// countDefaultDomainForUser returns how many default_domain rows exist for a
// User_Key (must always be 0 or 1 per requirements 3.5 / 4.3 / 16.10).
func countDefaultDomainForUser(t *testing.T, d *DB, appID, larkID string) int {
	t.Helper()
	var n int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM default_domain WHERE app_id = ? AND lark_id = ?`, appID, larkID,
	).Scan(&n); err != nil {
		t.Fatalf("count default_domain for %s/%s: %v", appID, larkID, err)
	}
	return n
}

func TestBindDefaultDomainTxRoutableAndIdempotent(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const (
		larkID = "ou_quickstart"
		// The allocation parent is the calling App's config.DefaultMailDomain,
		// not the MX host.
		defaultMailDomain = "example.com"
	)

	got, err := d.BindDefaultDomainTx(ctx, appA, larkID, defaultMailDomain)
	if err != nil {
		t.Fatalf("first BindDefaultDomainTx: %v", err)
	}
	// The generated domain must be a subdomain of defaultMailDomain.
	if !strings.HasSuffix(got, "."+defaultMailDomain) || got == "."+defaultMailDomain {
		t.Fatalf("bound domain %q is not a <label>.%s subdomain", got, defaultMailDomain)
	}

	// It must be routable: SelectByDomain resolves it back to the full User_Key.
	ownerApp, owner, found, err := d.SelectByDomain(ctx, got)
	if err != nil || !found {
		t.Fatalf("SelectByDomain(%q): found=%v err=%v", got, found, err)
	}
	if ownerApp != appA || owner != larkID {
		t.Errorf("routing owner = (%q,%q), want (%q,%q)", ownerApp, owner, appA, larkID)
	}

	// A second call is idempotent: same domain, no new rows.
	got2, err := d.BindDefaultDomainTx(ctx, appA, larkID, defaultMailDomain)
	if err != nil {
		t.Fatalf("second BindDefaultDomainTx: %v", err)
	}
	if got2 != got {
		t.Errorf("idempotent bind returned %q, want %q", got2, got)
	}
	if n := countRows(t, d, "default_domain"); n != 1 {
		t.Errorf("default_domain count = %d, want 1", n)
	}
	if n := countRows(t, d, "domain_user"); n != 1 {
		t.Errorf("domain_user count = %d, want 1", n)
	}
}

// TestGenerateDomainLabelTiers verifies the tiered fallback generator
// (requirement 3.5): each attempt band produces the expected, DNS-safe label
// shape, escalating from a bare common Name to adjective-Name to an opaque
// random label. generateDomainLabel only reads d.randName, so a zero-value *DB
// (randName nil) exercises the real generator without opening a database.
func TestGenerateDomainLabelTiers(t *testing.T) {
	d := &DB{} // randName nil => real tiered generator

	dnsSafe := func(label string) {
		t.Helper()
		if n := len(label); n < 1 || n > 63 {
			t.Fatalf("label %q length %d outside the DNS label range 1..63", label, n)
		}
	}

	tiers := []struct {
		name     string
		lo, hi   int // attempt range [lo, hi)
		pattern  *regexp.Regexp
		wantDesc string
	}{
		{"name", 0, bindNameAttempts, regexp.MustCompile(`^[a-z]+$`), "bare lowercase name"},
		{"adj-name", bindNameAttempts, bindNameAttempts + bindAdjNameAttempts, regexp.MustCompile(`^[a-z]+-[a-z]+$`), "adjective-name"},
		{"random", bindNameAttempts + bindAdjNameAttempts, bindMaxNameAttempts, regexp.MustCompile(`^[a-z][a-z0-9]*$`), "opaque random label"},
	}

	for _, tier := range tiers {
		seen := make(map[string]struct{})
		for attempt := tier.lo; attempt < tier.hi; attempt++ {
			for r := 0; r < 100; r++ {
				label := d.generateDomainLabel(attempt)
				if !tier.pattern.MatchString(label) {
					t.Fatalf("tier %s attempt %d: label %q, want %s", tier.name, attempt, label, tier.wantDesc)
				}
				dnsSafe(label)
				seen[label] = struct{}{}
			}
		}
		if len(seen) == 1 {
			t.Fatalf("tier %s produced a single constant label across all draws", tier.name)
		}
	}
}

// TestBindDefaultDomainTxConcurrentSameUser is the correctness-critical test:
// many goroutines racing on the same User_Key must all receive the identical
// domain, and the database must end with exactly one default_domain row and one
// domain_user row for that User_Key — no leftover random domains from race losers
// (requirement 3.5). A shared *DB (connection pool) is used so BEGIN IMMEDIATE
// contention is real.
func TestBindDefaultDomainTxConcurrentSameUser(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const (
		larkID     = "ou_race"
		mailDomain = "example.com"
		n          = 40
	)

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]string, n)
	errs := make([]error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start // fire together for maximum contention
			results[idx], errs[idx] = d.BindDefaultDomainTx(ctx, appA, larkID, mailDomain)
		}(i)
	}
	close(start)
	wg.Wait()

	first := ""
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: BindDefaultDomainTx: %v", i, errs[i])
		}
		if first == "" {
			first = results[i]
		} else if results[i] != first {
			t.Fatalf("goroutine %d returned %q, want the shared domain %q", i, results[i], first)
		}
	}
	if first == "" {
		t.Fatal("no domain returned")
	}

	// Exactly one default_domain row and one domain_user row for the User_Key:
	// losers must have rolled back their speculative random domain_user inserts.
	if got := countDefaultDomainForUser(t, d, appA, larkID); got != 1 {
		t.Errorf("default_domain rows for user = %d, want 1", got)
	}
	if got := countRows(t, d, "default_domain"); got != 1 {
		t.Errorf("default_domain total rows = %d, want 1", got)
	}
	doms, err := d.SelectUserDomains(ctx, appA, larkID)
	if err != nil {
		t.Fatalf("SelectUserDomains: %v", err)
	}
	if len(doms) != 1 {
		t.Errorf("domain_user rows for user = %v (len %d), want exactly 1 (no leftover loser domains)", doms, len(doms))
	}
	if len(doms) == 1 && doms[0] != first {
		t.Errorf("the single bound domain %q != returned default %q", doms[0], first)
	}
	// The winning default must equal what callers observed.
	if dom, ok := defaultDomainOf(t, d, appA, larkID); !ok || dom != first {
		t.Errorf("stored default = (%q,%v), want (%q,true)", dom, ok, first)
	}
}

// TestBindDefaultDomainTxSelfHeal verifies the FK cascade self-heal path
// (requirements 3.4, 3.5): after the default domain is unbound (DeleteDomainOwned
// cascades to default_domain), the next call generates a fresh routable domain.
func TestBindDefaultDomainTxSelfHeal(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const (
		larkID     = "ou_heal"
		mailDomain = "example.com"
	)
	d.randName = seqGenerator("first", "second")

	first, err := d.BindDefaultDomainTx(ctx, appA, larkID, mailDomain)
	if err != nil {
		t.Fatalf("first bind: %v", err)
	}
	if first != "first."+mailDomain {
		t.Fatalf("first bind = %q, want first.%s", first, mailDomain)
	}

	// Unbind the default domain; the FK ON DELETE CASCADE must clear
	// default_domain so the next bind sees no default.
	deleted, err := d.DeleteDomainOwned(ctx, first, appA, larkID)
	if err != nil || !deleted {
		t.Fatalf("DeleteDomainOwned(%q): deleted=%v err=%v", first, deleted, err)
	}
	if got := countDefaultDomainForUser(t, d, appA, larkID); got != 0 {
		t.Fatalf("default_domain rows for user after unbind = %d, want 0 (cascade did not fire)", got)
	}

	// Re-binding generates a NEW routable domain.
	second, err := d.BindDefaultDomainTx(ctx, appA, larkID, mailDomain)
	if err != nil {
		t.Fatalf("second bind: %v", err)
	}
	if second == first {
		t.Errorf("self-heal returned the same domain %q; want a freshly generated one", second)
	}
	if second != "second."+mailDomain {
		t.Errorf("second bind = %q, want second.%s", second, mailDomain)
	}
	if got := countDefaultDomainForUser(t, d, appA, larkID); got != 1 {
		t.Errorf("default_domain rows for user = %d, want 1", got)
	}
}

// TestBindDefaultDomainTxRegeneratesOnCollision forces the domain_user
// regenerate path: the first generated label is already bound (to another user),
// so the bind must skip it and use the next label — without disturbing the
// pre-existing binding (requirement 3.5 "regenerate name on conflict"). The
// pre-existing binding is deliberately owned by a *different App*, because the
// domain column is UNIQUE across the whole database: a candidate collides with
// the domains of every App, not just the caller's.
func TestBindDefaultDomainTxRegeneratesOnCollision(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const mailDomain = "example.com"

	// Pre-bind "taken.example.com" to a different user of a different App.
	if err := d.InsertDomain(ctx, "taken."+mailDomain, appB, "ou_other"); err != nil {
		t.Fatalf("seed taken domain: %v", err)
	}

	// The generator offers the taken label first, then a free one.
	d.randName = seqGenerator("taken", "free")

	got, err := d.BindDefaultDomainTx(ctx, appA, "ou_me", mailDomain)
	if err != nil {
		t.Fatalf("BindDefaultDomainTx: %v", err)
	}
	if got != "free."+mailDomain {
		t.Fatalf("bound %q, want free.%s (should have regenerated past the taken label)", got, mailDomain)
	}

	// The pre-existing binding must be untouched, App_ID included.
	ownerApp, owner, found, err := d.SelectByDomain(ctx, "taken."+mailDomain)
	if err != nil || !found {
		t.Fatalf("SelectByDomain(taken): found=%v err=%v", found, err)
	}
	if ownerApp != appB || owner != "ou_other" {
		t.Errorf("taken.%s owner = (%q,%q), want (%q,ou_other)", mailDomain, ownerApp, owner, appB)
	}
	if got := countDefaultDomainForUser(t, d, appA, "ou_me"); got != 1 {
		t.Errorf("default_domain rows for appA/ou_me = %d, want 1", got)
	}
	// ou_other must have no default domain (only a plain domain binding).
	if got := countDefaultDomainForUser(t, d, appB, "ou_other"); got != 0 {
		t.Errorf("default_domain rows for appB/ou_other = %d, want 0", got)
	}
}

// TestBindDefaultDomainTxExhaustedCandidates covers requirement 6.12: when every
// generated candidate collides, the bind reports ErrNoDefaultDomainAvailable and
// leaves NO new row behind. A single-label generator makes every attempt collide
// with one pre-seeded domain.
func TestBindDefaultDomainTxExhaustedCandidates(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const mailDomain = "example.com"

	if err := d.InsertDomain(ctx, "onlylabel."+mailDomain, appB, "ou_squatter"); err != nil {
		t.Fatalf("seed taken domain: %v", err)
	}
	d.randName = seqGenerator("onlylabel") // every attempt collides

	_, err := d.BindDefaultDomainTx(ctx, appA, "ou_me", mailDomain)
	if !errors.Is(err, ErrNoDefaultDomainAvailable) {
		t.Fatalf("BindDefaultDomainTx: err = %v, want ErrNoDefaultDomainAvailable", err)
	}
	// Nothing new: only the pre-seeded squatter row survives, and no default.
	if got := countRows(t, d, "domain_user"); got != 1 {
		t.Errorf("domain_user rows = %d, want 1 (the failed bind must leave nothing behind)", got)
	}
	if got := countRows(t, d, "default_domain"); got != 0 {
		t.Errorf("default_domain rows = %d, want 0", got)
	}
}

// TestBindDefaultDomainTxDistinctUsers confirms different User_Keys each get
// their own single default domain — including the same open_id under two Apps,
// which is two users with two independent defaults (requirement 4.3).
func TestBindDefaultDomainTxDistinctUsers(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const mailDomain = "example.com"

	a, err := d.BindDefaultDomainTx(ctx, appA, "ou_a", mailDomain)
	if err != nil {
		t.Fatalf("bind appA/ou_a: %v", err)
	}
	b, err := d.BindDefaultDomainTx(ctx, appA, "ou_b", mailDomain)
	if err != nil {
		t.Fatalf("bind appA/ou_b: %v", err)
	}
	if a == b {
		t.Errorf("distinct users shared a default domain %q", a)
	}

	// The SAME open_id under appB is a different user: it gets its own default,
	// and appA's default is untouched.
	crossApp, err := d.BindDefaultDomainTx(ctx, appB, "ou_a", mailDomain)
	if err != nil {
		t.Fatalf("bind appB/ou_a: %v", err)
	}
	if crossApp == a {
		t.Errorf("the same open_id under appB reused appA's default domain %q", a)
	}
	if got, ok := defaultDomainOf(t, d, appA, "ou_a"); !ok || got != a {
		t.Errorf("appA/ou_a default = (%q,%v), want (%q,true)", got, ok, a)
	}
	if got, ok := defaultDomainOf(t, d, appB, "ou_a"); !ok || got != crossApp {
		t.Errorf("appB/ou_a default = (%q,%v), want (%q,true)", got, ok, crossApp)
	}
	if got := countRows(t, d, "default_domain"); got != 3 {
		t.Errorf("default_domain count = %d, want 3", got)
	}
}

// TestBindDefaultDomainTxConcurrentProperty generalizes the concurrency
// guarantee across randomized fan-out sizes: for every shape, all concurrent
// callers for one User_Key return the same domain and exactly one row remains in
// each table for that User_Key (requirement 3.5). Half the iterations race the
// same open_id under both Apps simultaneously, so the (app_id, lark_id) conflict
// target — not lark_id alone — is what linearizes the race.
func TestBindDefaultDomainTxConcurrentProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	const mailDomain = "example.com"

	for iter := 0; iter < 12; iter++ {
		d := newTestDB(t)
		ctx := context.Background()
		const larkID = "ou_p"

		// The set of Apps racing on the same open_id at the same time.
		racingApps := []string{appA}
		if iter%2 == 1 {
			racingApps = []string{appA, appB}
		}
		n := 4 + rng.Intn(21) // 4..24 concurrent callers per App

		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make(map[string][]string, len(racingApps))
		errs := make(map[string][]error, len(racingApps))
		for _, appID := range racingApps {
			results[appID] = make([]string, n)
			errs[appID] = make([]error, n)
		}
		wg.Add(n * len(racingApps))
		for _, appID := range racingApps {
			for i := 0; i < n; i++ {
				go func(appID string, idx int) {
					defer wg.Done()
					<-start
					results[appID][idx], errs[appID][idx] = d.BindDefaultDomainTx(ctx, appID, larkID, mailDomain)
				}(appID, i)
			}
		}
		close(start)
		wg.Wait()

		winners := make(map[string]string, len(racingApps))
		for _, appID := range racingApps {
			first := ""
			for i := 0; i < n; i++ {
				if errs[appID][i] != nil {
					t.Fatalf("iter %d %s goroutine %d: %v", iter, appID, i, errs[appID][i])
				}
				if first == "" {
					first = results[appID][i]
				} else if results[appID][i] != first {
					t.Fatalf("iter %d %s: goroutine %d returned %q, want %q", iter, appID, i, results[appID][i], first)
				}
			}
			winners[appID] = first

			if got := countDefaultDomainForUser(t, d, appID, larkID); got != 1 {
				t.Fatalf("iter %d %s: default_domain rows for user = %d, want 1", iter, appID, got)
			}
			doms, err := d.SelectUserDomains(ctx, appID, larkID)
			if err != nil {
				t.Fatalf("iter %d %s: SelectUserDomains: %v", iter, appID, err)
			}
			if len(doms) != 1 {
				t.Fatalf("iter %d %s: domain_user rows for user = %d, want 1 (no leftover loser domains)", iter, appID, len(doms))
			}
		}
		// Two Apps racing on the same open_id must end up with two different
		// domains: they are two independent users.
		if len(racingApps) == 2 && winners[appA] == winners[appB] {
			t.Fatalf("iter %d: appA and appB share the default domain %q for the same open_id", iter, winners[appA])
		}
		_ = d.Close()
	}
}
