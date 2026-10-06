package db

// default_domain_concurrency_test.go owns Property 5 of the multi-app-support
// design: the "quick start" flow allocates exactly ONE default domain per
// User_Key, no matter how many callers ask for it at the same time.
//
// For any set of User_Keys drawn from 1..3 Apps x 1..3 open_ids (with the same
// open_id deliberately present under several Apps) and any concurrency
// k in 1..20:
//
//   - all k concurrent quick starts for one User_Key return the identical
//     domain (requirement 6.7);
//   - that User_Key has exactly one default_domain row, and exactly one
//     domain_user row — a race loser's speculative random binding must not
//     survive (requirements 6.7, 6.12);
//   - domain_user never holds a duplicate domain, and its total row count is
//     exactly the seeded rows plus one per User_Key that was served, so no
//     orphan candidate lingers anywhere in the table;
//   - the returned domain is "<label>.<the calling App's default_mail_domain>";
//     each App is given its OWN allocation parent here, and none of them is the
//     config's mail_domain, so a domain built from the MX host instead of the
//     allocation parent falsifies the property (requirements 6.7, 6.13);
//   - a single quick start generates at most 16 candidates — asserted exactly,
//     not merely bounded: with the first j candidates taken, a sequential call
//     must consume precisely j+1 of them (requirement 6.8);
//   - when all 16 candidates collide the call returns
//     ErrNoDefaultDomainAvailable and leaves NO new row in either table
//     (requirement 6.12).
//
// How the collisions are injected: DB.randName is replaced with a deterministic
// source (qsdLabelSource). Before each group of concurrent callers it is armed
// to hand out j labels that were pre-bound to an unrelated squatter User_Key —
// under EVERY App's allocation parent, since the parent differs per App — and
// fresh unique labels afterwards. That is the "first j candidates collide"
// branch of the generator, j in 0..16.
//
// Why the per-call attempt budget is asserted on sequential calls: the candidate
// loop runs inside a BEGIN IMMEDIATE transaction, so concurrent callers
// serialize and a shared counter cannot attribute a generated label to a
// particular caller. Two sequential probes therefore carry that assertion —
// one with the generated j (exact count j+1, or the failure at 16) and one that
// always collides (exact count 16, failure, no rows) — while the concurrent
// groups carry the agreement and row-count assertions.
//
// Relationship to default_domain_test.go: that file's
// TestBindDefaultDomainTxConcurrentProperty races a hand-picked shape (one
// open_id, one or two Apps, seeded rand). This file generalizes over the App /
// open_id / concurrency / collision-prefix space and adds the attempt-budget and
// exhaustion assertions. Property 4's ownership and cascade invariants live in
// default_domain_fk_test.go and are not repeated here.
//
// Every package-level identifier in this file carries the `qsd` prefix (quick
// start default) so it cannot collide with the other test files of this package.
//
// Validates: Requirements 6.7, 6.8, 6.12, 6.13

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"
)

const (
	// qsdMinSuccessfulTests is the number of shapes the property must survive.
	// Task 7.10 requires at least 100.
	qsdMinSuccessfulTests = 100

	// The generator bounds of Property 5: 1..3 Apps, 1..3 open_ids per App,
	// concurrency 1..20. The collision prefix j runs 0..bindMaxNameAttempts, so
	// the exhaustion branch is inside the generated space too.
	qsdMaxApps        = 3
	qsdMaxOpenIDs     = 3
	qsdMaxConcurrency = 20

	// qsdMailHost is newTestConfig's mail_domain: the MX target / SMTP greeting
	// host. It is deliberately NOT any App's allocation parent here, so an
	// allocated domain that contains it was built from the wrong config field
	// (requirement 6.13).
	qsdMailHost = "example.com"

	// The squatter that owns every pre-taken candidate. It is a User_Key of its
	// own — a different App from every generated one — because the domain column
	// is unique database-wide: a candidate collides with the domains of all Apps.
	qsdSquatApp  = "app-p5-squat"
	qsdSquatLark = "ou-p5-squat"

	// qsdAlwaysTakenLabel is pre-bound under every App's allocation parent and
	// handed out by the always-collide arming, which drives the 16-of-16
	// exhaustion path deterministically in every sample.
	qsdAlwaysTakenLabel = "always-taken"

	// The two probe open_ids. Neither appears in qsdOpenIDs, so each probe acts
	// on a User_Key that has no default domain yet.
	qsdBudgetLark  = "ou-p5-budget"
	qsdExhaustLark = "ou-p5-exhaust"
)

// qsdOpenIDs is the shared open_id pool. Every App takes its open_ids from the
// SAME prefix of this slice, so as soon as a shape draws more than one App the
// identical open_id exists under several Apps — the case (app_id, lark_id) keying
// exists for (requirement 4.3).
var qsdOpenIDs = []string{"ou-shared", "ou-second", "ou-third"}

// qsdLabelPattern is the DNS-safe label shape the generated subdomain must have.
var qsdLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// qsdAppID returns the i-th App_ID. The shape matches config.ValidAppID
// (1..64 bytes of [a-z0-9_-]) so requireAppID lets it through.
func qsdAppID(i int) string { return fmt.Sprintf("app-p5-%d", i) }

// qsdParent returns the i-th App's default_mail_domain — the allocation parent.
// Every App gets a DIFFERENT one, and none of them is qsdMailHost, which is what
// makes "the returned domain belongs to the calling App's allocation parent" a
// falsifiable claim rather than a tautology.
func qsdParent(i int) string { return fmt.Sprintf("default%d.example.net", i) }

// qsdCollisionLabel is the n-th pre-taken candidate label.
func qsdCollisionLabel(n int) string { return fmt.Sprintf("taken-%d", n) }

// qsdFailf builds the non-empty string a gopter check function returns to
// falsify the property. The empty string means the property held for the sample.
func qsdFailf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// qsdParams returns the gopter parameters for this file.
func qsdParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = qsdMinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// the injected label source
// ---------------------------------------------------------------------------

// qsdLabelSource is the deterministic DB.randName stub. Two armings exist:
//
//   - armPrefix(j): the next j labels are pre-taken ones (so the first j
//     candidates of whatever call consumes them collide), every label after
//     that is fresh and unique;
//   - armAlways(label): every label is the same pre-taken one, so no candidate
//     can ever be written.
//
// It also counts calls, which is how the per-call candidate budget is measured:
// one call of next() is exactly one candidate generation attempt.
//
// It is called from every racing goroutine, hence the mutex.
type qsdLabelSource struct {
	mu sync.Mutex

	// always, when non-empty, is returned for every request.
	always string
	// collisionsLeft is how many pre-taken labels are still to be handed out.
	collisionsLeft int
	// collisionIdx is the index of the next pre-taken label, reset by each
	// arming so the same seeded set is reused by every group.
	collisionIdx int
	// freeSeq makes every fresh label unique across the whole sample.
	freeSeq int
	// calls counts candidate generations since the last arming.
	calls int
}

// armPrefix makes the next j generated candidates collide, then hands out fresh
// labels. It also zeroes the call counter, so a following sequential call's
// attempt count is exactly the number of candidates it generated.
func (s *qsdLabelSource) armPrefix(j int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.always = ""
	s.collisionsLeft = j
	s.collisionIdx = 0
	s.calls = 0
}

// armAlways makes every generated candidate the same pre-taken label.
func (s *qsdLabelSource) armAlways(label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.always = label
	s.collisionsLeft = 0
	s.collisionIdx = 0
	s.calls = 0
}

// attempts reports how many candidates were generated since the last arming.
func (s *qsdLabelSource) attempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// next is the function installed as DB.randName.
func (s *qsdLabelSource) next() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.always != "" {
		return s.always
	}
	if s.collisionsLeft > 0 {
		s.collisionsLeft--
		label := qsdCollisionLabel(s.collisionIdx)
		s.collisionIdx++
		return label
	}
	s.freeSeq++
	return fmt.Sprintf("free-%d", s.freeSeq)
}

// ---------------------------------------------------------------------------
// the generated shape
// ---------------------------------------------------------------------------

// qsdShape is one generated sample: how many Apps, how many open_ids each App
// has, how many callers race per User_Key, and how many leading candidates are
// already taken.
type qsdShape struct {
	NumApps    int
	NumOpenIDs int
	K          int
	J          int
}

func (s qsdShape) String() string {
	return fmt.Sprintf("{apps=%d openIDs=%d k=%d j=%d}", s.NumApps, s.NumOpenIDs, s.K, s.J)
}

// qsdGenShape draws a shape from the Property 5 generator space.
func qsdGenShape() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(1, qsdMaxApps),
		gen.IntRange(1, qsdMaxOpenIDs),
		gen.IntRange(1, qsdMaxConcurrency),
		gen.IntRange(0, bindMaxNameAttempts),
	).Map(func(vals []interface{}) qsdShape {
		return qsdShape{
			NumApps:    vals[0].(int),
			NumOpenIDs: vals[1].(int),
			K:          vals[2].(int),
			J:          vals[3].(int),
		}
	})
}

// qsdDirectedNoCollision is the one directed sample Property 5 runs on top of
// the generated ones (Finding F-155): j = 0, so the first candidate of every
// group is free, under the largest shape the generator can draw (every App,
// every open_id, the highest concurrency). It goes through the same
// qsdRunSample check as the generated samples. The generator is unchanged, so
// all 17 values of j stay drawable in each of the 100 generated samples.
var qsdDirectedNoCollision = qsdShape{NumApps: qsdMaxApps, NumOpenIDs: qsdMaxOpenIDs, K: qsdMaxConcurrency, J: 0}

// qsdUserKey is the (App_ID, open_id) pair that identifies a user.
type qsdUserKey struct {
	AppID  string
	LarkID string
}

func (k qsdUserKey) String() string { return fmt.Sprintf("(%s, %s)", k.AppID, k.LarkID) }

// ---------------------------------------------------------------------------
// coverage bookkeeping
// ---------------------------------------------------------------------------

// The branches a vacuous run would silently skip: a run that never collides
// never exercises the regenerate loop, and one that never races more than a
// couple of callers proves nothing about concurrency (design section 15.6 asks
// for a concurrency of at least 10 to be covered).
const (
	qsdReachedNoCollision     = "first candidate was free"
	qsdReachedRegenerate      = "regenerated past 1..15 taken candidates"
	qsdReachedExhausted       = "all 16 candidates collided"
	qsdReachedHighConcurrency = "at least 10 concurrent callers"
	qsdReachedCrossAppSame    = "the same open_id served under several Apps"
)

// qsdCoverage counts how often each branch was reached. Samples run one after
// another on the test goroutine, so a plain map needs no locking.
type qsdCoverage map[string]int

func (c qsdCoverage) hit(path string) { c[path]++ }

// ---------------------------------------------------------------------------
// observations
// ---------------------------------------------------------------------------

// qsdDuplicateDomains returns a description per domain that appears more than
// once in domain_user. The domain column is the primary key, so a non-empty
// result means the table is not what the schema claims.
func qsdDuplicateDomains(t *testing.T, d *DB) []string {
	t.Helper()

	rows, err := d.db.Query(
		`SELECT domain, COUNT(*) FROM domain_user GROUP BY domain HAVING COUNT(*) > 1`)
	if err != nil {
		t.Fatalf("query duplicate domains: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var dups []string
	for rows.Next() {
		var (
			domain string
			n      int
		)
		if err := rows.Scan(&domain, &n); err != nil {
			t.Fatalf("scan duplicate domains: %v", err)
		}
		dups = append(dups, fmt.Sprintf("%s x%d", domain, n))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate duplicate domains: %v", err)
	}
	return dups
}

// qsdCheckTables asserts the global shape of both tables: no duplicate domain,
// and exactly the rows the model expects. The row counts are the assertion that
// catches leftovers — a race loser whose speculative binding survived, or a
// failed exhaustion attempt that left something behind, both show up here.
func qsdCheckTables(t *testing.T, d *DB, wantDomainUser, wantDefaults int, where string) string {
	t.Helper()

	if dups := qsdDuplicateDomains(t, d); len(dups) != 0 {
		return qsdFailf("%s: domain_user holds duplicate domain(s): %v", where, dups)
	}
	if got := countRows(t, d, "domain_user"); got != wantDomainUser {
		return qsdFailf("%s: domain_user has %d row(s), want %d "+
			"(seeded rows plus exactly one allocated default per served User_Key)", where, got, wantDomainUser)
	}
	if got := countRows(t, d, "default_domain"); got != wantDefaults {
		return qsdFailf("%s: default_domain has %d row(s), want %d", where, got, wantDefaults)
	}
	return ""
}

// qsdCheckAllocated asserts an allocated domain is well formed and belongs to
// the User_Key that asked for it: "<label>.<that App's default_mail_domain>",
// never built from the MX host, and owned by the caller in domain_user.
func qsdCheckAllocated(t *testing.T, d *DB, key qsdUserKey, parent, domain, where string) string {
	t.Helper()
	ctx := context.Background()

	suffix := "." + parent
	if !strings.HasSuffix(domain, suffix) {
		return qsdFailf("%s: allocated domain %q is not a subdomain of the App's default_mail_domain %q",
			where, domain, parent)
	}
	label := strings.TrimSuffix(domain, suffix)
	if label == "" {
		return qsdFailf("%s: allocated domain %q has an empty label", where, domain)
	}
	if strings.Contains(label, ".") {
		return qsdFailf("%s: allocated domain %q has a multi-label prefix %q, want a single label",
			where, domain, label)
	}
	if !qsdLabelPattern.MatchString(label) {
		return qsdFailf("%s: allocated domain %q has the non DNS-safe label %q", where, domain, label)
	}
	// Requirement 6.13: the allocation parent is default_mail_domain, so the MX
	// target must not appear anywhere in the result.
	if strings.Contains(domain, qsdMailHost) {
		return qsdFailf("%s: allocated domain %q is derived from the MX host %q instead of the "+
			"App's default_mail_domain %q", where, domain, qsdMailHost, parent)
	}

	ownerApp, ownerLark, found, err := d.SelectByDomain(ctx, domain)
	if err != nil {
		return qsdFailf("%s: SelectByDomain(%q): %v", where, domain, err)
	}
	if !found || ownerApp != key.AppID || ownerLark != key.LarkID {
		return qsdFailf("%s: allocated domain %q resolves to (%q, %q) found=%v, want %s",
			where, domain, ownerApp, ownerLark, found, key)
	}
	return ""
}

// ---------------------------------------------------------------------------
// the concurrent group
// ---------------------------------------------------------------------------

// qsdRunConcurrent fires k quick starts for one User_Key simultaneously and
// returns what each caller saw. A shared *DB (one connection pool) is used, so
// the BEGIN IMMEDIATE contention is real.
func qsdRunConcurrent(d *DB, key qsdUserKey, parent string, k int) ([]string, []error) {
	ctx := context.Background()

	domains := make([]string, k)
	errs := make([]error, k)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(k)
	for i := 0; i < k; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start // fire together for maximum contention
			domains[idx], errs[idx] = d.BindDefaultDomainTx(ctx, key.AppID, key.LarkID, parent)
		}(i)
	}
	close(start)
	wg.Wait()

	return domains, errs
}

// qsdCheckGroup asserts the outcome of one concurrent group and returns the
// domain every caller agreed on ("" when the whole group failed).
//
// Only the exhaustion branch may fail: with j < 16 pre-taken candidates a caller
// walks past them and still has a candidate left, so any failure there is a
// counterexample, not a legitimate outcome.
func qsdCheckGroup(t *testing.T, d *DB, key qsdUserKey, parent string, j int, domains []string, errs []error, where string) (string, string) {
	t.Helper()
	ctx := context.Background()

	winner := ""
	failures := 0
	for i := range errs {
		if errs[i] != nil {
			if !errors.Is(errs[i], ErrNoDefaultDomainAvailable) {
				return "", qsdFailf("%s: caller %d failed with %v, want either success or ErrNoDefaultDomainAvailable",
					where, i, errs[i])
			}
			if j < bindMaxNameAttempts {
				return "", qsdFailf("%s: caller %d reported ErrNoDefaultDomainAvailable although only %d "+
					"candidate(s) were taken and the budget is %d", where, i, j, bindMaxNameAttempts)
			}
			failures++
			continue
		}
		if winner == "" {
			winner = domains[i]
			continue
		}
		if domains[i] != winner {
			return "", qsdFailf("%s: caller %d returned %q but another caller returned %q; "+
				"concurrent quick starts for one User_Key must agree", where, i, domains[i], winner)
		}
	}

	if winner == "" {
		// The whole group was exhausted: nothing may have been left behind for
		// this User_Key (requirement 6.12).
		if j < bindMaxNameAttempts {
			return "", qsdFailf("%s: every one of the %d caller(s) failed with only %d candidate(s) taken",
				where, len(errs), j)
		}
		if got := countDefaultDomainForUser(t, d, key.AppID, key.LarkID); got != 0 {
			return "", qsdFailf("%s: the exhausted group left %d default_domain row(s) for %s, want 0",
				where, got, key)
		}
		doms, err := d.SelectUserDomains(ctx, key.AppID, key.LarkID)
		if err != nil {
			return "", qsdFailf("%s: SelectUserDomains%s: %v", where, key, err)
		}
		if len(doms) != 0 {
			return "", qsdFailf("%s: the exhausted group left the domain_user row(s) %v for %s, want none",
				where, doms, key)
		}
		return "", ""
	}

	if msg := qsdCheckAllocated(t, d, key, parent, winner, where); msg != "" {
		return "", msg
	}

	// Exactly one default_domain row for the User_Key, holding the domain every
	// caller was told about.
	if got := countDefaultDomainForUser(t, d, key.AppID, key.LarkID); got != 1 {
		return "", qsdFailf("%s: default_domain holds %d row(s) for %s, want exactly 1", where, got, key)
	}
	if stored, ok := defaultDomainOf(t, d, key.AppID, key.LarkID); !ok || stored != winner {
		return "", qsdFailf("%s: %d caller(s) were told %q but the stored default of %s is (%q, present=%v)",
			where, len(errs)-failures, winner, key, stored, ok)
	}
	// Exactly one domain_user row for the User_Key: every race loser rolled its
	// speculative random binding back.
	doms, err := d.SelectUserDomains(ctx, key.AppID, key.LarkID)
	if err != nil {
		return "", qsdFailf("%s: SelectUserDomains%s: %v", where, key, err)
	}
	if len(doms) != 1 || doms[0] != winner {
		return "", qsdFailf("%s: domain_user holds %v for %s, want exactly [%s] "+
			"(a race loser's speculative binding survived)", where, doms, key, winner)
	}
	return winner, ""
}

// ---------------------------------------------------------------------------
// the sequential probes
// ---------------------------------------------------------------------------

// qsdCheckBudget is the attempt-budget probe: a single, uncontended quick start
// with the first j candidates taken must generate EXACTLY j+1 of them, or
// exactly the full budget of 16 when j reaches it — in which case it fails with
// ErrNoDefaultDomainAvailable and leaves nothing behind (requirements 6.8, 6.12).
//
// It returns whether a domain was allocated, so the caller can keep its row-count
// model in step.
func qsdCheckBudget(t *testing.T, d *DB, src *qsdLabelSource, shape qsdShape, where string) (bool, string) {
	t.Helper()
	ctx := context.Background()

	key := qsdUserKey{AppID: qsdAppID(0), LarkID: qsdBudgetLark}
	parent := qsdParent(0)

	src.armPrefix(shape.J)
	domain, err := d.BindDefaultDomainTx(ctx, key.AppID, key.LarkID, parent)
	attempts := src.attempts()

	if attempts > bindMaxNameAttempts {
		return false, qsdFailf("%s: one quick start generated %d candidate(s), the budget is %d",
			where, attempts, bindMaxNameAttempts)
	}
	wantAttempts := shape.J + 1
	if shape.J >= bindMaxNameAttempts {
		wantAttempts = bindMaxNameAttempts
	}
	if attempts != wantAttempts {
		return false, qsdFailf("%s: one quick start with %d taken candidate(s) generated %d candidate(s), want %d",
			where, shape.J, attempts, wantAttempts)
	}

	if shape.J >= bindMaxNameAttempts {
		if !errors.Is(err, ErrNoDefaultDomainAvailable) {
			return false, qsdFailf("%s: quick start with every candidate taken returned (%q, %v), "+
				"want ErrNoDefaultDomainAvailable", where, domain, err)
		}
		if got := countDefaultDomainForUser(t, d, key.AppID, key.LarkID); got != 0 {
			return false, qsdFailf("%s: the failed quick start left %d default_domain row(s) for %s, want 0",
				where, got, key)
		}
		return false, ""
	}

	if err != nil {
		return false, qsdFailf("%s: quick start with %d taken candidate(s): %v", where, shape.J, err)
	}
	if msg := qsdCheckAllocated(t, d, key, parent, domain, where); msg != "" {
		return false, msg
	}
	if got := countDefaultDomainForUser(t, d, key.AppID, key.LarkID); got != 1 {
		return false, qsdFailf("%s: default_domain holds %d row(s) for %s, want exactly 1", where, got, key)
	}
	return true, ""
}

// qsdCheckExhaustion drives the 16-of-16 collision path in EVERY sample, so the
// give-up branch is never left to chance: every candidate is the same pre-taken
// label, so the call must generate exactly the full budget, return
// ErrNoDefaultDomainAvailable, and leave both tables untouched (requirements 6.8,
// 6.12).
func qsdCheckExhaustion(t *testing.T, d *DB, src *qsdLabelSource, where string) string {
	t.Helper()
	ctx := context.Background()

	key := qsdUserKey{AppID: qsdAppID(0), LarkID: qsdExhaustLark}

	src.armAlways(qsdAlwaysTakenLabel)
	domain, err := d.BindDefaultDomainTx(ctx, key.AppID, key.LarkID, qsdParent(0))
	if !errors.Is(err, ErrNoDefaultDomainAvailable) {
		return qsdFailf("%s: quick start with every candidate colliding returned (%q, %v), "+
			"want ErrNoDefaultDomainAvailable", where, domain, err)
	}
	if attempts := src.attempts(); attempts != bindMaxNameAttempts {
		return qsdFailf("%s: the give-up path generated %d candidate(s), want exactly %d",
			where, attempts, bindMaxNameAttempts)
	}
	if got := countDefaultDomainForUser(t, d, key.AppID, key.LarkID); got != 0 {
		return qsdFailf("%s: the give-up path left %d default_domain row(s) for %s, want 0", where, got, key)
	}
	doms, err := d.SelectUserDomains(ctx, key.AppID, key.LarkID)
	if err != nil {
		return qsdFailf("%s: SelectUserDomains%s: %v", where, key, err)
	}
	if len(doms) != 0 {
		return qsdFailf("%s: the give-up path left the domain_user row(s) %v for %s, want none",
			where, doms, key)
	}
	return ""
}

// ---------------------------------------------------------------------------
// the sample
// ---------------------------------------------------------------------------

// qsdSeed pre-binds the candidates that must collide: the j prefix labels plus
// the always-taken one, under EVERY App's allocation parent (the parents differ
// per App, and a label only collides when the full domain already exists). They
// belong to an unrelated squatter User_Key of its own App, which is what makes
// the collisions database-wide rather than same-user rebinding.
//
// It returns how many domain_user rows were seeded.
func qsdSeed(t *testing.T, d *DB, shape qsdShape) int {
	t.Helper()
	ctx := context.Background()

	seeded := 0
	for i := 0; i < shape.NumApps; i++ {
		parent := qsdParent(i)
		labels := make([]string, 0, shape.J+1)
		for n := 0; n < shape.J; n++ {
			labels = append(labels, qsdCollisionLabel(n))
		}
		labels = append(labels, qsdAlwaysTakenLabel)
		for _, label := range labels {
			if err := d.InsertDomain(ctx, label+"."+parent, qsdSquatApp, qsdSquatLark); err != nil {
				t.Fatalf("seed taken candidate %q under %q: %v", label, parent, err)
			}
			seeded++
		}
	}
	return seeded
}

// qsdRunSample replays one generated shape against a fresh database and returns
// "" when Property 5 held, or a description of the first violation.
func qsdRunSample(t *testing.T, shape qsdShape, cov qsdCoverage) string {
	t.Helper()

	d := newTestDB(t)
	defer func() { _ = d.Close() }()

	src := &qsdLabelSource{}
	d.randName = src.next

	seeded := qsdSeed(t, d, shape)
	wantDomainUser := seeded
	wantDefaults := 0

	if msg := qsdCheckTables(t, d, wantDomainUser, wantDefaults, "after seeding "+shape.String()); msg != "" {
		return msg
	}

	// One group of k concurrent callers per User_Key, groups run one after
	// another so the collision prefix applies to each group in full.
	served := map[qsdUserKey]string{}
	for i := 0; i < shape.NumApps; i++ {
		parent := qsdParent(i)
		for o := 0; o < shape.NumOpenIDs; o++ {
			key := qsdUserKey{AppID: qsdAppID(i), LarkID: qsdOpenIDs[o]}
			where := fmt.Sprintf("%s group %s parent=%s", shape, key, parent)

			src.armPrefix(shape.J)
			domains, errs := qsdRunConcurrent(d, key, parent, shape.K)

			winner, msg := qsdCheckGroup(t, d, key, parent, shape.J, domains, errs, where)
			if msg != "" {
				return msg
			}
			if winner != "" {
				served[key] = winner
				wantDomainUser++
				wantDefaults++
			}
			if msg := qsdCheckTables(t, d, wantDomainUser, wantDefaults, where); msg != "" {
				return msg
			}

			if shape.K >= 10 {
				cov.hit(qsdReachedHighConcurrency)
			}
			switch {
			case shape.J == 0:
				cov.hit(qsdReachedNoCollision)
			case shape.J < bindMaxNameAttempts:
				cov.hit(qsdReachedRegenerate)
			}
		}
	}

	// The same open_id under several Apps is several users: each must hold its
	// own domain, under its own App's allocation parent (requirement 4.3). The
	// parent check already happened per group; what is added here is that the
	// domains are pairwise distinct.
	for o := 0; o < shape.NumOpenIDs; o++ {
		seen := map[string]qsdUserKey{}
		for i := 0; i < shape.NumApps; i++ {
			key := qsdUserKey{AppID: qsdAppID(i), LarkID: qsdOpenIDs[o]}
			domain, ok := served[key]
			if !ok {
				continue
			}
			if prev, dup := seen[domain]; dup {
				return qsdFailf("%s: %s and %s share the default domain %q although they are different users",
					shape, prev, key, domain)
			}
			seen[domain] = key
		}
		if len(seen) > 1 {
			cov.hit(qsdReachedCrossAppSame)
		}
	}

	// The per-call candidate budget, measured on uncontended calls.
	allocated, msg := qsdCheckBudget(t, d, src, shape, fmt.Sprintf("%s budget probe", shape))
	if msg != "" {
		return msg
	}
	if allocated {
		wantDomainUser++
		wantDefaults++
	}
	if msg := qsdCheckTables(t, d, wantDomainUser, wantDefaults, fmt.Sprintf("%s after budget probe", shape)); msg != "" {
		return msg
	}

	// The give-up path, driven in every sample.
	if msg := qsdCheckExhaustion(t, d, src, fmt.Sprintf("%s exhaustion probe", shape)); msg != "" {
		return msg
	}
	cov.hit(qsdReachedExhausted)
	return qsdCheckTables(t, d, wantDomainUser, wantDefaults, fmt.Sprintf("%s after exhaustion probe", shape))
}

// TestBindDefaultDomainSingleDefaultProperty is Property 5.
//
// For any 1..3 Apps, 1..3 open_ids per App (shared across the Apps), any
// concurrency k in 1..20 and any collision prefix j in 0..16: the k concurrent
// quick starts of one User_Key all return the same domain, that User_Key ends up
// with exactly one default_domain row and one domain_user row, domain_user holds
// no duplicate domain and no leftover candidate, the domain is a subdomain of the
// calling App's default_mail_domain (never of the MX host), one call generates at
// most 16 candidates, and a call whose 16 candidates all collide reports
// ErrNoDefaultDomainAvailable without leaving a row behind.
//
// Validates: Requirements 6.7, 6.8, 6.12, 6.13
//
// Feature: multi-app-support, Property 5: 对于任意 User_Key 集合与任意并发度 k ≥ 1，对同一 User_Key 发起的 k 次并发「快速开始」全部返回同一域名，该 User_Key 在 default_domain 中的行数恰为 1，domain_user 中不存在重复域名，且返回的域名形如 <标签>.<该 App 的 default_mail_domain>；单次调用的候选生成尝试总数不超过 16，16 次全部冲突时返回「暂时无法分配默认域名」且不留下任何新行。
func TestBindDefaultDomainSingleDefaultProperty(t *testing.T) {
	properties := gopter.NewProperties(qsdParams())
	cov := qsdCoverage{}

	properties.Property("concurrent quick starts allocate exactly one default domain per User_Key", prop.ForAll(
		func(shape qsdShape) string {
			return qsdRunSample(t, shape, cov)
		},
		qsdGenShape(),
	))

	properties.TestingRun(t)

	// Finding F-155: j = 0 is one of the generator's 17 values, so 100 samples
	// miss it about (16/17)^100, 0.23% of the runs, and the reachability check
	// below then failed a correct build. The directed sample takes that branch
	// on every run, through the same check as the generated samples, and only
	// its "first candidate was free" count joins the coverage: every other
	// branch must still be reached by the generated samples on their own.
	directed := qsdCoverage{}
	if msg := qsdRunSample(t, qsdDirectedNoCollision, directed); msg != "" {
		t.Errorf("Property 5 falsified by the directed sample %s: %s", qsdDirectedNoCollision, msg)
	}
	cov[qsdReachedNoCollision] += directed[qsdReachedNoCollision]

	// A green property proves nothing about a branch the generator never took.
	for _, path := range []string{
		qsdReachedNoCollision,
		qsdReachedRegenerate,
		qsdReachedExhausted,
		qsdReachedHighConcurrency,
		qsdReachedCrossAppSame,
	} {
		if cov[path] == 0 {
			t.Errorf("no sample ever reached: %s (the property passed without exercising it)", path)
		}
	}

	reached := make([]string, 0, len(cov))
	for path, n := range cov {
		reached = append(reached, fmt.Sprintf("%s: %d", path, n))
	}
	sort.Strings(reached)
	t.Logf("branch coverage over %d generated samples plus the directed sample %s (which adds %d to %q): %s",
		qsdMinSuccessfulTests, qsdDirectedNoCollision, directed[qsdReachedNoCollision], qsdReachedNoCollision,
		strings.Join(reached, ", "))
}
