package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"lark-forsaken-mail/internal/config"
)

// migrationTables is the fixed order of the seven tables listed in requirement
// 5.4. The order matters twice:
//
//   - domain_user MUST precede default_domain, because M11 filters
//     default_domain's orphan rows against the already-populated
//     domain_user__v2 (requirement 5.17).
//   - every other pair is fixed only so the statement sequence, the per-table
//     report and the log lines are reproducible across runs.
var migrationTables = []string{
	"domain_user", "default_domain",
	"block_sender", "block_domain", "block_receiver",
	"user_settings", "broadcast_job",
}

// migrationStage names the phase a migration failed in and travels inside
// MigrationError so the operator can tell "the copy of block_domain blew up"
// from "the rename of block_domain blew up" (requirements 5.6, 14.10).
type migrationStage string

const (
	stageCreate   migrationStage = "create"
	stageCopy     migrationStage = "copy"
	stageDrop     migrationStage = "drop"
	stageRename   migrationStage = "rename"
	stageIndex    migrationStage = "index"
	stageFKCheck  migrationStage = "foreign_key_check"
	stageRowCount migrationStage = "row_count"
	stageVersion  migrationStage = "user_version"
)

// Rollback reason categories for the error log of requirement 14.10. They are
// coarser than migrationStage on purpose: the operator first wants to know
// whether a statement blew up, the foreign key check found dangling rows, or the
// row counts disagreed.
const (
	rollbackStatementFailure = "statement_failure"
	rollbackFKViolation      = "foreign_key_violation"
	rollbackRowCountMismatch = "row_count_mismatch"
)

// schemaVersionPreservedNote is the fixed explanation appended to every rollback
// log line (requirement 14.10). PRAGMA user_version lives in the database header
// and is written inside the migration transaction (M17), so rolling back undoes
// it together with the DDL — there is no window in which the structure and the
// version number disagree (requirement 5.16).
const schemaVersionPreservedNote = "Schema_Version kept at its pre-migration value"

// TableMigration is the per-table outcome of one migration. Dropped can only be
// non-zero for default_domain, whose orphan rows are discarded by M11
// (requirement 5.17); for every other table a difference between Before and
// After is an error, not a statistic.
type TableMigration struct {
	Table   string
	Existed bool // false => the table was absent from the old database (requirement 5.12)
	Before  int  // rows in the old table, 0 when Existed is false
	After   int  // rows copied into the new table
	Dropped int  // rows deliberately discarded (default_domain orphans only)
}

// MigrationReport is what a successful Migrate hands back to the caller, which
// turns it into the log line of requirement 14.6.
type MigrationReport struct {
	FromVersion int
	ToVersion   int
	Applied     bool // false => skipped because the version already met or exceeded the target
	Tables      []TableMigration
	Duration    time.Duration
}

// MigrationError carries the failing table and stage (requirements 5.6, 13.6,
// 14.10). Before/After are only meaningful for stageRowCount, where requirement
// 13.7 demands both sides appear in the error.
type MigrationError struct {
	Stage  migrationStage
	Table  string
	Before int
	After  int
	Err    error
}

func (e *MigrationError) Error() string {
	var b strings.Builder
	b.WriteString("db: migration failed at stage ")
	b.WriteString(string(e.Stage))
	if e.Table != "" {
		b.WriteString(" on table ")
		b.WriteString(e.Table)
	}
	if e.Stage == stageRowCount {
		fmt.Fprintf(&b, " (rows before=%d after=%d)", e.Before, e.After)
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

func (e *MigrationError) Unwrap() error { return e.Err }

// Migrator upgrades the database to SchemaVersionTarget. It owns every piece of
// DDL in the process: db.New no longer creates tables, so a brand new database
// and a populated v1 database walk the exact same statement sequence (decision
// D8, requirement 5.9).
type Migrator struct{ db *DB }

// NewMigrator returns a Migrator for d.
func NewMigrator(d *DB) *Migrator { return &Migrator{db: d} }

// Migrate brings the database up to SchemaVersionTarget, or reports that no work
// was needed. The statement sequence is fixed (M1..M19) and identical for an
// empty database and a populated v1 database: on an empty database M9 simply
// records every table as absent, M11 copies nothing, and every per-table row
// count is 0 (requirements 5.9, 5.12).
//
// Everything that mutates the database — the CREATE TABLE statements, the copies,
// the DROP/RENAME pair, the index creation and the user_version write — happens
// inside one transaction, so a crash before COMMIT leaves both the structure and
// the version number at their pre-migration values (requirements 5.6, 5.16).
//
// The return value is named so that the pragma-restore defer of M0 (task 6.3) can
// turn an otherwise successful migration into a startup error (requirement 5.18),
// or wrap its reason together with an error the migration already returned
// (requirement 2.4). The two are wrapped on a single line, so the one log entry
// the caller writes for the error stays one physical line.
func (m *Migrator) Migrate(ctx context.Context) (report MigrationReport, fatal error) {
	started := time.Now()

	// M0: one dedicated connection for the whole sequence. PRAGMA foreign_keys
	// and PRAGMA legacy_alter_table are per-connection state, and SQLite ignores
	// a foreign_keys change inside a transaction, so the pragmas of M4..M7 and
	// the transaction of M8 have to sit on the same physical connection
	// (requirement 5.5).
	c, err := m.db.db.Conn(ctx)
	if err != nil {
		return MigrationReport{}, fmt.Errorf("db: acquire migration connection: %w", err)
	}

	// The pragmas of M4..M7 are per-connection state, and sql.Conn.Close() means
	// "return this connection to the pool", not "close it". So the connection
	// must not be released until foreign key enforcement is verifiably back on:
	// a pooled connection still carrying foreign_keys=OFF would silently break
	// the ON DELETE CASCADE of default_domain for whichever later query happens
	// to draw it (requirements 5.14, 5.18, decision D15).
	defer func() {
		// The restore runs on a context independent of the migration ctx: on the
		// failure and cancellation paths the migration ctx may already be Done,
		// and those are exactly the paths where restoring matters most.
		rctx, rcancel := context.WithTimeout(context.Background(), pragmaRestoreTimeout)
		defer rcancel()

		restoreErr := restorePragmas(rctx, c)
		if restoreErr == nil {
			_ = c.Close() // verified clean => back into the pool
			return
		}

		// Restore or read-back failed: this is fatal to startup, even when the
		// migration transaction already committed. Committing means user_version
		// now equals SchemaVersionTarget, so the next start skips the migration
		// at M2 — the only cost of aborting here is one failed start
		// (requirement 5.18).
		log.Printf("db: ERROR migration connection pragma restore failed, discarding connection and closing the pool: %v", restoreErr)
		discardConn(c)

		// Close the whole pool as well: no other connection may hand out a
		// half-configured session while startup unwinds. DB.Close is idempotent,
		// so the caller's own Close on the error path is not double work.
		if closeErr := m.db.Close(); closeErr != nil {
			log.Printf("db: ERROR closing database pool after pragma restore failure: %v", closeErr)
		}

		// Named return. An otherwise successful migration becomes a startup
		// error carrying the restore reason alone. When the migration had
		// already failed (a *MigrationError, or an M1..M8 error), BOTH errors
		// are kept: assigning restoreErr would throw away the failing stage and
		// table the operator needs (requirement 2.4, root cause A-R4). The
		// already-returned error goes first, so errors.As still finds the
		// *MigrationError and errors.Is still reaches either cause. The path
		// with only one error returns exactly what it did before (3.14).
		//
		// The two are wrapped on ONE line ("<fatal>; <restore>") rather than
		// with errors.Join, whose "\n" separator would split the entry: main
		// prints the error once as `fatal: %v`, and the second physical line
		// would carry no log prefix. Two %w verbs give the same Unwrap() []error
		// as errors.Join, so errors.As / errors.Is behave identically.
		if fatal != nil {
			fatal = fmt.Errorf("%w; %w", fatal, restoreErr)
		} else {
			fatal = restoreErr
		}
	}()

	// M1: PRAGMA user_version defaults to 0, so a database that never had it set
	// reads as version 0 (requirement 5.1).
	from, err := readUserVersion(ctx, c)
	if err != nil {
		return MigrationReport{}, err
	}

	// M2: already at the target version. This returns before any pragma change,
	// any DDL and any write, which is what makes a second run a no-op down to
	// the individual row (requirement 5.3).
	if from == SchemaVersionTarget {
		return MigrationReport{
			FromVersion: from,
			ToVersion:   from,
			Applied:     false,
			Duration:    time.Since(started),
		}, nil
	}

	// M3: the database was written by a newer build. Skipping is the only safe
	// action — this build does not know what the newer schema looks like — but it
	// is not an error, so startup continues (requirement 5.13).
	if from > SchemaVersionTarget {
		log.Printf("db: WARNING: database Schema_Version is %d, newer than this build's target Schema_Version %d; skipping migration and leaving the database untouched",
			from, SchemaVersionTarget)
		return MigrationReport{
			FromVersion: from,
			ToVersion:   from,
			Applied:     false,
			Duration:    time.Since(started),
		}, nil
	}

	// M4/M5: turn foreign key enforcement off for this connection and read it
	// back. The copies temporarily reference tables that do not exist yet
	// (default_domain__v2 points at the final domain_user), so enforcement has to
	// be off. A read-back that still reports enforcement on means the migration
	// transaction must NOT be opened at all (requirement 5.5).
	if err := setAndVerifyPragma(ctx, c, "foreign_keys", "OFF", 0); err != nil {
		return MigrationReport{}, err
	}

	// M6/M7: legacy_alter_table makes ALTER TABLE ... RENAME change only the
	// table's own name instead of also rewriting references to it in other
	// tables' foreign key clauses (decision D7). Without it, renaming
	// domain_user__v2 to domain_user would rewrite default_domain__v2's
	// deliberately final-name reference into domain_user__v2.
	if err := setAndVerifyPragma(ctx, c, "legacy_alter_table", "ON", 1); err != nil {
		return MigrationReport{}, err
	}

	// M8: _txlock=immediate in the DSN makes this a BEGIN IMMEDIATE, so the write
	// lock is taken up front rather than mid-migration.
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return MigrationReport{}, fmt.Errorf("db: begin migration transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	tables := make([]TableMigration, len(migrationTables))

	// M9: existence and pre-migration row count per table. A missing table is not
	// an error: it is created empty and its migrated row count is 0
	// (requirement 5.12).
	for i, t := range migrationTables {
		existed, err := tableExists(ctx, tx, t)
		if err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageRowCount, t, 0, 0,
				fmt.Errorf("probe table existence: %w", err))
		}
		tm := TableMigration{Table: t, Existed: existed}
		if existed {
			n, err := countTableRows(ctx, tx, t)
			if err != nil {
				return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageRowCount, t, 0, 0,
					fmt.Errorf("count rows before migration: %w", err))
			}
			tm.Before = n
		}
		tables[i] = tm
	}

	// M10: build the target structure under the "<t>__v2" names. The DDL comes
	// from schema.go, the single definition of the target schema.
	for _, t := range migrationTables {
		stmt, err := createMigrationTableSQL(t)
		if err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageCreate, t, 0, 0, err)
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageCreate, t, 0, 0, err)
		}
	}

	// M11: copy, in migrationTables order so domain_user__v2 is populated before
	// default_domain is filtered against it (requirement 5.17). Every row's
	// app_id becomes Default_App_ID, which is how pre-existing data ends up owned
	// by the App synthesized from a legacy configuration (requirement 5.4).
	for i := range tables {
		tm := &tables[i]
		if !tm.Existed {
			continue // nothing to copy; After and Dropped stay 0
		}
		stmt, err := copyStatement(tm.Table)
		if err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageCopy, tm.Table, tm.Before, 0, err)
		}
		if _, err := tx.ExecContext(ctx, stmt, config.DefaultAppID); err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageCopy, tm.Table, tm.Before, 0, err)
		}
	}

	// M12: compare the two sides table by table. default_domain is the one table
	// allowed to lose rows, and only to the orphan filter of M11.
	for i := range tables {
		tm := &tables[i]
		after, err := countTableRows(ctx, tx, migrationTableName(tm.Table))
		if err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageRowCount, tm.Table, tm.Before, 0,
				fmt.Errorf("count rows after migration: %w", err))
		}
		tm.After = after

		if tm.Table == "default_domain" {
			tm.Dropped = tm.Before - tm.After

			// The accounting identity of requirement 5.17: every pre-migration
			// row either arrived in the new table or was deliberately dropped as
			// an orphan, and nothing was invented. Dropped is derived from the
			// two counts, so the sum can only disagree if After exceeds Before —
			// i.e. the copy produced rows the old table never had, which no copy
			// statement can do and which must not be accepted silently.
			if tm.After+tm.Dropped != tm.Before || tm.Dropped < 0 {
				return MigrationReport{}, migrationFailure(rollbackRowCountMismatch, stageRowCount, tm.Table, tm.Before, tm.After,
					fmt.Errorf("row accounting broken: after(%d) + dropped(%d) != before(%d)", tm.After, tm.Dropped, tm.Before))
			}

			if tm.Dropped > 0 {
				log.Printf("db: WARNING: migration discarded %d orphan default_domain row(s) whose (domain, lark_id) has no matching owner in domain_user; %d row(s) migrated",
					tm.Dropped, tm.After)
			}
			continue
		}

		if tm.After != tm.Before {
			return MigrationReport{}, migrationFailure(rollbackRowCountMismatch, stageRowCount, tm.Table, tm.Before, tm.After,
				fmt.Errorf("row count mismatch: before=%d after=%d", tm.Before, tm.After))
		}
	}

	// M13: drop the old tables. IF EXISTS covers the tables that were absent to
	// begin with (requirement 5.12). Dropping a table also drops its indexes, so
	// the v1 index set disappears with it.
	for _, t := range migrationTables {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS "`+t+`"`); err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageDrop, t, 0, 0, err)
		}
	}

	// M14: move the new tables into the final names. legacy_alter_table=ON (M6)
	// keeps these renames from rewriting foreign key references in other tables.
	for _, t := range migrationTables {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE "`+migrationTableName(t)+`" RENAME TO "`+t+`"`); err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageRename, t, 0, 0, err)
		}
	}

	// M15: indexes are created after the rename because targetIndexes names the
	// final tables. domain_user_domain_app_lark_uk is also the parent key index
	// default_domain's composite foreign key needs (requirement 4.15).
	for _, stmt := range targetIndexes {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageIndex, "", 0, 0,
				fmt.Errorf("%s: %w", stmt, err))
		}
	}

	// M16: with the structure in place, ask SQLite whether any foreign key is
	// dangling. foreign_key_check works regardless of the foreign_keys pragma, so
	// it validates the result even though enforcement is off on this connection
	// (requirement 5.7).
	if violations, err := foreignKeyCheck(ctx, tx); err != nil {
		return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageFKCheck, "", 0, 0, err)
	} else if len(violations) > 0 {
		return MigrationReport{}, migrationFailure(rollbackFKViolation, stageFKCheck, strings.Join(violations, ","), 0, 0,
			fmt.Errorf("foreign_key_check reported violations in table(s): %s", strings.Join(violations, ", ")))
	}

	// M17: the version write goes last inside the transaction, after every check
	// passed and before COMMIT, so structure and version become visible in the
	// same atomic step (requirements 5.8, 5.16).
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", SchemaVersionTarget)); err != nil {
		return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageVersion, "", 0, 0, err)
	}

	// M18
	if err := tx.Commit(); err != nil {
		return MigrationReport{}, migrationFailure(rollbackStatementFailure, stageVersion, "", 0, 0,
			fmt.Errorf("commit migration transaction: %w", err))
	}
	committed = true

	report = MigrationReport{
		FromVersion: from,
		ToVersion:   SchemaVersionTarget,
		Applied:     true,
		Tables:      tables,
		Duration:    time.Since(started),
	}

	// M19 (requirements 5.8, 14.6). ONE line, every element a parseable
	// key=value pair: "schema_version 0 -> 2" and "rows [...]" were neither.
	// This is the only line a successful migration produces; cmd/bot reports
	// the skipped case alone.
	log.Printf("db: migration committed schema_version_from=%d schema_version_to=%d %s duration_ms=%d",
		report.FromVersion, report.ToVersion, tableRowsSummary(tables), report.Duration.Milliseconds())

	return report, nil
}

// migrationFailure logs the rollback line of requirement 14.10 — reason category,
// tables involved and the note that Schema_Version is unchanged — and returns the
// error of requirements 5.6, 13.6 and 13.7. The transaction itself is rolled back
// by Migrate's deferred Rollback, which runs as soon as the returned error
// propagates out.
func migrationFailure(reason string, stage migrationStage, table string, before, after int, err error) *MigrationError {
	me := &MigrationError{Stage: stage, Table: table, Before: before, After: after, Err: err}
	if stage == stageRowCount {
		log.Printf("db: ERROR migration rolled back: reason=%s stage=%s table=%s rows_before=%d rows_after=%d err=%v; %s",
			reason, stage, table, before, after, err, schemaVersionPreservedNote)
	} else {
		log.Printf("db: ERROR migration rolled back: reason=%s stage=%s table=%s err=%v; %s",
			reason, stage, table, err, schemaVersionPreservedNote)
	}
	return me
}

// readUserVersion reads the Schema_Version (M1). An unset user_version reads as 0
// (requirement 5.1).
func readUserVersion(ctx context.Context, c *sql.Conn) (int, error) {
	var v int
	if err := c.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("db: read user_version: %w", err)
	}
	return v, nil
}

// setAndVerifyPragma sets a connection-level pragma and reads it back, treating a
// read-back mismatch as an error rather than an assumption (M4..M7). name and
// value are compile-time constants supplied by Migrate, never caller input.
//
// The read-back is the point of the exercise: SQLite silently ignores a
// foreign_keys change made inside a transaction, and a driver that pooled the
// statement elsewhere could leave the setting unapplied. Failing here means the
// migration transaction is never opened (requirement 5.5).
func setAndVerifyPragma(ctx context.Context, c *sql.Conn, name, value string, want int) error {
	if _, err := c.ExecContext(ctx, "PRAGMA "+name+"="+value); err != nil {
		return fmt.Errorf("db: set %s=%s on migration connection: %w", name, value, err)
	}
	var got int
	if err := c.QueryRowContext(ctx, "PRAGMA "+name).Scan(&got); err != nil {
		return fmt.Errorf("db: read back %s on migration connection: %w", name, err)
	}
	if got != want {
		return fmt.Errorf("db: %s read back as %d on the migration connection, want %d; migration transaction not started", name, got, want)
	}
	return nil
}

// pragmaRestoreTimeout bounds the pragma restore and its read-back. Three local
// pragma statements, no network: 5s is generous. The bound exists because the
// restore deliberately runs on its own context (the migration ctx may already be
// Done on the very paths where restoring matters), and an unbounded cleanup
// context could hang startup shutdown instead of failing it (requirement 5.14).
const pragmaRestoreTimeout = 5 * time.Second

// restorePragmas puts the migration connection back into the state every other
// connection in the pool is in: legacy_alter_table off, foreign key enforcement
// on. Every step is checked, and enforcement is read back rather than assumed —
// a statement that succeeded while the setting stayed off is just as fatal as a
// statement that failed (requirements 5.14, 5.18).
func restorePragmas(ctx context.Context, c *sql.Conn) error {
	if _, err := c.ExecContext(ctx, "PRAGMA legacy_alter_table=OFF"); err != nil {
		return fmt.Errorf("db: restore legacy_alter_table on migration connection: %w", err)
	}
	if _, err := c.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("db: restore foreign_keys on migration connection: %w", err)
	}
	var fk int
	if err := c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		return fmt.Errorf("db: read back foreign_keys on migration connection: %w", err)
	}
	if fk != 1 {
		return fmt.Errorf("db: foreign_keys read back as %d after restore on the migration connection, want 1", fk)
	}
	return nil
}

// discardConn makes database/sql throw the physical connection away instead of
// reusing it (decision D15).
//
// Mechanism: when the callback passed to Conn.Raw returns driver.ErrBadConn,
// database/sql treats the connection as broken, removes it from the pool and
// really closes the underlying connection rather than marking it idle. That is
// the only route the standard library offers for retiring one connection on
// purpose — there is no exported Conn.Discard. The callback never touches the
// driver object; the return value alone carries the signal.
func discardConn(c *sql.Conn) {
	_ = c.Raw(func(any) error { return driver.ErrBadConn })
	// After Raw returns the connection is no longer in the pool. Close is still
	// called to release the Conn wrapper; it will not put the retired physical
	// connection back.
	_ = c.Close()
}

// tableExists reports whether table is present in the database (M9).
func tableExists(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// countTableRows counts the rows of physicalName (M9 and M12). physicalName is
// always a migrationTables entry, optionally with the migration suffix, so it is
// never caller-controlled.
func countTableRows(ctx context.Context, tx *sql.Tx, physicalName string) (int, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+physicalName+`"`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// copyStatement returns the INSERT ... SELECT that copies table into its "__v2"
// counterpart (M11). The single bind parameter is the App_ID every migrated row
// is assigned; binding it instead of inlining a literal keeps Default_App_ID
// defined in exactly one place (config.DefaultAppID).
//
// default_domain is the only statement with a WHERE clause: it drops rows whose
// (domain, lark_id) has no matching owner in the freshly copied domain_user__v2,
// because such a row could not satisfy the composite foreign key of requirement
// 4.3. The match must cover lark_id as well as domain: v1's foreign key only
// constrained domain, so a v1 row could name a domain owned by a DIFFERENT
// lark_id; filtering on domain alone would copy that row, fail the M16 foreign
// key check and roll the migration back on every start. The filter therefore
// matches the composite key exactly: the copied row's app_id (the bound
// Default_App_ID, referenced twice as ?1 so the caller still binds one value),
// its domain and its lark_id. domain_user is copied first (migrationTables
// order), so the filter sees the complete new owner set (requirement 5.17).
func copyStatement(table string) (string, error) {
	switch table {
	case "domain_user":
		return `INSERT INTO "domain_user__v2" (domain, app_id, lark_id)
		        SELECT domain, ?, lark_id FROM "domain_user"`, nil

	case "default_domain":
		return `INSERT INTO "default_domain__v2" (app_id, lark_id, domain)
		        SELECT ?1, o.lark_id, o.domain
		          FROM "default_domain" o
		         WHERE EXISTS (SELECT 1 FROM "domain_user__v2" n
		                        WHERE n.app_id = ?1 AND n.domain = o.domain AND n.lark_id = o.lark_id)`, nil

	case "block_sender", "block_domain", "block_receiver":
		return `INSERT INTO "` + migrationTableName(table) + `" (app_id, lark_id, target)
		        SELECT ?, lark_id, target FROM "` + table + `"`, nil

	case "user_settings":
		return `INSERT INTO "user_settings__v2" (app_id, lark_id, lang, lang_source)
		        SELECT ?, lark_id, lang, lang_source FROM "user_settings"`, nil

	case "broadcast_job":
		return `INSERT INTO "broadcast_job__v2"
		          (app_id, request_id, message, status, total, sent, failed,
		           error_summary, created_at, updated_at)
		        SELECT ?, request_id, message, status, total, sent, failed,
		               error_summary, created_at, updated_at FROM "broadcast_job"`, nil
	}
	return "", fmt.Errorf("db: no copy statement for table %q", table)
}

// foreignKeyCheck runs PRAGMA foreign_key_check and returns the distinct child
// table names that have dangling references, in the order SQLite reported them
// (M16). An empty result means the migrated data satisfies every foreign key.
func foreignKeyCheck(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return nil, fmt.Errorf("foreign_key_check: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		tables []string
		seen   = map[string]struct{}{}
	)
	for rows.Next() {
		// Columns: child table, child rowid (NULL for WITHOUT ROWID tables),
		// parent table, foreign key index.
		var (
			child  string
			rowID  sql.NullInt64
			parent string
			fkID   int
		)
		if err := rows.Scan(&child, &rowID, &parent, &fkID); err != nil {
			return nil, fmt.Errorf("scan foreign_key_check row: %w", err)
		}
		if _, dup := seen[child]; dup {
			continue
		}
		seen[child] = struct{}{}
		tables = append(tables, child)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("foreign_key_check: %w", err)
	}
	return tables, nil
}

// tableRowsSummary renders the per-table migrated row counts for the success log
// of requirement 14.6, in migrationTables order so successive runs are diffable:
// one space-separated "rows_<table>=<After>" field per table, no enclosing
// brackets. A table that lost orphan rows (requirement 5.17; only default_domain
// can) is followed by its own " dropped_<table>=<Dropped>" field, emitted only
// when that count is non-zero.
func tableRowsSummary(tables []TableMigration) string {
	var b strings.Builder
	for i, tm := range tables {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "rows_%s=%d", tm.Table, tm.After)
		if tm.Dropped != 0 {
			fmt.Fprintf(&b, " dropped_%s=%d", tm.Table, tm.Dropped)
		}
	}
	return b.String()
}
