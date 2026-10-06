package db

// default_domain_fk_test.go owns Property 4 of the multi-app-support design:
// the ownership consistency and cascade behaviour of default_domain.
//
// For any database state reachable through the public API, all of the following
// must hold at every point in time:
//
//   - every (domain, app_id, lark_id) triple in default_domain also exists in
//     domain_user (requirement 6.14);
//   - PRAGMA foreign_key_check reports nothing;
//   - default_domain holds at most one row per (app_id, lark_id) — the same
//     open_id under another App is a different user with its own independent
//     default (requirements 4.3, 7.5);
//   - deleting a domain_user row drops exactly the default_domain rows that
//     referenced its triple, leaving every other User_Key's default untouched
//     (requirements 4.15, 7.5);
//   - a triple written straight into default_domain that does not match
//     domain_user is rejected by the database, and default_domain is left as it
//     was (requirements 4.3, 6.14).
//
// Requirement 4.15 — the (domain, app_id, lark_id) UNIQUE parent-key index on
// domain_user — is validated behaviourally here: without that index SQLite
// cannot declare the three-column foreign key at all, so every rejection and
// every cascade below is evidence that the parent key is in place. Its
// structural shape (name, columns, uniqueness) is asserted by
// migrate_schema_test.go, which is not duplicated here.
//
// Relationship to fk_cascade_pooled_test.go: that file owns the PER-CONNECTION
// question — the composite key is enforced and the cascade fires on connections
// other than the one that wrote the rows, including under concurrent fan-out. It
// does so with hand-picked fixtures. This file complements it from the other
// direction: randomized operation SEQUENCES through the public API (bind, quick
// start, unbind, plus a direct inconsistent insert), with the invariants
// re-checked after every single operation, so the guarantee is proven over
// reachable histories rather than over a handful of states. Every sample still
// holds several connections open at once and asserts each of them reports
// foreign_keys=ON, and runs the inconsistent inserts on a connection that did
// not write the rows.
//
// Every package-level identifier in this file carries the `ddfk` prefix (default
// domain foreign key) so it cannot collide with the other test files of this
// package.
//
// Validates: Requirements 4.3, 4.15, 6.14, 7.5

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"
)

const (
	// ddfkMinSuccessfulTests is the number of operation sequences the property
	// must survive. Task 7.9 requires at least 100.
	ddfkMinSuccessfulTests = 100

	// ddfkMaxOps is the upper bound on a generated sequence; the lower bound is
	// 0, because an empty history must satisfy every invariant too — the trivial
	// case a broken snapshot comparison would also fail.
	ddfkMaxOps = 40

	// ddfkMailDomain is the allocation parent handed to BindDefaultDomainTx (the
	// calling App's default_mail_domain, not the MX host).
	ddfkMailDomain = "example.com"

	// ddfkProbeConns is how many connections each sample holds SIMULTANEOUSLY,
	// so the pool cannot satisfy them from one physical connection. Every one of
	// them must report foreign_keys=ON, which is what makes the rejections and
	// cascades below attributable to per-connection enforcement rather than to a
	// single connection that happens to have the pragma set.
	ddfkProbeConns = 4
)

// ddfkParams returns the gopter parameters for this file.
func ddfkParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = ddfkMinSuccessfulTests
	return params
}

// ddfkFailf builds the non-empty string a gopter check function returns to
// falsify the property. The empty string means the property held for the sample.
func ddfkFailf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// The candidate sets are deliberately tiny so a 40-operation sequence collides
// with itself constantly: the same domain gets bound, unbound and re-bound, and
// both open_ids are used under BOTH Apps, so every sample contains the cross-App
// same-open_id case the composite key exists for (requirements 4.3, 7.5).
var (
	ddfkApps    = []string{appA, appB}
	ddfkLarkIDs = []string{"ou-shared", "ou-other"}

	// ddfkManualDomains are the domains a `bind` operation can claim. There are
	// fewer of them than there are User_Keys (2 Apps x 2 open_ids = 4), so the
	// global uniqueness of domain_user.domain is contended for.
	ddfkManualDomains = []string{
		"m0." + ddfkMailDomain,
		"m1." + ddfkMailDomain,
		"m2." + ddfkMailDomain,
	}
)

// ddfkOtherApp returns the App_ID that is not appID, so a mutated triple is
// guaranteed to name a different App.
func ddfkOtherApp(appID string) string {
	if appID == ddfkApps[0] {
		return ddfkApps[1]
	}
	return ddfkApps[0]
}

// ddfkOtherLark returns the open_id that is not larkID.
func ddfkOtherLark(larkID string) string {
	if larkID == ddfkLarkIDs[0] {
		return ddfkLarkIDs[1]
	}
	return ddfkLarkIDs[0]
}

// ---------------------------------------------------------------------------
// the operation model
// ---------------------------------------------------------------------------

// ddfkOpKind names one operation of the generated sequence.
type ddfkOpKind string

const (
	// ddfkBind binds one of the manual domains to a User_Key (InsertDomain).
	ddfkBind ddfkOpKind = "bind"
	// ddfkQuickStart allocates a User_Key's default domain
	// (BindDefaultDomainTx).
	ddfkQuickStart ddfkOpKind = "quickStart"
	// ddfkUnbind removes a domain_user row (DeleteDomainOwned), which is the
	// operation the ON DELETE CASCADE hangs off.
	ddfkUnbind ddfkOpKind = "unbind"
	// ddfkBadInsert writes a triple straight into default_domain that does not
	// match domain_user. The database must refuse it.
	ddfkBadInsert ddfkOpKind = "badInsert"
)

// ddfkOp is one operation. All selectors are raw draws reduced modulo the
// relevant candidate set at use time, so a shrunk value is always in range.
type ddfkOp struct {
	Kind ddfkOpKind

	// AppIdx / LarkIdx select the acting User_Key.
	AppIdx  int
	LarkIdx int

	// DomainSel selects the domain a bind or unbind targets. Values below
	// len(ddfkManualDomains) name a manual domain; the one value above that
	// range means "this User_Key's current default domain", which is how an
	// unbind reaches the cascade.
	DomainSel int

	// BaseSel selects which existing domain_user row a bad insert mutates.
	BaseSel int

	// MutateSel selects WHICH of the three key columns a bad insert mutates, so
	// every column of the composite key takes part over the run.
	MutateSel int
}

func (op ddfkOp) app() string  { return ddfkApps[op.AppIdx%len(ddfkApps)] }
func (op ddfkOp) lark() string { return ddfkLarkIDs[op.LarkIdx%len(ddfkLarkIDs)] }

func (op ddfkOp) String() string {
	return fmt.Sprintf("%s{app=%s lark=%s domainSel=%d baseSel=%d mutate=%d}",
		op.Kind, op.app(), op.lark(), op.DomainSel, op.BaseSel, op.MutateSel)
}

// ddfkGenOpSequence generates 0..ddfkMaxOps operations.
//
// The generated value is a []ddfkOp.
func ddfkGenOpSequence() gopter.Gen {
	return gen.IntRange(0, ddfkMaxOps).FlatMap(func(v interface{}) gopter.Gen {
		return gen.SliceOfN(v.(int), ddfkGenOp())
	}, reflect.TypeOf([]ddfkOp{}))
}

// ddfkGenOp draws one operation kind plus the selectors it uses. The four kinds
// are drawn uniformly: `bind` and `quickStart` build state up, `unbind` tears it
// down and drives the cascade, `badInsert` probes the rejection path, and a
// uniform mix keeps sequences from degenerating into only-growing or
// only-shrinking histories.
func ddfkGenOp() gopter.Gen {
	return gopter.CombineGens(
		gen.OneConstOf(ddfkBind, ddfkQuickStart, ddfkUnbind, ddfkBadInsert),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) ddfkOp {
		return ddfkOp{
			Kind:      vals[0].(ddfkOpKind),
			AppIdx:    vals[1].(int),
			LarkIdx:   vals[2].(int),
			DomainSel: vals[3].(int) % (len(ddfkManualDomains) + 1),
			BaseSel:   vals[4].(int),
			MutateSel: vals[5].(int) % 3,
		}
	})
}

// ---------------------------------------------------------------------------
// observed state
// ---------------------------------------------------------------------------

// ddfkUserKey is the (App_ID, open_id) pair that identifies a user.
type ddfkUserKey struct {
	AppID  string
	LarkID string
}

func (k ddfkUserKey) String() string { return fmt.Sprintf("(%s, %s)", k.AppID, k.LarkID) }

// ddfkTriple is one (domain, app_id, lark_id) row of either table — the exact
// shape of the composite foreign key.
type ddfkTriple struct {
	Domain string
	AppID  string
	LarkID string
}

func (tr ddfkTriple) String() string {
	return fmt.Sprintf("(app_id=%s, lark_id=%s, domain=%s)", tr.AppID, tr.LarkID, tr.Domain)
}

func (tr ddfkTriple) userKey() ddfkUserKey {
	return ddfkUserKey{AppID: tr.AppID, LarkID: tr.LarkID}
}

// ddfkState is everything the assertions need to know about the database at one
// instant. Reading it goes straight to SQL rather than through the accessor
// methods, so a bug in an accessor cannot hide a broken row.
type ddfkState struct {
	// DomainUser holds every domain_user row, ordered by domain.
	DomainUser []ddfkTriple
	// Bindings is DomainUser as a set, for the "this triple exists" test.
	Bindings map[ddfkTriple]struct{}
	// Owner maps a domain to its owning User_Key (domain is the primary key, so
	// the mapping is total and single-valued).
	Owner map[string]ddfkUserKey

	// Defaults holds every default_domain row, ordered by (app_id, lark_id).
	Defaults []ddfkTriple
	// DefaultOf maps a User_Key to its default domain. Its size must equal
	// len(Defaults) or default_domain holds two rows for one User_Key.
	DefaultOf map[ddfkUserKey]string
}

// ddfkSnapshot reads both tables. A failure here is a defect of the test setup,
// not a counterexample, so it aborts instead of falsifying the property.
func ddfkSnapshot(t *testing.T, d *DB) *ddfkState {
	t.Helper()

	st := &ddfkState{
		Bindings:  map[ddfkTriple]struct{}{},
		Owner:     map[string]ddfkUserKey{},
		DefaultOf: map[ddfkUserKey]string{},
	}

	st.DomainUser = ddfkQueryTriples(t, d,
		`SELECT domain, app_id, lark_id FROM domain_user ORDER BY domain`)
	for _, tr := range st.DomainUser {
		st.Bindings[tr] = struct{}{}
		st.Owner[tr.Domain] = tr.userKey()
	}

	st.Defaults = ddfkQueryTriples(t, d,
		`SELECT domain, app_id, lark_id FROM default_domain ORDER BY app_id, lark_id`)
	for _, tr := range st.Defaults {
		st.DefaultOf[tr.userKey()] = tr.Domain
	}
	return st
}

// ddfkQueryTriples runs a three-column query and collects the rows in the order
// the query produced them.
func ddfkQueryTriples(t *testing.T, d *DB, query string) []ddfkTriple {
	t.Helper()

	rows, err := d.db.Query(query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()

	var out []ddfkTriple
	for rows.Next() {
		var tr ddfkTriple
		if err := rows.Scan(&tr.Domain, &tr.AppID, &tr.LarkID); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		out = append(out, tr)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", query, err)
	}
	return out
}

// ddfkForeignKeyCheck runs PRAGMA foreign_key_check over the whole database and
// returns one description per violation. An empty result is the only acceptable
// outcome at any point of a sequence.
func ddfkForeignKeyCheck(d *DB) ([]string, error) {
	rows, err := d.db.Query("PRAGMA foreign_key_check")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var violations []string
	for rows.Next() {
		var (
			child  string
			rowID  any
			parent string
			fkID   int
		)
		if err := rows.Scan(&child, &rowID, &parent, &fkID); err != nil {
			return nil, err
		}
		violations = append(violations,
			fmt.Sprintf("child=%s rowid=%v parent=%s fk=%d", child, rowID, parent, fkID))
	}
	return violations, rows.Err()
}

// ddfkFormatDefaults renders a User_Key -> default domain map in a stable order
// so a counterexample message is reproducible.
func ddfkFormatDefaults(m map[ddfkUserKey]string) string {
	entries := make([]string, 0, len(m))
	for k, v := range m {
		entries = append(entries, fmt.Sprintf("%s -> %s", k, v))
	}
	sort.Strings(entries)
	return "{" + strings.Join(entries, ", ") + "}"
}

// ddfkHoldConns grabs n connections at the same time — so the pool has to
// materialize n distinct physical connections — and asserts every one of them
// enforces foreign keys. A connection with the pragma off would make the whole
// property vacuous, so it aborts rather than reporting a counterexample. The
// caller owns closing the returned connections.
func ddfkHoldConns(t *testing.T, d *DB, n int) []*sql.Conn {
	t.Helper()
	ctx := context.Background()

	conns := make([]*sql.Conn, 0, n)
	for i := 0; i < n; i++ {
		c, err := d.db.Conn(ctx)
		if err != nil {
			for _, held := range conns {
				_ = held.Close()
			}
			t.Fatalf("grab connection %d of %d: %v", i, n, err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		var fk int
		if err := c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatalf("read foreign_keys on connection %d: %v", i, err)
		}
		if fk != 1 {
			t.Fatalf("connection %d of %d reports foreign_keys = %d, want 1 "+
				"(the DSN pragma must apply to every pooled connection)", i, n, fk)
		}
	}
	return conns
}

// ---------------------------------------------------------------------------
// the invariants
// ---------------------------------------------------------------------------

// ddfkCheckInvariants asserts the three state invariants of Property 4. It is
// called before the first operation and after every single one, so a violation
// is attributed to the operation that introduced it rather than to the sequence
// as a whole.
func ddfkCheckInvariants(t *testing.T, d *DB, where string) string {
	t.Helper()
	st := ddfkSnapshot(t, d)

	// Invariant 1: every default_domain triple is a real domain_user binding.
	for _, tr := range st.Defaults {
		if _, ok := st.Bindings[tr]; !ok {
			return ddfkFailf("%s: default_domain row %s has no matching domain_user row "+
				"(the composite foreign key of requirement 4.3 was not enforced); domain_user = %v",
				where, tr, st.DomainUser)
		}
	}

	// Invariant 2: at most one default per User_Key. PRIMARY KEY
	// (app_id, lark_id) is what guarantees it, so a mismatch here means the key
	// is not what the schema claims.
	if len(st.DefaultOf) != len(st.Defaults) {
		return ddfkFailf("%s: default_domain holds %d row(s) across only %d distinct (app_id, lark_id) key(s): %v",
			where, len(st.Defaults), len(st.DefaultOf), st.Defaults)
	}

	// Invariant 3: the database itself reports no dangling reference. This is
	// independent of the Go-side comparison above: foreign_key_check walks every
	// foreign key of every table, including ones this test does not model.
	violations, err := ddfkForeignKeyCheck(d)
	if err != nil {
		t.Fatalf("%s: run foreign_key_check: %v", where, err)
	}
	if len(violations) != 0 {
		return ddfkFailf("%s: foreign_key_check reported %d violation(s): %v", where, len(violations), violations)
	}
	return ""
}

// ddfkDefaultsUnchangedExcept asserts no User_Key other than except had its
// default created, removed or changed.
func ddfkDefaultsUnchangedExcept(before, after map[ddfkUserKey]string, except ddfkUserKey, where, what string) string {
	for k, want := range before {
		if k == except {
			continue
		}
		got, ok := after[k]
		if !ok {
			return ddfkFailf("%s: %s removed the default %q of bystander User_Key %s", where, what, want, k)
		}
		if got != want {
			return ddfkFailf("%s: %s changed the default of bystander User_Key %s from %q to %q", where, what, k, want, got)
		}
	}
	for k, got := range after {
		if k == except {
			continue
		}
		if _, ok := before[k]; !ok {
			return ddfkFailf("%s: %s created a default %q for bystander User_Key %s", where, what, got, k)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// coverage bookkeeping
// ---------------------------------------------------------------------------

// The paths a vacuous run would silently skip. A sequence generator that never
// unbinds a domain that IS the current default never exercises the cascade, and
// one whose inconsistent inserts always happen to collide with the primary key
// never exercises the foreign key — in both cases the property would pass while
// proving nothing. The counters below are asserted non-zero after the run.
const (
	ddfkReachedBind         = "bind"
	ddfkReachedQuickStart   = "quickStart"
	ddfkReachedUnbind       = "unbind"
	ddfkReachedBadInsert    = "badInsert"
	ddfkReachedCascade      = "cascade cleared a default_domain row"
	ddfkReachedFKRejection  = "rejection attributable to the composite foreign key"
	ddfkReachedCrossAppSame = "the same open_id held a default under both Apps"
)

// ddfkCoverage counts how often each path was reached across the whole run.
// Property samples run one after another on the test goroutine, so a plain map
// needs no locking.
type ddfkCoverage map[string]int

func (c ddfkCoverage) hit(path string) { c[path]++ }

// ---------------------------------------------------------------------------
// the operations
// ---------------------------------------------------------------------------

// ddfkApplyBind performs a manual bind. Whether it succeeds, is an idempotent
// re-bind or collides with another User_Key is Property 2's business; what
// matters here is that a domain_user write never moves anybody's default domain.
func ddfkApplyBind(t *testing.T, d *DB, op ddfkOp, before *ddfkState, where string) string {
	t.Helper()
	ctx := context.Background()

	domain := ddfkManualDomains[op.DomainSel%len(ddfkManualDomains)]
	err := d.InsertDomain(ctx, domain, op.app(), op.lark())
	if err != nil && !errors.Is(err, ErrDomainBoundToOther) {
		return ddfkFailf("%s: InsertDomain(%s, %s, %s): %v", where, domain, op.app(), op.lark(), err)
	}

	after := ddfkSnapshot(t, d)
	if !reflect.DeepEqual(before.DefaultOf, after.DefaultOf) {
		return ddfkFailf("%s: binding %q changed default_domain: before %s, after %s",
			where, domain, ddfkFormatDefaults(before.DefaultOf), ddfkFormatDefaults(after.DefaultOf))
	}
	return ""
}

// ddfkApplyQuickStart allocates the acting User_Key's default domain. The
// returned domain must be that User_Key's stored default AND its own
// domain_user binding — the same triple in both tables, which is exactly what
// requirement 6.14 demands — and no other User_Key's default may move, not even
// the same open_id under the other App (requirements 4.3, 7.5).
func ddfkApplyQuickStart(t *testing.T, d *DB, op ddfkOp, before *ddfkState, where string) string {
	t.Helper()
	ctx := context.Background()

	key := ddfkUserKey{AppID: op.app(), LarkID: op.lark()}
	domain, err := d.BindDefaultDomainTx(ctx, key.AppID, key.LarkID, ddfkMailDomain)
	if err != nil {
		return ddfkFailf("%s: BindDefaultDomainTx%s: %v", where, key, err)
	}

	after := ddfkSnapshot(t, d)
	if got := after.DefaultOf[key]; got != domain {
		return ddfkFailf("%s: quick start returned %q but default_domain for %s holds %q",
			where, domain, key, got)
	}
	if owner, ok := after.Owner[domain]; !ok || owner != key {
		return ddfkFailf("%s: quick start returned %q but domain_user says owner=%s (present=%v), "+
			"so the two tables disagree about the triple", where, domain, owner, ok)
	}
	if prev, ok := before.DefaultOf[key]; ok && prev != domain {
		return ddfkFailf("%s: quick start replaced the existing default %q of %s with %q instead of returning it",
			where, prev, key, domain)
	}
	return ddfkDefaultsUnchangedExcept(before.DefaultOf, after.DefaultOf, key, where, "quick start")
}

// ddfkApplyUnbind removes a domain_user row and asserts the cascade. The target
// is either one of the manual domains or — for the one DomainSel value above
// that range — the acting User_Key's current default, which is what makes the
// cascade reachable. An empty target (the User_Key has no default yet) is kept
// as a legitimate no-op: it must delete nothing and change nothing.
//
// The expectation is computed rather than eyeballed: the post-state must equal
// the pre-state minus exactly the entry whose triple was deleted. That single
// comparison covers both halves of the requirement — the referencing row goes to
// zero (requirement 7.5) and every other User_Key's row is untouched.
func ddfkApplyUnbind(t *testing.T, d *DB, op ddfkOp, before *ddfkState, cov ddfkCoverage, where string) string {
	t.Helper()
	ctx := context.Background()

	key := ddfkUserKey{AppID: op.app(), LarkID: op.lark()}
	target := ""
	if op.DomainSel < len(ddfkManualDomains) {
		target = ddfkManualDomains[op.DomainSel]
	} else {
		target = before.DefaultOf[key] // "" when this User_Key has no default
	}

	deleted, err := d.DeleteDomainOwned(ctx, target, key.AppID, key.LarkID)
	if err != nil {
		return ddfkFailf("%s: DeleteDomainOwned(%s, %s): %v", where, target, key, err)
	}

	want := make(map[ddfkUserKey]string, len(before.DefaultOf))
	for k, v := range before.DefaultOf {
		want[k] = v
	}
	// The cascade follows the full triple, so the only default_domain row a
	// successful delete can take with it is this User_Key's — and only when that
	// row pointed at the very domain that was deleted.
	if deleted && before.DefaultOf[key] == target {
		delete(want, key)
	}

	after := ddfkSnapshot(t, d)
	if !reflect.DeepEqual(want, after.DefaultOf) {
		return ddfkFailf("%s: unbinding %q from %s (deleted=%v) left default_domain as %s, want %s",
			where, target, key, deleted, ddfkFormatDefaults(after.DefaultOf), ddfkFormatDefaults(want))
	}
	// Stated directly as well: nothing may still reference the deleted triple.
	if deleted {
		if before.DefaultOf[key] == target {
			cov.hit(ddfkReachedCascade)
		}
		gone := ddfkTriple{Domain: target, AppID: key.AppID, LarkID: key.LarkID}
		for _, tr := range after.Defaults {
			if tr == gone {
				return ddfkFailf("%s: default_domain still holds %s after its domain_user row was deleted "+
					"(ON DELETE CASCADE did not fire)", where, gone)
			}
		}
	}
	return ""
}

// ddfkApplyBadInsert writes a triple straight into default_domain that is NOT a
// domain_user binding, on a connection that did not write any of the rows. The
// database must refuse it and default_domain must be byte-identical afterwards
// (requirements 4.3, 6.14).
func ddfkApplyBadInsert(t *testing.T, pinned *sql.Conn, d *DB, op ddfkOp, before *ddfkState, absentSeq *int, cov ddfkCoverage, where string) string {
	t.Helper()
	ctx := context.Background()

	tr := ddfkInconsistentTriple(op, before, absentSeq)

	// Work out whether some OTHER constraint would also reject this row. When
	// neither the (app_id, lark_id) primary key nor the database-wide
	// UNIQUE(domain) is in the way, the composite foreign key is the only thing
	// that can refuse it — so in that case the error must name it, which is how
	// this asserts the right constraint fired rather than merely "some error".
	_, pkConflict := before.DefaultOf[tr.userKey()]
	uniqueConflict := false
	for _, existing := range before.Defaults {
		if existing.Domain == tr.Domain {
			uniqueConflict = true
			break
		}
	}

	_, err := pinned.ExecContext(ctx,
		`INSERT INTO default_domain (domain, app_id, lark_id) VALUES (?, ?, ?)`,
		tr.Domain, tr.AppID, tr.LarkID)
	if err == nil {
		return ddfkFailf("%s: the database ACCEPTED default_domain row %s whose triple is absent from domain_user "+
			"(the composite foreign key of requirement 4.3 is not enforced on this connection); domain_user = %v",
			where, tr, before.DomainUser)
	}
	if !pkConflict && !uniqueConflict {
		if !strings.Contains(strings.ToUpper(err.Error()), "FOREIGN KEY") {
			return ddfkFailf("%s: inserting %s was rejected with %v, want a FOREIGN KEY constraint failure "+
				"(no primary-key or UNIQUE conflict applies to this row)", where, tr, err)
		}
		cov.hit(ddfkReachedFKRejection)
	}

	after := ddfkSnapshot(t, d)
	if !reflect.DeepEqual(before.Defaults, after.Defaults) {
		return ddfkFailf("%s: the rejected insert of %s changed default_domain: before %v, after %v",
			where, tr, before.Defaults, after.Defaults)
	}
	return ""
}

// ddfkInconsistentTriple builds a (domain, app_id, lark_id) triple that is
// guaranteed NOT to be a domain_user row.
//
// It mutates exactly one column of a real binding, cycling through all three so
// every column of the composite key is proven to take part. Mutating app_id or
// lark_id can never accidentally land on another existing row, because domain is
// domain_user's PRIMARY KEY and therefore identifies its row on its own; the
// membership guard at the end keeps that reasoning from silently turning into a
// false counterexample should the candidate sets ever change. When domain_user is
// empty there is nothing to mutate, so a fabricated triple is used.
func ddfkInconsistentTriple(op ddfkOp, st *ddfkState, absentSeq *int) ddfkTriple {
	// absent returns a domain no operation of this test ever binds: manual
	// domains are "mN.", quick-start labels are "qs-N.".
	absent := func() string {
		*absentSeq++
		return fmt.Sprintf("absent-%d.%s", *absentSeq, ddfkMailDomain)
	}

	if len(st.DomainUser) == 0 {
		return ddfkTriple{Domain: absent(), AppID: op.app(), LarkID: op.lark()}
	}

	base := st.DomainUser[op.BaseSel%len(st.DomainUser)]
	tr := base
	switch op.MutateSel % 3 {
	case 0:
		tr.AppID = ddfkOtherApp(base.AppID)
	case 1:
		tr.LarkID = ddfkOtherLark(base.LarkID)
	default:
		tr.Domain = absent()
	}
	if _, exists := st.Bindings[tr]; exists {
		tr.Domain = absent()
	}
	return tr
}

// ---------------------------------------------------------------------------
// the property
// ---------------------------------------------------------------------------

// ddfkRunSequence replays one generated sequence against a fresh database and
// returns "" when Property 4 held throughout, or a description of the first
// violation.
func ddfkRunSequence(t *testing.T, ops []ddfkOp, cov ddfkCoverage) string {
	t.Helper()

	d := newTestDB(t)
	defer func() { _ = d.Close() }()

	// Deterministic, collision-free quick-start labels. The regenerate loop is
	// Property 5's subject; here every candidate must be free on the first try so
	// a counterexample is reproducible from the operation sequence alone. The
	// sequence is replayed on one goroutine, so the counter needs no locking.
	labelSeq := 0
	d.randName = func() string {
		labelSeq++
		return fmt.Sprintf("qs-%d", labelSeq)
	}

	// Several connections at once, every one of them enforcing foreign keys. The
	// first is held for the whole sequence and carries the inconsistent inserts,
	// so those rejections come from a connection that wrote none of the rows.
	conns := ddfkHoldConns(t, d, ddfkProbeConns)
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	pinned := conns[0]

	absentSeq := 0

	if msg := ddfkCheckInvariants(t, d, "before any operation"); msg != "" {
		return msg
	}

	for i, op := range ops {
		where := fmt.Sprintf("op %d/%d %s", i+1, len(ops), op)
		before := ddfkSnapshot(t, d)
		cov.hit(string(op.Kind))

		var msg string
		switch op.Kind {
		case ddfkBind:
			msg = ddfkApplyBind(t, d, op, before, where)
		case ddfkQuickStart:
			msg = ddfkApplyQuickStart(t, d, op, before, where)
		case ddfkUnbind:
			msg = ddfkApplyUnbind(t, d, op, before, cov, where)
		case ddfkBadInsert:
			msg = ddfkApplyBadInsert(t, pinned, d, op, before, &absentSeq, cov, where)
		default:
			t.Fatalf("unknown operation kind %q", op.Kind)
		}
		if msg != "" {
			return msg
		}
		if msg := ddfkCheckInvariants(t, d, where); msg != "" {
			return msg
		}

		// Record whether the state the invariants just held over actually
		// contained the cross-App collision this property exists for: one open_id
		// holding an independent default under both Apps.
		after := ddfkSnapshot(t, d)
		for _, larkID := range ddfkLarkIDs {
			_, underA := after.DefaultOf[ddfkUserKey{AppID: ddfkApps[0], LarkID: larkID}]
			_, underB := after.DefaultOf[ddfkUserKey{AppID: ddfkApps[1], LarkID: larkID}]
			if underA && underB {
				cov.hit(ddfkReachedCrossAppSame)
			}
		}
	}
	return ""
}

// TestDefaultDomainOwnershipAndCascadeProperty is Property 4.
//
// For any sequence of up to 40 operations drawn from {bind, quickStart, unbind,
// direct inconsistent insert} over a small set of App_IDs and open_ids (with the
// same open_id present under both Apps), every state the database passes through
// satisfies: default_domain's triples all exist in domain_user, foreign_key_check
// is clean, no (app_id, lark_id) has two defaults, a domain_user delete clears
// exactly the default_domain rows referencing its triple, and an inconsistent
// direct insert is refused without changing a row.
//
// Validates: Requirements 4.3, 4.15, 6.14, 7.5
//
// Feature: multi-app-support, Property 4: 对于任意通过公开 API 可达的数据库状态，default_domain 的每一行的 (domain, app_id, lark_id) 三元组都存在于 domain_user 中，且 PRAGMA foreign_key_check 返回 0 行违规；每个 (app_id, lark_id) 在 default_domain 中至多一行；删除 domain_user 中某行后，引用该三元组的 default_domain 行数变为 0，而其它 User_Key 的 default_domain 行不变。
func TestDefaultDomainOwnershipAndCascadeProperty(t *testing.T) {
	properties := gopter.NewProperties(ddfkParams())
	cov := ddfkCoverage{}

	properties.Property("default_domain always belongs to the same User_Key and cascades with it", prop.ForAll(
		func(ops []ddfkOp) string {
			return ddfkRunSequence(t, ops, cov)
		},
		ddfkGenOpSequence(),
	))

	properties.TestingRun(t)

	// A green property proves nothing about a path the generator never took, so
	// every interesting path has to have been reached at least once.
	for _, path := range []string{
		ddfkReachedBind,
		ddfkReachedQuickStart,
		ddfkReachedUnbind,
		ddfkReachedBadInsert,
		ddfkReachedCascade,
		ddfkReachedFKRejection,
		ddfkReachedCrossAppSame,
	} {
		if cov[path] == 0 {
			t.Errorf("the generated sequences never reached %q, so the property is vacuous for that path", path)
		}
	}
}

// TestDefaultDomainOwnershipFixedExample is the literal fixture requirement
// 15.21 asks for, run on a migrated schema with foreign_keys enforced on every
// connection: with domain "x" owned by (app-a, A) in domain_user,
//
//   - inserting default_domain (app-b, B, x) fails on the composite foreign key
//     and leaves the row count unchanged,
//   - inserting (app-a, A, x) succeeds,
//   - deleting x from domain_user cascades that default_domain row away,
//   - and foreign_key_check reports nothing at any point.
//
// The bystander User_Key is the SAME open_id "A" under the other App, and it
// keeps its own default throughout: a cascade that matched on fewer than all
// three key columns would take it down too. It is deliberately not (app-b, B),
// so the rejected insert below cannot be refused by the (app_id, lark_id)
// primary key and the composite foreign key is the only constraint that can
// fire.
//
// Validates: Requirements 4.3, 6.14, 7.5
func TestDefaultDomainOwnershipFixedExample(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const (
		larkA = "A"
		larkB = "B"
		x     = "x"
		y     = "y"
	)

	// Every connection the pool can hand out enforces foreign keys.
	conns := ddfkHoldConns(t, d, ddfkProbeConns)
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	// domain_user: x belongs to (app-a, A); y is the bystander, owned by the same
	// open_id under app-b, and is that User_Key's default.
	if err := d.InsertDomain(ctx, x, appA, larkA); err != nil {
		t.Fatalf("bind %q to %s/%s: %v", x, appA, larkA, err)
	}
	if err := d.InsertDomain(ctx, y, appB, larkA); err != nil {
		t.Fatalf("bind %q to %s/%s: %v", y, appB, larkA, err)
	}
	if _, err := d.db.ExecContext(ctx,
		`INSERT INTO default_domain (domain, app_id, lark_id) VALUES (?, ?, ?)`,
		y, appB, larkA); err != nil {
		t.Fatalf("seed bystander default (%s, %s) -> %s: %v", appB, larkA, y, err)
	}

	// (app-b, B, x) is inconsistent with domain_user: it must be refused, and
	// default_domain must not grow.
	before := countRows(t, d, "default_domain")
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO default_domain (domain, app_id, lark_id) VALUES (?, ?, ?)`,
		x, appB, larkB)
	if err == nil {
		t.Errorf("inserting default_domain (app_id=%s, lark_id=%s, domain=%s) succeeded; "+
			"want the composite foreign key of requirement 4.3 to reject it", appB, larkB, x)
	} else if !strings.Contains(strings.ToUpper(err.Error()), "FOREIGN KEY") {
		t.Errorf("rejection of (app_id=%s, lark_id=%s, domain=%s) reported %v, "+
			"want a FOREIGN KEY constraint failure", appB, larkB, x, err)
	}
	if got := countRows(t, d, "default_domain"); got != before {
		t.Fatalf("default_domain rows after the rejected insert = %d, want %d (unchanged)", got, before)
	}

	// The consistent triple is accepted.
	if _, err := d.db.ExecContext(ctx,
		`INSERT INTO default_domain (domain, app_id, lark_id) VALUES (?, ?, ?)`,
		x, appA, larkA); err != nil {
		t.Fatalf("inserting the consistent triple (app_id=%s, lark_id=%s, domain=%s): %v", appA, larkA, x, err)
	}
	if got, ok := defaultDomainOf(t, d, appA, larkA); !ok || got != x {
		t.Fatalf("default of %s/%s = (%q, %v), want (%q, true)", appA, larkA, got, ok, x)
	}

	// Deleting x from domain_user cascades its default_domain row away, and
	// leaves the bystander alone.
	deleted, err := d.DeleteDomainOwned(ctx, x, appA, larkA)
	if err != nil {
		t.Fatalf("DeleteDomainOwned(%q, %s, %s): %v", x, appA, larkA, err)
	}
	if !deleted {
		t.Fatalf("DeleteDomainOwned(%q, %s, %s) deleted nothing, want the binding removed", x, appA, larkA)
	}
	if got := countDefaultDomainForUser(t, d, appA, larkA); got != 0 {
		t.Errorf("default_domain rows for %s/%s after unbinding %q = %d, want 0 (ON DELETE CASCADE did not fire)",
			appA, larkA, x, got)
	}
	if got, ok := defaultDomainOf(t, d, appB, larkA); !ok || got != y {
		t.Errorf("bystander default of %s/%s = (%q, %v), want (%q, true) "+
			"(the cascade matched on fewer than all three key columns)", appB, larkA, got, ok, y)
	}

	// And the database agrees nothing dangles.
	violations, err := ddfkForeignKeyCheck(d)
	if err != nil {
		t.Fatalf("run foreign_key_check: %v", err)
	}
	if len(violations) != 0 {
		t.Errorf("foreign_key_check reported %d violation(s): %v", len(violations), violations)
	}
}
