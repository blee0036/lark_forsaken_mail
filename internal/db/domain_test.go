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
	if err := d.InsertDomain(ctx, domain, larkID); err != nil {
		t.Fatalf("first InsertDomain: %v", err)
	}
	// Re-inserting the identical (domain, larkID) is an idempotent success.
	if err := d.InsertDomain(ctx, domain, larkID); err != nil {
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
	if err := d.InsertDomain(ctx, domain, "ou_owner"); err != nil {
		t.Fatalf("InsertDomain owner: %v", err)
	}
	err := d.InsertDomain(ctx, domain, "ou_intruder")
	if !errors.Is(err, ErrDomainBoundToOther) {
		t.Fatalf("InsertDomain by other user: got err %v, want ErrDomainBoundToOther", err)
	}
	// The original binding must be untouched.
	owner, found, err := d.SelectByDomain(ctx, domain)
	if err != nil || !found {
		t.Fatalf("SelectByDomain: found=%v err=%v", found, err)
	}
	if owner != "ou_owner" {
		t.Errorf("owner = %q, want ou_owner", owner)
	}
	if got := countRows(t, d, "domain_user"); got != 1 {
		t.Errorf("domain_user count = %d, want 1", got)
	}
}

func TestSelectByDomainNotFound(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	owner, found, err := d.SelectByDomain(ctx, "missing.example.com")
	if err != nil {
		t.Fatalf("SelectByDomain: %v", err)
	}
	if found || owner != "" {
		t.Errorf("found=%v owner=%q, want found=false owner=\"\"", found, owner)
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
	if err := d.InsertDomain(ctx, domain, owner); err != nil {
		t.Fatalf("InsertDomain: %v", err)
	}

	// A different user cannot delete the owner's domain.
	deleted, err := d.DeleteDomainOwned(ctx, domain, other)
	if err != nil {
		t.Fatalf("DeleteDomainOwned by other: %v", err)
	}
	if deleted {
		t.Errorf("DeleteDomainOwned by other returned deleted=true; must not delete another user's binding")
	}
	if got := countRows(t, d, "domain_user"); got != 1 {
		t.Errorf("domain_user count after non-owner delete = %d, want 1", got)
	}

	// The owner can delete it.
	deleted, err = d.DeleteDomainOwned(ctx, domain, owner)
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
	deleted, err = d.DeleteDomainOwned(ctx, domain, owner)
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
	if err := d.InsertDomain(ctx, domain, owner); err != nil {
		t.Fatalf("InsertDomain: %v", err)
	}
	// Seed default_domain directly (BindDefaultDomainTx is task 5.3).
	if _, err := d.db.ExecContext(ctx,
		`INSERT INTO default_domain (lark_id, domain) VALUES (?, ?)`, owner, domain); err != nil {
		t.Fatalf("seed default_domain: %v", err)
	}
	if got := countRows(t, d, "default_domain"); got != 1 {
		t.Fatalf("default_domain count before delete = %d, want 1", got)
	}

	// Ownership-scoped delete of the domain must cascade to default_domain via
	// the FK ON DELETE CASCADE (requirement 3.4).
	deleted, err := d.DeleteDomainOwned(ctx, domain, owner)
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
		if err := d.InsertDomain(ctx, dom, owner); err != nil {
			t.Fatalf("InsertDomain %s: %v", dom, err)
		}
	}
	// A domain owned by someone else must not leak into the result.
	if err := d.InsertDomain(ctx, "zeta.example.com", "ou_stranger"); err != nil {
		t.Fatalf("InsertDomain stranger: %v", err)
	}

	got, err := d.SelectUserDomains(ctx, owner)
	if err != nil {
		t.Fatalf("SelectUserDomains: %v", err)
	}
	want := []string{"alpha.example.com", "bravo.example.com", "charlie.example.com", "delta.example.com"}
	if !sameStrings(got, want) {
		t.Errorf("SelectUserDomains = %v, want %v", got, want)
	}

	// A user with no domains yields an empty list, not an error.
	empty, err := d.SelectUserDomains(ctx, "ou_nobody")
	if err != nil {
		t.Fatalf("SelectUserDomains(nobody): %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("SelectUserDomains(nobody) = %v, want empty", empty)
	}
}

func TestCountAllDomains(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	if got, err := d.CountAllDomains(ctx); err != nil || got != 0 {
		t.Fatalf("CountAllDomains empty = %d, err %v; want 0, nil", got, err)
	}
	seed := map[string]string{
		"a.example.com": "ou_1",
		"b.example.com": "ou_1",
		"c.example.com": "ou_2",
	}
	for dom, uid := range seed {
		if err := d.InsertDomain(ctx, dom, uid); err != nil {
			t.Fatalf("InsertDomain %s: %v", dom, err)
		}
	}
	if got, err := d.CountAllDomains(ctx); err != nil || got != 3 {
		t.Errorf("CountAllDomains = %d, err %v; want 3, nil", got, err)
	}
}

func TestSelectAllUniqueLarkIDsDistinctAndOrdered(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// ou_b owns two domains; ou_a and ou_c one each. Expect distinct + sorted.
	seed := []struct{ domain, larkID string }{
		{"d1.example.com", "ou_b"},
		{"d2.example.com", "ou_a"},
		{"d3.example.com", "ou_b"},
		{"d4.example.com", "ou_c"},
	}
	for _, s := range seed {
		if err := d.InsertDomain(ctx, s.domain, s.larkID); err != nil {
			t.Fatalf("InsertDomain %s: %v", s.domain, err)
		}
	}
	got, err := d.SelectAllUniqueLarkIDs(ctx)
	if err != nil {
		t.Fatalf("SelectAllUniqueLarkIDs: %v", err)
	}
	want := []string{"ou_a", "ou_b", "ou_c"}
	if !sameStrings(got, want) {
		t.Errorf("SelectAllUniqueLarkIDs = %v, want %v (distinct + sorted)", got, want)
	}
}

// TestDomainCRUDProperty is a randomized property check: after applying an
// arbitrary sequence of InsertDomain calls (each domain permanently owned by its
// first inserter), the DB matches an in-memory model — the row count equals the
// number of distinct bound domains, cross-user inserts are rejected with
// ErrDomainBoundToOther, SelectUserDomains is sorted and scoped, and
// SelectAllUniqueLarkIDs is the sorted distinct owner set.
func TestDomainCRUDProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	owners := []string{"ou_a", "ou_b", "ou_c", "ou_d"}
	doms := []string{"da.example.com", "db.example.com", "dc.example.com", "dd.example.com", "de.example.com", "df.example.com"}

	for iter := 0; iter < 100; iter++ {
		d := newTestDB(t)
		ctx := context.Background()

		domainOwner := map[string]string{}          // domain -> first owner
		perUser := map[string]map[string]struct{}{} // owner -> set of domains

		for i := 0; i < rng.Intn(20); i++ {
			dom := doms[rng.Intn(len(doms))]
			owner := owners[rng.Intn(len(owners))]

			err := d.InsertDomain(ctx, dom, owner)
			if existing, ok := domainOwner[dom]; ok {
				if existing == owner {
					if err != nil {
						t.Fatalf("iter %d: idempotent re-insert of %s by %s: %v", iter, dom, owner, err)
					}
				} else if !errors.Is(err, ErrDomainBoundToOther) {
					t.Fatalf("iter %d: cross-user insert of %s: got %v, want ErrDomainBoundToOther", iter, dom, err)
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

		for owner, set := range perUser {
			want := setToSortedSlice(set)
			got, err := d.SelectUserDomains(ctx, owner)
			if err != nil {
				t.Fatalf("iter %d: SelectUserDomains(%s): %v", iter, owner, err)
			}
			if !sameStrings(got, want) {
				t.Fatalf("iter %d: SelectUserDomains(%s) = %v, want %v", iter, owner, got, want)
			}
		}

		wantOwners := make([]string, 0, len(perUser))
		for owner := range perUser {
			wantOwners = append(wantOwners, owner)
		}
		sort.Strings(wantOwners)
		gotOwners, err := d.SelectAllUniqueLarkIDs(ctx)
		if err != nil {
			t.Fatalf("iter %d: SelectAllUniqueLarkIDs: %v", iter, err)
		}
		if !sameStrings(gotOwners, wantOwners) {
			t.Fatalf("iter %d: SelectAllUniqueLarkIDs = %v, want %v", iter, gotOwners, wantOwners)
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

	// Seed bindings out of order; expect them back ordered by domain.
	seed := []struct{ domain, larkID string }{
		{"delta.example.com", "ou_b"},
		{"alpha.example.com", "ou_a"},
		{"charlie.example.com", "ou_b"},
		{"bravo.example.com", "ou_c"},
	}
	for _, s := range seed {
		if err := d.InsertDomain(ctx, s.domain, s.larkID); err != nil {
			t.Fatalf("InsertDomain %s: %v", s.domain, err)
		}
	}

	got, err = d.SelectAllDomainUser(ctx)
	if err != nil {
		t.Fatalf("SelectAllDomainUser: %v", err)
	}
	want := []DomainUser{
		{Domain: "alpha.example.com", LarkID: "ou_a"},
		{Domain: "bravo.example.com", LarkID: "ou_c"},
		{Domain: "charlie.example.com", LarkID: "ou_b"},
		{Domain: "delta.example.com", LarkID: "ou_b"},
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
