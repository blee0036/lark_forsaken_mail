package db

// migrate_rollback_test.go owns Property 8 of the multi-app-support design:
// migration atomicity. For any v1 database fixture and any injected failure
// point inside the migration transaction, `Migrate` must fail and the database
// must be left EXACTLY as it was — `user_version`, the structure of the seven
// tables of requirement 5.4 and every single row.
//
// # How the failure is injected
//
// The migration runs every statement of M1..M18 on ONE `*sql.Conn` drawn from
// `DB.db`, so the cheapest place to break it is one level below: a
// `database/sql/driver` wrapper around the real SQLite driver that watches the
// SQL text going past and fails the chosen statement. The wrapper is registered
// once under `sqlite_rollback_inject`, and the test builds its own `*DB` around
// a pool opened through it — `db.New` hard-codes the `"sqlite"` driver name, and
// this file lives in package `db`, so wiring the struct directly is both
// necessary and safe.
//
// Two failure modes, matching the design's `{返回错误, 直接中断连接}`:
//
//   - rollbackModeError — the statement returns a plain error. The connection
//     stays healthy, so `Migrate` rolls the transaction back itself and returns
//     the `*MigrationError` of requirements 5.6 and 13.6.
//   - rollbackModeInterrupt — the connection is declared dead: the failing
//     statement and every later call on that connection return
//     `driver.ErrBadConn`, which makes database/sql retire and physically close
//     the connection with the migration transaction still open. Nobody issues a
//     ROLLBACK; SQLite discards the uncommitted transaction when the connection
//     closes, which is what a process killed before COMMIT looks like from the
//     database file's point of view (requirement 15.18).
//
//     One documented consequence: with the connection gone, the pragma restore
//     of M0 cannot run either, and requirement 5.18 makes that failure part of
//     the returned error. Requirement 2.4 has M0 WRAP it together with the
//     `*MigrationError` rather than overwrite the latter, so this mode is held
//     to the same stage / table assertions as the error mode — on the returned
//     error AND on the rollback log line — and additionally its error text must
//     carry both the MigrationError's own rendering and the migration-connection
//     restore failure, on one line (F-108).
//
// # What the failure point index ranges over
//
// The design describes the failure point as a raw statement index. Here it is a
// (statement class, index within that class) pair instead, because the mapping
// from raw index to stage depends on the fixture's existence mask, and an
// assertion on the reported stage needs to know which stage was hit. The eleven
// classes cover every statement the migration issues inside its transaction —
// the existence probe and pre-migration count of M9, the creates of M10, the
// copies of M11, the post-copy counts of M12, the drops of M13, the renames of
// M14, the indexes of M15, the foreign_key_check of M16, the user_version write
// of M17 and the COMMIT of M18 — and the per-class index covers every statement
// inside a class, so together they enumerate the same statement set the design
// asks for.
//
// The COMMIT of M18 is a failure point like the rest, and the boundary
// requirement 15.18 is actually about: interrupting there is the last possible
// moment at which nothing may be visible in the database file.
//
// # Every combination, every run
//
// Eleven classes times two modes make 22 (statement class, failure mode)
// combinations, and requirement 2.47 has the test ASSERT that a run reached all
// of them rather than log which ones it did. Random sampling cannot promise that
// at any affordable size. A combination is drawn with probability 1/22 per
// sample — 1/22 x 13/14 for the M9 pre-migration count and the M11 copy, whose
// samples fall back to the existence probe when the mask removes all seven
// tables (probability 1/14) — so at the property's 100 samples some combination
// goes unreached in about one run in five (union bound 0.22; 20 000 simulated
// runs of the property's own draws missed one in 0.21 of them; the last run
// before this assertion existed reached 21 of 22, missing M17 / return-error).
// The miss probability only falls below 1e-6 at about 400 samples, four times
// the property's cost.
//
// So the test runs the same per-scenario checks (rollbackCheckScenario) twice
// over: the property, unchanged at 100 random samples, then a table-driven
// enumeration with one subtest per combination, on fixtures drawn from a fixed
// seed with all seven tables present and non-empty. The final assertion counts
// what both reached and fails naming every combination that was not — which,
// with the enumeration in place, takes a failing or deselected subtest, or a
// class the enumeration does not walk. The combination count itself is pinned
// at 22 (requirement 3.35: no class and no mode may drop out).
//
// # The one failure this file does NOT inject
//
// Everything above fakes the failure. `TestMigrateRollbackUnmigratableLegacyRow`
// at the bottom of the file is the counterweight: a real statement failing for a
// real reason on the production driver (a legacy `domain_user.lark_id` of ""
// that the target CHECK of requirement 4.1 rejects), asserted with the same
// expectations. `testutil.GenV1Fixture` deliberately never produces that row and
// documents the case as belonging to this task.
//
// # Credentials on the rollback path (requirement 14.4)
//
// Both tests also run the 8-byte-window credential judgement over every text the
// rollback path produces: the text of the returned error and of every error it
// wraps, and the whole log output captured from the call to Migrate to the end
// of the scenario (the rollback line, the pragma-restore lines of the interrupt
// mode, the reopen and retry). testutil.AssertNoSecretSubstring does the
// judging. So that the judgement has something to find, each scenario carries
// eight testutil.GenSecret samples (pairwise disjoint alphabets) in two places:
//
//   - the configuration handed to db.New (and to rollbackOpenDB): all four
//     credential fields (app_secret, verification_token, encrypt_key,
//     upload_token). That config is the only holder of the credentials on the
//     migration's call path. The Migrator itself is never given one today, and
//     the scan pins that the rollback texts stay free of them if that ever
//     changes (a *DB that kept its cfg, say).
//   - the legacy rows: testutil.V1PlantSecrets appends four more samples to the
//     free-text columns an operator or user authors (broadcast message and error
//     summary, the three block targets). A rollback diagnostic that echoed the
//     row it choked on, or dumped a table, would carry them out.
//
// Each surface has an anti-vacuity guard: the loaded config must Reveal exactly
// the four samples, the pre-migration snapshot must show the planted samples in
// exactly the rows V1PlantSecrets reported, the error must be non-nil and the
// scanned log must contain the rollback line. The property also requires planted
// rows in at least half of its samples.
//
// testutil.V1PlantSecrets and testutil.V1UnmigratableFixture live in testutil,
// not here, because cmd/bot's property 20 plants credentials into its forced
// migration rollback with the same two functions. That package cannot reach the
// injecting driver below (it is test code of package db, and db.New hard-codes
// the driver name), so it takes the non-injected route of
// TestMigrateRollbackUnmigratableLegacyRow. Both routes end in migrationFailure,
// the only producer of the rollback line and of *MigrationError.
//
// Every package-level identifier here carries the `rollback` prefix so it cannot
// collide with the other migration test files of this package.
//
// Validates: Requirements 5.6, 5.16, 13.6, 14.10

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/testutil"
)

// rollbackMinSuccessfulTests is the number of (fixture, failure point, failure
// mode) samples the property must survive. Task 6.8 requires at least 100.
const rollbackMinSuccessfulTests = 100

// rollbackParams returns the gopter parameters for this file.
func rollbackParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = rollbackMinSuccessfulTests
	return params
}

// rollbackFailf builds the non-empty string a gopter check function returns to
// falsify the property. The empty string means the property held for the sample.
func rollbackFailf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// ---------------------------------------------------------------------------
// The injecting driver
// ---------------------------------------------------------------------------

// rollbackFailMode is how the chosen statement fails.
type rollbackFailMode int

const (
	// rollbackModeError returns an ordinary error: the statement failed, the
	// connection is fine, Migrate rolls back and reports.
	rollbackModeError rollbackFailMode = iota
	// rollbackModeInterrupt kills the connection mid-transaction, simulating a
	// crash before COMMIT.
	rollbackModeInterrupt
)

func (m rollbackFailMode) String() string {
	if m == rollbackModeInterrupt {
		return "interrupt-connection"
	}
	return "return-error"
}

// rollbackFailModes lists both failure modes. The property draws an index into
// it and the enumeration walks it, so the two cannot disagree on the mode set.
var rollbackFailModes = []rollbackFailMode{rollbackModeError, rollbackModeInterrupt}

// rollbackErrInjected is the cause the error mode returns. It is a sentinel so
// the test can assert it survives every layer of wrapping between the driver and
// MigrationError.Unwrap.
var rollbackErrInjected = errors.New("rollback test: injected statement failure")

// rollbackInjection is the armed failure: which statements to watch for, how
// many matches to let through first, and how to fail the next one. Property
// samples run one after another in the test goroutine, but the pool may hand out
// several connections, so the state is mutex-guarded.
type rollbackInjection struct {
	mu       sync.Mutex
	armed    bool
	match    func(query string) bool
	skip     int
	mode     rollbackFailMode
	seen     int
	fired    bool
	firedSQL string
}

// rollbackInject is the single injection shared by the wrapper driver. It is
// armed immediately before Migrate and disarmed immediately after, so the
// fixture load and the snapshots never see an injected failure.
var rollbackInject = &rollbackInjection{}

// arm makes the (skip+1)-th statement matching match fail in mode.
func (i *rollbackInjection) arm(match func(query string) bool, skip int, mode rollbackFailMode) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.armed, i.match, i.skip, i.mode = true, match, skip, mode
	i.seen, i.fired, i.firedSQL = 0, false, ""
}

// disarm stops the injection and reports whether it fired and on which
// statement. The SQL text is what the assertions derive the expected failing
// table from, so they hold for any skip value.
func (i *rollbackInjection) disarm() (fired bool, firedSQL string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.armed, i.match = false, nil
	return i.fired, i.firedSQL
}

// shouldFail reports whether query is the statement to break. It fires at most
// once per arming.
func (i *rollbackInjection) shouldFail(query string) (rollbackFailMode, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.armed || i.fired || i.match == nil || !i.match(query) {
		return rollbackModeError, false
	}
	i.seen++
	if i.seen <= i.skip {
		return rollbackModeError, false
	}
	i.fired, i.firedSQL = true, query
	return i.mode, true
}

// rollbackDriverName is the name the wrapper driver is registered under.
const rollbackDriverName = "sqlite_rollback_inject"

var (
	rollbackDriverOnce sync.Once
	rollbackDriverErr  error
)

// rollbackRegisterDriver registers the wrapper driver around the real SQLite
// driver, once per process. The base driver is fetched through a throwaway
// *sql.DB rather than by importing the driver package, which keeps this file
// independent of the driver's exported type.
func rollbackRegisterDriver(t testing.TB) {
	t.Helper()
	rollbackDriverOnce.Do(func() {
		probe, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			rollbackDriverErr = fmt.Errorf("open probe handle for the sqlite driver: %w", err)
			return
		}
		base := probe.Driver()
		_ = probe.Close()
		sql.Register(rollbackDriverName, rollbackFailDriver{base: base})
	})
	if rollbackDriverErr != nil {
		t.Fatalf("register injecting driver: %v", rollbackDriverErr)
	}
}

// rollbackFailDriver wraps the real driver so every connection it opens routes
// its statements past rollbackInject.
type rollbackFailDriver struct{ base driver.Driver }

func (d rollbackFailDriver) Open(dsn string) (driver.Conn, error) {
	c, err := d.base.Open(dsn)
	if err != nil {
		return nil, err
	}
	return &rollbackFailConn{base: c}, nil
}

// rollbackFailConn is one wrapped connection.
//
// broken is the "the connection is gone" latch of the interrupt mode: once set,
// no call is forwarded to the base connection again, so the base connection is
// closed exactly once — by database/sql, when it retires the connection — with
// the migration transaction still open.
type rollbackFailConn struct {
	base   driver.Conn
	broken atomic.Bool
	closed atomic.Bool
}

// intercept is the injection point every statement passes through.
func (c *rollbackFailConn) intercept(query string) error {
	if c.broken.Load() {
		return driver.ErrBadConn
	}
	mode, fail := rollbackInject.shouldFail(query)
	if !fail {
		return nil
	}
	if mode == rollbackModeInterrupt {
		c.broken.Store(true)
		return driver.ErrBadConn
	}
	return rollbackErrInjected
}

func (c *rollbackFailConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.intercept(query); err != nil {
		return nil, err
	}
	execer, ok := c.base.(driver.ExecerContext)
	if !ok {
		// database/sql falls back to the prepared-statement path, which is
		// wrapped as well.
		return nil, driver.ErrSkip
	}
	return execer.ExecContext(ctx, query, args)
}

func (c *rollbackFailConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.intercept(query); err != nil {
		return nil, err
	}
	queryer, ok := c.base.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return queryer.QueryContext(ctx, query, args)
}

func (c *rollbackFailConn) Prepare(query string) (driver.Stmt, error) {
	if c.broken.Load() {
		return nil, driver.ErrBadConn
	}
	st, err := c.base.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &rollbackFailStmt{conn: c, base: st, query: query}, nil
}

func (c *rollbackFailConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.broken.Load() {
		return nil, driver.ErrBadConn
	}
	preparer, ok := c.base.(driver.ConnPrepareContext)
	if !ok {
		return c.Prepare(query)
	}
	st, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &rollbackFailStmt{conn: c, base: st, query: query}, nil
}

// Begin exists because driver.Conn requires it; database/sql uses BeginTx.
func (c *rollbackFailConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *rollbackFailConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.broken.Load() {
		return nil, driver.ErrBadConn
	}
	beginner, ok := c.base.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("rollback test: base driver does not implement driver.ConnBeginTx")
	}
	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &rollbackFailTx{conn: c, base: tx}, nil
}

// IsValid lets database/sql drop an interrupted connection instead of pooling it.
func (c *rollbackFailConn) IsValid() bool { return !c.broken.Load() }

// Close closes the base connection at most once. The interrupt mode never closes
// it itself, precisely so that this — database/sql retiring the connection — is
// what ends the open transaction.
func (c *rollbackFailConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.base.Close()
}

// rollbackFailStmt wraps a prepared statement so the injection also covers the
// path database/sql takes when a driver offers no ExecerContext/QueryerContext.
type rollbackFailStmt struct {
	conn  *rollbackFailConn
	base  driver.Stmt
	query string
}

func (s *rollbackFailStmt) Close() error  { return s.base.Close() }
func (s *rollbackFailStmt) NumInput() int { return s.base.NumInput() }

// Exec and Query are the pre-context fallbacks; database/sql only reaches them
// when the base statement offers no context variant.
func (s *rollbackFailStmt) Exec(args []driver.Value) (driver.Result, error) {
	if err := s.conn.intercept(s.query); err != nil {
		return nil, err
	}
	return s.base.Exec(args)
}

func (s *rollbackFailStmt) Query(args []driver.Value) (driver.Rows, error) {
	if err := s.conn.intercept(s.query); err != nil {
		return nil, err
	}
	return s.base.Query(args)
}

func (s *rollbackFailStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.conn.intercept(s.query); err != nil {
		return nil, err
	}
	execer, ok := s.base.(driver.StmtExecContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return execer.ExecContext(ctx, args)
}

func (s *rollbackFailStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.conn.intercept(s.query); err != nil {
		return nil, err
	}
	queryer, ok := s.base.(driver.StmtQueryContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return queryer.QueryContext(ctx, args)
}

// rollbackCommitToken is the synthetic statement text the COMMIT of M18 is
// matched by. database/sql commits through the driver.Tx interface, so no query
// text passes ExecContext for it; feeding this token to the same injection makes
// the commit a failure point like any other. No real statement can match it:
// the M18 matcher compares for equality, and every injectable statement of
// M9..M17 is longer than the token.
const rollbackCommitToken = "COMMIT"

// rollbackFailTx refuses to commit or roll back on an interrupted connection, so
// the transaction is ended by the connection closing and not by a ROLLBACK.
type rollbackFailTx struct {
	conn *rollbackFailConn
	base driver.Tx
}

// Commit is both the M18 failure point and the ordinary commit path.
func (tx *rollbackFailTx) Commit() error {
	if tx.conn.broken.Load() {
		return driver.ErrBadConn
	}
	mode, fail := rollbackInject.shouldFail(rollbackCommitToken)
	switch {
	case !fail:
		return tx.base.Commit()

	case mode == rollbackModeInterrupt:
		// The crash lands exactly on the commit boundary: nothing reaches the
		// database file, the connection is declared dead, and database/sql closes
		// it with the transaction still open (requirement 15.18).
		tx.conn.broken.Store(true)
		return driver.ErrBadConn

	default:
		// A COMMIT that fails takes its transaction down with it — SQLite does
		// not leave a half-committed transaction open — so the base transaction
		// is rolled back before the injected error is reported. Returning the
		// error without rolling back would model nothing real and would hand a
		// connection still holding the write lock back to the pool.
		_ = tx.base.Rollback()
		return rollbackErrInjected
	}
}

func (tx *rollbackFailTx) Rollback() error {
	if tx.conn.broken.Load() {
		return driver.ErrBadConn
	}
	return tx.base.Rollback()
}

// ---------------------------------------------------------------------------
// Failure points
// ---------------------------------------------------------------------------

// rollbackFailPoint is one class of migration statement: how to recognize it,
// how many of them the sequence contains for a given fixture, and what Migrate
// must report when one of them fails.
type rollbackFailPoint struct {
	name string
	// key names the class in the enumeration's subtest names: short, unique and
	// free of the spaces, quotes and slashes name carries.
	key   string
	stage migrationStage

	// tableFromSQL: the reported Table is the first quoted identifier of the
	// failing statement, with the migration suffix stripped.
	tableFromSQL bool

	// tableAt: the reported Table for the two M9 classes, whose statements carry
	// the table as a bind parameter or not at all. M9 walks migrationTables in
	// order, so the index within the class identifies the table.
	tableAt func(f testutil.V1Fixture, skip int) string

	// sqlInError: the error message must quote the failing statement verbatim.
	// Set for the index class, the one class whose MigrationError carries no
	// table — the table it acts on is inside the statement text instead.
	sqlInError bool

	match func(query string) bool
	count func(f testutil.V1Fixture) int
}

// rollbackAllTables is the statement count of the classes that run once per
// table of requirement 5.4 regardless of what the old database contained.
func rollbackAllTables(testutil.V1Fixture) int { return len(migrationTables) }

// rollbackPresentTables is the statement count of the copy class: only tables
// that exist in the old database are copied (requirement 5.12).
func rollbackPresentTables(f testutil.V1Fixture) int {
	n := 0
	for _, t := range migrationTables {
		if f.Has(t) {
			n++
		}
	}
	return n
}

// rollbackPresentTableAt returns the skip-th table that exists in the old
// database, in migrationTables order. M9 counts the existing tables in that same
// order, so the skip-th pre-migration count statement belongs to this table.
func rollbackPresentTableAt(f testutil.V1Fixture, skip int) string {
	seen := 0
	for _, t := range migrationTables {
		if !f.Has(t) {
			continue
		}
		if seen == skip {
			return t
		}
		seen++
	}
	return ""
}

// rollbackFailPoints enumerates the injectable statement classes of M9..M18, in
// execution order. Between them they cover every statement the migration issues
// inside its transaction, and all eight migration stages that can surface as a
// MigrationError.
//
// Index 0 is the fallback of the property body, so it has to be a class that runs
// for all seven tables of requirement 5.4 no matter what the old database
// contains — the existence probe is exactly that.
var rollbackFailPoints = []rollbackFailPoint{
	{
		name:    "M9 SELECT 1 FROM sqlite_master (existence probe)",
		key:     "M9_probe",
		stage:   stageRowCount,
		tableAt: func(_ testutil.V1Fixture, skip int) string { return migrationTables[skip] },
		match:   func(q string) bool { return strings.Contains(q, "FROM sqlite_master") },
		count:   rollbackAllTables,
	},
	{
		name:    `M9 SELECT COUNT(*) FROM "<t>" (pre-migration count)`,
		key:     "M9_count",
		stage:   stageRowCount,
		tableAt: rollbackPresentTableAt,
		match: func(q string) bool {
			return strings.Contains(q, `SELECT COUNT(*) FROM "`) && !strings.Contains(q, migrationTableSuffix)
		},
		count: rollbackPresentTables,
	},
	{
		name:         `M10 CREATE TABLE "<t>__v2"`,
		key:          "M10_create",
		stage:        stageCreate,
		tableFromSQL: true,
		match: func(q string) bool {
			return strings.Contains(q, `CREATE TABLE "`) && strings.Contains(q, migrationTableSuffix)
		},
		count: rollbackAllTables,
	},
	{
		name:         `M11 INSERT INTO "<t>__v2"`,
		key:          "M11_copy",
		stage:        stageCopy,
		tableFromSQL: true,
		match:        func(q string) bool { return strings.Contains(q, `INSERT INTO "`) },
		count:        rollbackPresentTables,
	},
	{
		name:         `M12 SELECT COUNT(*) FROM "<t>__v2"`,
		key:          "M12_count",
		stage:        stageRowCount,
		tableFromSQL: true,
		match: func(q string) bool {
			return strings.Contains(q, `SELECT COUNT(*) FROM "`) && strings.Contains(q, migrationTableSuffix)
		},
		count: rollbackAllTables,
	},
	{
		name:         `M13 DROP TABLE "<t>"`,
		key:          "M13_drop",
		stage:        stageDrop,
		tableFromSQL: true,
		match:        func(q string) bool { return strings.Contains(q, `DROP TABLE IF EXISTS "`) },
		count:        rollbackAllTables,
	},
	{
		name:         `M14 ALTER TABLE "<t>__v2" RENAME`,
		key:          "M14_rename",
		stage:        stageRename,
		tableFromSQL: true,
		match: func(q string) bool {
			return strings.Contains(q, `ALTER TABLE "`) && strings.Contains(q, "RENAME TO")
		},
		count: rollbackAllTables,
	},
	{
		name:       "M15 CREATE INDEX",
		key:        "M15_index",
		stage:      stageIndex,
		sqlInError: true,
		match:      func(q string) bool { return strings.Contains(q, `INDEX "`) },
		count:      func(testutil.V1Fixture) int { return len(targetIndexes) },
	},
	{
		name:  "M16 PRAGMA foreign_key_check",
		key:   "M16_fk_check",
		stage: stageFKCheck,
		match: func(q string) bool { return strings.Contains(q, "PRAGMA foreign_key_check") },
		count: func(testutil.V1Fixture) int { return 1 },
	},
	{
		name:  "M17 PRAGMA user_version write",
		key:   "M17_version",
		stage: stageVersion,
		match: func(q string) bool { return strings.Contains(q, "PRAGMA user_version =") },
		count: func(testutil.V1Fixture) int { return 1 },
	},
	{
		// The commit boundary of requirement 15.18: the last moment at which the
		// database file must still show nothing of the migration.
		name:  "M18 COMMIT",
		key:   "M18_commit",
		stage: stageVersion,
		match: func(q string) bool { return q == rollbackCommitToken },
		count: func(testutil.V1Fixture) int { return 1 },
	},
}

// rollbackMaxSkip is the largest per-class statement index the generator draws.
// The biggest class has one statement per table of requirement 5.4.
var rollbackMaxSkip = len(migrationTables) - 1

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// rollbackOpenDB opens a pool through the injecting driver and wraps it in a
// *DB. db.New cannot be used because it hard-codes the "sqlite" driver name; the
// struct is assembled here instead, with the checkpoint goroutine left unstarted
// and its done channel pre-closed so DB.Close stays a no-op wait.
func rollbackOpenDB(t *testing.T, cfg *config.Config) *DB {
	t.Helper()
	rollbackRegisterDriver(t)

	sqlDB, err := sql.Open(rollbackDriverName, cfg.DSN())
	if err != nil {
		t.Fatalf("open database through the injecting driver: %v", err)
	}
	// Match what db.New leaves behind: WAL is a persistent header setting, so the
	// reopened production handle of the interrupt mode sees the same journal mode.
	var journalMode string
	if err := sqlDB.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil {
		_ = sqlDB.Close()
		t.Fatalf("set journal_mode=WAL: %v", err)
	}

	done := make(chan struct{})
	close(done)
	return &DB{
		db:             sqlDB,
		checkpointStop: make(chan struct{}),
		checkpointDone: done,
	}
}

// rollbackFirstQuoted returns the first double-quoted identifier of a statement,
// which for every injectable statement is the table or index it acts on.
func rollbackFirstQuoted(query string) string {
	start := strings.Index(query, `"`)
	if start < 0 {
		return ""
	}
	rest := query[start+1:]
	end := strings.Index(rest, `"`)
	if end < 0 {
		return ""
	}
	return rest[:end]
}

// rollbackTableOfSQL returns the logical table name a failing statement belongs
// to: the first quoted identifier with the migration suffix stripped.
func rollbackTableOfSQL(query string) string {
	return strings.TrimSuffix(rollbackFirstQuoted(query), migrationTableSuffix)
}

// rollbackTargetIndexNames are the index names M15 creates, derived from the
// single definition in schema.go.
var rollbackTargetIndexNames = func() map[string]bool {
	names := make(map[string]bool, len(targetIndexes))
	for _, stmt := range targetIndexes {
		names[rollbackFirstQuoted(stmt)] = true
	}
	return names
}()

// rollbackLeftovers returns the schema objects a rolled back migration must not
// have left behind: any "<t>__v2" table and any index of the target schema. The
// seven-table snapshot cannot see these, yet a half-applied migration would.
func rollbackLeftovers(t testing.TB, sqlDB *sql.DB) []string {
	t.Helper()
	rows, err := sqlDB.Query(`SELECT type, name FROM sqlite_master`)
	if err != nil {
		t.Fatalf("read sqlite_master: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var leftovers []string
	for rows.Next() {
		var objType, name string
		if err := rows.Scan(&objType, &name); err != nil {
			t.Fatalf("scan sqlite_master row: %v", err)
		}
		if strings.HasSuffix(name, migrationTableSuffix) || rollbackTargetIndexNames[name] {
			leftovers = append(leftovers, objType+" "+name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate sqlite_master: %v", err)
	}
	sort.Strings(leftovers)
	return leftovers
}

// rollbackLogLine returns the rollback error line of requirement 14.10.
func rollbackLogLine(logs *testutil.LogBuffer) (string, bool) {
	for _, entry := range logs.Errors() {
		if strings.Contains(entry, "migration rolled back") {
			return entry, true
		}
	}
	return "", false
}

// rollbackSchemaVersionNote is the explanation requirement 14.10 requires in the
// rollback log line, spelled out here rather than taken from the production
// constant so the assertion pins the wording.
const rollbackSchemaVersionNote = "Schema_Version kept at its pre-migration value"

// ---------------------------------------------------------------------------
// Credentials on the rollback path
// ---------------------------------------------------------------------------

// rollbackRowSecretCount is how many credential samples one scenario plants into
// the legacy rows (on top of the four of the configuration).
const rollbackRowSecretCount = 4

// rollbackSecrets is the credential material of one scenario. Config holds the
// four credential fields of the configuration in the order app_secret,
// verification_token, encrypt_key, upload_token. Rows holds the samples
// testutil.V1PlantSecrets writes into the legacy rows. All eight come from eight
// consecutive testutil.GenSecret draws, so their alphabets are pairwise disjoint
// (secretVariants is 22 and no test of this package runs in parallel). A leak
// report's "secret #i" therefore names its surface: 0..3 config, 4..7 rows.
type rollbackSecrets struct {
	Config [4]string
	Rows   [rollbackRowSecretCount]string
}

// all returns every sample, config first, the order the leak report indexes.
func (s rollbackSecrets) all() []string {
	out := make([]string, 0, len(s.Config)+len(s.Rows))
	out = append(out, s.Config[:]...)
	return append(out, s.Rows[:]...)
}

// rollbackGenSecrets generates one scenario's rollbackSecrets.
func rollbackGenSecrets() gopter.Gen {
	secret := testutil.GenSecret()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		var s rollbackSecrets
		for i := range s.Config {
			s.Config[i] = rollbackDrawSecret(secret, params)
		}
		for i := range s.Rows {
			s.Rows[i] = rollbackDrawSecret(secret, params)
		}
		return gopter.NewGenResult(s, gopter.NoShrinker)
	}
}

// rollbackDrawSecret draws one sample. A failed draw yields "", which the
// anti-vacuity guard of rollbackSecretLeaks rejects: a blank sample would be
// skipped by the window search and pass for the wrong reason.
func rollbackDrawSecret(g gopter.Gen, params *gopter.GenParameters) string {
	value, ok := g(params).Retrieve()
	if !ok {
		return ""
	}
	s, _ := value.(string)
	return s
}

// rollbackSecretSeed fixes the RNG of the deterministic example's draw.
const rollbackSecretSeed = 0x2027

// rollbackDrawSecrets draws one rollbackSecrets outside a property run.
func rollbackDrawSecrets(t *testing.T) rollbackSecrets {
	t.Helper()
	params := gopter.DefaultGenParameters()
	params.Rng = rand.New(rand.NewSource(rollbackSecretSeed))
	value, ok := rollbackGenSecrets()(params).Retrieve()
	if !ok {
		t.Fatal("draw credential samples: generator yielded no value")
	}
	return value.(rollbackSecrets)
}

// rollbackUploadURL is the upload endpoint of the scenario's configuration.
// upload_token is only accepted together with an upload_url (requirement 2.5);
// the URL itself is not a credential.
const rollbackUploadURL = "https://upload.rollback.invalid/html"

// rollbackSecretConfig is newTestConfig with every credential field set: the
// same minimal legacy configuration and a fresh data_dir, but app_secret,
// verification_token, encrypt_key and upload_token carry creds (upload_url is
// set so upload_token is accepted).
//
// Anti-vacuity: the loaded configuration must Reveal exactly creds, or the scan
// of the rollback texts could pass because the credentials never reached the
// config in the first place. Only lengths are printed on mismatch.
func rollbackSecretConfig(t *testing.T, creds [4]string) *config.Config {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"platform":           "feishu",
		"default_lang":       "zh",
		"data_dir":           filepath.ToSlash(t.TempDir()),
		"mail_domain":        "example.com",
		"app_id":             "a",
		"app_secret":         creds[0],
		"verification_token": creds[1],
		"encrypt_key":        creds[2],
		"upload_url":         rollbackUploadURL,
		"upload_token":       creds[3],
	})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	apps := cfg.Apps()
	if len(apps) != 1 {
		t.Fatalf("the credential config yields %d Apps, want 1", len(apps))
	}
	got := [4]string{
		apps[0].AppSecret.Reveal(),
		apps[0].VerificationToken.Reveal(),
		apps[0].EncryptKey.Reveal(),
		apps[0].UploadToken.Reveal(),
	}
	if got != creds {
		t.Fatalf("the loaded config does not hold the credential samples: lengths %v, want %v",
			rollbackLengths(got[:]), rollbackLengths(creds[:]))
	}
	return cfg
}

// rollbackLengths reports credential lengths, the only property of the values a
// failure message needs.
func rollbackLengths(secrets []string) []int {
	out := make([]int, len(secrets))
	for i, s := range secrets {
		out[i] = len(s)
	}
	return out
}

// rollbackRowsCarrying counts the rows of snap that hold every one of secrets.
// It is the anti-vacuity check of the row surface: after ApplyV1Fixture the
// count must equal what V1PlantSecrets reported, which proves the samples are in
// the database the migration reads. v1EncodeValue renders TEXT with
// strconv.Quote, and a GenSecret sample is printable ASCII without '"' or '\\',
// so a stored sample appears in the encoded row verbatim.
func rollbackRowsCarrying(snap testutil.Snapshot, secrets []string) int {
	n := 0
	for _, tbl := range snap.Tables {
		for _, row := range tbl.Rows {
			carries := true
			for _, s := range secrets {
				if !strings.Contains(row, s) {
					carries = false
					break
				}
			}
			if carries {
				n++
			}
		}
	}
	return n
}

// rollbackErrorChain returns the text of err and of every error it wraps,
// depth first, following both Unwrap() error and Unwrap() []error. A cause's text
// is normally a substring of its wrapper's, but a wrapper is free to render its
// cause differently (or not at all), and a caller holding the unwrapped value
// can print it on its own. So each link is its own scanned surface.
func rollbackErrorChain(err error) []string {
	var links []string
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		links = append(links, fmt.Sprintf("%T: %s", e, e.Error()))
		switch u := e.(type) {
		case interface{ Unwrap() []error }:
			for _, cause := range u.Unwrap() {
				walk(cause)
			}
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		}
	}
	walk(err)
	return links
}

// rollbackLeakRecorder is a testing.TB whose Errorf records instead of failing.
// It lets the property hand the verdict of the real, exported
// testutil.AssertNoSecretSubstring back to gopter as a counterexample (a failure
// string), instead of failing the test outside the property's reporting.
// Everything else goes to the embedded TB.
type rollbackLeakRecorder struct {
	testing.TB
	reports []string
}

func (r *rollbackLeakRecorder) Errorf(format string, args ...any) {
	r.reports = append(r.reports, fmt.Sprintf(format, args...))
}

// rollbackSecretLeaks applies the requirement 14.4 window judgement to every
// text the rollback path produced. It scans each link of err's chain (see
// rollbackErrorChain) and logOutput, the log captured from the call to Migrate
// to the end of the scenario. It returns "" when no window of any secret
// occurs, and otherwise AssertNoSecretSubstring's reports, one per leaking
// secret, labelled with their surface.
//
// The anti-vacuity guards come first. A nil error, a scanned log that does not
// contain the rollback line, or a sample shorter than the window would let the
// scan pass without judging anything, so each one fails.
func rollbackSecretLeaks(t testing.TB, err error, rollbackLine, logOutput string, secrets []string) string {
	t.Helper()
	switch {
	case err == nil:
		return "credential scan: no error to scan"
	case rollbackLine == "" || !strings.Contains(logOutput, rollbackLine):
		return "credential scan: the scanned log output does not contain the rollback line"
	}
	for i, s := range secrets {
		if len(s) < testutil.SecretWindowLen {
			return fmt.Sprintf("credential scan: sample #%d is %d byte(s), shorter than the %d-byte window",
				i, len(s), testutil.SecretWindowLen)
		}
	}

	type surface struct{ label, text string }
	var surfaces []surface
	for i, link := range rollbackErrorChain(err) {
		surfaces = append(surfaces, surface{fmt.Sprintf("error chain link #%d", i), link})
	}
	surfaces = append(surfaces, surface{"captured log output", logOutput})

	var leaks []string
	for _, s := range surfaces {
		rec := &rollbackLeakRecorder{TB: t}
		testutil.AssertNoSecretSubstring(rec, s.text, secrets...)
		for _, report := range rec.reports {
			leaks = append(leaks, "credential material in the "+s.label+": "+report)
		}
	}
	return strings.Join(leaks, "\n")
}

// rollbackMinPlantedSamples is the least number of property samples whose legacy
// rows must carry planted credentials. A sample has none only when all four
// carrier tables (broadcast_job and the three block tables) are absent or empty.
// Under GenV1Fixture that happens in about 12% of samples: half of the samples
// have an empty existence mask, and for the other half a mask of k uniform in 1..7
// removes all four in 1.6/7 of cases. So about 88 of 100 samples carry rows, and
// a floor of half the run is far from flaky while still catching a generator that
// stopped producing carrier rows.
const rollbackMinPlantedSamples = rollbackMinSuccessfulTests / 2

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestMigrateRollbackAtomicityProperty is Property 8.
//
// For any v1 fixture, any statement of M9..M18 (the COMMIT included) and either
// failure mode:
// Migrate returns a non-nil error; the reported stage and table name the
// statement that failed; the rollback log line carries the reason category, the
// table and the note that Schema_Version is unchanged; and afterwards
// `user_version`, the structure of the seven tables and every row are exactly
// what they were before, with no "__v2" table and no target index left behind.
//
// The interrupt mode additionally reopens the database through the production
// path and asserts the same equality there, then that a fresh Migrate completes
// successfully (requirement 15.18).
//
// Every sample also carries eight credential samples (four in the config, four
// planted in the legacy rows, see the file comment), and no 8-byte window of any
// of them may occur in the error chain or in the log output captured from
// Migrate to the end of the sample (requirements 14.4, 2.27).
//
// The test runs those checks (rollbackCheckScenario) twice over: on the
// property's 100 random samples, then on the table-driven enumeration of
// subtest every_combination, one scenario per (statement class, failure mode)
// combination. Its last assertion is that the run reached all 22 combinations,
// and it fails naming every one it did not (requirements 2.47, 3.35; see
// "Every combination, every run" in the file comment).
//
// Validates: Requirements 5.6, 5.16, 13.6, 14.10
//
// Feature: multi-app-support, Property 8: 对于任意 v1 数据库夹具与任意注入失败点（迁移语句序列中的任意一个下标），Migrate 返回非 nil 错误，且事后数据库的 user_version、七张表的结构与逐行内容与迁移前的快照完全相等；错误信息包含失败表名与失败阶段（建表 / 复制 / 删除 / 重命名 / 索引 / 外键检查 / 行数比较）；错误日志包含原因类别、涉及表名与「Schema_Version 保持为迁移前值」的说明。
func TestMigrateRollbackAtomicityProperty(t *testing.T) {
	combos := rollbackCheckCombinations(t)

	logs := testutil.CaptureLogs(t)
	sampled := map[string]int{}
	plantedSamples := 0

	properties := gopter.NewProperties(rollbackParams())

	properties.Property("an injected migration failure leaves the database exactly as it was", prop.ForAll(
		func(fixture testutil.V1Fixture, pointIdx, skip, modeIdx int, secrets rollbackSecrets) string {
			point := rollbackFailPoints[pointIdx]
			if point.count(fixture) == 0 {
				// Two classes can come out empty — the pre-migration count of M9
				// and the copy of M11 only touch tables that exist in the old
				// database, and the existence mask may have removed all seven
				// (requirements 5.9, 5.12). Fall back to index 0, the existence
				// probe, which runs once per table either way.
				point = rollbackFailPoints[0]
			}
			skip %= point.count(fixture)
			mode := rollbackFailModes[modeIdx]

			out, failure := rollbackCheckScenario(t, logs, fixture, point, skip, mode, secrets)
			if out.planted > 0 {
				plantedSamples++
			}
			if out.combo != "" {
				sampled[out.combo]++
			}
			return failure
		},
		testutil.GenV1Fixture(),
		gen.IntRange(0, len(rollbackFailPoints)-1),
		gen.IntRange(0, rollbackMaxSkip),
		gen.IntRange(0, len(rollbackFailModes)-1),
		rollbackGenSecrets(),
	))

	properties.TestingRun(t)

	// Anti-vacuity of the row surface over the whole run: the property must have
	// scanned a good share of samples whose legacy rows really carried credentials.
	// Checked only on a passing run, where every sample reached the scan.
	if !t.Failed() && plantedSamples < rollbackMinPlantedSamples {
		t.Fatalf("only %d sample(s) planted credentials into the legacy rows, want at least %d",
			plantedSamples, rollbackMinPlantedSamples)
	}
	t.Logf("samples whose legacy rows carried planted credentials: %d", plantedSamples)

	// The table-driven half: every combination, deterministically.
	enumerated := map[string]int{}
	ran := 0
	t.Run("every_combination", func(t *testing.T) {
		ran = rollbackEnumerate(t, logs, enumerated)
	})

	// Requirement 2.47: every (statement class, failure mode) combination was
	// reached by this run — injected, and Migrate failed on it. Asserted even
	// after a falsified property or a failed subtest, so a failing run still
	// names the combinations it never exercised.
	if missing := rollbackMissing(combos, sampled, enumerated); len(missing) > 0 {
		hint := ""
		if ran < len(combos) {
			hint = fmt.Sprintf(" (only %d of the %d enumeration subtests ran; a -run filter deselects combinations)",
				ran, len(combos))
		}
		t.Fatalf("this run reached %d of the %d (statement class x failure mode) combinations%s; never reached:\n\t%s",
			len(combos)-len(missing), len(combos), hint, strings.Join(missing, "\n\t"))
	}
	t.Logf("combinations reached: %d/%d (random sampling alone: %d/%d over %d samples)",
		len(combos), len(combos),
		len(combos)-len(rollbackMissing(combos, sampled)), len(combos), rollbackMinSuccessfulTests)
}

// rollbackOutcome is what one scenario contributes to the run-level tallies of
// TestMigrateRollbackAtomicityProperty. planted is the number of legacy rows
// carrying the planted credentials, set once that number has been verified
// against the database. combo is the scenario's (statement class, failure mode)
// combination, set once the injection fired and Migrate failed on it — the
// point from which a combination counts as reached.
type rollbackOutcome struct {
	planted int
	combo   string
}

// rollbackCheckScenario runs one scenario of Property 8 — fixture, the skip-th
// statement of class point failing in mode, credential samples secrets — and
// checks everything the property asserts. It returns "" when the scenario holds
// and the falsifying message otherwise; the outcome is returned on every path.
// The property and the enumeration both call it, so the two halves of the test
// judge their scenarios identically.
func rollbackCheckScenario(t *testing.T, logs *testutil.LogBuffer, fixture testutil.V1Fixture,
	point rollbackFailPoint, skip int, mode rollbackFailMode, secrets rollbackSecrets) (rollbackOutcome, string) {
	ctx := context.Background()
	var out rollbackOutcome
	sample := fmt.Sprintf("point=%s#%d mode=%s absent=%v", point.name, skip, mode, fixture.Absent)

	// New/rollbackOpenDB create no tables, so the fixture owns the whole
	// v1 schema. newTestDB is deliberately not used: it migrates, which
	// would leave no v1 database to migrate from. The config carries the
	// four credential samples, the fixture rows the other four; planting
	// appends only, so neither the existence mask nor any row count moves.
	cfg := rollbackSecretConfig(t, secrets.Config)
	d := rollbackOpenDB(t, cfg)
	defer func() { _ = d.Close() }()

	fixture, planted := testutil.V1PlantSecrets(fixture, secrets.Rows[:]...)
	testutil.ApplyV1Fixture(t, d.db, fixture)

	before := testutil.SnapshotAllTables(t, d.db)
	if before.UserVersion != 0 {
		return out, rollbackFailf("%s: v1 fixture starts at user_version %d, want 0", sample, before.UserVersion)
	}
	if got := rollbackRowsCarrying(before, secrets.Rows[:]); got != planted {
		return out, rollbackFailf("%s: %d row(s) of the v1 database carry the planted credentials, want %d",
			sample, got, planted)
	}
	out.planted = planted

	logs.Reset()
	rollbackInject.arm(point.match, skip, mode)
	_, err := NewMigrator(d).Migrate(ctx)
	fired, firedSQL := rollbackInject.disarm()

	if !fired {
		return out, rollbackFailf("%s: no statement of this class was executed, so nothing was injected", sample)
	}
	if err == nil {
		return out, rollbackFailf("%s: Migrate succeeded even though %q failed", sample, firedSQL)
	}
	out.combo = rollbackCombo(point, mode)

	wantTable := ""
	switch {
	case point.tableFromSQL:
		wantTable = rollbackTableOfSQL(firedSQL)
		if wantTable == "" {
			return out, rollbackFailf("%s: cannot derive the failing table from %q", sample, firedSQL)
		}
	case point.tableAt != nil:
		wantTable = point.tableAt(fixture, skip)
		if wantTable == "" {
			return out, rollbackFailf("%s: cannot derive the failing table of statement #%d of this class", sample, skip)
		}
	}

	// --- the error names the stage and the table (requirements 5.6, 13.6) ---
	// Both modes. The interrupt mode used to be excused from this: the
	// dead connection makes M0's pragma restore fail too, and M0 then
	// OVERWROTE the *MigrationError with the restore error, so only the log
	// line still named the stage and table. Requirement 2.4 makes M0 wrap
	// both errors instead, so the returned error must carry them here too.
	var migErr *MigrationError
	if !errors.As(err, &migErr) {
		return out, rollbackFailf("%s: error %v is not a *MigrationError", sample, err)
	}
	if migErr.Stage != point.stage {
		return out, rollbackFailf("%s: MigrationError.Stage = %q, want %q", sample, migErr.Stage, point.stage)
	}
	if migErr.Table != wantTable {
		return out, rollbackFailf("%s: MigrationError.Table = %q, want %q", sample, migErr.Table, wantTable)
	}
	if mode == rollbackModeError && !errors.Is(err, rollbackErrInjected) {
		return out, rollbackFailf("%s: error %v does not unwrap to the injected cause", sample, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, string(point.stage)) {
		return out, rollbackFailf("%s: error message %q does not name the failing stage %q", sample, msg, point.stage)
	}
	if wantTable != "" && !strings.Contains(msg, wantTable) {
		return out, rollbackFailf("%s: error message %q does not name the failing table %q", sample, msg, wantTable)
	}
	if point.sqlInError && !strings.Contains(msg, firedSQL) {
		// The index class reports no table of its own, so the failing
		// statement — which names the table it indexes — has to be in
		// the message instead (requirements 5.6, 13.6).
		return out, rollbackFailf("%s: error message %q does not quote the failing statement %q", sample, msg, firedSQL)
	}
	if mode == rollbackModeInterrupt {
		// Requirement 2.4: the text carries the MigrationError's own
		// rendering — "at stage <stage> on table <table>", whose two
		// fields were just compared exactly — AND, outside that rendering,
		// the reason the pragma restore on the dead connection failed
		// (requirement 5.18). Neither may replace the other.
		if !strings.Contains(msg, migErr.Error()) {
			return out, rollbackFailf("%s: error message %q does not carry the MigrationError text %q (stage and table)",
				sample, msg, migErr.Error())
		}
		if rest := strings.Replace(msg, migErr.Error(), "", 1); !strings.Contains(rest, "migration connection") {
			return out, rollbackFailf("%s: error message %q carries no migration-connection restore failure besides the MigrationError",
				sample, msg)
		}
		// F-108: both errors travel on ONE line. cmd/bot's main prints
		// the error once, as `fatal: %v`, so a line break here would
		// continue that entry on a physical line with no log prefix.
		if strings.ContainsAny(msg, "\r\n") {
			return out, rollbackFailf("%s: error message %q spans more than one line, so its `fatal:` entry would too",
				sample, msg)
		}
	}

	// --- the rollback log line (requirement 14.10) ---
	line, ok := rollbackLogLine(logs)
	if !ok {
		return out, rollbackFailf("%s: no rollback error line was logged; captured errors: %v", sample, logs.Errors())
	}
	if !strings.Contains(line, "reason="+rollbackStatementFailure) {
		return out, rollbackFailf("%s: rollback log line %q does not carry reason=%s", sample, line, rollbackStatementFailure)
	}
	if !strings.Contains(line, "stage="+string(point.stage)) {
		return out, rollbackFailf("%s: rollback log line %q does not carry stage=%s", sample, line, point.stage)
	}
	if wantTable != "" && !strings.Contains(line, "table="+wantTable) {
		return out, rollbackFailf("%s: rollback log line %q does not carry table=%s", sample, line, wantTable)
	}
	if !strings.Contains(line, rollbackSchemaVersionNote) {
		return out, rollbackFailf("%s: rollback log line %q does not state %q", sample, line, rollbackSchemaVersionNote)
	}

	// --- the database is untouched (requirements 5.6, 5.16) ---
	var (
		after     testutil.Snapshot
		leftovers []string
	)
	switch mode {
	case rollbackModeError:
		after = testutil.SnapshotAllTables(t, d.db)
		leftovers = rollbackLeftovers(t, d.db)
	case rollbackModeInterrupt:
		// Migrate already closed the pool (requirement 5.18); reopen
		// through the production path, which is what a restarted process
		// would do.
		_ = d.Close()
		reopened, err := New(cfg)
		if err != nil {
			t.Fatalf("reopen database after an interrupted migration: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		after = testutil.SnapshotAllTables(t, reopened.db)
		leftovers = rollbackLeftovers(t, reopened.db)

		// Requirement 15.18: the interrupted migration left a database a
		// later run can still migrate.
		retry, err := NewMigrator(reopened).Migrate(ctx)
		if err != nil {
			return out, rollbackFailf("%s: Migrate after reopening an interrupted database failed: %v", sample, err)
		}
		if !retry.Applied || retry.FromVersion != 0 || retry.ToVersion != SchemaVersionTarget {
			return out, rollbackFailf("%s: retry reported applied=%t %d -> %d, want true 0 -> %d",
				sample, retry.Applied, retry.FromVersion, retry.ToVersion, SchemaVersionTarget)
		}
		if got := testutil.SnapshotAllTables(t, reopened.db); got.UserVersion != SchemaVersionTarget {
			return out, rollbackFailf("%s: user_version after the retry = %d, want %d",
				sample, got.UserVersion, SchemaVersionTarget)
		}
	}

	if after.UserVersion != before.UserVersion {
		return out, rollbackFailf("%s: user_version moved from %d to %d; %s",
			sample, before.UserVersion, after.UserVersion, rollbackSchemaVersionNote)
	}
	if len(leftovers) > 0 {
		return out, rollbackFailf("%s: rolled back migration left %v behind", sample, leftovers)
	}
	if !before.Equal(after) {
		return out, rollbackFailf("%s: database differs from the pre-migration snapshot:\n%s",
			sample, before.Diff(after))
	}

	// --- no credential reaches the rollback path's texts (requirements 14.4, 2.27) ---
	// Last, so the scanned log holds everything the sample produced: the
	// rollback line and, in the interrupt mode, the pragma-restore lines,
	// the reopen and the retry.
	if leak := rollbackSecretLeaks(t, err, line, logs.Output(), secrets.all()); leak != "" {
		return out, rollbackFailf("%s: %s", sample, leak)
	}
	return out, ""
}

// ---------------------------------------------------------------------------
// Every combination, every run
// ---------------------------------------------------------------------------

// rollbackWantCombinations is the number of (statement class, failure mode)
// combinations requirement 2.47 names: eleven classes times two modes. The
// test fails if rollbackFailPoints x rollbackFailModes ever yields another
// number, so a class or a mode cannot quietly drop out (requirement 3.35
// forbids lowering the count); a class added on purpose updates this constant
// in the same change.
const rollbackWantCombinations = 22

// rollbackCombo names one (statement class, failure mode) combination.
func rollbackCombo(point rollbackFailPoint, mode rollbackFailMode) string {
	return point.name + " / " + mode.String()
}

// rollbackCheckCombinations returns every combination in enumeration order
// (class-major, as rollbackEnumerate runs them) after checking that there are
// exactly rollbackWantCombinations of them, and that both the combination
// names and the subtest keys are pairwise distinct — a duplicate would let two
// classes share one tally entry or one subtest name.
func rollbackCheckCombinations(t *testing.T) []string {
	t.Helper()
	var combos []string
	seenCombo := map[string]bool{}
	seenKey := map[string]bool{}
	for _, point := range rollbackFailPoints {
		if point.key == "" || seenKey[point.key] {
			t.Fatalf("statement class %q has an empty or duplicate key %q", point.name, point.key)
		}
		seenKey[point.key] = true
		for _, mode := range rollbackFailModes {
			combo := rollbackCombo(point, mode)
			if seenCombo[combo] {
				t.Fatalf("combination %q is listed twice", combo)
			}
			seenCombo[combo] = true
			combos = append(combos, combo)
		}
	}
	if len(combos) != rollbackWantCombinations {
		t.Fatalf("%d statement classes x %d failure modes = %d combinations, want %d",
			len(rollbackFailPoints), len(rollbackFailModes), len(combos), rollbackWantCombinations)
	}
	return combos
}

// rollbackMissing returns, in the order of combos, the combinations that none
// of the tallies counted as reached.
func rollbackMissing(combos []string, tallies ...map[string]int) []string {
	var missing []string
	for _, combo := range combos {
		reached := false
		for _, tally := range tallies {
			if tally[combo] > 0 {
				reached = true
				break
			}
		}
		if !reached {
			missing = append(missing, combo)
		}
	}
	return missing
}

// rollbackEnumSeed fixes the RNG the enumeration draws its fixtures and
// credential samples from, so every run enumerates the same scenarios.
const rollbackEnumSeed = 0x2028

// rollbackEnumMaxDraws bounds the search of rollbackDrawFullFixture. About half
// of GenV1Fixture's draws are full (half have an empty existence mask, and
// nearly all of those hold rows in all seven tables), so 22 fixtures take a few
// dozen draws; the bound only turns a generator that stopped producing full
// fixtures into a clear failure instead of an endless loop.
const rollbackEnumMaxDraws = 1000

// rollbackFullFixture reports whether every table of requirement 5.4 exists in
// f and holds at least one row. On such a fixture every class runs its full
// statement count (no fallback), the copies move real rows, and all four
// carrier tables of testutil.V1PlantSecrets take a planted credential.
func rollbackFullFixture(f testutil.V1Fixture) bool {
	for _, tbl := range migrationTables {
		if !f.Has(tbl) || f.RowCount(tbl) == 0 {
			return false
		}
	}
	return true
}

// rollbackDrawFullFixture draws from testutil.GenV1Fixture until a full fixture
// comes up. It is still a GenV1Fixture fixture — rows, spellings, orphans and
// all — only never one that would leave a class without a statement to fail.
func rollbackDrawFullFixture(t *testing.T, params *gopter.GenParameters) testutil.V1Fixture {
	t.Helper()
	fixtures := testutil.GenV1Fixture()
	for range rollbackEnumMaxDraws {
		value, ok := fixtures(params).Retrieve()
		if !ok {
			t.Fatal("draw v1 fixture: generator yielded no value")
		}
		if f := value.(testutil.V1Fixture); rollbackFullFixture(f) {
			return f
		}
	}
	t.Fatalf("no full v1 fixture in %d draws of GenV1Fixture", rollbackEnumMaxDraws)
	return testutil.V1Fixture{}
}

// rollbackEnumSkip picks the statement of its class an enumerated scenario
// fails, out of n: the last one in the error mode, the first one in the
// interrupt mode. Between the two modes every run therefore hits both ends of
// each multi-statement class, deterministically; the property covers the
// statements in between at random.
func rollbackEnumSkip(n int, mode rollbackFailMode) int {
	if mode == rollbackModeInterrupt {
		return 0
	}
	return n - 1
}

// rollbackEnumerate is the table-driven half of TestMigrateRollbackAtomicityProperty:
// one subtest per (statement class, failure mode) combination, each run through
// rollbackCheckScenario on its own full fixture and credential samples, drawn
// from rollbackEnumSeed. It records every combination a scenario reached in
// reached and returns how many subtests actually ran (a -run filter can
// deselect some).
//
// A subtest that passes has reached its combination: rollbackCheckScenario
// sets the outcome's combo before any check that could still fail, so a
// scenario cannot pass without it, and the point is passed in directly — the
// property's fallback to the existence probe does not exist here.
func rollbackEnumerate(t *testing.T, logs *testutil.LogBuffer, reached map[string]int) int {
	params := gopter.DefaultGenParameters()
	params.Rng = rand.New(rand.NewSource(rollbackEnumSeed))
	credentials := rollbackGenSecrets()

	ran := 0
	for _, point := range rollbackFailPoints {
		for _, mode := range rollbackFailModes {
			// Drawn outside t.Run, so a -run filter that selects one subtest does
			// not shift the scenarios of the others.
			fixture := rollbackDrawFullFixture(t, params)
			value, ok := credentials(params).Retrieve()
			if !ok {
				t.Fatal("draw credential samples: generator yielded no value")
			}
			secrets := value.(rollbackSecrets)

			t.Run(point.key+"_"+mode.String(), func(t *testing.T) {
				ran++
				n := point.count(fixture)
				if n == 0 {
					t.Fatalf("%s: the full fixture leaves this class no statement to fail", rollbackCombo(point, mode))
				}
				out, failure := rollbackCheckScenario(t, logs, fixture, point, rollbackEnumSkip(n, mode), mode, secrets)
				if out.combo != "" {
					reached[out.combo]++
				}
				if failure != "" {
					t.Fatal(failure)
				}
				if out.planted == 0 {
					t.Fatalf("%s: no legacy row of the full fixture carried a planted credential", rollbackCombo(point, mode))
				}
			})
		}
	}
	return ran
}

// ---------------------------------------------------------------------------
// A legacy row the target schema cannot accept
// ---------------------------------------------------------------------------

// TestMigrateRollbackUnmigratableLegacyRow is the non-injected counterweight to
// the property: here the statement that fails is a REAL one, failing for a real
// reason, on the production driver and with no wrapper in sight.
//
// v1 declared domain_user.lark_id merely NOT NULL, so a legacy database may hold
// an empty one; the target schema adds CHECK (length(lark_id) >= 1) (requirement
// 4.1), which makes such a row impossible to copy — the migration must fail and
// leave the database exactly as it was. testutil.GenV1Fixture deliberately never
// produces that row (every fixture it yields is one the migration is expected to
// carry over) and documents the case as belonging to this task, so the fixture is
// built by hand — in testutil.V1UnmigratableFixture, because cmd/bot's property
// 20 forces its migration rollback on the very same fixture.
//
// The assertions are the property's, on a fixed fixture: the copy stage and
// domain_user in the error, the reason category / table / Schema_Version note in
// the rollback log line, a database byte for byte what it was, including
// user_version 0 and no "__v2" leftovers, and no window of the eight credential
// samples (config + planted rows) in the error chain or the captured log.
//
// Validates: Requirements 5.6, 5.16, 13.6, 14.10
func TestMigrateRollbackUnmigratableLegacyRow(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	ctx := context.Background()
	secrets := rollbackDrawSecrets(t)

	d, err := New(rollbackSecretConfig(t, secrets.Config))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	// A legacy database whose second domain_user row carries the empty identity;
	// the other six tables hold rows too. The four row samples are planted into
	// the broadcast_job row and the three block rows.
	fixture, planted := testutil.V1PlantSecrets(testutil.V1UnmigratableFixture(), secrets.Rows[:]...)
	if planted == 0 {
		t.Fatal("V1PlantSecrets planted no credential into the unmigratable fixture")
	}
	testutil.ApplyV1Fixture(t, d.db, fixture)

	before := testutil.SnapshotAllTables(t, d.db)
	if before.UserVersion != 0 {
		t.Fatalf("v1 fixture starts at user_version %d, want 0", before.UserVersion)
	}
	if got := rollbackRowsCarrying(before, secrets.Rows[:]); got != planted {
		t.Fatalf("%d row(s) of the v1 database carry the planted credentials, want %d", got, planted)
	}

	logs.Reset()
	_, err = NewMigrator(d).Migrate(ctx)
	if err == nil {
		t.Fatal("Migrate succeeded even though domain_user holds a lark_id the target CHECK rejects")
	}

	// --- the error names the stage and the table (requirements 5.6, 13.6) ---
	var migErr *MigrationError
	if !errors.As(err, &migErr) {
		t.Fatalf("Migrate error %v is not a *MigrationError", err)
	}
	if migErr.Stage != stageCopy {
		t.Errorf("MigrationError.Stage = %q, want %q", migErr.Stage, stageCopy)
	}
	if migErr.Table != "domain_user" {
		t.Errorf("MigrationError.Table = %q, want %q", migErr.Table, "domain_user")
	}
	for _, want := range []string{string(stageCopy), "domain_user"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error message %q does not name %q", err.Error(), want)
		}
	}

	// --- the rollback log line (requirement 14.10) ---
	line, ok := rollbackLogLine(logs)
	if !ok {
		t.Fatalf("no rollback error line was logged; captured errors: %v", logs.Errors())
	}
	for _, want := range []string{
		"reason=" + rollbackStatementFailure,
		"stage=" + string(stageCopy),
		"table=domain_user",
		rollbackSchemaVersionNote,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("rollback log line %q does not carry %q", line, want)
		}
	}

	// --- the database is untouched (requirements 5.6, 5.16) ---
	if leftovers := rollbackLeftovers(t, d.db); len(leftovers) > 0 {
		t.Errorf("rolled back migration left %v behind", leftovers)
	}
	after := testutil.SnapshotAllTables(t, d.db)
	if after.UserVersion != 0 {
		t.Errorf("user_version = %d after the rollback, want 0; %s", after.UserVersion, rollbackSchemaVersionNote)
	}
	if !before.Equal(after) {
		t.Errorf("database differs from the pre-migration snapshot:\n%s", before.Diff(after))
	}

	// --- no credential reaches the rollback path's texts (requirements 14.4, 2.27) ---
	if leak := rollbackSecretLeaks(t, err, line, logs.Output(), secrets.all()); leak != "" {
		t.Errorf("%s", leak)
	}
}
