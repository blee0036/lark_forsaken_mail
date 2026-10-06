// Task 4.8 (requirement 15.16): the cross-platform and greeting-host behavior of
// the load pipeline.
//
// Three things are checked here, all through the public Load so the whole
// pipeline (parse -> fallback -> normalize -> validate -> snapshots -> S8/S9)
// takes part:
//
//   - requirement 1.13: a single deployment may mix `feishu` and `lark` Apps, and
//     each App's endpoints come from its own `platform`. The assertions read
//     APIBaseURL/WSDomain off the per-App snapshots (App/Apps), which are the
//     only place those endpoints exist.
//   - requirements 1.4, 1.10, 14.3: the SMTP greeting host is Global_Config's
//     mail_domain when it is set (with GreetDomainSource ""), otherwise the
//     mail_domain of the smallest App_ID, which is named by GreetDomainSource and
//     explained in the startup log.
//   - requirement 1.8: identical or parent/child `default_mail_domain` values are
//     accepted, and one explanatory line lists every App_ID involved, ascending.
//
// Every package-level identifier in this file is prefixed `pf` so it cannot
// collide with the helpers the sibling test files of this package define.
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"

	"lark-forsaken-mail/internal/testutil"
)

// pfAppJSON is one entry of the on-disk `apps` array. Optional keys are omitted
// when empty so a case only writes what it is about.
type pfAppJSON struct {
	ID                string `json:"id"`
	Name              string `json:"name,omitempty"`
	Platform          string `json:"platform"`
	MailDomain        string `json:"mail_domain"`
	DefaultMailDomain string `json:"default_mail_domain,omitempty"`
	AppID             string `json:"app_id"`
	AppSecret         string `json:"app_secret"`
	VerificationToken string `json:"verification_token,omitempty"`
	EncryptKey        string `json:"encrypt_key,omitempty"`
	AdminOpenID       string `json:"admin_open_id,omitempty"`
}

// pfFileJSON is the whole configuration file: the Global_Config keys these cases
// care about plus the `apps` array. `mail_domain` is omitted when empty, which is
// exactly the "Global_Config has no mail_domain" state requirement 1.10 covers.
type pfFileJSON struct {
	DefaultLang string      `json:"default_lang"`
	DataDir     string      `json:"data_dir"`
	MailDomain  string      `json:"mail_domain,omitempty"`
	Apps        []pfAppJSON `json:"apps"`
}

// pfApp builds a fully populated App entry, so nothing is ever inherited from the
// deprecated top level and no fallback warning pollutes the captured log. The
// Lark credentials are derived from id, which also keeps every (platform,
// app_id) pair unique (requirement 13.8).
func pfApp(id, platform, mailDomain, defaultMailDomain string) pfAppJSON {
	return pfAppJSON{
		ID:                id,
		Platform:          platform,
		MailDomain:        mailDomain,
		DefaultMailDomain: defaultMailDomain,
		AppID:             "cli_" + id,
		AppSecret:         "secret-" + id,
		VerificationToken: "vtoken-" + id,
		EncryptKey:        "ekey-" + id,
	}
}

// pfLoad writes file to a fresh temp path and loads it. data_dir is filled with
// the test's temp directory when the case left it empty, so step S10 probes a
// throwaway directory instead of the package directory.
func pfLoad(t testing.TB, file pfFileJSON) (*Config, error) {
	t.Helper()

	dir := t.TempDir()
	if file.DataDir == "" {
		file.DataDir = dir
	}
	if file.DefaultLang == "" {
		file.DefaultLang = LangEN
	}

	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		t.Fatalf("marshal test config: %v", err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write test config %q: %v", path, err)
	}
	return Load(path)
}

// pfMustLoad is pfLoad for the cases that must start up.
func pfMustLoad(t testing.TB, file pfFileJSON) *Config {
	t.Helper()
	cfg, err := pfLoad(t, file)
	if err != nil {
		t.Fatalf("Load returned an unexpected error: %v", err)
	}
	return cfg
}

// pfMustApp fetches an App snapshot, failing when the id is not configured — a
// miss returns the zero App, which would otherwise make the endpoint assertions
// pass for the wrong reason (the zero Platform falls through to feishu).
func pfMustApp(t testing.TB, cfg *Config, id string) App {
	t.Helper()
	app, ok := cfg.App(id)
	if !ok {
		t.Fatalf("cfg.App(%q) = not found, want the configured App; configured ids: %v", id, cfg.AppIDs())
	}
	return app
}

// pfLinesContaining returns the captured lines carrying marker. marker is always
// a fragment of the message *prose*, never an App_ID: App attribution is judged
// by parsed-field equality below (requirement 15.26).
func pfLinesContaining(buffer *testutil.LogBuffer, marker string) []string {
	var out []string
	for _, line := range buffer.Lines() {
		if strings.Contains(line, marker) {
			out = append(out, line)
		}
	}
	return out
}

// pfLogAppID returns the App_ID a line is attributed to, parsed as a structured
// field rather than searched for as a substring. The line must carry exactly one
// `app` key and parse with zero ParseLogFieldsStrict anomalies, and the value is
// returned exactly as ParseLogFields reads it, nothing trimmed.
//
// The greeting line used to embed the log tag as `config: <tag>: message`, so an
// unnamed App's bare `app=<id>` arrived with the clause colon glued on. That
// colon was removed together with F-094's three (same root cause), so a glued
// byte is now a failure rather than something to strip.
func pfLogAppID(t testing.TB, line string) string {
	t.Helper()
	if n := len(testutil.ParseLogFieldsMulti(line)["app"]); n != 1 {
		t.Fatalf("log line carries %d app= fields, want exactly 1: %q", n, line)
	}
	if _, anomalies := testutil.ParseLogFieldsStrict(line); len(anomalies) != 0 {
		t.Errorf("log line has %d field anomalies %v, want 0: %q", len(anomalies), anomalies, line)
	}
	return testutil.ParseLogFields(line)["app"]
}

// pfOverlapAppIDs extracts the App_ID list from requirement 1.8's notice line,
// which is formatted `config: apps [id,id] have related default_mail_domain
// values [...]`. The ids are returned in the order they were logged so the caller
// can assert both the membership and the ascending order.
func pfOverlapAppIDs(t testing.TB, line string) []string {
	t.Helper()
	const marker = "apps ["
	start := strings.Index(line, marker)
	if start < 0 {
		t.Fatalf("overlap line does not contain %q: %q", marker, line)
	}
	rest := line[start+len(marker):]
	end := strings.IndexByte(rest, ']')
	if end < 0 {
		t.Fatalf("overlap line has an unterminated App_ID list: %q", line)
	}
	if rest[:end] == "" {
		return nil
	}
	return strings.Split(rest[:end], ",")
}

// TestPlatformMixedDeploymentEndpoints covers requirement 1.13: two Apps on
// different platforms coexist in one file, and each one's API/WebSocket endpoint
// is decided by its own `platform` value. The expected values are the SDK
// constants, so the assertion tracks the SDK instead of a hardcoded host.
func TestPlatformMixedDeploymentEndpoints(t *testing.T) {
	cfg := pfMustLoad(t, pfFileJSON{
		Apps: []pfAppJSON{
			pfApp("alpha", PlatformFeishu, "a.example.com", ""),
			pfApp("beta", PlatformLark, "b.example.net", ""),
		},
	})

	feishuApp := pfMustApp(t, cfg, "alpha")
	larkApp := pfMustApp(t, cfg, "beta")

	if got := feishuApp.Platform; got != PlatformFeishu {
		t.Errorf("App(alpha).Platform = %q, want %q", got, PlatformFeishu)
	}
	if got := larkApp.Platform; got != PlatformLark {
		t.Errorf("App(beta).Platform = %q, want %q", got, PlatformLark)
	}

	if got := feishuApp.APIBaseURL(); got != lark.FeishuBaseUrl {
		t.Errorf("App(alpha).APIBaseURL() = %q, want %q", got, lark.FeishuBaseUrl)
	}
	if got := feishuApp.WSDomain(); got != lark.FeishuBaseUrl {
		t.Errorf("App(alpha).WSDomain() = %q, want %q", got, lark.FeishuBaseUrl)
	}
	if got := larkApp.APIBaseURL(); got != lark.LarkBaseUrl {
		t.Errorf("App(beta).APIBaseURL() = %q, want %q", got, lark.LarkBaseUrl)
	}
	if got := larkApp.WSDomain(); got != lark.LarkBaseUrl {
		t.Errorf("App(beta).WSDomain() = %q, want %q", got, lark.LarkBaseUrl)
	}

	// The two endpoints must actually differ, otherwise the checks above would
	// hold even if platform were ignored entirely.
	if lark.FeishuBaseUrl == lark.LarkBaseUrl {
		t.Fatalf("the SDK reports identical endpoints for feishu and lark (%q): "+
			"this test cannot distinguish the platforms", lark.FeishuBaseUrl)
	}

	// Apps() must carry the same per-App endpoints, in App_ID order.
	want := map[string]string{"alpha": lark.FeishuBaseUrl, "beta": lark.LarkBaseUrl}
	ids := make([]string, 0, len(want))
	for _, app := range cfg.Apps() {
		ids = append(ids, app.ID)
		if got := app.APIBaseURL(); got != want[app.ID] {
			t.Errorf("Apps() entry %q APIBaseURL() = %q, want %q", app.ID, got, want[app.ID])
		}
	}
	if !reflect.DeepEqual(ids, []string{"alpha", "beta"}) {
		t.Errorf("Apps() ids = %v, want [alpha beta] in App_ID order", ids)
	}
}

// TestPlatformGreetDomainFromGlobal covers requirement 1.4: a non-empty
// Global_Config mail_domain is the greeting host, normalized, with no App named
// as its source and no explanatory line logged. The per-App mail_domains are
// untouched by it — the greeting host never takes part in domain allocation.
func TestPlatformGreetDomainFromGlobal(t *testing.T) {
	buffer := testutil.CaptureLogs(t)

	cfg := pfMustLoad(t, pfFileJSON{
		MailDomain: "  Greet.Example.COM  ",
		Apps: []pfAppJSON{
			pfApp("alpha", PlatformFeishu, "a.example.com", ""),
			pfApp("beta", PlatformLark, "b.example.net", ""),
		},
	})

	if got, want := cfg.GreetDomain, "greet.example.com"; got != want {
		t.Errorf("GreetDomain = %q, want %q (Global_Config mail_domain, normalized)", got, want)
	}
	if got := cfg.GreetDomainSource; got != "" {
		t.Errorf("GreetDomainSource = %q, want %q for a Global_Config-sourced greeting host", got, "")
	}

	if got, want := pfMustApp(t, cfg, "alpha").MailDomain, "a.example.com"; got != want {
		t.Errorf("App(alpha).MailDomain = %q, want %q: the greeting host must not overwrite it", got, want)
	}
	if got, want := pfMustApp(t, cfg, "beta").MailDomain, "b.example.net"; got != want {
		t.Errorf("App(beta).MailDomain = %q, want %q: the greeting host must not overwrite it", got, want)
	}

	if lines := pfLinesContaining(buffer, "SMTP greeting host name"); len(lines) != 0 {
		t.Errorf("got %d greeting-host explanation line(s) %q, want none: the value came from "+
			"Global_Config, so there is nothing to explain", len(lines), lines)
	}
}

// TestPlatformGreetDomainFromSmallestAppID covers requirements 1.10 and 14.3:
// with no Global_Config mail_domain the greeting host is the mail_domain of the
// smallest App_ID, GreetDomainSource names that App, and one log line states the
// origin. The apps are written in reverse App_ID order in the file so the result
// can only come from the App_ID ordering, not from the array order.
func TestPlatformGreetDomainFromSmallestAppID(t *testing.T) {
	buffer := testutil.CaptureLogs(t)

	cfg := pfMustLoad(t, pfFileJSON{
		Apps: []pfAppJSON{
			pfApp("zeta", PlatformLark, "z.example.net", ""),
			pfApp("beta", PlatformFeishu, "b.example.org", ""),
			pfApp("alpha", PlatformFeishu, "a.example.com", ""),
		},
	})

	if got, want := cfg.GreetDomain, "a.example.com"; got != want {
		t.Errorf("GreetDomain = %q, want %q (mail_domain of the smallest App_ID)", got, want)
	}
	if got, want := cfg.GreetDomainSource, "alpha"; got != want {
		t.Errorf("GreetDomainSource = %q, want %q", got, want)
	}

	lines := pfLinesContaining(buffer, "SMTP greeting host name")
	if len(lines) != 1 {
		t.Fatalf("got %d greeting-host explanation line(s) %q, want exactly 1", len(lines), lines)
	}
	line := lines[0]
	if got, want := pfLogAppID(t, line), "alpha"; got != want {
		t.Errorf("greeting-host line is attributed to app=%q, want %q: line %q", got, want, line)
	}
	if quoted := strconv.Quote("a.example.com"); !strings.Contains(line, quoted) {
		t.Errorf("greeting-host line does not state the chosen host %s: %q", quoted, line)
	}
}

// TestPlatformDefaultDomainOverlapNotice covers requirement 1.8: identical or
// parent/child default_mail_domain values are accepted and produce one
// explanatory line per related group, listing every App_ID involved in ascending
// order. Grouping is transitive, so sibling subdomains of one parent are reported
// together with the parent.
func TestPlatformDefaultDomainOverlapNotice(t *testing.T) {
	cases := []struct {
		name    string
		apps    []pfAppJSON
		wantIDs []string
	}{
		{
			name: "identical parents",
			apps: []pfAppJSON{
				pfApp("beta", PlatformLark, "b.example.net", "example.com"),
				pfApp("alpha", PlatformFeishu, "a.example.net", "example.com"),
			},
			wantIDs: []string{"alpha", "beta"},
		},
		{
			name: "parent and child are one transitive group",
			apps: []pfAppJSON{
				pfApp("gamma", PlatformFeishu, "g.example.net", "b.example.com"),
				pfApp("alpha", PlatformFeishu, "a.example.net", "example.com"),
				pfApp("beta", PlatformLark, "b.example.net", "a.example.com"),
			},
			wantIDs: []string{"alpha", "beta", "gamma"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buffer := testutil.CaptureLogs(t)

			// Startup continues: overlapping quick-start parents are legal,
			// because the global uniqueness constraint on allocated domains
			// already rules out an ownership conflict.
			cfg := pfMustLoad(t, pfFileJSON{Apps: tc.apps})
			if got, want := len(cfg.Apps()), len(tc.apps); got != want {
				t.Fatalf("len(Apps()) = %d, want %d", got, want)
			}

			lines := pfLinesContaining(buffer, "have related default_mail_domain values")
			if len(lines) != 1 {
				t.Fatalf("got %d overlap notice line(s) %q, want exactly 1", len(lines), lines)
			}

			got := pfOverlapAppIDs(t, lines[0])
			if !reflect.DeepEqual(got, tc.wantIDs) {
				t.Errorf("overlap notice lists apps %v, want %v: %q", got, tc.wantIDs, lines[0])
			}
			if !sort.StringsAreSorted(got) {
				t.Errorf("overlap notice lists apps %v out of ascending order: %q", got, lines[0])
			}
		})
	}
}

// TestPlatformUnrelatedDefaultDomainsAreSilent is the negative half of
// requirement 1.8: a plain suffix match is not a relation, so "notexample.com"
// and "example.com" must not be reported as a group.
func TestPlatformUnrelatedDefaultDomainsAreSilent(t *testing.T) {
	buffer := testutil.CaptureLogs(t)

	pfMustLoad(t, pfFileJSON{
		Apps: []pfAppJSON{
			pfApp("alpha", PlatformFeishu, "a.example.net", "example.com"),
			pfApp("beta", PlatformLark, "b.example.net", "notexample.com"),
		},
	})

	if lines := pfLinesContaining(buffer, "have related default_mail_domain values"); len(lines) != 0 {
		t.Errorf("got %d overlap notice line(s) %q, want none: the two parents share only a "+
			"suffix, not a label boundary", len(lines), lines)
	}
}
