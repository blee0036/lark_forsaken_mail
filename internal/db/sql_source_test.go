package db

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/testutil"
)

// This file is the source-level smoke test of requirements 4.8 and 4.16. It is
// the compensating control for the two invariants the database itself cannot
// enforce (design invariants I5 and I6, and the rejected-alternative note that
// replaces a BEFORE UPDATE trigger on domain_user with "no such statement plus a
// source-level test"):
//
//   - I6 / requirement 4.8: every user-scoped read or write that touches one of
//     the seven App-dimensioned tables is SCOPED by app_id — app_id is a WHERE
//     condition column or an INSERT written column — and no statement keys on
//     lark_id alone, or on (lark_id, target) alone. Naming app_id only in a
//     projection list, a GROUP BY or an ORDER BY does not scope anything: such a
//     read keyed by lark_id returns every App's rows for that user
//     (multi-app-support-remediation 2.29).
//   - I5 / requirement 4.16: domain_user.app_id and domain_user.lark_id are never
//     rewritten in place by an UPDATE. Re-homing a domain is DELETE + INSERT, so
//     the composite foreign key of default_domain and its ON DELETE CASCADE stay
//     consistent.
//
// How it reads the source (and why it does not produce false positives):
//
//   - The scan root is the whole module: every NON-test .go file under the
//     directory holding go.mod (testutil.ModuleSourceFiles), not just this
//     package, so SQL written anywhere in the repository is judged. Test files
//     are left out because they build deliberately malformed SQL to prove the
//     production code rejects it. Paths in failure messages are relative to the
//     module root ("internal/db/domain.go:115").
//   - SQL text is recovered from the AST, not with a line grep, so a statement
//     assembled by `+` concatenation (the three block tables, the migration copy
//     statements) is reassembled into one string. Operands that are not string
//     literals become a {{name}} placeholder; a statement carrying a placeholder
//     where a table name belongs is treated as touching the seven tables, which
//     is the conservative reading (the dynamic table names in the module come
//     from internal/db's blockTables and migrationTables and from the legacy
//     fixture's own table loop).
//   - A candidate is only treated as a statement when it starts with an
//     UPPERCASE SELECT / INSERT INTO / UPDATE ... SET / DELETE FROM. Every SQL
//     keyword in the module is uppercase and every error/log message is
//     lowercase ("insert domain: %w", "select by domain: %w"), so this is what
//     keeps wrapped-error strings out of the statement set.
//   - DDL is deliberately out of scope. schema.go's CREATE TABLE bodies are
//     const fragments spliced in behind a placeholder (`CREATE TABLE "x" {{body}}`),
//     and DROP / ALTER ... RENAME / CREATE INDEX / PRAGMA / SAVEPOINT are not
//     read-write statements at all. The shape of the target schema is asserted
//     against what SQLite actually built, by migrate_schema_test.go — asserting
//     it here from the DDL strings would only restate schema.go.
//   - The migration's "<table>__v2" staging names ARE in scope: the suffix is
//     stripped with the production migrationTableSuffix constant, so each copy
//     statement is checked under its logical table. All six of them list app_id
//     as a written column, which is exactly what requirement 5.4 demands.
//
// Two exceptions exist, and both are enumerable and self-justifying rather than
// escape hatches:
//
//   - sqlsrcExempt: seven statements are deliberately NOT user-scoped and are
//     exempted by EXACT normalized text, each with the requirement that makes it
//     a whole-database read. The list is asserted to be fully used, so an entry
//     that stops matching (because the statement was reworded) fails instead of
//     rotting.
//   - sqlsrcLegacySchemaFiles: files that build the PRE-migration (v1) schema,
//     which has no app_id column by construction. This is a scope rule, not a
//     whitelist: TestSQLSourceLegacyClassificationIsJustified requires each
//     member to carry v1 CREATE TABLE statements without app_id for every table
//     it writes, and pins how many statements the class absorbs.
//
// Every package-level identifier added by this file is prefixed with sqlsrc.

// sqlsrcSevenTables is the fixed set of App-dimensioned tables of requirement
// 5.4 / needs 4.1-4.6. It is spelled out rather than taken from migrationTables
// so a future edit to the production list cannot silently shrink what this test
// polices; sqlsrcTableListMatchesProduction keeps the two in sync.
var sqlsrcSevenTables = []string{
	"block_domain",
	"block_receiver",
	"block_sender",
	"broadcast_job",
	"default_domain",
	"domain_user",
	"user_settings",
}

// sqlsrcNonUserTables are tables outside the App dimension. A statement whose
// only tables are these is not a user-data statement and is skipped. The four
// pragma table-valued functions are the schema probes of the legacy fixture
// (testutil's v1 snapshot reads table_info / index_list / index_info /
// foreign_key_list through them); like sqlite_master they describe structure,
// not any App's rows.
var sqlsrcNonUserTables = map[string]bool{
	"sqlite_master":           true,
	"pragma_table_info":       true,
	"pragma_index_list":       true,
	"pragma_index_info":       true,
	"pragma_foreign_key_list": true,
}

// sqlsrcExempt maps the exact normalized text of a deliberately whole-database
// statement to the reason it is not scoped by app_id. Requirement 4.8 governs
// "user-related" reads and writes; these seven are cross-App by specification,
// and every value names the requirement that authorizes it, so each entry can be
// checked against the specification one by one.
//
// The list is enumerated, not a pattern: an exact-text key stops matching the
// moment its statement is reworded, and TestSQLSourceStatementsCarryAppID fails
// on any entry that no longer matches a real statement.
//
// The last four read app_id as a RESULT column (or a grouping dimension), never
// as a filter. The pre-2.29 judgement ("app_id appears anywhere") let them pass
// on their projection lists; the tightened one does not, which is why they are
// listed here rather than smuggled through by a weaker rule.
var sqlsrcExempt = map[string]string{
	// CountAllDomains, internal/db/domain.go.
	"SELECT COUNT(*) FROM domain_user": "CountAllDomains reports whole-database stats across every App_ID, not one user's rows",

	// RecoverInterruptedBroadcasts, internal/db/broadcast.go.
	"UPDATE broadcast_job SET status = ?, updated_at = ? WHERE status IN (?, ?)": "RecoverInterruptedBroadcasts must sweep EVERY App_ID, including Orphan_App_IDs (requirement 10.8)",

	// countTableRows, internal/db/migrate.go.
	"SELECT COUNT(*) FROM {{physicalName}}": "countTableRows is the migration row-count probe of requirement 5.7; its table name is a migrationTables entry, with or without the __v2 suffix",

	// SelectAllDomainUser, internal/db/domain.go:247.
	"SELECT domain, app_id, lark_id FROM domain_user ORDER BY domain": "SelectAllDomainUser loads the routing map whole, Orphan_App_ID rows included (requirement 4.9); app_id is a RESULT column, not a filter",

	// AppIDsInUse, internal/db/db.go:141. The statement is a per-table UNION
	// assembled with strings.Builder, so the AST walk recovers only this fragment.
	"SELECT app_id FROM": "AppIDsInUse computes the union of app_id over every App-dimensioned table to find Orphan_App_IDs (requirement 5.10); it must read every App_ID",

	// broadcastCountLeftovers, internal/db/broadcast.go:304.
	"SELECT app_id, COUNT(*) FROM broadcast_job WHERE status IN (?, ?) GROUP BY app_id": "broadcastCountLeftovers counts startup-recovery leftovers of EVERY App_ID, Orphans included (requirement 10.8); app_id is the grouping dimension",

	// SelectByDomain, internal/db/domain.go:115 — InsertDomain's owner read-back
	// (domain.go:59-63).
	"SELECT app_id, lark_id FROM domain_user WHERE domain = ?": "SelectByDomain is InsertDomain's owner read-back: it tells the same User_Key's idempotent re-bind (requirement 6.4) from a domain bound to ANY other User_Key, other Apps' open_ids included (requirement 6.5), so narrowing it by app_id would report a cross-App owner as bindable; domain is the whole-database primary key (requirement 4.1), so the domain key alone already pins one row",
}

// sqlsrcLegacySchemaFiles are non-test files that build the PRE-migration (v1)
// schema. Requirement 4.8 governs the multi-App target schema; a v1-schema
// statement has no app_id column to condition on BY CONSTRUCTION, and giving it
// one would destroy the migration's input fixture. This is a SCOPE rule, not an
// exemption and not a directory whitelist: membership is per file and is
// machine-checked by TestSQLSourceLegacyClassificationIsJustified, which requires
// the file to contain, for every seven-table it touches, a CREATE TABLE whose
// column list does NOT include app_id — so a file cannot be put here to dodge
// the predicate unless it really carries the v1 DDL.
//
// Keys are module-relative, slash-separated paths, as sqlsrcSourceFiles lists
// them.
var sqlsrcLegacySchemaFiles = map[string]string{
	"internal/testutil/gen_v1fixture.go": "ApplyV1Fixture builds the v1 (no app_id) database the Migrator consumes, and v1TableDDL is its verbatim pre-migration DDL; the snapshot read serves both schemas",
}

// sqlsrcLegacyStatementCount pins how many in-scope statements the legacy class
// absorbs (gen_v1fixture.go: the five v1 INSERTs, one of them over the three
// block tables through a placeholder, and the whole-table snapshot SELECT), so a
// new statement in such a file is loud rather than silently unjudged.
const sqlsrcLegacyStatementCount = 6

// sqlsrcMinInScopeStatements is a floor on the number of in-scope statements the
// scan recovers across the module, before the exemptions and the legacy class
// take their share. A source-scanning test that quietly matches nothing passes
// vacuously; this is what makes that failure loud. It also bounds the statements
// the predicate itself judges: at least this floor minus the enumerated
// exemptions and the pinned legacy count.
//
// The module currently yields 37 (31 in internal/db, 6 in the legacy fixture);
// the floor keeps the margin of 3 the package-only floor (25 of 28) had.
const sqlsrcMinInScopeStatements = 34

// sqlsrcMinDynamicStatements is the floor on in-scope statements whose table
// name is a placeholder. Counted before exemptions, the module yields 7: the
// three block helpers of internal/db (insertBlock, deleteBlockOwned,
// selectUserBlock — the only route by which block_sender / block_domain /
// block_receiver statements enter the scan), the migration's copy statement and
// row-count probe, and the legacy fixture's block INSERT and snapshot SELECT.
// The floor keeps the margin of 2 the package-only floor (3 of 5) had.
const sqlsrcMinDynamicStatements = 5

// sqlsrcStmt is one recovered SQL statement: its normalized text plus where it
// was found, so a failure names a file and line rather than just a string.
type sqlsrcStmt struct {
	file string
	line int
	text string
}

func (s sqlsrcStmt) String() string { return s.file + ":" + strconv.Itoa(s.line) }

var (
	// sqlsrcWhitespaceRe collapses the newlines and tabs of multi-line raw
	// string SQL so a statement has one canonical text.
	sqlsrcWhitespaceRe = regexp.MustCompile(`\s+`)

	// sqlsrcStmtShapeRe recognizes the four read-write shapes. The keywords must
	// be uppercase: that is what separates SQL from lowercase error messages.
	sqlsrcStmtShapeRe = regexp.MustCompile(`^(?:SELECT\b|INSERT\s+INTO\b|UPDATE\s+\S+\s+SET\b|DELETE\s+FROM\b)`)

	// sqlsrcTableRe finds the table names a statement touches, either quoted,
	// bare, or as a {{placeholder}}.
	sqlsrcTableRe = regexp.MustCompile(`(?i)\b(?:FROM|INTO|UPDATE|JOIN)\s+(\{\{[A-Za-z0-9_]+\}\}|[A-Za-z_][A-Za-z0-9_]*)`)

	sqlsrcAppIDRe  = regexp.MustCompile(`\bapp_id\b`)
	sqlsrcLarkIDRe = regexp.MustCompile(`\blark_id\b`)

	// sqlsrcInsertColsRe captures an INSERT's explicit column list.
	sqlsrcInsertColsRe = regexp.MustCompile(`^INSERT\s+INTO\s+\S+\s*\(([^)]*)\)`)

	// sqlsrcUpdateRe splits an UPDATE into its table and its assignment list.
	sqlsrcUpdateRe = regexp.MustCompile(`^UPDATE\s+(\S+)\s+SET\s+(.*)$`)

	// sqlsrcWhereRe / sqlsrcWhereEndRe delimit a condition region; a statement
	// may have several (a subquery brings its own).
	sqlsrcWhereRe    = regexp.MustCompile(`(?i)\bWHERE\b`)
	sqlsrcWhereEndRe = regexp.MustCompile(`(?i)\b(?:ORDER\s+BY|GROUP\s+BY|LIMIT|RETURNING)\b`)

	// sqlsrcConflictRe captures the columns of an ON CONFLICT key, which is a
	// key the statement is scoped by just as much as a WHERE equality is.
	sqlsrcConflictRe = regexp.MustCompile(`(?i)\bON\s+CONFLICT\s*\(([^)]*)\)`)

	// sqlsrcCondColRe picks the left-hand column of every comparison in a
	// condition region.
	sqlsrcCondColRe = regexp.MustCompile(`(?i)([A-Za-z_][A-Za-z0-9_.]*)\s*(?:<>|!=|<=|>=|=|<|>|\bIN\b|\bIS\b|\bLIKE\b|\bGLOB\b)`)

	// sqlsrcRawOwnerUpdateRe is the second net for requirement 4.16: it runs over
	// the raw file text, so it also catches an owner-column UPDATE assembled in a
	// way the AST literal walk cannot reassemble (fmt.Sprintf, strings.Builder).
	sqlsrcRawOwnerUpdateRe = regexp.MustCompile(`(?is)UPDATE\s+"?domain_user(?:__v2)?"?\s+SET\s+([^;]{0,200})`)

	sqlsrcOwnerAssignRe = regexp.MustCompile(`(?i)\b(app_id|lark_id)\s*=`)
)

// sqlsrcTableKeywords are words that follow FROM/INTO/UPDATE without being table
// names. "SET" is the one that actually occurs, in ON CONFLICT ... DO UPDATE SET.
var sqlsrcTableKeywords = map[string]bool{"set": true}

// ---------------------------------------------------------------------------
// Requirement 4.8 — app_id in every user-scoped statement
// ---------------------------------------------------------------------------

// TestSQLSourceStatementsCarryAppID asserts that every read or write statement in
// the module's non-test source that touches one of the seven tables is scoped by
// app_id — app_id is a WHERE condition column or an INSERT written column — and
// that every INSERT into one of them lists app_id among the columns it writes
// (requirement 4.8, design invariant I6; multi-app-support-remediation 2.29).
//
// Statements of a sqlsrcLegacySchemaFiles member are the v1 schema and are not
// judged here (TestSQLSourceLegacyClassificationIsJustified polices that class);
// statements listed in sqlsrcExempt are judged by their requirement instead.
func TestSQLSourceStatementsCarryAppID(t *testing.T) {
	var (
		inScope, checked int
		exemptionHit     = map[string]bool{}
	)
	for _, s := range sqlsrcCollect(t) {
		if !sqlsrcInScope(s.text) {
			continue
		}
		inScope++
		if sqlsrcIsLegacySchema(s) {
			continue
		}
		if _, ok := sqlsrcExempt[s.text]; ok {
			exemptionHit[s.text] = true
			continue
		}
		checked++

		if !sqlsrcCarriesAppID(s.text) {
			t.Errorf("%s: statement touches an App-dimensioned table but app_id is neither a WHERE condition column nor an INSERT written column (requirement 4.8); an app_id that is only projected, grouped or ordered by does not scope the statement:\n\t%s",
				s, s.text)
		}
		if cols, ok := sqlsrcInsertColumns(s.text); ok && !slices.Contains(cols, "app_id") {
			t.Errorf("%s: INSERT does not write app_id (requirement 4.8); columns=%v:\n\t%s",
				s, cols, s.text)
		}
	}

	if inScope < sqlsrcMinInScopeStatements {
		t.Errorf("only %d in-scope statement(s) found across the module, want at least %d: the scanner is probably no longer recognizing the module's SQL",
			inScope, sqlsrcMinInScopeStatements)
	}
	if floor := sqlsrcMinInScopeStatements - len(sqlsrcExempt) - sqlsrcLegacyStatementCount; checked < floor {
		t.Errorf("only %d statement(s) were judged by the predicate, want at least %d (the in-scope floor minus %d exemptions and %d legacy-schema statements)",
			checked, floor, len(sqlsrcExempt), sqlsrcLegacyStatementCount)
	}
	for text, why := range sqlsrcExempt {
		if !exemptionHit[text] {
			t.Errorf("stale exemption never matched any statement (reword it or drop it): %q\n\treason on file: %s", text, why)
		}
	}
}

// ---------------------------------------------------------------------------
// Requirement 4.8 — no lark_id-only scoping
// ---------------------------------------------------------------------------

// TestSQLSourceNoLarkIDOnlyConditions asserts that no statement is keyed on
// lark_id without app_id. Requirement 4.8 names two forbidden shapes — lark_id
// alone, and (lark_id, target) alone — and both are instances of "lark_id appears
// among the keys but app_id does not", which is what is checked here: a key set
// of {lark_id} or {lark_id, target} fails, and so would {lark_id, request_id} or
// any other App-blind variant of the same mistake.
//
// "Keys" means the columns compared in a WHERE region plus the columns of an
// ON CONFLICT target, table qualifiers stripped, since an upsert is scoped by its
// conflict key exactly as a read is scoped by its WHERE.
func TestSQLSourceNoLarkIDOnlyConditions(t *testing.T) {
	var withLarkKey int
	for _, s := range sqlsrcCollect(t) {
		if !sqlsrcInScope(s.text) {
			continue
		}
		keys := sqlsrcKeyColumns(s.text)
		if !keys["lark_id"] {
			continue
		}
		withLarkKey++
		if !keys["app_id"] {
			t.Errorf("%s: statement keys on lark_id without app_id (requirement 4.8); keys=%v:\n\t%s",
				s, sqlsrcSortedKeys(keys), s.text)
		}
	}
	if withLarkKey == 0 {
		t.Error("no statement keyed on lark_id was found at all: the key extraction is broken, so this test would pass vacuously")
	}
}

// ---------------------------------------------------------------------------
// Requirement 4.16 — domain_user ownership is never UPDATEd in place
// ---------------------------------------------------------------------------

// TestSQLSourceNoDomainUserOwnerUpdate asserts that no statement of the form
// UPDATE domain_user SET app_id ... or UPDATE domain_user SET lark_id ... exists
// (requirement 4.16, design invariant I5). Re-homing a domain must be expressed
// as DELETE + INSERT so that default_domain's composite foreign key and its
// ON DELETE CASCADE stay consistent.
//
// It checks twice: over the statements recovered from the AST, and over the raw
// file text, so an owner-column UPDATE built by some route the literal walk does
// not reassemble is caught as well.
func TestSQLSourceNoDomainUserOwnerUpdate(t *testing.T) {
	for _, s := range sqlsrcCollect(t) {
		table, assigns, ok := sqlsrcUpdateAssignments(s.text)
		if !ok || table != "domain_user" {
			continue
		}
		for _, col := range assigns {
			if col == "app_id" || col == "lark_id" {
				t.Errorf("%s: UPDATE domain_user SET %s is forbidden (requirement 4.16); express a re-home as DELETE + INSERT:\n\t%s",
					s, col, s.text)
			}
		}
	}

	root, files := sqlsrcSourceFiles(t)
	for _, file := range files {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, m := range sqlsrcRawOwnerUpdateRe.FindAllStringSubmatch(string(src), -1) {
			assigns := m[1]
			if i := sqlsrcWhereRe.FindStringIndex(assigns); i != nil {
				assigns = assigns[:i[0]]
			}
			if loc := sqlsrcOwnerAssignRe.FindStringSubmatch(assigns); loc != nil {
				t.Errorf("%s: raw source contains UPDATE domain_user SET %s (requirement 4.16):\n\t%s",
					file, loc[1], sqlsrcNormalize(m[0]))
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Scan coverage
// ---------------------------------------------------------------------------

// TestSQLSourceScanCoverage guards the scanner itself. The failure mode of a
// source-level assertion is not a false alarm, it is silence: a refactor that
// changes how SQL is spelled leaves the checks above matching nothing and passing
// for the wrong reason. So this asserts the scan actually reaches the four
// literally named tables and the placeholder route that carries the three block
// tables, and that every table it skips is skipped for a recorded reason — over
// the whole module, legacy-schema files included.
func TestSQLSourceScanCoverage(t *testing.T) {
	perTable := map[string]int{}
	dynamic := 0
	for _, s := range sqlsrcCollect(t) {
		tables, isDynamic := sqlsrcTables(s.text)
		if !sqlsrcInScope(s.text) {
			// Skipped statements must be skipped for a known reason. An
			// unrecognized table name here means a new table entered the module
			// without anyone deciding whether requirement 4.8 applies to it.
			for _, tb := range tables {
				if !sqlsrcNonUserTables[tb] {
					t.Errorf("%s: statement touches unclassified table %q; add it to sqlsrcSevenTables or sqlsrcNonUserTables:\n\t%s",
						s, tb, s.text)
				}
			}
			continue
		}
		if isDynamic {
			dynamic++
		}
		for _, tb := range tables {
			if slices.Contains(sqlsrcSevenTables, tb) {
				perTable[tb]++
			}
		}
	}

	// domain_user, default_domain, user_settings and broadcast_job are named
	// literally in the package. The three block tables are not: their statements
	// take the table as a parameter, so they are counted through the dynamic
	// route below.
	for _, tb := range []string{"broadcast_job", "default_domain", "domain_user", "user_settings"} {
		if perTable[tb] == 0 {
			t.Errorf("no statement found for table %s: the scan is not seeing this package's SQL any more", tb)
		}
	}
	if dynamic < sqlsrcMinDynamicStatements {
		t.Errorf("found %d statement(s) with a placeholder table name, want at least %d (the three block helpers among them)",
			dynamic, sqlsrcMinDynamicStatements)
	}
}

// TestSQLSourceTableListMatchesProduction ties sqlsrcSevenTables to the
// production migrationTables list, so adding an eighth App-dimensioned table
// cannot leave this file policing only seven.
func TestSQLSourceTableListMatchesProduction(t *testing.T) {
	got := slices.Clone(migrationTables)
	sort.Strings(got)
	if !slices.Equal(got, sqlsrcSevenTables) {
		t.Errorf("migrationTables and sqlsrcSevenTables disagree:\n\tproduction = %v\n\ttest       = %v", got, sqlsrcSevenTables)
	}
}

// ---------------------------------------------------------------------------
// The legacy-schema scope class
// ---------------------------------------------------------------------------

// TestSQLSourceLegacyClassificationIsJustified makes sqlsrcLegacySchemaFiles a
// rule that has to be earned rather than a list a file can be added to in order
// to dodge requirement 4.8 (multi-app-support-remediation 3.28, Finding F-073).
// It asserts three things:
//
//  1. every member really builds the v1 schema: it declares a CREATE TABLE for
//     one of the seven tables, none of its seven-table CREATE TABLE column lists
//     mentions app_id, and every seven-table its absorbed statements touch has
//     such a declaration in the same file (a placeholder table name demands all
//     seven, since it may be any of them);
//  2. the class absorbs exactly sqlsrcLegacyStatementCount in-scope statements,
//     so a new statement in a member file is loud rather than silently unjudged;
//  3. the class is non-empty and no member is stale: each is a non-test source
//     file of the module and each really contributes statements.
func TestSQLSourceLegacyClassificationIsJustified(t *testing.T) {
	if len(sqlsrcLegacySchemaFiles) == 0 {
		t.Fatal("sqlsrcLegacySchemaFiles is empty: remove the class together with this test rather than leave an unused scope rule behind")
	}

	root, files := sqlsrcSourceFiles(t)
	absorbed := map[string][]sqlsrcStmt{}
	total := 0
	for _, s := range sqlsrcCollect(t) {
		if sqlsrcInScope(s.text) && sqlsrcIsLegacySchema(s) {
			absorbed[s.file] = append(absorbed[s.file], s)
			total++
		}
	}
	if total != sqlsrcLegacyStatementCount {
		var list []string
		for _, file := range slices.Sorted(maps.Keys(absorbed)) {
			for _, s := range absorbed[file] {
				list = append(list, s.String()+"  "+s.text)
			}
		}
		t.Errorf("the legacy-schema class absorbs %d in-scope statement(s), want exactly %d: a statement entered or left a v1-schema file without anyone deciding which schema it belongs to:\n\t%s",
			total, sqlsrcLegacyStatementCount, strings.Join(list, "\n\t"))
	}

	for _, file := range slices.Sorted(maps.Keys(sqlsrcLegacySchemaFiles)) {
		if !slices.Contains(files, file) {
			t.Errorf("legacy-schema member %q is not a non-test .go file of the module (stale or misspelled)", file)
			continue
		}
		if len(absorbed[file]) == 0 {
			t.Errorf("legacy-schema member %q contributes no in-scope statement: the entry is stale", file)
		}

		ddl := map[string]bool{}
		for _, c := range sqlsrcCollectStrings(t, root, []string{file}, sqlsrcCreateTableRe.MatchString) {
			table, columns := sqlsrcCreateTable(c.text)
			if !slices.Contains(sqlsrcSevenTables, table) {
				continue
			}
			if sqlsrcAppIDRe.MatchString(columns) {
				t.Errorf("%s: CREATE TABLE %s declares app_id — that is the multi-App target schema, which requirement 4.8 governs, so this file is not a v1-schema file:\n\t%s",
					c, table, c.text)
				continue
			}
			ddl[table] = true
		}
		if len(ddl) == 0 {
			t.Errorf("legacy-schema member %q declares no app_id-free CREATE TABLE for any of the seven tables: it does not build the v1 schema", file)
			continue
		}
		for _, s := range absorbed[file] {
			tables, dynamic := sqlsrcTables(s.text)
			need := tables
			if dynamic {
				need = sqlsrcSevenTables
			}
			for _, tb := range need {
				if slices.Contains(sqlsrcSevenTables, tb) && !ddl[tb] {
					t.Errorf("%s: statement touches %s, but %s declares no app_id-free CREATE TABLE for it, so nothing shows this statement targets the v1 schema:\n\t%s",
						s, tb, file, s.text)
				}
			}
		}
	}
}

// TestSQLSourceRuleSelfCheck exercises the analyzer itself against synthetic
// statements. The assertions above can only fail on a real violation if the
// scanner's classification, key extraction and shape recognition work, and a
// package that is currently clean gives them no chance to demonstrate that — so
// the violations requirements 4.8 and 4.16 forbid are constructed here and the
// analyzer is required to flag them.
func TestSQLSourceRuleSelfCheck(t *testing.T) {
	t.Run("scope", func(t *testing.T) {
		cases := []struct {
			stmt string
			want bool
		}{
			{"SELECT domain FROM domain_user WHERE app_id = ? AND lark_id = ?", true},
			{"INSERT INTO {{table}} (app_id, lark_id, target) VALUES (?, ?, ?)", true},
			{"INSERT INTO domain_user__v2 (domain, app_id, lark_id) SELECT domain, ?, lark_id FROM domain_user", true},
			{"SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?", false},
		}
		for _, c := range cases {
			if got := sqlsrcInScope(c.stmt); got != c.want {
				t.Errorf("sqlsrcInScope(%q) = %v, want %v", c.stmt, got, c.want)
			}
		}
	})

	t.Run("statement shape", func(t *testing.T) {
		// Lowercase wrapped-error text must not be mistaken for SQL, and real
		// statements must be recognized.
		for _, s := range []string{"insert domain: %w", "select by domain: %w", "delete %s: %w", "db: invalid block table %q"} {
			if sqlsrcStmtShapeRe.MatchString(sqlsrcNormalize(s)) {
				t.Errorf("error message %q was mistaken for a SQL statement", s)
			}
		}
		for _, s := range []string{
			"SELECT app_id FROM domain_user",
			"INSERT INTO domain_user (domain, app_id, lark_id) VALUES (?, ?, ?)",
			"UPDATE broadcast_job SET status = ? WHERE app_id = ?",
			"DELETE FROM block_sender WHERE app_id = ?",
		} {
			if !sqlsrcStmtShapeRe.MatchString(s) {
				t.Errorf("statement %q was not recognized", s)
			}
		}
	})

	// projection_only_app_id_is_detectable is the bug condition of root cause
	// D-R1: requirement 4.8 asks whether app_id SCOPES the statement — whether it
	// is a condition column or a written column — but the judgement in use asks
	// only whether the token app_id occurs anywhere in the text, so naming the
	// column in the SELECT list is enough to satisfy it. The counterexample below
	// reads another App's rows by lark_id alone and still passes.
	//
	// The check calls sqlsrcCarriesAppID itself rather than restating the rule,
	// because a copy of the rule would go on passing after the real one drifted.
	//
	// Validates: Requirements 1.29, 2.29
	t.Run("projection_only_app_id_is_detectable", func(t *testing.T) {
		const counterexample = "SELECT app_id, domain FROM domain_user WHERE lark_id = ?"

		// The premises: the statement is in scope, app_id is NOT among its keys,
		// and it is not an INSERT, so the projection list is the only place app_id
		// appears.
		if !sqlsrcInScope(counterexample) {
			t.Fatalf("test fixture is wrong: %q is not in scope", counterexample)
		}
		if keys := sqlsrcKeyColumns(counterexample); keys["app_id"] {
			t.Fatalf("test fixture is wrong: %q keys on app_id (%v)", counterexample, sqlsrcSortedKeys(keys))
		}
		if _, isInsert := sqlsrcInsertColumns(counterexample); isInsert {
			t.Fatalf("test fixture is wrong: %q is an INSERT", counterexample)
		}

		if sqlsrcCarriesAppID(counterexample) {
			t.Errorf("the requirement 4.8 judgement accepted %q: app_id appears only in the"+
				" projection list, so the read is keyed by lark_id alone and returns every"+
				" App's rows for that user. A statement passes this rule only when app_id is"+
				" a condition column or a written column (requirement 2.29)", counterexample)
		}
	})

	t.Run("missing app_id is detectable", func(t *testing.T) {
		bad := "SELECT target FROM block_sender WHERE lark_id = ? AND target = ?"
		if sqlsrcCarriesAppID(bad) {
			t.Fatalf("test fixture is wrong: %q mentions app_id", bad)
		}
		if !sqlsrcInScope(bad) {
			t.Errorf("a lark_id-only read of block_sender was classified out of scope: %q", bad)
		}
		cols, ok := sqlsrcInsertColumns("INSERT INTO user_settings (lark_id, lang) VALUES (?, ?)")
		if !ok || slices.Contains(cols, "app_id") {
			t.Errorf("an INSERT without app_id was not detected: cols=%v ok=%v", cols, ok)
		}
	})

	t.Run("lark_id-only keys are detectable", func(t *testing.T) {
		cases := []struct {
			stmt string
			want []string
		}{
			// The two shapes requirement 4.8 names explicitly.
			{"SELECT domain FROM domain_user WHERE lark_id = ?", []string{"lark_id"}},
			{"DELETE FROM block_sender WHERE lark_id = ? AND target = ?", []string{"lark_id", "target"}},
			// The compliant forms, including an upsert scoped by its conflict key.
			{"SELECT domain FROM domain_user WHERE app_id = ? AND lark_id = ?", []string{"app_id", "lark_id"}},
			{"INSERT INTO user_settings (app_id, lark_id, lang) VALUES (?, ?, ?) ON CONFLICT(app_id, lark_id) DO UPDATE SET lang = excluded.lang WHERE user_settings.lang_source <> ?",
				[]string{"app_id", "lang_source", "lark_id"}},
		}
		for _, c := range cases {
			if got := sqlsrcSortedKeys(sqlsrcKeyColumns(c.stmt)); !slices.Equal(got, c.want) {
				t.Errorf("sqlsrcKeyColumns(%q) = %v, want %v", c.stmt, got, c.want)
			}
		}
	})

	t.Run("owner UPDATE is detectable", func(t *testing.T) {
		cases := []struct {
			stmt  string
			table string
			cols  []string
		}{
			{"UPDATE domain_user SET app_id = ? WHERE domain = ?", "domain_user", []string{"app_id"}},
			{"UPDATE domain_user SET lark_id = ?, app_id = ? WHERE domain = ?", "domain_user", []string{"lark_id", "app_id"}},
			{"UPDATE domain_user__v2 SET lark_id = ?", "domain_user", []string{"lark_id"}},
			{"UPDATE broadcast_job SET status = ? WHERE app_id = ? AND request_id = ?", "broadcast_job", []string{"status"}},
		}
		for _, c := range cases {
			table, cols, ok := sqlsrcUpdateAssignments(c.stmt)
			if !ok || table != c.table || !slices.Equal(cols, c.cols) {
				t.Errorf("sqlsrcUpdateAssignments(%q) = (%q, %v, %v), want (%q, %v, true)",
					c.stmt, table, cols, ok, c.table, c.cols)
			}
		}

		// The raw-source second net must fire on the same shape, and must not
		// fire on an UPDATE that leaves the ownership columns alone.
		raw := "res, err := tx.ExecContext(ctx, `UPDATE domain_user SET app_id = ? WHERE domain = ?`, appID, domain)"
		m := sqlsrcRawOwnerUpdateRe.FindStringSubmatch(raw)
		if m == nil {
			t.Fatalf("raw owner-update regex did not match %q", raw)
		}
		if !sqlsrcOwnerAssignRe.MatchString(m[1]) {
			t.Errorf("raw owner-update regex matched but the assignment check missed app_id in %q", m[1])
		}
		if m := sqlsrcRawOwnerUpdateRe.FindStringSubmatch("UPDATE domain_user SET domain = ? WHERE app_id = ? AND lark_id = ?"); m != nil {
			assigns := m[1]
			if i := sqlsrcWhereRe.FindStringIndex(assigns); i != nil {
				assigns = assigns[:i[0]]
			}
			if sqlsrcOwnerAssignRe.MatchString(assigns) {
				t.Errorf("an UPDATE that assigns only domain was reported as an ownership rewrite: %q", assigns)
			}
		}
	})
}

// TestSQLSourceJudgementNeedsConditionOrWrittenColumn pins both sides of the
// tightened requirement 4.8 judgement (multi-app-support-remediation 2.29): it
// still says yes to the compliant shapes the module uses, and says no to every
// other place app_id can be named without scoping the statement — beyond the
// projection-only counterexample of TestSQLSourceRuleSelfCheck, a GROUP BY, an
// ORDER BY, and an UPDATE's SET list. An UPDATE assigning app_id does not count:
// the rule accepts the written columns of an INSERT only, and such an UPDATE
// keyed by lark_id is the lark_id-only shape requirement 4.8 forbids.
func TestSQLSourceJudgementNeedsConditionOrWrittenColumn(t *testing.T) {
	cases := []struct {
		stmt string
		want bool
	}{
		{"SELECT domain FROM domain_user WHERE app_id = ? AND lark_id = ? ORDER BY domain", true},
		{"DELETE FROM {{table}} WHERE app_id = ? AND lark_id = ? AND target = ?", true},
		{"UPDATE broadcast_job SET status = ? WHERE app_id = ? AND request_id = ?", true},
		{"INSERT INTO domain_user (domain, app_id, lark_id) VALUES (?, ?, ?) ON CONFLICT(domain) DO NOTHING", true},
		{"INSERT INTO domain_user__v2 (domain, app_id, lark_id) SELECT domain, ?, lark_id FROM domain_user", true},

		{"SELECT app_id, COUNT(*) FROM broadcast_job WHERE status IN (?, ?) GROUP BY app_id", false},
		{"SELECT domain FROM domain_user WHERE lark_id = ? ORDER BY app_id", false},
		{"UPDATE user_settings SET app_id = ? WHERE lark_id = ?", false},
		{"INSERT INTO user_settings (lark_id, lang) SELECT lark_id, lang FROM user_settings WHERE lark_id = ? ORDER BY app_id", false},
	}
	for _, c := range cases {
		if got := sqlsrcCarriesAppID(c.stmt); got != c.want {
			t.Errorf("sqlsrcCarriesAppID(%q) = %v, want %v", c.stmt, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Scanning helpers
// ---------------------------------------------------------------------------

// sqlsrcSourceFiles is the scan root: the module root (the directory holding
// go.mod, found by walking up from this package's directory) and every non-test
// .go file under it, as sorted, slash-separated, root-relative paths. The
// resolution is the shared testutil.ModuleSourceFiles, which the other
// source-level guards of the module reuse; it skips only .git and excludes no
// package directory.
func sqlsrcSourceFiles(t *testing.T) (root string, files []string) {
	t.Helper()
	return testutil.ModuleSourceFiles(t)
}

// sqlsrcCollect parses every non-test file of the module and returns the SQL
// read-write statements found in it, normalized.
func sqlsrcCollect(t *testing.T) []sqlsrcStmt {
	t.Helper()
	root, files := sqlsrcSourceFiles(t)
	return sqlsrcCollectStrings(t, root, files, sqlsrcStmtShapeRe.MatchString)
}

// sqlsrcIsLegacySchema reports whether s was found in a sqlsrcLegacySchemaFiles
// member, i.e. belongs to the v1 schema rather than to requirement 4.8's domain.
func sqlsrcIsLegacySchema(s sqlsrcStmt) bool {
	_, ok := sqlsrcLegacySchemaFiles[s.file]
	return ok
}

// sqlsrcCollectStrings parses the given root-relative files and returns every
// normalized string the AST walk recovers (a string literal, or a `+` chain
// folded into one) for which keep reports true. File names in the result are
// the root-relative paths, so positions render as "internal/db/domain.go:115".
func sqlsrcCollectStrings(t *testing.T, root string, files []string, keep func(string) bool) []sqlsrcStmt {
	t.Helper()
	var stmts []sqlsrcStmt
	fset := token.NewFileSet()
	for _, file := range files {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		f, err := parser.ParseFile(fset, file, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		record := func(text string, pos token.Pos) {
			text = sqlsrcNormalize(text)
			if !keep(text) {
				return
			}
			p := fset.Position(pos)
			stmts = append(stmts, sqlsrcStmt{file: file, line: p.Line, text: text})
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.BinaryExpr:
				if e.Op != token.ADD {
					return true
				}
				text, hasLit := sqlsrcFlatten(e)
				if !hasLit {
					return true // not a string concatenation; keep descending
				}
				record(text, e.Pos())
				return false // operands are already folded into text
			case *ast.BasicLit:
				if e.Kind != token.STRING {
					return true
				}
				v, err := strconv.Unquote(e.Value)
				if err != nil {
					return true
				}
				record(v, e.Pos())
				return false
			}
			return true
		})
	}
	return stmts
}

// sqlsrcFlatten reassembles a `+` chain into one string. String literals
// contribute their value; anything else contributes a {{name}} placeholder, so
// the shape of the statement around the unknown part survives. hasLit reports
// whether any string literal took part, which is how a numeric addition is told
// apart from a SQL concatenation.
func sqlsrcFlatten(expr ast.Expr) (text string, hasLit bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "{{lit}}", false
		}
		v, err := strconv.Unquote(e.Value)
		if err != nil {
			return "{{lit}}", false
		}
		return v, true
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "{{expr}}", false
		}
		l, lok := sqlsrcFlatten(e.X)
		r, rok := sqlsrcFlatten(e.Y)
		return l + r, lok || rok
	case *ast.ParenExpr:
		return sqlsrcFlatten(e.X)
	case *ast.Ident:
		return "{{" + e.Name + "}}", false
	case *ast.SelectorExpr:
		return "{{" + e.Sel.Name + "}}", false
	case *ast.CallExpr:
		return "{{" + sqlsrcCallName(e.Fun) + "}}", false
	default:
		return "{{expr}}", false
	}
}

// sqlsrcCallName is the placeholder name of a call expression: the function's
// own name, which is what makes a flattened statement readable in a failure
// message (`INSERT INTO {{migrationTableName}} ...`).
func sqlsrcCallName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	default:
		return "call"
	}
}

// sqlsrcNormalize collapses whitespace and drops SQLite's identifier quoting, so
// `"domain_user"` and domain_user compare equal and a multi-line raw string has
// one canonical single-line text.
func sqlsrcNormalize(s string) string {
	s = sqlsrcWhitespaceRe.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, `"`, "")
	return strings.TrimSpace(s)
}

// sqlsrcTables returns the logical tables a statement touches — the "__v2"
// migration suffix stripped with the production constant — and whether any table
// name was a placeholder.
func sqlsrcTables(stmt string) (tables []string, dynamic bool) {
	seen := map[string]bool{}
	for _, m := range sqlsrcTableRe.FindAllStringSubmatch(stmt, -1) {
		name := strings.ToLower(m[1])
		if strings.HasPrefix(name, "{{") {
			dynamic = true
			continue
		}
		if sqlsrcTableKeywords[name] {
			continue
		}
		name = strings.TrimSuffix(name, migrationTableSuffix)
		if !seen[name] {
			seen[name] = true
			tables = append(tables, name)
		}
	}
	sort.Strings(tables)
	return tables, dynamic
}

// sqlsrcInScope reports whether a statement has to satisfy requirement 4.8.
//
// A placeholder table name is in scope: the dynamic table names in the module
// come from blockTables, migrationTables and the legacy fixture's table loop, so
// treating them as the seven tables is the conservative reading. A statement from
// which no table name could be recovered at all (a fragment written through
// strings.Builder) is also in scope, so nothing escapes by being hard to parse.
// Only a statement whose tables are all known and none of them App-dimensioned —
// sqlite_master, the pragma table-valued functions — is skipped.
func sqlsrcInScope(stmt string) bool {
	tables, dynamic := sqlsrcTables(stmt)
	if dynamic || len(tables) == 0 {
		return true
	}
	for _, tb := range tables {
		if slices.Contains(sqlsrcSevenTables, tb) {
			return true
		}
	}
	return false
}

// sqlsrcCarriesAppID is the single judgement point of requirement 4.8's "every
// user-scoped statement is scoped by app_id": it answers, for one in-scope
// statement, whether that statement carries the App dimension.
//
// app_id carries the dimension only where it SCOPES the statement: as a column
// compared in a WHERE region (sqlsrcWhereColumns), or as a column an INSERT
// writes (sqlsrcInsertColumns). Anywhere else — the projection list, GROUP BY,
// ORDER BY, the right-hand side of an UPDATE's SET — it is merely named, and a
// read such as `SELECT app_id, domain FROM domain_user WHERE lark_id = ?` still
// returns every App's rows for that user (multi-app-support-remediation 2.29).
//
// It is a named function rather than an inline expression so the self-check below
// can exercise the judgement itself — a rule whose only caller is the scan over a
// currently-clean package has no chance to demonstrate that it can still say no.
func sqlsrcCarriesAppID(stmt string) bool {
	if sqlsrcWhereColumns(stmt)["app_id"] {
		return true
	}
	cols, isInsert := sqlsrcInsertColumns(stmt)
	return isInsert && slices.Contains(cols, "app_id")
}

// sqlsrcCreateTableRe splits a normalized CREATE TABLE statement into its table
// name and its parenthesized column list.
var sqlsrcCreateTableRe = regexp.MustCompile(`^CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*\((.*)\)$`)

// sqlsrcCreateTable returns the logical table (the "__v2" suffix stripped) and
// the column list of a normalized CREATE TABLE statement, or "" when stmt is not
// one.
func sqlsrcCreateTable(stmt string) (table, columns string) {
	m := sqlsrcCreateTableRe.FindStringSubmatch(stmt)
	if m == nil {
		return "", ""
	}
	return strings.TrimSuffix(strings.ToLower(m[1]), migrationTableSuffix), m[2]
}

// sqlsrcInsertColumns returns the explicit column list of an INSERT, if it has
// one.
func sqlsrcInsertColumns(stmt string) ([]string, bool) {
	m := sqlsrcInsertColsRe.FindStringSubmatch(stmt)
	if m == nil {
		return nil, false
	}
	return sqlsrcSplitColumns(m[1]), true
}

// sqlsrcUpdateAssignments returns an UPDATE's target table (with the "__v2"
// suffix stripped) and the columns it assigns.
func sqlsrcUpdateAssignments(stmt string) (table string, columns []string, ok bool) {
	m := sqlsrcUpdateRe.FindStringSubmatch(stmt)
	if m == nil {
		return "", nil, false
	}
	table = strings.TrimSuffix(strings.ToLower(m[1]), migrationTableSuffix)

	assigns := m[2]
	if i := sqlsrcWhereRe.FindStringIndex(assigns); i != nil {
		assigns = assigns[:i[0]]
	}
	for _, part := range strings.Split(assigns, ",") {
		lhs, _, found := strings.Cut(part, "=")
		if !found {
			continue
		}
		if col := sqlsrcBareColumn(lhs); col != "" {
			columns = append(columns, col)
		}
	}
	return table, columns, true
}

// sqlsrcWhereColumns is the set of WHERE condition columns of a statement: the
// left-hand columns of every comparison in every WHERE region (a subquery brings
// its own), table qualifiers stripped.
func sqlsrcWhereColumns(stmt string) map[string]bool {
	cols := map[string]bool{}
	for _, region := range sqlsrcWhereRegions(stmt) {
		for _, m := range sqlsrcCondColRe.FindAllStringSubmatch(region, -1) {
			if col := sqlsrcBareColumn(m[1]); col != "" {
				cols[col] = true
			}
		}
	}
	return cols
}

// sqlsrcKeyColumns is the set of columns a statement is scoped by: its WHERE
// condition columns, plus the columns of an ON CONFLICT key.
func sqlsrcKeyColumns(stmt string) map[string]bool {
	keys := sqlsrcWhereColumns(stmt)
	for _, m := range sqlsrcConflictRe.FindAllStringSubmatch(stmt, -1) {
		for _, col := range sqlsrcSplitColumns(m[1]) {
			keys[col] = true
		}
	}
	return keys
}

// sqlsrcWhereRegions returns the text of every WHERE clause in stmt, each cut at
// the first ORDER BY / GROUP BY / LIMIT / RETURNING that follows it.
func sqlsrcWhereRegions(stmt string) []string {
	var regions []string
	rest := stmt
	for {
		loc := sqlsrcWhereRe.FindStringIndex(rest)
		if loc == nil {
			return regions
		}
		region := rest[loc[1]:]
		if end := sqlsrcWhereEndRe.FindStringIndex(region); end != nil {
			region = region[:end[0]]
		}
		regions = append(regions, region)
		rest = rest[loc[1]:]
	}
}

// sqlsrcSplitColumns splits a comma-separated column list into bare column
// names.
func sqlsrcSplitColumns(list string) []string {
	var cols []string
	for _, part := range strings.Split(list, ",") {
		if col := sqlsrcBareColumn(part); col != "" {
			cols = append(cols, col)
		}
	}
	return cols
}

// sqlsrcBareColumn strips whitespace and any table qualifier, so
// "user_settings.lang_source" and " o.domain " both reduce to the column name.
func sqlsrcBareColumn(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if i := strings.LastIndex(s, "."); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// sqlsrcSortedKeys renders a key set deterministically for failure messages.
func sqlsrcSortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
