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

// newTestDB opens a DB against a fresh temp data dir and registers cleanup.
func newTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := New(newTestConfig(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestNewCreatesAllTables(t *testing.T) {
	d := newTestDB(t)

	tables := []string{
		"domain_user", "default_domain",
		"block_sender", "block_domain", "block_receiver",
		"user_settings", "broadcast_job",
	}
	for _, name := range tables {
		var got string
		err := d.db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name,
		).Scan(&got)
		if err != nil {
			t.Errorf("table %q not created: %v", name, err)
		}
	}

	// The per-user lookup index on domain_user must exist.
	var idx string
	if err := d.db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='index' AND name='domain_user_lark_id_idx'`,
	).Scan(&idx); err != nil {
		t.Errorf("domain_user_lark_id_idx not created: %v", err)
	}
}

func TestNewIsIdempotent(t *testing.T) {
	cfg := newTestConfig(t)

	d1, err := New(cfg)
	if err != nil {
		t.Fatalf("first New: %v", err)
	}
	if err := d1.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}

	// Re-opening the same database must not fail (CREATE ... IF NOT EXISTS).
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

	const (
		larkID = "ou_cascade_user"
		domain = "rand123.example.com"
	)
	if _, err := d.db.ExecContext(ctx,
		`INSERT INTO domain_user (domain, lark_id) VALUES (?, ?)`, domain, larkID); err != nil {
		t.Fatalf("insert domain_user: %v", err)
	}
	if _, err := d.db.ExecContext(ctx,
		`INSERT INTO default_domain (lark_id, domain) VALUES (?, ?)`, larkID, domain); err != nil {
		t.Fatalf("insert default_domain: %v", err)
	}

	// Sanity: the default_domain row exists.
	if got := countRows(t, d, "default_domain"); got != 1 {
		t.Fatalf("default_domain count before delete = %d, want 1", got)
	}

	// Deleting the owning domain_user row must cascade.
	if _, err := d.db.ExecContext(ctx,
		`DELETE FROM domain_user WHERE domain = ?`, domain); err != nil {
		t.Fatalf("delete domain_user: %v", err)
	}

	if got := countRows(t, d, "default_domain"); got != 0 {
		t.Errorf("default_domain count after cascade delete = %d, want 0 (FK cascade did not fire)", got)
	}
}

func TestRecoverInterruptedBroadcasts(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	seed := map[string]string{
		"req-pending":     BroadcastStatusPending,
		"req-running":     BroadcastStatusRunning,
		"req-done":        BroadcastStatusDone,
		"req-failed":      BroadcastStatusFailed,
		"req-interrupted": BroadcastStatusInterrupted,
	}
	for reqID, status := range seed {
		insertJob(t, d, reqID, status)
	}

	if err := d.RecoverInterruptedBroadcasts(ctx); err != nil {
		t.Fatalf("RecoverInterruptedBroadcasts: %v", err)
	}

	want := map[string]string{
		"req-pending":     BroadcastStatusInterrupted, // pending -> interrupted
		"req-running":     BroadcastStatusInterrupted, // running -> interrupted
		"req-done":        BroadcastStatusDone,        // unchanged
		"req-failed":      BroadcastStatusFailed,      // unchanged
		"req-interrupted": BroadcastStatusInterrupted, // unchanged
	}
	for reqID, wantStatus := range want {
		if got := jobStatus(t, d, reqID); got != wantStatus {
			t.Errorf("status[%s] = %q after recover, want %q", reqID, got, wantStatus)
		}
	}
}

// TestRecoverInterruptedBroadcastsProperty is a randomized property check: for
// any mix of job statuses, after recovery exactly the pending/running jobs are
// interrupted and every terminal job keeps its original status.
func TestRecoverInterruptedBroadcastsProperty(t *testing.T) {
	statuses := []string{
		BroadcastStatusPending, BroadcastStatusRunning,
		BroadcastStatusDone, BroadcastStatusFailed, BroadcastStatusInterrupted,
	}
	rng := rand.New(rand.NewSource(1))

	for iter := 0; iter < 100; iter++ {
		d := newTestDB(t)
		ctx := context.Background()

		count := rng.Intn(12)
		original := make(map[string]string, count)
		for i := 0; i < count; i++ {
			reqID := "req-" + string(rune('a'+i))
			status := statuses[rng.Intn(len(statuses))]
			original[reqID] = status
			insertJob(t, d, reqID, status)
		}

		if err := d.RecoverInterruptedBroadcasts(ctx); err != nil {
			t.Fatalf("iter %d: recover: %v", iter, err)
		}

		for reqID, orig := range original {
			want := orig
			if orig == BroadcastStatusPending || orig == BroadcastStatusRunning {
				want = BroadcastStatusInterrupted
			}
			if got := jobStatus(t, d, reqID); got != want {
				t.Fatalf("iter %d: status[%s] orig=%q got=%q want=%q", iter, reqID, orig, got, want)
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
	insertJob(t, d, "req-ckpt", BroadcastStatusDone)
	if err := d.Checkpoint(); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
}

// --- helpers ---

func insertJob(t *testing.T, d *DB, reqID, status string) {
	t.Helper()
	if _, err := d.db.Exec(
		`INSERT INTO broadcast_job (request_id, message, status) VALUES (?, ?, ?)`,
		reqID, "hello", status,
	); err != nil {
		t.Fatalf("insert broadcast_job %s: %v", reqID, err)
	}
}

func jobStatus(t *testing.T, d *DB, reqID string) string {
	t.Helper()
	var status string
	if err := d.db.QueryRow(
		`SELECT status FROM broadcast_job WHERE request_id = ?`, reqID,
	).Scan(&status); err != nil {
		t.Fatalf("query status %s: %v", reqID, err)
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
