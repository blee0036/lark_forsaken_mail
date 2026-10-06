// multi-app-support-remediation Finding F-150 (task 10.5, batch B): the runtime
// half of remediation invariants RI1 / RI2 for the two startup log sites of
// main.go that task 10.5's per-site mutations found unjudged: a glued field in
// the Orphan_App_ID warning or in the interrupted-broadcast recovery line made
// no test fail, because the tests that read them parse single fields (the `app`
// count, domain_rows, the recipe's match) without the strict parse.
//
// Both lines take their identity from Config.LogTag(appID), which renders
// `app=<id> app_name="<name>"` for a configured App and a bare `app=<id>` for an
// id the configuration does not know. The deployment below holds both kinds next
// to each other — configured Apps with no name, a name with whitespace and a
// name that forges the orphan's `app=` key; an orphan whose App_ID a configured
// one prefixes — and every line of each call is judged on its own: no
// testutil.ParseLogFieldsStrict anomaly, exactly one `app` key equal to the
// App_ID it is about, `app_name` iff that App is configured with a name, and the
// line's own count field.
//
// The source-level half of the invariants is
// internal/config/logsite_source_test.go.
//
// Every package-level identifier in this file is prefixed `lsl`.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"
)

// lslConfigured are the configured Apps of the deployment, by App_ID → name.
var lslConfigured = map[string]string{
	"a": "ops app=ab x", // forges the orphan's `app=` key
	"b": "",
	"c": "团队 五",
}

// lslOrphans are the App_IDs that own rows but are not configured, with their
// domain_user row counts. "ab" is prefixed by the configured "a"; "zz" owns no
// domain row at all (a user_settings row keeps it in use).
var lslOrphans = map[string]int{"ab": 1, "zz": 0}

// TestStartupLogSiteLinesParseStrictlyWithOneAppKey judges every line of the
// Orphan_App_ID warning (main.go:336) and of the interrupted-broadcast recovery
// report (main.go:356) on its own (remediation invariants RI1 / RI2): no
// strict-parse anomaly, exactly one `app` key equal to the App_ID the line is
// about, `app_name` iff that App is configured with a name, and the line's count.
//
// Validates: Requirements 2.7, 2.8, 2.13
func TestStartupLogSiteLinesParseStrictlyWithOneAppKey(t *testing.T) {
	ctx := context.Background()
	logs := testutil.CaptureLogs(t)
	cfg, database := lslDeployment(t)

	t.Run("main.go:336 warnOrphanAppIDs", func(t *testing.T) {
		logs.Reset()
		if err := warnOrphanAppIDs(ctx, cfg, database); err != nil {
			t.Fatalf("warnOrphanAppIDs: %v", err)
		}
		lines := logs.Lines()
		if len(lines) != len(lslOrphans) {
			t.Fatalf("captured %d line(s), want one warning per orphan %v: %q", len(lines), lslOrphans, lines)
		}
		for i, id := range []string{"ab", "zz"} { // AppIDsInUse order: ascending bytes
			fields := lslCheckLine(t, cfg, lines[i], id)
			if got := fields["reason"]; len(got) != 1 || got[0] != "app_not_configured" {
				t.Errorf("orphan line %q parses out reason=%q, want exactly one app_not_configured", lines[i], got)
			}
			if got, want := fields["domain_rows"], strconv.Itoa(lslOrphans[id]); len(got) != 1 || got[0] != want {
				t.Errorf("orphan line %q parses out domain_rows=%q, want exactly one %s", lines[i], got, want)
			}
		}
	})

	t.Run("main.go:356 logBroadcastRecovery", func(t *testing.T) {
		recovery := []db.BroadcastRecovery{{AppID: "c", Count: 3}, {AppID: "ab", Count: 1}, {AppID: "a", Count: 2}}
		logs.Reset()
		logBroadcastRecovery(cfg, recovery)
		lines := logs.Lines()
		want := []db.BroadcastRecovery{{AppID: "a", Count: 2}, {AppID: "ab", Count: 1}, {AppID: "c", Count: 3}}
		if len(lines) != len(want) {
			t.Fatalf("captured %d line(s), want one per App with interrupted jobs: %q", len(lines), lines)
		}
		for i, r := range want {
			fields := lslCheckLine(t, cfg, lines[i], r.AppID)
			if got := fields["recovered_interrupted"]; len(got) != 1 || got[0] != strconv.Itoa(r.Count) {
				t.Errorf("recovery line %q parses out recovered_interrupted=%q, want exactly one %d",
					lines[i], got, r.Count)
			}
		}
	})
}

// lslCheckLine applies the shared part of the judgement to one line about appID
// and returns its fields with every occurrence, for the caller's count checks.
func lslCheckLine(t *testing.T, cfg *config.Config, line, appID string) map[string][]string {
	t.Helper()
	if _, anomalies := testutil.ParseLogFieldsStrict(line); len(anomalies) != 0 {
		t.Errorf("line %q has %d field anomalies %v, want 0 (remediation invariant RI2)", line, len(anomalies), anomalies)
	}
	fields := testutil.ParseLogFieldsMulti(line)
	if got := fields["app"]; len(got) != 1 || got[0] != appID {
		t.Errorf("line %q parses out app=%q, want exactly one equal to %q (remediation invariant RI1)", line, got, appID)
	}
	name := ""
	if app, ok := cfg.App(appID); ok {
		name = app.Name
	}
	switch got := fields["app_name"]; {
	case name == "" && len(got) != 0:
		t.Errorf("line %q carries app_name=%q, but %q is not configured with a name", line, got, appID)
	case name != "" && (len(got) != 1 || got[0] != name):
		t.Errorf("line %q parses out app_name=%q, want exactly one equal to %q", line, got, name)
	}
	return fields
}

// lslDeployment loads the configured Apps and opens a migrated database in
// which every orphan owns rows: its domain_user rows plus one user_settings row.
func lslDeployment(t *testing.T) (*config.Config, *db.DB) {
	t.Helper()
	ctx := context.Background()
	dir := filepath.ToSlash(t.TempDir())

	apps := ""
	for i, id := range []string{"a", "b", "c"} {
		if i > 0 {
			apps += ","
		}
		apps += fmt.Sprintf(`{"id":%q,"name":%q,"platform":%q,"mail_domain":"lsl-%d.mx.test","app_id":"cli_lsl_%d","app_secret":"lsl-secret-%d"}`,
			id, lslConfigured[id], config.PlatformFeishu, i, i, i)
	}
	body := fmt.Sprintf(`{"default_lang":%q,"data_dir":%q,"mail_domain":"greet.lsl.test","apps":[%s]}`, config.LangEN, dir, apps)
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	for id, name := range lslConfigured {
		if app, ok := cfg.App(id); !ok || app.Name != name {
			t.Fatalf("fixture: App %q loaded as (%+v, %v), want name %q", id, app, ok, name)
		}
	}

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for id, rows := range lslOrphans {
		if err := database.SetUserLang(ctx, id, "ou_"+id, config.LangEN, db.LangSourceAuto); err != nil {
			t.Fatalf("seed user_settings of %q: %v", id, err)
		}
		for j := 0; j < rows; j++ {
			if err := database.InsertDomain(ctx, fmt.Sprintf("d%d-%s.lsl.test", j, id), id, "ou_"+id); err != nil {
				t.Fatalf("seed domain_user of %q: %v", id, err)
			}
		}
	}
	return cfg, database
}
