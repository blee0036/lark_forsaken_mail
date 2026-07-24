package db

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// This file adds the missing high-risk coverage for the per-connection
// foreign_keys pragma (requirements 11.2, 11.4, 3.4, 15.5).
//
// The existing suite already proves two adjacent facts:
//   - TestForeignKeysEnabledOnPooledConnections: PRAGMA foreign_keys reads 1 on
//     several simultaneously-held connections (the pragma *value* is per-conn).
//   - TestForeignKeyCascadeDeletesDefaultDomain / TestDeleteDomainOwnedCascades-
//     DefaultDomain: the ON DELETE CASCADE fires — but via sequential d.db calls
//     that the pool satisfies from a single reused connection.
//
// What neither proves is the *behavior* that would regress if foreign_keys were
// set only once (e.g. a one-time `db.Exec("PRAGMA foreign_keys=ON")`) instead of
// via the DSN _pragma: that the cascade still fires when the DELETE executes on a
// DIFFERENT physical connection than the one that wrote the rows, and on EVERY
// connection the pool hands out under concurrency. Those are the tests below.

// TestFKCascadeAcrossDistinctConnections is the deterministic per-connection
// proof: it writes the domain_user + default_domain rows on one physical
// connection and performs the cascading DELETE on a second, simultaneously-held
// connection. Because both connections are held open at once, the pool cannot
// serve the DELETE from the same connection that wrote the rows. The cascade can
// only clear default_domain if foreign_keys is enforced on that second
// connection specifically — which holds only when the pragma is carried in the
// DSN and thus applied to every connection (requirement 11.2), not set a single
// time on one connection.
func TestFKCascadeAcrossDistinctConnections(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// Hold two distinct physical connections open at the same time. connB is
	// therefore guaranteed to be a different connection from connA.
	connA, err := d.db.Conn(ctx)
	if err != nil {
		t.Fatalf("grab conn A: %v", err)
	}
	defer connA.Close()
	connB, err := d.db.Conn(ctx)
	if err != nil {
		t.Fatalf("grab conn B: %v", err)
	}
	defer connB.Close()

	const (
		larkID = "ou_xconn"
		domain = "xconn.example.com"
	)

	// Write both rows on connection A (autocommit -> committed immediately).
	if _, err := connA.ExecContext(ctx,
		`INSERT INTO domain_user (domain, lark_id) VALUES (?, ?)`, domain, larkID); err != nil {
		t.Fatalf("connA insert domain_user: %v", err)
	}
	if _, err := connA.ExecContext(ctx,
		`INSERT INTO default_domain (lark_id, domain) VALUES (?, ?)`, larkID, domain); err != nil {
		t.Fatalf("connA insert default_domain: %v", err)
	}

	// Diagnostic: connection B must itself report foreign_keys ON. Asserting it
	// here makes a cascade failure below attributable to the pragma rather than
	// to the schema, and ties the value directly to the connection that runs the
	// DELETE.
	var fk int
	if err := connB.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("connB PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("connB foreign_keys = %d, want 1 (pragma not applied to this pooled connection)", fk)
	}

	// Delete the owning domain_user row on connection B. The cascade to
	// default_domain runs under connB's foreign_keys setting.
	if _, err := connB.ExecContext(ctx,
		`DELETE FROM domain_user WHERE domain = ?`, domain); err != nil {
		t.Fatalf("connB delete domain_user: %v", err)
	}

	// The default_domain row must be gone. Read it back on connection B.
	var n int
	if err := connB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM default_domain WHERE lark_id = ?`, larkID).Scan(&n); err != nil {
		t.Fatalf("connB count default_domain: %v", err)
	}
	if n != 0 {
		t.Errorf("default_domain rows after cross-connection cascade = %d, want 0 "+
			"(ON DELETE CASCADE did not fire on the second connection — foreign_keys is not applied per-connection)", n)
	}
}

// TestFKCascadeConcurrentPooledConnections stresses the same guarantee across
// many pooled connections at once (requirements 11.2, 11.4, 3.4). It seeds one
// (domain_user, default_domain) pair per user, then fires all the ownership-
// scoped unbinds simultaneously. New never caps the pool (SetMaxOpenConns is
// left at the unlimited default), so a barrier-synchronized fan-out forces the
// pool to materialize many distinct connections. Every cascade must fire, which
// holds only if foreign_keys is enabled on each of them; a single leftover
// default_domain row means at least one pooled connection had FK enforcement
// off.
//
// The test is race-clean: each goroutine operates on its own user/domain and
// writes only to its own result slot, and *sql.DB is safe for concurrent use.
func TestFKCascadeConcurrentPooledConnections(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const users = 40
	larkOf := func(i int) string { return fmt.Sprintf("ou_cc_%d", i) }
	domainOf := func(i int) string { return fmt.Sprintf("cc%d.example.com", i) }

	// Seed: one domain per user, each also that user's default domain.
	for i := 0; i < users; i++ {
		if err := d.InsertDomain(ctx, domainOf(i), larkOf(i)); err != nil {
			t.Fatalf("seed InsertDomain %s: %v", domainOf(i), err)
		}
		if _, err := d.db.ExecContext(ctx,
			`INSERT INTO default_domain (lark_id, domain) VALUES (?, ?)`, larkOf(i), domainOf(i)); err != nil {
			t.Fatalf("seed default_domain %s: %v", larkOf(i), err)
		}
	}
	if got := countRows(t, d, "default_domain"); got != users {
		t.Fatalf("seeded default_domain = %d, want %d", got, users)
	}

	// Fire every unbind together for maximum connection fan-out.
	start := make(chan struct{})
	var wg sync.WaitGroup
	deleted := make([]bool, users)
	errs := make([]error, users)
	wg.Add(users)
	for i := 0; i < users; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			deleted[idx], errs[idx] = d.DeleteDomainOwned(ctx, domainOf(idx), larkOf(idx))
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < users; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: DeleteDomainOwned(%s): %v", i, domainOf(i), errs[i])
		}
		if !deleted[i] {
			t.Errorf("goroutine %d: DeleteDomainOwned(%s) deleted=false, want true", i, domainOf(i))
		}
	}

	// Every default_domain row must have cascaded away with its domain_user.
	if got := countRows(t, d, "default_domain"); got != 0 {
		t.Errorf("default_domain rows after concurrent cascade deletes = %d, want 0 "+
			"(FK cascade did not fire on every pooled connection)", got)
	}
	if got := countRows(t, d, "domain_user"); got != 0 {
		t.Errorf("domain_user rows after concurrent deletes = %d, want 0", got)
	}
}
