package db

import (
	"context"
	"database/sql"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"lark-forsaken-mail/internal/config"
)

// Test App_IDs. Two distinct values of the config.ValidAppID shape (1..64 bytes
// of [a-z0-9_-]) so every test can also assert the cross-App isolation the
// App-scoped signatures exist for: the same open_id under appA and appB is two
// unrelated users, and neither can see or touch the other's rows
// (requirements 4.8, 4.10). appA sorts before appB in byte order, which is the
// ordering rule App_IDs use everywhere (requirement 4.14), so the two constants
// double as the expected order of any App-keyed result.
const (
	appA = "app-a"
	appB = "app-b"
)

// newTestConfig writes a minimal valid config.json whose data_dir points at a
// fresh temp directory and loads it, yielding a *config.Config whose DSN() uses
// the per-connection PRAGMAs under test (foreign_keys, busy_timeout).
func newTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	body := `{
	  "platform": "feishu",
	  "default_lang": "zh",
	  "data_dir": "` + dir + `",
	  "mail_domain": "example.com",
	  "app_id": "a",
	  "app_secret": "b"
	}`
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

// newTestDB opens a DB against a fresh temp data dir, brings the schema up to
// SchemaVersionTarget through the Migrator and registers cleanup.
//
// The explicit migration is not optional: New creates NO tables, because every
// piece of DDL belongs to the Migrator (decision D8) so that an empty database
// and a populated v1 database walk the exact same statement sequence
// (requirement 5.9). Every test in this package therefore gets its schema the
// same way production startup does.
func newTestDB(t *testing.T) *DB {
	t.Helper()
	d := newTestDBUnmigrated(t)
	migrateFresh(t, d)
	return d
}

// newTestDBUnmigrated is newTestDB's construction step on its own: a DB on a
// fresh temp data dir (its own t.TempDir(), its own database file) with cleanup
// registered, but WITHOUT the migration. It exists for fixtures that must hand
// the Migrator a legacy (v1) database: newTestDB's migrateFresh would already
// have built the target schema, and ApplyV1Fixture's CREATE TABLE IF NOT EXISTS
// would then silently keep the target tables and fail on their app_id column.
// Sharing this function keeps such fixtures on exactly newTestDB's construction
// path, so they can no more share a directory or a file than newTestDB's can
// (bugfix 3.34).
func newTestDBUnmigrated(t *testing.T) *DB {
	t.Helper()
	d, err := New(newTestConfig(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// migrateFresh runs the Migrator against a database New has just created and
// asserts the "empty database first start" shape of the report: version 0 ->
// SchemaVersionTarget, work applied, and every one of the seven tables reported
// as absent with zero rows on both sides (requirements 5.9, 5.12).
func migrateFresh(t *testing.T, d *DB) MigrationReport {
	t.Helper()

	report, err := NewMigrator(d).Migrate(context.Background())
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if report.FromVersion != 0 {
		t.Fatalf("report.FromVersion = %d, want 0 (a brand new database reads as version 0)", report.FromVersion)
	}
	if report.ToVersion != 2 || SchemaVersionTarget != 2 {
		t.Fatalf("report.ToVersion = %d (SchemaVersionTarget = %d), want 2", report.ToVersion, SchemaVersionTarget)
	}
	if !report.Applied {
		t.Fatalf("report.Applied = false, want true (the migration must run on a brand new database)")
	}
	if len(report.Tables) != len(migrationTables) {
		t.Fatalf("report covers %d table(s), want %d", len(report.Tables), len(migrationTables))
	}
	for i, tm := range report.Tables {
		if tm.Table != migrationTables[i] {
			t.Errorf("report.Tables[%d].Table = %q, want %q", i, tm.Table, migrationTables[i])
		}
		if tm.Existed {
			t.Errorf("report for %q says the table existed, want absent on a brand new database", tm.Table)
		}
		if tm.Before != 0 || tm.After != 0 || tm.Dropped != 0 {
			t.Errorf("report for %q: before=%d after=%d dropped=%d, want 0/0/0 (nothing to copy)",
				tm.Table, tm.Before, tm.After, tm.Dropped)
		}
	}
	return report
}

// TestMigrateCreatesAllTables is the fixture's own smoke test: after New plus
// Migrate, the seven tables of requirement 5.4 exist, they are empty, and the
// target index set is in place.
func TestMigrateCreatesAllTables(t *testing.T) {
	d := newTestDB(t)

	for _, name := range migrationTables {
		var got string
		err := d.db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name,
		).Scan(&got)
		if err != nil {
			t.Errorf("table %q not created: %v", name, err)
			continue
		}
		if n := countRows(t, d, name); n != 0 {
			t.Errorf("table %q has %d row(s) after a fresh migration, want 0", name, n)
		}
	}

	// The per-App per-user lookup index and the composite parent key index the
	// default_domain foreign key needs must both exist (requirement 4.15).
	for _, name := range []string{"domain_user_app_lark_idx", "domain_user_domain_app_lark_uk"} {
		var idx string
		if err := d.db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, name,
		).Scan(&idx); err != nil {
			t.Errorf("index %q not created: %v", name, err)
		}
	}
}

// TestNewIsIdempotent: New itself runs no DDL, so opening the same database file
// twice in a row must simply succeed both times.
func TestNewIsIdempotent(t *testing.T) {
	cfg := newTestConfig(t)

	d1, err := New(cfg)
	if err != nil {
		t.Fatalf("first New: %v", err)
	}
	if err := d1.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}

	// Re-opening the same database must not fail: journal_mode=WAL is already
	// set and there is no DDL left in New to trip over.
	d2, err := New(cfg)
	if err != nil {
		t.Fatalf("second New: %v", err)
	}
	if err := d2.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestForeignKeysEnabledOnPooledConnections proves the DSN pragma (not a
// one-time PRAGMA) enables foreign_keys on every physical connection the pool
// hands out (requirement 11.2). Holding several connections open simultaneously
// forces the pool to create distinct connections; each must report FK on.
func TestForeignKeysEnabledOnPooledConnections(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const n = 4
	held := make([]*sql.Conn, 0, n)
	for i := 0; i < n; i++ {
		c, err := d.db.Conn(ctx)
		if err != nil {
			t.Fatalf("grab conn %d: %v", i, err)
		}
		held = append(held, c)
	}
	for i, c := range held {
		var fk int
		if err := c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatalf("conn %d PRAGMA foreign_keys: %v", i, err)
		}
		if fk != 1 {
			t.Errorf("conn %d foreign_keys = %d, want 1", i, fk)
		}
	}
	for _, c := range held {
		_ = c.Close()
	}
}

// TestForeignKeyCascadeDeletesDefaultDomain verifies the ON DELETE CASCADE from
// default_domain -> domain_user actually fires, which only happens when
// foreign_keys is enforced on the connection running the DELETE (requirements
// 11.2, 3.4, 15.5).
func TestForeignKeyCascadeDeletesDefaultDomain(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// The SAME open_id under two Apps. domain is globally unique, so the two
	// Apps necessarily hold two different domains; each is its own App's default.
	const larkID = "ou_cascade_user"
	domainOf := map[string]string{
		appA: "rand123.example.com",
		appB: "rand456.example.com",
	}
	for _, appID := range []string{appA, appB} {
		insertDomainUser(t, d, domainOf[appID], appID, larkID)
		insertDefaultDomain(t, d, domainOf[appID], appID, larkID)
	}

	// Sanity: both default_domain rows exist.
	if got := countRows(t, d, "default_domain"); got != 2 {
		t.Fatalf("default_domain count before delete = %d, want 2", got)
	}

	// Deleting appA's owning domain_user row must cascade — and only to appA's
	// default_domain row: the FK is the three-column (domain, app_id, lark_id)
	// triple, so appB's default of the same open_id is a different parent row.
	if _, err := d.db.ExecContext(ctx,
		`DELETE FROM domain_user WHERE domain = ?`, domainOf[appA]); err != nil {
		t.Fatalf("delete domain_user: %v", err)
	}

	if got := countRows(t, d, "default_domain"); got != 1 {
		t.Errorf("default_domain count after cascade delete = %d, want 1 (FK cascade did not fire, or it took the other App's row too)", got)
	}
	if _, ok := defaultDomainOf(t, d, appA, larkID); ok {
		t.Error("appA's default_domain row survived the cascade")
	}
	if dom, ok := defaultDomainOf(t, d, appB, larkID); !ok || dom != domainOf[appB] {
		t.Errorf("appB default = (%q,%v), want (%q,true): another App's cascade must not touch it", dom, ok, domainOf[appB])
	}
}

func TestRecoverInterruptedBroadcasts(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// The sweep is deliberately NOT App-scoped: leftovers of EVERY App_ID are
	// recovered (requirement 10.8). "req-pending" is seeded under both Apps to
	// show a request_id is only unique per App.
	type job struct{ appID, reqID, status string }
	seed := []job{
		{appA, "req-pending", BroadcastStatusPending},
		{appA, "req-running", BroadcastStatusRunning},
		{appA, "req-done", BroadcastStatusDone},
		{appB, "req-pending", BroadcastStatusPending},
		{appB, "req-failed", BroadcastStatusFailed},
		{appB, "req-interrupted", BroadcastStatusInterrupted},
	}
	for _, s := range seed {
		insertJob(t, d, s.appID, s.reqID, s.status)
	}

	got, err := d.RecoverInterruptedBroadcasts(ctx)
	if err != nil {
		t.Fatalf("RecoverInterruptedBroadcasts: %v", err)
	}
	// The per-App tally counts exactly the rows this call rewrote, ordered by
	// App_ID ascending: appA had a pending and a running leftover, appB one
	// pending; the terminal jobs are not counted.
	wantTally := []BroadcastRecovery{{AppID: appA, Count: 2}, {AppID: appB, Count: 1}}
	if len(got) != len(wantTally) {
		t.Fatalf("recovery tally = %+v, want %+v", got, wantTally)
	}
	for i := range wantTally {
		if got[i] != wantTally[i] {
			t.Errorf("recovery tally[%d] = %+v, want %+v", i, got[i], wantTally[i])
		}
	}

	want := []job{
		{appA, "req-pending", BroadcastStatusInterrupted},     // pending -> interrupted
		{appA, "req-running", BroadcastStatusInterrupted},     // running -> interrupted
		{appA, "req-done", BroadcastStatusDone},               // unchanged
		{appB, "req-pending", BroadcastStatusInterrupted},     // pending -> interrupted
		{appB, "req-failed", BroadcastStatusFailed},           // unchanged
		{appB, "req-interrupted", BroadcastStatusInterrupted}, // unchanged
	}
	for _, w := range want {
		if got := jobStatus(t, d, w.appID, w.reqID); got != w.status {
			t.Errorf("status[%s/%s] = %q after recover, want %q", w.appID, w.reqID, got, w.status)
		}
	}
}

// TestRecoverInterruptedBroadcastsProperty is a randomized property check: for
// any mix of job statuses spread over two Apps, after recovery exactly the
// pending/running jobs are interrupted, every terminal job keeps its original
// status, and the returned tally is the per-App count of recovered jobs in
// ascending App_ID order (requirement 10.8).
func TestRecoverInterruptedBroadcastsProperty(t *testing.T) {
	statuses := []string{
		BroadcastStatusPending, BroadcastStatusRunning,
		BroadcastStatusDone, BroadcastStatusFailed, BroadcastStatusInterrupted,
	}
	apps := []string{appA, appB}
	rng := rand.New(rand.NewSource(1))

	// key is the real job identity: (App_ID, request_id), never request_id alone.
	type key struct{ appID, reqID string }

	for iter := 0; iter < 100; iter++ {
		d := newTestDB(t)
		ctx := context.Background()

		count := rng.Intn(12)
		original := make(map[key]string, count+2)
		seedJob := func(k key, status string) {
			original[k] = status
			insertJob(t, d, k.appID, k.reqID, status)
		}
		for i := 0; i < count; i++ {
			// reqID is unique per i, so (appID, reqID) is unique whichever App
			// is drawn.
			seedJob(key{apps[rng.Intn(len(apps))], "req-" + string(rune('a'+i))}, statuses[rng.Intn(len(statuses))])
		}
		// One request_id deliberately shared by both Apps: two independent jobs.
		for _, appID := range apps {
			seedJob(key{appID, "req-shared"}, statuses[rng.Intn(len(statuses))])
		}

		// The expected tally, derived from the same model the statuses come from.
		wantTally := make([]BroadcastRecovery, 0, len(apps))
		for _, appID := range apps { // apps is already in ascending App_ID order
			n := 0
			for k, status := range original {
				if k.appID == appID && (status == BroadcastStatusPending || status == BroadcastStatusRunning) {
					n++
				}
			}
			if n > 0 {
				wantTally = append(wantTally, BroadcastRecovery{AppID: appID, Count: n})
			}
		}

		gotTally, err := d.RecoverInterruptedBroadcasts(ctx)
		if err != nil {
			t.Fatalf("iter %d: recover: %v", iter, err)
		}
		if len(gotTally) != len(wantTally) {
			t.Fatalf("iter %d: tally = %+v, want %+v", iter, gotTally, wantTally)
		}
		for i := range wantTally {
			if gotTally[i] != wantTally[i] {
				t.Fatalf("iter %d: tally[%d] = %+v, want %+v", iter, i, gotTally[i], wantTally[i])
			}
		}

		for k, orig := range original {
			want := orig
			if orig == BroadcastStatusPending || orig == BroadcastStatusRunning {
				want = BroadcastStatusInterrupted
			}
			if got := jobStatus(t, d, k.appID, k.reqID); got != want {
				t.Fatalf("iter %d: status[%s/%s] orig=%q got=%q want=%q", iter, k.appID, k.reqID, orig, got, want)
			}
		}
		_ = d.Close()
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	d, err := New(newTestConfig(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestCheckpointNoError(t *testing.T) {
	d := newTestDB(t)
	insertJob(t, d, appA, "req-ckpt", BroadcastStatusDone)
	if err := d.Checkpoint(); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
}

// --- helpers ---

// Every raw-SQL seed helper below must supply app_id: the column is NOT NULL on
// all seven tables and carries a CHECK constraint that only accepts 1..64 bytes
// of [a-z0-9_-], so a missing or malformed value is rejected by the database
// rather than silently stored.

// insertJob seeds a broadcast_job row directly. The identity of a job is the
// (app_id, request_id) pair, so the same reqID may be seeded once per App.
func insertJob(t *testing.T, d *DB, appID, reqID, status string) {
	t.Helper()
	if _, err := d.db.Exec(
		`INSERT INTO broadcast_job (app_id, request_id, message, status) VALUES (?, ?, ?, ?)`,
		appID, reqID, "hello", status,
	); err != nil {
		t.Fatalf("insert broadcast_job %s/%s: %v", appID, reqID, err)
	}
}

// insertDomainUser seeds a domain_user binding directly.
func insertDomainUser(t *testing.T, d *DB, domain, appID, larkID string) {
	t.Helper()
	if _, err := d.db.Exec(
		`INSERT INTO domain_user (domain, app_id, lark_id) VALUES (?, ?, ?)`,
		domain, appID, larkID,
	); err != nil {
		t.Fatalf("insert domain_user %s/%s: %v", appID, domain, err)
	}
}

// insertDefaultDomain seeds a default_domain row directly. The triple must match
// an existing domain_user row exactly or the composite FOREIGN KEY
// (domain, app_id, lark_id) rejects the insert (requirement 6.14).
func insertDefaultDomain(t *testing.T, d *DB, domain, appID, larkID string) {
	t.Helper()
	if _, err := d.db.Exec(
		`INSERT INTO default_domain (domain, app_id, lark_id) VALUES (?, ?, ?)`,
		domain, appID, larkID,
	); err != nil {
		t.Fatalf("insert default_domain %s/%s -> %s: %v", appID, larkID, domain, err)
	}
}

func jobStatus(t *testing.T, d *DB, appID, reqID string) string {
	t.Helper()
	var status string
	if err := d.db.QueryRow(
		`SELECT status FROM broadcast_job WHERE app_id = ? AND request_id = ?`, appID, reqID,
	).Scan(&status); err != nil {
		t.Fatalf("query status %s/%s: %v", appID, reqID, err)
	}
	return status
}

func countRows(t *testing.T, d *DB, table string) int {
	t.Helper()
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}
