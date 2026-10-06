// multi-app-support-remediation Finding F-150 (task 10.5, batch B): the runtime
// half of remediation invariants RI1 / RI2 for the delivery log sites of
// handle.go that task 10.5's per-site mutations found unjudged. A second `app`
// key or a glued field at any of them made no test fail, and three of them —
// the card-build failure, the language-preference read failure and the
// block-list read failure — were observed by no test at all (removing their
// `app` key failed nothing either).
//
// Each site is reached through HandleMail, the production entry, in a two-App
// deployment whose App_IDs are a single byte and the id it prefixes (`a`, `ab`)
// and whose App under test is unnamed, carries a name with whitespace, or a name
// forging the other App's `app=` key. Every captured line of the delivery is
// judged with the criterion Property 21 applies (p21CheckLines in
// internal/lark): no testutil.ParseLogFieldsStrict anomaly, exactly one `app`
// key equal to the App_ID, `app_name` iff the App has a name, and — these being
// delivery lines — exactly one `open_id` equal to the target user.
//
// The attachment-failure line (handle.go:343) is judged the same way by
// Property 24 and by TestDeliveryAttachmentFailureLineQuotesFilenameAndError
// (Finding F-151), so it is not repeated here; the source-level half of the
// invariants is internal/config/logsite_source_test.go.
//
// Every package-level identifier in this file is prefixed `lsl`.
package io

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"
)

const (
	// lslDomain is the one domain bound to the target user, lslOpenID, under the
	// App under test; lslFrom is the external sender of every delivered mail.
	lslDomain = "bound.lsl.test"
	lslOpenID = "ou_lsl"
	lslFrom   = "sender@ext.lsl.test"
)

// lslShape is the App under test: its App_ID and its name.
type lslShape struct {
	id   string
	name string
}

func (s lslShape) String() string { return fmt.Sprintf("app %q name %q", s.id, s.name) }

// lslOther is the other App of the deployment: the prefix pair's other half.
func (s lslShape) lslOther() string {
	if s.id == "a" {
		return "ab"
	}
	return "a"
}

// lslShapes: each App_ID of the prefix pair, unnamed, with whitespace in its
// name, and with a name that forges the other App's `app=` key.
func lslShapes() []lslShape {
	var out []lslShape
	for _, id := range []string{"a", "ab"} {
		other := lslShape{id: id}.lslOther()
		for _, name := range []string{"", "团队 五", "ops app=" + other + " x"} {
			out = append(out, lslShape{id: id, name: name})
		}
	}
	return out
}

// lslSite is one delivery log site: how its line is recognized, how many lines
// of its own one delivery writes, and how the deployment is broken to reach it.
type lslSite struct {
	name  string
	mark  func(line string) bool
	count int
	// prepare runs after the routing map is loaded and before the delivery: it
	// registers the runtimes the delivery may use and breaks what the site
	// reports on.
	prepare func(t *testing.T, o *IO, s lslShape)
}

// lslRegisterAll registers one independent Sender per App, no Uploader.
func lslRegisterAll(t *testing.T, o *IO) {
	t.Helper()
	for _, app := range o.cfg.Apps() {
		registerApp(t, o, app.ID, newMockSender(), nil)
	}
}

// lslSites are the four delivery sites of Finding F-150 this file judges, by
// current position.
var lslSites = []lslSite{
	{
		name:  "handle.go:281 resolveApp, a configured App without a registered Sender",
		mark:  func(line string) bool { return testutil.ParseLogFields(line)["reason"] == "no_sender_registered" },
		count: 1,
		prepare: func(t *testing.T, o *IO, s lslShape) {
			// Only the other App is registered: the App under test is configured,
			// owns the domain, and has no runtime (requirement 8.8).
			registerApp(t, o, s.lslOther(), newMockSender(), nil)
		},
	},
	{
		name:  "handle.go:326 deliverToUser, the card cannot be built",
		mark:  func(line string) bool { return strings.Contains(line, "format card failed") },
		count: 1,
		prepare: func(t *testing.T, o *IO, _ lslShape) {
			lslRegisterAll(t, o)
			o.cfg.Limits.MaxCardBytes = 1 // no card fits, so FormatMailCard fails and the text fallback runs
		},
	},
	{
		name:  "handle.go:368 userLang, the language preference cannot be read",
		mark:  func(line string) bool { return strings.Contains(line, "get user lang failed") },
		count: 1,
		prepare: func(t *testing.T, o *IO, _ lslShape) {
			lslRegisterAll(t, o)
			// The routing map is already in memory, so the mail still routes; every
			// read of the delivery fails (the block lists too, judged below).
			if err := o.db.Close(); err != nil {
				t.Fatalf("close the database: %v", err)
			}
		},
	},
	{
		name: "handle.go:428 blockList, a block list cannot be read",
		mark: func(line string) bool {
			_, ok := testutil.ParseLogFields(line)["block_list"]
			return ok
		},
		count: 3, // the sender and sender-domain lists, then the receiver list
		prepare: func(t *testing.T, o *IO, _ lslShape) {
			lslRegisterAll(t, o)
			if err := o.db.Close(); err != nil {
				t.Fatalf("close the database: %v", err)
			}
		},
	},
}

// TestDeliveryLogSiteLinesParseStrictlyWithOneAppKey reaches each of the four
// delivery sites through HandleMail for every App shape and judges every line the
// delivery logs (remediation invariants RI1 / RI2): no strict-parse anomaly,
// exactly one `app` key equal to the App_ID, `app_name` iff the App has a name,
// exactly one `open_id` equal to the target user. Each site must write its own
// line(s) — the count it is listed with — so the judgement is never vacuous.
//
// Validates: Requirements 2.7, 2.8, 2.13
func TestDeliveryLogSiteLinesParseStrictlyWithOneAppKey(t *testing.T) {
	logs := testutil.CaptureLogs(t)

	for _, site := range lslSites {
		t.Run(site.name, func(t *testing.T) {
			for _, s := range lslShapes() {
				o, app := lslDeployment(t, s)
				site.prepare(t, o, s)

				logs.Reset()
				o.HandleMail(mailWithEnvelope(lslFrom, "x@"+lslDomain))
				lines := logs.Lines()

				own := 0
				for _, line := range lines {
					if site.mark(line) {
						own++
					}
				}
				if own != site.count {
					t.Errorf("%s: %d captured line(s) are this site's, want %d; captured: %q", s, own, site.count, lines)
					continue
				}
				if msg := lslCheckLines(lines, app, lslOpenID); msg != "" {
					t.Errorf("%s: %s", s, msg)
				}
			}
		})
	}
}

// lslCheckLines is the line judgement: "" when every line holds, otherwise the
// first failure. Every comparison is an equality comparison on a parsed value.
func lslCheckLines(lines []string, app config.App, openID string) string {
	for _, line := range lines {
		if _, anomalies := testutil.ParseLogFieldsStrict(line); len(anomalies) != 0 {
			return fmt.Sprintf("line %q has %d field anomalies %v, want 0 (remediation invariant RI2)",
				line, len(anomalies), anomalies)
		}
		multi := testutil.ParseLogFieldsMulti(line)
		if got := multi["app"]; len(got) != 1 || got[0] != app.ID {
			return fmt.Sprintf("line %q parses out app=%q, want exactly one equal to %q (remediation invariant RI1)",
				line, got, app.ID)
		}
		names := multi["app_name"]
		switch {
		case app.Name == "" && len(names) != 0:
			return fmt.Sprintf("line %q carries app_name=%q although the App configures no name", line, names)
		case app.Name != "" && (len(names) != 1 || names[0] != app.Name):
			return fmt.Sprintf("line %q parses out app_name=%q, want exactly one equal to %q", line, names, app.Name)
		}
		if got := multi["open_id"]; len(got) != 1 || got[0] != openID {
			return fmt.Sprintf("line %q parses out open_id=%q, want exactly one equal to %q", line, got, openID)
		}
	}
	return ""
}

// lslDeployment loads the shape's two-App deployment on a fresh migrated
// database, binds lslDomain to (App under test, lslOpenID) and returns the IO
// with its routing map loaded and nothing registered, plus the App snapshot.
func lslDeployment(t *testing.T, s lslShape) (*IO, config.App) {
	t.Helper()
	ctx := context.Background()
	dir := filepath.ToSlash(t.TempDir())
	body := fmt.Sprintf(`{"default_lang":%q,"data_dir":%q,"mail_domain":%q,"apps":[`+
		`{"id":%q,"name":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,"app_id":%q,"app_secret":%q},`+
		`{"id":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,"app_id":%q,"app_secret":%q}]}`,
		config.LangEN, dir, "mx.lsl.test",
		s.id, s.name, config.PlatformFeishu, "lsl-1.mx.test", "lsl-1.alloc.test", "cli_lsl_1", "lsl-secret-1",
		s.lslOther(), config.PlatformLark, "lsl-2.mx.test", "lsl-2.alloc.test", "cli_lsl_2", "lsl-secret-2")
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("%s: write config: %v", s, err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("%s: config.Load: %v", s, err)
	}
	app, ok := cfg.App(s.id)
	if !ok {
		t.Fatalf("%s: the App is not configured", s)
	}
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("%s: db.New: %v", s, err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		t.Fatalf("%s: Migrate: %v", s, err)
	}
	if err := database.InsertDomain(ctx, lslDomain, s.id, lslOpenID); err != nil {
		t.Fatalf("%s: InsertDomain: %v", s, err)
	}
	o := newIOOn(t, cfg, database)
	if err := o.Init(ctx); err != nil {
		t.Fatalf("%s: Init: %v", s, err)
	}
	return o, app
}
