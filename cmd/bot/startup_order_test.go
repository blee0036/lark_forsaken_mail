package main

// startup_order_test.go is the INTEGRATION slice of task 17.8: the startup
// PARTIAL ORDER of design's «启动时序» sequence diagram.
//
//	config validation → migration → Orphan warning → broadcast recovery →
//	routing-map load → registry complete → first WebSocket → all ready →
//	SMTP bind → gate.Open
//
// The order is asserted from two angles, because neither one alone can carry it:
//
//  1. STRUCTURE (TestOrdStartupSequenceIsOrdered,
//     TestOrdStartupFailureReturnsBeforeLaterSteps). run() is one straight-line
//     function: it contains no goto and no label, and every step is reached
//     exactly once, so the SOURCE order of the step calls IS their execution
//     order. Each fallible step is also required to be followed by an error guard
//     that RETURNS, and that return is required to sit textually before the later
//     steps — which is exactly what makes «配置校验失败 ⇒ 未迁移、未建 WS、未监听»
//     (requirements 2.12, 13.11) and «路由映射加载失败 ⇒ 不监听 SMTP»
//     (requirement 4.12) true: the later calls are unreachable on those paths.
//
//  2. OBSERVABLE EFFECT (TestOrdConfigFailureSkipsMigrationWSAndSMTP,
//     TestOrdRoutingMapLoadFailureSkipsSMTP). The two failure paths are driven
//     through the REAL entry point in a child process — the test binary
//     re-executed with a prepared -config — and judged by what the process left
//     behind: its exit code, whether the SQLite file was ever created (it exists
//     if and only if db.New ran, and migration can only follow db.New), and which
//     stage the one fatal line names. The configured SMTP port is held by the
//     parent for the child's whole lifetime, so a premature bind cannot pass
//     silently: it would surface as an `smtp listen:` bind failure instead of the
//     expected earlier stage. A third child case,
//     TestOrdMigrationPragmaRestoreFailureExitsNonZero, drives the migration
//     connection's failed pragma restore through the same entry point
//     (requirement 5.18's exit-code clause, remediation requirement 2.34).
//
// Why no injected fakes: main's startup is a fixed call sequence over concrete
// types with no injection point, and adding one would move the very ordering
// under test out of the code that ships. The happy-path suffix (registry → first
// WebSocket → all ready → SMTP bind → gate.Open) cannot be reached in a test at
// all, since mgr.StartAll dials every App's WebSocket; its RUNTIME behaviour
// belongs to the lark suite (Manager start/rollback) and to Property 16
// (startup_rollback_test.go), while what main is responsible for — performing
// those steps in that order and not reaching a later one after an earlier one
// failed — is what the structural assertions pin down here.
//
// Requirements: 2.12, 4.12, 5.2, 5.18, 9.5, 9.6, 13.11
//
// Every package-level identifier added by this file is prefixed ord.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ---------------------------------------------------------------------------
// The startup steps
// ---------------------------------------------------------------------------

// ordStep is one step of the startup sequence: how to recognize its call in
// run()'s AST, plus labels for failure messages.
type ordStep struct {
	// label is the step's role in the design's startup table.
	label string
	// call is how the step is written in main.go, quoted in failures.
	call string
	// match recognizes the step's call expression.
	match func(*ast.CallExpr) bool
	// fallible marks the steps whose failure must abort startup, i.e. the steps
	// that require an error guard which returns.
	fallible bool
}

// ordSteps lists the startup steps IN THE ORDER REQUIRED, which is the partial
// order of task 17.8 plus the three steps that sit between its links in main.go
// (the Startup_Gate's creation, the Bot_Manager's construction and the final
// Serve). "registry complete → first WebSocket → all ready → SMTP bind" is
// covered by Register < StartAll < Listen: StartAll starts the first WebSocket
// and returns only once every App is ready, so a single call bounds both links.
//
// Indices are referenced by name through ordIndex, never numerically.
var ordSteps = []ordStep{
	{"config validation (requirements 2.12, 13.11)", "config.Load", ordPkgCall("config", "Load"), true},
	{"database open", "db.New", ordPkgCall("db", "New"), true},
	{"schema migration (requirement 5.2)", "Migrate", ordMethodCall("Migrate"), true},
	{"Orphan_App_ID warning", "warnOrphanAppIDs", ordPlainCall("warnOrphanAppIDs"), true},
	{"interrupted broadcast recovery", "RecoverInterruptedBroadcasts", ordMethodCall("RecoverInterruptedBroadcasts"), true},
	{"routing map load (requirement 4.12)", "core.Init", ordMethodCall("Init"), true},
	{"Startup_Gate created closed", "lark.NewStartupGate", ordPkgCall("lark", "NewStartupGate"), false},
	{"Bot_Manager construction", "lark.NewManager", ordPkgCall("lark", "NewManager"), true},
	{"App_Registry registration (requirement 9.5)", "reg.Register", ordMethodCall("Register"), true},
	{"WebSocket start and all-ready wait (requirement 9.6)", "mgr.StartAll", ordMethodCall("StartAll"), true},
	{"SMTP bind (requirement 9.6)", "smtpSrv.Listen", ordMethodCall("Listen"), true},
	{"Startup_Gate open", "gate.Open", ordMethodCall("Open"), false},
	{"SMTP serve", "smtpSrv.Serve", ordMethodCall("Serve"), false},
}

// ordIndex maps a step's call text to its position in ordSteps, so an assertion
// names the step it means instead of an index that silently shifts when a step is
// inserted.
func ordIndex(t *testing.T, call string) int {
	t.Helper()
	for i, s := range ordSteps {
		if s.call == call {
			return i
		}
	}
	t.Fatalf("no startup step named %q in ordSteps", call)
	return -1
}

// ---------------------------------------------------------------------------
// Structural assertions over run()
// ---------------------------------------------------------------------------

// TestOrdStartupSequenceIsOrdered asserts the partial order of task 17.8 over
// run(): every step happens exactly once, they appear in the required order, and
// run()'s control flow is plain top-to-bottom (no goto, no label), which is what
// makes source order equal execution order.
//
// Requirements: 2.12, 4.12, 5.2, 9.5, 9.6, 13.11
func TestOrdStartupSequenceIsOrdered(t *testing.T) {
	fset, run := ordRunDecl(t)

	// A backward jump would break the "source order is execution order"
	// reasoning every assertion in this file rests on.
	ast.Inspect(run, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.BranchStmt:
			if s.Tok == token.GOTO {
				t.Errorf("%s: run() contains a goto; the startup order assertions require straight-line control flow",
					fset.Position(s.Pos()))
			}
		case *ast.LabeledStmt:
			t.Errorf("%s: run() contains the label %q; the startup order assertions require straight-line control flow",
				fset.Position(s.Pos()), s.Label.Name)
		}
		return true
	})

	calls := ordStepCalls(t, fset, run)
	for i := 1; i < len(ordSteps); i++ {
		prev, cur := calls[i-1], calls[i]
		if prev.Pos() < cur.Pos() {
			continue
		}
		t.Errorf("startup order violated: %s (%s, line %d) must run BEFORE %s (%s, line %d)",
			ordSteps[i-1].call, ordSteps[i-1].label, fset.Position(prev.Pos()).Line,
			ordSteps[i].call, ordSteps[i].label, fset.Position(cur.Pos()).Line)
	}

	// The Startup_Gate opens exactly once in the whole process (requirement
	// 9.14); a second Open anywhere in main.go would mean the one-shot
	// "everything is ready" signal is being made somewhere else too.
	opens := ordFindCalls(ordFile(t, fset), ordMethodCall("Open"))
	if len(opens) != 1 {
		t.Errorf("main.go calls .Open() %d time(s), want exactly 1 (the single gate.Open of requirement 9.14)", len(opens))
	}
}

// TestOrdStartupFailureReturnsBeforeLaterSteps asserts that each fallible step is
// followed by an error guard that RETURNS, and that the return sits before the
// later steps. That is the structural form of the three "and nothing after it
// runs" clauses task 17.8 asks for:
//
//   - a config validation failure returns before db.New, the migration, the
//     Bot_Manager and the SMTP bind, so no migration runs, no App's WebSocket is
//     built and the SMTP port is never bound (requirements 2.12, 13.11);
//   - a routing-map load failure returns before the Bot_Manager and the SMTP bind
//     (requirement 4.12);
//   - a migration failure returns before the routing-map load, the registration
//     and the SMTP bind (requirement 5.2);
//   - a registration failure returns before any WebSocket starts (requirement
//     9.5), and a StartAll failure returns before the SMTP bind and before the
//     gate opens (requirement 9.6).
func TestOrdStartupFailureReturnsBeforeLaterSteps(t *testing.T) {
	fset, run := ordRunDecl(t)
	calls := ordStepCalls(t, fset, run)

	guards := make([]token.Pos, len(ordSteps))
	for i, step := range ordSteps {
		if !step.fallible {
			continue
		}
		ret, ok := ordGuardReturn(run, calls[i])
		if !ok {
			t.Errorf("%s: %s (%s) has no error guard that returns; its failure must abort startup",
				fset.Position(calls[i].Pos()), step.call, step.label)
			continue
		}
		guards[i] = ret
	}

	// Each entry: the failing step, and the steps that must therefore be
	// unreachable.
	for _, c := range []struct {
		failed string
		unpaid []string
	}{
		{"config.Load", []string{"db.New", "Migrate", "lark.NewManager", "smtpSrv.Listen"}},
		{"Migrate", []string{"core.Init", "reg.Register", "smtpSrv.Listen"}},
		{"core.Init", []string{"lark.NewManager", "smtpSrv.Listen"}},
		{"reg.Register", []string{"mgr.StartAll", "smtpSrv.Listen"}},
		{"mgr.StartAll", []string{"smtpSrv.Listen", "gate.Open"}},
		{"smtpSrv.Listen", []string{"gate.Open", "smtpSrv.Serve"}},
	} {
		failed := ordIndex(t, c.failed)
		ret := guards[failed]
		if ret == token.NoPos {
			continue // already reported above
		}
		for _, name := range c.unpaid {
			later := ordIndex(t, name)
			if ret < calls[later].Pos() {
				continue
			}
			t.Errorf("a %s failure returns at line %d, which is NOT before %s at line %d: startup would continue past a failed step",
				c.failed, fset.Position(ret).Line, name, fset.Position(calls[later].Pos()).Line)
		}
	}
}

// ordStepCalls resolves every step of ordSteps to its single call expression in
// run(). A step that is missing, or that appears more than once, is fatal: the
// ordering assertions compare one position per step, and "twice" would mean the
// sequence is not the straight line they assume.
func ordStepCalls(t *testing.T, fset *token.FileSet, run *ast.FuncDecl) []*ast.CallExpr {
	t.Helper()
	out := make([]*ast.CallExpr, len(ordSteps))
	for i, step := range ordSteps {
		found := ordFindCalls(run, step.match)
		if len(found) != 1 {
			lines := make([]string, 0, len(found))
			for _, c := range found {
				lines = append(lines, strconv.Itoa(fset.Position(c.Pos()).Line))
			}
			t.Fatalf("run() calls %s (%s) %d time(s) (lines %s), want exactly 1",
				step.call, step.label, len(found), strings.Join(lines, ","))
		}
		out[i] = found[0]
	}
	return out
}

// ordGuardReturn returns the position of the return statement that aborts startup
// when call fails. Two shapes occur in run(), and both are accepted:
//
//	if err := step(); err != nil { ...; return ... }   // guard in the same stmt
//	v, err := step(); if err != nil { ... return ... } // guard in the next stmt
//
// The search is anchored on run()'s top-level statement list, so the guard of a
// call inside the registration loop is found on the loop statement itself.
func ordGuardReturn(run *ast.FuncDecl, call *ast.CallExpr) (token.Pos, bool) {
	stmts := run.Body.List
	for i, stmt := range stmts {
		if stmt.Pos() > call.Pos() || call.End() > stmt.End() {
			continue
		}
		if ret, ok := ordFirstReturnAfter(stmt, call.End()); ok {
			return ret, true
		}
		if i+1 < len(stmts) {
			return ordFirstReturnAfter(stmts[i+1], call.End())
		}
		return token.NoPos, false
	}
	return token.NoPos, false
}

// ordFirstReturnAfter returns the position of the earliest return statement
// inside stmt that begins after after.
func ordFirstReturnAfter(stmt ast.Stmt, after token.Pos) (token.Pos, bool) {
	best := token.NoPos
	ast.Inspect(stmt, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok || ret.Pos() <= after {
			return true
		}
		if best == token.NoPos || ret.Pos() < best {
			best = ret.Pos()
		}
		return true
	})
	return best, best != token.NoPos
}

// ordFindCalls collects every call expression under node that match accepts.
func ordFindCalls(node ast.Node, match func(*ast.CallExpr) bool) []*ast.CallExpr {
	var out []*ast.CallExpr
	ast.Inspect(node, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && match(call) {
			out = append(out, call)
		}
		return true
	})
	return out
}

// ordPkgCall matches pkg.fn(...), e.g. config.Load.
func ordPkgCall(pkg, fn string) func(*ast.CallExpr) bool {
	return func(call *ast.CallExpr) bool {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != fn {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == pkg
	}
}

// ordMethodCall matches x.name(...) for any receiver expression, which is what
// lets db.NewMigrator(database).Migrate(ctx) be recognized by its method name.
func ordMethodCall(name string) func(*ast.CallExpr) bool {
	return func(call *ast.CallExpr) bool {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == name
	}
}

// ordPlainCall matches an unqualified name(...) call.
func ordPlainCall(name string) func(*ast.CallExpr) bool {
	return func(call *ast.CallExpr) bool {
		id, ok := call.Fun.(*ast.Ident)
		return ok && id.Name == name
	}
}

// ordFile parses main.go. `go test` runs with the package directory as the
// working directory, so the entry point is simply ./main.go.
func ordFile(t *testing.T, fset *token.FileSet) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(fset, "main.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	return f
}

// ordRunDecl parses main.go and returns run(), the function that owns the whole
// startup sequence.
func ordRunDecl(t *testing.T) (*token.FileSet, *ast.FuncDecl) {
	t.Helper()
	fset := token.NewFileSet()
	for _, decl := range ordFile(t, fset).Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Recv == nil && fn.Name.Name == "run" && fn.Body != nil {
			return fset, fn
		}
	}
	t.Fatal("main.go declares no func run(): the startup sequence moved, and these assertions no longer cover it")
	return nil, nil
}

// ---------------------------------------------------------------------------
// Observable-effect assertions: the two failure paths, through the real main
// ---------------------------------------------------------------------------

const (
	// ordChildEnv marks the re-executed test binary as the startup child.
	ordChildEnv = "ORD_STARTUP_CHILD"
	// ordConfigEnv carries the -config path the child must start with.
	ordConfigEnv = "ORD_STARTUP_CONFIG"
	// ordNoErrorMarker is printed only when run() returned nil, i.e. when startup
	// SUCCEEDED where it had to fail. It distinguishes "exited non-zero because
	// startup aborted" from "exited non-zero for some other reason".
	ordNoErrorMarker = "ORD_STARTUP_RETURNED_NO_ERROR"
	// ordSQLLengthLimitEnv, when set to a byte count, makes the child lower
	// SQLite's SQLITE_LIMIT_SQL_LENGTH to it on every connection it opens,
	// before main() runs (ordLimitSQLLengthOnEveryConnection).
	ordSQLLengthLimitEnv = "ORD_STARTUP_SQL_LENGTH_LIMIT"
)

// ordLaterStageMarkers are log fragments that only a stage AFTER the routing-map
// load can emit. They are matched as prose fragments rather than parsed fields
// because none of them is an App_ID — the value class that makes substring
// matching meaningless (requirement 15.26) — and they are chosen so no earlier
// stage can produce them.
var ordLaterStageMarkers = []string{
	"app ready:",       // logAppSummaries, after the SMTP bind
	"startup complete", // logGlobalSummary, after gate.Open
	"smtp listen:",     // a bind was attempted and failed
}

// TestOrdConfigFailureSkipsMigrationWSAndSMTP drives the real entry point with a
// configuration that fails requirement 2's validation and asserts, by observable
// effect, that startup ran NO migration, built NO App's WebSocket, never bound
// the SMTP port, and exited with a non-zero code (requirements 2.12, 13.11).
//
// The evidence:
//   - mail.db does not exist. The file is created by db.New, and the migration
//     can only run after db.New, so its absence rules out both.
//   - the one fatal line names the config stage, and no line names a later one.
//     The configured SMTP port is occupied by this test for the child's whole
//     lifetime, so an early bind could not have succeeded quietly: it would have
//     produced an `smtp listen:` failure instead.
//   - the exit code is non-zero and run() did not return nil.
func TestOrdConfigFailureSkipsMigrationWSAndSMTP(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	port := ordOccupyPort(t)

	// platform "bogus" is neither feishu nor lark, so per-App validation rejects
	// it (requirement 2.13) and config.Load returns before anything else happens.
	cfgPath := ordWriteConfig(t, dir, dataDir, port, "bogus")

	out := ordRunStartup(t, cfgPath)

	if out.exitCode == 0 {
		t.Errorf("startup exited 0 for an invalid configuration, want a non-zero code (requirement 13.11); output:\n%s", out.output)
	}
	if strings.Contains(out.output, ordNoErrorMarker) {
		t.Errorf("startup returned no error for an invalid configuration; output:\n%s", out.output)
	}
	if !strings.Contains(out.output, "load config:") {
		t.Errorf("the fatal line does not name the config stage, so the abort cannot be attributed to validation; output:\n%s", out.output)
	}

	if _, err := os.Stat(filepath.Join(dataDir, "mail.db")); !os.IsNotExist(err) {
		t.Errorf("%s exists after an invalid configuration (stat error: %v); the database must not be opened and no migration must run (requirements 2.12, 13.11)",
			filepath.Join(dataDir, "mail.db"), err)
	}
	for _, marker := range append([]string{"migration committed", "migration skipped", "recovered_interrupted="}, ordLaterStageMarkers...) {
		if strings.Contains(out.output, marker) {
			t.Errorf("startup reached a stage after config validation (log contains %q); output:\n%s", marker, out.output)
		}
	}
	// Every Bot_Manager and Bot log line is prefixed "lark:", so its absence is
	// the observable form of "no App's WebSocket was built".
	if strings.Contains(out.output, "lark:") {
		t.Errorf("startup reached the Lark layer after a config validation failure; output:\n%s", out.output)
	}
}

// TestOrdRoutingMapLoadFailureSkipsSMTP drives the real entry point against a
// database whose domain_user table can no longer serve the routing-map query, and
// asserts startup aborts at that stage with a non-zero exit code and WITHOUT
// binding the SMTP port (requirement 4.12).
//
// The scenario is built with the production code: a real migrated database (so
// Schema_Version already equals the target and the migration is skipped, leaving
// the failure to the routing-map load), whose domain_user.lark_id column is then
// renamed. The harness verifies both halves of that setup before the child runs —
// AppIDsInUse must still succeed, SelectAllDomainUser must now fail — so the test
// cannot silently degrade into "aborted somewhere earlier".
func TestOrdRoutingMapLoadFailureSkipsSMTP(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	port := ordOccupyPort(t)
	cfgPath := ordWriteConfig(t, dir, dataDir, port, config.PlatformFeishu)

	ordBreakRoutingMapLoad(t, cfgPath)

	out := ordRunStartup(t, cfgPath)

	if out.exitCode == 0 {
		t.Errorf("startup exited 0 although the routing map could not be loaded, want a non-zero code (requirement 4.12); output:\n%s", out.output)
	}
	if strings.Contains(out.output, ordNoErrorMarker) {
		t.Errorf("startup returned no error although the routing map could not be loaded; output:\n%s", out.output)
	}
	if !strings.Contains(out.output, "initialize io:") || !strings.Contains(out.output, "load domain map:") {
		t.Errorf("the fatal line does not name the routing-map load, so the abort cannot be attributed to it; output:\n%s", out.output)
	}
	for _, marker := range ordLaterStageMarkers {
		if strings.Contains(out.output, marker) {
			t.Errorf("startup reached a stage after the routing-map load (log contains %q); the SMTP port must never be bound (requirement 4.12); output:\n%s",
				marker, out.output)
		}
	}
}

// ---------------------------------------------------------------------------
// The migration connection's failed pragma restore, through the real main
// ---------------------------------------------------------------------------

// ordRestoreFirstStmt is the first statement of internal/db's restorePragmas,
// the one the migration-connection case makes fail. It is copied from
// migrate.go rather than shared (the function is unexported and must stay so);
// the premise check pins the text the limit is sized against, and should the
// production statement change, the child's fatal line stops naming this restore
// step and the case fails loudly rather than passing for another reason.
const ordRestoreFirstStmt = "PRAGMA legacy_alter_table=OFF"

// ordStatementsBeforeRestore are the statements the child issues on any
// connection before the restore, on a database already at the target version:
// db.New's journal-mode switch and Migrate's M1 user_version read. Migrate then
// returns at M2, so the next statement on the migration connection is the
// restore's. Each must stay under the limit, or startup would abort earlier.
var ordStatementsBeforeRestore = []string{"PRAGMA journal_mode=WAL", "PRAGMA user_version"}

// TestOrdMigrationPragmaRestoreFailureExitsNonZero is requirement 5.18's last
// clause — a failed pragma restore on the migration connection makes the
// PROCESS exit non-zero — observed on the real process (remediation requirement
// 2.34). internal/db's Property 22 proves Migrate returns the error, discards
// the connection and closes the pool; turning that error into an exit code is
// main's job, so the exit code is judged here, on the real main, in a child.
//
// How the restore is made to fail without a production hook. The child is this
// test binary; before calling main() it registers a modernc.org/sqlite
// connection hook that lowers SQLITE_LIMIT_SQL_LENGTH on every connection to one
// byte less than ordRestoreFirstStmt. SQLite itself then refuses that statement
// ("string or blob too big") while everything the startup path runs before it
// fits. The injecting driver of internal/db cannot be used here: db.New
// hard-codes the "sqlite" driver name, and the real driver is what ships.
//
// The database is migrated ahead of time, so the child's Migrate returns at M2
// and the restore error is the ONLY error it returns — the non-zero exit cannot
// be the migration's own failure. (The pool close that follows the discard also
// logs a failed final WAL checkpoint: that statement is over the limit too. It
// is logged, not fatal, and no assertion reads it.) The exit code alone cannot tell a restore
// abort from a later one (every startup abort exits 1, and a child can never get
// past step ⑩), so the one fatal line is required to name the migration stage
// and the restore step, exactly as the two cases above attribute theirs.
//
// Gated by ordChildGate (remediation requirement 3.6), never by
// TestOrdStartupChildProcess's skip condition.
//
// Validates: Requirements 5.18
func TestOrdMigrationPragmaRestoreFailureExitsNonZero(t *testing.T) {
	ordChildGate(t, "the migration-connection case runs the real main in a child process")

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	port := ordOccupyPort(t)
	cfgPath := ordWriteConfig(t, dir, dataDir, port, config.PlatformFeishu)

	limit := len(ordRestoreFirstStmt) - 1
	ordPrepareRestoreFailure(t, cfgPath, limit)

	out := ordRunStartupWith(t, cfgPath, ordChildOptions{
		Env: []string{ordSQLLengthLimitEnv + "=" + strconv.Itoa(limit)},
	})

	// The clause under test.
	if out.exitCode == 0 {
		t.Errorf("startup exited 0 although the migration connection's pragma restore failed, want a non-zero code (requirement 5.18); output:\n%s", out.output)
	}
	if strings.Contains(out.output, ordNoErrorMarker) {
		t.Errorf("startup returned no error although the migration connection's pragma restore failed; output:\n%s", out.output)
	}

	// Attribution: the restore failed on the migration connection, and that
	// failure is what ended startup.
	const restoreReason = "restore legacy_alter_table on migration connection"
	logged := p16LinesContaining(out.output, "migration connection pragma restore failed")
	if len(logged) != 1 || !strings.Contains(logged[0], restoreReason) {
		t.Errorf("want exactly 1 pragma restore error line naming %q, got %d: %q; output:\n%s",
			restoreReason, len(logged), logged, out.output)
	}
	fatal := p16LinesContaining(out.output, "fatal: ")
	if len(fatal) != 1 {
		t.Fatalf("the child printed %d fatal line(s), want exactly 1; output:\n%s", len(fatal), out.output)
	}
	for _, want := range []string{"fatal: migrate database: ", restoreReason} {
		if !strings.Contains(fatal[0], want) {
			t.Errorf("the fatal line does not contain %q, so the abort cannot be attributed to the migration connection's pragma restore: %s",
				want, fatal[0])
		}
	}
	t.Logf("child exited %d after %s; fatal line: %s", out.exitCode, out.elapsed.Round(time.Millisecond), fatal[0])

	// Migrate returned the error, so main neither reported a migration nor ran
	// any later step.
	for _, marker := range append([]string{"migration committed", "migration skipped", "recovered_interrupted=", "lark:"}, ordLaterStageMarkers...) {
		if strings.Contains(out.output, marker) {
			t.Errorf("startup went on past the failed pragma restore (log contains %q); output:\n%s", marker, out.output)
		}
	}
}

// ordPrepareRestoreFailure prepares the database of the migration-connection
// case and checks, with the real driver and before the child runs, the premises
// the case rests on:
//
//   - the database is at the target Schema_Version, so the child's Migrate
//     returns at M2 and has no error of its own;
//   - under the limit, every statement of ordStatementsBeforeRestore runs and
//     ordRestoreFirstStmt is refused.
//
// The limit is applied to one connection of a private pool here, never through
// the connection hook: the hook is process-wide and cannot be removed, so
// registering it in the parent would change every later test of this package.
func ordPrepareRestoreFailure(t *testing.T, configPath string, limit int) {
	t.Helper()
	ctx := context.Background()

	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("harness: config.Load: %v", err)
	}
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("harness: db.New: %v", err)
	}
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("harness: migrate: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("harness: close migrated database: %v", err)
	}

	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		t.Fatalf("harness: open raw handle: %v", err)
	}
	defer func() { _ = raw.Close() }()
	c, err := raw.Conn(ctx)
	if err != nil {
		t.Fatalf("harness: draw a connection: %v", err)
	}
	defer func() { _ = c.Close() }()

	var version int
	if err := c.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("harness: read user_version: %v", err)
	}
	if version != db.SchemaVersionTarget {
		t.Fatalf("harness: user_version = %d, want %d: the child's Migrate would do real work and could fail on its own",
			version, db.SchemaVersionTarget)
	}

	if err := ordLimitSQLLength(ctx, c, limit); err != nil {
		t.Fatalf("harness: set SQLITE_LIMIT_SQL_LENGTH=%d: %v", limit, err)
	}
	for _, stmt := range ordStatementsBeforeRestore {
		rows, err := c.QueryContext(ctx, stmt)
		if err != nil {
			t.Fatalf("harness: %q is refused under SQLITE_LIMIT_SQL_LENGTH=%d (%v), so the child would abort before the restore",
				stmt, limit, err)
		}
		_ = rows.Close()
	}
	if _, err := c.ExecContext(ctx, ordRestoreFirstStmt); err == nil {
		t.Fatalf("harness: %q still runs under SQLITE_LIMIT_SQL_LENGTH=%d, so the child's restore would not fail",
			ordRestoreFirstStmt, limit)
	}
}

// ordLimitSQLLength lowers SQLITE_LIMIT_SQL_LENGTH on c: SQLite then refuses to
// prepare any statement longer than limit bytes.
//
// SQLite measures EVERY statement it parses against that limit, including the
// CREATE statements it re-parses when it loads a connection's schema — so a
// connection limited before its schema is loaded reports the database as
// malformed on its first schema-dependent statement (observed:
// "malformed database schema (sqlite_master) - string or blob too big"). The
// schema is therefore loaded first, by reading sqlite_master; only statements
// issued afterwards are measured. Nothing on the startup path changes the
// schema before the restore, so the loaded schema is not read again.
func ordLimitSQLLength(ctx context.Context, c *sql.Conn, limit int) error {
	var objects int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&objects); err != nil {
		return fmt.Errorf("load the schema: %w", err)
	}
	_, err := sqlite.Limit(c, sqlite3.SQLITE_LIMIT_SQL_LENGTH, limit)
	return err
}

// ordLimitSQLLengthOnEveryConnection registers, process-wide, a connection hook
// of the real SQLite driver that applies ordLimitSQLLength to every connection
// opened from now on — including every connection main's pool will open. Only
// the startup child calls it, and only when the parent asked for it.
func ordLimitSQLLengthOnEveryConnection(limit int) {
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		dc, ok := conn.(driver.Conn)
		if !ok {
			return fmt.Errorf("ord: the connection hook got a %T, not a driver.Conn", conn)
		}
		// sqlite.Limit takes an *sql.Conn and the hook holds the bare driver
		// connection, so a private pool whose connector hands out exactly this
		// connection bridges the two. That pool is never closed: closing it
		// would close the physical connection main's pool is about to use.
		carrier, err := sql.OpenDB(ordConnCarrier{conn: dc}).Conn(context.Background())
		if err != nil {
			return err
		}
		defer func() { _ = carrier.Close() }()
		return ordLimitSQLLength(context.Background(), carrier, limit)
	})
}

// ordConnCarrier is a driver.Connector that hands out one existing connection.
type ordConnCarrier struct{ conn driver.Conn }

func (c ordConnCarrier) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }
func (c ordConnCarrier) Driver() driver.Driver                        { return &sqlite.Driver{} }

// ---------------------------------------------------------------------------
// The startup-child harness (shared by every cmd/bot exit-code test)
// ---------------------------------------------------------------------------
//
// ordRunStartup / ordRunStartupWith, ordChildOptions, ordOutcome and
// ordChildGate are this package's ONE way to observe a real process exit code:
// the test binary is re-executed, the child runs the real main() against a
// configuration the parent prepared, and the parent judges the exit code and the
// output. Besides the three failure paths of this file (the third is the
// migration-connection case of remediation requirement 2.34), Property 16's
// App-startup failure case (startup_rollback_test.go, remediation requirement
// 2.33) reuses it; a new exit-code case should do the same rather than grow a
// second harness.
//
// How a case is gated. TestOrdStartupChildProcess is the CHILD half and skips
// in every ordinary run (it only acts when ordChildEnv is set, i.e. inside a
// child) — that skip is one of the suite's two expected SKIPs and says nothing
// about whether the exit-code cases ran. The PARENT cases never consult
// ordChildEnv: each calls ordChildGate first, whose only condition holds in
// every CI run (see ordChildGate), and otherwise runs unconditionally.

const (
	// ordChildTimeout is the default bound on one startup child: long enough for
	// an App-startup failure, which by design waits out each App's own 30 second
	// readiness budget (requirements 2.8, 9.7), with room for -race.
	ordChildTimeout = 90 * time.Second
)

// ordOutcome is what a startup child left behind.
type ordOutcome struct {
	exitCode int
	output   string
	// elapsed is the child's wall-clock lifetime, from start to exit.
	elapsed time.Duration
}

// ordChildOptions adjusts one startup child. The zero value is the plain child
// of ordRunStartup.
type ordChildOptions struct {
	// DropEnv names variables removed from the inherited environment before Env
	// is applied. Names match case-insensitively, because the Windows
	// environment is case-insensitive and because some consumers read both
	// spellings (net/http reads HTTPS_PROXY and https_proxy, NO_PROXY and
	// no_proxy), so dropping only one spelling would leave the other in force.
	DropEnv []string
	// Env holds extra NAME=value entries appended after the inherited
	// environment, so they win over any inherited entry of the same name.
	Env []string
	// Timeout bounds the child's whole run; zero means ordChildTimeout.
	Timeout time.Duration
}

// ordRunStartup re-executes this test binary as the startup child and returns its
// exit code and combined output. The child runs main() itself, so the exit code
// is the process exit code requirements 13.11 and 4.12 talk about, not a
// test-level approximation of it.
func ordRunStartup(t *testing.T, configPath string) ordOutcome {
	t.Helper()
	return ordRunStartupWith(t, configPath, ordChildOptions{})
}

// ordRunStartupWith is ordRunStartup with the child's environment and time
// budget adjusted by opts.
func ordRunStartupWith(t *testing.T, configPath string, opts ordChildOptions) ordOutcome {
	t.Helper()

	timeout := opts.Timeout
	if timeout == 0 {
		timeout = ordChildTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// The child's own -test.timeout stays below the parent's deadline, so a hung
	// child dies with a goroutine dump in its output instead of being killed
	// silently by the context.
	childTimeout := timeout * 2 / 3
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOrdStartupChildProcess$", "-test.timeout="+childTimeout.String())
	env := ordDropEnv(os.Environ(), opts.DropEnv)
	env = append(env, opts.Env...)
	cmd.Env = append(env, ordChildEnv+"=1", ordConfigEnv+"="+configPath)

	start := time.Now()
	output, err := cmd.CombinedOutput()
	elapsed := time.Since(start)

	if ctx.Err() != nil {
		t.Fatalf("the startup child did not exit within %s; it must abort rather than proceed. Output:\n%s", timeout, output)
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
	default:
		t.Fatalf("run the startup child: %v; output:\n%s", err, output)
	}

	code := 0
	if exitErr != nil {
		code = exitErr.ExitCode()
	}
	return ordOutcome{exitCode: code, output: string(output), elapsed: elapsed}
}

// ordDropEnv returns env without the entries whose name matches one of names,
// compared case-insensitively.
func ordDropEnv(env, names []string) []string {
	if len(names) == 0 {
		return env
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, n := range names {
			if strings.EqualFold(name, n) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

// ordChildGate is the gate of every PARENT exit-code case. It deliberately does
// not look at ordChildEnv — that variable is TestOrdStartupChildProcess's
// switch, and a parent case keyed on it would never run outside a child, which
// is exactly the vacuous pass remediation requirement 3.6 forbids.
//
// Its one skip condition is -short: an App-startup failure takes each App's
// full 30 second readiness budget, which a quick local loop may opt out of. CI
// never passes -short (.github/workflows/ci.yml runs `go test -race ./...`), and
// neither does the suite's verification command, so there the gate always holds
// and the case runs. What the harness itself needs — a re-executable test binary
// — is checked with Fatalf rather than skipped: its absence is a broken harness,
// not an environment to tolerate.
func ordChildGate(t *testing.T, why string) {
	t.Helper()
	if testing.Short() {
		t.Skipf("-short: %s", why)
	}
	if info, err := os.Stat(os.Args[0]); err != nil || info.IsDir() {
		t.Fatalf("the test binary %q cannot be re-executed as a startup child (stat: %v)", os.Args[0], err)
	}
}

// TestOrdStartupChildProcess is the child half of ordRunStartup: it hands main()
// the -config the parent prepared and calls it. It is a no-op unless the parent
// asked for it.
//
// flag.CommandLine is replaced because the testing package already registered its
// own flags on the process-wide set and run() registers -config on it; a fresh set
// plus a synthetic os.Args is what lets the real main() parse the parent's
// argument. Reaching the line after main() means run() returned nil, which is
// itself a finding, so it is reported through a marker the parent looks for.
func TestOrdStartupChildProcess(t *testing.T) {
	if os.Getenv(ordChildEnv) != "1" {
		t.Skip("helper process for ordRunStartup; not a standalone test")
	}
	configPath := os.Getenv(ordConfigEnv)
	if configPath == "" {
		t.Fatalf("%s is empty: the parent did not pass a configuration path", ordConfigEnv)
	}
	if raw := os.Getenv(ordSQLLengthLimitEnv); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			t.Fatalf("%s=%q is not a positive byte count", ordSQLLengthLimitEnv, raw)
		}
		ordLimitSQLLengthOnEveryConnection(limit)
	}

	os.Args = []string{"bot", "-config", configPath}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)

	main()

	fmt.Println(ordNoErrorMarker)
}

// ---------------------------------------------------------------------------
// Scenario setup
// ---------------------------------------------------------------------------

// ordOccupyPort binds a loopback port and keeps it bound for the rest of the
// test, returning its number. Putting it in a child's mailin configuration makes
// "the child bound the SMTP port" observable: the bind cannot succeed, so a
// premature attempt shows up as an `smtp listen:` failure instead of the expected
// earlier stage.
func ordOccupyPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy a port: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// ordWriteConfig writes a two-App config.json into dir, with the given data_dir,
// mailin port and platform for BOTH Apps, and returns its path. The platform is a
// parameter so the same writer produces the valid configuration of the
// routing-map scenario and the invalid one of the config-failure scenario.
//
// Nothing is created under dataDir here: its emptiness is what the config-failure
// test reads as "the database was never opened".
func ordWriteConfig(t *testing.T, dir, dataDir string, port int, platform string) string {
	t.Helper()
	return ordWriteConfigPlatforms(t, dir, dataDir, port, platform, platform)
}

// ordWriteConfigPlatforms is ordWriteConfig with a platform of its own for each
// of the two Apps (ord-a, then ord-b), so a child can serve a mixed deployment
// (requirement 1.13) in which each App addresses its own platform's endpoint.
func ordWriteConfigPlatforms(t *testing.T, dir, dataDir string, port int, platformA, platformB string) string {
	t.Helper()
	body := `{
	  "default_lang": "en",
	  "data_dir": ` + strconv.Quote(filepath.ToSlash(dataDir)) + `,
	  "mail_domain": "greet.example.com",
	  "mailin": {"host": "127.0.0.1", "port": ` + strconv.Itoa(port) + `},
	  "apps": [
	    {
	      "id": "ord-a",
	      "platform": ` + strconv.Quote(platformA) + `,
	      "mail_domain": "a.example.com",
	      "app_id": "lark-ord-a",
	      "app_secret": "secret-ord-a"
	    },
	    {
	      "id": "ord-b",
	      "platform": ` + strconv.Quote(platformB) + `,
	      "mail_domain": "b.example.com",
	      "app_id": "lark-ord-b",
	      "app_secret": "secret-ord-b"
	    }
	  ]
	}`
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// ordBreakRoutingMapLoad prepares the database of the requirement 4.12 scenario:
// a fully migrated database (Schema_Version at the target, so startup SKIPS the
// migration) whose domain_user.lark_id column has been renamed, which is exactly
// the column db.SelectAllDomainUser — the routing-map load — selects.
//
// Renaming one column rather than dropping the table keeps every earlier startup
// step working, so the abort lands on the routing-map load and nowhere else. That
// is verified here, not assumed: AppIDsInUse (the Orphan scan) must still
// succeed, and SelectAllDomainUser must now fail.
func ordBreakRoutingMapLoad(t *testing.T, configPath string) {
	t.Helper()
	ctx := context.Background()

	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("harness: config.Load: %v", err)
	}

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("harness: db.New: %v", err)
	}
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("harness: migrate: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("harness: close migrated database: %v", err)
	}

	// A raw handle, because internal/db keeps its pool private and deliberately
	// exposes no DDL. The driver is registered by internal/db's blank import.
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		t.Fatalf("harness: open raw handle: %v", err)
	}
	if _, err := raw.ExecContext(ctx, `ALTER TABLE domain_user RENAME COLUMN lark_id TO lark_id_renamed`); err != nil {
		_ = raw.Close()
		t.Fatalf("harness: rename domain_user.lark_id: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("harness: close raw handle: %v", err)
	}

	// Both halves of the scenario, checked before the child runs.
	probe, err := db.New(cfg)
	if err != nil {
		t.Fatalf("harness: reopen prepared database: %v", err)
	}
	defer func() {
		if err := probe.Close(); err != nil {
			t.Fatalf("harness: close probe: %v", err)
		}
	}()
	if _, err := probe.AppIDsInUse(ctx); err != nil {
		t.Fatalf("harness: the Orphan scan must still succeed, otherwise startup aborts before the routing-map load: %v", err)
	}
	if _, err := probe.SelectAllDomainUser(ctx); err == nil {
		t.Fatal("harness: the routing-map load still succeeds, so the requirement 4.12 scenario is not set up")
	}
}
