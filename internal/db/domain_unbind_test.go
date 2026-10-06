package db

// domain_unbind_test.go owns Property 3 of the multi-app-support design: the
// *scope* of an unbind.
//
//	For any database state and any unbind request (App_ID, open_id, domain),
//	the number of affected rows is 1 if and only if domain_user holds a row
//	matching that triple exactly. Otherwise it is 0, the contents of
//	domain_user and default_domain are unchanged, and the caller learns
//	nothing about who does own the domain. When it is 1, the domain is gone
//	from the committed database by the time the call returns.
//
// Two deliberate substitutions, both forced by the layer this file tests:
//
//   - **The in-memory routing map is not here.** It lives in internal/io, which
//     cannot be imported from internal/db. The database-level equivalent is
//     asserted instead: on a miss the whole database is byte-for-byte unchanged
//     (so there is nothing for io to react to), and on a hit the deleted row is
//     already invisible to a connection that was checked out *before* the call —
//     proof the DELETE was committed before DeleteDomainOwned returned, which is
//     exactly the precondition requirement 7.4's ordering ("remove from the map
//     only after the commit succeeds") is built on.
//   - **The receipt is not here either.** Non-disclosure (requirements 7.2, 7.3)
//     is asserted on the only channel this layer has: a non-matching unbind must
//     return (false, nil) — no error string, hence no App_ID and no open_id of
//     the real owner can travel upwards at all. When an error *is* returned
//     (the failing-delete branch of requirement 7.8) its text is checked against
//     the owner's open_id. It is deliberately NOT checked against the owner's
//     App_ID: an App_ID may be a single character (requirement 2.1), so a
//     substring search for it would report a false leak on ordinary error text —
//     the same trap the design records for Property 21.
//
// Every package-level identifier in this file carries the `unbind` prefix so it
// cannot collide with the other test files of this package.
//
// Validates: Requirements 7.1, 7.2, 7.3, 7.4, 7.7, 7.8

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
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/testutil"
)

// unbindMinSuccessfulTests is the iteration count every property of this spec
// runs at.
const unbindMinSuccessfulTests = 100

// unbindParams returns the gopter parameters for this file.
func unbindParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = unbindMinSuccessfulTests
	return params
}

// unbindFailf builds the non-empty string a gopter check function returns to
// falsify the property. The empty string means the property held for the sample.
func unbindFailf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// unbindQuickStartParent is the allocation parent handed to BindDefaultDomainTx
// while seeding. It is a namespace of its own, disjoint from unbindDomainPool, so
// a generated pool domain can never coincide with a generated default domain.
const unbindQuickStartParent = "quickstart.unbind.example"

// unbindDomainPool is the small, high-collision domain candidate set Property 2's
// generator prescribes (3..6 candidates are drawn from it). Every entry is
// already in the normalized form the database stores — lowercase ASCII, at most
// 253 bytes in total, every label at most 63 — so "a row matches the request" is
// decided by plain byte equality, with no normalization oracle in the way.
var unbindDomainPool = []string{
	"one.unbind.example",
	"two.unbind.example",
	"three.unbind.example",
	"team-a.unbind.example",
	"n0de.unbind.example",
	"deep.nested.unbind.example",
}

// unbindUnmatchableDomains are request domains that can never match a stored
// row. They cover two situations the io layer keeps apart but that reach this
// layer as one and the same case:
//
//   - a well-formed domain that simply is not bound, and
//   - a spelling normalization would have rejected or rewritten (uppercase, a
//     trailing root dot, an illegal host character, an over-long label, an
//     over-long total). io returns "invalid domain" for those before ever
//     calling in (requirement 7.7), so what this layer has to guarantee is that
//     such a value deletes nothing and changes nothing.
var unbindUnmatchableDomains = []string{
	"",                     // empty
	"UPPER.unbind.example", // not folded: only lowercase values are ever stored
	"never.bound.example",  // well formed, never bound
	"bad_domain.example",   // '_' is not a legal host character
	"one.unbind.example.",  // trailing root dot: normalization strips it
	strings.Repeat("l", 64) + ".unbind.example", // label over 63 bytes
	strings.Repeat("a.", 130) + "example",       // over 253 bytes in total
}

// unbindUntouchedTables are the tables an unbind has no business writing to. The
// property asserts their snapshots are identical even on the hit path.
var unbindUntouchedTables = []string{
	"block_sender", "block_domain", "block_receiver", "user_settings", "broadcast_job",
}

// unbindCancelRate is the reciprocal probability of injecting a failing delete:
// one sample in unbindCancelRate exercises requirement 7.8 instead of the
// hit/miss core. The remaining ~90 samples keep the 50/50 split between "an
// existing row" and "a mutated triple" the task prescribes.
const unbindCancelRate = 10

// ---------------------------------------------------------------------------
// Scenario
// ---------------------------------------------------------------------------

// unbindTriple is one row of domain_user — and, with its fields reordered, one
// row of default_domain. Both tables consist of exactly these three columns, so
// a set of triples is the *complete* content of either table, which is what makes
// the content assertions below exhaustive rather than partial.
type unbindTriple struct {
	Domain string
	AppID  string
	LarkID string
}

func (tr unbindTriple) String() string {
	return fmt.Sprintf("(app=%s open_id=%s domain=%s)", tr.AppID, tr.LarkID, tr.Domain)
}

// unbindBindRef is one seeded bind request, as indices into the scenario's
// candidate pools.
type unbindBindRef struct {
	AppI    int
	OpenI   int
	DomainI int
}

// unbindUserRef is one User_Key that gets a quick-start default domain, so that
// default_domain is non-empty for most samples and "default_domain unchanged"
// says something.
type unbindUserRef struct {
	AppI  int
	OpenI int
}

// unbindTargetKind is how the unbind request is derived from the pre-state.
type unbindTargetKind string

const (
	// unbindTargetExisting takes a row of the pre-state verbatim: a guaranteed
	// match.
	unbindTargetExisting unbindTargetKind = "existing-row"
	// unbindTargetOtherApp keeps the domain and the open_id and swaps in another
	// App_ID — the cross-App attempt of requirement 7.2.
	unbindTargetOtherApp unbindTargetKind = "other-app"
	// unbindTargetOtherOpenID keeps the domain and the App_ID and swaps in
	// another open_id — the same-App, other-user attempt of requirement 7.3.
	unbindTargetOtherOpenID unbindTargetKind = "other-open-id"
	// unbindTargetOtherDomain keeps the User_Key and swaps in another pooled
	// domain. This one is NOT a guaranteed miss: the same user may well own that
	// domain too, which is why the expected outcome is always computed from the
	// pre-state rather than from the mutation kind.
	unbindTargetOtherDomain unbindTargetKind = "other-domain"
	// unbindTargetUnmatchableDomain keeps the User_Key and swaps in a domain no
	// row can carry (requirement 7.7).
	unbindTargetUnmatchableDomain unbindTargetKind = "unmatchable-domain"
)

// unbindMutationKinds are the mutations the "not an existing row" half of the
// generator draws from.
var unbindMutationKinds = []unbindTargetKind{
	unbindTargetOtherApp,
	unbindTargetOtherOpenID,
	unbindTargetOtherDomain,
	unbindTargetUnmatchableDomain,
}

// unbindScenario is one complete input: the candidate pools, the bind sequence
// that builds the random database state, the User_Keys that additionally get a
// default domain, and the single unbind request to run against the result.
type unbindScenario struct {
	AppIDs  []string
	OpenIDs []string
	Domains []string
	Binds   []unbindBindRef
	Quick   []unbindUserRef

	Kind unbindTargetKind
	// Pick selects the pre-state row the request is derived from (modulo the row
	// count, which is only known once the state is built).
	Pick int
	// Swap selects the replacement App_ID / open_id / domain of a mutation.
	Swap int
	// Cancel injects a delete that fails before touching the database.
	Cancel bool
}

func (sc unbindScenario) String() string {
	return fmt.Sprintf("apps=%d open_ids=%d domains=%d binds=%d quick=%d kind=%s cancel=%t",
		len(sc.AppIDs), len(sc.OpenIDs), len(sc.Domains), len(sc.Binds), len(sc.Quick), sc.Kind, sc.Cancel)
}

// genUnbindScenario is Property 3's generator: Property 2's bind-sequence
// generator (1..40 (App_ID, open_id, domain) triples over 2..4 App_IDs, 2..3
// open_ids — reused across Apps by construction — and 3..6 domains, so
// collisions are frequent) followed by a 50/50 draw between "a triple that
// really is in the database" and "a mutated triple".
//
// Values come only from the gopter RNG, so a sample is reproducible from its
// seed. No shrinker is attached: shrinking would have to shrink the pools and
// the selectors consistently, and a shrunk scenario whose pools no longer hold
// two distinct App_IDs could not express the cross-App case at all.
func genUnbindScenario() gopter.Gen {
	appIDGen := testutil.GenAppID()
	openIDGen := testutil.GenOpenID()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(unbindDrawScenario(params, appIDGen, openIDGen), gopter.NoShrinker)
	}
}

func unbindDrawScenario(params *gopter.GenParameters, appIDGen, openIDGen gopter.Gen) unbindScenario {
	rng := params.Rng

	sc := unbindScenario{
		AppIDs:  unbindDrawDistinct(params, appIDGen, 2+rng.Intn(3), unbindFallbackAppID),
		OpenIDs: unbindDrawDistinct(params, openIDGen, 2+rng.Intn(2), unbindFallbackOpenID),
		Domains: unbindDomainPool[:3+rng.Intn(4)],
		Pick:    rng.Int(),
		Swap:    rng.Int(),
		Cancel:  rng.Intn(unbindCancelRate) == 0,
	}

	binds := 1 + rng.Intn(40)
	sc.Binds = make([]unbindBindRef, binds)
	for i := range sc.Binds {
		sc.Binds[i] = unbindBindRef{
			AppI:    rng.Intn(len(sc.AppIDs)),
			OpenI:   rng.Intn(len(sc.OpenIDs)),
			DomainI: rng.Intn(len(sc.Domains)),
		}
	}

	sc.Quick = make([]unbindUserRef, rng.Intn(4))
	for i := range sc.Quick {
		sc.Quick[i] = unbindUserRef{
			AppI:  rng.Intn(len(sc.AppIDs)),
			OpenI: rng.Intn(len(sc.OpenIDs)),
		}
	}

	if rng.Intn(2) == 0 {
		sc.Kind = unbindTargetExisting
	} else {
		sc.Kind = unbindMutationKinds[rng.Intn(len(unbindMutationKinds))]
	}
	return sc
}

// unbindDrawDistinct draws n distinct strings from g. The shared generators draw
// from small pools on purpose (that is how the same open_id ends up under
// several Apps), so collisions are common and are resolved with a fallback
// family rather than by discarding the sample — the property needs at least two
// distinct App_IDs and two distinct open_ids to express "another App" and
// "another user of the same App" at all.
func unbindDrawDistinct(params *gopter.GenParameters, g gopter.Gen, n int, fallback func(int) string) []string {
	out := make([]string, 0, n)
	seen := make(map[string]bool, n)
	for fb := 0; len(out) < n; {
		value := unbindDrawString(params, g)
		for value == "" || seen[value] {
			value = fallback(fb)
			fb++
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

// unbindDrawString retrieves one string from a string generator.
func unbindDrawString(params *gopter.GenParameters, g gopter.Gen) string {
	value, ok := g(params).Retrieve()
	if !ok {
		return ""
	}
	s, ok := value.(string)
	if !ok {
		return ""
	}
	return s
}

// unbindFallbackAppID yields a valid App_ID (requirement 2.1 shape) from an
// infinite family, so the distinct-draw loop always terminates.
func unbindFallbackAppID(i int) string {
	return fmt.Sprintf("unbind-app-%d", i)
}

// unbindFallbackOpenID yields a Lark-shaped open_id from an infinite family.
func unbindFallbackOpenID(i int) string {
	return fmt.Sprintf("ou_unbind%023d", i)
}

// ---------------------------------------------------------------------------
// Property 3
// ---------------------------------------------------------------------------

// TestUnbindOwnershipScopeProperty is Property 3.
//
// Validates: Requirements 7.1, 7.2, 7.3, 7.4, 7.7, 7.8
//
// Feature: multi-app-support, Property 3: 对于任意库状态与任意解绑请求 (App_ID, open_id, domain)，删除影响行数为 1 当且仅当 domain_user 中存在恰好匹配该三元组的行；否则影响行数为 0，且 domain_user、default_domain 的行数与内容、内存路由映射均不变，回执不披露归属方的 App_ID 与 open_id。
func TestUnbindOwnershipScopeProperty(t *testing.T) {
	properties := gopter.NewProperties(unbindParams())

	properties.Property("an unbind removes the caller's own row, or nothing at all", prop.ForAll(
		func(sc unbindScenario) string {
			return unbindRunScenario(t, sc)
		},
		genUnbindScenario(),
	))

	properties.TestingRun(t)
}

// unbindRunScenario builds the scenario's database state, runs the single unbind
// and returns "" when the property held, or a description of the violation.
//
// Setup problems abort with Fatalf: a fixture that will not load is a defect of
// the test, not a counterexample.
func unbindRunScenario(t *testing.T, sc unbindScenario) string {
	t.Helper()
	ctx := context.Background()

	d := newTestDB(t)
	defer func() { _ = d.Close() }()

	// --- 1. the random pre-state, built through the public API only ---
	for _, b := range sc.Binds {
		domain, appID, larkID := sc.Domains[b.DomainI], sc.AppIDs[b.AppI], sc.OpenIDs[b.OpenI]
		// A collision with another User_Key is an ordinary outcome of the bind
		// sequence (Property 2's subject), not a setup failure.
		if err := d.InsertDomain(ctx, domain, appID, larkID); err != nil && !errors.Is(err, ErrDomainBoundToOther) {
			t.Fatalf("seed InsertDomain(%q, %q, %q): %v", domain, appID, larkID, err)
		}
	}
	for _, q := range sc.Quick {
		appID, larkID := sc.AppIDs[q.AppI], sc.OpenIDs[q.OpenI]
		if _, err := d.BindDefaultDomainTx(ctx, appID, larkID, unbindQuickStartParent); err != nil {
			t.Fatalf("seed BindDefaultDomainTx(%q, %q): %v", appID, larkID, err)
		}
	}

	// --- 2. the pre-state, read without going through the code under test ---
	before := testutil.SnapshotAllTables(t, d.db)
	beforeRows := unbindReadTriples(t, d, "domain_user")
	beforeDefaults := unbindReadTriples(t, d, "default_domain")
	if len(beforeRows) == 0 {
		t.Fatalf("pre-state holds no domain_user row although %d bind(s) were seeded", len(sc.Binds))
	}

	req := unbindRequestFor(sc, beforeRows)
	owner, owned := unbindOwnerOf(beforeRows, req.Domain)
	// The oracle: domain is the primary key, so "a row matches the triple
	// exactly" is "the domain is bound AND its User_Key is the requesting one".
	wantDeleted := owned && owner == req

	// A connection checked out for the whole call. DeleteDomainOwned therefore
	// runs on a different one, which is what makes a read here evidence about
	// *committed* state rather than about the deleting connection's own view.
	witness, err := d.db.Conn(ctx)
	if err != nil {
		t.Fatalf("check out witness connection: %v", err)
	}
	defer func() { _ = witness.Close() }()

	callCtx := ctx
	if sc.Cancel {
		canceled, cancel := context.WithCancel(ctx)
		cancel() // the delete now fails before it can reach the database
		callCtx = canceled
	}

	deleted, delErr := d.DeleteDomainOwned(callCtx, req.Domain, req.AppID, req.LarkID)

	// --- 3. the failing-delete branch (requirement 7.8) ---
	if sc.Cancel {
		if delErr == nil {
			return unbindFailf("DeleteDomainOwned%s ran with a canceled context and returned no error", req)
		}
		if deleted {
			return unbindFailf("DeleteDomainOwned%s failed with %v yet reported a deletion", req, delErr)
		}
		if msg := unbindCheckNoDisclosure(delErr, req, owner, owned); msg != "" {
			return msg
		}
		return unbindCheckUnchanged(t, d, before, "a failed delete")
	}

	if delErr != nil {
		return unbindFailf("DeleteDomainOwned%s returned an unexpected error: %v", req, delErr)
	}

	// --- 4. affected rows == 1 exactly when a row matches the triple ---
	if deleted != wantDeleted {
		return unbindFailf("DeleteDomainOwned%s reported deleted=%t, want %t (%s; kind=%s)",
			req, deleted, wantDeleted, unbindOwnerText(owner, owned), sc.Kind)
	}

	if !wantDeleted {
		// Requirements 7.2, 7.3, 7.7: no row is deleted, no row changes, and the
		// caller is told nothing about the real owner — (false, nil) has no
		// channel to disclose an App_ID or an open_id through.
		if msg := unbindCheckUnchanged(t, d, before, "a non-matching unbind of "+req.String()); msg != "" {
			return msg
		}
		if owned && !unbindRowExists(t, witness, owner) {
			return unbindFailf("the row %s of another User_Key vanished after the non-matching unbind%s", owner, req)
		}
		return ""
	}

	// Requirement 7.1: exactly the requested row is gone. domain_user holds
	// nothing but the triple, so comparing triple sets compares full contents.
	wantRows := unbindWithout(beforeRows, req)
	if gotRows := unbindReadTriples(t, d, "domain_user"); !reflect.DeepEqual(wantRows, gotRows) {
		return unbindFailf("domain_user after unbinding%s:\n  want %v\n  got  %v", req, wantRows, gotRows)
	}
	// default_domain is reached only through the composite FK's ON DELETE
	// CASCADE: the row that pointed at this very triple goes away with it and
	// every other User_Key's default stays. (The cascade itself is Property 4's
	// subject; here it merely fixes the expected content.)
	wantDefaults := unbindWithout(beforeDefaults, req)
	if gotDefaults := unbindReadTriples(t, d, "default_domain"); !reflect.DeepEqual(wantDefaults, gotDefaults) {
		return unbindFailf("default_domain after unbinding%s:\n  want %v\n  got  %v", req, wantDefaults, gotDefaults)
	}

	after := testutil.SnapshotAllTables(t, d.db)
	if after.UserVersion != before.UserVersion {
		return unbindFailf("user_version changed from %d to %d across an unbind", before.UserVersion, after.UserVersion)
	}
	if msg := unbindCheckStructure(before, after); msg != "" {
		return msg
	}
	for _, table := range unbindUntouchedTables {
		want, _ := before.Table(table)
		got, _ := after.Table(table)
		if !reflect.DeepEqual(want, got) {
			return unbindFailf("unbinding%s changed table %s, which it must not touch", req, table)
		}
	}

	// Requirement 7.4: the row is already invisible to a connection that was
	// checked out before the call, so the DELETE was committed by the time
	// DeleteDomainOwned returned — the ordering the io layer's "drop from the
	// routing map only afterwards" relies on.
	if unbindRowExists(t, witness, req) {
		return unbindFailf("DeleteDomainOwned%s reported success but the row is still visible on a "+
			"connection held across the call: the DELETE was not committed before the call returned", req)
	}
	return ""
}

// unbindRequestFor derives the unbind request from the pre-state. rows must be
// non-empty.
func unbindRequestFor(sc unbindScenario, rows []unbindTriple) unbindTriple {
	base := rows[sc.Pick%len(rows)]
	switch sc.Kind {
	case unbindTargetOtherApp:
		return unbindTriple{
			Domain: base.Domain,
			AppID:  unbindOtherThan(sc.AppIDs, base.AppID, sc.Swap),
			LarkID: base.LarkID,
		}
	case unbindTargetOtherOpenID:
		return unbindTriple{
			Domain: base.Domain,
			AppID:  base.AppID,
			LarkID: unbindOtherThan(sc.OpenIDs, base.LarkID, sc.Swap),
		}
	case unbindTargetOtherDomain:
		return unbindTriple{
			Domain: sc.Domains[sc.Swap%len(sc.Domains)],
			AppID:  base.AppID,
			LarkID: base.LarkID,
		}
	case unbindTargetUnmatchableDomain:
		return unbindTriple{
			Domain: unbindUnmatchableDomains[sc.Swap%len(unbindUnmatchableDomains)],
			AppID:  base.AppID,
			LarkID: base.LarkID,
		}
	default:
		return base
	}
}

// unbindOtherThan returns the entry of values at offset that differs from
// exclude. The pools hold at least two distinct entries, so one exists.
func unbindOtherThan(values []string, exclude string, offset int) string {
	for i := range values {
		if v := values[(offset+i)%len(values)]; v != exclude {
			return v
		}
	}
	return exclude
}

// unbindOwnerOf returns the row that owns domain in the pre-state.
func unbindOwnerOf(rows []unbindTriple, domain string) (unbindTriple, bool) {
	for _, row := range rows {
		if row.Domain == domain {
			return row, true
		}
	}
	return unbindTriple{}, false
}

// unbindOwnerText describes the ownership situation for a failure message.
func unbindOwnerText(owner unbindTriple, owned bool) string {
	if !owned {
		return "the domain is not bound at all"
	}
	return "the domain is bound to " + owner.String()
}

// ---------------------------------------------------------------------------
// Assertions
// ---------------------------------------------------------------------------

// unbindCheckUnchanged re-snapshots the whole database and reports any
// difference. It covers "the row counts and the contents of domain_user and
// default_domain are unchanged" exhaustively — both tables consist of nothing
// but the triple — and extends the same guarantee to the other five tables, the
// structures and `user_version`.
func unbindCheckUnchanged(t *testing.T, d *DB, before testutil.Snapshot, what string) string {
	t.Helper()
	after := testutil.SnapshotAllTables(t, d.db)
	if before.Equal(after) {
		return ""
	}
	return unbindFailf("%s changed the database:\n%s", what, before.Diff(after))
}

// unbindCheckStructure reports a change to the structure of the two tables an
// unbind may touch: only rows may differ, never columns, indexes or foreign
// keys.
func unbindCheckStructure(before, after testutil.Snapshot) string {
	for _, table := range []string{"domain_user", "default_domain"} {
		want, _ := before.Table(table)
		got, _ := after.Table(table)
		switch {
		case want.Exists != got.Exists:
			return unbindFailf("table %s: exists %t before, %t after an unbind", table, want.Exists, got.Exists)
		case !reflect.DeepEqual(want.Columns, got.Columns):
			return unbindFailf("table %s: columns changed across an unbind: %v -> %v", table, want.Columns, got.Columns)
		case !reflect.DeepEqual(want.Indexes, got.Indexes):
			return unbindFailf("table %s: indexes changed across an unbind: %v -> %v", table, want.Indexes, got.Indexes)
		case !reflect.DeepEqual(want.ForeignKeys, got.ForeignKeys):
			return unbindFailf("table %s: foreign keys changed across an unbind: %v -> %v", table, want.ForeignKeys, got.ForeignKeys)
		}
	}
	return ""
}

// unbindCheckNoDisclosure asserts a returned error does not carry the owning
// open_id when the owner is somebody else. open_ids are 35-byte "ou_" values, so
// a substring search for one cannot collide with ordinary error text; the owning
// App_ID is deliberately not searched for, because a one-character App_ID
// (requirement 2.1) would match almost any message.
func unbindCheckNoDisclosure(err error, req, owner unbindTriple, owned bool) string {
	if err == nil || !owned || owner == req {
		return ""
	}
	if strings.Contains(err.Error(), owner.LarkID) {
		return unbindFailf("the error returned for%s names the owning open_id %q: %v", req, owner.LarkID, err)
	}
	return ""
}

// ---------------------------------------------------------------------------
// Independent reads
// ---------------------------------------------------------------------------

// unbindReadTriples reads the complete contents of domain_user or
// default_domain, sorted so the comparison does not depend on storage order.
// It goes straight to SQL rather than through the package's own selectors, so the
// assertions do not lean on the code under test. The result is never nil, so
// reflect.DeepEqual against a computed expectation is meaningful for empty
// tables too.
func unbindReadTriples(t testing.TB, d *DB, table string) []unbindTriple {
	t.Helper()
	// table is one of two literals from this file, never input.
	rows, err := d.db.QueryContext(context.Background(),
		`SELECT domain, app_id, lark_id FROM "`+table+`"`)
	if err != nil {
		t.Fatalf("read %s: %v", table, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]unbindTriple, 0, 8)
	for rows.Next() {
		var tr unbindTriple
		if err := rows.Scan(&tr.Domain, &tr.AppID, &tr.LarkID); err != nil {
			t.Fatalf("scan %s: %v", table, err)
		}
		out = append(out, tr)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %s: %v", table, err)
	}
	unbindSort(out)
	return out
}

// unbindRowExists reports whether the triple is present, read on the caller's
// own connection.
func unbindRowExists(t testing.TB, c *sql.Conn, tr unbindTriple) bool {
	t.Helper()
	var n int
	if err := c.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM domain_user WHERE domain = ? AND app_id = ? AND lark_id = ?`,
		tr.Domain, tr.AppID, tr.LarkID,
	).Scan(&n); err != nil {
		t.Fatalf("witness read of %s: %v", tr, err)
	}
	return n > 0
}

// unbindWithout returns rows with every entry equal to drop removed, sorted like
// unbindReadTriples so the two are directly comparable.
func unbindWithout(rows []unbindTriple, drop unbindTriple) []unbindTriple {
	out := make([]unbindTriple, 0, len(rows))
	for _, row := range rows {
		if row == drop {
			continue
		}
		out = append(out, row)
	}
	unbindSort(out)
	return out
}

// unbindSort orders triples by domain, then App_ID, then open_id.
func unbindSort(rows []unbindTriple) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Domain != rows[j].Domain {
			return rows[i].Domain < rows[j].Domain
		}
		if rows[i].AppID != rows[j].AppID {
			return rows[i].AppID < rows[j].AppID
		}
		return rows[i].LarkID < rows[j].LarkID
	})
}

// ---------------------------------------------------------------------------
// Deterministic companions
// ---------------------------------------------------------------------------

// TestUnbindOwnershipExamples pins the four named cases of requirement 7 as
// fixed examples, so each one is covered by construction rather than by the
// generator happening to reach it.
func TestUnbindOwnershipExamples(t *testing.T) {
	const (
		userA  = "ou_aaaa0000000000000000000000000000"
		userB  = "ou_bbbb0000000000000000000000000000"
		domain = "one.unbind.example"
	)

	// seed binds domain to (appA, userA) and gives that User_Key a default
	// domain, plus an untouched bystander row for (appB, userA).
	seed := func(t *testing.T) (*DB, string) {
		t.Helper()
		d := newTestDB(t)
		ctx := context.Background()
		if err := d.InsertDomain(ctx, domain, appA, userA); err != nil {
			t.Fatalf("InsertDomain: %v", err)
		}
		if err := d.InsertDomain(ctx, "two.unbind.example", appB, userA); err != nil {
			t.Fatalf("InsertDomain bystander: %v", err)
		}
		def, err := d.BindDefaultDomainTx(ctx, appA, userA, unbindQuickStartParent)
		if err != nil {
			t.Fatalf("BindDefaultDomainTx: %v", err)
		}
		return d, def
	}

	// The misses: another App (7.2), another user of the same App (7.3) and a
	// domain spelling no row can carry (7.7).
	misses := []struct {
		name           string
		appID, larkID  string
		requestDomain  string
		requirementRef string
	}{
		{"other app", appB, userA, domain, "7.2"},
		{"other open_id in the same app", appA, userB, domain, "7.3"},
		{"uppercase spelling", appA, userA, "ONE.UNBIND.EXAMPLE", "7.7"},
		{"trailing root dot", appA, userA, domain + ".", "7.7"},
		{"unbound domain", appA, userA, "never.bound.example", "7.2"},
	}
	for _, tc := range misses {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := seed(t)
			before := testutil.SnapshotAllTables(t, d.db)

			deleted, err := d.DeleteDomainOwned(context.Background(), tc.requestDomain, tc.appID, tc.larkID)
			if err != nil {
				t.Fatalf("DeleteDomainOwned: unexpected error: %v", err)
			}
			if deleted {
				t.Errorf("deleted = true, want false (requirement %s: the triple matches no row)", tc.requirementRef)
			}
			if msg := unbindCheckUnchanged(t, d, before, "a non-matching unbind"); msg != "" {
				t.Error(msg)
			}
		})
	}

	t.Run("owner unbinds own domain", func(t *testing.T) {
		d, def := seed(t)
		ctx := context.Background()

		deleted, err := d.DeleteDomainOwned(ctx, domain, appA, userA)
		if err != nil {
			t.Fatalf("DeleteDomainOwned: %v", err)
		}
		if !deleted {
			t.Fatal("deleted = false, want true (requirement 7.1: the triple matches exactly one row)")
		}

		// The default domain of that User_Key is a different domain, so it and
		// its default_domain row survive; only the unbound domain is gone.
		want := []unbindTriple{
			{Domain: def, AppID: appA, LarkID: userA},
			{Domain: "two.unbind.example", AppID: appB, LarkID: userA},
		}
		unbindSort(want)
		if got := unbindReadTriples(t, d, "domain_user"); !reflect.DeepEqual(want, got) {
			t.Errorf("domain_user =\n  %v\nwant\n  %v", got, want)
		}
		if n := countRows(t, d, "default_domain"); n != 1 {
			t.Errorf("default_domain has %d row(s), want 1: the default domain was not the unbound one", n)
		}
	})

	t.Run("owner unbinds own default domain", func(t *testing.T) {
		d, def := seed(t)
		ctx := context.Background()

		deleted, err := d.DeleteDomainOwned(ctx, def, appA, userA)
		if err != nil {
			t.Fatalf("DeleteDomainOwned: %v", err)
		}
		if !deleted {
			t.Fatal("deleted = false, want true")
		}
		// The composite FK cascades, so the default_domain row goes with it.
		if n := countRows(t, d, "default_domain"); n != 0 {
			t.Errorf("default_domain has %d row(s), want 0 after unbinding the default domain", n)
		}
		if n := countRows(t, d, "domain_user"); n != 2 {
			t.Errorf("domain_user has %d row(s), want 2", n)
		}
	})

	t.Run("failing delete leaves everything as it was", func(t *testing.T) {
		d, _ := seed(t)
		before := testutil.SnapshotAllTables(t, d.db)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		deleted, err := d.DeleteDomainOwned(ctx, domain, appA, userA)
		if err == nil {
			t.Fatal("DeleteDomainOwned with a canceled context returned no error (requirement 7.8)")
		}
		if deleted {
			t.Error("deleted = true although the delete failed")
		}
		if msg := unbindCheckUnchanged(t, d, before, "a failed delete"); msg != "" {
			t.Error(msg)
		}
	})
}
