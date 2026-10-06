package main

// orphan_warn_test.go owns Property 10 of the multi-app-support design:
// Orphan_App_ID 的识别与保留.
//
// An Orphan_App_ID is an App_ID that owns rows in the database while the current
// configuration does not list it. Startup must warn about each one — and about
// nothing else — and must leave its data completely alone. The property therefore
// generates a database-side App_ID set and a configuration-side App_ID set,
// independently drawn from one candidate pool that contains Default_App_ID
// ("default"), plus 0..10 domain_user rows per database-side App_ID, and asserts
// for every sample:
//
//   - the set of App_IDs warned about is EXACTLY the difference
//     "owns rows" \ "configured", in ascending App_ID byte order, one line each;
//   - every such line carries that App_ID and its domain_user row count;
//   - an empty difference emits no line of this category at all;
//   - no configured App_ID is ever warned about;
//   - all seven tables of requirement 5.4 — structure, row count and row
//     contents, plus user_version — are byte-for-byte identical before and after
//     the scan, so nothing is deleted and no row changes owner.
//
// Requirement 5.15 is the special case where the configuration has no App whose
// id is "default": Default_App_ID then falls into the difference by construction.
// The pool draws make it a frequent sample, and p10Example pins it down as a
// fixed example alongside the empty-difference and empty-database cases.
//
// How the log is judged matters here. Lines are selected by PARSING their fields
// and comparing VALUES for equality (testutil.ParseLogFields), never with
// strings.Contains: a valid App_ID may be a single byte (requirement 2.1), so
// "a" occurs inside "ab", inside every generated domain and inside the prose of
// the warning itself. `reason=app_not_configured` is what identifies the
// category, `app=` the subject, `domain_rows=` the count.
//
// Every package-level identifier is prefixed p10 so this file can live beside
// the other cmd/bot test files in package main.
//
// Validates: Requirements 5.10, 5.15

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	_ "modernc.org/sqlite"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"
)

const (
	// p10MinSuccessfulTests is the design's floor for every property test. Each
	// sample writes a configuration file, opens a fresh SQLite database, migrates
	// it and seeds up to ~60 rows, so the count stays at the floor.
	p10MinSuccessfulTests = 100

	// p10MaxSetSize is the inclusive upper bound on how many pool entries each of
	// the two App_ID sets draws; the lower bound is 0 for both.
	p10MaxSetSize = 5

	// p10MaxDomainRows is the inclusive upper bound on the domain_user rows one
	// database-side App_ID owns; 0 is included on purpose, because an App_ID that
	// owns rows in another table but none in domain_user must still be warned
	// about, with domain_rows=0.
	p10MaxDomainRows = 10

	// p10ConfigOnlyAppID stands for a configured App that owns no rows at all. It
	// is deliberately NOT a pool entry, so it can never appear on the database
	// side and therefore never changes the expected difference. It is what makes
	// the "0 pool entries configured" draw expressible: a configuration must hold
	// at least one App (requirement 2.8), so an empty configured set is written
	// as this one filler App instead.
	p10ConfigOnlyAppID = "cfg-only"

	// p10OrphanReason is the value of the `reason` field that marks a line as
	// belonging to the Orphan_App_ID warning category.
	p10OrphanReason = "app_not_configured"
)

// p10Pool is the candidate pool both App_ID sets are drawn from, in ascending
// byte order. It holds Default_App_ID (requirement 5.15) and is deliberately
// adversarial for a substring-based judgement: "a" is a prefix of "ab", and
// "team-a" / "team_b" share a prefix and differ only in a byte that sorts before
// / after it ('-' is 0x2D, '_' is 0x5F). Treat it as read-only.
var p10Pool = []string{"a", "ab", "default", "team-a", "team_b", "z"}

// p10Sample is one generated scenario: which App_IDs own rows, which App_IDs the
// configuration lists, and how many domain_user rows each owner holds.
type p10Sample struct {
	// DBAppIDs are the App_IDs seeded into the database, ascending.
	DBAppIDs []string
	// ConfigAppIDs are the App_IDs written into config.json, ascending except for
	// the p10ConfigOnlyAppID filler, which is appended last.
	ConfigAppIDs []string
	// DomainRows maps each entry of DBAppIDs to its domain_user row count.
	DomainRows map[string]int
}

// String renders the sample for a falsification message.
func (s p10Sample) String() string {
	return fmt.Sprintf("{db=%v configured=%v domain_rows=%v}", s.DBAppIDs, s.ConfigAppIDs, s.DomainRows)
}

// Orphans returns the expected warning subjects: the App_IDs that own rows and
// are not configured, in ascending byte order — the set difference the property
// is about, computed here independently of the production code.
func (s p10Sample) Orphans() []string {
	configured := make(map[string]struct{}, len(s.ConfigAppIDs))
	for _, appID := range s.ConfigAppIDs {
		configured[appID] = struct{}{}
	}
	out := make([]string, 0, len(s.DBAppIDs))
	for _, appID := range s.DBAppIDs {
		if _, ok := configured[appID]; !ok {
			out = append(out, appID)
		}
	}
	sort.Strings(out)
	return out
}

// p10Gen generates a p10Sample. Both App_ID sets are drawn independently from
// p10Pool, so "default" lands on the database side only, on the configured side
// only, on both or on neither — the four cases requirement 5.15 and the design's
// generator description ask for. No shrinker is attached: shrinking would have to
// keep the DomainRows keys in step with DBAppIDs, and the samples are small
// enough to read as they are.
func p10Gen() gopter.Gen {
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(p10Draw(params.Rng), gopter.NoShrinker)
	}
}

// p10Draw builds one sample.
func p10Draw(rng *rand.Rand) p10Sample {
	s := p10Sample{
		DBAppIDs:     p10DrawSubset(rng),
		ConfigAppIDs: p10DrawSubset(rng),
		DomainRows:   make(map[string]int),
	}
	// A configuration with zero Apps cannot be loaded at all, so the empty
	// configured draw — and, one sample in three, a non-empty one too — gets an
	// App that owns nothing. Being outside p10Pool, it leaves the difference
	// unchanged while covering "configured but not present in the database".
	if len(s.ConfigAppIDs) == 0 || rng.Intn(3) == 0 {
		s.ConfigAppIDs = append(s.ConfigAppIDs, p10ConfigOnlyAppID)
	}
	for _, appID := range s.DBAppIDs {
		s.DomainRows[appID] = rng.Intn(p10MaxDomainRows + 1)
	}
	return s
}

// p10DrawSubset draws 0..p10MaxSetSize distinct pool entries and returns them in
// pool (= ascending byte) order.
func p10DrawSubset(rng *rand.Rand) []string {
	k := rng.Intn(p10MaxSetSize + 1)
	picked := rng.Perm(len(p10Pool))[:k]
	sort.Ints(picked)
	out := make([]string, 0, k)
	for _, i := range picked {
		out = append(out, p10Pool[i])
	}
	return out
}

// TestWarnOrphanAppIDsProperty is Property 10.
//
// Validates: Requirements 5.10, 5.15
//
// Feature: multi-app-support, Property 10: 对于任意「库中出现的 App_ID 集合」与「配置中的 App_ID 集合」，启动时输出告警的 App_ID 集合恰好等于两者的差集（库中有、配置中无），每条告警包含该 App_ID 与其在 domain_user 中的行数；差集为空时不输出该类日志；且启动前后这些 App_ID 名下七张表的行数与内容完全不变（不删除、不改归属）。
func TestWarnOrphanAppIDsProperty(t *testing.T) {
	// The standard logger is process-global, so this test must not run in
	// parallel with a sibling; CaptureLogs restores the previous writer itself.
	buffer := testutil.CaptureLogs(t)

	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p10MinSuccessfulTests
	properties := gopter.NewProperties(params)

	properties.Property("the warned App_IDs are exactly the App_IDs that own rows and are not configured, and their data is untouched",
		prop.ForAll(
			func(s p10Sample) string {
				return p10Check(t, buffer, s)
			},
			p10Gen(),
		))

	properties.TestingRun(t)
}

// TestWarnOrphanAppIDsExamples pins the three shapes that carry the most meaning
// as fixed examples, judged by the same assertions as the property: the
// requirement 5.15 case (a migrated database whose rows all belong to "default"
// while the configuration dropped that id), the silent case (every owner is
// configured), and an empty database.
//
// Validates: Requirements 5.10, 5.15
func TestWarnOrphanAppIDsExamples(t *testing.T) {
	buffer := testutil.CaptureLogs(t)

	cases := []struct {
		name   string
		sample p10Sample
	}{
		{
			// Requirement 5.15: after the migration every row belongs to
			// Default_App_ID; a configuration without an App whose id is
			// "default" turns it into an Orphan_App_ID whose data is kept.
			name: "default app_id is an orphan when the configuration drops it",
			sample: p10Sample{
				DBAppIDs:     []string{"default"},
				ConfigAppIDs: []string{"team-a"},
				DomainRows:   map[string]int{"default": 3},
			},
		},
		{
			// Requirement 5.10: an empty difference emits no line of this
			// category — including for an owner holding zero domain_user rows.
			name: "no warning when every owner is configured",
			sample: p10Sample{
				DBAppIDs:     []string{"a", "default"},
				ConfigAppIDs: []string{"a", "ab", "default"},
				DomainRows:   map[string]int{"a": 2, "default": 0},
			},
		},
		{
			name: "an empty database emits nothing",
			sample: p10Sample{
				ConfigAppIDs: []string{"a"},
				DomainRows:   map[string]int{},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if msg := p10Check(t, buffer, tc.sample); msg != "" {
				t.Error(msg)
			}
		})
	}
}

// p10Check runs one sample end to end and returns the falsification message, or
// "" when the property held for it. Failures of the harness itself (a
// configuration that will not load, a database that will not open) are reported
// with t.Fatalf: they are defects in the test setup, not counter-examples.
func p10Check(t *testing.T, buffer *testutil.LogBuffer, s p10Sample) string {
	t.Helper()
	ctx := context.Background()

	dir := t.TempDir()
	cfg := p10WriteConfig(t, dir, s.ConfigAppIDs)

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer func() { _ = database.Close() }()
	// db.New only opens the pool and sets WAL; the seven tables come from the
	// Migrator, exactly as startup step ③ does it.
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	p10Seed(t, ctx, database, s)

	// A second handle on the same file, because SnapshotAllTables works on a
	// *sql.DB and internal/db keeps its own pool private. It only reads, and WAL
	// lets it see everything the seeding committed.
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		t.Fatalf("open snapshot handle: %v", err)
	}
	defer func() { _ = raw.Close() }()

	before := testutil.SnapshotAllTables(t, raw)

	// Everything config.Load and the migration logged is irrelevant here; the
	// assertions below judge what this one call emits.
	buffer.Reset()
	if err := warnOrphanAppIDs(ctx, cfg, database); err != nil {
		return fmt.Sprintf("warnOrphanAppIDs returned an error for %v: %v", s, err)
	}
	lines := buffer.Lines()

	after := testutil.SnapshotAllTables(t, raw)
	if !before.Equal(after) {
		return fmt.Sprintf("warnOrphanAppIDs changed the database for %v; it must keep every row of every App_ID:\n%s",
			s, before.Diff(after))
	}
	return p10CheckWarnings(s, lines)
}

// p10CheckWarnings judges the captured lines against the expected difference.
func p10CheckWarnings(s p10Sample, lines []string) string {
	want := s.Orphans()
	warnings := p10CollectWarnings(lines)

	if len(warnings) != len(want) {
		return fmt.Sprintf("for %v: got %d orphan warning line(s) %v, want exactly %d (one per unconfigured owner %v)",
			s, len(warnings), p10Subjects(warnings), len(want), want)
	}
	for i, w := range warnings {
		// Ascending App_ID byte order and one line per orphan: comparing the
		// sequences position by position settles the set equality, the absence of
		// duplicates and the ordering in one go.
		if w.app != want[i] {
			return fmt.Sprintf("for %v: orphan warning #%d is about app=%q, want app=%q (expected subjects in ascending order: %v, got %v)",
				s, i, w.app, want[i], want, p10Subjects(warnings))
		}
		if w.appCount != 1 {
			return fmt.Sprintf("for %v: orphan warning about app=%q parses %d `app` fields, want exactly 1: %q",
				s, w.app, w.appCount, w.line)
		}
		if got, expected := w.domainRows, strconv.Itoa(s.DomainRows[w.app]); got != expected {
			return fmt.Sprintf("for %v: orphan warning about app=%q reports domain_rows=%q, want %q: %q",
				s, w.app, got, expected, w.line)
		}
		if w.level != testutil.LogLevelWarning {
			return fmt.Sprintf("for %v: orphan warning about app=%q is logged at %s level, want warning: %q",
				s, w.app, w.level, w.line)
		}
	}

	// Nothing this call emits may attribute itself to a CONFIGURED App: such a
	// line would mean a configured App was treated as an orphan, which no field
	// count above could catch on its own.
	configured := make(map[string]struct{}, len(s.ConfigAppIDs))
	for _, appID := range s.ConfigAppIDs {
		configured[appID] = struct{}{}
	}
	for _, line := range lines {
		appID, ok := testutil.ParseLogFields(line)["app"]
		if !ok {
			continue
		}
		if _, isConfigured := configured[appID]; isConfigured {
			return fmt.Sprintf("for %v: a line is attributed to the CONFIGURED app=%q; configured Apps are never orphans: %q",
				s, appID, line)
		}
	}
	return ""
}

// p10Warning is one parsed Orphan_App_ID warning line.
type p10Warning struct {
	app        string
	appCount   int
	domainRows string
	level      testutil.LogLevel
	line       string
}

// p10CollectWarnings returns the lines belonging to the Orphan_App_ID warning
// category, in the order they were logged. Membership is decided by the `reason`
// field being EQUAL to p10OrphanReason — never by a substring search, which
// single-byte App_IDs would make meaningless (requirement 15.26).
func p10CollectWarnings(lines []string) []p10Warning {
	var out []p10Warning
	for _, line := range lines {
		multi := testutil.ParseLogFieldsMulti(line)
		if len(multi[p10ReasonKey]) != 1 || multi[p10ReasonKey][0] != p10OrphanReason {
			continue
		}
		w := p10Warning{
			appCount: len(multi["app"]),
			level:    testutil.LogLineLevel(line),
			line:     line,
		}
		if w.appCount > 0 {
			w.app = multi["app"][0]
		}
		if rows := multi["domain_rows"]; len(rows) > 0 {
			w.domainRows = rows[0]
		}
		out = append(out, w)
	}
	return out
}

// p10ReasonKey is the field key that classifies a line's category.
const p10ReasonKey = "reason"

// p10Subjects lists the App_IDs the collected warnings are about, for failure
// messages.
func p10Subjects(warnings []p10Warning) []string {
	out := make([]string, 0, len(warnings))
	for _, w := range warnings {
		out = append(out, w.app)
	}
	return out
}

// p10Seed gives every database-side App_ID its rows.
//
// Each one gets a user_settings row plus its drawn number of domain_user rows.
// The user_settings row is what makes an App_ID with ZERO domain bindings still
// show up in AppIDsInUse (which unions the app_id column of all seven tables), so
// the domain_rows=0 warning is reachable; domains are numbered globally because
// domain is the primary key of domain_user and thus unique across all Apps.
func p10Seed(t *testing.T, ctx context.Context, database *db.DB, s p10Sample) {
	t.Helper()

	domains := 0
	for i, appID := range s.DBAppIDs {
		larkID := fmt.Sprintf("ou_%02d", i)
		if err := database.SetUserLang(ctx, appID, larkID, "en", db.LangSourceAuto); err != nil {
			t.Fatalf("seed user_settings of app_id %q: %v", appID, err)
		}
		for j := 0; j < s.DomainRows[appID]; j++ {
			domain := fmt.Sprintf("d%02d.example.com", domains)
			domains++
			if err := database.InsertDomain(ctx, domain, appID, larkID); err != nil {
				t.Fatalf("seed domain_user of app_id %q: %v", appID, err)
			}
		}
	}
}

// p10WriteConfig writes a minimal valid multi-App config.json into dir — one App
// per entry of appIDs, alternating platforms so cross-platform samples occur —
// and loads it. dir doubles as data_dir, so db.New writes mail.db next to the
// configuration and the whole sample disappears with the temp dir.
//
// Per-App values are derived from the App's INDEX rather than its id: a valid
// App_ID may contain '_', which a mail domain may not, and (platform,
// Lark_App_ID) pairs have to stay distinct (requirement 13.8).
func p10WriteConfig(t *testing.T, dir string, appIDs []string) *config.Config {
	t.Helper()

	apps := make([]string, 0, len(appIDs))
	for i, appID := range appIDs {
		platform := config.PlatformFeishu
		if i%2 == 1 {
			platform = config.PlatformLark
		}
		apps = append(apps, fmt.Sprintf(`{
	      "id": %s,
	      "platform": %q,
	      "mail_domain": "m%d.example.com",
	      "app_id": "lark-app-%d",
	      "app_secret": "secret-%d"
	    }`, strconv.Quote(appID), platform, i, i, i))
	}

	body := `{
	  "default_lang": "en",
	  "data_dir": ` + strconv.Quote(filepath.ToSlash(dir)) + `,
	  "mail_domain": "greet.example.com",
	  "apps": [` + strings.Join(apps, ",") + `]
	}`

	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load with apps %v: %v", appIDs, err)
	}
	return cfg
}
