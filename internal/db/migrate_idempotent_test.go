package db

// migrate_idempotent_test.go owns Property 7 of the multi-app-support design:
// running the Migrator twice in a row leaves the database exactly as running it
// once did, and the second run reports "nothing to do" without writing a single
// byte.
//
// The second run is expected to bail out at M2 — the `user_version` check — which
// happens BEFORE the pragma changes, before the transaction and before any DDL.
// So "idempotent" is asserted at two levels here:
//
//   - the observable database (structure, `user_version`, every row of the seven
//     tables) is byte-for-byte what one migration produced, and
//   - the database was not written to at all: `data_version` (bumped by a commit
//     from any other connection), `schema_version` (bumped by any DDL) and the
//     sizes of the main database file and its WAL are all unchanged.
//
// The same two levels judge the M3 branch — a database whose `user_version` is
// ABOVE SchemaVersionTarget, written by a newer build — in
// TestIdemMigrateSkipsNewerSchemaVersion: Migrate must return success, log one
// warning naming both versions, and leave structure, rows and file untouched
// (requirement 5.13, bugfix 2.37). Until that case existed the branch had never
// been executed by any test (bugfix 1.37).
//
// Every package-level identifier in this file carries the `idem` prefix so it
// cannot collide with the other migration test files of this package.
//
// Validates: Requirements 5.1, 5.3, 5.13

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/testutil"
)

// idemMinSuccessfulTests is the number of v1 fixtures the property must survive.
// Task 6.6 requires at least 100.
const idemMinSuccessfulTests = 100

// idemParams returns the gopter parameters for this file.
func idemParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = idemMinSuccessfulTests
	return params
}

// idemFailf builds the non-empty string a gopter check function returns to
// falsify the property. The empty string means the property held for the sample.
func idemFailf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// idemWriteWitness is the evidence that the database file was left untouched.
//
//   - DataVersion is SQLite's `PRAGMA data_version`, which changes when ANOTHER
//     connection commits. It is therefore read on a connection that is PINNED
//     for the whole second Migrate, forcing the Migrator onto a different
//     physical connection: any commit it made would show up here.
//   - SchemaVersion is bumped by every DDL statement, so it catches a CREATE,
//     DROP or RENAME even if the row content ends up identical.
//   - MainSize / WALSize catch a physical append that somehow left both counters
//     alone. A missing file is recorded as -1 rather than 0, so "no WAL yet" and
//     "empty WAL" stay distinguishable.
type idemWriteWitness struct {
	DataVersion   int
	SchemaVersion int
	MainSize      int64
	WALSize       int64
}

func (w idemWriteWitness) String() string {
	return fmt.Sprintf("data_version=%d schema_version=%d main=%dB wal=%dB",
		w.DataVersion, w.SchemaVersion, w.MainSize, w.WALSize)
}

// idemCaptureWrites reads the write witness. c must be a connection the caller
// holds across the operation under test; failures here are defects of the test
// setup, not counterexamples, so they abort with Fatalf.
func idemCaptureWrites(t testing.TB, c *sql.Conn, dbPath string) idemWriteWitness {
	t.Helper()
	ctx := context.Background()

	var w idemWriteWitness
	if err := c.QueryRowContext(ctx, "PRAGMA data_version").Scan(&w.DataVersion); err != nil {
		t.Fatalf("read data_version: %v", err)
	}
	if err := c.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&w.SchemaVersion); err != nil {
		t.Fatalf("read schema_version: %v", err)
	}
	w.MainSize = idemFileSize(t, dbPath)
	w.WALSize = idemFileSize(t, dbPath+"-wal")
	return w
}

// idemFileSize returns the size of path, or -1 when it does not exist.
func idemFileSize(t testing.TB, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	switch {
	case os.IsNotExist(err):
		return -1
	case err != nil:
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Size()
}

// TestMigrateIsIdempotentProperty is Property 7.
//
// For any v1 database fixture: the first Migrate succeeds and reaches
// SchemaVersionTarget; the second returns success with Applied false and an empty
// per-table report; the database after two migrations equals the database after
// one in `user_version`, in the structure of all seven tables (columns, primary
// keys, indexes, foreign keys) and row by row; and the second run performs no
// write at all.
//
// Validates: Requirements 5.1, 5.3
//
// Feature: multi-app-support, Property 7: 对于任意 v1 数据库夹具，连续执行两次 Migrate 后的数据库与只执行一次后的数据库在下列所有维度上相等：user_version、七张表的结构（列、主键、索引、外键）、七张表的逐行内容；且第二次执行返回成功、Applied == false，并且不产生任何写入。
func TestMigrateIsIdempotentProperty(t *testing.T) {
	properties := gopter.NewProperties(idemParams())

	properties.Property("a second Migrate changes nothing and writes nothing", prop.ForAll(
		func(fixture testutil.V1Fixture) string {
			ctx := context.Background()

			// New creates no tables, so the fixture owns the whole v1 schema.
			// newTestDB is deliberately NOT used: it already migrates, which
			// would leave no v1 database to migrate from.
			cfg := newTestConfig(t)
			d, err := New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = d.Close() }()

			testutil.ApplyV1Fixture(t, d.db, fixture)

			// --- first migration: the baseline ---
			first, err := NewMigrator(d).Migrate(ctx)
			if err != nil {
				return idemFailf("first Migrate failed on fixture (absent=%v): %v", fixture.Absent, err)
			}
			if !first.Applied {
				return idemFailf("first Migrate reported Applied=false on a v1 database (absent=%v)", fixture.Absent)
			}
			if first.ToVersion != SchemaVersionTarget {
				return idemFailf("first Migrate reached version %d, want %d", first.ToVersion, SchemaVersionTarget)
			}

			once := testutil.SnapshotAllTables(t, d.db)
			if once.UserVersion != SchemaVersionTarget {
				return idemFailf("user_version after one migration = %d, want %d",
					once.UserVersion, SchemaVersionTarget)
			}

			// Pin a connection for the whole second run: data_version only
			// reports commits made by OTHER connections, and holding this one
			// guarantees the Migrator gets a different one from the pool.
			pinned, err := d.db.Conn(ctx)
			if err != nil {
				t.Fatalf("pin witness connection: %v", err)
			}
			defer func() { _ = pinned.Close() }()
			before := idemCaptureWrites(t, pinned, cfg.DBPath())

			// --- second migration: must be a complete no-op ---
			second, err := NewMigrator(d).Migrate(ctx)
			if err != nil {
				return idemFailf("second Migrate failed on an already-migrated database: %v", err)
			}
			if second.Applied {
				return idemFailf("second Migrate reported Applied=true, want false: the database is already at version %d",
					SchemaVersionTarget)
			}
			if second.FromVersion != SchemaVersionTarget || second.ToVersion != SchemaVersionTarget {
				return idemFailf("second Migrate reported %d -> %d, want %d -> %d (the version must not move)",
					second.FromVersion, second.ToVersion, SchemaVersionTarget, SchemaVersionTarget)
			}
			if len(second.Tables) != 0 {
				return idemFailf("second Migrate reported %d per-table entr(ies), want 0: no table was touched",
					len(second.Tables))
			}

			after := idemCaptureWrites(t, pinned, cfg.DBPath())
			if after != before {
				return idemFailf("second Migrate wrote to the database: before {%s}, after {%s}", before, after)
			}

			// --- the database itself must be indistinguishable ---
			twice := testutil.SnapshotAllTables(t, d.db)
			if !once.Equal(twice) {
				return idemFailf("database after two migrations differs from after one (absent=%v):\n%s",
					fixture.Absent, once.Diff(twice))
			}
			return ""
		},
		testutil.GenV1Fixture(),
	))

	properties.TestingRun(t)
}

// TestIdemMigrateTwiceOnFreshDatabase is the deterministic companion of the
// property: the empty-database path (requirement 5.9) migrated a second time.
// newTestDB has already run the first migration, so this covers the case the
// generator reaches only when the existence mask removes all seven tables.
func TestIdemMigrateTwiceOnFreshDatabase(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	once := testutil.SnapshotAllTables(t, d.db)

	report, err := NewMigrator(d).Migrate(ctx)
	if err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if report.Applied {
		t.Errorf("report.Applied = true, want false on an already-migrated database")
	}
	if report.FromVersion != SchemaVersionTarget || report.ToVersion != SchemaVersionTarget {
		t.Errorf("report = %d -> %d, want %d -> %d",
			report.FromVersion, report.ToVersion, SchemaVersionTarget, SchemaVersionTarget)
	}
	if len(report.Tables) != 0 {
		t.Errorf("report covers %d table(s), want 0: nothing was touched", len(report.Tables))
	}

	twice := testutil.SnapshotAllTables(t, d.db)
	if !once.Equal(twice) {
		t.Errorf("database changed across a no-op migration:\n%s", once.Diff(twice))
	}
	for _, name := range migrationTables {
		if n := countRows(t, d, name); n != 0 {
			t.Errorf("table %q has %d row(s) after two migrations of an empty database, want 0", name, n)
		}
	}
}

// --- M3: a database newer than this build (bugfix 2.37) ---

// idemNewerSchemaVersion is the Schema_Version the M3 fixture carries: above
// SchemaVersionTarget, as if a newer build had migrated the file. Bugfix 2.37
// names the literal 3; idemPresetNewerVersion is the statement that writes it,
// spelled out so the fixture can be found by the value it presets.
const (
	idemNewerSchemaVersion = 3
	idemPresetNewerVersion = "PRAGMA user_version = 3"
)

// idemM3Witnesses are the two phrases of the M3 warning (migrate.go) that bugfix
// 1.37 found in no test file at all. The case asserts both and echoes the line
// with t.Logf, so the -v output of the 2.37 observation command carries them.
var idemM3Witnesses = []string{"newer than this build", "skipping migration"}

// The M3 warning is prose, not key=value — which no clause forbids: requirement
// 5.13 and the design's M3 step only ask the line to carry both versions (checked
// in design.md §5 of the remediation spec, not a Finding). So each version number
// is located by the words that designate it rather than parsed out of a field:
// the database's Schema_Version, then this build's target. Both patterns must
// match exactly once, which rules out a line that names either version
// ambiguously.
var (
	idemM3DatabaseVersionRe = regexp.MustCompile(`\bdatabase Schema_Version is (\d+)\b`)
	idemM3TargetVersionRe   = regexp.MustCompile(`\btarget Schema_Version (\d+)\b`)
)

// idemDatabaseImage is what the M3 case compares before and after Migrate:
//
//   - Snapshot: user_version plus, for each of the seven tables, its columns,
//     indexes, foreign keys and every row (testutil.SnapshotAllTables);
//   - Objects: the whole sqlite_master listing with each object's SQL text, which
//     also catches what the snapshot cannot see — an object outside the seven
//     tables (a leftover "__v2" staging table, say) or a changed CHECK clause;
//   - Rows: the row count of each table, compared table by table so a failure
//     names the table.
type idemDatabaseImage struct {
	Snapshot testutil.Snapshot
	Objects  []string
	Rows     map[string]int
}

// idemCaptureImage reads the image through the live pool.
func idemCaptureImage(t *testing.T, d *DB) idemDatabaseImage {
	t.Helper()
	img := idemDatabaseImage{
		Snapshot: testutil.SnapshotAllTables(t, d.db),
		Objects:  idemSchemaObjects(t, d),
		Rows:     make(map[string]int, len(migrationTables)),
	}
	for _, table := range migrationTables {
		img.Rows[table] = countRows(t, d, table)
	}
	return img
}

// idemSchemaObjects lists every schema object with its defining SQL, in a stable
// order. Automatic indexes have no SQL text and are rendered as "<no sql>".
func idemSchemaObjects(t *testing.T, d *DB) []string {
	t.Helper()
	rows, err := d.db.Query(`SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatalf("list schema objects: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var objects []string
	for rows.Next() {
		var typ, name, table string
		var text sql.NullString
		if err := rows.Scan(&typ, &name, &table, &text); err != nil {
			t.Fatalf("scan schema object: %v", err)
		}
		body := "<no sql>"
		if text.Valid {
			body = text.String
		}
		objects = append(objects, typ+" "+name+" on "+table+": "+body)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate schema objects: %v", err)
	}
	return objects
}

// idemMainDatabaseFile returns the path of the main database file of d, which
// the write witness stats. newTestDB keeps its config to itself, so the path is
// read back from SQLite rather than rebuilt from a second, unrelated config.
func idemMainDatabaseFile(t *testing.T, d *DB) string {
	t.Helper()
	rows, err := d.db.Query("PRAGMA database_list")
	if err != nil {
		t.Fatalf("PRAGMA database_list: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var path string
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			t.Fatalf("scan database_list: %v", err)
		}
		if name == "main" {
			path = file
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate database_list: %v", err)
	}
	if path == "" {
		t.Fatalf("PRAGMA database_list reported no file for the main database")
	}
	if idemFileSize(t, path) < 0 {
		t.Fatalf("main database file %s does not exist, so its size cannot witness a write", path)
	}
	return path
}

// idemSeedAllTables puts rows into all seven tables of a migrated database
// through the package's own write paths — two Apps, one user each — so the M3
// case compares populated tables, not empty ones. default_domain is seeded with
// the raw helper because the quick-start path would pick a random name.
func idemSeedAllTables(t *testing.T, d *DB) {
	t.Helper()
	ctx := context.Background()

	users := []struct{ appID, larkID, domain string }{
		{appA, "ou_idem_m3_alice", "alice-m3.example.com"},
		{appB, "ou_idem_m3_bob", "bob-m3.example.com"},
	}
	for _, u := range users {
		if err := d.InsertDomain(ctx, u.domain, u.appID, u.larkID); err != nil {
			t.Fatalf("seed domain_user %s/%s: %v", u.appID, u.domain, err)
		}
		insertDefaultDomain(t, d, u.domain, u.appID, u.larkID)
		if err := d.InsertBlockSender(ctx, u.appID, u.larkID, "spam@sender-m3.example"); err != nil {
			t.Fatalf("seed block_sender %s: %v", u.appID, err)
		}
		if err := d.InsertBlockDomain(ctx, u.appID, u.larkID, "blocked-m3.example"); err != nil {
			t.Fatalf("seed block_domain %s: %v", u.appID, err)
		}
		if err := d.InsertBlockReceiver(ctx, u.appID, u.larkID, "inbox@"+u.domain); err != nil {
			t.Fatalf("seed block_receiver %s: %v", u.appID, err)
		}
		if err := d.SetUserLang(ctx, u.appID, u.larkID, "en", LangSourceManual); err != nil {
			t.Fatalf("seed user_settings %s: %v", u.appID, err)
		}
		created, _, err := d.CreateBroadcastJob(ctx, u.appID, "req-idem-m3", "hello from a newer build")
		if err != nil || !created {
			t.Fatalf("seed broadcast_job %s: created=%t err=%v", u.appID, created, err)
		}
	}
}

// TestIdemMigrateSkipsNewerSchemaVersion is the deterministic case of the M3
// branch (bugfix 2.37). A database whose Schema_Version is above
// SchemaVersionTarget was written by a newer build; this build does not know its
// schema, so Migrate must skip — and skipping is not an error (requirement 5.13):
//
//   - Migrate returns nil, Applied false, FromVersion == ToVersion == 3 (the
//     version must not move, least of all downwards) and no per-table report;
//   - it logs exactly one entry, at warning level, carrying both witness phrases,
//     the database's Schema_Version 3 and the target SchemaVersionTarget;
//   - the database is untouched: the snapshot of the seven tables (structure and
//     rows), the sqlite_master listing and every table's row count are equal
//     before and after, user_version still reads 3, and the write witness of
//     Property 7 (data_version on a pinned connection, schema_version, main and
//     WAL file sizes) is unchanged — zero writes, not merely equal content.
//
// The fixture is built independently through newTestDB (its own temp directory
// and database file, bugfix 3.34): the target schema via the production
// Migrator, rows in all seven tables, then idemPresetNewerVersion.
//
// Named TestIdem… so the observation command of expected behaviour 2.37
// (`-run '^TestIdem'`) selects it.
//
// Validates: Requirements 5.13
func TestIdemMigrateSkipsNewerSchemaVersion(t *testing.T) {
	if idemNewerSchemaVersion <= SchemaVersionTarget {
		t.Fatalf("fixture drift: idemNewerSchemaVersion = %d is not above SchemaVersionTarget = %d, so Migrate would not reach M3",
			idemNewerSchemaVersion, SchemaVersionTarget)
	}
	d := newTestDB(t)
	ctx := context.Background()

	// --- fixture: a populated target-schema database claiming version 3 ---
	idemSeedAllTables(t, d)
	if _, err := d.db.ExecContext(ctx, idemPresetNewerVersion); err != nil {
		t.Fatalf("%s: %v", idemPresetNewerVersion, err)
	}
	before := idemCaptureImage(t, d)
	if before.Snapshot.UserVersion != idemNewerSchemaVersion {
		t.Fatalf("fixture drift: user_version reads %d after %q, want %d",
			before.Snapshot.UserVersion, idemPresetNewerVersion, idemNewerSchemaVersion)
	}
	for _, table := range migrationTables {
		if before.Rows[table] == 0 {
			t.Fatalf("fixture drift: table %q is empty, so equal row counts would prove nothing about it", table)
		}
	}

	// Pin the witness connection for the whole call (see idemWriteWitness): the
	// Migrator has to take a different one, whose commits data_version reports.
	dbPath := idemMainDatabaseFile(t, d)
	pinned, err := d.db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin witness connection: %v", err)
	}
	defer func() { _ = pinned.Close() }()
	writesBefore := idemCaptureWrites(t, pinned, dbPath)

	// --- the call under test ---
	logs := testutil.CaptureLogs(t)
	report, err := NewMigrator(d).Migrate(ctx)
	entries := logs.Entries()
	writesAfter := idemCaptureWrites(t, pinned, dbPath)

	// --- success, and a report that says nothing moved ---
	if err != nil {
		t.Fatalf("Migrate on a Schema_Version %d database returned %v, want success: a newer database is skipped, not an error (requirement 5.13)",
			idemNewerSchemaVersion, err)
	}
	if report.Applied {
		t.Errorf("report.Applied = true, want false: this build must not migrate a Schema_Version %d database", idemNewerSchemaVersion)
	}
	if report.FromVersion != idemNewerSchemaVersion || report.ToVersion != idemNewerSchemaVersion {
		t.Errorf("report = %d -> %d, want %d -> %d (the version must not move, least of all down to %d)",
			report.FromVersion, report.ToVersion, idemNewerSchemaVersion, idemNewerSchemaVersion, SchemaVersionTarget)
	}
	if len(report.Tables) != 0 {
		t.Errorf("report covers %d table(s), want 0: no table may be touched", len(report.Tables))
	}

	// --- exactly one warning, naming both versions ---
	if len(entries) != 1 {
		t.Fatalf("Migrate logged %d entr(ies), want exactly 1 (the M3 warning):\n\t%s",
			len(entries), strings.Join(entries, "\n\t"))
	}
	line := entries[0]
	t.Logf("M3 warning: %s", line)
	if got := testutil.LogLineLevel(line); got != testutil.LogLevelWarning {
		t.Errorf("the M3 line is %s level, want warning:\n\t%s", got, line)
	}
	for _, witness := range idemM3Witnesses {
		if !strings.Contains(line, witness) {
			t.Errorf("the M3 warning lacks %q:\n\t%s", witness, line)
		}
	}
	for _, v := range []struct {
		what string
		re   *regexp.Regexp
		want int
	}{
		{"the database's Schema_Version", idemM3DatabaseVersionRe, idemNewerSchemaVersion},
		{"this build's target Schema_Version", idemM3TargetVersionRe, SchemaVersionTarget},
	} {
		matches := v.re.FindAllStringSubmatch(line, -1)
		if len(matches) != 1 {
			t.Errorf("the M3 warning names %s %d time(s) (pattern %q), want exactly once:\n\t%s",
				v.what, len(matches), v.re, line)
			continue
		}
		if got := matches[0][1]; got != strconv.Itoa(v.want) {
			t.Errorf("the M3 warning gives %s as %s, want %d:\n\t%s", v.what, got, v.want, line)
		}
	}
	if _, anomalies := testutil.ParseLogFieldsStrict(line); len(anomalies) != 0 {
		for _, a := range anomalies {
			t.Errorf("the M3 warning has a key=value anomaly: %s\n\t%s", a, line)
		}
	}

	// --- zero writes, and a database indistinguishable from before ---
	if writesAfter != writesBefore {
		t.Errorf("Migrate wrote to a Schema_Version %d database: before {%s}, after {%s}",
			idemNewerSchemaVersion, writesBefore, writesAfter)
	}
	after := idemCaptureImage(t, d)
	if after.Snapshot.UserVersion != idemNewerSchemaVersion {
		t.Errorf("user_version = %d after Migrate, want %d: M3 must leave the newer version in place",
			after.Snapshot.UserVersion, idemNewerSchemaVersion)
	}
	if !before.Snapshot.Equal(after.Snapshot) {
		t.Errorf("the seven tables changed across a skipped migration:\n%s", before.Snapshot.Diff(after.Snapshot))
	}
	if strings.Join(before.Objects, "\n") != strings.Join(after.Objects, "\n") {
		t.Errorf("sqlite_master changed across a skipped migration:\nbefore:\n\t%s\nafter:\n\t%s",
			strings.Join(before.Objects, "\n\t"), strings.Join(after.Objects, "\n\t"))
	}
	for _, table := range migrationTables {
		if before.Rows[table] != after.Rows[table] {
			t.Errorf("table %q has %d row(s) after Migrate, want the %d it had before",
				table, after.Rows[table], before.Rows[table])
		}
	}
}
