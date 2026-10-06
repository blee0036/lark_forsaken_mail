package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/testutil"
)

// This file is the structural smoke test of the target schema (requirement
// 15.4). It does not read schema.go's DDL strings back: it asks SQLite what it
// actually built, through pragma table_info / index_list / index_info /
// foreign_key_list, and compares that against a hand-written expectation of
// requirements 4.1-4.6 and 4.15. A typo in the DDL that SQLite happily accepts
// (a missing NOT NULL, a primary key in the wrong order, an index that is not
// UNIQUE) is therefore caught here rather than in production.
//
// Every package-level identifier added by this file is prefixed with
// schemaSmoke to stay out of the way of the other migration test files, except
// those of the App_ID CHECK consistency section at the end of the file
// (TestAppIDCheckConsistency, multi-app-support-remediation 2.42), which are
// prefixed with idchk.

// schemaSmokeColumn is one pragma table_info row: the column's name, declared
// type, NOT NULL flag, default expression as written in the DDL ("" meaning no
// default at all) and its 1-based position in the primary key (0 = not part of
// it).
type schemaSmokeColumn struct {
	name    string
	typ     string
	notNull bool
	dflt    string
	pk      int
}

// schemaSmokeIndex is one pragma index_list row plus the column names the index
// covers, in index order.
type schemaSmokeIndex struct {
	name    string
	unique  bool
	origin  string // "c" declared CREATE INDEX, "pk" primary key, "u" UNIQUE constraint
	partial bool
	columns []string
}

// schemaSmokeFK is one pragma foreign_key_list row.
type schemaSmokeFK struct {
	seq      int
	table    string
	from     string
	to       string
	onUpdate string
	onDelete string
	match    string
}

// schemaSmokeBlockColumns is the shared expectation of the three structurally
// identical block list tables (requirement 4.4): app_id is part of the primary
// key, so the same (lark_id, target) pair may exist once per App.
var schemaSmokeBlockColumns = []schemaSmokeColumn{
	{name: "app_id", typ: "TEXT", notNull: true, pk: 1},
	{name: "lark_id", typ: "TEXT", notNull: true, pk: 2},
	{name: "target", typ: "TEXT", notNull: true, pk: 3},
}

// schemaSmokeWantColumns is the expected pragma table_info output of each of the
// seven tables, in column order.
var schemaSmokeWantColumns = map[string][]schemaSmokeColumn{
	// Requirement 4.1, 4.2: domain remains the primary key, so a domain is
	// globally unique and belongs to exactly one (app_id, lark_id) pair.
	"domain_user": {
		{name: "domain", typ: "TEXT", notNull: true, pk: 1},
		{name: "app_id", typ: "TEXT", notNull: true, pk: 0},
		{name: "lark_id", typ: "TEXT", notNull: true, pk: 0},
	},

	// Requirement 4.3: one default domain per (app_id, lark_id), domain still
	// unique database-wide.
	"default_domain": {
		{name: "app_id", typ: "TEXT", notNull: true, pk: 1},
		{name: "lark_id", typ: "TEXT", notNull: true, pk: 2},
		{name: "domain", typ: "TEXT", notNull: true, pk: 0},
	},

	// Requirement 4.4.
	"block_sender":   schemaSmokeBlockColumns,
	"block_domain":   schemaSmokeBlockColumns,
	"block_receiver": schemaSmokeBlockColumns,

	// Requirement 4.5: language preference is per (App, user).
	"user_settings": {
		{name: "app_id", typ: "TEXT", notNull: true, pk: 1},
		{name: "lark_id", typ: "TEXT", notNull: true, pk: 2},
		{name: "lang", typ: "TEXT", notNull: true, dflt: "''", pk: 0},
		{name: "lang_source", typ: "TEXT", notNull: true, dflt: "''", pk: 0},
	},

	// Requirement 4.6: the primary key is (app_id, request_id) and every v1
	// column survives unchanged.
	"broadcast_job": {
		{name: "app_id", typ: "TEXT", notNull: true, pk: 1},
		{name: "request_id", typ: "TEXT", notNull: true, pk: 2},
		{name: "message", typ: "TEXT", notNull: true, dflt: "''", pk: 0},
		{name: "status", typ: "TEXT", notNull: true, dflt: "'pending'", pk: 0},
		{name: "total", typ: "INTEGER", notNull: true, dflt: "0", pk: 0},
		{name: "sent", typ: "INTEGER", notNull: true, dflt: "0", pk: 0},
		{name: "failed", typ: "INTEGER", notNull: true, dflt: "0", pk: 0},
		{name: "error_summary", typ: "TEXT", notNull: true, dflt: "''", pk: 0},
		{name: "created_at", typ: "INTEGER", notNull: true, dflt: "0", pk: 0},
		{name: "updated_at", typ: "INTEGER", notNull: true, dflt: "0", pk: 0},
	},
}

// schemaSmokeWantPK is the primary key of each table, in key order. SQLite backs
// each of these with an implicit origin="pk" index because none of them is an
// INTEGER rowid alias, which is what lets the test read the key order back.
var schemaSmokeWantPK = map[string][]string{
	"domain_user":    {"domain"},
	"default_domain": {"app_id", "lark_id"},
	"block_sender":   {"app_id", "lark_id", "target"},
	"block_domain":   {"app_id", "lark_id", "target"},
	"block_receiver": {"app_id", "lark_id", "target"},
	"user_settings":  {"app_id", "lark_id"},
	"broadcast_job":  {"app_id", "request_id"},
}

// TestSchemaTargetTableColumns asserts the columns, declared types, NOT NULL
// flags, defaults and primary key positions of all seven tables after an empty
// database's first start (requirements 15.4, 4.1, 4.2, 4.3, 4.4, 4.5, 4.6).
func TestSchemaTargetTableColumns(t *testing.T) {
	d := newTestDB(t)

	if len(schemaSmokeWantColumns) != len(migrationTables) {
		t.Fatalf("expectation covers %d table(s), want %d (the seven tables of requirement 5.4)",
			len(schemaSmokeWantColumns), len(migrationTables))
	}

	for _, table := range migrationTables {
		want, ok := schemaSmokeWantColumns[table]
		if !ok {
			t.Errorf("no column expectation for table %q", table)
			continue
		}
		got := schemaSmokeTableColumns(t, d, table)
		if len(got) != len(want) {
			t.Errorf("%s has %d column(s) %v, want %d %v",
				table, len(got), schemaSmokeColumnNames(got), len(want), schemaSmokeColumnNames(want))
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s column %d = %+v, want %+v", table, i, got[i], want[i])
			}
		}
	}
}

// TestSchemaTargetIndexes asserts the index set of the target schema: the three
// declared indexes of targetIndexes exist with the right uniqueness and column
// order, the primary key of every table is backed in the declared key order, and
// default_domain's UNIQUE(domain) is in place. The UNIQUE index on
// (domain, app_id, lark_id) is the parent key default_domain's composite foreign
// key needs (requirements 4.15, 4.2, 4.3).
func TestSchemaTargetIndexes(t *testing.T) {
	d := newTestDB(t)

	byTable := make(map[string][]schemaSmokeIndex, len(migrationTables))
	for _, table := range migrationTables {
		byTable[table] = schemaSmokeIndexes(t, d, table)
	}

	// Declared (CREATE INDEX) indexes: exactly the ones in targetIndexes, no more.
	wantDeclared := []schemaSmokeIndex{
		{name: "domain_user_app_lark_idx", unique: false, origin: "c", columns: []string{"app_id", "lark_id"}},
		{name: "domain_user_domain_app_lark_uk", unique: true, origin: "c", columns: []string{"domain", "app_id", "lark_id"}},
		{name: "broadcast_job_status_idx", unique: false, origin: "c", columns: []string{"status"}},
	}
	if len(wantDeclared) != len(targetIndexes) {
		t.Fatalf("expectation covers %d declared index(es), want %d (targetIndexes)", len(wantDeclared), len(targetIndexes))
	}

	declared := make(map[string]schemaSmokeIndex)
	for _, table := range migrationTables {
		for _, idx := range byTable[table] {
			if idx.origin == "c" {
				declared[idx.name] = idx
			}
		}
	}
	if len(declared) != len(wantDeclared) {
		t.Errorf("found %d declared index(es) %v, want %d", len(declared), schemaSmokeIndexNames(declared), len(wantDeclared))
	}
	for _, want := range wantDeclared {
		got, ok := declared[want.name]
		if !ok {
			t.Errorf("declared index %q missing", want.name)
			continue
		}
		if got.unique != want.unique {
			t.Errorf("index %q unique = %v, want %v", want.name, got.unique, want.unique)
		}
		if got.partial {
			t.Errorf("index %q is partial, want a full index", want.name)
		}
		if !schemaSmokeSameColumns(got.columns, want.columns) {
			t.Errorf("index %q covers %v, want %v", want.name, got.columns, want.columns)
		}
	}

	// Primary keys: one implicit unique index per table, in declared key order.
	for _, table := range migrationTables {
		want := schemaSmokeWantPK[table]
		var found []schemaSmokeIndex
		for _, idx := range byTable[table] {
			if idx.origin == "pk" {
				found = append(found, idx)
			}
		}
		if len(found) != 1 {
			t.Errorf("%s has %d primary key index(es), want 1 (key %v)", table, len(found), want)
			continue
		}
		if !found[0].unique {
			t.Errorf("%s primary key index %q is not unique", table, found[0].name)
		}
		if !schemaSmokeSameColumns(found[0].columns, want) {
			t.Errorf("%s primary key covers %v, want %v", table, found[0].columns, want)
		}
	}

	// default_domain.domain stays UNIQUE database-wide (requirement 4.3).
	var uniqueDomain bool
	for _, idx := range byTable["default_domain"] {
		if idx.origin == "u" && schemaSmokeSameColumns(idx.columns, []string{"domain"}) {
			uniqueDomain = idx.unique
		}
	}
	if !uniqueDomain {
		t.Errorf("default_domain has no UNIQUE constraint on (domain): indexes = %v", byTable["default_domain"])
	}
}

// TestSchemaDefaultDomainForeignKey asserts default_domain's only foreign key is
// the three-column reference to domain_user with ON DELETE CASCADE, and that no
// other table declares a foreign key (requirements 4.3, 4.15).
func TestSchemaDefaultDomainForeignKey(t *testing.T) {
	d := newTestDB(t)

	got := schemaSmokeForeignKeys(t, d, "default_domain")
	want := []schemaSmokeFK{
		{seq: 0, table: "domain_user", from: "domain", to: "domain", onUpdate: "NO ACTION", onDelete: "CASCADE", match: "NONE"},
		{seq: 1, table: "domain_user", from: "app_id", to: "app_id", onUpdate: "NO ACTION", onDelete: "CASCADE", match: "NONE"},
		{seq: 2, table: "domain_user", from: "lark_id", to: "lark_id", onUpdate: "NO ACTION", onDelete: "CASCADE", match: "NONE"},
	}
	if len(got) != len(want) {
		t.Fatalf("default_domain foreign key covers %d column(s) %+v, want %d (domain, app_id, lark_id)", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("default_domain foreign key column %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	for _, table := range migrationTables {
		if table == "default_domain" {
			continue
		}
		if fks := schemaSmokeForeignKeys(t, d, table); len(fks) != 0 {
			t.Errorf("%s declares %d foreign key column(s) %+v, want none", table, len(fks), fks)
		}
	}
}

// TestSchemaFreshDatabaseIsEmptyAtTargetVersion asserts the two facts that make
// the first start of an empty database observable: nothing was copied (every
// table is empty) and the Schema_Version was written (requirements 5.9, 15.4).
func TestSchemaFreshDatabaseIsEmptyAtTargetVersion(t *testing.T) {
	d := newTestDB(t)

	for _, table := range migrationTables {
		if n := countRows(t, d, table); n != 0 {
			t.Errorf("%s has %d row(s) after an empty database's first start, want 0", table, n)
		}
	}

	var version int
	if err := d.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 2 || SchemaVersionTarget != 2 {
		t.Errorf("user_version = %d (SchemaVersionTarget = %d), want 2", version, SchemaVersionTarget)
	}
}

// --- schemaSmoke helpers ---

// schemaSmokeTableColumns reads pragma table_info for table. table always comes
// from migrationTables, never from caller input, so interpolating it is safe.
func schemaSmokeTableColumns(t *testing.T, d *DB, table string) []schemaSmokeColumn {
	t.Helper()
	rows, err := d.db.Query(`PRAGMA table_info("` + table + `")`)
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	defer rows.Close()

	var out []schemaSmokeColumn
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info %s: %v", table, err)
		}
		out = append(out, schemaSmokeColumn{
			name:    name,
			typ:     typ,
			notNull: notNull != 0,
			dflt:    dflt.String,
			pk:      pk,
		})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info %s: %v", table, err)
	}
	if len(out) == 0 {
		t.Fatalf("table %q does not exist (table_info returned no rows)", table)
	}
	return out
}

// schemaSmokeIndexes reads pragma index_list for table and resolves each index's
// covered columns through pragma index_info.
func schemaSmokeIndexes(t *testing.T, d *DB, table string) []schemaSmokeIndex {
	t.Helper()
	rows, err := d.db.Query(`PRAGMA index_list("` + table + `")`)
	if err != nil {
		t.Fatalf("index_list %s: %v", table, err)
	}

	var out []schemaSmokeIndex
	for rows.Next() {
		var (
			seq     int
			name    string
			unique  int
			origin  string
			partial int
		)
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			rows.Close()
			t.Fatalf("scan index_list %s: %v", table, err)
		}
		out = append(out, schemaSmokeIndex{
			name:    name,
			unique:  unique != 0,
			origin:  origin,
			partial: partial != 0,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate index_list %s: %v", table, err)
	}
	rows.Close()

	for i := range out {
		out[i].columns = schemaSmokeIndexColumns(t, d, out[i].name)
	}
	return out
}

// schemaSmokeIndexColumns reads pragma index_info for index, in index order.
func schemaSmokeIndexColumns(t *testing.T, d *DB, index string) []string {
	t.Helper()
	rows, err := d.db.Query(`PRAGMA index_info("` + index + `")`)
	if err != nil {
		t.Fatalf("index_info %s: %v", index, err)
	}
	defer rows.Close()

	type entry struct {
		seqno int
		name  string
	}
	var entries []entry
	for rows.Next() {
		var (
			seqno int
			cid   int
			name  sql.NullString
		)
		if err := rows.Scan(&seqno, &cid, &name); err != nil {
			t.Fatalf("scan index_info %s: %v", index, err)
		}
		entries = append(entries, entry{seqno: seqno, name: name.String})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate index_info %s: %v", index, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].seqno < entries[j].seqno })

	cols := make([]string, 0, len(entries))
	for _, e := range entries {
		cols = append(cols, e.name)
	}
	return cols
}

// schemaSmokeForeignKeys reads pragma foreign_key_list for table, sorted by
// (id, seq) so the column order of a composite key is stable regardless of the
// order SQLite happens to emit the rows in.
func schemaSmokeForeignKeys(t *testing.T, d *DB, table string) []schemaSmokeFK {
	t.Helper()
	rows, err := d.db.Query(`PRAGMA foreign_key_list("` + table + `")`)
	if err != nil {
		t.Fatalf("foreign_key_list %s: %v", table, err)
	}
	defer rows.Close()

	type entry struct {
		id int
		fk schemaSmokeFK
	}
	var entries []entry
	for rows.Next() {
		var (
			id  int
			fk  schemaSmokeFK
			to  sql.NullString
			ref string
		)
		if err := rows.Scan(&id, &fk.seq, &ref, &fk.from, &to, &fk.onUpdate, &fk.onDelete, &fk.match); err != nil {
			t.Fatalf("scan foreign_key_list %s: %v", table, err)
		}
		fk.table = ref
		fk.to = to.String
		entries = append(entries, entry{id: id, fk: fk})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate foreign_key_list %s: %v", table, err)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].id != entries[j].id {
			return entries[i].id < entries[j].id
		}
		return entries[i].fk.seq < entries[j].fk.seq
	})

	out := make([]schemaSmokeFK, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.fk)
	}
	return out
}

func schemaSmokeSameColumns(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func schemaSmokeColumnNames(cols []schemaSmokeColumn) []string {
	names := make([]string, 0, len(cols))
	for _, c := range cols {
		names = append(names, c.name)
	}
	return names
}

func schemaSmokeIndexNames(indexes map[string]schemaSmokeIndex) []string {
	names := make([]string, 0, len(indexes))
	for name := range indexes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ---------------------------------------------------------------------------
// App_ID CHECK consistency (multi-app-support-remediation 2.42)
// ---------------------------------------------------------------------------

// The App_ID shape of requirement 2.1 is expressed twice: in Go by
// config.ValidAppID (the application gate, which requireAppID reuses) and in SQL
// by schema.go's appIDCheck, spliced into all seven tables as a defensive
// repetition. Nothing tied the two together (F-034). TestAppIDCheckConsistency
// is that tie: for every sample it asks config.ValidAppID for a verdict and asks
// SQLite for one by inserting the sample straight into each of the seven tables
// — raw SQL on the pool, deliberately bypassing requireAppID, since going
// through the db API would put ValidAppID on both sides — and requires the two
// verdicts to be equal sample by sample and table by table.
//
// A refusal only counts as the CHECK's verdict when SQLite reports
// SQLITE_CONSTRAINT_CHECK naming appIDCheck's own expression. Any other failure
// (a foreign key, another CHECK, a typo in the statement) fails the test instead
// of passing as a "rejection", so the comparison cannot be satisfied for the
// wrong reason.
//
// Scope of the equivalence. appIDCheck measures with SQLite's length(), which
// counts CHARACTERS, while ValidAppID counts bytes; the two agree because GLOB
// rejects every non-ASCII character first (design §5, "已核对且确认不是缺陷" ①),
// and the boundary samples below include multi-byte IDs whose character count
// is within 1..64 while their byte count is not, to show exactly that. The
// equivalence does NOT extend to strings with an interior NUL byte: length()
// stops at the first NUL and GLOB compares NUL-terminated text, so "a\x00B" is
// accepted by the CHECK and rejected by ValidAppID. That divergence is F-121;
// the user ruled to accept it as is (option (b): text corrected, DDL unchanged).
// Neither generator produces a NUL, and a lone NUL byte — the one NUL shape in
// the single-byte sweep — is rejected by both sides (length 0); no interior-NUL
// sample is asserted here in either direction.

// idchkMinSuccessfulTests is the number of generated samples the property must
// survive. It is above the floor of 100 because the coverage assertions must not
// flake: the rarest asserted kind, non-ASCII, is one of GenInvalidAppID's six
// equally weighted categories and the invalid side takes half of the samples,
// so it is drawn with probability 1/12 per sample and missed with probability
// (11/12)^n — about 2e-4 at 100, about 3e-8 at 200. A sample costs nine
// statements (begin, seven inserts, rollback), so the doubling is cheap.
const idchkMinSuccessfulTests = 200

// idchkTables is every table carrying appIDCheck, in the order the direct
// inserts run in: domain_user precedes default_domain so that a valid App_ID's
// default_domain row has its composite foreign key parent (inserted a moment
// earlier in the same transaction), which is what makes a foreign key failure
// impossible for a valid App_ID and thus any failure attributable to the CHECK.
// It must be a permutation of migrationTables; the test asserts so.
var idchkTables = []string{
	"domain_user",
	"default_domain",
	"block_sender",
	"block_domain",
	"block_receiver",
	"user_settings",
	"broadcast_job",
}

// idchkInsertSQL is the direct insert of each table: app_id is the only bind
// parameter, and every other column gets a fixed value that satisfies all of
// that table's other constraints, so appIDCheck is the only constraint the
// sample can trip. The domain_user and default_domain rows name the same
// (domain, lark_id) so the foreign key of the latter is met.
var idchkInsertSQL = map[string]string{
	"domain_user":    `INSERT INTO domain_user (domain, app_id, lark_id) VALUES ('idchk.example.com', ?, 'ou_idchk')`,
	"default_domain": `INSERT INTO default_domain (app_id, lark_id, domain) VALUES (?, 'ou_idchk', 'idchk.example.com')`,
	"block_sender":   `INSERT INTO block_sender (app_id, lark_id, target) VALUES (?, 'ou_idchk', 'sender@example.com')`,
	"block_domain":   `INSERT INTO block_domain (app_id, lark_id, target) VALUES (?, 'ou_idchk', 'example.com')`,
	"block_receiver": `INSERT INTO block_receiver (app_id, lark_id, target) VALUES (?, 'ou_idchk', 'box.example.com')`,
	"user_settings":  `INSERT INTO user_settings (app_id, lark_id, lang, lang_source) VALUES (?, 'ou_idchk', 'en', 'manual')`,
	"broadcast_job":  `INSERT INTO broadcast_job (app_id, request_id) VALUES (?, 'req-idchk')`,
}

// idchkShapeExprRe recognizes a SQL string that expresses (part of) the App_ID
// shape: app_id tested by a pattern operator, or app_id's length taken. It runs
// over every string the module's non-test source holds, so a third expression
// of the constraint — an inline CHECK in some other DDL, a trigger, a
// validating query — cannot appear without the scan seeing it.
var idchkShapeExprRe = regexp.MustCompile(
	`(?i)\bapp_id\s+(?:NOT\s+)?(?:GLOB|LIKE|REGEXP|MATCH)\b` +
		`|\b(?:length|octet_length)\s*\(\s*(?:CAST\s*\(\s*)?app_id\b`)

// idchkTally counts the generated samples by the rejection kind they exercise,
// for the coverage assertions after the property. The kinds are an accounting
// of the SAMPLES, never the oracle: the verdict under test is always
// config.ValidAppID against SQLite.
type idchkTally struct {
	valid       int // ValidAppID accepts
	lengthOnly  int // every byte legal, length outside 1..64 (the length() clause alone decides)
	charsetOnly int // length within 1..64, some byte illegal (the GLOB clause alone decides)
	nonASCII    int // carries a byte >= 0x80 (length() and len() measure differently)
}

// TestAppIDCheckConsistency locks appIDCheck to config.ValidAppID (bugfix 2.42):
//
//   - generated_samples: samples drawn half from testutil.GenAppID and half from
//     testutil.GenInvalidAppID; for each one ValidAppID's verdict must equal the
//     outcome of inserting it directly into each of the seven tables, and every
//     refusal must be appIDCheck's. Coverage is asserted afterwards: accepted
//     samples, length-only and charset-only rejections, and non-ASCII samples
//     were all drawn.
//   - byte_and_length_boundaries: the same comparison, deterministically, on
//     every single-byte string 0x00..0xff (which pins both edges of every range
//     of [a-z0-9_-] and the case sensitivity of GLOB), the empty string, 64 and
//     65 bytes of 'a', and two multi-byte strings whose character count is
//     within 1..64 while their byte count is not.
//   - sql_expression_is_appIDCheck_only: a scan of the module's non-test source
//     (testutil.ModuleSourceFiles, the scan root 2.29 established, read through
//     sql_source_test.go's AST string recovery) finds exactly one SQL string
//     expressing the App_ID shape, and it is appIDCheck itself — so the two
//     expressions this test ties together are the only two.
//
// Every sample runs in its own transaction on the fixture database, rolled back
// afterwards, and the seven tables are asserted empty at the end, so no sample
// can see another's rows. The fixture is built independently through newTestDB
// (its own temp directory and database file, bugfix 3.34).
//
// Named TestAppIDCheckConsistency so the observation command of expected
// behaviour 2.42 (`-run '^TestAppIDCheckConsistency|^TestSchema'`) selects it.
//
// Validates: Requirements 2.1, 4.1, 4.3, 4.4, 4.5, 4.6
func TestAppIDCheckConsistency(t *testing.T) {
	idchkRequireTableList(t)
	expr := idchkExpression(t)
	d := newTestDB(t)
	ctx := context.Background()

	t.Run("generated_samples", func(t *testing.T) {
		var tally idchkTally
		params := gopter.DefaultTestParameters()
		params.MinSuccessfulTests = idchkMinSuccessfulTests
		properties := gopter.NewProperties(params)

		properties.Property("config.ValidAppID and appIDCheck agree on every generated App_ID, in every table", prop.ForAll(
			func(id string) string {
				tally.add(id)
				return idchkCompare(ctx, d, expr, id)
			},
			gen.Weighted([]gen.WeightedGen{
				{Weight: 1, Gen: testutil.GenAppID()},
				{Weight: 1, Gen: testutil.GenInvalidAppID()},
			}),
		))

		properties.TestingRun(t)

		t.Logf("seed %d: %d valid, %d length-only, %d charset-only, %d non-ASCII sample(s)",
			params.Seed(), tally.valid, tally.lengthOnly, tally.charsetOnly, tally.nonASCII)
		if t.Failed() {
			// A falsified run stops early; its tally says nothing about coverage.
			return
		}
		for _, c := range []struct {
			kind string
			n    int
		}{
			{"accepted by config.ValidAppID", tally.valid},
			{"rejected on length alone (the length() clause)", tally.lengthOnly},
			{"rejected on a byte alone (the GLOB clause)", tally.charsetOnly},
			{"non-ASCII (characters and bytes differ)", tally.nonASCII},
		} {
			if c.n == 0 {
				t.Errorf("no generated sample was %s: that side of the comparison went untested", c.kind)
			}
		}
	})

	t.Run("byte_and_length_boundaries", func(t *testing.T) {
		samples := make([]string, 0, 256+6)
		for b := 0; b < 256; b++ {
			samples = append(samples, string([]byte{byte(b)}))
		}
		samples = append(samples,
			"",
			strings.Repeat("a", testutil.MaxAppIDLen),
			strings.Repeat("a", testutil.MaxAppIDLen+1),
			// 40 characters, 80 bytes: length() is within 1..64, so only GLOB
			// rejects it — the premise of the character/byte equivalence.
			strings.Repeat("é", 40),
			// 64 characters, 65 bytes: the two measures straddle the bound.
			strings.Repeat("a", testutil.MaxAppIDLen-1)+"é",
			// 64 bytes of multi-byte characters: within the byte bound too.
			strings.Repeat("é", testutil.MaxAppIDLen/2),
		)

		acceptedSingleBytes := 0
		for i, id := range samples {
			if problem := idchkCompare(ctx, d, expr, id); problem != "" {
				t.Errorf("sample %q: %s", id, problem)
				continue
			}
			if i < 256 && config.ValidAppID(id) {
				acceptedSingleBytes++
			}
		}
		// Both sides agreed on every single byte; they must also agree with the
		// alphabet itself, or the sweep compared two identically broken judges.
		if acceptedSingleBytes != len(testutil.AppIDCharset) {
			t.Errorf("%d single-byte App_IDs accepted by both sides, want %d (one per byte of %q)",
				acceptedSingleBytes, len(testutil.AppIDCharset), testutil.AppIDCharset)
		}
		t.Logf("%d boundary sample(s) compared across %d table(s); %d single-byte App_ID(s) accepted",
			len(samples), len(idchkTables), acceptedSingleBytes)
	})

	t.Run("sql_expression_is_appIDCheck_only", func(t *testing.T) {
		// The predicate must recognize the shapes a re-expression would take,
		// and must not fire on the DDL around appIDCheck or on scoped queries.
		for _, s := range []string{
			sqlsrcNormalize(appIDCheck),
			"CHECK (app_id GLOB '[a-z]*')",
			"CHECK (length(app_id) <= 64)",
			"CHECK (octet_length(CAST(app_id AS BLOB)) <= 64)",
			"SELECT 1 FROM domain_user WHERE app_id NOT LIKE '%.%'",
		} {
			if !idchkShapeExprRe.MatchString(s) {
				t.Errorf("self-check: %q expresses the App_ID shape but the scan predicate does not match it", s)
			}
		}
		for _, s := range []string{
			"( app_id TEXT NOT NULL, lark_id TEXT NOT NULL, target TEXT NOT NULL, PRIMARY KEY (app_id, lark_id, target), {{appIDCheck}} )",
			"CHECK (length(domain) BETWEEN 1 AND 253)",
			"CHECK (length(lark_id) >= 1)",
			"SELECT app_id, lark_id FROM domain_user WHERE domain = ?",
		} {
			if idchkShapeExprRe.MatchString(s) {
				t.Errorf("self-check: %q does not express the App_ID shape but the scan predicate matches it", s)
			}
		}

		root, files := testutil.ModuleSourceFiles(t)
		hits := sqlsrcCollectStrings(t, root, files, idchkShapeExprRe.MatchString)
		want := sqlsrcStmt{file: "internal/db/schema.go", text: sqlsrcNormalize(appIDCheck)}
		if len(hits) != 1 || hits[0].file != want.file || hits[0].text != want.text {
			var got []string
			for _, h := range hits {
				got = append(got, fmt.Sprintf("%s %q", h, h.text))
			}
			t.Fatalf("scanned %d non-test file(s): %d SQL string(s) express the App_ID shape %v, want exactly appIDCheck in %s (%q)",
				len(files), len(hits), got, want.file, want.text)
		}
		t.Logf("scanned %d non-test file(s): the App_ID shape is expressed in SQL once, by appIDCheck at %s", len(files), hits[0])
	})

	for _, table := range idchkTables {
		if n := countRows(t, d, table); n != 0 {
			t.Errorf("%s holds %d row(s) after the run, want 0 (every sample's transaction is rolled back)", table, n)
		}
	}
}

// idchkRequireTableList fails the test unless idchkTables and idchkInsertSQL
// cover exactly migrationTables, so a table added to the schema cannot escape
// the comparison.
func idchkRequireTableList(t *testing.T) {
	t.Helper()
	if len(idchkTables) != len(migrationTables) || len(idchkInsertSQL) != len(migrationTables) {
		t.Fatalf("fixture drift: %d ordered table(s) and %d insert(s), want %d each (migrationTables %v)",
			len(idchkTables), len(idchkInsertSQL), len(migrationTables), migrationTables)
	}
	for _, table := range migrationTables {
		if !slices.Contains(idchkTables, table) {
			t.Fatalf("fixture drift: %s is in migrationTables but not in idchkTables", table)
		}
		if _, ok := idchkInsertSQL[table]; !ok {
			t.Fatalf("fixture drift: %s has no direct insert in idchkInsertSQL", table)
		}
	}
}

// idchkExpression returns appIDCheck's expression without the CHECK ( ... )
// wrapper — the text SQLite quotes in a "CHECK constraint failed" message — so
// the test identifies the constraint by the production constant rather than by
// a copy of it.
func idchkExpression(t *testing.T) string {
	t.Helper()
	inner, okPrefix := strings.CutPrefix(appIDCheck, "CHECK (")
	inner, okSuffix := strings.CutSuffix(inner, ")")
	if !okPrefix || !okSuffix || inner == "" {
		t.Fatalf("appIDCheck %q is not of the form CHECK (<expression>)", appIDCheck)
	}
	return inner
}

// idchkCompare inserts id into each of the seven tables inside one transaction
// that is always rolled back, and returns "" when every table's outcome equals
// config.ValidAppID(id), or a description of each disagreement and of each
// failure that is not appIDCheck's refusal.
func idchkCompare(ctx context.Context, d *DB, expr, id string) string {
	want := config.ValidAppID(id)
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Sprintf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	var problems []string
	for _, table := range idchkTables {
		_, err := tx.ExecContext(ctx, idchkInsertSQL[table], id)
		accepted := err == nil
		if !accepted && !idchkIsAppIDCheckRefusal(err, expr) {
			problems = append(problems, fmt.Sprintf("%s: insert failed for a reason other than appIDCheck: %v", table, err))
			continue
		}
		if accepted != want {
			problems = append(problems, fmt.Sprintf("%s: appIDCheck accepted=%t, config.ValidAppID=%t", table, accepted, want))
		}
	}
	return strings.Join(problems, "; ")
}

// idchkIsAppIDCheckRefusal reports whether err is SQLite refusing a row on a
// CHECK constraint whose expression is appIDCheck's.
func idchkIsAppIDCheckRefusal(err error, expr string) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_CHECK && strings.Contains(se.Error(), expr)
}

// add files one generated sample under the rejection kinds it exercises.
func (c *idchkTally) add(id string) {
	if config.ValidAppID(id) {
		c.valid++
		return
	}
	legalBytes := true
	for i := 0; i < len(id); i++ {
		if id[i] >= 0x80 {
			c.nonASCII++
			legalBytes = false
			break
		}
		if !strings.ContainsRune(testutil.AppIDCharset, rune(id[i])) {
			legalBytes = false
		}
	}
	inRange := len(id) >= testutil.MinAppIDLen && len(id) <= testutil.MaxAppIDLen
	switch {
	case legalBytes && !inRange:
		c.lengthOnly++
	case !legalBytes && inRange:
		c.charsetOnly++
	}
}
