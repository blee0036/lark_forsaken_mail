package db

// migrate_summary_log_test.go pins the Migrator's success line (M19,
// requirements 5.8 and 14.6) as ONE line whose every element is a parseable
// key=value pair, in a fixed order so successive runs are diffable:
//
//	db: migration committed schema_version_from=N schema_version_to=M
//	  rows_<table>=n ...(seven, migrationTables order)... duration_ms=K
//
// with dropped_default_domain=D right after rows_default_domain exactly when
// orphan default_domain rows were discarded (requirement 5.17). cmd/bot no
// longer repeats this line (expected behaviour 2.9), so this is the only place
// the success summary is produced and the one place its shape is judged.
//
// "Exactly one line" is about the SUMMARY. Requirement 5.17 separately requires
// the Migrator to warn when it discards orphan rows, so a migration that dropped
// some writes that warning as well; it is asserted here too, so the pair cannot
// silently turn into two summaries or into none.
//
// The test name starts with TestMigrate so the observation command of expected
// behaviour 2.9 (`-run '^TestLogMigrationReport|^TestMigrate'`) selects it.
//
// Every package-level identifier here is prefixed msum so the migration test
// files can live side by side in package db.

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/testutil"
)

// msumPrefix is the fixed head of the M19 line, with no colon after
// "committed". cmd/bot's startup-order marker ("migration committed") and the
// smoke scripts' positive-evidence regex both key on it.
const msumPrefix = "db: migration committed schema_version_from="

// TestMigrateCommittedSummaryIsOneKeyValueLine migrates two databases — an empty
// data directory (nothing to copy, nothing dropped) and a v1 database with one
// orphan default_domain row — and judges the captured log of each migration.
//
// Validates: Requirements 2.9, 3.19
func TestMigrateCommittedSummaryIsOneKeyValueLine(t *testing.T) {
	orphaned := testutil.V1Fixture{
		// block_receiver is missing from this old database (requirement 5.12):
		// it is created empty and still reported as rows_block_receiver=0.
		Absent: []string{"block_receiver"},
		DomainUser: []testutil.V1DomainUser{
			{Domain: "alpha.example.com", LarkID: "ou_alice"},
			{Domain: "bravo.example.com", LarkID: "ou_bob"},
			{Domain: "charlie.example.com", LarkID: "ou_carol"},
		},
		DefaultDomain: []testutil.V1DefaultDomain{
			{LarkID: "ou_alice", Domain: "alpha.example.com"},
			{LarkID: "ou_bob", Domain: "bravo.example.com"},
			{LarkID: "ou_dave", Domain: "gone.example.invalid", Orphan: true},
		},
		BlockSender: []testutil.V1Block{
			{LarkID: "ou_alice", Target: "spam@bad.example"},
		},
		UserSettings: []testutil.V1UserSetting{
			{LarkID: "ou_alice", Lang: "zh-Hans", LangSource: "manual"},
			{LarkID: "ou_bob", Lang: "en", LangSource: "manual"},
			{LarkID: "ou_carol", Lang: "", LangSource: ""},
			{LarkID: "ou_dave", Lang: "", LangSource: ""},
		},
	}

	cases := []struct {
		name    string
		fixture *testutil.V1Fixture // nil: a first start on an empty data directory
	}{
		{name: "empty database, nothing dropped"},
		{name: "v1 database with one orphan default_domain row", fixture: &orphaned},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := New(newTestConfig(t))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { _ = d.Close() })

			// Expected counts come from the fixture, not from the report, so the
			// line is checked against what the database really held.
			wantRows := make(map[string]int, len(migrationTables))
			wantDropped := 0
			if tc.fixture != nil {
				testutil.ApplyV1Fixture(t, d.db, *tc.fixture)
				wantDropped = tc.fixture.DroppedDefaultDomains()
				for _, table := range migrationTables {
					wantRows[table] = tc.fixture.RowCount(table)
				}
				wantRows["default_domain"] -= wantDropped
			}
			if tc.fixture != nil && wantDropped == 0 {
				t.Fatalf("fixture drift: the orphan case drops no default_domain row")
			}

			// Captured only around Migrate, so fixture setup cannot add lines.
			logs := testutil.CaptureLogs(t)
			report, err := NewMigrator(d).Migrate(context.Background())
			if err != nil {
				t.Fatalf("Migrate: %v", err)
			}
			if !report.Applied {
				t.Fatalf("fixture drift: Applied=false, so this is not the successful-commit path")
			}

			msumCheckLines(t, logs.Lines(), wantRows, wantDropped)
		})
	}
}

// msumCheckLines judges everything one successful migration logged: exactly
// one M19 summary line of the documented shape, plus requirement 5.17's orphan
// warning exactly when rows were dropped, and nothing else.
func msumCheckLines(t *testing.T, lines []string, wantRows map[string]int, wantDropped int) {
	t.Helper()

	var summaries, others []string
	for _, line := range lines {
		if strings.Contains(line, "migration committed") {
			summaries = append(summaries, line)
		} else {
			others = append(others, line)
		}
	}
	if len(summaries) != 1 {
		t.Fatalf("a successful migration logged %d summary line(s), want exactly 1 (requirements 5.8, 14.6):\n\t%s",
			len(summaries), strings.Join(lines, "\n\t"))
	}
	wantOthers := 0
	if wantDropped > 0 {
		wantOthers = 1 // requirement 5.17's discard warning
	}
	if len(others) != wantOthers {
		t.Errorf("a successful migration that dropped %d row(s) logged %d non-summary line(s), want %d:\n\t%s",
			wantDropped, len(others), wantOthers, strings.Join(lines, "\n\t"))
	}
	for _, line := range others {
		if testutil.LogLineLevel(line) != testutil.LogLevelWarning ||
			!strings.Contains(line, "discarded "+strconv.Itoa(wantDropped)+" orphan default_domain row") {
			t.Errorf("unexpected line beside the summary, want only requirement 5.17's discard warning:\n\t%s", line)
		}
	}

	summary := summaries[0]
	if !strings.HasPrefix(summary, msumPrefix) {
		t.Errorf("the summary line does not start with %q:\n\t%s", msumPrefix, summary)
	}

	fields, anomalies := testutil.ParseLogFieldsStrict(summary)
	for _, a := range anomalies {
		t.Errorf("the summary line has a key=value anomaly: %s\n\t%s", a, summary)
	}

	// The full key sequence: nothing missing, nothing extra, nothing reordered.
	wantKeys := []string{"schema_version_from", "schema_version_to"}
	wantValues := map[string]string{
		"schema_version_from": "0",
		"schema_version_to":   strconv.Itoa(SchemaVersionTarget),
	}
	for _, table := range migrationTables {
		key := "rows_" + table
		wantKeys = append(wantKeys, key)
		wantValues[key] = strconv.Itoa(wantRows[table])
		if table == "default_domain" && wantDropped > 0 {
			wantKeys = append(wantKeys, "dropped_default_domain")
			wantValues["dropped_default_domain"] = strconv.Itoa(wantDropped)
		}
	}
	wantKeys = append(wantKeys, "duration_ms")

	var gotKeys []string
	for _, token := range strings.Fields(summary) {
		if key, _, ok := strings.Cut(token, "="); ok {
			gotKeys = append(gotKeys, key)
		}
	}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Errorf("summary keys = %v\n\twant %v\n\tline: %s", gotKeys, wantKeys, summary)
	}

	for _, key := range wantKeys[:len(wantKeys)-1] {
		if got := fields[key]; got != wantValues[key] {
			t.Errorf("summary %s=%q, want %q\n\tline: %s", key, got, wantValues[key], summary)
		}
	}
	if _, err := strconv.ParseUint(fields["duration_ms"], 10, 64); err != nil {
		t.Errorf("summary duration_ms=%q is not a non-negative integer: %v\n\tline: %s",
			fields["duration_ms"], err, summary)
	}
}
