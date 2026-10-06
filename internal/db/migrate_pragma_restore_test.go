package db

// migrate_pragma_restore_test.go owns Property 22 of the multi-app-support
// design: a failed pragma restore on the migration connection must end startup
// and must never leave a connection with foreign key enforcement OFF in the
// pool.
//
// # What is under test
//
// M0 of the migration takes ONE dedicated connection out of the pool, turns
// foreign key enforcement off on it (M4/M5) and legacy_alter_table on (M6/M7),
// and runs the whole migration transaction there (requirement 5.5, decision D7).
// `sql.Conn.Close()` means "give this connection back to the pool", not "close
// it", so before the connection is released the pragmas have to be put back and
// read back. If that restore fails — the statement errors out, the read-back
// errors out, or the read-back says enforcement is still off — requirement 5.18
// demands all of:
//
//   - the physical connection is DISCARDED instead of pooled (decision D15),
//   - an error log names the reason,
//   - the connection pool is closed,
//   - `Migrate` returns an error, EVEN IF the migration transaction already
//     committed (the next start then skips the migration at M2, so the only cost
//     is one failed start).
//
// # How the failure is injected
//
// A `database/sql/driver` wrapper around the real SQLite driver watches the SQL
// text going past. The three statements of `restorePragmas` are literals in
// migrate.go, so they are matched exactly:
//
//	PRAGMA legacy_alter_table=OFF   → also the RESTORE PHASE LATCH: the migration
//	                                  itself only ever sets this pragma to ON, so
//	                                  the OFF form appears nowhere else
//	PRAGMA foreign_keys=ON         → only issued by the restore (M4 sets OFF)
//	PRAGMA foreign_keys            → issued twice: the read-back of M5 and the
//	                                  read-back of the restore; the latch tells
//	                                  them apart
//
// The four injection points of the design map onto those three statements: fail
// the first, fail the second, fail the read-back, or answer the read-back with a
// fabricated 0. The fifth generated value injects nothing, which is what pins the
// requirement that this failure surface changes nothing on the normal path.
//
// # The pre-transaction pragmas (remediation requirement 2.38)
//
// Three more injection points sit BEFORE the migration transaction, in the
// setAndVerifyPragma calls of M4/M5 (foreign_keys=OFF) and M6/M7
// (legacy_alter_table=ON): the PRAGMA statement returns an error, the read-back
// statement returns an error, or the read-back answers the opposite of what was
// set. A generated pragma dimension picks which of the two calls is hit. Their
// statements are matched verbatim as well:
//
//	PRAGMA foreign_keys=OFF         → M4, issued nowhere else
//	PRAGMA foreign_keys             → M5 when the restore latch is still open
//	PRAGMA legacy_alter_table=ON    → M6, issued nowhere else
//	PRAGMA legacy_alter_table       → M7, issued nowhere else
//
// All four run outside any transaction and before the restore latch, which is
// how the wrapper keeps M5 apart from the restore's read-back of the same text.
// Requirement 5.5 says such a failure must not open the migration transaction,
// so the wrapper counts BeginTx calls while armed: zero on these samples, and —
// as the positive control that the counter sees a transaction at all — exactly
// one on every other sample.
//
// # The process exit code
//
// Requirement 5.18 also ends in "the process exits non-zero". internal/db never
// exits the process — it returns the error, and cmd/bot's main turns any startup
// error into os.Exit(1) — so that clause is asserted where the exit happens:
// cmd/bot's TestOrdMigrationPragmaRestoreFailureExitsNonZero runs the REAL main
// in a child process whose SQLite connections make the restore statement fail,
// and judges the child's exit code (remediation requirement 2.34).
//
// # How the discard is actually proven
//
// Requirement 5.18 closes the pool, so after a failed restore no connection can
// be drawn from it at all — which makes "draw n connections and read
// foreign_keys" vacuous on the failure path. The property therefore proves the
// discard three ways instead:
//
//   - Every connection the pool could still hand out is asked, at the driver
//     level, whether its enforcement is off. That reads the wrapper's own
//     bookkeeping rather than issuing a query, because issuing a query would
//     itself be the use of a poisoned connection the requirement forbids.
//   - No statement at all reaches the migration connection after its restore
//     failed. This is a live probe, not a passive one: `DB.Close` performs a
//     final WAL checkpoint, and that checkpoint draws a connection from the pool
//     AFTER the discard — so a contaminated connection that had been pooled
//     instead of discarded would be handed straight back out and caught here.
//   - The physical connection is closed.
//
// The literal "draw n connections concurrently and read foreign_keys, always 1"
// assertion of the task then runs where it is meaningful: on the no-injection
// samples against the live pool (this is what proves the restore puts the
// migration connection back in the state the rest of the pool is in), and on the
// failure samples against a pool freshly opened on the same database file, which
// is what a restarted process would do.
//
// Every package-level identifier in this file carries the `prst` prefix (pragma
// restore) so it cannot collide with the other migration test files of this
// package.
//
// Validates: Requirements 5.5, 5.14, 5.18

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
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

// prstMinSuccessfulTests is the number of (fixture, body outcome, injection
// point, probe count) samples the property must survive. Task 6.9 requires at
// least 100.
const prstMinSuccessfulTests = 100

// prstParams returns the gopter parameters for this file.
func prstParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = prstMinSuccessfulTests
	return params
}

// prstFailf builds the non-empty string a gopter check function returns to
// falsify the property. The empty string means the property held for the sample.
func prstFailf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// The statements of restorePragmas and of M4, matched verbatim. Comparing the
// whole trimmed statement rather than a substring is what keeps
// "PRAGMA foreign_keys" (the read-back) apart from "PRAGMA foreign_keys=ON" (the
// restore) and "PRAGMA foreign_keys=OFF" (M4).
const (
	prstStmtLegacyOff  = "PRAGMA legacy_alter_table=OFF"
	prstStmtFKOn       = "PRAGMA foreign_keys=ON"
	prstStmtFKOff      = "PRAGMA foreign_keys=OFF"
	prstStmtFKRead     = "PRAGMA foreign_keys"
	prstStmtLegacyOn   = "PRAGMA legacy_alter_table=ON"
	prstStmtLegacyRead = "PRAGMA legacy_alter_table"
)

// ---------------------------------------------------------------------------
// Injection points
// ---------------------------------------------------------------------------

// prstPoint is where the migration's pragma handling is made to fail. The first
// four follow prstNone and hit the pragma restore of M0; the last three hit the
// pre-transaction setAndVerifyPragma of M4..M7 (remediation requirement 2.38).
// prstNone injects nothing and is the control sample.
type prstPoint int

const (
	prstNone prstPoint = iota
	prstLegacyOffFails
	prstForeignKeysOnFails
	prstReadBackFails
	prstReadBackZero
	// prstPreSetFails makes the PRAGMA statement of M4 / M6 return an error.
	prstPreSetFails
	// prstPreReadBackFails makes the read-back statement of M5 / M7 return an
	// error.
	prstPreReadBackFails
	// prstPreReadBackWrong answers the read-back of M5 / M7 with the opposite of
	// what was set — for foreign_keys the "enforcement is still on" case
	// requirement 5.5 names.
	prstPreReadBackWrong
)

// prstMaxPoint is the largest generated injection point.
const prstMaxPoint = int(prstPreReadBackWrong)

func (p prstPoint) String() string {
	switch p {
	case prstLegacyOffFails:
		return "legacy_alter_table=OFF-fails"
	case prstForeignKeysOnFails:
		return "foreign_keys=ON-fails"
	case prstReadBackFails:
		return "read-back-fails"
	case prstReadBackZero:
		return "read-back-returns-0"
	case prstPreSetFails:
		return "pre-tx-set-fails"
	case prstPreReadBackFails:
		return "pre-tx-read-back-fails"
	case prstPreReadBackWrong:
		return "pre-tx-read-back-mismatch"
	default:
		return "no-injection"
	}
}

// isPreTx reports whether the point hits setAndVerifyPragma before the
// migration transaction rather than the restore after it.
func (p prstPoint) isPreTx() bool {
	return p >= prstPreSetFails
}

// preTxStmt is the statement the pre-transaction point fails or fakes.
func (p prstPoint) preTxStmt(pragma prstPragma) string {
	if p == prstPreSetFails {
		return pragma.setStmt()
	}
	return pragma.readStmt()
}

// preTxWant lists the fragments the error Migrate returns has to carry for a
// pre-transaction failure (remediation requirement 2.38: the pragma name and
// its values). Every fragment carries the pragma name; the values are those the
// failing step has:
//
//   - a failed PRAGMA statement: the value it tried to set;
//   - a failed read-back: none — nothing was read;
//   - a wrong read-back: the value read and the value wanted, plus the
//     statement that the transaction was not started.
//
// For the first two the error carries fewer than the two values 2.38 names; the
// user ruled on F-118 (option (a), design.md §5) that they mean the values the
// failing step owns, so production error text stays as is. The wording is spelled
// out here rather than taken from a production constant so the assertion pins it.
func (p prstPoint) preTxWant(pragma prstPragma) []string {
	switch p {
	case prstPreSetFails:
		return []string{"set " + pragma.name() + "=" + pragma.value() + " on migration connection"}
	case prstPreReadBackFails:
		return []string{"read back " + pragma.name() + " on migration connection"}
	case prstPreReadBackWrong:
		return []string{
			fmt.Sprintf("%s read back as %d", pragma.name(), pragma.wrong()),
			fmt.Sprintf("want %d", pragma.want()),
			"migration transaction not started",
		}
	default:
		return nil
	}
}

// prstPragma is which of the two pre-transaction setAndVerifyPragma calls a
// pre-transaction injection point hits. Restore points ignore it.
type prstPragma int

const (
	// prstPragmaForeignKeys is M4/M5: foreign_keys=OFF, read back as 0.
	prstPragmaForeignKeys prstPragma = iota
	// prstPragmaLegacyAlter is M6/M7: legacy_alter_table=ON, read back as 1.
	// M4/M5 have already turned enforcement off when it fails, so the restore
	// on the way out has something to put back.
	prstPragmaLegacyAlter
)

// prstMaxPragma is the largest generated pragma.
const prstMaxPragma = int(prstPragmaLegacyAlter)

func (p prstPragma) name() string {
	if p == prstPragmaLegacyAlter {
		return "legacy_alter_table"
	}
	return "foreign_keys"
}

// value is what Migrate sets the pragma to.
func (p prstPragma) value() string {
	if p == prstPragmaLegacyAlter {
		return "ON"
	}
	return "OFF"
}

// want is what the read-back must report after value was set.
func (p prstPragma) want() int {
	if p == prstPragmaLegacyAlter {
		return 1
	}
	return 0
}

// wrong is the fabricated read-back of prstPreReadBackWrong.
func (p prstPragma) wrong() int { return 1 - p.want() }

func (p prstPragma) setStmt() string {
	if p == prstPragmaLegacyAlter {
		return prstStmtLegacyOn
	}
	return prstStmtFKOff
}

func (p prstPragma) readStmt() string {
	if p == prstPragmaLegacyAlter {
		return prstStmtLegacyRead
	}
	return prstStmtFKRead
}

// wantReason is the substring requirement 5.18's "error log naming the reason"
// has to carry for this injection point. The wording is spelled out here rather
// than taken from a production constant so the assertion pins it.
func (p prstPoint) wantReason() string {
	switch p {
	case prstLegacyOffFails:
		return "restore legacy_alter_table on migration connection"
	case prstForeignKeysOnFails:
		return "restore foreign_keys on migration connection"
	case prstReadBackFails:
		return "read back foreign_keys on migration connection"
	case prstReadBackZero:
		return "foreign_keys read back as 0"
	default:
		return ""
	}
}

// leavesEnforcementOff reports whether this injection point really leaves the
// connection with enforcement off, as opposed to leaving it merely unverified.
// Failing the restore statements does; failing or faking the read-back does not,
// because the pragma was already applied by then. Either way the connection must
// be discarded — an unverifiable session is as unusable as a broken one — but
// only the first kind can be caught by looking at the pragma state.
func (p prstPoint) leavesEnforcementOff() bool {
	return p == prstLegacyOffFails || p == prstForeignKeysOnFails
}

// prstErrInjected is the cause every injected statement failure returns. It is a
// sentinel so the assertions can prove it survived every layer of wrapping
// between the driver and the error Migrate returns.
var prstErrInjected = errors.New("pragma restore test: injected statement failure")

// ---------------------------------------------------------------------------
// The injecting driver
// ---------------------------------------------------------------------------

// prstDecision is what the wrapper does with one statement.
type prstDecision int

const (
	// prstPass forwards the statement to the real driver.
	prstPass prstDecision = iota
	// prstFail returns prstErrInjected without touching the database. The
	// connection stays healthy, which matters: the restore has to be REACHED, so
	// a body failure must not kill the connection carrying it.
	prstFail
	// prstFakeZero answers a read-back with a fabricated single row holding 0,
	// covering the "the statement succeeded but the setting did not take" case
	// requirement 5.14 asks about.
	prstFakeZero
	// prstFakeOne is prstFakeZero with 1: M5's "foreign_keys=OFF did not take"
	// (requirement 5.5).
	prstFakeOne
)

// prstFakeFor is the fake decision that answers a read-back with v.
func prstFakeFor(v int) prstDecision {
	if v == 0 {
		return prstFakeZero
	}
	return prstFakeOne
}

// fakeValue is the value a fake decision answers with.
func (d prstDecision) fakeValue() int64 {
	if d == prstFakeOne {
		return 1
	}
	return 0
}

// isFake reports whether d answers a read-back with a fabricated row.
func (d prstDecision) isFake() bool {
	return d == prstFakeZero || d == prstFakeOne
}

// prstInjection is the armed failure. Property samples run one after another in
// the test goroutine, but the pool hands out several connections, so the state is
// mutex-guarded.
type prstInjection struct {
	mu sync.Mutex

	// armed is true between arm and disarm; BeginTx calls are counted only then.
	armed bool

	// point is the pragma failure to inject; pragma picks the setAndVerifyPragma
	// call a pre-transaction point hits.
	point  prstPoint
	pragma prstPragma

	// preFired/preFiredSQL record that the pre-transaction injection fired, and
	// on which statement. It fires at most once per arm.
	preFired    bool
	preFiredSQL string

	// begins counts BeginTx calls while armed: the observable form of "the
	// migration transaction was (not) opened".
	begins int

	// bodyArmed/bodyIndex make the bodyIndex-th statement of the migration
	// transaction fail, which is the design's "any statement fails" body outcome.
	// The counter only advances for statements inside the transaction, so the
	// index is stable regardless of how many pragmas ran before it.
	bodyArmed    bool
	bodyIndex    int
	bodyCount    int
	bodyFired    bool
	bodyFiredSQL string

	// conns is every wrapped connection opened since the last arm, which is what
	// the "no connection the pool could hand out has enforcement off" assertion
	// walks.
	conns []*prstFailConn
}

// prstInject is the single injection shared by the wrapper driver. It is armed
// immediately before Migrate and disarmed immediately after, so fixture loading
// and the post-migration probes never see an injected failure.
var prstInject = &prstInjection{}

// arm sets up one sample and clears the bookkeeping of the previous one. pragma
// only matters to the pre-transaction points.
func (i *prstInjection) arm(point prstPoint, pragma prstPragma, bodyArmed bool, bodyIndex int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.armed = true
	i.point, i.pragma, i.bodyArmed, i.bodyIndex = point, pragma, bodyArmed, bodyIndex
	i.preFired, i.preFiredSQL, i.begins = false, "", 0
	i.bodyCount, i.bodyFired, i.bodyFiredSQL = 0, false, ""
}

// prstArmed is what one armed Migrate run did.
type prstArmed struct {
	// bodyFired/bodyFiredSQL: the body failure fired, on this statement.
	bodyFired    bool
	bodyFiredSQL string
	// preFired/preFiredSQL: the pre-transaction injection fired, on this
	// statement.
	preFired    bool
	preFiredSQL string
	// begins is the number of BeginTx calls.
	begins int
}

// disarm stops the injection and reports what the armed run did.
func (i *prstInjection) disarm() prstArmed {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.armed, i.point, i.bodyArmed = false, prstNone, false
	return prstArmed{
		bodyFired:    i.bodyFired,
		bodyFiredSQL: i.bodyFiredSQL,
		preFired:     i.preFired,
		preFiredSQL:  i.preFiredSQL,
		begins:       i.begins,
	}
}

// noteBegin counts one BeginTx call if the injection is armed.
func (i *prstInjection) noteBegin() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.armed {
		i.begins++
	}
}

// resetConns empties the connection registry. Called before the pool of a new
// sample is opened.
func (i *prstInjection) resetConns() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.conns = nil
}

// register records a freshly opened connection.
func (i *prstInjection) register(c *prstFailConn) {
	i.mu.Lock()
	defer i.mu.Unlock()
	c.id = len(i.conns) + 1
	i.conns = append(i.conns, c)
}

// snapshotConns copies the registry so the assertions can walk it without
// holding the lock.
func (i *prstInjection) snapshotConns() []*prstFailConn {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := make([]*prstFailConn, len(i.conns))
	copy(out, i.conns)
	return out
}

// decide is the single decision point for one statement. q is the trimmed SQL,
// inTx says whether it belongs to the migration transaction, and restorePhase
// says whether the connection has already entered restorePragmas.
//
// The three phases a migration connection goes through are told apart without
// looking at the call site: after the restore latch it is the restore; inside
// the transaction it is the body; before both it is M1 and the
// pre-transaction pragmas M4..M7. That last test is what keeps M5's
// "PRAGMA foreign_keys" apart from the restore's read-back of the same text.
func (i *prstInjection) decide(q string, inTx, restorePhase bool) prstDecision {
	i.mu.Lock()
	defer i.mu.Unlock()

	if restorePhase {
		switch {
		case i.point == prstLegacyOffFails && q == prstStmtLegacyOff:
			return prstFail
		case i.point == prstForeignKeysOnFails && q == prstStmtFKOn:
			return prstFail
		case i.point == prstReadBackFails && q == prstStmtFKRead:
			return prstFail
		case i.point == prstReadBackZero && q == prstStmtFKRead:
			return prstFakeZero
		}
		return prstPass
	}

	if !inTx {
		if !i.point.isPreTx() || i.preFired || q != i.point.preTxStmt(i.pragma) {
			return prstPass
		}
		i.preFired, i.preFiredSQL = true, q
		if i.point == prstPreReadBackWrong {
			return prstFakeFor(i.pragma.wrong())
		}
		return prstFail
	}

	if !i.bodyArmed || i.bodyFired {
		return prstPass
	}
	idx := i.bodyCount
	i.bodyCount++
	if idx != i.bodyIndex {
		return prstPass
	}
	i.bodyFired, i.bodyFiredSQL = true, q
	return prstFail
}

// prstDriverName is the name the wrapper driver is registered under.
const prstDriverName = "sqlite_pragma_restore_inject"

var (
	prstDriverOnce sync.Once
	prstDriverErr  error
)

// prstRegisterDriver registers the wrapper around the real SQLite driver, once
// per process. The base driver is fetched through a throwaway *sql.DB rather than
// by importing the driver package, which keeps this file independent of the
// driver's exported types.
func prstRegisterDriver(t testing.TB) {
	t.Helper()
	prstDriverOnce.Do(func() {
		probe, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			prstDriverErr = fmt.Errorf("open probe handle for the sqlite driver: %w", err)
			return
		}
		base := probe.Driver()
		_ = probe.Close()
		sql.Register(prstDriverName, prstFailDriver{base: base})
	})
	if prstDriverErr != nil {
		t.Fatalf("register injecting driver: %v", prstDriverErr)
	}
}

// prstFailDriver wraps the real driver so every connection it opens routes its
// statements past prstInject.
type prstFailDriver struct{ base driver.Driver }

func (d prstFailDriver) Open(dsn string) (driver.Conn, error) {
	c, err := d.base.Open(dsn)
	if err != nil {
		return nil, err
	}
	wrapped := &prstFailConn{base: c}
	prstInject.register(wrapped)
	return wrapped, nil
}

// prstFailConn is one wrapped connection plus the bookkeeping the assertions
// read afterwards.
type prstFailConn struct {
	base driver.Conn
	id   int // 1-based, assigned at registration, only for failure messages

	// inTx is set between BeginTx and Commit/Rollback, so the body failure index
	// counts migration-transaction statements only.
	inTx atomic.Bool
	// restorePhase latches when the connection issues the first statement of
	// restorePragmas.
	restorePhase atomic.Bool
	// restoreFailed latches when an injected failure hit this connection's
	// restore.
	restoreFailed atomic.Bool
	// fkOff mirrors the connection's foreign key enforcement as the pragmas go
	// past: true after a successful "=OFF", false after a successful "=ON". A
	// fresh connection starts with enforcement ON because the DSN carries
	// _pragma=foreign_keys(1) (requirement 11.2), which is the zero value.
	fkOff atomic.Bool
	// afterFailure counts statements that reached this connection after its
	// restore failed — the reuse requirement 5.18 forbids.
	afterFailure atomic.Int32
	closed       atomic.Bool
}

// inspect is the interception point every statement of every path passes
// through. It keeps the per-connection bookkeeping and returns the injection's
// decision.
func (c *prstFailConn) inspect(query string) prstDecision {
	q := strings.TrimSpace(query)

	// The restore opens with legacy_alter_table=OFF and nothing else in the
	// migration issues that statement, so it is the phase latch.
	if q == prstStmtLegacyOff {
		c.restorePhase.Store(true)
	}

	// A statement arriving on a connection whose restore already failed means the
	// connection was reused instead of discarded (decision D15).
	if c.restoreFailed.Load() {
		c.afterFailure.Add(1)
	}

	decision := prstInject.decide(q, c.inTx.Load(), c.restorePhase.Load())
	if decision != prstPass && c.restorePhase.Load() {
		c.restoreFailed.Store(true)
	}
	return decision
}

// notePragma records the enforcement state after a statement succeeded. Tracking
// it here rather than querying it later is deliberate: querying a connection to
// find out whether it is safe to use would itself be the use requirement 5.18
// forbids.
func (c *prstFailConn) notePragma(query string) {
	switch strings.TrimSpace(query) {
	case prstStmtFKOff:
		c.fkOff.Store(true)
	case prstStmtFKOn:
		c.fkOff.Store(false)
	}
}

func (c *prstFailConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.inspect(query) == prstFail {
		return nil, prstErrInjected
	}
	execer, ok := c.base.(driver.ExecerContext)
	if !ok {
		// database/sql falls back to the prepared-statement path, which is
		// wrapped as well.
		return nil, driver.ErrSkip
	}
	res, err := execer.ExecContext(ctx, query, args)
	if err == nil {
		c.notePragma(query)
	}
	return res, err
}

func (c *prstFailConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	switch d := c.inspect(query); {
	case d == prstFail:
		return nil, prstErrInjected
	case d.isFake():
		return &prstFakeRows{column: strings.TrimSpace(query), value: d.fakeValue()}, nil
	}
	queryer, ok := c.base.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return queryer.QueryContext(ctx, query, args)
}

func (c *prstFailConn) Prepare(query string) (driver.Stmt, error) {
	st, err := c.base.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &prstFailStmt{conn: c, base: st, query: query}, nil
}

func (c *prstFailConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	preparer, ok := c.base.(driver.ConnPrepareContext)
	if !ok {
		return c.Prepare(query)
	}
	st, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &prstFailStmt{conn: c, base: st, query: query}, nil
}

// Begin exists because driver.Conn requires it; database/sql uses BeginTx.
func (c *prstFailConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *prstFailConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	// Counted on entry: "no transaction was opened" means BeginTx was not even
	// attempted, not merely that an attempt failed.
	prstInject.noteBegin()
	beginner, ok := c.base.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("pragma restore test: base driver does not implement driver.ConnBeginTx")
	}
	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx.Store(true)
	return &prstFailTx{conn: c, base: tx}, nil
}

// IsValid and ResetSession are forwarded so wrapping does not change how
// database/sql decides to reuse a connection — the very decision under test.
func (c *prstFailConn) IsValid() bool {
	if v, ok := c.base.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *prstFailConn) ResetSession(ctx context.Context) error {
	if r, ok := c.base.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

// Close closes the base connection at most once and records that it happened,
// which is how the discard of decision D15 becomes observable.
func (c *prstFailConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.base.Close()
}

// prstFailTx clears the in-transaction latch so the body failure index only ever
// counts statements of the migration transaction.
type prstFailTx struct {
	conn *prstFailConn
	base driver.Tx
}

func (tx *prstFailTx) Commit() error {
	defer tx.conn.inTx.Store(false)
	return tx.base.Commit()
}

func (tx *prstFailTx) Rollback() error {
	defer tx.conn.inTx.Store(false)
	return tx.base.Rollback()
}

// prstFailStmt keeps the interception in place on the path database/sql takes
// when a driver offers no ExecerContext/QueryerContext. The SQLite driver in use
// offers both, so this path is not normally reached; it exists so the wrapper
// stays correct rather than silently stopping to inject.
type prstFailStmt struct {
	conn  *prstFailConn
	base  driver.Stmt
	query string
}

func (s *prstFailStmt) Close() error  { return s.base.Close() }
func (s *prstFailStmt) NumInput() int { return s.base.NumInput() }

func (s *prstFailStmt) Exec(args []driver.Value) (driver.Result, error) {
	if s.conn.inspect(s.query) == prstFail {
		return nil, prstErrInjected
	}
	res, err := s.base.Exec(args)
	if err == nil {
		s.conn.notePragma(s.query)
	}
	return res, err
}

func (s *prstFailStmt) Query(args []driver.Value) (driver.Rows, error) {
	switch d := s.conn.inspect(s.query); {
	case d == prstFail:
		return nil, prstErrInjected
	case d.isFake():
		return &prstFakeRows{column: strings.TrimSpace(s.query), value: d.fakeValue()}, nil
	}
	return s.base.Query(args)
}

func (s *prstFailStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.conn.inspect(s.query) == prstFail {
		return nil, prstErrInjected
	}
	execer, ok := s.base.(driver.StmtExecContext)
	if !ok {
		return nil, errors.New("pragma restore test: base statement does not implement driver.StmtExecContext")
	}
	res, err := execer.ExecContext(ctx, args)
	if err == nil {
		s.conn.notePragma(s.query)
	}
	return res, err
}

func (s *prstFailStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	switch d := s.conn.inspect(s.query); {
	case d == prstFail:
		return nil, prstErrInjected
	case d.isFake():
		return &prstFakeRows{column: strings.TrimSpace(s.query), value: d.fakeValue()}, nil
	}
	queryer, ok := s.base.(driver.StmtQueryContext)
	if !ok {
		return nil, errors.New("pragma restore test: base statement does not implement driver.StmtQueryContext")
	}
	return queryer.QueryContext(ctx, args)
}

// prstFakeRows is the fabricated answer of the prstReadBackZero and
// prstPreReadBackWrong injections: one row, one column, the given value. It is
// what a driver that pooled the pragma statement elsewhere, or an SQLite build
// that ignored the setting (or a foreign_keys change made inside a
// transaction, which SQLite silently ignores), would look like from the
// read-back's point of view.
type prstFakeRows struct {
	column string
	value  int64
	done   bool
}

func (r *prstFakeRows) Columns() []string { return []string{r.column} }
func (r *prstFakeRows) Close() error      { return nil }

func (r *prstFakeRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.value
	return nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// prstMaxBodyIndex is the largest generated body-failure index. Even the emptiest
// fixture runs at least 35 statements inside the migration transaction — seven
// existence probes (M9), seven CREATEs (M10), seven post-copy counts (M12), seven
// DROPs (M13) and seven RENAMEs (M14) — so every index in 0..34 is guaranteed to
// hit a statement no matter which tables the old database had.
const prstMaxBodyIndex = 34

// prstMaxPoolProbes is the largest number of connections the property draws from
// the pool at once (the design's n ∈ 1..8).
const prstMaxPoolProbes = 8

// prstOpenDB opens a pool through the injecting driver and wraps it in a *DB.
// db.New cannot be used because it hard-codes the "sqlite" driver name; the
// struct is assembled here instead, which this file may do because it lives in
// package db.
//
// checkpointEnabled is set exactly as db.New would for a WAL database, and that
// is load-bearing: DB.Close then performs a final WAL checkpoint, which draws a
// connection from the pool AFTER the failed restore discarded the migration
// connection. A contaminated connection that had been pooled instead of discarded
// would be the idle connection that checkpoint picks up, and the wrapper would
// record the reuse.
func prstOpenDB(t *testing.T, cfg *config.Config) *DB {
	t.Helper()
	prstRegisterDriver(t)

	sqlDB, err := sql.Open(prstDriverName, cfg.DSN())
	if err != nil {
		t.Fatalf("open database through the injecting driver: %v", err)
	}
	var journalMode string
	if err := sqlDB.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil {
		_ = sqlDB.Close()
		t.Fatalf("set journal_mode=WAL: %v", err)
	}

	done := make(chan struct{})
	close(done)
	return &DB{
		db:                sqlDB,
		checkpointEnabled: strings.EqualFold(journalMode, "wal"),
		checkpointStop:    make(chan struct{}),
		checkpointDone:    done,
	}
}

// prstProbe is one connection drawn from a pool and asked about its foreign key
// enforcement.
type prstProbe struct {
	Value int
	Err   error
}

// prstProbePool draws n connections from sqlDB CONCURRENTLY and reads
// PRAGMA foreign_keys on each. Concurrency is the point: n simultaneous
// acquisitions force the pool to hand out n distinct physical connections rather
// than the same one n times.
func prstProbePool(sqlDB *sql.DB, n int) []prstProbe {
	probes := make([]prstProbe, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := context.Background()

			c, err := sqlDB.Conn(ctx)
			if err != nil {
				probes[i] = prstProbe{Err: err}
				return
			}
			defer func() { _ = c.Close() }()

			var fk int
			if err := c.QueryRowContext(ctx, prstStmtFKRead).Scan(&fk); err != nil {
				probes[i] = prstProbe{Err: err}
				return
			}
			probes[i] = prstProbe{Value: fk}
		}(i)
	}
	wg.Wait()
	return probes
}

// prstAllEnforcing reports whether every probe succeeded and read enforcement
// back as ON, plus a description of the first probe that did not.
func prstAllEnforcing(probes []prstProbe) (bool, string) {
	for i, p := range probes {
		switch {
		case p.Err != nil:
			return false, fmt.Sprintf("probe %d failed: %v", i, p.Err)
		case p.Value != 1:
			return false, fmt.Sprintf("probe %d read foreign_keys=%d, want 1", i, p.Value)
		}
	}
	return true, ""
}

// prstIsPoolClosed reports whether err is database/sql's "the pool is closed"
// error. The sentinel is unexported in database/sql, so the message is matched.
func prstIsPoolClosed(err error) bool {
	return err != nil && strings.Contains(err.Error(), "database is closed")
}

// prstMigrationConn returns the connection the migration ran on: the one that
// entered restorePragmas.
func prstMigrationConn(conns []*prstFailConn) *prstFailConn {
	for _, c := range conns {
		if c.restorePhase.Load() {
			return c
		}
	}
	return nil
}

// prstPoolable describes, for the failure message, every connection the pool
// could still hand out whose foreign key enforcement is off.
func prstPoolable(conns []*prstFailConn) []string {
	var out []string
	for _, c := range conns {
		if !c.closed.Load() && c.fkOff.Load() {
			out = append(out, fmt.Sprintf("conn#%d", c.id))
		}
	}
	return out
}

// prstReusedAfterFailure describes every connection that was handed a statement
// after its pragma restore had failed.
func prstReusedAfterFailure(conns []*prstFailConn) []string {
	var out []string
	for _, c := range conns {
		if n := c.afterFailure.Load(); c.restoreFailed.Load() && n > 0 {
			out = append(out, fmt.Sprintf("conn#%d ran %d statement(s) after its restore failed", c.id, n))
		}
	}
	return out
}

// prstRestoreLogLine returns the error log line requirement 5.18 asks for.
func prstRestoreLogLine(logs *testutil.LogBuffer) (string, bool) {
	for _, entry := range logs.Errors() {
		if strings.Contains(entry, "pragma restore failed") {
			return entry, true
		}
	}
	return "", false
}

// prstSplitReturned separates the error Migrate returned after a failed pragma
// restore into the *MigrationError it carries and the restore error.
//
//   - Committed body: one error, the restore error itself ⇒ (nil, err).
//   - Failed body: M0 wraps the migration's error and the restore error
//     together (requirement 2.4; `fmt.Errorf("%w; %w", …)`, F-108) ⇒ the
//     returned error unwraps (Unwrap() []error) to one *MigrationError link and
//     one restore link.
//
// A lone *MigrationError yields (migErr, nil): the restore reason was dropped.
// A join holding more than one link of either kind yields (nil, nil). The caller
// reports both shapes.
func prstSplitReturned(err error) (migErr *MigrationError, restoreErr error) {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		if errors.As(err, &migErr) {
			return migErr, nil
		}
		return nil, err
	}
	for _, link := range joined.Unwrap() {
		var me *MigrationError
		if errors.As(link, &me) {
			if migErr != nil {
				return nil, nil
			}
			migErr = me
			continue
		}
		if restoreErr != nil {
			return nil, nil
		}
		restoreErr = link
	}
	return migErr, restoreErr
}

// prstUserVersion reads PRAGMA user_version through a pool of its own, which is
// how a restarted process would look at the database after a failed start.
func prstUserVersion(t testing.TB, sqlDB *sql.DB) int {
	t.Helper()
	var v int
	if err := sqlDB.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	return v
}

// prstSameReport compares two MigrationReports field by field, ignoring
// Duration: wall-clock time is the one field two runs of the same fixture cannot
// be expected to agree on.
func prstSameReport(a, b MigrationReport) bool {
	a.Duration, b.Duration = 0, 0
	return reflect.DeepEqual(a, b)
}

// prstBaselineReport migrates the same fixture through the PRODUCTION path — the
// real driver, no wrapper, no injection — and returns what Migrate reported. It
// is the yardstick for "the injection apparatus changes nothing when it injects
// nothing".
func prstBaselineReport(t *testing.T, fixture testutil.V1Fixture) (MigrationReport, error) {
	t.Helper()

	d, err := New(newTestConfig(t))
	if err != nil {
		t.Fatalf("New (baseline): %v", err)
	}
	defer func() { _ = d.Close() }()

	testutil.ApplyV1Fixture(t, d.db, fixture)
	return NewMigrator(d).Migrate(context.Background())
}

// prstSchemaObjects lists every schema object as "type name", sorted. It
// complements testutil.SnapshotAllTables, which images the seven tables of
// requirement 5.4 only: a stray object the migration creates — a domain_user__v2
// left behind by DDL run outside a transaction — would show up here and nowhere
// in the snapshot.
func prstSchemaObjects(t testing.TB, sqlDB *sql.DB) []string {
	t.Helper()
	rows, err := sqlDB.Query(`SELECT type, name FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatalf("list schema objects: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			t.Fatalf("scan schema object: %v", err)
		}
		out = append(out, typ+" "+name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list schema objects: %v", err)
	}
	return out
}

// prstPreTxState is the pre-migration image a pre-transaction sample compares
// the database against afterwards.
type prstPreTxState struct {
	snapshot testutil.Snapshot
	objects  []string
}

// prstCapturePreTx images the database before Migrate.
func prstCapturePreTx(t testing.TB, sqlDB *sql.DB) prstPreTxState {
	t.Helper()
	return prstPreTxState{
		snapshot: testutil.SnapshotAllTables(t, sqlDB),
		objects:  prstSchemaObjects(t, sqlDB),
	}
}

// prstCheckPreTx judges one sample whose injection hit the pre-transaction
// setAndVerifyPragma of M4..M7 (remediation requirement 2.38 over requirement
// 5.5). It returns the empty string when the sample holds.
//
//   - The injection fired on the statement it names — otherwise the branch
//     under test did not run.
//   - No transaction was opened: BeginTx was not even attempted.
//   - Migrate returned an error carrying the pragma name and its values (see
//     preTxWant), and — for an injected statement failure — the injected cause.
//   - The database is exactly what it was before Migrate: user_version, the
//     seven tables' structure and rows, and the list of schema objects. It is
//     read through a freshly opened pool, which is what a restarted process
//     would see, and that pool hands out n connections that all enforce foreign
//     keys.
//
// The live pool is deliberately not judged open or closed: the restore of M0
// succeeds on these samples, and requirement 5.18's "close the pool" applies to
// a FAILED restore only. What the live pool must not do — hand out a connection
// with enforcement off — is the shared check every sample runs.
func prstCheckPreTx(t *testing.T, cfg *config.Config, sample string, point prstPoint, pragma prstPragma,
	err error, armed prstArmed, before prstPreTxState, poolProbes int) string {
	t.Helper()

	if !armed.preFired {
		return prstFailf("%s: the injection never fired, so the %s branch of setAndVerifyPragma did not run",
			sample, point)
	}
	if want := point.preTxStmt(pragma); armed.preFiredSQL != want {
		return prstFailf("%s: the injection fired on %q, want %q", sample, armed.preFiredSQL, want)
	}

	// --- the migration transaction is not opened (requirement 5.5) ---
	if armed.begins != 0 {
		return prstFailf("%s: BeginTx was called %d time(s) after %q was made to fail (%s); the migration transaction must not be started",
			sample, armed.begins, armed.preFiredSQL, point)
	}
	if armed.bodyFired {
		return prstFailf("%s: a migration-transaction statement (%q) ran although the transaction was never opened",
			sample, armed.bodyFiredSQL)
	}

	// --- the returned error names the pragma and its values ---
	if err == nil {
		return prstFailf("%s: Migrate returned success although %q was made to fail", sample, armed.preFiredSQL)
	}
	for _, want := range point.preTxWant(pragma) {
		if !strings.Contains(err.Error(), want) {
			return prstFailf("%s: error %q does not carry %q", sample, err, want)
		}
	}
	if point != prstPreReadBackWrong && !errors.Is(err, prstErrInjected) {
		return prstFailf("%s: error %v does not unwrap to the injected cause", sample, err)
	}

	// --- the database is left in its pre-migration state ---
	reopened, openErr := New(cfg)
	if openErr != nil {
		t.Fatalf("reopen database after a pre-transaction pragma failure: %v", openErr)
	}
	defer func() { _ = reopened.Close() }()

	after := prstCapturePreTx(t, reopened.db)
	if diff := before.snapshot.Diff(after.snapshot); diff != "" {
		return prstFailf("%s: the database changed although no transaction was opened:\n%s", sample, diff)
	}
	if !reflect.DeepEqual(before.objects, after.objects) {
		return prstFailf("%s: the schema objects changed although no transaction was opened:\nbefore %v\nafter  %v",
			sample, before.objects, after.objects)
	}
	if ok, why := prstAllEnforcing(prstProbePool(reopened.db, poolProbes)); !ok {
		return prstFailf("%s: after reopening, %s", sample, why)
	}
	return ""
}

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestMigratePragmaRestoreFailureProperty is Property 22.
//
// For any v1 fixture, either migration body outcome (commit, or a failure at a
// generated statement index) and any of the four pragma-restore failure
// injections:
//
//   - Migrate returns a non-nil error carrying the reason — including when the
//     migration transaction already committed, which the property confirms by
//     reopening the database and finding user_version at the target version;
//   - when the body had already failed, that error still carries the body's
//     *MigrationError next to the restore reason (requirement 2.4), on one line
//     (F-108: main prints it as a single `fatal:` entry);
//   - an error log line names the same reason;
//   - the connection pool is closed, so none of n concurrently attempted
//     acquisitions yields a connection;
//   - the poisoned physical connection was discarded: it is closed, no statement
//     reached it afterwards, and no connection the pool could still hand out has
//     enforcement off;
//   - a pool freshly opened on the same file — what a restarted process does —
//     hands out n concurrent connections that all read foreign_keys back as 1.
//
// With nothing injected, Migrate's report equals the production-path baseline
// field for field, and the n connections drawn concurrently from the still-open
// pool all read foreign_keys back as 1 — the migration connection went back into
// the pool restored.
//
// The three pre-transaction injection points (remediation requirement 2.38)
// extend the injection surface from restorePragmas to setAndVerifyPragma, on
// either of its two calls. For them the body outcome is moot — the body is never
// reached — and the sample is judged by prstCheckPreTx instead: no transaction
// opened, an error naming the pragma and its values, the database unchanged.
// Every other sample opens exactly one transaction, the positive control that
// the BeginTx counter the "no transaction" assertion reads is live. The shared
// checks — no poolable connection with enforcement off, no statement on a
// connection after its restore failed, M0's restore ran — hold on all samples.
//
// Validates: Requirements 5.5, 5.14, 5.18
//
// Feature: multi-app-support, Property 22: 对于任意 v1 数据库夹具、任意迁移主体结果（成功提交 / 任一语句失败回滚）与任意 pragma 恢复失败注入（legacy_alter_table=OFF 语句失败 / foreign_keys=ON 语句失败 / 回读语句失败 / 回读返回 0），Migrate 都返回非 nil 错误——包括迁移事务已成功提交的情形；随后从连接池取出的任意条数的连接，PRAGMA foreign_keys 读回值恒为 1（那条被污染的物理连接已被丢弃而非复用）；错误日志包含失败原因；数据库连接池被关闭；进程以非零码退出。
func TestMigratePragmaRestoreFailureProperty(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	reached := map[string]int{}
	// preTxErrors keeps the first error each pre-transaction combination
	// returned, printed after the run so -v shows what the three branches say.
	preTxErrors := map[string]string{}

	properties := gopter.NewProperties(prstParams())

	properties.Property("a failed pragma restore fails startup and leaves no foreign-key-off connection reachable", prop.ForAll(
		func(fixture testutil.V1Fixture, pointIdx, pragmaIdx, bodyModeIdx, bodyIndex, poolProbes int) string {
			ctx := context.Background()

			point := prstPoint(pointIdx)
			pragma := prstPragma(pragmaIdx)
			bodyFails := bodyModeIdx == 1
			bodyOutcome := "commit"
			if bodyFails {
				bodyOutcome = fmt.Sprintf("fail-at-stmt-%d", bodyIndex)
			}
			injection := point.String()
			if point.isPreTx() {
				injection += "/" + pragma.name()
				bodyOutcome = "never-reached (armed: " + bodyOutcome + ")"
			}
			sample := fmt.Sprintf("inject=%s body=%s probes=%d absent=%v",
				injection, bodyOutcome, poolProbes, fixture.Absent)

			// New/prstOpenDB create no tables (decision D8), so the fixture owns
			// the whole v1 schema. newTestDB is deliberately not used: it
			// migrates, which would leave no v1 database to migrate from.
			cfg := newTestConfig(t)
			prstInject.resetConns()
			d := prstOpenDB(t, cfg)
			defer func() { _ = d.Close() }()

			testutil.ApplyV1Fixture(t, d.db, fixture)
			var before prstPreTxState
			if point.isPreTx() {
				before = prstCapturePreTx(t, d.db)
			}

			logs.Reset()
			prstInject.arm(point, pragma, bodyFails, bodyIndex)
			report, err := NewMigrator(d).Migrate(ctx)
			armed := prstInject.disarm()
			bodyFired, bodyFiredSQL := armed.bodyFired, armed.bodyFiredSQL

			if !point.isPreTx() && bodyFails && !bodyFired {
				return prstFailf("%s: statement %d of the migration transaction was never reached, so nothing was injected",
					sample, bodyIndex)
			}
			switch {
			case point.isPreTx():
				reached[injection+" / body-never-reached"]++
				if _, seen := preTxErrors[injection]; !seen && err != nil {
					preTxErrors[injection] = err.Error()
				}
			default:
				reached[injection+" / "+map[bool]string{true: "body-rolled-back", false: "body-committed"}[bodyFails]]++
			}

			conns := prstInject.snapshotConns()
			migConn := prstMigrationConn(conns)
			if migConn == nil {
				return prstFailf("%s: no connection entered the pragma restore, so M0's restore never ran", sample)
			}

			// --- shared: nothing the pool can hand out may have enforcement off ---
			if poolable := prstPoolable(conns); len(poolable) > 0 {
				return prstFailf("%s: connection(s) %v are still poolable with foreign_keys OFF",
					sample, poolable)
			}
			if reused := prstReusedAfterFailure(conns); len(reused) > 0 {
				return prstFailf("%s: %v", sample, reused)
			}

			// --- a pre-transaction failure opens no transaction (requirement 5.5) ---
			if point.isPreTx() {
				return prstCheckPreTx(t, cfg, sample, point, pragma, err, armed, before, poolProbes)
			}
			// The positive control of prstCheckPreTx's "BeginTx was not called":
			// every sample that gets past M4..M7 opens exactly the one migration
			// transaction (requirement 5.6), and the counter sees it.
			if armed.begins != 1 {
				return prstFailf("%s: BeginTx was called %d time(s), want exactly 1 (the migration transaction)",
					sample, armed.begins)
			}

			if point == prstNone {
				// The failure surface must not change the normal path at all.
				if migConn.restoreFailed.Load() {
					return prstFailf("%s: the restore was marked failed although nothing was injected", sample)
				}
				switch {
				case bodyFails:
					if err == nil {
						return prstFailf("%s: Migrate succeeded although %q failed", sample, bodyFiredSQL)
					}
					var migErr *MigrationError
					if !errors.As(err, &migErr) {
						return prstFailf("%s: error %v is not a *MigrationError", sample, err)
					}
				default:
					if err != nil {
						return prstFailf("%s: Migrate failed with no injection at all: %v", sample, err)
					}
					baseline, baseErr := prstBaselineReport(t, fixture)
					if baseErr != nil {
						return prstFailf("%s: the production-path baseline failed: %v", sample, baseErr)
					}
					if !prstSameReport(report, baseline) {
						return prstFailf("%s: report differs from the production-path baseline:\ngot  %+v\nwant %+v",
							sample, report, baseline)
					}
				}

				// The pool stays open and every connection it hands out enforces
				// foreign keys — including the migration connection, which the
				// successful restore put back (requirement 5.14).
				if err := d.db.PingContext(ctx); err != nil {
					return prstFailf("%s: the pool was closed even though the restore succeeded: %v", sample, err)
				}
				if ok, why := prstAllEnforcing(prstProbePool(d.db, poolProbes)); !ok {
					return prstFailf("%s: %s", sample, why)
				}
				return ""
			}

			// --- the injected restore failure is fatal to startup (requirement 5.18) ---
			if err == nil {
				return prstFailf("%s: Migrate returned success although the pragma restore failed (report %+v)",
					sample, report)
			}
			if !strings.Contains(err.Error(), point.wantReason()) {
				return prstFailf("%s: error %q does not carry the reason %q", sample, err, point.wantReason())
			}
			if point != prstReadBackZero && !errors.Is(err, prstErrInjected) {
				return prstFailf("%s: error %v does not unwrap to the injected cause", sample, err)
			}
			if !migConn.restoreFailed.Load() {
				return prstFailf("%s: the injection did not reach the restore of the migration connection", sample)
			}
			if point.leavesEnforcementOff() && !migConn.fkOff.Load() {
				return prstFailf("%s: conn#%d does not have foreign_keys OFF, so the sample is not the case under test",
					sample, migConn.id)
			}

			// --- a failed body keeps its *MigrationError (requirement 2.4) ---
			migPart, restorePart := prstSplitReturned(err)
			switch {
			case bodyFired && migPart == nil:
				return prstFailf("%s: the body failed at %q, but the returned error %q carries no *MigrationError:"+
					" the restore failure replaced it instead of being joined to it", sample, bodyFiredSQL, err)
			case !bodyFired && migPart != nil:
				return prstFailf("%s: the body committed, yet the returned error carries the *MigrationError %q",
					sample, migPart)
			case restorePart == nil:
				return prstFailf("%s: the returned error %q is not the restore error, nor a MigrationError joined to one",
					sample, err)
			}

			// --- the returned error is one line (F-108) ---
			// cmd/bot's main prints it once, as `fatal: %v`; a line break inside
			// it would continue that entry on a physical line with no log prefix.
			// The two-error return is where a separator could introduce one
			// (errors.Join renders "\n"), so a failed body is the sample that
			// matters; a committed body returns the restore error alone.
			if strings.ContainsAny(err.Error(), "\r\n") {
				return prstFailf("%s: the returned error %q spans more than one line, so its `fatal:` entry would too",
					sample, err)
			}

			// --- the reason is logged (requirement 5.18) ---
			// The restore line reports the restore failure; a body failure has
			// its own rollback line. So the text compared is the restore link of
			// the returned error — on a committed body that is the whole
			// returned error, exactly as before 2.4.
			line, ok := prstRestoreLogLine(logs)
			if !ok {
				return prstFailf("%s: no pragma restore error line was logged; captured errors: %v",
					sample, logs.Errors())
			}
			if !strings.Contains(line, restorePart.Error()) {
				return prstFailf("%s: log line %q does not carry the returned reason %q", sample, line, restorePart)
			}

			// --- the poisoned connection was discarded, not pooled (decision D15) ---
			if !migConn.closed.Load() {
				return prstFailf("%s: conn#%d was not physically closed, so it went back into the pool",
					sample, migConn.id)
			}

			// --- the pool is closed: it hands out nothing at all ---
			for i, probe := range prstProbePool(d.db, poolProbes) {
				if !prstIsPoolClosed(probe.Err) {
					return prstFailf("%s: probe %d drew a connection from the pool (err=%v, foreign_keys=%d); the pool must be closed",
						sample, i, probe.Err, probe.Value)
				}
			}

			// --- what the next start sees ---
			reopened, err := New(cfg)
			if err != nil {
				t.Fatalf("reopen database after a failed pragma restore: %v", err)
			}
			defer func() { _ = reopened.Close() }()

			if ok, why := prstAllEnforcing(prstProbePool(reopened.db, poolProbes)); !ok {
				return prstFailf("%s: after reopening, %s", sample, why)
			}

			wantVersion := SchemaVersionTarget
			if bodyFired {
				wantVersion = 0 // the body failed, so the transaction rolled back
			}
			if got := prstUserVersion(t, reopened.db); got != wantVersion {
				return prstFailf("%s: user_version = %d, want %d (%s)", sample, got, wantVersion,
					map[bool]string{true: "the body failed, so nothing was committed", false: "the body committed before the restore failed"}[bodyFired])
			}
			return ""
		},
		testutil.GenV1Fixture(),
		gen.IntRange(0, prstMaxPoint),
		gen.IntRange(0, prstMaxPragma),
		gen.IntRange(0, 1),
		gen.IntRange(0, prstMaxBodyIndex),
		gen.IntRange(1, prstMaxPoolProbes),
	))

	properties.TestingRun(t)

	// Which (injection point, body outcome) combinations the run exercised.
	// Printed on success too (with -v), because a property that never reached a
	// combination is weaker than it looks. Every combination is also executed
	// deterministically by TestPrstPreTransactionPragmaFailureOpensNoTransaction
	// (pre-transaction points) and the anchors below (restore points).
	combos := make([]string, 0, len(reached))
	for combo := range reached {
		combos = append(combos, combo)
	}
	sort.Strings(combos)
	for _, combo := range combos {
		t.Logf("samples reached: %s x%d", combo, reached[combo])
	}
	injections := make([]string, 0, len(preTxErrors))
	for injection := range preTxErrors {
		injections = append(injections, injection)
	}
	sort.Strings(injections)
	for _, injection := range injections {
		t.Logf("pre-transaction failure %s returned: %s", injection, preTxErrors[injection])
	}
}

// prstPreTxFixture is the v1 database of the deterministic pre-transaction
// cases: a row in each of the seven tables, so "the database is unchanged" has
// something to lose. Every row is one the migration carries over, so a
// migration that went ahead despite the failed pragma would commit and move
// user_version — the unchanged-database check cannot pass because a failing
// body happened to roll back.
func prstPreTxFixture() testutil.V1Fixture {
	return testutil.V1Fixture{
		DomainUser: []testutil.V1DomainUser{
			{Domain: "alpha.example.com", LarkID: "ou_alice"},
			{Domain: "bravo.example.com", LarkID: "ou_bob"},
		},
		DefaultDomain: []testutil.V1DefaultDomain{
			{LarkID: "ou_alice", Domain: "alpha.example.com"},
		},
		BlockSender:   []testutil.V1Block{{LarkID: "ou_alice", Target: "spam@bad.example"}},
		BlockDomain:   []testutil.V1Block{{LarkID: "ou_bob", Target: "bad.example"}},
		BlockReceiver: []testutil.V1Block{{LarkID: "ou_alice", Target: "bulk@news.test"}},
		UserSettings:  []testutil.V1UserSetting{{LarkID: "ou_bob", Lang: "en", LangSource: "manual"}},
		BroadcastJob: []testutil.V1BroadcastJob{{
			RequestID: "req-0001", Message: "hello", Status: "done",
			Total: 2, Sent: 2, Failed: 0, ErrorSummary: "",
			CreatedAt: 1700000000, UpdatedAt: 1700000042,
		}},
	}
}

// TestPrstPreTransactionPragmaFailureOpensNoTransaction is the deterministic
// anchor of the three pre-transaction injection points: each point on each of
// the two setAndVerifyPragma calls (M4/M5 foreign_keys=OFF, M6/M7
// legacy_alter_table=ON), six cases, every run — the property samples them, this
// guarantees each branch executes (remediation requirement 2.38).
//
// Each case is judged by the same prstCheckPreTx the property uses, plus the
// property's shared check that no connection the pool could hand out has
// enforcement off. The migration is also confirmed to go ahead on the same
// fixture with nothing injected, so "the database is unchanged" is not an
// artefact of a fixture the migration would leave alone anyway.
//
// Validates: Requirements 5.5
func TestPrstPreTransactionPragmaFailureOpensNoTransaction(t *testing.T) {
	ctx := context.Background()

	// Control: the same fixture, nothing injected, migrates and moves
	// user_version.
	{
		cfg := newTestConfig(t)
		prstInject.resetConns()
		d := prstOpenDB(t, cfg)
		testutil.ApplyV1Fixture(t, d.db, prstPreTxFixture())
		prstInject.arm(prstNone, prstPragmaForeignKeys, false, 0)
		report, err := NewMigrator(d).Migrate(ctx)
		armed := prstInject.disarm()
		if err != nil || !report.Applied || armed.begins != 1 {
			t.Fatalf("control: Migrate on the fixture = (applied=%v, err=%v, BeginTx x%d), want an applied migration in one transaction",
				report.Applied, err, armed.begins)
		}
		if got := prstUserVersion(t, d.db); got != SchemaVersionTarget {
			t.Fatalf("control: user_version = %d after migrating, want %d", got, SchemaVersionTarget)
		}
		_ = d.Close()
	}

	for _, point := range []prstPoint{prstPreSetFails, prstPreReadBackFails, prstPreReadBackWrong} {
		for _, pragma := range []prstPragma{prstPragmaForeignKeys, prstPragmaLegacyAlter} {
			name := point.String() + "/" + pragma.name()
			t.Run(name, func(t *testing.T) {
				cfg := newTestConfig(t)
				prstInject.resetConns()
				d := prstOpenDB(t, cfg)
				defer func() { _ = d.Close() }()

				testutil.ApplyV1Fixture(t, d.db, prstPreTxFixture())
				before := prstCapturePreTx(t, d.db)

				prstInject.arm(point, pragma, false, 0)
				_, err := NewMigrator(d).Migrate(ctx)
				armed := prstInject.disarm()

				conns := prstInject.snapshotConns()
				if prstMigrationConn(conns) == nil {
					t.Fatal("no connection entered the pragma restore, so M0's restore never ran")
				}
				if poolable := prstPoolable(conns); len(poolable) > 0 {
					t.Errorf("connection(s) %v are still poolable with foreign_keys OFF", poolable)
				}
				if msg := prstCheckPreTx(t, cfg, name, point, pragma, err, armed, before, 4); msg != "" {
					t.Error(msg)
				}
				t.Logf("Migrate returned: %v", err)
			})
		}
	}
}

// TestPrstCommittedMigrationStillFailsStartup is the deterministic anchor of the
// property: the single case requirement 5.18 calls out in words. An empty
// database migrates and COMMITS, then the restore of foreign_keys=ON fails.
// Startup must still fail, the pool must be closed, and the next start must find
// the database already at the target version — which is why aborting here costs
// only one failed start.
func TestPrstCommittedMigrationStillFailsStartup(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	ctx := context.Background()

	cfg := newTestConfig(t)
	prstInject.resetConns()
	d := prstOpenDB(t, cfg)
	defer func() { _ = d.Close() }()

	prstInject.arm(prstForeignKeysOnFails, prstPragmaForeignKeys, false, 0)
	report, err := NewMigrator(d).Migrate(ctx)
	prstInject.disarm()

	if err == nil {
		t.Fatalf("Migrate returned success although the pragma restore failed; report %+v", report)
	}
	if !errors.Is(err, prstErrInjected) {
		t.Errorf("error %v does not unwrap to the injected cause", err)
	}
	if want := prstForeignKeysOnFails.wantReason(); !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not carry the reason %q", err, want)
	}
	if _, ok := prstRestoreLogLine(logs); !ok {
		t.Errorf("no pragma restore error line was logged; captured errors: %v", logs.Errors())
	}

	migConn := prstMigrationConn(prstInject.snapshotConns())
	if migConn == nil {
		t.Fatal("no connection entered the pragma restore")
	}
	if !migConn.closed.Load() {
		t.Errorf("the poisoned connection was not discarded")
	}
	if n := migConn.afterFailure.Load(); n != 0 {
		t.Errorf("%d statement(s) ran on the poisoned connection after its restore failed, want 0", n)
	}

	for i, probe := range prstProbePool(d.db, 4) {
		if !prstIsPoolClosed(probe.Err) {
			t.Errorf("probe %d drew a connection from the pool (err=%v); the pool must be closed", i, probe.Err)
		}
	}

	// The migration itself committed, so the next start skips it at M2.
	reopened, err := New(cfg)
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if ok, why := prstAllEnforcing(prstProbePool(reopened.db, 4)); !ok {
		t.Errorf("after reopening, %s", why)
	}
	if got := prstUserVersion(t, reopened.db); got != SchemaVersionTarget {
		t.Fatalf("user_version = %d, want %d: the migration transaction had committed", got, SchemaVersionTarget)
	}
	retry, err := NewMigrator(reopened).Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate on the next start: %v", err)
	}
	if retry.Applied {
		t.Errorf("the next start applied the migration again, want a skip at the version check")
	}
}

// ---------------------------------------------------------------------------
// Two errors at once (bug condition: root cause A-R4)
// ---------------------------------------------------------------------------

// prstRunBodyFailure migrates a fresh (empty) database with the FIRST statement
// of the migration transaction made to fail, optionally together with a
// pragma-restore failure, and returns what Migrate reported.
//
// Body index 0 is M9's first table-existence probe, which every fixture reaches —
// including an empty database — so the migration always fails at a named stage on
// a named table. That is what makes the diagnostic content of the return value
// comparable between the one-error and the two-error run.
func prstRunBodyFailure(t *testing.T, point prstPoint) error {
	t.Helper()

	cfg := newTestConfig(t)
	prstInject.resetConns()
	d := prstOpenDB(t, cfg)
	defer func() { _ = d.Close() }()

	prstInject.arm(point, prstPragmaForeignKeys, true, 0)
	_, err := NewMigrator(d).Migrate(context.Background())
	bodyFired := prstInject.disarm().bodyFired

	if !bodyFired {
		t.Fatalf("restore=%s: the injected body failure never fired, so this is not the case under test", point)
	}
	if err == nil {
		t.Fatalf("restore=%s: Migrate succeeded although the first statement of its transaction failed", point)
	}
	return err
}

// TestPrstBodyAndRestoreFailureBothReported is the bug condition of root cause
// A-R4: when the migration transaction has already produced a *MigrationError and
// the pragma restore then fails too, M0's defer assigns `fatal = restoreErr` and
// therefore OVERWRITES the named return — the failing stage and the failing table
// are gone from the error the operator sees (requirements 5.6, 13.6, 14.10).
//
// The expected diagnostic content is not hard-coded: it is read off the SAME body
// failure injected WITHOUT a restore failure, so the claim is exactly "the
// two-error return carries everything the one-error return carried, plus the
// restore reason".
//
// Validates: Requirements 1.4, 2.4
func TestPrstBodyAndRestoreFailureBothReported(t *testing.T) {
	logs := testutil.CaptureLogs(t)

	// ① The body failure alone: the diagnostic the single-error path reports.
	bodyOnly := prstRunBodyFailure(t, prstNone)
	var migErr *MigrationError
	if !errors.As(bodyOnly, &migErr) {
		t.Fatalf("the body-failure-only error %v is not a *MigrationError", bodyOnly)
	}
	if migErr.Stage == "" || migErr.Table == "" {
		t.Fatalf("fixture drift: the body failure reported stage=%q table=%q, so there is no"+
			" diagnostic content whose loss could be observed", migErr.Stage, migErr.Table)
	}

	// ② The same body failure, plus a failing pragma restore on the way out.
	both := prstRunBodyFailure(t, prstForeignKeysOnFails)
	for _, want := range []struct{ what, text string }{
		{"the failing stage", string(migErr.Stage)},
		{"the failing table", migErr.Table},
		{"the restore failure reason", prstForeignKeysOnFails.wantReason()},
	} {
		if !strings.Contains(both.Error(), want.text) {
			t.Errorf("with both a transaction failure and a pragma restore failure, the returned error"+
				" does not carry %s (%q): the restore error replaced the MigrationError instead of"+
				" wrapping it (requirement 2.4).\ngot:  %v\nwant it to also carry: %q",
				want.what, want.text, both, want.text)
		}
	}
	if !errors.As(both, &migErr) {
		t.Errorf("with both failures the returned error %v no longer unwraps to a *MigrationError,"+
			" so the failing stage and table are unreachable programmatically too", both)
	}

	if _, ok := prstRestoreLogLine(logs); !ok {
		t.Errorf("no pragma restore error line was logged; captured errors: %v", logs.Errors())
	}
}
