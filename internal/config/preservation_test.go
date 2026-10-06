package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"

	"lark-forsaken-mail/internal/testutil"
)

// ---------------------------------------------------------------------------
// Property 2: Preservation — the App snapshot's observable surface
// (multi-app-support-remediation)
// ---------------------------------------------------------------------------
//
// Every value below was OBSERVED on the UNFIXED workspace (Baseline b2051aab)
// and then written down, rather than derived from what the code ought to print.
// The remediation plan changes three things in this package — the platform
// switch (task 7.3), the LogTag delimiter (task 5.4) and the credential mask
// (task 4.4) — and requirements 3.13 / 3.15 / 3.16 / 3.17 / 3.24 say each of
// those changes must leave everything here untouched.
//
// What is deliberately NOT pinned, because a fix is allowed to change it:
//   - the mask text itself and the whole-string form of String() / MarshalJSON
//     (task 4.4 replaces <redacted>/<unset> with one mask);
//   - the whole-string form of LogTag() for a non-empty name (task 5.4 adds
//     delimiters around the app_name VALUE); the `app=` prefix and the parsed
//     app_name value ARE pinned, which is exactly what 3.15 / 3.16 demand;
//   - the endpoint an EMPTY platform resolves to (task 7.3's subject).
//
// Every identifier added here is prefixed `pres`.
//
// Requirements: 3.13, 3.15, 3.16, 3.17, 3.24, 3.33

// ---------------------------------------------------------------------------
// Endpoints per platform (requirement 3.13)
// ---------------------------------------------------------------------------

// presEndpoint is one observed platform -> endpoint row.
type presEndpoint struct {
	platform string
	sdkConst string
	url      string
}

// presEndpoints are the two platform values Load accepts, with the endpoint each
// resolves to. Both the SDK constant and the literal URL are recorded: the
// constant keeps the pin honest if the SDK renames a value, the literal catches
// the two constants being swapped.
var presEndpoints = []presEndpoint{
	{platform: PlatformFeishu, sdkConst: lark.FeishuBaseUrl, url: "https://open.feishu.cn"},
	{platform: PlatformLark, sdkConst: lark.LarkBaseUrl, url: "https://open.larksuite.com"},
}

// TestPresAppEndpointsForFeishuAndLarkAreUnchanged pins the endpoint table for
// the two platform values configuration validation accepts. Task 7.3 removes the
// `default` arm of APIBaseURL's switch, which is the arm that currently carries
// feishu; requirement 3.13 says the feishu and lark answers must come out
// byte-identical afterwards, and that WSDomain must keep tracking APIBaseURL.
func TestPresAppEndpointsForFeishuAndLarkAreUnchanged(t *testing.T) {
	for _, e := range presEndpoints {
		t.Run(e.platform, func(t *testing.T) {
			a := App{ID: "team-a", Platform: e.platform}
			if got := a.APIBaseURL(); got != e.url {
				t.Errorf("App{Platform:%q}.APIBaseURL() = %q, want %q", e.platform, got, e.url)
			}
			if got := a.APIBaseURL(); got != e.sdkConst {
				t.Errorf("App{Platform:%q}.APIBaseURL() = %q, want the SDK constant %q",
					e.platform, got, e.sdkConst)
			}
			// WSDomain is the same open-platform base URL; a per-platform split
			// between the HTTP and WebSocket endpoint would be a behaviour change.
			if got, want := a.WSDomain(), a.APIBaseURL(); got != want {
				t.Errorf("App{Platform:%q}.WSDomain() = %q, want APIBaseURL() = %q", e.platform, got, want)
			}
		})
	}
	// Cross-platform co-hosting only works while the two endpoints differ.
	if presEndpoints[0].url == presEndpoints[1].url {
		t.Fatalf("both platforms resolve to %q: the two endpoints would be indistinguishable",
			presEndpoints[0].url)
	}
}

// ---------------------------------------------------------------------------
// LogTag: the app= key (requirements 3.15, 3.16, 3.17)
// ---------------------------------------------------------------------------

// presLogTagCase is one observed LogTag row. `name` is always a value
// configuration validation accepts.
type presLogTagCase struct {
	caseName string
	id       string
	appName  string
	// wantWhole is the full observed LogTag() text, recorded only for the rows
	// where no planned fix may reshape it (i.e. the rows with an empty name —
	// requirement 3.17 forbids emitting an app_name key at all for those).
	wantWhole string
}

// presLogTagCases cover the App_ID shapes the log-attribution assertions have to
// survive: a one-byte id, a pair where one id is a prefix of the other, the
// synthesized `default` id, and a name that contains neither whitespace nor '='
// (the shape requirement 3.16 pins).
var presLogTagCases = []presLogTagCase{
	{caseName: "single byte id, no name", id: "a", wantWhole: "app=a"},
	{caseName: "prefix of the previous id, no name", id: "ab", wantWhole: "app=ab"},
	{caseName: "legacy default id, no name", id: DefaultAppID, wantWhole: "app=default"},
	{caseName: "hyphenated id, no name", id: "team-a", wantWhole: "app=team-a"},
	{caseName: "plain name", id: "team-a", appName: "Team-A"},
	{caseName: "plain lowercase name", id: "team-a", appName: "ops"},
	{caseName: "name with punctuation but no whitespace", id: "team-b", appName: "ops.team-b_2"},
}

// TestPresAppLogTagAppKeyIsUnchanged pins the `app=` key of every log line this
// package produces the identity for.
//
// Three facts are recorded:
//
//	(a) the tag STARTS with the exact bytes "app=<App_ID>" and the parsed `app`
//	    value equals the raw App_ID (requirement 3.15);
//	(b) an empty name omits the app_name key ENTIRELY, and the whole tag is then
//	    just "app=<App_ID>" (requirement 3.17);
//	(c) a name containing neither whitespace nor '=' parses back out of app_name
//	    unchanged (requirement 3.16) and cannot add a second `app` key.
//
// Task 5.4 adds delimiters around the app_name VALUE. (a), (b) and (c) are all
// stated so that the delimiter change keeps them true — which is precisely the
// boundary requirement 3.15 draws.
func TestPresAppLogTagAppKeyIsUnchanged(t *testing.T) {
	for _, c := range presLogTagCases {
		t.Run(c.caseName, func(t *testing.T) {
			a := App{ID: c.id, Name: c.appName}
			tag := a.LogTag()

			// (a) the app= prefix, byte for byte.
			wantPrefix := "app=" + c.id
			if !strings.HasPrefix(tag, wantPrefix) {
				t.Fatalf("LogTag() = %q, want it to start with %q", tag, wantPrefix)
			}
			if got := testutil.ParseLogFields(tag)["app"]; got != c.id {
				t.Errorf("LogTag() = %q: app parses out as %q, want the raw App_ID %q", tag, got, c.id)
			}
			// Exactly one app key: an App_ID (or a name) must never be able to
			// add a second one.
			if got := testutil.ParseLogFieldsMulti(tag)["app"]; len(got) != 1 || got[0] != c.id {
				t.Errorf("LogTag() = %q: app = %v, want exactly one value %q", tag, got, c.id)
			}

			if c.appName == "" {
				// (b) requirement 3.17: no key at all, not an empty placeholder.
				if strings.Contains(tag, "app_name") {
					t.Errorf("LogTag() = %q carries an app_name key although name is empty", tag)
				}
				if tag != c.wantWhole {
					t.Errorf("LogTag() = %q, want %q", tag, c.wantWhole)
				}
				return
			}

			// (c) requirement 3.16: the name survives the round trip.
			if got := testutil.ParseLogFields(tag)["app_name"]; got != c.appName {
				t.Errorf("LogTag() = %q: app_name parses out as %q, want the configured %q",
					tag, got, c.appName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The eight non-credential fields (requirement 3.24)
// ---------------------------------------------------------------------------

// presRenderApp is the App every render assertion below uses. Its upload_url
// carries an '&' on purpose: encoding/json escapes it to \u0026 and the %v path
// does not, so the two surfaces' CURRENT escaping of a non-credential field is
// observable. Task 4.4 must reach byte-equal MASK surfaces without switching
// MarshalJSON to an Encoder with SetEscapeHTML(false), because that would change
// this field's bytes.
func presRenderApp() App {
	return App{
		ID:                "team-a",
		Name:              "Team-A",
		Platform:          PlatformFeishu,
		MailDomain:        "mx.team-a.example.com",
		DefaultMailDomain: "team-a.example.com",
		LarkAppID:         "cli_team_a_0001",
		AppSecret:         NewCredential("pres-app-secret"),
		VerificationToken: NewCredential("pres-verification-token"),
		EncryptKey:        NewCredential("pres-encrypt-key"),
		AdminOpenID:       "ou_0f5e1b7c4a2d9e8f3b6c1a4d7e0f2b59",
		UploadURL:         "https://up.team-a.example.com/h?a=1&b=2",
		UploadToken:       NewCredential("pres-upload-token"),
	}
}

// presNonCredentialField is one of the eight fields requirement 3.24 freezes:
// its String() label, its JSON key, and the value presRenderApp holds for it.
type presNonCredentialField struct {
	label   string // the label String() prints, e.g. "ID"
	jsonKey string // the key MarshalJSON emits, e.g. "id"
	value   func(App) string
	// wantJSONRaw is the exact byte sequence the marshaled document must contain
	// for this field, INCLUDING any \uXXXX escaping.
	wantJSONRaw string
}

// presNonCredentialFields is the observed table. The order is the order
// String() and MarshalJSON emit the fields in, which is itself asserted below.
var presNonCredentialFields = []presNonCredentialField{
	{label: "ID", jsonKey: "id", value: func(a App) string { return a.ID },
		wantJSONRaw: `"id":"team-a"`},
	{label: "Name", jsonKey: "name", value: func(a App) string { return a.Name },
		wantJSONRaw: `"name":"Team-A"`},
	{label: "Platform", jsonKey: "platform", value: func(a App) string { return a.Platform },
		wantJSONRaw: `"platform":"feishu"`},
	{label: "MailDomain", jsonKey: "mail_domain", value: func(a App) string { return a.MailDomain },
		wantJSONRaw: `"mail_domain":"mx.team-a.example.com"`},
	{label: "DefaultMailDomain", jsonKey: "default_mail_domain", value: func(a App) string { return a.DefaultMailDomain },
		wantJSONRaw: `"default_mail_domain":"team-a.example.com"`},
	// The struct field is LarkAppID; the JSON key is the wire name app_id.
	{label: "LarkAppID", jsonKey: "app_id", value: func(a App) string { return a.LarkAppID },
		wantJSONRaw: `"app_id":"cli_team_a_0001"`},
	{label: "AdminOpenID", jsonKey: "admin_open_id", value: func(a App) string { return a.AdminOpenID },
		wantJSONRaw: `"admin_open_id":"ou_0f5e1b7c4a2d9e8f3b6c1a4d7e0f2b59"`},
	{label: "UploadURL", jsonKey: "upload_url", value: func(a App) string { return a.UploadURL },
		wantJSONRaw: `"upload_url":"https://up.team-a.example.com/h?a=1\u0026b=2"`},
}

// TestPresAppNonCredentialFieldsRenderUnchanged pins the observed bytes of the
// eight non-credential fields on BOTH render paths (requirement 3.24).
//
// The credential fields are deliberately absent: their text is what task 4.4
// changes. Everything asserted here has to survive that change untouched.
func TestPresAppNonCredentialFieldsRenderUnchanged(t *testing.T) {
	a := presRenderApp()
	out := a.String()
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("json.Marshal(App): %v", err)
	}
	rawJSON := string(raw)

	if len(presNonCredentialFields) != 8 {
		t.Fatalf("the table lists %d non-credential field(s), want the 8 requirement 3.24 names",
			len(presNonCredentialFields))
	}

	// String()'s envelope: the type name and the brace pair are part of what a
	// log reader greps for.
	if !strings.HasPrefix(out, "config.App{") || !strings.HasSuffix(out, "}") {
		t.Errorf("String() = %s, want it wrapped in config.App{...}", out)
	}

	strPrev, jsonPrev := -1, -1
	for _, f := range presNonCredentialFields {
		// --- String(): `Label:"value"`, the value quoted by %q ---------------
		wantSeg := f.label + ":" + strconv.Quote(f.value(a))
		idx := strings.Index(out, wantSeg)
		if idx < 0 {
			t.Errorf("String() = %s\n\tis missing the segment %s", out, wantSeg)
		} else if idx < strPrev {
			t.Errorf("String() emits %s before the preceding field; the field order changed:\n\t%s",
				f.label, out)
		}
		if idx >= 0 {
			strPrev = idx
		}

		// --- MarshalJSON: the key and the escaped value, byte for byte -------
		jdx := strings.Index(rawJSON, f.wantJSONRaw)
		if jdx < 0 {
			t.Errorf("json.Marshal(App) = %s\n\tis missing the raw bytes %s", rawJSON, f.wantJSONRaw)
		} else if jdx < jsonPrev {
			t.Errorf("json.Marshal(App) emits %q before the preceding field; the key order changed:\n\t%s",
				f.jsonKey, rawJSON)
		}
		if jdx >= 0 {
			jsonPrev = jdx
		}
	}

	// The decoded values must equal the field values as well, so a change that
	// keeps the raw bytes but re-homes a key is caught too.
	var decoded map[string]string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	for _, f := range presNonCredentialFields {
		if got, want := decoded[f.jsonKey], f.value(a); got != want {
			t.Errorf("json %s = %q, want %q", f.jsonKey, got, want)
		}
	}

	// HTML escaping of a non-credential field is part of the observed bytes: a
	// switch to an Encoder with SetEscapeHTML(false) would silently unescape it.
	if !strings.Contains(rawJSON, `\u0026`) {
		t.Errorf("json.Marshal(App) = %s\n\tno longer escapes '&' as \\u0026; the JSON escaping of the"+
			" non-credential fields changed", rawJSON)
	}

	// The value and the pointer form already agree today; recording it here
	// keeps a later mask change from splitting them.
	if v, p := fmt.Sprintf("%v", a), fmt.Sprintf("%v", &a); v != p {
		t.Errorf("%%v of App and of *App differ:\n\tvalue: %s\n\tptr:   %s", v, p)
	}
}

// ---------------------------------------------------------------------------
// The negative configuration inputs (requirement 3.33)
// ---------------------------------------------------------------------------

// presNegClass is one class of rejected configuration: the `apps` value to load
// and the fragments the message must keep carrying to identify the offender.
//
// Only the OFFENDER IDENTITY is pinned, never the explanatory wording: tasks 7.5
// and 7.6 rewrite two of these messages on purpose (the `apps`-shape merge and
// the length unit), and requirement 3.33 asks that the cases keep being
// REJECTED, not that the prose freeze.
type presNegClass struct {
	name     string
	apps     string
	identity []string
}

// presNegClasses enumerates the classes of negative input the package rejected on
// the unfixed workspace — requirement 3.33's "the original 11 classes" — one row
// per distinct rejection reason, with the acceptance criterion each comes from:
//
//	apps[].id absent / blank / wrong JSON type / illegal charset / over-long (2.1)
//	duplicate id                                                            (2.2)
//	duplicate (platform, Lark_App_ID) pair                                  (13.8)
//	platform not exactly feishu or lark                                     (2.13, 2.14)
//	a required credential field empty                                       (2.3, 2.4)
//	mail_domain unusable                                                    (2.3)
//	half-configured upload pair                                             (2.5)
//	admin_open_id shape                                                     (2.6)
//	the `apps` value's own shape: empty array / non-array / non-object item  (2.8, 13.1)
//
// The three `apps`-shape inputs are listed separately although task 7.5 merges
// two of their MESSAGES into one: the merge must not turn any of the three into an
// ACCEPTED configuration.
var presNegClasses = []presNegClass{
	{name: "id absent", apps: avApps(avApp(map[string]string{"id": avOmit})), identity: []string{"apps[0]", "id"}},
	{name: "id blank", apps: avApps(avApp(map[string]string{"id": `"   "`})), identity: []string{"apps[0]", "id"}},
	{name: "id wrong JSON type", apps: avApps(avApp(map[string]string{"id": `123`})), identity: []string{"apps[0]", "id"}},
	{name: "id illegal charset", apps: avApps(avApp(map[string]string{"id": `"Team-A"`})), identity: []string{"apps[0]", "Team-A"}},
	{name: "id over the length limit", apps: avApps(avApp(map[string]string{"id": strconv.Quote(strings.Repeat("a", maxAppIDLen+1))})), identity: []string{"apps[0]", "id"}},
	{name: "duplicate id", apps: avApps(
		avApp(map[string]string{}),
		avApp(map[string]string{"app_id": `"cli_team_b"`, "mail_domain": `"b.example.com"`}),
	), identity: []string{"team-a"}},
	{name: "duplicate platform and app_id", apps: avApps(
		avApp(map[string]string{}),
		avApp(map[string]string{"id": `"team-b"`, "mail_domain": `"b.example.com"`}),
	), identity: []string{"team-a", "team-b"}},
	{name: "platform invalid", apps: avApps(avApp(map[string]string{"platform": `"Feishu"`})), identity: []string{"team-a", "platform"}},
	{name: "required credential empty", apps: avApps(avApp(map[string]string{"app_secret": avOmit})), identity: []string{"team-a", "app_secret"}},
	{name: "mail_domain unusable", apps: avApps(avApp(map[string]string{"mail_domain": avOmit})), identity: []string{"team-a", "mail_domain"}},
	{name: "half configured upload", apps: avApps(avApp(map[string]string{"upload_url": `"https://up.example.com/html"`})), identity: []string{"team-a", "upload_token", "upload_url"}},
	{name: "admin_open_id shape", apps: avApps(avApp(map[string]string{"admin_open_id": `"u_abc123"`})), identity: []string{"team-a", "admin_open_id"}},
	{name: "apps empty array", apps: `[]`, identity: []string{"apps"}},
	{name: "apps not an array", apps: `"team-a"`, identity: []string{"apps"}},
	{name: "apps element not an object", apps: `["team-a"]`, identity: []string{"apps"}},
}

// TestPresConfigNegativeInputsStayRejected pins requirement 3.33: every class of
// negative configuration input that was rejected on the unfixed workspace is
// still rejected, and each rejection still carries the three properties the
// shared assertion of apps_validate_test.go checks —
//
//	① a non-nil error,
//	② a nil *Config (no half-built snapshot escapes),
//	③ a message that identifies the offending App or apps[] index.
//
// Tasks 7.5 / 7.6 / 8.3 all edit this area; ①②③ are what must not move.
func TestPresConfigNegativeInputsStayRejected(t *testing.T) {
	for _, c := range presNegClasses {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := Load(avWriteConfig(t, c.apps))
			// ① rejected at all.
			if err == nil {
				t.Fatalf("Load(%s) = nil error, want a rejection", c.apps)
			}
			// ② no usable snapshot alongside the error.
			if cfg != nil {
				t.Errorf("Load(%s) returned a non-nil *Config alongside error %v", c.apps, err)
			}
			// ③ the offender is still named.
			for _, want := range c.identity {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Load(%s) error = %q, want it to identify the offender via %q",
						c.apps, err.Error(), want)
				}
			}
		})
	}
}

// presNegativeTestFuncs are the negative-case test functions of
// apps_validate_test.go that own the classes above. They are listed by name
// because their case tables are function-local and cannot be reached from here:
// the census below is what makes "a whole class was deleted" fail loudly instead
// of just shrinking the suite by a few silent subtests.
var presNegativeTestFuncs = []string{
	"TestAppsValidateRejectsBadID",
	"TestAppsValidateRejectsDuplicates",
	"TestAppsValidateRejectsBadPlatform",
	"TestAppsValidateRejectsMissingFields",
	"TestAppsValidateRejectsHalfUpload",
	"TestAppsValidateRejectsBadAdminOpenID",
	"TestAppsValidateRejectsBadAppsShape",
}

// TestPresConfigNegativeCaseCensus pins that the seven negative-case test
// functions still exist. Task 8.3 rewrites their `want` lists and ADDS two
// inputs; requirement 3.33 permits that and forbids the reverse, so this asserts
// presence only, never a count that a legitimate addition would break.
//
// Tests run with the package directory as their working directory, which is how
// the source file is located (the same route sql_source_test.go takes).
func TestPresConfigNegativeCaseCensus(t *testing.T) {
	const file = "apps_validate_test.go"
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	src := string(raw)
	for _, fn := range presNegativeTestFuncs {
		if !strings.Contains(src, "func "+fn+"(t *testing.T)") {
			t.Errorf("%s no longer declares %s: a whole class of negative configuration input"+
				" lost its test (requirement 3.33)", file, fn)
		}
	}
	// The shared assertion the seven of them delegate to must still exist; its
	// three clauses are what TestPresConfigNegativeInputsStayRejected restates.
	if !strings.Contains(src, "func avAssertRejected(t *testing.T, c avCase)") {
		t.Errorf("%s no longer declares avAssertRejected: the three-clause rejection assertion"+
			" the negative cases share is gone (requirement 3.33)", file)
	}
}
