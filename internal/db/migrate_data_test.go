package db

// migrate_data_test.go owns Property 9 of the multi-app-support design: a
// migration PRESERVES the data of a legacy (v1) database and hands every row to
// the Default_App_ID.
//
// The property runs against randomly generated v1 databases
// (testutil.GenV1Fixture, which carries the table-existence mask of requirement
// 5.12 and 0..10 orphan default_domain rows of requirement 5.17) and asserts, on
// the migrated database:
//
//   - every row of the seven tables of requirement 5.4 has app_id = "default";
//   - every table except default_domain has exactly as many rows after as before,
//     counted both in the report and in the migrated tables themselves;
//   - default_domain's after + dropped equals before, and the rows that
//     disappeared are EXACTLY those whose domain has no owner in the new
//     domain_user — read off the MIGRATED domain_user, and separately derived
//     from the fixture's own domain set, never from the generator's orphan flag;
//   - PRAGMA foreign_key_check reports nothing;
//   - user_version equals SchemaVersionTarget;
//   - a table missing from the old database is created with the target column
//     list, holds 0 rows and does not fail the migration.
//
// Row contents are compared field by field, not just counted: a copy that
// mangled a quote, a newline or a non-ASCII byte would keep the counts intact
// while losing the data, which is the failure mode requirement 5.4 is about.
// The property prints the set of table-existence masks each run drew, with the
// seed, so its coverage of the random mask dimension can be recomputed.
//
// Two deterministic tests stand beside the property (bugfix 2.40 / 2.41), each
// fixture on its own database built through newTestDB's construction step
// (bugfix 3.34):
//
//   - TestMigrateDataOrphanDropWarning asserts requirement 5.17's discard
//     warning from both sides: present, at warning level and naming exactly
//     the injected orphan count when orphans exist; absent when a non-empty
//     default_domain has none;
//   - TestMigrateDataSingleMissingTable runs seven named fixtures, each lacking
//     exactly one of the seven tables: the migration succeeds, that table is
//     created empty with the target columns, and the other six keep their row
//     counts (default_domain by after + dropped == before).
//
// Every package-level identifier here is prefixed mdata so the four migration
// test files can live side by side in package db.
//
// Validates: Requirements 5.4, 5.7, 5.9, 5.12, 5.17

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/testutil"
)

// mdataMinSuccessfulTests is the number of generated v1 databases the property
// must survive. Each sample opens a fresh SQLite file, loads a fixture of up to
// ~140 rows and runs the whole migration, so the count is kept at the design's
// floor rather than raised.
const mdataMinSuccessfulTests = 100

// mdataTargetColumns is the column list of each target table IN DECLARED ORDER,
// mirroring schema.go's tableBody. It serves two purposes: the structure
// assertion for tables absent from the old database (requirement 5.12), and the
// column order both sides of the row comparison encode in.
var mdataTargetColumns = map[string][]string{
	"domain_user":    {"domain", "app_id", "lark_id"},
	"default_domain": {"app_id", "lark_id", "domain"},
	"block_sender":   {"app_id", "lark_id", "target"},
	"block_domain":   {"app_id", "lark_id", "target"},
	"block_receiver": {"app_id", "lark_id", "target"},
	"user_settings":  {"app_id", "lark_id", "lang", "lang_source"},
	"broadcast_job": {
		"app_id", "request_id", "message", "status", "total", "sent", "failed",
		"error_summary", "created_at", "updated_at",
	},
}

// mdataFail builds the non-empty string a gopter property returns when a check
// fails. An empty string means the property held for this sample.
func mdataFail(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// mdataPropertyParams returns the gopter parameters for this file.
func mdataPropertyParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = mdataMinSuccessfulTests
	return params
}

// TestMigrateDataPreservationProperty is Property 9.
//
// Validates: Requirements 5.4, 5.7, 5.9, 5.12, 5.17
//
// Feature: multi-app-support, Property 9: 对于任意 v1 数据库夹具，迁移成功后：七张表的每一行 app_id 都等于 "default"；除 default_domain 外每张表的迁移后行数等于迁移前行数；default_domain 的迁移后行数加上被丢弃的孤儿行数等于迁移前行数，且被丢弃的行恰好是那些 domain 不存在于新 domain_user 中的行；PRAGMA foreign_key_check 返回 0 行违规；user_version 等于 2。
func TestMigrateDataPreservationProperty(t *testing.T) {
	// The expected-row builders index the fixture by the same table names and in
	// the same order the report uses, so a divergence between the two lists would
	// silently compare the wrong tables.
	if len(migrationTables) != len(testutil.V1Tables) {
		t.Fatalf("migrationTables has %d entries, testutil.V1Tables has %d: the two must describe the same seven tables in the same order",
			len(migrationTables), len(testutil.V1Tables))
	}
	for i, table := range migrationTables {
		if testutil.V1Tables[i] != table {
			t.Fatalf("table order differs at %d: migrationTables has %q, testutil.V1Tables has %q",
				i, table, testutil.V1Tables[i])
		}
	}

	params := mdataPropertyParams()
	properties := gopter.NewProperties(params)

	// The table-existence mask of every sample, tallied so the run can print
	// which masks it covered (bugfix 2.41). gopter runs a single worker on the
	// test goroutine (Workers = 1), so the map needs no lock.
	masks := make(map[string]int)

	properties.Property("a migration preserves every row and hands it to the default App", prop.ForAll(
		func(f testutil.V1Fixture) string {
			masks[mdataMaskKey(f)]++
			return mdataCheckMigration(t, f)
		},
		testutil.GenV1Fixture(),
	))

	properties.TestingRun(t)
	mdataLogMaskCoverage(t, params.Seed(), masks)
}

// mdataMaskKey renders a fixture's table-existence mask as seven bits in
// testutil.V1Tables order, '1' for a table the old database lacks: "0000000" is
// a complete v1 database, "1111111" an empty data directory.
func mdataMaskKey(f testutil.V1Fixture) string {
	var b strings.Builder
	for _, table := range testutil.V1Tables {
		if f.Has(table) {
			b.WriteByte('0')
		} else {
			b.WriteByte('1')
		}
	}
	return b.String()
}

// mdataLogMaskCoverage prints the set of table-existence masks one run of the
// property drew, with their multiplicities and the run's seed, so the coverage
// of the random mask dimension can be recomputed from the output (bugfix 2.41).
// It also names which of the seven single-missing-table masks the draw
// happened to hit: the random dimension only SUPPLEMENTS
// TestMigrateDataSingleMissingTable, which runs all seven on every run.
func mdataLogMaskCoverage(t *testing.T, seed int64, masks map[string]int) {
	t.Helper()

	keys := make([]string, 0, len(masks))
	samples := 0
	for key, n := range masks {
		keys = append(keys, key)
		samples += n
	}
	sort.Strings(keys)

	entries := make([]string, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, fmt.Sprintf("%s*%d", key, masks[key]))
	}

	var singles []string
	for i, table := range testutil.V1Tables {
		key := strings.Repeat("0", i) + "1" + strings.Repeat("0", len(testutil.V1Tables)-i-1)
		if masks[key] > 0 {
			singles = append(singles, table)
		}
	}

	t.Logf("table-existence masks covered (seed %d): %d sample(s), %d distinct mask(s) of %d; bit order %s, 1 = absent",
		seed, samples, len(keys), 1<<len(testutil.V1Tables), strings.Join(testutil.V1Tables, ","))
	t.Logf("masks (bits*samples): %s", strings.Join(entries, " "))
	t.Logf("single-missing-table masks drawn: %d of %d %v (all %d run deterministically in TestMigrateDataSingleMissingTable)",
		len(singles), len(testutil.V1Tables), singles, len(testutil.V1Tables))
}

// mdataCheckMigration migrates one generated v1 database and returns the
// falsification message, or "" when the property held.
func mdataCheckMigration(t *testing.T, f testutil.V1Fixture) string {
	t.Helper()

	d, err := New(newTestConfig(t))
	if err != nil {
		// A database that will not even open is a harness failure, not a
		// counter-example.
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = d.Close() }()

	testutil.ApplyV1Fixture(t, d.db, f)

	report, err := NewMigrator(d).Migrate(context.Background())
	if err != nil {
		return mdataFail("Migrate returned an error on a legacy database %s: %v",
			mdataDescribe(f), err)
	}

	if msg := mdataCheckReportShape(report, f); msg != "" {
		return msg
	}
	for _, table := range migrationTables {
		if msg := mdataCheckTable(t, d, f, table); msg != "" {
			return msg
		}
	}
	if msg := mdataCheckDropIsOwnershipFilter(d, f, mdataDefaultDomainDropped(report)); msg != "" {
		return msg
	}
	return mdataCheckDatabaseWide(t, d, f)
}

// mdataCheckReportShape asserts the report's version fields and its per-table
// row accounting against the fixture (requirements 5.9, 5.12, 5.17).
func mdataCheckReportShape(report MigrationReport, f testutil.V1Fixture) string {
	if report.FromVersion != 0 {
		return mdataFail("report.FromVersion = %d, want 0: a v1 database never set user_version", report.FromVersion)
	}
	if report.ToVersion != SchemaVersionTarget {
		return mdataFail("report.ToVersion = %d, want %d", report.ToVersion, SchemaVersionTarget)
	}
	if !report.Applied {
		return mdataFail("report.Applied = false, want true: a v1 database always needs the migration")
	}
	if len(report.Tables) != len(migrationTables) {
		return mdataFail("report covers %d table(s), want %d", len(report.Tables), len(migrationTables))
	}

	for i, table := range migrationTables {
		tm := report.Tables[i]
		if tm.Table != table {
			return mdataFail("report.Tables[%d].Table = %q, want %q", i, tm.Table, table)
		}
		if tm.Existed != f.Has(table) {
			return mdataFail("report for %s says existed=%t, want %t (%s)",
				table, tm.Existed, f.Has(table), mdataDescribe(f))
		}
		if tm.Before != f.RowCount(table) {
			return mdataFail("report for %s says before=%d, want %d (%s)",
				table, tm.Before, f.RowCount(table), mdataDescribe(f))
		}
		if want := f.ExpectedAfter(table); tm.After != want {
			return mdataFail("report for %s says after=%d, want %d (%s)",
				table, tm.After, want, mdataDescribe(f))
		}

		if table != "default_domain" {
			// Every other table must not lose a single row.
			if tm.After != tm.Before {
				return mdataFail("report for %s: after=%d != before=%d, no table but default_domain may change size",
					table, tm.After, tm.Before)
			}
			if tm.Dropped != 0 {
				return mdataFail("report for %s says dropped=%d, want 0: only default_domain may discard rows",
					table, tm.Dropped)
			}
			continue
		}

		// default_domain: the accounting identity of requirement 5.17.
		if tm.After+tm.Dropped != tm.Before {
			return mdataFail("default_domain accounting broken: after(%d) + dropped(%d) != before(%d)",
				tm.After, tm.Dropped, tm.Before)
		}
		if want := f.DroppedDefaultDomains(); tm.Dropped != want {
			return mdataFail("default_domain dropped=%d, want %d orphan row(s) (%s)",
				tm.Dropped, want, mdataDescribe(f))
		}
	}
	return ""
}

// mdataCheckTable asserts one migrated table: its structure when the old
// database did not have it (requirement 5.12), that every row belongs to
// Default_App_ID (requirement 5.4), and that its contents are exactly the rows
// the fixture put in — for default_domain, exactly those whose domain has an
// owner in the new domain_user (requirement 5.17).
func mdataCheckTable(t *testing.T, d *DB, f testutil.V1Fixture, table string) string {
	t.Helper()

	cols := mdataTargetColumns[table]
	if !f.Has(table) {
		// Requirement 5.12: absent in the old database means created with the
		// target structure and left empty, not an error.
		got, err := mdataTableColumns(d, table)
		if err != nil {
			return mdataFail("read the structure of %s, which was absent from the old database: %v", table, err)
		}
		if len(got) == 0 {
			return mdataFail("%s was absent from the old database and was not created", table)
		}
		if strings.Join(got, ",") != strings.Join(cols, ",") {
			return mdataFail("%s was absent from the old database and was created with columns %v, want %v",
				table, got, cols)
		}
	}

	if strays, err := mdataForeignAppRows(d, table); err != nil {
		return mdataFail("count non-default app_id rows in %s: %v", table, err)
	} else if strays != 0 {
		return mdataFail("%s has %d row(s) whose app_id is not %q: migrated data must belong to the default App",
			table, strays, config.DefaultAppID)
	}

	got, err := mdataReadRows(d, table)
	if err != nil {
		return mdataFail("read the migrated rows of %s: %v", table, err)
	}
	if msg := mdataCheckRowCount(f, table, len(got)); msg != "" {
		return msg
	}
	want := mdataExpectedRows(f, table)
	if msg := mdataDiffRows(want, got); msg != "" {
		return mdataFail("%s does not hold the expected rows after the migration (%s):\n%s",
			table, mdataDescribe(f), msg)
	}
	return ""
}

// mdataCheckRowCount asserts the migrated row count of table, counted in the
// DATABASE rather than taken from the report, against the fixture:
//
//   - a table the old database did not have holds 0 rows (requirement 5.12), the
//     same count requirement 5.9 has an empty database's first start report;
//   - every table but default_domain holds exactly as many rows as before, so
//     the copy neither lost nor duplicated one (requirement 5.4);
//   - default_domain holds before minus the orphan rows, i.e. its own
//     after + dropped == before identity (requirement 5.17).
//
// The row contents are compared separately; this check exists so that a count
// mismatch is reported as such instead of as a wall of row differences, and so
// that the counts are asserted against the database even if the report were to
// agree with the fixture while the tables did not.
func mdataCheckRowCount(f testutil.V1Fixture, table string, after int) string {
	if !f.Has(table) {
		if after != 0 {
			return mdataFail("%s was absent from the old database and holds %d row(s) after the migration, want 0 (%s)",
				table, after, mdataDescribe(f))
		}
		return ""
	}

	before := f.RowCount(table)
	if table != "default_domain" {
		if after != before {
			return mdataFail("%s holds %d row(s) after the migration but held %d before: no table but default_domain may change size (%s)",
				table, after, before, mdataDescribe(f))
		}
		return ""
	}

	dropped := f.DroppedDefaultDomains()
	if after+dropped != before {
		return mdataFail("default_domain holds %d row(s) after the migration, and %d orphan row(s) were expected to be dropped, which does not add up to the %d row(s) it held before (%s)",
			after, dropped, before, mdataDescribe(f))
	}
	return ""
}

// mdataCheckDropIsOwnershipFilter asserts the SET the migration discarded from
// default_domain, judged against the MIGRATED domain_user rather than against the
// generator's orphan flag: a fixture row survives if and only if the new
// domain_user holds its domain FOR THE SAME lark_id, which is the condition the
// composite foreign key of requirement 4.3 enforces (requirement 5.17).
//
// mdataExpectedRows reaches the same conclusion from the fixture's own domain
// set; going through the migrated table here closes the remaining gap, since a
// migration that filtered default_domain against something other than the copied
// domain_user (a stale table, a hard-coded list) could still satisfy the
// fixture-side comparison as long as the two happened to coincide.
//
// dropped is the count the report attributes to default_domain, so the report's
// arithmetic is tied to the same set.
func mdataCheckDropIsOwnershipFilter(d *DB, f testutil.V1Fixture, dropped int) string {
	owners, err := mdataOwnerPairs(d)
	if err != nil {
		return mdataFail("read the migrated domain_user owners: %v", err)
	}
	survivors, err := mdataDomainSet(d, "default_domain")
	if err != nil {
		return mdataFail("read the migrated default_domain domains: %v", err)
	}

	wantDropped, wantKept := 0, 0
	for _, row := range f.DefaultDomain {
		if owners[mdataOwnerKey(row.Domain, row.LarkID)] {
			wantKept++
			if !survivors[row.Domain] {
				return mdataFail("the default_domain row for %q (lark_id %q) was dropped although the migrated domain_user gives that lark_id that domain: only rows without a matching owner may go (%s)",
					row.Domain, row.LarkID, mdataDescribe(f))
			}
			continue
		}
		wantDropped++
		if survivors[row.Domain] {
			return mdataFail("the default_domain row for %q (lark_id %q) survived although the migrated domain_user has no such (domain, lark_id): those are exactly the rows requirement 5.17 discards (%s)",
				row.Domain, row.LarkID, mdataDescribe(f))
		}
	}

	if dropped != wantDropped {
		return mdataFail("the report attributes %d dropped default_domain row(s) to the migration, but %d of the %d fixture row(s) have no matching owner in the migrated domain_user (%s)",
			dropped, wantDropped, len(f.DefaultDomain), mdataDescribe(f))
	}
	// A survivor whose domain is not one the fixture wrote would be a fabricated
	// row: the loop above only accounts for fixture rows, so the count closes it.
	if len(survivors) != wantKept {
		return mdataFail("default_domain holds %d domain(s) after the migration, want the %d fixture row(s) whose (domain, lark_id) the migrated domain_user owns (%s)",
			len(survivors), wantKept, mdataDescribe(f))
	}
	return ""
}

// mdataOwnerKey joins a domain and a lark_id into one map key. A NUL byte cannot
// occur in either value, so distinct pairs never collide.
func mdataOwnerKey(domain, larkID string) string { return domain + "\x00" + larkID }

// mdataOwnerPairs returns the migrated domain_user's (domain, lark_id) pairs as
// mdataOwnerKey keys. Every row carries the same Default_App_ID, so the pair is
// the part of the composite foreign key a default_domain row can miss.
func mdataOwnerPairs(d *DB) (map[string]bool, error) {
	rows, err := d.db.Query(`SELECT domain, lark_id FROM domain_user`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	set := make(map[string]bool)
	for rows.Next() {
		var domain, larkID string
		if err := rows.Scan(&domain, &larkID); err != nil {
			return nil, err
		}
		set[mdataOwnerKey(domain, larkID)] = true
	}
	return set, rows.Err()
}

// mdataDomainSet returns the set of values in table's `domain` column. Both
// tables it is called on declare that column UNIQUE, so the set's size is also
// the table's row count. table is a literal at every call site.
func mdataDomainSet(d *DB, table string) (map[string]bool, error) {
	rows, err := d.db.Query(`SELECT domain FROM "` + table + `"`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	set := make(map[string]bool)
	for rows.Next() {
		var domain string
		if err := rows.Scan(&domain); err != nil {
			return nil, err
		}
		set[domain] = true
	}
	return set, rows.Err()
}

// mdataDefaultDomainDropped returns the dropped count the report attributes to
// default_domain, or -1 when the report does not mention the table (which
// mdataCheckReportShape has already reported as a failure).
func mdataDefaultDomainDropped(report MigrationReport) int {
	for _, tm := range report.Tables {
		if tm.Table == "default_domain" {
			return tm.Dropped
		}
	}
	return -1
}

// mdataCheckDatabaseWide asserts the two whole-database claims: no dangling
// foreign key (requirement 5.7) and the committed schema version (requirement
// 5.8, the target the migration reports).
func mdataCheckDatabaseWide(t *testing.T, d *DB, f testutil.V1Fixture) string {
	t.Helper()

	violations, err := mdataForeignKeyCheck(d)
	if err != nil {
		return mdataFail("run foreign_key_check: %v", err)
	}
	if len(violations) != 0 {
		return mdataFail("foreign_key_check reported %d violation(s) after migrating %s: %v",
			len(violations), mdataDescribe(f), violations)
	}

	var version int
	if err := d.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return mdataFail("read user_version: %v", err)
	}
	if version != SchemaVersionTarget || SchemaVersionTarget != 2 {
		return mdataFail("user_version = %d (SchemaVersionTarget = %d), want 2", version, SchemaVersionTarget)
	}
	return ""
}

// TestMigrateDataFixedFixtureExample is the worked example requirement 15.3 asks
// for alongside the property: one hand-written v1 database with at least two rows
// in every one of the seven tables, including a default_domain row whose domain
// nobody owns, migrated once and checked row by row.
//
// Validates: Requirements 5.4, 5.7, 5.17
func TestMigrateDataFixedFixtureExample(t *testing.T) {
	const orphanDomain = "gone.example.invalid"

	f := testutil.V1Fixture{
		DomainUser: []testutil.V1DomainUser{
			{Domain: "alpha.example.com", LarkID: "ou_alice"},
			{Domain: "bravo.example.com", LarkID: "ou_bob"},
			// The same user owning a second domain, spelled awkwardly enough that
			// a naive copy would mangle it.
			{Domain: "o'brien.example.com", LarkID: "ou_alice"},
		},
		DefaultDomain: []testutil.V1DefaultDomain{
			{LarkID: "ou_alice", Domain: "alpha.example.com"},
			{LarkID: "ou_bob", Domain: "bravo.example.com"},
			// v1's foreign key was ON DELETE CASCADE, but a database restored
			// with foreign_keys=OFF could keep a row like this one; requirement
			// 5.17 says the migration drops it.
			{LarkID: "ou_carol", Domain: orphanDomain, Orphan: true},
		},
		BlockSender: []testutil.V1Block{
			{LarkID: "ou_alice", Target: "spam@bad.example"},
			{LarkID: "ou_bob", Target: "he said \"hi\"@bad.example"},
		},
		BlockDomain: []testutil.V1Block{
			{LarkID: "ou_alice", Target: "bad.example"},
			{LarkID: "ou_bob", Target: "多字节-UTF8-⚑.example"},
		},
		BlockReceiver: []testutil.V1Block{
			{LarkID: "ou_alice", Target: "bulk@news.test"},
			{LarkID: "ou_bob", Target: "line1\nline2@news.test"},
		},
		UserSettings: []testutil.V1UserSetting{
			{LarkID: "ou_alice", Lang: "zh-Hans", LangSource: "manual"},
			{LarkID: "ou_bob", Lang: "", LangSource: ""},
		},
		BroadcastJob: []testutil.V1BroadcastJob{
			{
				RequestID: "req-0001", Message: "hello", Status: "done",
				Total: 10, Sent: 9, Failed: 1, ErrorSummary: "1 failed",
				CreatedAt: 1700000000, UpdatedAt: 1700000042,
			},
			{
				RequestID: "req-0002", Message: "line1\nline2", Status: "interrupted",
				Total: 3, Sent: 0, Failed: 0, ErrorSummary: "",
				CreatedAt: 1700000100, UpdatedAt: 1700000100,
			},
		},
	}

	for _, table := range migrationTables {
		if n := f.RowCount(table); n < 2 {
			t.Fatalf("fixture puts %d row(s) in %s, want at least 2 (requirement 15.3)", n, table)
		}
	}

	d, err := New(newTestConfig(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	testutil.ApplyV1Fixture(t, d.db, f)

	report, err := NewMigrator(d).Migrate(context.Background())
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if msg := mdataCheckReportShape(report, f); msg != "" {
		t.Error(msg)
	}
	for _, table := range migrationTables {
		if msg := mdataCheckTable(t, d, f, table); msg != "" {
			t.Error(msg)
		}
	}
	if msg := mdataCheckDropIsOwnershipFilter(d, f, mdataDefaultDomainDropped(report)); msg != "" {
		t.Error(msg)
	}
	if msg := mdataCheckDatabaseWide(t, d, f); msg != "" {
		t.Error(msg)
	}

	// The one dropped row, named: its domain must be gone from default_domain
	// while both owned defaults survived.
	var strays int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM default_domain WHERE domain = ?`, orphanDomain,
	).Scan(&strays); err != nil {
		t.Fatalf("count the orphan default_domain row: %v", err)
	}
	if strays != 0 {
		t.Errorf("the orphan default_domain row for %q survived the migration, want it dropped", orphanDomain)
	}
	if n := countRows(t, d, "default_domain"); n != 2 {
		t.Errorf("default_domain has %d row(s), want 2 (three before, one orphan dropped)", n)
	}
}

// TestMigrateDataDropsDefaultOwnedByAnotherLarkID covers a v1 default_domain row
// whose domain IS in domain_user but owned by a DIFFERENT lark_id. v1's foreign
// key only checked the domain, so such a row could exist in a v1 database; the
// v2 composite foreign key (domain, app_id, lark_id) rejects it. The migration
// must drop it as an orphan, report it, and commit, instead of failing the M16
// foreign key check and rolling back on every start.
//
// Validates: Requirements 4.3, 5.17
func TestMigrateDataDropsDefaultOwnedByAnotherLarkID(t *testing.T) {
	const shared = "shared.example.com"

	f := testutil.V1Fixture{
		DomainUser: []testutil.V1DomainUser{
			{Domain: shared, LarkID: "ou_alice"},
			{Domain: "bravo.example.com", LarkID: "ou_bob"},
		},
		DefaultDomain: []testutil.V1DefaultDomain{
			// ou_bob's default names ou_alice's domain: valid under v1's
			// domain-only foreign key, impossible under v2's composite one.
			{LarkID: "ou_bob", Domain: shared, Orphan: true},
			{LarkID: "ou_alice", Domain: "bravo.example.com", Orphan: true},
		},
	}

	if byDomain, byFlag := mdataOrphansByDomain(f), f.DroppedDefaultDomains(); byDomain != 2 || byFlag != 2 {
		t.Fatalf("fixture drift: %d orphan(s) by (domain, lark_id), %d by flag, want 2", byDomain, byFlag)
	}

	d := newTestDBUnmigrated(t)
	testutil.ApplyV1Fixture(t, d.db, f)

	logs := testutil.CaptureLogs(t)
	report, err := NewMigrator(d).Migrate(context.Background())
	entries := logs.Entries()
	if err != nil {
		t.Fatalf("Migrate: %v (a default_domain row owned by another lark_id must be dropped, not abort the migration)", err)
	}
	if got := mdataDefaultDomainDropped(report); got != 2 {
		t.Errorf("report attributes %d dropped default_domain row(s), want 2", got)
	}
	if msg := mdataCheckDropIsOwnershipFilter(d, f, mdataDefaultDomainDropped(report)); msg != "" {
		t.Error(msg)
	}
	if msg := mdataCheckDatabaseWide(t, d, f); msg != "" {
		t.Error(msg)
	}
	if n := countRows(t, d, "default_domain"); n != 0 {
		t.Errorf("default_domain has %d row(s) after the migration, want 0", n)
	}
	if n := countRows(t, d, "domain_user"); n != 2 {
		t.Errorf("domain_user has %d row(s) after the migration, want both owners kept", n)
	}
	if _, fails := mdataCheckOrphanWarning(entries, 2, 0); len(fails) != 0 {
		t.Errorf("orphan discard warning:\n%s", strings.Join(fails, "\n"))
	}
}

// ---------------------------------------------------------------------------
// The orphan-discard warning, both sides (bugfix 2.40)
// ---------------------------------------------------------------------------

// mdataOrphanWitness identifies requirement 5.17's discard warning (migrate.go,
// M12). The positive side requires it, so a rewording that would slip past the
// silent side's search fails the positive side instead.
const mdataOrphanWitness = "orphan default_domain row(s)"

// mdataCommittedWitness identifies M19's success summary, the one line every
// successful migration logs.
const mdataCommittedWitness = "db: migration committed "

var (
	// The discard warning is prose, not key=value (the same shape class as the
	// M3 warning of task 8.7), so each of its two counts is located by the words
	// that name it and must match exactly once.
	mdataOrphanDroppedRe  = regexp.MustCompile(`discarded (\d+) orphan default_domain row\(s\)`)
	mdataOrphanMigratedRe = regexp.MustCompile(`; (\d+) row\(s\) migrated`)
)

// mdataCheckOrphanWarning judges what one successful migration logged against
// requirement 5.17's discard warning, from both sides:
//
//   - wantDropped > 0: exactly one entry mentions an orphan or a discard; it is
//     at warning level, carries mdataOrphanWitness, and names wantDropped as the
//     discarded count and wantKept as the migrated count, each exactly once;
//   - wantDropped == 0: no entry mentions an orphan or a discard at all.
//
// Either way the capture must hold exactly one M19 summary. Without that guard
// an empty capture (a logger writing somewhere else) would make the silent side
// pass on nothing.
//
// It returns one line of evidence for the -v output and the failures, empty
// when the log agrees.
func mdataCheckOrphanWarning(entries []string, wantDropped, wantKept int) (evidence string, fails []string) {
	var summaries, mentions []string
	for _, entry := range entries {
		if strings.Contains(entry, mdataCommittedWitness) {
			summaries = append(summaries, entry)
			continue
		}
		lower := strings.ToLower(entry)
		if strings.Contains(lower, "orphan") || strings.Contains(lower, "discard") {
			mentions = append(mentions, entry)
		}
	}
	all := "\n\t" + strings.Join(entries, "\n\t")

	if len(summaries) != 1 {
		fails = append(fails, fmt.Sprintf("the capture holds %d migration summary line(s), want exactly 1: without it the log was not captured and neither side proves anything:%s",
			len(summaries), all))
	}

	if wantDropped == 0 {
		if len(mentions) != 0 {
			fails = append(fails, fmt.Sprintf("a migration that dropped no default_domain row logged %d entr(ies) about orphans or a discard, want none (silent side of requirement 5.17's warning):%s",
				len(mentions), all))
		}
		return fmt.Sprintf("silent side: %d captured entr(ies), none mentions an orphan or a discard", len(entries)), fails
	}

	if len(mentions) != 1 {
		fails = append(fails, fmt.Sprintf("a migration that dropped %d orphan default_domain row(s) logged %d entr(ies) about orphans or a discard, want exactly 1 (requirement 5.17's warning):%s",
			wantDropped, len(mentions), all))
		return "", fails
	}
	line := mentions[0]
	if got := testutil.LogLineLevel(line); got != testutil.LogLevelWarning {
		fails = append(fails, fmt.Sprintf("the discard line is %s level, want warning:\n\t%s", got, line))
	}
	if !strings.Contains(line, mdataOrphanWitness) {
		fails = append(fails, fmt.Sprintf("the discard line lacks %q:\n\t%s", mdataOrphanWitness, line))
	}
	for _, v := range []struct {
		what string
		re   *regexp.Regexp
		want int
	}{
		{"discarded", mdataOrphanDroppedRe, wantDropped},
		{"migrated", mdataOrphanMigratedRe, wantKept},
	} {
		matches := v.re.FindAllStringSubmatch(line, -1)
		if len(matches) != 1 {
			fails = append(fails, fmt.Sprintf("the discard line names the %s count %d time(s) (pattern %q), want exactly once:\n\t%s",
				v.what, len(matches), v.re, line))
			continue
		}
		if got := matches[0][1]; got != strconv.Itoa(v.want) {
			fails = append(fails, fmt.Sprintf("the discard line gives the %s count as %s, want %d:\n\t%s",
				v.what, got, v.want, line))
		}
	}
	return "discard warning: " + line, fails
}

// mdataOrphansByDomain counts the default_domain rows of f whose (domain,
// lark_id) is not among f's domain_user rows — the injected orphans, derived
// from the data rather than read off the Orphan flags, so a fixture whose flags
// disagree with its rows is caught as drift before it can mislead an assertion.
func mdataOrphansByDomain(f testutil.V1Fixture) int {
	owned := make(map[string]bool, len(f.DomainUser))
	for _, row := range f.DomainUser {
		owned[mdataOwnerKey(row.Domain, row.LarkID)] = true
	}
	n := 0
	for _, row := range f.DefaultDomain {
		if !owned[mdataOwnerKey(row.Domain, row.LarkID)] {
			n++
		}
	}
	return n
}

// TestMigrateDataOrphanDropWarning asserts requirement 5.17's discard warning
// from both sides (bugfix 2.40), each on its own deterministic v1 database built
// through newTestDB's construction step (bugfix 3.34):
//
//   - with orphans: three default_domain rows whose domain nobody owns next to
//     two owned ones. Exactly one warning-level entry reports the discard, and
//     the count it names equals the THREE rows the fixture injected (not a
//     constant 1), the migrated count the two owned rows;
//   - without orphans: two default_domain rows, both owned. No entry mentions an
//     orphan or a discard. default_domain is present and non-empty here, so the
//     silence is owed to the absence of orphans, not to an empty or missing
//     table (the empty-database case of TestMigrateCommittedSummaryIsOneKeyValueLine
//     cannot tell those apart).
//
// Both sides also require the capture to hold the migration's own summary line,
// and tie the warning to the report's dropped count and to the migrated table.
//
// Named TestMigrateData… so the observation command of expected behaviour 2.40
// (`-run '^TestMigrateData'`) selects it.
//
// Validates: Requirements 5.17
func TestMigrateDataOrphanDropWarning(t *testing.T) {
	const injectedOrphans = 3

	withOrphans := testutil.V1Fixture{
		DomainUser: []testutil.V1DomainUser{
			{Domain: "alpha.orphan-warn.example", LarkID: "ou_ow_alice"},
			{Domain: "bravo.orphan-warn.example", LarkID: "ou_ow_bob"},
			{Domain: "charlie.orphan-warn.example", LarkID: "ou_ow_carol"},
		},
		DefaultDomain: []testutil.V1DefaultDomain{
			{LarkID: "ou_ow_alice", Domain: "alpha.orphan-warn.example"},
			{LarkID: "ou_ow_bob", Domain: "bravo.orphan-warn.example"},
			// carol still owns charlie, but her default points at a domain
			// that was unbound: the realistic way an orphan row arises.
			{LarkID: "ou_ow_carol", Domain: "gone1.orphan-warn.invalid", Orphan: true},
			{LarkID: "ou_ow_dave", Domain: "gone2.orphan-warn.invalid", Orphan: true},
			{LarkID: "ou_ow_erin", Domain: "gone3.orphan-warn.invalid", Orphan: true},
		},
	}
	withoutOrphans := testutil.V1Fixture{
		DomainUser: []testutil.V1DomainUser{
			{Domain: "alpha.orphan-quiet.example", LarkID: "ou_oq_alice"},
			{Domain: "bravo.orphan-quiet.example", LarkID: "ou_oq_bob"},
		},
		DefaultDomain: []testutil.V1DefaultDomain{
			{LarkID: "ou_oq_alice", Domain: "alpha.orphan-quiet.example"},
			{LarkID: "ou_oq_bob", Domain: "bravo.orphan-quiet.example"},
		},
	}

	cases := []struct {
		name    string
		fixture testutil.V1Fixture
		orphans int // injected: default_domain rows whose domain domain_user lacks
	}{
		{name: "with_3_orphan_rows_warns_once_with_the_injected_count", fixture: withOrphans, orphans: injectedOrphans},
		{name: "without_orphan_rows_stays_silent", fixture: withoutOrphans, orphans: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fixture
			if byDomain, byFlag := mdataOrphansByDomain(f), f.DroppedDefaultDomains(); byDomain != tc.orphans || byFlag != tc.orphans {
				t.Fatalf("fixture drift: %d orphan(s) by domain, %d by flag, want %d", byDomain, byFlag, tc.orphans)
			}
			kept := len(f.DefaultDomain) - tc.orphans
			if kept < 2 {
				t.Fatalf("fixture drift: %d owned default_domain row(s), want at least 2 so neither side runs on an empty table", kept)
			}

			d := newTestDBUnmigrated(t)
			testutil.ApplyV1Fixture(t, d.db, f)

			// Captured only around Migrate, so fixture setup cannot add lines.
			logs := testutil.CaptureLogs(t)
			report, err := NewMigrator(d).Migrate(context.Background())
			entries := logs.Entries()
			if err != nil {
				t.Fatalf("Migrate: %v", err)
			}

			evidence, fails := mdataCheckOrphanWarning(entries, tc.orphans, kept)
			for _, msg := range fails {
				t.Error(msg)
			}
			if got := mdataDefaultDomainDropped(report); got != tc.orphans {
				t.Errorf("the report attributes %d dropped default_domain row(s) to the migration, want the %d injected orphan(s)",
					got, tc.orphans)
			}
			if n := countRows(t, d, "default_domain"); n != kept {
				t.Errorf("default_domain holds %d row(s) after the migration, want the %d owned one(s)", n, kept)
			}
			if msg := mdataCheckDropIsOwnershipFilter(d, f, mdataDefaultDomainDropped(report)); msg != "" {
				t.Error(msg)
			}
			if !t.Failed() {
				t.Log(evidence)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Exactly one table missing, seven deterministic fixtures (bugfix 2.41)
// ---------------------------------------------------------------------------

// mdataSingleMissingCases names the seven deterministic fixtures of bugfix
// 2.41: each table of requirement 5.4 in turn is the ONLY one the old database
// lacks. The list is in migrationTables order, which
// TestMigrateDataSingleMissingTable checks, so a table added to the migration
// cannot go without its fixture.
var mdataSingleMissingCases = []struct {
	name    string
	missing string
}{
	{name: "only_domain_user_missing", missing: "domain_user"},
	{name: "only_default_domain_missing", missing: "default_domain"},
	{name: "only_block_sender_missing", missing: "block_sender"},
	{name: "only_block_domain_missing", missing: "block_domain"},
	{name: "only_block_receiver_missing", missing: "block_receiver"},
	{name: "only_user_settings_missing", missing: "user_settings"},
	{name: "only_broadcast_job_missing", missing: "broadcast_job"},
}

// mdataSingleMissingBase returns, freshly allocated on every call, the complete
// v1 database the seven fixtures are cut from: at least two rows in every table
// (requirement 15.3's floor, so "the row count is kept" is never judged on an
// empty table), and one default_domain orphan next to two owned rows, so the
// default_domain exception (after + dropped == before) runs with dropped > 0.
func mdataSingleMissingBase() testutil.V1Fixture {
	return testutil.V1Fixture{
		DomainUser: []testutil.V1DomainUser{
			{Domain: "alpha.single-missing.example", LarkID: "ou_sm_alice"},
			{Domain: "bravo.single-missing.example", LarkID: "ou_sm_bob"},
			{Domain: "o'hara.single-missing.example", LarkID: "ou_sm_alice"},
		},
		DefaultDomain: []testutil.V1DefaultDomain{
			{LarkID: "ou_sm_alice", Domain: "alpha.single-missing.example"},
			{LarkID: "ou_sm_bob", Domain: "bravo.single-missing.example"},
			{LarkID: "ou_sm_carol", Domain: "gone.single-missing.invalid", Orphan: true},
		},
		BlockSender: []testutil.V1Block{
			{LarkID: "ou_sm_alice", Target: "spam@bad.example"},
			{LarkID: "ou_sm_bob", Target: "spam@bad.example"},
		},
		BlockDomain: []testutil.V1Block{
			{LarkID: "ou_sm_alice", Target: "bad.example"},
			{LarkID: "ou_sm_bob", Target: "多字节-UTF8-⚑.example"},
		},
		BlockReceiver: []testutil.V1Block{
			{LarkID: "ou_sm_alice", Target: "bulk@news.test"},
			{LarkID: "ou_sm_bob", Target: "line1\nline2@news.test"},
		},
		UserSettings: []testutil.V1UserSetting{
			{LarkID: "ou_sm_alice", Lang: "zh-Hans", LangSource: "manual"},
			{LarkID: "ou_sm_carol", Lang: "en", LangSource: "auto"},
		},
		BroadcastJob: []testutil.V1BroadcastJob{
			{
				RequestID: "req-sm-0001", Message: "hello", Status: "done",
				Total: 4, Sent: 3, Failed: 1, ErrorSummary: "1 failed",
				CreatedAt: 1700000000, UpdatedAt: 1700000010,
			},
			{
				RequestID: "req-sm-0002", Message: "line1\nline2", Status: "pending",
				Total: 2, CreatedAt: 1700000100, UpdatedAt: 1700000100,
			},
		},
	}
}

// mdataWithoutTable returns the base database with exactly `missing` removed.
// Without domain_user no default_domain row has an owner, so every one of them
// becomes an orphan the migration must drop (requirement 5.17) and its flag is
// set accordingly.
func mdataWithoutTable(t *testing.T, missing string) testutil.V1Fixture {
	t.Helper()
	f := mdataSingleMissingBase()
	f.Absent = []string{missing}
	switch missing {
	case "domain_user":
		f.DomainUser = nil
		for i := range f.DefaultDomain {
			f.DefaultDomain[i].Orphan = true
		}
	case "default_domain":
		f.DefaultDomain = nil
	case "block_sender":
		f.BlockSender = nil
	case "block_domain":
		f.BlockDomain = nil
	case "block_receiver":
		f.BlockReceiver = nil
	case "user_settings":
		f.UserSettings = nil
	case "broadcast_job":
		f.BroadcastJob = nil
	default:
		t.Fatalf("no table %q among the seven of requirement 5.4", missing)
	}
	return f
}

// mdataTableExistsNow reports whether table is present in the database, read
// straight from sqlite_master.
func mdataTableExistsNow(t *testing.T, d *DB, table string) bool {
	t.Helper()
	var n int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table,
	).Scan(&n); err != nil {
		t.Fatalf("look up table %s in sqlite_master: %v", table, err)
	}
	return n == 1
}

// mdataReportEntry returns the report's entry for table, failing the test when
// the report does not cover it.
func mdataReportEntry(t *testing.T, report MigrationReport, table string) TableMigration {
	t.Helper()
	for _, tm := range report.Tables {
		if tm.Table == table {
			return tm
		}
	}
	t.Fatalf("the migration report does not cover %s: %+v", table, report.Tables)
	return TableMigration{}
}

// TestMigrateDataSingleMissingTable is the table-driven deterministic case of
// requirement 5.12 (bugfix 2.41): seven named fixtures, each a complete v1
// database lacking exactly one of the seven tables, each built through
// newTestDB's construction step on its own temp directory and database file
// (bugfix 3.34). For every one of them:
//
//   - the migration succeeds;
//   - the missing table is created with the target column list, holds 0 rows,
//     and the report says existed=false, before=after=dropped=0;
//   - each of the other six tables keeps its row count, counted in the migrated
//     database: before == after for five of them, and for default_domain
//     after + dropped == before with dropped equal to the injected orphans (all
//     of its rows when domain_user is the missing table);
//   - the property's own row-by-row, report, ownership-filter and database-wide
//     checks hold, and requirement 5.17's discard warning agrees with the
//     dropped count from whichever side applies.
//
// The random mask dimension of TestMigrateDataPreservationProperty stays as a
// supplement; this test is what makes all seven single-table cases run on
// every run rather than when the draw happens to hit them.
//
// Validates: Requirements 5.12, 5.17
func TestMigrateDataSingleMissingTable(t *testing.T) {
	if len(mdataSingleMissingCases) != len(migrationTables) {
		t.Fatalf("%d single-missing-table fixture(s) for %d migrated table(s): every table needs exactly one",
			len(mdataSingleMissingCases), len(migrationTables))
	}
	for i, tc := range mdataSingleMissingCases {
		if tc.missing != migrationTables[i] {
			t.Fatalf("fixture %d (%s) removes %q, want %q (migrationTables order)", i, tc.name, tc.missing, migrationTables[i])
		}
	}

	for _, tc := range mdataSingleMissingCases {
		t.Run(tc.name, func(t *testing.T) {
			f := mdataWithoutTable(t, tc.missing)
			for _, table := range migrationTables {
				if table == tc.missing {
					if f.Has(table) || f.RowCount(table) != 0 {
						t.Fatalf("fixture drift: %s is meant to be missing but has=%t rows=%d", table, f.Has(table), f.RowCount(table))
					}
					continue
				}
				if !f.Has(table) || f.RowCount(table) < 2 {
					t.Fatalf("fixture drift: %s has=%t rows=%d, want present with at least 2 rows", table, f.Has(table), f.RowCount(table))
				}
			}
			if byDomain, byFlag := mdataOrphansByDomain(f), f.DroppedDefaultDomains(); byDomain != byFlag {
				t.Fatalf("fixture drift: %d orphan(s) by domain but %d by flag", byDomain, byFlag)
			}

			d := newTestDBUnmigrated(t)
			testutil.ApplyV1Fixture(t, d.db, f)
			// The old database really lacks exactly this one table.
			for _, table := range migrationTables {
				if got, want := mdataTableExistsNow(t, d, table), table != tc.missing; got != want {
					t.Fatalf("fixture drift: before the migration %s exists=%t, want %t", table, got, want)
				}
			}

			logs := testutil.CaptureLogs(t)
			report, err := NewMigrator(d).Migrate(context.Background())
			entries := logs.Entries()
			if err != nil {
				t.Fatalf("Migrate on a v1 database lacking only %s returned %v, want success: a missing table is created empty, not an error (requirement 5.12)",
					tc.missing, err)
			}

			// The missing table: created with the target structure, empty.
			cols, err := mdataTableColumns(d, tc.missing)
			if err != nil {
				t.Fatalf("read the structure of %s: %v", tc.missing, err)
			}
			if want := mdataTargetColumns[tc.missing]; strings.Join(cols, ",") != strings.Join(want, ",") {
				t.Errorf("%s was missing from the old database and has columns %v after the migration, want %v",
					tc.missing, cols, want)
			}
			if n := countRows(t, d, tc.missing); n != 0 {
				t.Errorf("%s was missing from the old database and holds %d row(s) after the migration, want 0", tc.missing, n)
			}
			if tm := mdataReportEntry(t, report, tc.missing); tm.Existed || tm.Before != 0 || tm.After != 0 || tm.Dropped != 0 {
				t.Errorf("the report for %s says existed=%t before=%d after=%d dropped=%d, want false/0/0/0",
					tc.missing, tm.Existed, tm.Before, tm.After, tm.Dropped)
			}

			// The other six: row counts kept, counted in the migrated tables.
			orphans := mdataOrphansByDomain(f)
			for _, table := range migrationTables {
				if table == tc.missing {
					continue
				}
				before, after := f.RowCount(table), countRows(t, d, table)
				if table == "default_domain" {
					if after+orphans != before {
						t.Errorf("default_domain: after(%d) + dropped(%d) != before(%d)", after, orphans, before)
					}
					if tm := mdataReportEntry(t, report, table); tm.Dropped != orphans {
						t.Errorf("the report says %d default_domain row(s) were dropped, want the %d injected orphan(s)", tm.Dropped, orphans)
					}
					continue
				}
				if after != before {
					t.Errorf("%s holds %d row(s) after the migration, want the %d it held before", table, after, before)
				}
			}

			// Everything the property asserts, on this fixture.
			if msg := mdataCheckReportShape(report, f); msg != "" {
				t.Error(msg)
			}
			for _, table := range migrationTables {
				if msg := mdataCheckTable(t, d, f, table); msg != "" {
					t.Error(msg)
				}
			}
			if msg := mdataCheckDropIsOwnershipFilter(d, f, mdataDefaultDomainDropped(report)); msg != "" {
				t.Error(msg)
			}
			if msg := mdataCheckDatabaseWide(t, d, f); msg != "" {
				t.Error(msg)
			}
			evidence, fails := mdataCheckOrphanWarning(entries, orphans, f.ExpectedAfter("default_domain"))
			for _, msg := range fails {
				t.Error(msg)
			}

			if !t.Failed() {
				t.Logf("%s created with columns %v and 0 rows; the other six kept their counts, fixture %s; %s",
					tc.missing, cols, mdataDescribe(f), evidence)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Expected and actual rows
// ---------------------------------------------------------------------------

// mdataExpectedRows renders the rows table must hold after the migration, in the
// same encoding mdataReadRows produces, sorted so the comparison is independent
// of storage order.
//
// Every row carries config.DefaultAppID (requirement 5.4). default_domain is the
// one filtered table: a row survives exactly when its domain appears in the
// fixture's domain_user, which is the condition requirement 5.17 states — derived
// here from the fixture's domain set rather than read off the generator's orphan
// flag, so the two agree only if the migration really filtered on ownership.
func mdataExpectedRows(f testutil.V1Fixture, table string) []string {
	cols := mdataTargetColumns[table]
	app := config.DefaultAppID

	var rows []string
	add := func(values ...any) { rows = append(rows, mdataEncodeRow(cols, values)) }

	switch table {
	case "domain_user":
		for _, r := range f.DomainUser {
			add(r.Domain, app, r.LarkID)
		}
	case "default_domain":
		owned := make(map[string]bool, len(f.DomainUser))
		for _, r := range f.DomainUser {
			owned[mdataOwnerKey(r.Domain, r.LarkID)] = true
		}
		for _, r := range f.DefaultDomain {
			if !owned[mdataOwnerKey(r.Domain, r.LarkID)] {
				continue
			}
			add(app, r.LarkID, r.Domain)
		}
	case "block_sender", "block_domain", "block_receiver":
		var blocks []testutil.V1Block
		switch table {
		case "block_sender":
			blocks = f.BlockSender
		case "block_domain":
			blocks = f.BlockDomain
		default:
			blocks = f.BlockReceiver
		}
		for _, r := range blocks {
			add(app, r.LarkID, r.Target)
		}
	case "user_settings":
		for _, r := range f.UserSettings {
			add(app, r.LarkID, r.Lang, r.LangSource)
		}
	case "broadcast_job":
		for _, r := range f.BroadcastJob {
			add(app, r.RequestID, r.Message, r.Status,
				int64(r.Total), int64(r.Sent), int64(r.Failed),
				r.ErrorSummary, r.CreatedAt, r.UpdatedAt)
		}
	}
	sort.Strings(rows)
	return rows
}

// mdataReadRows returns every row of table encoded as `col=value` pairs in
// mdataTargetColumns order, sorted. table always comes from migrationTables, so
// interpolating it into the statement is safe (SQLite binds values, not
// identifiers).
func mdataReadRows(d *DB, table string) ([]string, error) {
	cols := mdataTargetColumns[table]
	quoted := make([]string, len(cols))
	for i, name := range cols {
		quoted[i] = `"` + name + `"`
	}

	rows, err := d.db.Query(`SELECT ` + strings.Join(quoted, ", ") + ` FROM "` + table + `"`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var encoded []string
	for rows.Next() {
		values := make([]any, len(cols))
		targets := make([]any, len(cols))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		encoded = append(encoded, mdataEncodeRow(cols, values))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(encoded)
	return encoded, nil
}

// mdataEncodeRow renders one row as `col=value` pairs. Both the expected and the
// actual side go through it, so a difference in the printed form is a difference
// in the data.
func mdataEncodeRow(cols []string, values []any) string {
	fields := make([]string, len(cols))
	for i, name := range cols {
		fields[i] = name + "=" + mdataEncodeValue(values[i])
	}
	return strings.Join(fields, " ")
}

// mdataEncodeValue renders one column value so that quotes, newlines and
// non-ASCII survive the round trip and so that a text value never encodes like
// an integer one. TEXT arrives as string or []byte depending on the driver, so
// both map to the quoted form.
func mdataEncodeValue(v any) string {
	switch value := v.(type) {
	case nil:
		return "<null>"
	case string:
		return strconv.Quote(value)
	case []byte:
		return strconv.Quote(string(value))
	case int64:
		return strconv.FormatInt(value, 10)
	case int:
		return strconv.Itoa(value)
	default:
		return fmt.Sprintf("%T(%v)", v, v)
	}
}

// mdataDiffRows describes how got differs from want, or returns "" when the two
// sorted lists are equal. At most mdataMaxDiffLines differences are spelled out
// so a failure on a 20-row table stays readable.
func mdataDiffRows(want, got []string) string {
	remaining := make(map[string]int, len(got))
	for _, row := range got {
		remaining[row]++
	}
	var lines []string
	for _, row := range want {
		if remaining[row] > 0 {
			remaining[row]--
			continue
		}
		lines = append(lines, "  missing: "+row)
	}
	for _, row := range got {
		if remaining[row] > 0 {
			remaining[row]--
			lines = append(lines, "  unexpected: "+row)
		}
	}
	if len(lines) == 0 {
		if len(want) != len(got) {
			return fmt.Sprintf("  row count %d != %d with identical contents", len(want), len(got))
		}
		return ""
	}
	if len(lines) > mdataMaxDiffLines {
		extra := len(lines) - mdataMaxDiffLines
		lines = append(lines[:mdataMaxDiffLines:mdataMaxDiffLines],
			fmt.Sprintf("  ... and %d more difference(s)", extra))
	}
	return strings.Join(lines, "\n")
}

// mdataMaxDiffLines caps how many row differences mdataDiffRows prints.
const mdataMaxDiffLines = 10

// ---------------------------------------------------------------------------
// Small database queries
// ---------------------------------------------------------------------------

// mdataForeignAppRows counts the rows of table whose app_id is not
// config.DefaultAppID.
func mdataForeignAppRows(d *DB, table string) (int, error) {
	var n int
	err := d.db.QueryRow(
		`SELECT COUNT(*) FROM "`+table+`" WHERE app_id <> ?`, config.DefaultAppID,
	).Scan(&n)
	return n, err
}

// mdataForeignKeyCheck runs PRAGMA foreign_key_check over the whole database and
// returns one description per violation, empty when the migrated data satisfies
// every foreign key (requirement 5.7).
func mdataForeignKeyCheck(d *DB) ([]string, error) {
	rows, err := d.db.Query("PRAGMA foreign_key_check")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var violations []string
	for rows.Next() {
		var (
			child  string
			rowID  any
			parent string
			fkID   int
		)
		if err := rows.Scan(&child, &rowID, &parent, &fkID); err != nil {
			return nil, err
		}
		violations = append(violations,
			fmt.Sprintf("child=%s rowid=%v parent=%s fk=%d", child, rowID, parent, fkID))
	}
	return violations, rows.Err()
}

// mdataTableColumns returns table's column names in cid order, or an empty slice
// when the table does not exist.
func mdataTableColumns(d *DB, table string) ([]string, error) {
	rows, err := d.db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// mdataDescribe renders a fixture compactly for a failure message: which tables
// the existence mask removed, how many rows each present table holds, and how
// many default_domain rows are orphans.
func mdataDescribe(f testutil.V1Fixture) string {
	parts := make([]string, 0, len(testutil.V1Tables))
	for _, table := range testutil.V1Tables {
		if !f.Has(table) {
			parts = append(parts, table+"=<absent>")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%d", table, f.RowCount(table)))
	}
	return fmt.Sprintf("[%s orphans=%d]", strings.Join(parts, " "), f.DroppedDefaultDomains())
}
