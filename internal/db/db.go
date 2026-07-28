package db

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go, CGO-free SQLite driver (requirement 11.1)

	"lark-forsaken-mail/internal/config"
)

// Broadcast job status vocabulary. The broadcast_job.status column is
// constrained by application logic to this set, and the state machine
// pending -> running -> done | failed | interrupted governs the allowed
// transitions (requirement 13.11). The transition methods themselves live in a
// sibling file (task 5.5); only the constants and the startup recovery sweep
// (RecoverInterruptedBroadcasts) are defined here alongside the schema.
const (
	BroadcastStatusPending     = "pending"
	BroadcastStatusRunning     = "running"
	BroadcastStatusDone        = "done"
	BroadcastStatusFailed      = "failed"
	BroadcastStatusInterrupted = "interrupted"
)

// checkpointInterval is how often the background goroutine flushes the WAL into
// the main database file (requirement 11.7).
const checkpointInterval = time.Minute

// DB wraps a *sql.DB configured for SQLite with WAL journaling and
// per-connection PRAGMAs supplied via the DSN (requirement 11.2). The embedded
// *sql.DB is intentionally unexported: sibling files in this package (domain and
// block CRUD, BindDefaultDomainTx, language settings, broadcast job methods —
// tasks 5.2 through 5.5) access it directly, while callers outside the package
// go through exported methods.
type DB struct {
	db *sql.DB

	// checkpointEnabled is true when journal_mode resolved to WAL, so the
	// periodic and on-close checkpoints have something to flush.
	checkpointEnabled bool
	checkpointStop    chan struct{}
	checkpointDone    chan struct{}

	closeOnce sync.Once
	closeErr  error

	// randName generates the random subdomain label used by the "quick start"
	// default-domain binding (BindDefaultDomainTx). It is nil in normal
	// operation, in which case the tiered petname/random generator in
	// generateDomainLabel is used; tests override it to force deterministic
	// names and domain_user collisions (requirement 3.5). It is set once before
	// any concurrent bind and only read thereafter, so no synchronization is
	// required.
	randName func() string
}

// New opens (creating if necessary) the SQLite database at cfg.DSN(), enables
// WAL journaling, auto-creates the schema, and starts the periodic WAL
// checkpoint goroutine.
//
// foreign_keys and busy_timeout are NOT set here with one-time PRAGMAs: they are
// per-connection settings carried in the DSN so they apply to every connection
// the pool opens (requirement 11.2). journal_mode=WAL, by contrast, is a
// persistent database-level setting and is safe to set exactly once
// (requirement 11.7).
func New(cfg *config.Config) (*DB, error) {
	sqlDB, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// Enable WAL. This persists in the database header, so a single set applies
	// to all current and future connections.
	var journalMode string
	if err := sqlDB.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("set journal_mode=WAL: %w", err)
	}
	checkpointEnabled := strings.EqualFold(journalMode, "wal")
	if !checkpointEnabled {
		log.Printf("db: WARNING: SQLite journal_mode is %q, not WAL; checkpointing disabled", journalMode)
	}

	d := &DB{
		db:                sqlDB,
		checkpointEnabled: checkpointEnabled,
		checkpointStop:    make(chan struct{}),
		checkpointDone:    make(chan struct{}),
	}

	if err := d.initSchema(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}

	d.startPeriodicCheckpoint(checkpointInterval)
	return d, nil
}

// initSchema creates every table (and supporting index) if it does not already
// exist (requirement 11.4). CREATE ... IF NOT EXISTS makes New idempotent across
// restarts. User identity columns store the Lark open_id as TEXT (requirement
// 11.5). The default_domain foreign key references domain_user(domain) — a
// PRIMARY KEY, hence a valid FK target — and cascades on delete so unbinding a
// domain that is also the user's default clears the default_domain row
// automatically (requirement 3.4).
func (d *DB) initSchema() error {
	const schema = `
CREATE TABLE IF NOT EXISTS domain_user (
    domain  TEXT PRIMARY KEY,
    lark_id TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS domain_user_lark_id_idx ON domain_user (lark_id);

CREATE TABLE IF NOT EXISTS default_domain (
    lark_id TEXT PRIMARY KEY,
    domain  TEXT NOT NULL UNIQUE,
    FOREIGN KEY (domain) REFERENCES domain_user (domain) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS block_sender (
    lark_id TEXT NOT NULL,
    target  TEXT NOT NULL,
    PRIMARY KEY (lark_id, target)
);

CREATE TABLE IF NOT EXISTS block_domain (
    lark_id TEXT NOT NULL,
    target  TEXT NOT NULL,
    PRIMARY KEY (lark_id, target)
);

CREATE TABLE IF NOT EXISTS block_receiver (
    lark_id TEXT NOT NULL,
    target  TEXT NOT NULL,
    PRIMARY KEY (lark_id, target)
);

CREATE TABLE IF NOT EXISTS user_settings (
    lark_id     TEXT PRIMARY KEY,
    lang        TEXT NOT NULL DEFAULT '',
    lang_source TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS broadcast_job (
    request_id    TEXT PRIMARY KEY,
    message       TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'pending',
    total         INTEGER NOT NULL DEFAULT 0,
    sent          INTEGER NOT NULL DEFAULT 0,
    failed        INTEGER NOT NULL DEFAULT 0,
    error_summary TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL DEFAULT 0,
    updated_at    INTEGER NOT NULL DEFAULT 0
);`

	if _, err := d.db.Exec(schema); err != nil {
		return fmt.Errorf("create tables: %w", err)
	}
	return nil
}

// RecoverInterruptedBroadcasts is the startup crash fallback: any broadcast job
// left in pending or running from a previous, non-graceful shutdown is moved to
// interrupted so it is never silently resumed (requirements 11.10 and 13.6).
// Graceful shutdown finalizes jobs on its own; this only catches leftovers.
func (d *DB) RecoverInterruptedBroadcasts(ctx context.Context) error {
	const q = `UPDATE broadcast_job
	              SET status = ?, updated_at = ?
	            WHERE status IN (?, ?)`
	if _, err := d.db.ExecContext(ctx, q,
		BroadcastStatusInterrupted, time.Now().Unix(),
		BroadcastStatusPending, BroadcastStatusRunning,
	); err != nil {
		return fmt.Errorf("recover interrupted broadcasts: %w", err)
	}
	return nil
}

// Checkpoint flushes WAL frames into the main database file and truncates the
// WAL (requirement 11.7). It is a no-op when WAL is not active.
func (d *DB) Checkpoint() error {
	if !d.checkpointEnabled {
		return nil
	}

	var busy, logFrames, checkpointed int
	if err := d.db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("wal checkpoint: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("wal checkpoint busy: %d of %d frame(s) checkpointed", checkpointed, logFrames)
	}
	return nil
}

// startPeriodicCheckpoint launches the background checkpoint goroutine. When WAL
// is disabled there is nothing to flush, so it closes checkpointDone immediately
// to keep Close's wait a no-op.
func (d *DB) startPeriodicCheckpoint(interval time.Duration) {
	if !d.checkpointEnabled {
		close(d.checkpointDone)
		return
	}

	ticker := time.NewTicker(interval)
	go func() {
		defer close(d.checkpointDone)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := d.Checkpoint(); err != nil {
					log.Printf("db: WARNING: periodic WAL checkpoint failed: %v", err)
				}
			case <-d.checkpointStop:
				return
			}
		}
	}()
}

// Close stops the periodic checkpoint goroutine, performs a final checkpoint to
// flush the WAL into the main file, and closes the underlying connection pool
// (requirement 11.7). It is safe to call multiple times.
func (d *DB) Close() error {
	d.closeOnce.Do(func() {
		close(d.checkpointStop)
		<-d.checkpointDone

		if err := d.Checkpoint(); err != nil {
			d.closeErr = err
		}
		if err := d.db.Close(); err != nil && d.closeErr == nil {
			d.closeErr = err
		}
	})
	return d.closeErr
}
