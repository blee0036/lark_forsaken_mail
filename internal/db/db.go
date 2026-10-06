package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go, CGO-free SQLite driver (requirement 11.1)

	"lark-forsaken-mail/internal/config"
)

// ErrInvalidAppID is the single rejection reason every user-scoped read and
// write reports before touching the database (requirement 4.11).
var ErrInvalidAppID = errors.New("db: invalid app_id")

// requireAppID is the first line of every exported method that takes an appID
// parameter. It reuses config.ValidAppID — the single decision point for App_ID
// shape — and, on rejection, returns an error carrying the offending value while
// executing NO SQL: the database is untouched and so is the in-memory routing
// map (requirement 4.11).
func requireAppID(appID string) error {
	if !config.ValidAppID(appID) {
		return fmt.Errorf("%w: %q", ErrInvalidAppID, appID)
	}
	return nil
}

// Broadcast job status vocabulary. The broadcast_job.status column is
// constrained by application logic to this set, and the state machine
// pending -> running -> done | failed | interrupted governs the allowed
// transitions (requirement 13.11). The transition methods and the startup
// recovery sweep (RecoverInterruptedBroadcasts) live in broadcast.go; only the
// constants are defined here alongside the schema.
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
// WAL journaling and starts the periodic WAL checkpoint goroutine.
//
// New deliberately creates NO tables. Every piece of DDL belongs to the Migrator
// (decision D8), so a brand new database and a populated v1 database walk the
// exact same statement sequence: on an empty database the Migrator simply records
// every table as absent and copies nothing (requirements 5.9, 5.12). Callers must
// therefore run NewMigrator(d).Migrate(ctx) before the first query.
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

	d.startPeriodicCheckpoint(checkpointInterval)
	return d, nil
}

// AppIDsInUse returns the union of the app_id column values of the seven tables
// of requirement 5.4, in ascending byte order (requirement 5.10). Startup
// compares it against the configured App_IDs to find Orphan_App_IDs — App_IDs
// that own rows but are no longer configured — whose data is kept and only warned
// about.
//
// The table list comes from migrationTables so the union can never drift out of
// sync with the set of tables the Migrator maintains. Sorting happens in Go
// rather than via ORDER BY: sort.Strings compares byte by byte, which is the
// comparison rule App_IDs use everywhere in the system (requirement 4.14), with
// no dependency on the collation SQLite happens to pick.
func (d *DB) AppIDsInUse(ctx context.Context) ([]string, error) {
	var b strings.Builder
	for i, t := range migrationTables {
		if i > 0 {
			b.WriteString(" UNION ")
		}
		b.WriteString(`SELECT app_id FROM "`)
		b.WriteString(t)
		b.WriteString(`"`)
	}

	rows, err := d.db.QueryContext(ctx, b.String())
	if err != nil {
		return nil, fmt.Errorf("db: select app_ids in use: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var appIDs []string
	for rows.Next() {
		var appID string
		if err := rows.Scan(&appID); err != nil {
			return nil, fmt.Errorf("db: scan app_id in use: %w", err)
		}
		appIDs = append(appIDs, appID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: select app_ids in use: %w", err)
	}

	sort.Strings(appIDs)
	return appIDs, nil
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
