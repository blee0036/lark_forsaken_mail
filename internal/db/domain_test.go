package db

import (
	"context"
	"errors"
	"math/rand"
	"sort"
	"testing"
)

// sameStrings reports whether a and b hold the same elements in the same order,
// treating a nil slice and an empty slice as equal (a distinction reflect.DeepEqual
// would flag but which is irrelevant for query results).
func sameStrings(a, b []string) bool {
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

func TestInsertDomainIdempotentSameUser(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const (
		larkID = "ou_user_a"
		domain = "alpha.example.com"
	)
	if err := d.InsertDomain(ctx, domain, appA, larkID); err != nil {
		t.Fatalf("first InsertDomain: %v", err)
	}
	// Re-inserting the identical (domain, appID, larkID) is an idempotent success.
	if err := d.InsertDomain(ctx, domain, appA, larkID); err != nil {
		t.Fatalf("second InsertDomain (same user): %v", err)
	}
	if got := countRows(t, d, "domain_user"); got != 1 {
		t.Errorf("domain_user count = %d, want 1 (idempotent insert created a duplicate)", got)
	}
}

func TestInsertDomainConflictDifferentUser(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const domain = "beta.example.com"
	if err := d.InsertDomain(ctx, domain, appA, "ou_owner"); err != nil {
		t.Fatalf("InsertDomain owner: %v", err)
	}
	err := d.InsertDomain(ctx, domain, appA, "ou_intruder")
	if !errors.Is(err, ErrDomainBoundToOther) {
		t.Fatalf("InsertDomain by other user: got err %v, want ErrDomainBoundToOther", err)
	}
	// The original binding must be untouched.
	ownerApp, owner, found, err := d.SelectByDomain(ctx, domain)
	if err != nil || !found {
		t.Fatalf("SelectByDomain: found=%v err=%v", found, err)
	}
	if ownerApp != appA || owner != "ou_owner" {
		t.Errorf("owner = (%q,%q), want (%q,ou_owner)", ownerApp, owner, appA)
	}
	if got := countRows(t, d, "domain_user"); got != 1 {
		t.Errorf("domain_user count = %d, want 1", got)
	}
}

// TestInsertDomainConflictSameOpenIDDifferentApp is the cross-App half of the
// conflict rule: domain is the PRIMARY KEY of domain_user, so a domain belongs to
// exactly one (App_ID, open_id) pair. The same open_id reaching in through a
// different App is a *different* user and must be rejected just like a stranger
// (requirements 4.16, 3.3).
func TestInsertDomainConflictSameOpenIDDifferentApp(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const (
		domain = "shared.example.com"
		larkID = "ou_same_open_id"
	)
	if err := d.InsertDomain(ctx, domain, appA, larkID); err != nil {
		t.Fatalf("InsertDomain under appA: %v", err)
	}
	err := d.InsertDomain(ctx, domain, appB, larkID)
	if !errors.Is(err, ErrDomainBoundToOther) {
		t.Fatalf("InsertDomain of the same domain+open_id under appB: got err %v, want ErrDomainBoundToOther", err)
	}
	ownerApp, owner, found, err := d.SelectByDomain(ctx, domain)
	if err != nil || !found {
		t.Fatalf("SelectByDomain: found=%v err=%v", found, err)
	}
	if ownerApp != appA || owner != larkID {
		t.Errorf("owner = (%q,%q), want (%q,%q)", ownerApp, owner, appA, larkID)
	}
	if got := countRows(t, d, "domain_user"); got != 1 {
		t.Errorf("domain_user count = %d, want 1", got)
	}
}

func TestSelectByDomainNotFound(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	ownerApp, owner, found, err := d.SelectByDomain(ctx, "missing.example.com")
	if err != nil {
		t.Fatalf("SelectByDomain: %v", err)
	}
	if found || ownerApp != "" || owner != "" {
		t.Errorf("found=%v owner=(%q,%q), want found=false owner=(\"\",\"\")", found, ownerApp, owner)
	}
}

func TestDeleteDomainOwnedOwnershipScoped(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const (
		domain = "gamma.example.com"
		owner  = "ou_owner"
		other  = "ou_other"
	)
	if err := d.InsertDomain(ctx, domain, appA, owner); err != nil {
		t.Fatalf("InsertDomain: %v", err)
	}

	// A different user cannot delete the owner's domain.
	deleted, err := d.DeleteDomainOwned(ctx, domain, appA, other)
	if err != nil {
		t.Fatalf("DeleteDomainOwned by other: %v", err)
	}
	if deleted {
		t.Errorf("DeleteDomainOwned by other returned deleted=true; must not delete another user's binding")
	}
	if got := countRows(t, d, "domain_user"); got != 1 {
		t.Errorf("domain_user count after non-owner delete = %d, want 1", got)
	}

	// Neither can the SAME open_id coming in through a different App: app_id is
	// part of the WHERE clause, so the row simply does not match
	// (requirements 4.8, 4.10, 17.3).
	deleted, err = d.DeleteDomainOwned(ctx, domain, appB, owner)
	if err != nil {
		t.Fatalf("DeleteDomainOwned by the same open_id under appB: %v", err)
	}
	if deleted {
		t.Errorf("DeleteDomainOwned under appB returned deleted=true; must not delete another App's binding")
	}
	if got := countRows(t, d, "domain_user"); got != 1 {
		t.Errorf("domain_user count after cross-App delete = %d, want 1", got)
	}

	// The owner can delete it.
	deleted, err = d.DeleteDomainOwned(ctx, domain, appA, owner)
	if err != nil {
		t.Fatalf("DeleteDomainOwned by owner: %v", err)
	}
	if !deleted {
		t.Errorf("DeleteDomainOwned by owner returned deleted=false; want true")
	}
	if got := countRows(t, d, "domain_user"); got != 0 {
		t.Errorf("domain_user count after owner delete = %d, want 0", got)
	}

	// Deleting a non-existent binding reports deleted=false, not an error.
	deleted, err = d.DeleteDomainOwned(ctx, domain, appA, owner)
	if err != nil {
		t.Fatalf("DeleteDomainOwned (already gone): %v", err)
	}
	if deleted {
		t.Errorf("DeleteDomainOwned of missing row returned deleted=true; want false")
	}
}

func TestDeleteDomainOwnedCascadesDefaultDomain(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const (
		domain = "rand42.example.com"
		owner  = "ou_default_user"
	)
	if err := d.InsertDomain(ctx, domain, appA, owner); err != nil {
		t.Fatalf("InsertDomain: %v", err)
	}
	// Seed default_domain directly with the SAME (domain, app_id, lark_id) triple
	// the composite FK requires.
	insertDefaultDomain(t, d, domain, appA, owner)
	if got := countRows(t, d, "default_domain"); got != 1 {
		t.Fatalf("default_domain count before delete = %d, want 1", got)
	}

	// Ownership-scoped delete of the domain must cascade to default_domain via
	// the FK ON DELETE CASCADE (requirements 3.4, 4.3).
	deleted, err := d.DeleteDomainOwned(ctx, domain, appA, owner)
	if err != nil {
		t.Fatalf("DeleteDomainOwned: %v", err)
	}
	if !deleted {
		t.Fatalf("DeleteDomainOwned returned deleted=false; want true")
	}
	if got := countRows(t, d, "default_domain"); got != 0 {
		t.Errorf("default_domain count after cascade = %d, want 0 (FK ON DELETE CASCADE did not fire)", got)
	}
}

func TestSelectUserDomainsStableOrder(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const owner = "ou_multi"
	// Insert in a deliberately unsorted order.
	for _, dom := range []string{"delta.example.com", "alpha.example.com", "charlie.example.com", "bravo.example.com"} {
		if err := d.InsertDomain(ctx, dom, appA, owner); err != nil {
			t.Fatalf("InsertDomain %s: %v", dom, err)
		}
	}
	// A domain owned by someone else must not leak into the result.
	if err := d.InsertDomain(ctx, "zeta.example.com", appA, "ou_stranger"); err != nil {
		t.Fatalf("InsertDomain stranger: %v", err)
	}
	// Neither must a domain of the SAME open_id under a different App.
	if err := d.InsertDomain(ctx, "otherapp.example.com", appB, owner); err != nil {
		t.Fatalf("InsertDomain under appB: %v", err)
	}

	got, err := d.SelectUserDomains(ctx, appA, owner)
	if err != nil {
		t.Fatalf("SelectUserDomains: %v", err)
	}
	want := []string{"alpha.example.com", "bravo.example.com", "charlie.example.com", "delta.example.com"}
	if !sameStrings(got, want) {
		t.Errorf("SelectUserDomains(appA) = %v, want %v", got, want)
	}

	// The other App sees only its own binding for the very same open_id.
	gotB, err := d.SelectUserDomains(ctx, appB, owner)
	if err != nil {
		t.Fatalf("SelectUserDomains(appB): %v", err)
	}
	if !sameStrings(gotB, []string{"otherapp.example.com"}) {
		t.Errorf("SelectUserDomains(appB) = %v, want [otherapp.example.com]", gotB)
	}

	// A user with no domains yields an empty list, not an error.
	empty, err := d.SelectUserDomains(ctx, appA, "ou_nobody")
	if err != nil {
		t.Fatalf("SelectUserDomains(nobody): %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("SelectUserDomains(nobody) = %v, want empty", empty)
	}
}

// TestCountAllDomains covers both counters: CountAllDomains spans every App_ID
// (whole-database stats), while CountDomainsByApp reports only the bindings one
// App owns — the number the startup Orphan_App_ID warning shows
// (requirement 5.10).
func TestCountAllDomains(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	if got, err := d.CountAllDomains(ctx); err != nil || got != 0 {
		t.Fatalf("CountAllDomains empty = %d, err %v; want 0, nil", got, err)
	}
	seed := []struct{ domain, appID, larkID string }{
		{"a.example.com", appA, "ou_1"},
		{"b.example.com", appA, "ou_1"},
		{"c.example.com", appA, "ou_2"},
		{"d.example.com", appB, "ou_1"},
	}
	for _, s := range seed {
		if err := d.InsertDomain(ctx, s.domain, s.appID, s.larkID); err != nil {
			t.Fatalf("InsertDomain %s: %v", s.domain, err)
		}
	}
	if got, err := d.CountAllDomains(ctx); err != nil || got != 4 {
		t.Errorf("CountAllDomains = %d, err %v; want 4, nil", got, err)
	}
	if got, err := d.CountDomainsByApp(ctx, appA); err != nil || got != 3 {
		t.Errorf("CountDomainsByApp(appA) = %d, err %v; want 3, nil", got, err)
	}
	if got, err := d.CountDomainsByApp(ctx, appB); err != nil || got != 1 {
		t.Errorf("CountDomainsByApp(appB) = %d, err %v; want 1, nil", got, err)
	}
	// An App_ID that owns nothing counts 0 rather than erroring.
	if got, err := d.CountDomainsByApp(ctx, "app-unused"); err != nil || got != 0 {
		t.Errorf("CountDomainsByApp(unused) = %d, err %v; want 0, nil", got, err)
	}
}

func TestSelectAllUniqueLarkIDsDistinctAndOrdered(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// Under appA: ou_b owns two domains; ou_a and ou_c one each. Expect distinct
	// + sorted. appB's recipients must never enter appA's set — the broadcast
	// recipient set is always scoped to one App (requirement 10.3).
	seed := []struct{ domain, appID, larkID string }{
		{"d1.example.com", appA, "ou_b"},
		{"d2.example.com", appA, "ou_a"},
		{"d3.example.com", appA, "ou_b"},
		{"d4.example.com", appA, "ou_c"},
		{"d5.example.com", appB, "ou_z"},
		{"d6.example.com", appB, "ou_a"}, // same open_id as an appA user
	}
	for _, s := range seed {
		if err := d.InsertDomain(ctx, s.domain, s.appID, s.larkID); err != nil {
			t.Fatalf("InsertDomain %s: %v", s.domain, err)
		}
	}
	got, err := d.SelectAllUniqueLarkIDs(ctx, appA)
	if err != nil {
		t.Fatalf("SelectAllUniqueLarkIDs(appA): %v", err)
	}
	want := []string{"ou_a", "ou_b", "ou_c"}
	if !sameStrings(got, want) {
		t.Errorf("SelectAllUniqueLarkIDs(appA) = %v, want %v (distinct + sorted)", got, want)
	}

	gotB, err := d.SelectAllUniqueLarkIDs(ctx, appB)
	if err != nil {
		t.Fatalf("SelectAllUniqueLarkIDs(appB): %v", err)
	}
	if !sameStrings(gotB, []string{"ou_a", "ou_z"}) {
		t.Errorf("SelectAllUniqueLarkIDs(appB) = %v, want [ou_a ou_z]", gotB)
	}

	// An App with no bindings has no recipients, and that is not an error.
	gotEmpty, err := d.SelectAllUniqueLarkIDs(ctx, "app-unused")
	if err != nil {
		t.Fatalf("SelectAllUniqueLarkIDs(unused): %v", err)
	}
	if len(gotEmpty) != 0 {
		t.Errorf("SelectAllUniqueLarkIDs(unused) = %v, want empty", gotEmpty)
	}
}

// TestDomainCRUDProperty is a randomized property check: after applying an
// arbitrary sequence of InsertDomain calls (each domain permanently owned by the
// full User_Key of its first inserter), the DB matches an in-memory model — the
// row count equals the number of distinct bound domains, an insert by any other
// User_Key (a different open_id OR the same open_id under a different App) is
// rejected with ErrDomainBoundToOther, SelectUserDomains is sorted and scoped to
// one User_Key, and SelectAllUniqueLarkIDs is the sorted distinct owner set of
// the queried App only.
func TestDomainCRUDProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	apps := []string{appA, appB}
	// The open_id candidates are deliberately shared between the two Apps, so a
	// large share of the generated pairs collide on open_id while differing on
	// App_ID — exactly the case the App-scoped signatures exist for.
	owners := []string{"ou_a", "ou_b", "ou_c", "ou_d"}
	doms := []string{"da.example.com", "db.example.com", "dc.example.com", "dd.example.com", "de.example.com", "df.example.com"}

	// userKey is the ownership identity: an open_id alone is not one.
	type userKey struct{ appID, larkID string }

	for iter := 0; iter < 100; iter++ {
		d := newTestDB(t)
		ctx := context.Background()

		domainOwner := map[string]userKey{}          // domain -> first owning User_Key
		perUser := map[userKey]map[string]struct{}{} // User_Key -> set of domains

		for i := 0; i < rng.Intn(20); i++ {
			dom := doms[rng.Intn(len(doms))]
			owner := userKey{apps[rng.Intn(len(apps))], owners[rng.Intn(len(owners))]}

			err := d.InsertDomain(ctx, dom, owner.appID, owner.larkID)
			if existing, ok := domainOwner[dom]; ok {
				if existing == owner {
					if err != nil {
						t.Fatalf("iter %d: idempotent re-insert of %s by %v: %v", iter, dom, owner, err)
					}
				} else if !errors.Is(err, ErrDomainBoundToOther) {
					t.Fatalf("iter %d: insert of %s by %v (owned by %v): got %v, want ErrDomainBoundToOther",
						iter, dom, owner, existing, err)
				}
			} else {
				if err != nil {
					t.Fatalf("iter %d: fresh insert of %s: %v", iter, dom, err)
				}
				domainOwner[dom] = owner
				if perUser[owner] == nil {
					perUser[owner] = map[string]struct{}{}
				}
				perUser[owner][dom] = struct{}{}
			}
		}

		if got := countRows(t, d, "domain_user"); got != len(domainOwner) {
			t.Fatalf("iter %d: domain_user count = %d, want %d", iter, got, len(domainOwner))
		}

		// Every domain resolves back to the complete User_Key that owns it.
		for dom, owner := range domainOwner {
			gotApp, gotLark, found, err := d.SelectByDomain(ctx, dom)
			if err != nil || !found {
				t.Fatalf("iter %d: SelectByDomain(%s): found=%v err=%v", iter, dom, found, err)
			}
			if gotApp != owner.appID || gotLark != owner.larkID {
				t.Fatalf("iter %d: SelectByDomain(%s) = (%q,%q), want (%q,%q)",
					iter, dom, gotApp, gotLark, owner.appID, owner.larkID)
			}
		}

		// Listings are per User_Key: every (App_ID, open_id) pair, including the
		// ones with no rows at all, must see exactly its own domains.
		for _, appID := range apps {
			for _, larkID := range owners {
				key := userKey{appID, larkID}
				want := setToSortedSlice(perUser[key])
				got, err := d.SelectUserDomains(ctx, appID, larkID)
				if err != nil {
					t.Fatalf("iter %d: SelectUserDomains(%v): %v", iter, key, err)
				}
				if !sameStrings(got, want) {
					t.Fatalf("iter %d: SelectUserDomains(%v) = %v, want %v", iter, key, got, want)
				}
			}
		}

		// The recipient set of each App is the distinct owner set of that App.
		for _, appID := range apps {
			wantOwners := make([]string, 0, len(perUser))
			for key := range perUser {
				if key.appID == appID {
					wantOwners = append(wantOwners, key.larkID)
				}
			}
			sort.Strings(wantOwners)
			gotOwners, err := d.SelectAllUniqueLarkIDs(ctx, appID)
			if err != nil {
				t.Fatalf("iter %d: SelectAllUniqueLarkIDs(%s): %v", iter, appID, err)
			}
			if !sameStrings(gotOwners, wantOwners) {
				t.Fatalf("iter %d: SelectAllUniqueLarkIDs(%s) = %v, want %v", iter, appID, gotOwners, wantOwners)
			}
		}
		_ = d.Close()
	}
}

// setToSortedSlice returns the members of set as a sorted slice.
func setToSortedSlice(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func TestSelectAllDomainUser(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// Empty DB yields an empty result and no error.
	got, err := d.SelectAllDomainUser(ctx)
	if err != nil {
		t.Fatalf("SelectAllDomainUser (empty): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("SelectAllDomainUser (empty) = %v, want empty", got)
	}

	// Seed bindings out of order and across both Apps; expect them all back,
	// ordered by domain. The routing map is loaded whole, so no App is filtered
	// out here (requirement 4.9).
	seed := []struct{ domain, appID, larkID string }{
		{"delta.example.com", appA, "ou_b"},
		{"alpha.example.com", appB, "ou_a"},
		{"charlie.example.com", appA, "ou_b"},
		{"bravo.example.com", appB, "ou_c"},
	}
	for _, s := range seed {
		if err := d.InsertDomain(ctx, s.domain, s.appID, s.larkID); err != nil {
			t.Fatalf("InsertDomain %s: %v", s.domain, err)
		}
	}

	got, err = d.SelectAllDomainUser(ctx)
	if err != nil {
		t.Fatalf("SelectAllDomainUser: %v", err)
	}
	want := []DomainUser{
		{Domain: "alpha.example.com", AppID: appB, LarkID: "ou_a"},
		{Domain: "bravo.example.com", AppID: appB, LarkID: "ou_c"},
		{Domain: "charlie.example.com", AppID: appA, LarkID: "ou_b"},
		{Domain: "delta.example.com", AppID: appA, LarkID: "ou_b"},
	}
	if len(got) != len(want) {
		t.Fatalf("SelectAllDomainUser returned %d rows, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
