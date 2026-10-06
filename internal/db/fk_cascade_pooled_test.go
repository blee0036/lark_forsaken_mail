package db

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// This file adds the missing high-risk coverage for the per-connection
// foreign_keys pragma, now against the THREE-column composite foreign key
// default_domain (domain, app_id, lark_id) -> domain_user (domain, app_id,
// lark_id) ON DELETE CASCADE (requirements 11.2, 11.4, 3.4, 4.3, 4.15, 15.5).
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
// via the DSN _pragma: that the composite-key cascade still fires when the DELETE
// executes on a DIFFERENT physical connection than the one that wrote the rows,
// and on EVERY connection the pool hands out under concurrency. Those are the
// tests below. Each one keeps a second User_Key that shares its open_id with the
// deleted one but belongs to another App, so a cascade that matched on fewer than
// all three columns would be caught destroying a bystander row.

// TestFKCompositeKeyEnforcedAcrossConnections is the parent-key half of the
// composite foreign key: a default_domain row is only accepted when the full
// (domain, app_id, lark_id) triple exists in domain_user (requirement 6.14). Each
// rejected combination is attempted on a second, simultaneously-held pooled
// connection, so acceptance and rejection are both attributable to that
// connection's own foreign_keys enforcement — the property that holds only when
// the pragma travels in the DSN (requirement 11.2).
func TestFKCompositeKeyEnforcedAcrossConnections(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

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
		larkID = "ou_composite"
		domain = "composite.example.com"
	)
	// The single parent binding lives under appA only.
	if _, err := connA.ExecContext(ctx,
		`INSERT INTO domain_user (domain, app_id, lark_id) VALUES (?, ?, ?)`,
		domain, appA, larkID); err != nil {
		t.Fatalf("connA insert domain_user: %v", err)
	}

	// Each triple below differs from the parent in exactly one column, so every
	// one of the three columns is proven to take part in the foreign key.
	for _, bad := range []struct {
		name                  string
		domain, appID, larkID string
	}{
		{"wrong app_id", domain, appB, larkID},
		{"wrong lark_id", domain, appA, "ou_someone_else"},
		{"wrong domain", "nosuch.example.com", appA, larkID},
	} {
		if _, err := connB.ExecContext(ctx,
			`INSERT INTO default_domain (domain, app_id, lark_id) VALUES (?, ?, ?)`,
			bad.domain, bad.appID, bad.larkID); err == nil {
			t.Errorf("connB inserted a default_domain row with a %s: want the composite FK to reject it", bad.name)
		}
	}
	if got := countRows(t, d, "default_domain"); got != 0 {
		t.Fatalf("default_domain rows after the rejected inserts = %d, want 0", got)
	}

	// The exactly-matching triple is accepted on that same connection.
	if _, err := connB.ExecContext(ctx,
		`INSERT INTO default_domain (domain, app_id, lark_id) VALUES (?, ?, ?)`,
		domain, appA, larkID); err != nil {
		t.Fatalf("connB insert of the matching triple: %v", err)
	}
	if got := countRows(t, d, "default_domain"); got != 1 {
		t.Errorf("default_domain rows = %d, want 1", got)
	}
}

// TestFKCascadeAcrossDistinctConnections is the deterministic per-connection
// proof: it writes the domain_user + default_domain rows on one physical
// connection and performs the cascading DELETE on a second, simultaneously-held
// connection. Because both connections are held open at once, the pool cannot
// serve the DELETE from the same connection that wrote the rows. The cascade can
// only clear default_domain if foreign_keys is enforced on that second
// connection specifically — which holds only when the pragma is carried in the
// DSN and thus applied to every connection (requirement 11.2), not set a single
// time on one connection.
//
// The same open_id is also bound under the other App. That sibling row must
// survive: the cascade follows the full (domain, app_id, lark_id) triple, so it
// is a different parent row even though the open_id matches (requirement 4.3).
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

	const larkID = "ou_xconn"
	domainOf := map[string]string{
		appA: "xconn-a.example.com",
		appB: "xconn-b.example.com",
	}

	// Write both Apps' rows on connection A (autocommit -> committed immediately).
	for _, appID := range []string{appA, appB} {
		if _, err := connA.ExecContext(ctx,
			`INSERT INTO domain_user (domain, app_id, lark_id) VALUES (?, ?, ?)`,
			domainOf[appID], appID, larkID); err != nil {
			t.Fatalf("connA insert domain_user (%s): %v", appID, err)
		}
		if _, err := connA.ExecContext(ctx,
			`INSERT INTO default_domain (domain, app_id, lark_id) VALUES (?, ?, ?)`,
			domainOf[appID], appID, larkID); err != nil {
			t.Fatalf("connA insert default_domain (%s): %v", appID, err)
		}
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

	// Delete appA's owning domain_user row on connection B, scoped by the full
	// User_Key. The cascade runs under connB's foreign_keys setting.
	if _, err := connB.ExecContext(ctx,
		`DELETE FROM domain_user WHERE domain = ? AND app_id = ? AND lark_id = ?`,
		domainOf[appA], appA, larkID); err != nil {
		t.Fatalf("connB delete domain_user: %v", err)
	}

	// appA's default_domain row must be gone. Read it back on connection B.
	var n int
	if err := connB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM default_domain WHERE app_id = ? AND lark_id = ?`,
		appA, larkID).Scan(&n); err != nil {
		t.Fatalf("connB count appA default_domain: %v", err)
	}
	if n != 0 {
		t.Errorf("appA default_domain rows after cross-connection cascade = %d, want 0 "+
			"(ON DELETE CASCADE did not fire on the second connection — foreign_keys is not applied per-connection)", n)
	}

	// appB's row, sharing the open_id, must be untouched: the composite key made
	// it a different parent.
	if err := connB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM default_domain WHERE app_id = ? AND lark_id = ? AND domain = ?`,
		appB, larkID, domainOf[appB]).Scan(&n); err != nil {
		t.Fatalf("connB count appB default_domain: %v", err)
	}
	if n != 1 {
		t.Errorf("appB default_domain rows after appA's cascade = %d, want 1 "+
			"(the cascade matched on fewer than all three key columns)", n)
	}
}

// TestFKCascadeConcurrentPooledConnections stresses the same guarantee across
// many pooled connections at once (requirements 11.2, 11.4, 3.4, 4.3). It seeds
// one (domain_user, default_domain) pair per User_Key, with every open_id present
// under BOTH Apps, then unbinds the two Apps in two barrier-synchronized waves.
// New never caps the pool (SetMaxOpenConns is left at the unlimited default), so
// a barrier-synchronized fan-out forces the pool to materialize many distinct
// connections.
//
// Wave 1 unbinds appA only. Every appA cascade must fire and every appB row must
// remain: that is the composite key doing its job on each of those connections.
// Wave 2 unbinds appB and the tables must end empty. A leftover default_domain
// row after either wave means at least one pooled connection had FK enforcement
// off; a missing appB row after wave 1 means a cascade matched on too few
// columns.
//
// The test is race-clean: each goroutine operates on its own User_Key/domain and
// writes only to its own result slot, and *sql.DB is safe for concurrent use.
func TestFKCascadeConcurrentPooledConnections(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const users = 20 // per App; 40 (domain_user, default_domain) pairs in total
	larkOf := func(i int) string { return fmt.Sprintf("ou_cc_%d", i) }
	domainOf := func(appID string, i int) string { return fmt.Sprintf("cc-%s-%d.example.com", appID, i) }
	apps := []string{appA, appB}

	// Seed: one domain per User_Key, each also that User_Key's default domain.
	// The same open_id appears under both Apps.
	for _, appID := range apps {
		for i := 0; i < users; i++ {
			if err := d.InsertDomain(ctx, domainOf(appID, i), appID, larkOf(i)); err != nil {
				t.Fatalf("seed InsertDomain %s: %v", domainOf(appID, i), err)
			}
			insertDefaultDomain(t, d, domainOf(appID, i), appID, larkOf(i))
		}
	}
	if got := countRows(t, d, "default_domain"); got != users*len(apps) {
		t.Fatalf("seeded default_domain = %d, want %d", got, users*len(apps))
	}

	// unbindWave fires every DeleteDomainOwned of one App together, for maximum
	// connection fan-out, and asserts each reported a deletion.
	unbindWave := func(appID string) {
		t.Helper()
		start := make(chan struct{})
		var wg sync.WaitGroup
		deleted := make([]bool, users)
		errs := make([]error, users)
		wg.Add(users)
		for i := 0; i < users; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				deleted[idx], errs[idx] = d.DeleteDomainOwned(ctx, domainOf(appID, idx), appID, larkOf(idx))
			}(i)
		}
		close(start)
		wg.Wait()

		for i := 0; i < users; i++ {
			if errs[i] != nil {
				t.Fatalf("%s goroutine %d: DeleteDomainOwned(%s): %v", appID, i, domainOf(appID, i), errs[i])
			}
			if !deleted[i] {
				t.Errorf("%s goroutine %d: DeleteDomainOwned(%s) deleted=false, want true", appID, i, domainOf(appID, i))
			}
		}
	}

	// Wave 1: appA. Its cascades must all fire; appB must be fully intact.
	unbindWave(appA)
	for i := 0; i < users; i++ {
		if got := countDefaultDomainForUser(t, d, appA, larkOf(i)); got != 0 {
			t.Errorf("appA default_domain rows for %s after wave 1 = %d, want 0 "+
				"(FK cascade did not fire on every pooled connection)", larkOf(i), got)
		}
		if dom, ok := defaultDomainOf(t, d, appB, larkOf(i)); !ok || dom != domainOf(appB, i) {
			t.Errorf("appB default for %s after appA's wave = (%q,%v), want (%q,true) "+
				"(a cascade matched on fewer than all three key columns)", larkOf(i), dom, ok, domainOf(appB, i))
		}
	}
	if got := countRows(t, d, "default_domain"); got != users {
		t.Errorf("default_domain rows after wave 1 = %d, want %d", got, users)
	}

	// Wave 2: appB. Both tables must end empty.
	unbindWave(appB)
	if got := countRows(t, d, "default_domain"); got != 0 {
		t.Errorf("default_domain rows after concurrent cascade deletes = %d, want 0 "+
			"(FK cascade did not fire on every pooled connection)", got)
	}
	if got := countRows(t, d, "domain_user"); got != 0 {
		t.Errorf("domain_user rows after concurrent deletes = %d, want 0", got)
	}
}
