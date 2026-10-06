package main

// migration_log_test.go observes the log of startup step ③ (migration) on the
// REAL startup path: `db.NewMigrator(database).Migrate(appCtx)` followed by
// `logMigrationReport(report)`, which is exactly the pair main.run() executes.
// Requirement 14.6 asks for ONE line whose every element is a parseable
// key=value, and the two call sites each write one line of their own, so the pair
// is what has to be observed — asserting inside either package alone would find
// one line and miss the duplicate.
//
// Every package-level identifier here carries the `mlog` prefix so it cannot
// collide with the other test files of this package.

import (
	"context"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"
)

// mlogSummaryKeys are the keys requirement 14.6 / expected behaviour 2.9 name for
// the success summary, apart from the seven per-table row counts.
var mlogSummaryKeys = []string{"schema_version_from", "schema_version_to", "duration_ms"}

// mlogTables are the seven tables of requirement 5.4, whose migrated row counts
// the summary reports as rows_<table>=n.
var mlogTables = []string{
	"domain_user", "default_domain", "user_settings",
	"block_sender", "block_domain", "block_receiver", "broadcast_job",
}

// TestMlogSuccessfulMigrationLogsExactlyOneLine is the bug condition of root
// cause B-R3: one successful migration is reported TWICE — once by the Migrator
// (M19) and once by main's logMigrationReport — and the db-layer line renders its
// elements as `schema_version 0 -> 2`, `rows [...]` and `default_domain=5(dropped=1)`,
// none of which survives the key=value parsing every log consumer uses.
//
// Validates: Requirements 1.9, 2.9
func TestMlogSuccessfulMigrationLogsExactlyOneLine(t *testing.T) {
	ctx := context.Background()
	cfg := writeTestConfig(t, "")

	// Opened BEFORE the capture so pool/WAL setup lines cannot be mistaken for
	// migration output.
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer func() { _ = database.Close() }()

	logs := testutil.CaptureLogs(t)

	// Startup step ③, verbatim.
	report, err := db.NewMigrator(database).Migrate(ctx)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	logMigrationReport(report)

	if !report.Applied {
		t.Fatalf("fixture drift: the migration reported Applied=false, so this run is not the"+
			" successful-commit path (from=%d to=%d)", report.FromVersion, report.ToVersion)
	}

	lines := logs.Lines()
	if len(lines) != 1 {
		t.Errorf("a successful migration logged %d line(s), want exactly 1 (requirement 14.6):\n\t%s",
			len(lines), strings.Join(lines, "\n\t"))
	}
	if len(lines) == 0 {
		return
	}

	// Whichever line survives must carry every element as a parseable key=value.
	summary := lines[0]
	fields := testutil.ParseLogFields(summary)
	for _, key := range mlogSummaryKeys {
		if _, ok := fields[key]; !ok {
			t.Errorf("the migration summary line has no %s= key (requirement 2.9):\n\t%s", key, summary)
		}
	}
	for _, table := range mlogTables {
		if _, ok := fields["rows_"+table]; !ok {
			t.Errorf("the migration summary line does not report table %q as rows_%s= (requirement 2.9):\n\t%s",
				table, table, summary)
		}
	}
}
