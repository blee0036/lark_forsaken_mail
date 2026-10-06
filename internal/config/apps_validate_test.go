// Negative coverage for pipeline step S6 (apps_validate.go), driven entirely
// through the public Load entry point so three things are tested at once for
// every case: that the failure is detected at all, that the message carries the
// locators the case's acceptance criterion names — the offending App (by App_ID,
// or by apps[] index while the id is unusable), the field at fault, and its
// value where the criterion asks for it (see avCase) — and that Load returns a
// nil *Config — a rejected
// configuration must never hand the caller a half-built snapshot to start from
// (requirements 2.12, 15.1).
//
// Every case then runs a second time with testutil.GenSecret samples written into
// the credential fields of the same input, and the error text must carry no
// 8-byte window of any of them (requirements 2.26, 14.4) — see
// avAssertNoCredentialInError.
//
// Every helper here is prefixed `av` so this file can sit next to the other
// tests of the same package without colliding with their fixtures.
package config

import (
	"bytes"
	"encoding/json"
	"lark-forsaken-mail/internal/testutil"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// avOmit, used as an override value, deletes the key from the generated App
// instead of setting it. "key absent" and "key present but empty" are the same
// state after step S4 (applyFallback trims and treats both as ""), so the
// negative cases below use whichever one reads more clearly.
const avOmit = ""

// avApp renders one apps[] element as JSON: a fully valid App, with the given
// overrides applied. Values are raw JSON, so a case can write a non-string id
// (`123`) as easily as a string one, and keys are emitted in sorted order so
// the generated text is stable.
func avApp(overrides map[string]string) string {
	fields := map[string]string{
		"id":          `"team-a"`,
		"platform":    `"feishu"`,
		"app_id":      `"cli_team_a"`,
		"app_secret":  `"secret-team-a"`,
		"mail_domain": `"a.example.com"`,
	}
	for k, v := range overrides {
		if v == avOmit {
			delete(fields, k)
			continue
		}
		fields[k] = v
	}

	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, strconv.Quote(k)+":"+fields[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// avApps wraps elements into a JSON array.
func avApps(elements ...string) string {
	return "[" + strings.Join(elements, ",") + "]"
}

// avWriteConfig writes a config file whose only top-level keys are the two
// genuinely App-independent ones plus `apps`. The deprecated Global_Config
// credential / platform / domain keys are deliberately absent: with them
// present, step S4 would fill in exactly the fields these cases remove, and a
// missing-field assertion would silently stop testing anything. data_dir points
// at a fresh temp directory so the one case that reaches step S10 cannot create
// anything in the package directory.
func avWriteConfig(t *testing.T, appsJSON string) string {
	t.Helper()
	return avWriteConfigWithGlobals(t, appsJSON, "")
}

// avWriteConfigWithGlobals is avWriteConfig with extra top-level members,
// already rendered as `,"key":value` pairs, placed between data_dir and apps.
// With globals == "" the file is byte-for-byte the one avWriteConfig has always
// written. The only caller passing anything else is the credential injection,
// and only for an `apps` value that holds no App object at all — step S3
// rejects such a value before step S4 ever reads the top level, so nothing the
// comment above guards against can happen (avAssertNoCredentialInError proves
// it per case by requiring the byte-identical error).
func avWriteConfigWithGlobals(t *testing.T, appsJSON, globals string) string {
	t.Helper()

	body := `{"default_lang":"zh","data_dir":` +
		strconv.Quote(filepath.ToSlash(t.TempDir())) +
		globals + `,"apps":` + appsJSON + `}`

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// avCase is one rejection: the `apps` value to load and the fragments the error
// message must contain.
//
// The want list is written from the case's acceptance criterion, not from what
// happens to tell the rejecting branch apart (F-005). It carries every locator
// the criterion names:
//
//   - which App: `apps[<i>]` while the id is unusable (requirement 2.1), the
//     App_ID once it is valid (2.3-2.6, 2.13), and for a collision every index
//     (2.2) or every App_ID (13.8) involved;
//   - which field: its name, and — wherever the criterion asks for "the value"
//     (2.1, 2.2, 2.4, 2.6, 2.13, 13.8) — the value as the message renders it,
//     via avFieldValue when name and value appear together.
//
// A fragment that only identifies the branch ("empty", "invalid") may follow,
// but never replaces a locator. The Global_Config-only warning of requirement
// 1.11 falls under the same rule on the logging side; its branch lives in
// Property 19 (apps_property_test.go, p19CheckIgnoredFieldAttribution).
type avCase struct {
	name string
	apps string
	want []string
}

// avFieldValue is the locator fragment `<field> "<value>"`: the field name
// followed by the value quoted the way every validation message renders an
// offending value — %q for the per-App fields, the raw JSON text for the id
// (which is strconv.Quote's output for every string used below). Pinning name
// and value as one fragment proves the value is reported as that field, not
// merely somewhere in the message.
func avFieldValue(field, value string) string {
	return field + " " + strconv.Quote(value)
}

// avAssertRejected is the shared assertion for every negative case: a non-nil
// error, a nil *Config, and a message carrying each wanted fragment. Those three
// clauses judge the case's own input, exactly as written in its table; the
// fourth — no credential window in the message — runs on the same input with
// credential samples injected, see avAssertNoCredentialInError.
func avAssertRejected(t *testing.T, c avCase) {
	t.Helper()

	cfg, err := Load(avWriteConfig(t, c.apps))
	if err == nil {
		t.Fatalf("Load(%s) = nil error, want rejection", c.apps)
	}
	if cfg != nil {
		t.Errorf("Load(%s) returned a non-nil *Config alongside error %v; a rejected "+
			"configuration must yield no usable snapshot", c.apps, err)
	}
	for _, want := range c.want {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Load(%s) error = %q, want it to contain %q", c.apps, err.Error(), want)
		}
	}

	avAssertNoCredentialInError(t, c, err)
}

// avAssertNoCredentialInError is requirement 2.26's window criterion on a
// validation error (requirement 14.4: no run of 8 or more characters of any
// credential in any output). It reloads the case with a testutil.GenSecret
// sample in every credential field avInjectCredentials may fill, then:
//
//   - anti-vacuity: at least one sample was injected, and every injected sample
//     is present verbatim in the bytes on disk — a scan for a credential the
//     file never held would pass for the wrong reason;
//   - non-interference: the injected input is still rejected, with no snapshot,
//     and with an error byte-identical to baseline (the un-injected load's
//     error), so the text scanned below is exactly the text the three clauses
//     of avAssertRejected judged, and the injection did not move the case onto
//     a different check;
//   - the window criterion itself: testutil.AssertNoSecretSubstring over the
//     error text, for every injected sample.
//
// The error is plain text, not a JSON surface (fmt's %q leaves the credential
// alphabet's '<', '>' and '&' as they are), so the raw-text assertion is the
// right one; a message echoing the file's raw JSON would still carry the
// samples verbatim, because avInjectCredentials writes them unescaped.
func avAssertNoCredentialInError(t *testing.T, c avCase, baseline error) {
	t.Helper()

	inj := avInjectCredentials(t, c.apps, drawCredentials(t))
	if len(inj.secrets) == 0 {
		t.Fatalf("no credential sample could be injected into %s: the window criterion "+
			"would scan the error for credentials the file never held", c.apps)
	}
	path := avWriteConfigWithGlobals(t, inj.apps, inj.globals)
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back %s: %v", path, err)
	}
	for i, s := range inj.secrets {
		if !bytes.Contains(written, []byte(s)) {
			t.Fatalf("injected credential sample #%d is not in the config file written for %s",
				i, c.apps)
		}
	}

	cfg, err := Load(path)
	if err == nil {
		t.Fatalf("Load(%s with credential samples injected) = nil error: the injection "+
			"turned a rejected case into an accepted one", c.apps)
	}
	if cfg != nil {
		t.Errorf("Load(%s with credential samples injected) returned a non-nil *Config "+
			"alongside error %v", c.apps, err)
	}
	if err.Error() != baseline.Error() {
		t.Errorf("Load(%s with credential samples injected) error = %q, want it byte-identical "+
			"to the un-injected error %q: the samples must not change which check rejects "+
			"the case", c.apps, err.Error(), baseline.Error())
	}
	testutil.AssertNoSecretSubstring(t, err.Error(), inj.secrets...)
}

// avCredentialKeys are the four credential fields of requirement 14.4, in the
// order drawCredentials' samples are assigned to them.
var avCredentialKeys = [4]string{"app_secret", "verification_token", "encrypt_key", "upload_token"}

// avInjectedUploadURL completes the upload pair when the injection adds an
// upload_token to an App that set neither half of it, so requirement 2.5's
// both-or-neither rule still holds and the App stays otherwise valid.
const avInjectedUploadURL = `"https://up.example.com/injected"`

// avInjection is a case's input with credential samples written into it.
type avInjection struct {
	apps    string   // the `apps` value, samples written into every App object
	globals string   // top-level members for avWriteConfigWithGlobals, or ""
	secrets []string // every distinct sample the file now holds
}

// avInjectCredentials writes samples[k] into credential field
// avCredentialKeys[k] of every App object in apps — each apps[] element that
// is a JSON object, or apps itself when it is one ("object instead of array").
// Multi-App inputs get the same four samples in every App: the scan is by
// field, and no rule compares credentials across Apps.
//
// When apps holds no App object at all (an empty array, a scalar, an array of
// non-objects) the four samples go to the top level instead, which is the only
// other place a configuration file carries these four keys. apps is then left
// byte-for-byte as written.
func avInjectCredentials(t *testing.T, apps string, samples [4]string) avInjection {
	t.Helper()

	used := map[string]bool{}
	var secrets []string
	record := func(injected []string) {
		for _, s := range injected {
			if !used[s] {
				used[s] = true
				secrets = append(secrets, s)
			}
		}
	}

	// An input with at least one App object never falls back to the top level,
	// even if avFillApp found nothing it could fill: top-level credentials would
	// feed step S4 and could fill the very field a case removed. It returns with
	// no samples instead, and avAssertNoCredentialInError fails on that.
	trimmed := strings.TrimSpace(apps)
	if strings.HasPrefix(trimmed, "{") {
		obj := avDecodeObject(t, trimmed)
		record(avFillApp(obj, samples))
		return avInjection{apps: avRenderObject(obj), secrets: secrets}
	}
	if strings.HasPrefix(trimmed, "[") {
		var elems []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &elems); err != nil {
			t.Fatalf("fixture %s is not a JSON array: %v", apps, err)
		}
		parts := make([]string, len(elems))
		sawApp := false
		for i, elem := range elems {
			parts[i] = string(elem)
			var obj map[string]json.RawMessage
			if json.Unmarshal(elem, &obj) != nil || obj == nil {
				continue // not an App object: the element is the case's own fault
			}
			sawApp = true
			record(avFillApp(obj, samples))
			parts[i] = avRenderObject(obj)
		}
		if sawApp {
			return avInjection{apps: avApps(parts...), secrets: secrets}
		}
	}

	var globals strings.Builder
	for k, key := range avCredentialKeys {
		globals.WriteString("," + strconv.Quote(key) + ":" + strconv.Quote(samples[k]))
	}
	return avInjection{apps: apps, globals: globals.String(), secrets: samples[:]}
}

// avFillApp writes the samples into one App object's credential fields and
// returns the ones it wrote. A field is left alone exactly when overwriting it
// would change what the case tests:
//
//   - app_secret is required (requirement 2.3), so an unset one is the fault
//     under test and stays unset;
//   - verification_token and encrypt_key are read by no validation rule and are
//     always filled;
//   - upload_token is paired with upload_url (requirement 2.5): a set token is
//     overwritten, an App with neither half gets both (the URL from
//     avInjectedUploadURL), and an App with only the URL — the half pair under
//     test — gets no token.
//
// A key holding a non-string JSON value is never touched: that input would be a
// type-error case, and replacing it would erase the fault.
func avFillApp(obj map[string]json.RawMessage, samples [4]string) []string {
	var injected []string
	put := func(k int) {
		// GenSecret draws printable ASCII without '"' or '\\', so the quoted
		// form is valid JSON that holds the sample's bytes verbatim.
		obj[avCredentialKeys[k]] = json.RawMessage(strconv.Quote(samples[k]))
		injected = append(injected, samples[k])
	}

	if avFieldState(obj, "app_secret") == avFieldSet {
		put(0)
	}
	for _, k := range []int{1, 2} {
		if avFieldState(obj, avCredentialKeys[k]) != avFieldNotString {
			put(k)
		}
	}
	url, token := avFieldState(obj, "upload_url"), avFieldState(obj, "upload_token")
	switch {
	case token == avFieldSet:
		put(3)
	case token == avFieldUnset && url == avFieldUnset:
		obj["upload_url"] = json.RawMessage(avInjectedUploadURL)
		put(3)
	}
	return injected
}

// avFieldKind classifies one key of an App object the way the load pipeline
// sees it after step S4's trim.
type avFieldKind int

const (
	avFieldUnset     avFieldKind = iota // absent, null, or blank after trimming
	avFieldSet                          // a non-blank JSON string
	avFieldNotString                    // present with a non-string JSON value
)

func avFieldState(obj map[string]json.RawMessage, key string) avFieldKind {
	raw, ok := obj[key]
	if !ok {
		return avFieldUnset
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return avFieldNotString
	}
	if strings.TrimSpace(s) == "" {
		return avFieldUnset
	}
	return avFieldSet
}

// avDecodeObject decodes a fixture known to be a JSON object. Values stay raw,
// so every key the injection does not touch is re-rendered exactly as written
// (a non-string id such as `123` stays `123`).
func avDecodeObject(t *testing.T, text string) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &obj); err != nil {
		t.Fatalf("fixture %s is not a JSON object: %v", text, err)
	}
	return obj
}

// avRenderObject is avApp's rendering — sorted keys, raw values — for an
// already decoded object.
func avRenderObject(obj map[string]json.RawMessage) string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, strconv.Quote(k)+":"+string(obj[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func avRunCases(t *testing.T, cases []avCase) {
	t.Helper()
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			avAssertRejected(t, c)
		})
	}
}

// TestAppsValidateRejectsBadID walks every way apps[].id can be unusable
// (requirement 2.1). Each message must carry the apps[] index, because an App
// with a broken id has no other identity, and the raw text of the value so the
// operator sees what they actually wrote.
func TestAppsValidateRejectsBadID(t *testing.T) {
	long := strings.Repeat("a", maxAppIDLen+1)

	avRunCases(t, []avCase{{
		name: "key missing",
		apps: avApps(avApp(map[string]string{"id": avOmit})),
		want: []string{"apps[0]", "id is required"},
	}, {
		name: "empty string",
		apps: avApps(avApp(map[string]string{"id": `""`})),
		want: []string{"apps[0]", "id", "empty", avFieldValue("id", "")},
	}, {
		// The raw text, not the trimmed one: the operator wrote three spaces.
		name: "whitespace only",
		apps: avApps(avApp(map[string]string{"id": `"   "`})),
		want: []string{"apps[0]", "id", "empty", avFieldValue("id", "   ")},
	}, {
		name: "not a JSON string",
		apps: avApps(avApp(map[string]string{"id": `123`})),
		want: []string{"apps[0]", "id must be a JSON string", "123"},
	}, {
		name: "uppercase letters",
		apps: avApps(avApp(map[string]string{"id": `"Team-A"`})),
		want: []string{"apps[0]", "Team-A", "uppercase"},
	}, {
		name: "contains dot",
		apps: avApps(avApp(map[string]string{"id": `"team.a"`})),
		want: []string{"apps[0]", "team.a", "outside a-z"},
	}, {
		// The limit's unit is pinned (bytes, matching ValidAppID's len check and
		// requirement 2.1), not just the number. The whole 65-byte value, quotes
		// included, must follow the field name: a truncated echo does not match.
		name: "over 64 bytes",
		apps: avApps(avApp(map[string]string{"id": strconv.Quote(long)})),
		want: []string{"apps[0]", "exceeds the maximum of 64 bytes", avFieldValue("id", long)},
	}})
}

// TestAppsValidateRejectsDuplicates covers the two collision rules. Both
// messages must name every App involved: fixing a duplicate means editing one
// of the copies, and hunting for the other one from a message that mentions
// only the first is busywork.
func TestAppsValidateRejectsDuplicates(t *testing.T) {
	avRunCases(t, []avCase{{
		// Requirement 2.2: the id owns an App's domains and block lists, so a
		// collision would silently merge two teams' data.
		name: "duplicate id",
		apps: avApps(
			avApp(map[string]string{}),
			avApp(map[string]string{"app_id": `"cli_team_b"`, "mail_domain": `"b.example.com"`}),
		),
		want: []string{"duplicate App id", `"team-a"`, "[0, 1]"},
	}, {
		// Requirement 2.2's "every index" with more than two copies: three of
		// them, not adjacent, with an unrelated App in between that must not be
		// listed. A message naming only the first pair, or the first and last
		// copy, misses the index fragment.
		name: "same id three times",
		apps: avApps(
			avApp(map[string]string{}),
			avApp(map[string]string{"id": `"team-b"`, "app_id": `"cli_team_b"`, "mail_domain": `"b.example.com"`}),
			avApp(map[string]string{"app_id": `"cli_team_c"`, "mail_domain": `"c.example.com"`}),
			avApp(map[string]string{"app_id": `"cli_team_d"`, "mail_domain": `"d.example.com"`}),
		),
		want: []string{"duplicate App id", `"team-a"`, "[0, 2, 3]"},
	}, {
		// Requirement 2.2 compares the ids after trimming, so a copy that differs
		// only in surrounding whitespace is the same id. Every other field
		// differs, so a check keyed on the untrimmed text would let the file load.
		name: "same id up to surrounding whitespace",
		apps: avApps(
			avApp(map[string]string{}),
			avApp(map[string]string{"id": `"team-b"`, "app_id": `"cli_team_b"`, "mail_domain": `"b.example.com"`}),
			avApp(map[string]string{"id": `" team-a\t"`, "app_id": `"cli_team_c"`, "mail_domain": `"c.example.com"`}),
		),
		want: []string{"duplicate App id", `"team-a"`, "[0, 2]"},
	}, {
		// Requirement 13.8: two connections for one Lark application make the
		// platform deliver every event twice.
		name: "duplicate platform and app_id pair",
		apps: avApps(
			avApp(map[string]string{}),
			avApp(map[string]string{"id": `"team-b"`, "mail_domain": `"b.example.com"`}),
		),
		want: []string{"team-a", "team-b", `"feishu"`, `"cli_team_a"`},
	}})
}

// TestAppsValidateRejectsBadPlatform covers requirements 2.13/2.14. The
// comparison is case-sensitive and there is no default, so an omitted platform
// and a differently cased spelling are both startup errors rather than a guess
// at which open platform the deployment meant.
func TestAppsValidateRejectsBadPlatform(t *testing.T) {
	cases := []avCase{}
	// value is what step S4 leaves in the field, i.e. what the message quotes.
	for _, v := range []struct{ name, raw, value string }{
		{"omitted", avOmit, ""},
		{"empty string", `""`, ""},
		{"Feishu", `"Feishu"`, "Feishu"},
		{"LARK", `"LARK"`, "LARK"},
		{"unknown value", `"wechat"`, "wechat"},
	} {
		cases = append(cases, avCase{
			name: v.name,
			apps: avApps(avApp(map[string]string{"platform": v.raw})),
			want: []string{"team-a", "platform", "invalid", avFieldValue("platform", v.value)},
		})
	}
	avRunCases(t, cases)
}

// TestAppsValidateRejectsMissingFields covers the required per-App fields
// (requirements 2.3, 2.4). Each message names the App_ID and the field(s) at
// fault; the credential message lists both names at once so a configuration
// missing two credentials needs one fix, not two loads.
func TestAppsValidateRejectsMissingFields(t *testing.T) {
	avRunCases(t, []avCase{{
		name: "app_id missing",
		apps: avApps(avApp(map[string]string{"app_id": avOmit})),
		want: []string{"team-a", "app_id"},
	}, {
		name: "app_secret missing",
		apps: avApps(avApp(map[string]string{"app_secret": avOmit})),
		want: []string{"team-a", "app_secret"},
	}, {
		name: "app_id and app_secret both missing",
		apps: avApps(avApp(map[string]string{"app_id": avOmit, "app_secret": avOmit})),
		want: []string{"team-a", "app_id", "app_secret"},
	}, {
		// mail_domain has no separate "missing" branch: normalize.Domain
		// rejects the empty string, so absent and malformed arrive together.
		name: "mail_domain missing",
		apps: avApps(avApp(map[string]string{"mail_domain": avOmit})),
		want: []string{"team-a", "mail_domain", avFieldValue("mail_domain", "")},
	}})
}

// TestAppsValidateRejectsHalfUpload covers requirement 2.5's both-or-neither
// rule. A URL without a token yields rejected uploads at runtime and a token
// without a URL is silently dead, so the half-configured pair fails at startup;
// the message names the empty field and the set one.
func TestAppsValidateRejectsHalfUpload(t *testing.T) {
	avRunCases(t, []avCase{{
		name: "upload_url only",
		apps: avApps(avApp(map[string]string{"upload_url": `"https://up.example.com/html"`})),
		want: []string{"team-a", "upload_token", "upload_url"},
	}, {
		name: "upload_token only",
		apps: avApps(avApp(map[string]string{"upload_token": `"tok-a"`})),
		want: []string{"team-a", "upload_url", "upload_token"},
	}})
}

// TestAppsValidateRejectsBadAdminOpenID covers requirement 2.6's shape check
// for a non-empty value: the "ou_" prefix, case-sensitively, plus something
// after it. Leaving the field out entirely is legal (requirement 2.7) and is
// covered by the accepting test below.
func TestAppsValidateRejectsBadAdminOpenID(t *testing.T) {
	cases := []avCase{}
	// A surrounding-whitespace variant is deliberately absent: step S4 trims the
	// field, so " ou_abc" is the valid "ou_abc" by the time validation sees it.
	for _, v := range []string{"u_abc123", "ou_", "OU_abc123", "abc_ou_123"} {
		raw := strconv.Quote(v)
		cases = append(cases, avCase{
			name: "admin_open_id=" + raw,
			apps: avApps(avApp(map[string]string{"admin_open_id": raw})),
			want: []string{"team-a", "admin_open_id", "invalid", avFieldValue("admin_open_id", v)},
		})
	}
	avRunCases(t, cases)
}

// TestAppsValidateRejectsBadAppsShape covers the structural rules on `apps`
// itself (requirements 2.8, 13.1). An empty array is not "no Apps configured,
// carry on": the process has nothing to connect with, so it must not start.
// A non-array value is a typo in the file, not a legacy configuration — only an
// absent key or an explicit null selects the legacy path (requirement 3.1), and
// those two are covered by the legacy fallback tests.
//
// Requirement 2.8 gives the empty array and every non-array value the same
// "at least one App" error, so the first four cases want the same fragment
// (F-001). The last case is an array holding one element, outside 2.8: its
// element-shape error keeps naming apps[0].
func TestAppsValidateRejectsBadAppsShape(t *testing.T) {
	avRunCases(t, []avCase{{
		name: "empty array",
		apps: `[]`,
		want: []string{"apps must contain at least one App"},
	}, {
		name: "object instead of array",
		apps: avApp(map[string]string{}),
		want: []string{"apps must contain at least one App"},
	}, {
		name: "string instead of array",
		apps: `"team-a"`,
		want: []string{"apps must contain at least one App"},
	}, {
		name: "number instead of array",
		apps: `7`,
		want: []string{"apps must contain at least one App"},
	}, {
		name: "element is not an object",
		apps: `["team-a"]`,
		want: []string{"apps[0] must be a JSON object"},
	}})
}

// TestAppsValidateAcceptsSameLarkAppIDAcrossPlatforms is the positive companion
// to the duplicate-pair rejection: requirement 13.8 keys on the
// (platform, Lark_App_ID) pair, not on the identifier alone. The same "cli_..."
// string under feishu and under lark is two applications on two different open
// platforms — a legitimate cross-platform deployment — so it must load, and the
// two Apps must keep their own platforms in the resulting snapshot.
func TestAppsValidateAcceptsSameLarkAppIDAcrossPlatforms(t *testing.T) {
	apps := avApps(
		avApp(map[string]string{"app_id": `"cli_shared"`}),
		avApp(map[string]string{
			"id":          `"team-b"`,
			"platform":    `"lark"`,
			"app_id":      `"cli_shared"`,
			"app_secret":  `"secret-team-b"`,
			"mail_domain": `"b.example.com"`,
		}),
	)

	cfg, err := Load(avWriteConfig(t, apps))
	if err != nil {
		t.Fatalf("Load(%s) = %v, want success: the same Lark app_id under feishu and lark is "+
			"a different (platform, app_id) pair", apps, err)
	}

	want := map[string]string{"team-a": PlatformFeishu, "team-b": PlatformLark}
	if got := len(cfg.Apps()); got != len(want) {
		t.Fatalf("len(cfg.Apps()) = %d, want %d", got, len(want))
	}
	for id, platform := range want {
		app, ok := cfg.App(id)
		if !ok {
			t.Fatalf("cfg.App(%q) not found", id)
		}
		if app.Platform != platform {
			t.Errorf("cfg.App(%q).Platform = %q, want %q", id, app.Platform, platform)
		}
		if app.LarkAppID != "cli_shared" {
			t.Errorf("cfg.App(%q).LarkAppID = %q, want %q", id, app.LarkAppID, "cli_shared")
		}
	}
}

// TestAppsValidateAcceptsEmptyAdminOpenID pins requirement 2.7 against the
// shape check above: an App with no broadcast administrator is a valid App
// whose broadcast feature is simply unavailable, so an absent admin_open_id
// must not be mistaken for a malformed one.
func TestAppsValidateAcceptsEmptyAdminOpenID(t *testing.T) {
	for name, raw := range map[string]string{"omitted": avOmit, "empty string": `""`} {
		t.Run(name, func(t *testing.T) {
			apps := avApps(avApp(map[string]string{"admin_open_id": raw}))
			cfg, err := Load(avWriteConfig(t, apps))
			if err != nil {
				t.Fatalf("Load(%s) = %v, want success", apps, err)
			}
			app, ok := cfg.App("team-a")
			if !ok {
				t.Fatal(`cfg.App("team-a") not found`)
			}
			if app.HasAdmin() {
				t.Errorf("HasAdmin() = true for admin_open_id %q, want false", app.AdminOpenID)
			}
		})
	}
}
