package main

// migration_report_test.go judges the two migration lines startup step ③ can
// write, on the REAL startup path (`db.NewMigrator(database).Migrate(appCtx)`
// followed by `logMigrationReport(report)`):
//
//   - a successful migration: the Migrator's own M19 line
//     `db: migration committed schema_version_from=… schema_version_to=…
//     rows_<table>=… duration_ms=…`, and nothing from logMigrationReport;
//   - a skipped migration: logMigrationReport's
//     `migration skipped schema_version_from=… schema_version_to=… duration_ms=…`,
//     under the same key names as M19 (expected behaviour 2.9).
//
// It also holds the two container smoke scripts to those lines: their
// positive-evidence regex (db_ready_re / $dbReadyRe) must recognise both, or a
// healthy container fails the smoke test (Finding F-082). The regex is read out
// of each script, so editing either side without the other turns this red.
//
// Every package-level identifier here carries the `mrep` prefix so it cannot
// collide with the other test files of this package.

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"
)

// mrepLines runs startup step ③ twice on one fresh database — the first start
// commits the migration, the second finds the target Schema_Version and skips —
// and returns the lines each start logged.
func mrepLines(t *testing.T) (committed, skipped []string) {
	t.Helper()
	ctx := context.Background()
	cfg := writeTestConfig(t, "")

	// Opened BEFORE the capture so pool/WAL setup lines cannot be mistaken for
	// migration output.
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	logs := testutil.CaptureLogs(t)
	for start := 1; start <= 2; start++ {
		logs.Reset()
		report, err := db.NewMigrator(database).Migrate(ctx)
		if err != nil {
			t.Fatalf("start %d: migrate: %v", start, err)
		}
		logMigrationReport(report)
		if want := start == 1; report.Applied != want {
			t.Fatalf("fixture drift: start %d reported Applied=%t, want %t", start, report.Applied, want)
		}
		if start == 1 {
			committed = logs.Lines()
		} else {
			skipped = logs.Lines()
		}
	}
	return committed, skipped
}

// mrepKeys returns the keys of line's key=value tokens in order of appearance.
func mrepKeys(line string) []string {
	var keys []string
	for _, token := range strings.Fields(line) {
		if key, _, ok := strings.Cut(token, "="); ok {
			keys = append(keys, key)
		}
	}
	return keys
}

// TestLogMigrationReportSkippedLineAlignsWithTheMigrator asserts the skipped
// start logs exactly one line, `migration skipped` followed by exactly
// schema_version_from / schema_version_to / duration_ms with no parse anomaly,
// and that on the committed start logMigrationReport adds nothing to M19.
//
// Named TestLogMigrationReport… so the observation command of expected
// behaviour 2.9 (`-run '^TestLogMigrationReport|^TestMigrate'`) selects it.
//
// Validates: Requirements 2.9
func TestLogMigrationReportSkippedLineAlignsWithTheMigrator(t *testing.T) {
	committed, skipped := mrepLines(t)

	if len(committed) != 1 || !strings.HasPrefix(committed[0], "db: migration committed ") {
		t.Errorf("the committed start logged %d line(s), want exactly the Migrator's M19 line:\n\t%s",
			len(committed), strings.Join(committed, "\n\t"))
	}

	if len(skipped) != 1 {
		t.Fatalf("the skipped start logged %d line(s), want exactly 1:\n\t%s",
			len(skipped), strings.Join(skipped, "\n\t"))
	}
	line := skipped[0]
	if !strings.HasPrefix(line, "migration skipped schema_version_from=") {
		t.Errorf("the skipped line does not start with %q:\n\t%s", "migration skipped schema_version_from=", line)
	}
	fields, anomalies := testutil.ParseLogFieldsStrict(line)
	for _, a := range anomalies {
		t.Errorf("the skipped line has a key=value anomaly: %s\n\t%s", a, line)
	}
	if got, want := mrepKeys(line), []string{"schema_version_from", "schema_version_to", "duration_ms"}; !slices.Equal(got, want) {
		t.Errorf("skipped line keys = %v, want %v\n\tline: %s", got, want, line)
	}
	target := strconv.Itoa(db.SchemaVersionTarget)
	for _, key := range []string{"schema_version_from", "schema_version_to"} {
		if fields[key] != target {
			t.Errorf("skipped line %s=%q, want %q (the database is already at the target)\n\tline: %s",
				key, fields[key], target, line)
		}
	}
	if _, err := strconv.ParseUint(fields["duration_ms"], 10, 64); err != nil {
		t.Errorf("skipped line duration_ms=%q is not a non-negative integer: %v\n\tline: %s",
			fields["duration_ms"], err, line)
	}
}

// mrepSmokeScripts are the two container smoke scripts and the pattern that
// pulls the single-quoted positive-evidence regex out of each.
var mrepSmokeScripts = []struct {
	path    string
	extract *regexp.Regexp
}{
	{path: "../../scripts/docker-smoke-test.sh", extract: regexp.MustCompile(`(?m)^\s*db_ready_re='([^']+)'\s*$`)},
	{path: "../../scripts/docker-smoke-test.ps1", extract: regexp.MustCompile(`(?m)^\s*\$dbReadyRe\s*=\s*'([^']+)'\s*$`)},
}

// TestMrepSmokeScriptsRecognizeBothMigrationLines compiles each script's
// positive-evidence regex and requires it to match the real committed line,
// the committed line with requirement 5.17's dropped_default_domain field, and
// the real skipped line — and NOT to match lines that are no evidence of a
// finished migration (a rollback, the discard warning, the pre-2.9 line shape).
//
// The pattern uses only groups, alternation, bracket classes and +/* — the
// common subset of POSIX ERE (grep -E), .NET (-cmatch) and Go's RE2, which
// agree on whether such a pattern matches somewhere in a line.
//
// Validates: Requirements 2.9, 3.38
func TestMrepSmokeScriptsRecognizeBothMigrationLines(t *testing.T) {
	committed, skipped := mrepLines(t)
	if len(committed) != 1 || len(skipped) != 1 {
		t.Fatalf("fixture drift: want one committed and one skipped line, got:\n\t%s\n\t---\n\t%s",
			strings.Join(committed, "\n\t"), strings.Join(skipped, "\n\t"))
	}
	withDropped := strings.Replace(committed[0], " rows_block_sender=", " dropped_default_domain=1 rows_block_sender=", 1)
	if withDropped == committed[0] || !strings.Contains(committed[0], " rows_default_domain=0 rows_block_sender=") {
		t.Fatalf("fixture drift: cannot place dropped_default_domain after rows_default_domain in:\n\t%s", committed[0])
	}

	mustMatch := map[string]string{
		"committed":              committed[0],
		"committed with dropped": withDropped,
		"skipped":                skipped[0],
	}
	mustNotMatch := map[string]string{
		"rollback":           "db: ERROR migration rolled back: reason=statement_failure stage=copy table=domain_user err=boom; Schema_Version kept at its pre-migration value",
		"discard warning":    "db: WARNING: migration discarded 1 orphan default_domain row(s) whose (domain, lark_id) has no matching owner in domain_user; 2 row(s) migrated",
		"pre-2.9 applied":    "migration applied: from=0 to=2 duration_ms=37 domain_user=12 default_domain=5(dropped=1)",
		"pre-2.9 skipped":    "migration skipped: from=2 to=2 duration_ms=0",
		"committed, no rows": "db: migration committed schema_version_from=0 schema_version_to=2 duration_ms=3",
	}

	for _, script := range mrepSmokeScripts {
		t.Run(script.path, func(t *testing.T) {
			content, err := os.ReadFile(script.path)
			if err != nil {
				t.Fatalf("read %s: %v", script.path, err)
			}
			found := script.extract.FindAllStringSubmatch(string(content), -1)
			if len(found) != 1 {
				t.Fatalf("%s: found %d positive-evidence regex definition(s), want exactly 1", script.path, len(found))
			}
			re, err := regexp.Compile(found[0][1])
			if err != nil {
				t.Fatalf("%s: the regex %q does not compile: %v", script.path, found[0][1], err)
			}
			for name, line := range mustMatch {
				if !re.MatchString(line) {
					t.Errorf("%s: the regex %q does not recognise the %s line, so a healthy container fails the smoke test:\n\t%s",
						script.path, re, name, line)
				}
			}
			for name, line := range mustNotMatch {
				if re.MatchString(line) {
					t.Errorf("%s: the regex %q accepts the %s line, which is no evidence of a finished migration:\n\t%s",
						script.path, re, name, line)
				}
			}
		})
	}
}
