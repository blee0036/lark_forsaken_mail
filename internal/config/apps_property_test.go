package config

// apps_property_test.go owns Property 19 of the multi-app-support design:
// configuration loading is DETERMINISTIC, ORDERED and its fallback is exact.
//
// Everything is driven through the public Load(path), one generated JSON
// document per sample, because that is the only entry point the rest of the
// process uses: a property proven about Load holds for the running bot, while a
// property proven about parseApps/applyFallback in isolation would not.
//
// Property 19 is implemented by EXACTLY ONE gopter test, as the design demands:
// TestAppsLoadDeterminismOrderAndFallbackProperty registers three properties on
// a single gopter.Properties, one per shape of document the six components need:
//
//	(a) (b) (c) — several Apps per document
//	(b) (d) (f) — exactly one App, drawn raw and planned
//	(b) (e)     — no `apps` key at all
//
// A generated document may legitimately be INVALID, and those samples are not
// discarded: component (b) is exactly the statement that a rejected document is
// rejected identically every time, so the failing branch asserts error-text
// equality instead of skipping.
//
// Every draw is spent on BOTH sides of that split instead of on whichever side
// it happens to land (requirement 2.48; F-059, F-123): the one-App property
// loads the raw document AND a planned one that meets the fallback precondition
// by construction, and the other two properties load their repaired document
// AND a broken twin that must be rejected. The resulting COVERAGE counts are
// asserted rather than logged — see p19MinEffectiveSamples.
//
// Three boundaries the random draws reach only by chance — ten loads of one
// file, exactly 64 Apps, the prefix pair "a" / "ab" — are pinned by the
// deterministic TestAppsLoadDeterministicBoundaries at the end of the file
// (multi-app-support-remediation 2.45); it is not a fourth property.
//
// Everything declared here is p19-prefixed: the package's other test files own
// the unprefixed helper names.
//
// Validates: Requirements 1.1, 1.2, 1.6, 1.9, 1.10, 1.11, 1.12, 1.13, 2.1, 2.2,
// 2.3, 2.4, 2.5, 2.6, 2.9, 2.10, 2.11, 2.13, 3.1, 3.2, 3.3, 3.4, 3.5, 3.8, 3.9,
// 13.8

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/normalize"
	"lark-forsaken-mail/internal/testutil"
)

// p19MinSuccessfulTests is the number of samples each property must survive.
const p19MinSuccessfulTests = 100

// p19MinEffectiveSamples is the COVERAGE floor of requirement 2.48: how many
// draws each property must spend on its positive assertions, and each repaired
// shape on its rejection checks. It equals p19MinSuccessfulTests because every
// draw is BUILT to qualify — the fallback property's planned document meets the
// fallback precondition by construction (p19PlannedDoc, checked per draw by
// p19CheckPlan), and the multi-App and legacy properties derive a broken twin
// from every repaired document (p19BrokenMultiTwin, p19LegacyBreakages) — and a
// draw that does not qualify fails the property on the spot. The floor is
// therefore deterministic: falling short of it means a draw skipped its checks,
// never bad luck.
const p19MinEffectiveSamples = p19MinSuccessfulTests

// p19MaxApps is how many Apps one generated document carries at most. Three is
// enough for every ordering claim (a permutation of three elements can differ
// from the sorted order in both directions) while keeping the number of Load
// calls per sample small.
const p19MaxApps = 3

// Fixed values used to repair a drawn document. They only ever replace a value
// that would make the load fail for a reason Property 19 is not about (an
// invalid platform, an unnormalizable domain, a half-configured upload pair), so
// the interesting variation — which fields are empty, and in which of the three
// spellings of empty — survives untouched.
const (
	p19AppSecret   = "p19-app-secret-value"
	p19UploadURL   = "https://p19.example.com/mail"
	p19UploadToken = "p19-upload-token-value"
	p19AdminOpenID = "ou_p19admin"
	p19GlobalName  = "p19 global name"
	p19GlobalID    = "p19-global-id"
)

// p19ValidDomains are already-normalized domains, so normalizing one is the
// identity function.
var p19ValidDomains = []string{"mx.example.com", "example.com", "mail.example.net"}

// p19LarkAppIDs are pairwise distinct Lark_App_IDs, one per generated App, so a
// multi-App document does not trip requirement 13.8's duplicate
// (platform, Lark_App_ID) check for reasons unrelated to this property.
var p19LarkAppIDs = []string{
	"cli_9f3a1c7b2d5e0846",
	"cli_4b8e6d0a5c2f7139",
	"cli_71c2e5a08d394f6b",
}

// p19NumericGlobalKeys are the Global_Config keys whose value is a number. A
// negative draw is a legitimate startup error (requirement 10.6) but an
// App-independent one, so these keys are dropped rather than exercised here.
var p19NumericGlobalKeys = []string{
	"max_message_bytes",
	"max_attachment_bytes",
	"max_attachments",
	"max_card_bytes",
	"smtp_read_timeout_seconds",
	"smtp_write_timeout_seconds",
	"max_recipients",
	"max_connections",
	"max_connections_per_ip",
}

// p19SecretKeys are the keys whose value must never be printed, not even in a
// counter-example (requirement 14.4). A mismatch on one of them is reported by
// field name only.
var p19SecretKeys = map[string]bool{
	"app_secret":         true,
	"verification_token": true,
	"encrypt_key":        true,
	"upload_token":       true,
}

// p19Params returns the shared gopter parameters for this file.
func p19Params() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p19MinSuccessfulTests
	return params
}

// p19Fail builds the non-empty string a gopter check function returns when the
// property does not hold; "" means it held for this sample.
func p19Fail(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// ---------------------------------------------------------------------------
// Scenarios
// ---------------------------------------------------------------------------

// p19MultiScenario is one draw for the determinism / ordering property: a
// top-level object, up to p19MaxApps `apps[]` elements with their ids, a set of
// keys that must be ignored, and a seed that selects the permutation used to
// re-write the same Apps in a different order.
type p19MultiScenario struct {
	Global   map[string]any
	Apps     []map[string]any
	IDs      []string
	Count    int
	Injected map[string]any
	Seed     int
	// Break picks the breakage of the broken twin, and the App receiving it
	// (p19BrokenMultiTwin).
	Break int
}

// p19GenMultiScenario draws a p19MultiScenario.
func p19GenMultiScenario() gopter.Gen {
	return gopter.CombineGens(
		testutil.GenGlobalConfig(),
		gen.SliceOfN(p19MaxApps, testutil.GenAppConfig()),
		gen.SliceOfN(p19MaxApps, testutil.GenAppID()),
		gen.IntRange(1, p19MaxApps),
		testutil.GenInjectedKeys(),
		gen.IntRange(0, 1<<30),
		gen.IntRange(0, 1<<30),
	).Map(func(vals []interface{}) p19MultiScenario {
		return p19MultiScenario{
			Global:   vals[0].(map[string]any),
			Apps:     vals[1].([]map[string]any),
			IDs:      vals[2].([]string),
			Count:    vals[3].(int),
			Injected: vals[4].(map[string]any),
			Seed:     vals[5].(int),
			Break:    vals[6].(int),
		}
	})
}

// p19SingleScenario is one draw for the fallback property: a top-level object
// and exactly one `apps[]` element, both exactly as drawn, plus the plan that
// rewrites the same two into a document meeting the fallback precondition
// (p19PlannedDoc).
type p19SingleScenario struct {
	Global map[string]any
	App    map[string]any
	Plan   p19FallbackPlan
}

// p19GenSingleScenario draws a p19SingleScenario.
func p19GenSingleScenario() gopter.Gen {
	return gopter.CombineGens(
		testutil.GenGlobalConfig(),
		testutil.GenAppConfig(),
		p19GenFallbackPlan(),
	).Map(func(vals []interface{}) p19SingleScenario {
		return p19SingleScenario{
			Global: vals[0].(map[string]any),
			App:    vals[1].(map[string]any),
			Plan:   vals[2].(p19FallbackPlan),
		}
	})
}

// p19FallbackPlan is the part of a fallback draw that lifts the fallback
// precondition into the generator (requirement 2.48, F-059): WHICH fields fall
// back is chosen first, and the two sides of the document are then filled to
// match, instead of hoping that a raw draw happens to load with a field that
// falls back (a raw draw does so roughly one time in three).
type p19FallbackPlan struct {
	// ID is the planned App's App_ID, drawn valid (requirement 2.1).
	ID string
	// Inherit is a NON-EMPTY bit set over testutil.FallbackKeys: bit i set
	// means FallbackKeys[i] falls back. Drawn uniformly from 1..2^10-1, so each
	// field falls back in about half of the draws, and always at least one does.
	Inherit int
	// Empty picks, among the optional fields that do not fall back, the ones
	// left empty on BOTH sides (requirement 3.8); see p19PlanStates.
	Empty int
	// Spelling picks, per field (first half: App side, second half: Global
	// side), which of the three spellings of empty an emptied side uses
	// (p19PutEmpty).
	Spelling []int
}

// p19GenFallbackPlan draws a p19FallbackPlan.
func p19GenFallbackPlan() gopter.Gen {
	n := len(testutil.FallbackKeys)
	return gopter.CombineGens(
		testutil.GenAppID(),
		gen.IntRange(1, (1<<n)-1),
		gen.IntRange(0, (1<<n)-1),
		gen.SliceOfN(2*n, gen.IntRange(0, 255)),
	).Map(func(vals []interface{}) p19FallbackPlan {
		return p19FallbackPlan{
			ID:       vals[0].(string),
			Inherit:  vals[1].(int),
			Empty:    vals[2].(int),
			Spelling: vals[3].([]int),
		}
	})
}

// p19LegacyScenario is one draw for the legacy-synthesis property: a top-level
// object plus the choice between the two shapes requirement 3.1 treats alike —
// `apps` absent and `apps` explicitly null.
type p19LegacyScenario struct {
	Global   map[string]any
	NullApps bool
	// Break picks the breakage of the broken twin (p19LegacyBreakages).
	Break int
}

// p19GenLegacyScenario draws a p19LegacyScenario.
func p19GenLegacyScenario() gopter.Gen {
	return gopter.CombineGens(
		testutil.GenGlobalConfig(),
		gen.Bool(),
		gen.IntRange(0, 1<<30),
	).Map(func(vals []interface{}) p19LegacyScenario {
		return p19LegacyScenario{
			Global:   vals[0].(map[string]any),
			NullApps: vals[1].(bool),
			Break:    vals[2].(int),
		}
	})
}

// ---------------------------------------------------------------------------
// Document construction
// ---------------------------------------------------------------------------

// p19Doc assembles one configuration document: a deep copy of the top-level
// object with `apps` set to the given elements.
func p19Doc(global map[string]any, apps []map[string]any) map[string]any {
	doc := testutil.CloneConfigMap(global)
	elems := make([]any, 0, len(apps))
	for _, app := range apps {
		elems = append(elems, app)
	}
	doc["apps"] = elems
	return doc
}

// p19WriteDoc marshals doc into a fresh file inside dir and returns its path.
func p19WriteDoc(dir string, doc map[string]any) (string, error) {
	data, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "p19-*.json")
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return "", err
	}
	return f.Name(), f.Close()
}

// p19Effective returns the value of key as the loader sees it before any
// fallback: the trimmed string, or "" for the three spellings of empty (key
// absent, JSON null, blank after trimming) and for a non-string value.
func p19Effective(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

// p19Fallback is the field-by-field fallback rule of requirements 3.2, 3.3 and
// 3.8 expressed independently of the implementation: the App's own value when it
// is non-empty, the Global_Config value when it is not, and "" when both sides
// are empty.
func p19Fallback(app, global map[string]any, key string) string {
	if v := p19Effective(app, key); v != "" {
		return v
	}
	return p19Effective(global, key)
}

// p19EnsureValue gives key a usable value when it is empty in any of the three
// spellings, leaving a non-empty draw alone.
func p19EnsureValue(m map[string]any, key, value string) {
	if p19Effective(m, key) == "" {
		m[key] = value
	}
}

// p19SanitizeGlobalOnly repairs the Global_Config-only keys whose failures are
// App-independent (requirement 1.3): the locale enum, the SMTP port range and
// the negative numeric limits. It also points data_dir at the test's directory,
// because Load creates and write-probes it.
func p19SanitizeGlobalOnly(m map[string]any, dataDir string) {
	m["data_dir"] = dataDir

	if lang := p19Effective(m, "default_lang"); lang != LangEN && lang != LangZH {
		m["default_lang"] = LangEN
	}

	for _, key := range p19NumericGlobalKeys {
		if n, ok := p19AsInt(m[key]); ok && n < 0 {
			delete(m, key)
		}
	}

	if mailin, ok := m["mailin"].(map[string]any); ok {
		if port, ok := p19AsInt(mailin["port"]); ok && port != 0 && (port < 1 || port > 65535) {
			delete(mailin, "port")
		}
	}
}

// p19AsInt reads a JSON-shaped number as an int.
func p19AsInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

// p19SanitizePlatform replaces a non-empty but invalid platform, leaving the
// empty forms in place so the requirement 3.2 fallback still applies.
func p19SanitizePlatform(m map[string]any) {
	switch v := p19Effective(m, "platform"); v {
	case "", PlatformFeishu, PlatformLark:
	default:
		m["platform"] = PlatformFeishu
	}
}

// p19SanitizeDomains replaces a non-empty domain the normalizer rejects, so a
// load fails only for reasons this property is about.
func p19SanitizeDomains(m map[string]any) {
	for _, key := range []string{"mail_domain", "default_mail_domain"} {
		v := p19Effective(m, key)
		if v == "" {
			continue
		}
		if _, err := normalize.Domain(v); err != nil {
			m[key] = p19ValidDomains[0]
		}
	}
}

// p19SanitizeAdmin replaces a non-empty but malformed admin_open_id. The empty
// value is legal (requirement 2.7) and is left alone.
func p19SanitizeAdmin(m map[string]any) {
	v := p19Effective(m, "admin_open_id")
	if v == "" {
		return
	}
	if !strings.HasPrefix(v, adminOpenIDPrefix) || len(v) <= len(adminOpenIDPrefix) {
		m["admin_open_id"] = p19AdminOpenID
	}
}

// p19BalanceUpload turns a half-configured upload pair into no upload at all
// (requirement 2.5 rejects exactly one of the two being set).
func p19BalanceUpload(m map[string]any) {
	if (p19Effective(m, "upload_url") == "") == (p19Effective(m, "upload_token") == "") {
		return
	}
	delete(m, "upload_url")
	delete(m, "upload_token")
}

// p19DistinctIDs turns the drawn ids into n pairwise distinct ones, so a
// multi-App document is not rejected by requirement 2.2 before the ordering
// claims can be observed. Truncating to 48 bytes leaves room for the
// disambiguating suffix without crossing requirement 2.1's 64-byte limit, and
// neither operation can introduce a character outside a-z, 0-9, '-' and '_'.
func p19DistinctIDs(ids []string, n int) []string {
	out := make([]string, 0, n)
	seen := make(map[string]bool, n)

	for i := 0; i < n; i++ {
		base := ids[i]
		if len(base) > 48 {
			base = base[:48]
		}
		candidate := base
		for suffix := 1; seen[candidate]; suffix++ {
			candidate = fmt.Sprintf("%s-%d", base, suffix)
		}
		seen[candidate] = true
		out = append(out, candidate)
	}
	return out
}

// p19LoadableDoc turns a drawn multi-App scenario into a document that loads for
// content reasons rather than by accident: distinct ids and Lark_App_IDs, a
// valid platform somewhere in the App/Global pair, a usable mail_domain per App,
// and an upload pair that is either fully configured (in Global_Config, so every
// App inherits both halves) or absent everywhere.
//
// What it deliberately does NOT touch: which fields are empty and in which
// spelling, the Global-side domains (an empty Global mail_domain is requirement
// 1.10's case), the names, and the credentials other than app_secret.
func p19LoadableDoc(s p19MultiScenario, dataDir string) (map[string]any, []map[string]any) {
	global := testutil.CloneConfigMap(s.Global)
	p19SanitizeGlobalOnly(global, dataDir)
	p19SanitizePlatform(global)
	p19SanitizeDomains(global)
	p19SanitizeAdmin(global)
	p19EnsureValue(global, "platform", PlatformFeishu)
	p19EnsureValue(global, "app_secret", p19AppSecret)

	withUpload := s.Seed%2 == 1
	if withUpload {
		global["upload_url"] = p19UploadURL
		global["upload_token"] = p19UploadToken
	} else {
		delete(global, "upload_url")
		delete(global, "upload_token")
	}

	ids := p19DistinctIDs(s.IDs, s.Count)
	apps := make([]map[string]any, 0, s.Count)
	for i := 0; i < s.Count; i++ {
		app := testutil.CloneConfigMap(s.Apps[i])
		app["id"] = ids[i]
		app["app_id"] = p19LarkAppIDs[i]
		p19SanitizePlatform(app)
		p19SanitizeDomains(app)
		p19SanitizeAdmin(app)
		p19EnsureValue(app, "mail_domain", p19ValidDomains[i%len(p19ValidDomains)])
		if !withUpload {
			delete(app, "upload_url")
			delete(app, "upload_token")
		}
		apps = append(apps, app)
	}
	return global, apps
}

// p19Permute reorders the Apps deterministically from seed, which is how the
// "order in the file is irrelevant" claim (requirement 1.2) is exercised: the
// same set of Apps, written differently.
func p19Permute(apps []map[string]any, seed int) []map[string]any {
	rng := rand.New(rand.NewSource(int64(seed)))
	out := make([]map[string]any, len(apps))
	for i, j := range rng.Perm(len(apps)) {
		out[i] = apps[j]
	}
	return out
}

// p19InjectAll copies every injected key into a copy of each App element, and
// the non-Global-only ones into a copy of the top-level object as well
// (requirement 2.10 covers both places). Global-only keys are kept out of the
// top level on purpose: there they are the real configuration and their
// deliberately out-of-range values would fail the load for a legitimate reason.
func p19InjectAll(global map[string]any, apps []map[string]any, injected map[string]any) (map[string]any, []map[string]any) {
	outGlobal := testutil.CloneConfigMap(global)
	for k, v := range injected {
		if testutil.IsGlobalOnlyKey(k) {
			continue
		}
		outGlobal[k] = v
	}

	outApps := make([]map[string]any, 0, len(apps))
	for _, app := range apps {
		clone := testutil.CloneConfigMap(app)
		for k, v := range injected {
			clone[k] = v
		}
		outApps = append(outApps, clone)
	}
	return outGlobal, outApps
}

// p19GlobalOnlyNames lists the Global-only keys of an injection draw — the ones
// requirement 1.11 requires to be reported when they appear inside an App.
func p19GlobalOnlyNames(injected map[string]any) []string {
	var out []string
	for _, key := range testutil.GlobalOnlyKeys {
		if _, ok := injected[key]; ok {
			out = append(out, key)
		}
	}
	return out
}

// p19IgnoredFieldLines joins the log lines that report ignored App-side keys.
func p19IgnoredFieldLines(lines []string) string {
	var out []string
	for _, line := range lines {
		if strings.Contains(line, "ignored_fields=[") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// p19CheckIgnoredFieldAttribution is requirement 1.11's "包含该 App_ID" on the
// Global_Config-only warning (F-005): p19InjectAll writes the same keys into
// every App, so every loaded App must get exactly one line carrying an
// `ignored_fields` field, and that line must name it by exactly one `app` field
// whose parsed value equals its App_ID. The comparison is between parsed values,
// never a substring (requirement 15.26), so `app=ab` cannot stand in for App
// "a", and a line attributed to an App_ID outside cfg's is rejected.
//
// The line must also name the App the way its snapshot does (requirements 14.8,
// 14.9; F-147): exactly one `app_name` field equal to the App's Name when that
// is non-empty, and no `app_name` key at all when it is empty. The warning is
// written at step S3, before `name` is trimmed, so the drawn names — padded,
// blank, carrying '=' or a space — must still come back exactly as App.Name
// holds them.
func p19CheckIgnoredFieldAttribution(lines []string, cfg *Config) string {
	appIDs := cfg.AppIDs()
	warned := make(map[string]int, len(appIDs))
	for _, id := range appIDs {
		warned[id] = 0
	}
	for _, line := range lines {
		if _, ok := testutil.ParseLogFields(line)["ignored_fields"]; !ok {
			continue
		}
		apps := testutil.ParseLogFieldsMulti(line)["app"]
		if len(apps) != 1 {
			return p19Fail("Global_Config-only warning carries %d app fields %q, want exactly 1: %q",
				len(apps), apps, line)
		}
		n, ok := warned[apps[0]]
		if !ok {
			return p19Fail("Global_Config-only warning is attributed to app=%q, which is none of the "+
				"loaded App_IDs %q: %q", apps[0], appIDs, line)
		}
		warned[apps[0]] = n + 1

		app, _ := cfg.App(apps[0])
		names := testutil.ParseLogFieldsMulti(line)["app_name"]
		if app.Name == "" && len(names) != 0 {
			return p19Fail("Global_Config-only warning of App %q, which has no name, carries app_name %q, "+
				"want the key omitted entirely (requirement 14.9): %q", apps[0], names, line)
		}
		if app.Name != "" && (len(names) != 1 || names[0] != app.Name) {
			return p19Fail("Global_Config-only warning of App %q carries app_name %q, want exactly one "+
				"value %q, the App's Name (requirement 14.8): %q", apps[0], names, app.Name, line)
		}
	}
	for _, id := range appIDs {
		if warned[id] != 1 {
			return p19Fail("App %q carries Global_Config-only keys but got %d warnings attributed "+
				"to it by app=, want exactly 1:\n%s", id, warned[id], strings.Join(lines, "\n"))
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Planned fallback documents (requirement 2.48, F-059)
// ---------------------------------------------------------------------------

// p19FieldPlan is what a planned document does with one of the ten
// fallback-eligible fields.
type p19FieldPlan int

const (
	// p19Inherit: empty on the App side, in one of the three spellings, and
	// non-empty and valid on the Global side — the field falls back
	// (requirements 3.2, 3.3).
	p19Inherit p19FieldPlan = iota
	// p19Own: non-empty and valid on the App side, the Global side exactly as
	// drawn — empty, a different value, or even an invalid one the App never
	// consults — so the App's own value must win.
	p19Own
	// p19BothEmpty: empty on both sides, so the field must stay empty
	// (requirement 3.8). Planned only for the optional fields, so the document
	// still loads; the required ones reach this state in the raw documents,
	// which requirement 2 then rejects.
	p19BothEmpty
)

// p19OptionalKeys are the fallback-eligible fields that may be empty on both
// sides of a document that loads: default_mail_domain then resolves to the App's
// own mail_domain (requirement 1.6), verification_token, encrypt_key and
// admin_open_id are optional (requirement 2.7), and an upload pair empty in both
// halves turns HTML upload off (requirement 2.5). The other four — platform,
// mail_domain, app_id and app_secret — are required (requirements 2.3, 2.4,
// 2.13).
var p19OptionalKeys = map[string]bool{
	"default_mail_domain": true,
	"verification_token":  true,
	"encrypt_key":         true,
	"admin_open_id":       true,
	"upload_url":          true,
	"upload_token":        true,
}

// p19OwnValues and p19GlobalValues are what p19PutUsable writes on the App side
// and on the Global side when the drawn value is empty or invalid. They differ
// field by field, so a repaired field that took the wrong side's value is still
// told apart from the right one.
var (
	p19OwnValues = map[string]string{
		"platform":            PlatformFeishu,
		"mail_domain":         p19ValidDomains[0],
		"default_mail_domain": p19ValidDomains[1],
		"app_id":              p19LarkAppIDs[0],
		"app_secret":          "p19-own-app-secret-value",
		"verification_token":  "p19-own-verification-token",
		"encrypt_key":         "p19-own-encrypt-key-value",
		"admin_open_id":       "ou_p19own",
		"upload_url":          "https://p19-own.example.com/mail",
		"upload_token":        "p19-own-upload-token-value",
	}
	p19GlobalValues = map[string]string{
		"platform":            PlatformLark,
		"mail_domain":         p19ValidDomains[2],
		"default_mail_domain": "intl.example.com",
		"app_id":              p19LarkAppIDs[1],
		"app_secret":          p19AppSecret,
		"verification_token":  "p19-global-verification-token",
		"encrypt_key":         "p19-global-encrypt-key-value",
		"admin_open_id":       p19AdminOpenID,
		"upload_url":          p19UploadURL,
		"upload_token":        p19UploadToken,
	}
)

// p19BlankForms are the "empty after trimming" spellings a planned document
// writes, from the plain empty string to a run of mixed whitespace.
var p19BlankForms = []string{"", " ", "\t", "\r\n", " \t\r\n "}

// p19Spellings names the three spellings of empty, indexed as p19EmptySpelling
// reports them.
var p19Spellings = [3]string{"absent", "null", "blank"}

// p19PutEmpty empties key in m in the spelling sel selects — key absent, JSON
// null, or one of p19BlankForms — the three forms requirement 3.2 treats alike.
func p19PutEmpty(m map[string]any, key string, sel int) {
	switch sel % 3 {
	case 0:
		delete(m, key)
	case 1:
		m[key] = nil
	default:
		m[key] = p19BlankForms[(sel/3)%len(p19BlankForms)]
	}
}

// p19EmptySpelling reports how an empty side spells its emptiness, as an index
// into p19Spellings: the key absent, JSON null, or a string.
func p19EmptySpelling(m map[string]any, key string) int {
	v, ok := m[key]
	switch {
	case !ok:
		return 0
	case v == nil:
		return 1
	default:
		return 2
	}
}

// p19Usable reports whether v, a trimmed value of key, is non-empty and passes
// requirement 2's check for that field, so keeping it cannot make a planned
// document fail.
func p19Usable(key, v string) bool {
	if v == "" {
		return false
	}
	switch key {
	case "platform":
		return v == PlatformFeishu || v == PlatformLark
	case "mail_domain", "default_mail_domain":
		_, err := normalize.Domain(v)
		return err == nil
	case "admin_open_id":
		return strings.HasPrefix(v, adminOpenIDPrefix) && len(v) > len(adminOpenIDPrefix)
	}
	return true
}

// p19PutUsable keeps a drawn value of key that is usable as it is — padded,
// respelled or pooled — and replaces anything else (empty in any spelling, or
// invalid) with substitute.
func p19PutUsable(m map[string]any, key, substitute string) {
	if p19Usable(key, p19Effective(m, key)) {
		return
	}
	m[key] = substitute
}

// p19PlanStates resolves a plan into one p19FieldPlan per
// testutil.FallbackKeys entry: a field in Inherit falls back; an optional field
// outside it is empty on both sides when its Empty bit is set; every other field
// is the App's own.
//
// The upload pair is planned as a unit, because requirement 2.5 rejects exactly
// one half being empty: it is empty on both sides as a whole — when neither half
// falls back and at least one of the two Empty bits is set — or not at all, in
// which case a half that does not fall back is the App's own.
func p19PlanStates(p p19FallbackPlan) []p19FieldPlan {
	keys := testutil.FallbackKeys
	states := make([]p19FieldPlan, len(keys))
	for i, key := range keys {
		switch {
		case p.Inherit&(1<<i) != 0:
			states[i] = p19Inherit
		case p19OptionalKeys[key] && p.Empty&(1<<i) != 0:
			states[i] = p19BothEmpty
		default:
			states[i] = p19Own
		}
	}

	url, token := slices.Index(keys, "upload_url"), slices.Index(keys, "upload_token")
	pairEmpty := states[url] != p19Inherit && states[token] != p19Inherit &&
		(states[url] == p19BothEmpty || states[token] == p19BothEmpty)
	for _, i := range []int{url, token} {
		switch {
		case states[i] == p19Inherit:
		case pairEmpty:
			states[i] = p19BothEmpty
		default:
			states[i] = p19Own
		}
	}
	return states
}

// p19PlannedDoc rewrites a fallback draw's raw top-level object and App element,
// field by field, to the plan's states, so the result meets the fallback
// precondition — it loads, and at least one field falls back — by construction
// rather than by luck (requirement 2.48).
//
// What stays as drawn: every usable value (padded, respelled, pooled, and every
// credential), the Global side of a field the App owns (so an empty, different
// or even invalid Global value meets an App that does not need it), `name`, and
// the Global-only keys up to the repairs p19SanitizeGlobalOnly makes to every
// document. The id is the plan's valid one; the raw document keeps the drawn
// id, invalid forms included.
func p19PlannedDoc(s p19SingleScenario, states []p19FieldPlan, dataDir string) (global, app map[string]any) {
	global = testutil.CloneConfigMap(s.Global)
	p19SanitizeGlobalOnly(global, dataDir)
	global["id"] = p19GlobalID
	global["name"] = p19GlobalName
	// A non-empty Global mail_domain is also the SMTP greeting host and is
	// validated whichever App needs it (requirement 1.4), so it is never left
	// invalid — whatever the plan says about the App's mail_domain.
	if v := p19Effective(global, "mail_domain"); v != "" && !p19Usable("mail_domain", v) {
		global["mail_domain"] = p19GlobalValues["mail_domain"]
	}

	app = testutil.CloneConfigMap(s.App)
	app["id"] = s.Plan.ID

	n := len(testutil.FallbackKeys)
	for i, key := range testutil.FallbackKeys {
		switch states[i] {
		case p19Inherit:
			p19PutEmpty(app, key, s.Plan.Spelling[i])
			p19PutUsable(global, key, p19GlobalValues[key])
		case p19Own:
			p19PutUsable(app, key, p19OwnValues[key])
		case p19BothEmpty:
			p19PutEmpty(app, key, s.Plan.Spelling[i])
			p19PutEmpty(global, key, s.Plan.Spelling[n+i])
		}
	}
	return global, app
}

// p19CheckPlan confirms, through the same p19Effective oracle the fallback
// assertions use, that a planned document realizes its plan — so the coverage
// counted from planned documents is a fact about the documents, not merely about
// the plans that produced them.
func p19CheckPlan(states []p19FieldPlan, app, global map[string]any) string {
	for i, key := range testutil.FallbackKeys {
		appEmpty := p19Effective(app, key) == ""
		globalEmpty := p19Effective(global, key) == ""
		var ok bool
		switch states[i] {
		case p19Inherit:
			ok = appEmpty && !globalEmpty
		case p19Own:
			ok = !appEmpty
		case p19BothEmpty:
			ok = appEmpty && globalEmpty
		}
		if !ok {
			return p19Fail("generator: the planned document does not realize plan %d for %s "+
				"(App-side empty=%t, Global-side empty=%t)", states[i], key, appEmpty, globalEmpty)
		}
	}
	return ""
}

// p19FallbackCoverage is what the fallback property actually exercised, counted
// from the documents that loaded (through p19Effective) rather than from the
// plans that produced them.
type p19FallbackCoverage struct {
	// samples counts draws; effective counts draws with at least one loaded
	// document in which at least one field fell back — requirement 2.48's
	// "有效样本数".
	samples, effective int
	// rawAccepted / rawRejected split the raw documents; the rejected ones are
	// component (b)'s failing side.
	rawAccepted, rawRejected int
	// inherited counts, per fallback-eligible field, the loaded documents in
	// which it fell back; spellings splits those fields by the App side's
	// spelling of empty (p19Spellings).
	inherited map[string]int
	spellings [3]int
	// bothEmpty counts, per optional field, the loaded documents in which it was
	// empty on both sides (requirement 3.8).
	bothEmpty map[string]int
}

// p19NewFallbackCoverage returns an empty p19FallbackCoverage.
func p19NewFallbackCoverage() *p19FallbackCoverage {
	return &p19FallbackCoverage{inherited: map[string]int{}, bothEmpty: map[string]int{}}
}

// recordLoaded counts one loaded document and returns how many of its fields
// fell back.
func (c *p19FallbackCoverage) recordLoaded(app, global map[string]any) int {
	inherited := 0
	for _, key := range testutil.FallbackKeys {
		appEmpty := p19Effective(app, key) == ""
		globalEmpty := p19Effective(global, key) == ""
		switch {
		case appEmpty && !globalEmpty:
			c.inherited[key]++
			c.spellings[p19EmptySpelling(app, key)]++
			inherited++
		case appEmpty && globalEmpty && p19OptionalKeys[key]:
			c.bothEmpty[key]++
		}
	}
	return inherited
}

// p19FallbackShortfalls lists every COVERAGE floor a run of the fallback
// property missed; nil means all were met.
//
// The first floor is requirement 2.48's and is deterministic: every draw's
// planned document falls back in at least one field (p19CheckPlan) and must
// load, so a run that passed has p19MinEffectiveSamples effective draws.
//
// The others keep the dimensions of the fallback component from collapsing
// unnoticed. They are probabilistic, and over the 100 draws of one run their
// miss probabilities are bounded as follows:
//
//   - every one of the ten fields falls back at least once: a field is outside
//     Inherit with probability 511/1023 per draw, so (511/1023)^100 < 1e-30 per
//     field;
//   - each spelling of empty is seen on an inherited field: a run has at least
//     100 inherited fields, each spelled sel%3 with sel uniform on 0..255, so
//     every spelling has probability >= 85/256 and 3*(171/256)^100 < 1e-17;
//   - every optional field is empty on both sides at least once: per draw
//     (511/1023)*(1/2) for the four single fields, (3.3e-13 each over a run), and
//     (255/1023)*(3/4) for the upload pair, so (1-0.1869)^100 < 1.1e-9 — the
//     largest term;
//   - a raw document is rejected at least once, so component (b)'s failing side
//     is still exercised here: five independent raw draws each reject the
//     document on their own (an invalid id 4/30, an invalid App platform
//     0.6*1/13, and app_id, app_secret and mail_domain empty on both sides
//     0.4*3/11, 0.4*3/11 and 0.4*5/10), so a raw document loads with probability
//     at most 0.53 and 0.53^100 < 1e-27.
//
// Together, under 1.2e-9 per run.
func p19FallbackShortfalls(c *p19FallbackCoverage) []string {
	var out []string
	if c.effective < p19MinEffectiveSamples {
		out = append(out, fmt.Sprintf("only %d of %d draws reached the positive fallback assertions "+
			"with a field that falls back, want at least %d", c.effective, c.samples, p19MinEffectiveSamples))
	}
	for _, key := range testutil.FallbackKeys {
		if c.inherited[key] == 0 {
			out = append(out, fmt.Sprintf("%s never fell back in a loaded document", key))
		}
		if p19OptionalKeys[key] && c.bothEmpty[key] == 0 {
			out = append(out, fmt.Sprintf("%s was never empty on both sides of a loaded document", key))
		}
	}
	for i, n := range c.spellings {
		if n == 0 {
			out = append(out, fmt.Sprintf("no inherited field was spelled %s on the App side", p19Spellings[i]))
		}
	}
	if c.rawRejected == 0 {
		out = append(out, "no raw document was rejected, so component (b) never ran on the failing side")
	}
	return out
}

// p19OptionalKeyList returns the optional fallback-eligible fields in
// testutil.FallbackKeys order.
func p19OptionalKeyList() []string {
	var out []string
	for _, key := range testutil.FallbackKeys {
		if p19OptionalKeys[key] {
			out = append(out, key)
		}
	}
	return out
}

// p19CountList renders counts as `[key:n key:n …]` in the order of keys.
func p19CountList(counts map[string]int, keys []string) string {
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", key, counts[key]))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// p19CheckSingleDoc writes and loads a one-App document and applies the
// one-App components to it: on rejection (b) — a second load is rejected with
// the very same error text — and on success (d) and (f) — every eligible field
// follows the field-by-field fallback rule (p19CheckFallback), and `id` and
// `name` are the App's own although the top-level object carries both. It
// returns a failure message ("" when the components held) and the load error
// (nil when the document loaded).
func p19CheckSingleDoc(cfgDir string, global, app map[string]any) (string, error) {
	path, err := p19WriteDoc(cfgDir, p19Doc(global, []map[string]any{app}))
	if err != nil {
		return p19Fail("write config: %v", err), nil
	}

	cfg, loadErr := Load(path)
	if loadErr != nil {
		// (b) the rejection is reproducible verbatim.
		_, again := Load(path)
		if again == nil {
			return p19Fail("a rejected configuration was accepted on the second load; "+
				"the rejection was: %s", loadErr), loadErr
		}
		if again.Error() != loadErr.Error() {
			return p19Fail("two loads produced different errors:\n first: %s\nsecond: %s",
				loadErr, again), loadErr
		}
		return "", loadErr
	}

	apps := cfg.Apps()
	if len(apps) != 1 {
		return p19Fail("one apps[] element produced %d Apps", len(apps)), nil
	}
	got := apps[0]

	if msg := p19CheckFallback(got, app, global); msg != "" {
		return msg, nil
	}
	if want := p19Effective(app, "id"); got.ID != want {
		return p19Fail("id: got %q, want the App's own %q (id never falls back)", got.ID, want), nil
	}
	if want := p19Effective(app, "name"); got.Name != want {
		return p19Fail("name: got %q, want the App's own %q (name never falls back, and the "+
			"top-level name is %q)", got.Name, want, p19GlobalName), nil
	}
	return "", nil
}

// ---------------------------------------------------------------------------
// Broken twins (F-123)
// ---------------------------------------------------------------------------

// p19BadDomain is a domain the normalizer rejects: its first label is one byte
// over the 63-byte DNS label limit (requirement 2.4).
var p19BadDomain = strings.Repeat("p", 64) + ".example.com"

// p19Breakage is one way to make a repaired multi-App document fail
// requirement 2's validation, applied to App i of a copy of it (j is another
// App, used by the two breakages that need one to collide with).
//
// The twin exists because p19LoadableDoc repairs every reason to reject a
// document — that is its job — so before it the rejection checks of the
// multi-App property never ran: COVERAGE reported rejected=0 on every run
// (F-123). Each breakage rejects the twin whatever the rest of the document
// holds.
type p19Breakage struct {
	name string
	// pair marks a breakage that needs a second App.
	pair  bool
	apply func(global map[string]any, apps []map[string]any, i, j int)
}

// p19MultiBreakages are the breakages of the multi-App twin, the two-App ones
// last.
var p19MultiBreakages = []p19Breakage{
	{name: "platform outside the two accepted values", apply: func(_ map[string]any, apps []map[string]any, i, _ int) {
		apps[i]["platform"] = "Feishu"
	}},
	{name: "app_secret empty on both sides", apply: func(global map[string]any, apps []map[string]any, i, _ int) {
		apps[i]["app_secret"] = nil
		delete(global, "app_secret")
	}},
	{name: "mail_domain the normalizer rejects", apply: func(_ map[string]any, apps []map[string]any, i, _ int) {
		apps[i]["mail_domain"] = p19BadDomain
	}},
	{name: "default_mail_domain the normalizer rejects", apply: func(_ map[string]any, apps []map[string]any, i, _ int) {
		apps[i]["default_mail_domain"] = p19BadDomain
	}},
	{name: "upload_url without upload_token", apply: func(global map[string]any, apps []map[string]any, i, _ int) {
		apps[i]["upload_url"] = p19UploadURL
		apps[i]["upload_token"] = nil
		delete(global, "upload_token")
	}},
	{name: "admin_open_id that is only the prefix", apply: func(_ map[string]any, apps []map[string]any, i, _ int) {
		apps[i]["admin_open_id"] = adminOpenIDPrefix
	}},
	{name: "name over the length limit", apply: func(_ map[string]any, apps []map[string]any, i, _ int) {
		apps[i]["name"] = strings.Repeat("n", maxAppNameLen+1)
	}},
	{name: "id outside the App_ID alphabet", apply: func(_ map[string]any, apps []map[string]any, i, _ int) {
		apps[i]["id"] = "P19.Bad"
	}},
	{name: "id shared with another App", pair: true, apply: func(_ map[string]any, apps []map[string]any, i, j int) {
		apps[i]["id"] = apps[j]["id"]
	}},
	{name: "(platform, Lark_App_ID) shared with another App", pair: true, apply: func(_ map[string]any, apps []map[string]any, i, j int) {
		apps[i]["platform"] = PlatformLark
		apps[j]["platform"] = PlatformLark
		apps[i]["app_id"] = apps[j]["app_id"]
	}},
}

// p19BrokenMultiTwin returns a broken copy of a repaired multi-App document and
// a description of the break: pick selects the breakage (a two-App one only when
// there are two Apps) and the App receiving it.
func p19BrokenMultiTwin(global map[string]any, apps []map[string]any, pick int) (map[string]any, []map[string]any, string) {
	choices := p19MultiBreakages
	if len(apps) < 2 {
		choices = nil
		for _, b := range p19MultiBreakages {
			if !b.pair {
				choices = append(choices, b)
			}
		}
	}
	b := choices[pick%len(choices)]
	i := (pick / len(choices)) % len(apps)

	twinGlobal := testutil.CloneConfigMap(global)
	twinApps := make([]map[string]any, 0, len(apps))
	for _, app := range apps {
		twinApps = append(twinApps, testutil.CloneConfigMap(app))
	}
	b.apply(twinGlobal, twinApps, i, (i+1)%len(apps))
	return twinGlobal, twinApps, fmt.Sprintf("%s at apps[%d]", b.name, i)
}

// p19LegacyBreakages are the breakages of the legacy twin, applied to the
// top-level object — the only source a synthesized App has (requirement 3.1).
var p19LegacyBreakages = []struct {
	name  string
	apply func(doc map[string]any)
}{
	{"platform outside the two accepted values", func(doc map[string]any) { doc["platform"] = "LARK" }},
	{"app_secret empty", func(doc map[string]any) { doc["app_secret"] = nil }},
	{"mail_domain the normalizer rejects", func(doc map[string]any) { doc["mail_domain"] = p19BadDomain }},
	{"default_mail_domain the normalizer rejects", func(doc map[string]any) { doc["default_mail_domain"] = p19BadDomain }},
	{"upload_url without upload_token", func(doc map[string]any) {
		doc["upload_url"] = p19UploadURL
		delete(doc, "upload_token")
	}},
	{"admin_open_id that is only the prefix", func(doc map[string]any) { doc["admin_open_id"] = adminOpenIDPrefix }},
}

// p19CheckRejected is component (b) on a rejected multi-App document: the
// second load is rejected with the very same error text and neither load
// returned a *Config (requirement 2.11), re-writing the same Apps in a different
// order leaves the document rejected (requirement 1.2), and the injected ignored
// keys leave the error text unchanged (requirements 1.1, 1.11, 2.10).
func p19CheckRejected(err1, err2 error, cfg1, cfg2 *Config, shuffledPath, injectedPath string) string {
	if err2 == nil {
		return p19Fail("two loads of the same file disagreed: first=%v, second=%v", err1, err2)
	}
	if err1.Error() != err2.Error() {
		return p19Fail("two loads produced different errors:\n first: %s\nsecond: %s", err1, err2)
	}
	if cfg1 != nil || cfg2 != nil {
		return p19Fail("a rejected configuration still returned a *Config")
	}
	if _, err := Load(shuffledPath); err == nil {
		return p19Fail("reordering apps turned a rejected configuration into an "+
			"accepted one; the rejection was: %s", err1)
	}
	_, errInjected := Load(injectedPath)
	if errInjected == nil || errInjected.Error() != err1.Error() {
		return p19Fail("injected ignored keys changed the rejection:\nwithout: %s\n"+
			"   with: %v", err1, errInjected)
	}
	return ""
}

// p19CheckBrokenMultiTwin builds the broken twin of a repaired multi-App
// document — written as is, reordered by the draw's seed, and with the draw's
// injected keys — and requires it to be rejected and to pass p19CheckRejected.
func p19CheckBrokenMultiTwin(cfgDir string, global map[string]any, apps []map[string]any, s p19MultiScenario) string {
	twinGlobal, twinApps, cause := p19BrokenMultiTwin(global, apps, s.Break)

	path, err := p19WriteDoc(cfgDir, p19Doc(twinGlobal, twinApps))
	if err != nil {
		return p19Fail("write broken twin: %v", err)
	}
	shuffledPath, err := p19WriteDoc(cfgDir, p19Doc(twinGlobal, p19Permute(twinApps, s.Seed)))
	if err != nil {
		return p19Fail("write reordered broken twin: %v", err)
	}
	injGlobal, injApps := p19InjectAll(twinGlobal, twinApps, s.Injected)
	injectedPath, err := p19WriteDoc(cfgDir, p19Doc(injGlobal, injApps))
	if err != nil {
		return p19Fail("write broken twin with injected keys: %v", err)
	}

	cfg1, err1 := Load(path)
	cfg2, err2 := Load(path)
	if err1 == nil {
		return p19Fail("the broken twin (%s) was accepted", cause)
	}
	if msg := p19CheckRejected(err1, err2, cfg1, cfg2, shuffledPath, injectedPath); msg != "" {
		return p19Fail("broken twin (%s): %s", cause, msg)
	}
	return ""
}

// ---------------------------------------------------------------------------
// Comparison helpers
// ---------------------------------------------------------------------------

// p19AppDiff reports the first field in which two snapshots differ, naming a
// credential field without printing either value (requirement 14.4).
func p19AppDiff(a, b App) string {
	fields := []struct {
		key    string
		a, b   string
		secret bool
	}{
		{key: "id", a: a.ID, b: b.ID},
		{key: "name", a: a.Name, b: b.Name},
		{key: "platform", a: a.Platform, b: b.Platform},
		{key: "mail_domain", a: a.MailDomain, b: b.MailDomain},
		{key: "default_mail_domain", a: a.DefaultMailDomain, b: b.DefaultMailDomain},
		{key: "app_id", a: a.LarkAppID, b: b.LarkAppID},
		{key: "app_secret", a: a.AppSecret.Reveal(), b: b.AppSecret.Reveal(), secret: true},
		{key: "verification_token", a: a.VerificationToken.Reveal(), b: b.VerificationToken.Reveal(), secret: true},
		{key: "encrypt_key", a: a.EncryptKey.Reveal(), b: b.EncryptKey.Reveal(), secret: true},
		{key: "admin_open_id", a: a.AdminOpenID, b: b.AdminOpenID},
		{key: "upload_url", a: a.UploadURL, b: b.UploadURL},
		{key: "upload_token", a: a.UploadToken.Reveal(), b: b.UploadToken.Reveal(), secret: true},
	}
	for _, f := range fields {
		if f.a == f.b {
			continue
		}
		if f.secret {
			return f.key + " differs (values withheld)"
		}
		return fmt.Sprintf("%s: %q != %q", f.key, f.a, f.b)
	}
	return ""
}

// p19ConfigDiff compares two loaded configurations field by field — Global
// values, derived greeting host, both App collections and the resolved data
// directory — and returns the first difference.
func p19ConfigDiff(a, b *Config) string {
	switch {
	case a.DefaultLang != b.DefaultLang:
		return fmt.Sprintf("default_lang: %q != %q", a.DefaultLang, b.DefaultLang)
	case a.DataDir != b.DataDir:
		return fmt.Sprintf("data_dir: %q != %q", a.DataDir, b.DataDir)
	case a.dataDir != b.dataDir:
		return fmt.Sprintf("resolved data dir: %q != %q", a.dataDir, b.dataDir)
	case a.Mailin != b.Mailin:
		return fmt.Sprintf("mailin: %+v != %+v", a.Mailin, b.Mailin)
	case a.Limits != b.Limits:
		return fmt.Sprintf("limits: %+v != %+v", a.Limits, b.Limits)
	case a.GreetDomain != b.GreetDomain:
		return fmt.Sprintf("greet domain: %q != %q", a.GreetDomain, b.GreetDomain)
	case a.GreetDomainSource != b.GreetDomainSource:
		return fmt.Sprintf("greet domain source: %q != %q", a.GreetDomainSource, b.GreetDomainSource)
	}

	appsA, appsB := a.Apps(), b.Apps()
	if len(appsA) != len(appsB) {
		return fmt.Sprintf("App count: %d != %d", len(appsA), len(appsB))
	}
	for i := range appsA {
		if d := p19AppDiff(appsA[i], appsB[i]); d != "" {
			return fmt.Sprintf("apps[%d] (%s): %s", i, appsA[i].ID, d)
		}
	}

	if len(a.appByID) != len(b.appByID) {
		return fmt.Sprintf("App index size: %d != %d", len(a.appByID), len(b.appByID))
	}
	for _, app := range appsA {
		other, ok := b.App(app.ID)
		if !ok {
			return fmt.Sprintf("App %q is missing from the other index", app.ID)
		}
		if d := p19AppDiff(app, other); d != "" {
			return fmt.Sprintf("App(%q): %s", app.ID, d)
		}
	}

	return ""
}

// p19CheckOrder asserts the traversal order of requirement 1.2 and the lookup
// contract of requirement 1.9: Apps() is strictly ascending in App_ID byte
// order, AppIDs() agrees with it, and App(id) returns the very same snapshot.
func p19CheckOrder(cfg *Config) string {
	apps := cfg.Apps()
	ids := cfg.AppIDs()
	if len(ids) != len(apps) {
		return p19Fail("AppIDs() has %d entries but Apps() has %d", len(ids), len(apps))
	}
	for i := range apps {
		if ids[i] != apps[i].ID {
			return p19Fail("AppIDs()[%d] = %q but Apps()[%d].ID = %q", i, ids[i], i, apps[i].ID)
		}
		if i > 0 && !(apps[i-1].ID < apps[i].ID) {
			return p19Fail("Apps() is not strictly ascending by App_ID: %q at %d is followed by %q",
				apps[i-1].ID, i-1, apps[i].ID)
		}
		got, ok := cfg.App(apps[i].ID)
		if !ok {
			return p19Fail("App(%q) reports the configured App as unknown", apps[i].ID)
		}
		if d := p19AppDiff(apps[i], got); d != "" {
			return p19Fail("App(%q) differs from Apps()[%d]: %s", apps[i].ID, i, d)
		}
	}
	return ""
}

// p19CheckFallback asserts the per-field fallback semantics of requirements 3.2,
// 3.3 and 3.8 for one loaded App against the document it came from: every one of
// the ten eligible fields equals "App value if non-empty, else Global value,
// else empty". The two domains are compared after normalization, since
// requirement 1.7 applies to them on top of the fallback, and an empty
// default_mail_domain resolves to this App's own mail_domain (requirement 1.6).
func p19CheckFallback(got App, app, global map[string]any) string {
	plain := []struct {
		key string
		got string
	}{
		{"platform", got.Platform},
		{"app_id", got.LarkAppID},
		{"app_secret", got.AppSecret.Reveal()},
		{"verification_token", got.VerificationToken.Reveal()},
		{"encrypt_key", got.EncryptKey.Reveal()},
		{"admin_open_id", got.AdminOpenID},
		{"upload_url", got.UploadURL},
		{"upload_token", got.UploadToken.Reveal()},
	}
	for _, f := range plain {
		want := p19Fallback(app, global, f.key)
		if f.got == want {
			continue
		}
		if p19SecretKeys[f.key] {
			return p19Fail("%s: the loaded value does not follow the field-by-field fallback rule "+
				"(values withheld: App-side empty=%t, Global-side empty=%t)",
				f.key, p19Effective(app, f.key) == "", p19Effective(global, f.key) == "")
		}
		return p19Fail("%s: got %q, want %q", f.key, f.got, want)
	}

	rawMail := p19Fallback(app, global, "mail_domain")
	wantMail, err := normalize.Domain(rawMail)
	if err != nil {
		return p19Fail("mail_domain %q was accepted by Load but is rejected by the normalizer: %v",
			rawMail, err)
	}
	if got.MailDomain != wantMail {
		return p19Fail("mail_domain: got %q, want %q (from %q)", got.MailDomain, wantMail, rawMail)
	}

	rawDefault := p19Fallback(app, global, "default_mail_domain")
	if rawDefault == "" {
		rawDefault = rawMail
	}
	wantDefault, err := normalize.Domain(rawDefault)
	if err != nil {
		return p19Fail("default_mail_domain %q was accepted by Load but is rejected by the "+
			"normalizer: %v", rawDefault, err)
	}
	if got.DefaultMailDomain != wantDefault {
		return p19Fail("default_mail_domain: got %q, want %q (from %q)",
			got.DefaultMailDomain, wantDefault, rawDefault)
	}
	return ""
}

// ---------------------------------------------------------------------------
// Property 19 — the single gopter test, components (a) … (f)
// ---------------------------------------------------------------------------

// TestAppsLoadDeterminismOrderAndFallbackProperty is Property 19, the whole of
// it. Its six components live on ONE gopter.Properties as three registered
// properties, one per shape of document they need, each drawn
// p19MinSuccessfulTests times.
//
// (a) (b) (c), several Apps per document:
//
//   - loading it twice yields the same outcome, and on success two loads are
//     equal field by field, with Apps() strictly ascending in App_ID byte order
//     and App(id) agreeing with it (requirements 1.2, 1.9, 2.9, 2.11);
//   - re-writing the same Apps in a different order changes nothing — the whole
//     configuration is identical, and a rejected document stays rejected
//     (requirements 1.2, 2.11);
//   - adding keys outside the manifest, the migration / bot-swap alert fields and
//     Global_Config-only keys inside `apps[]` changes nothing either; the
//     Global-only ones additionally produce a warning naming them, without
//     changing a value or terminating startup (requirements 1.1, 1.11, 2.10);
//   - a rejected document is rejected with the very same error text every time
//     (requirement 2.11).
//
// The repaired document of every draw must load, and every draw also builds its
// broken twin — the same document with one requirement-2 violation in one App
// (p19MultiBreakages) — which must be rejected and is then held to the
// rejection claims above: identical error text twice, still rejected when
// reordered, the same error text with the ignored keys injected (F-123).
//
// (b) (d) (f), exactly one App, in two documents per draw. The raw document is
// drawn without any repair, so every field is empty in each of the three
// spellings often enough to matter and many such documents are rejected. The
// planned document rewrites the same draw so that a randomly chosen non-empty
// set of fields falls back, the rest being the App's own or (for optional
// fields) empty on both sides, and must load (p19PlannedDoc, requirement 2.48).
// For every accepted document each of the ten eligible fields equals the
// field-by-field rule (App value, else Global value, else empty) and the two
// domains equal its normalized form; `id` and `name` equal the App's own value
// even though the top-level object carries both keys, because neither ever
// falls back. Every rejected document is rejected with the identical error text
// on a second load.
//
// (b) (e), a document whose `apps` key is absent or explicitly null: it
// synthesizes exactly one App with App_ID "default", filled field by field from
// the deprecated top-level values, and its `name` stays empty even though the
// top level carries one. Two loads agree. As in (a) (b) (c), the repaired
// document must load, and its broken twin (p19LegacyBreakages) must be rejected
// with the same error text on both loads (F-123).
//
// COVERAGE (requirement 2.48): after the run, each property must have reached
// its positive assertions — and the two repaired shapes their rejection checks —
// on at least p19MinEffectiveSamples draws, and the fallback property must have
// exercised every field, every spelling of empty and both sides of (b)
// (p19FallbackShortfalls). These are assertions; the COVERAGE lines logged after
// them only report the counts.
//
// Validates: Requirements 1.1, 1.2, 1.6, 1.7, 1.9, 1.10, 1.11, 1.12, 1.13, 2.1,
// 2.3, 2.4, 2.5, 2.6, 2.9, 2.10, 2.11, 2.13, 3.1, 3.2, 3.3, 3.4, 3.5, 3.8, 3.9,
// 13.8
//
// Feature: multi-app-support, Property 19: 对于任意配置文件内容：（a）重复加载产生的 Apps() 序列完全相同且按 App_ID 字节序严格升序，与 apps 数组中元素的书写顺序无关；（b）加载失败时重复加载返回的错误文本完全相同（校验次序固定）；（c）向任意 App_Config 注入任意「清单外键」、任意迁移 / 换 Bot 告警字段、或任意需求 1.3 列出的 Global-only 键，得到的 *Config 与未注入时逐字段相等（Global-only 键额外产生一条含 App_ID 与字段名清单的告警，但不改变任何取值、不终止启动）；（d）对任意字段子集，若 App_Config 侧为空（缺失 / JSON null / 裁剪后空串）而 Global_Config 侧非空，则快照中该字段等于 Global_Config 的同名值；若两侧都空则快照中该字段保持为空，并由需求 2 的校验决定是终止启动还是视为未配置；（e）apps 字段缺失或为 JSON null 时，合成的 App 列表长度恰为 1 且其 id 等于 "default"；（f）id 与 name 在任何情况下都不发生回退。
func TestAppsLoadDeterminismOrderAndFallbackProperty(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	cfgDir := t.TempDir()
	dataDir := t.TempDir()

	properties := gopter.NewProperties(p19Params())

	// COVERAGE counters, asserted after the run (requirement 2.48).
	var p19OK, p19TwinRejected int

	properties.Property("loading is deterministic, App_ID-ordered and blind to ignored keys", prop.ForAll(
		func(s p19MultiScenario) string {
			logs.Reset()

			global, apps := p19LoadableDoc(s, dataDir)

			path, err := p19WriteDoc(cfgDir, p19Doc(global, apps))
			if err != nil {
				return p19Fail("write config: %v", err)
			}
			cfg1, err1 := Load(path)
			cfg2, err2 := Load(path)

			if (err1 == nil) != (err2 == nil) {
				return p19Fail("two loads of the same file disagreed: first=%v, second=%v", err1, err2)
			}

			shuffledPath, err := p19WriteDoc(cfgDir, p19Doc(global, p19Permute(apps, s.Seed)))
			if err != nil {
				return p19Fail("write reordered config: %v", err)
			}
			injGlobal, injApps := p19InjectAll(global, apps, s.Injected)
			injectedPath, err := p19WriteDoc(cfgDir, p19Doc(injGlobal, injApps))
			if err != nil {
				return p19Fail("write config with injected keys: %v", err)
			}

			// p19LoadableDoc repairs every reason to reject the document, so a
			// rejection here means (a) and (c) would check nothing. Component (b)
			// is exercised on the broken twin below instead (F-123).
			if err1 != nil {
				return p19Fail("the repaired document was rejected, so components (a) and (c) "+
					"would check nothing: %s", err1)
			}
			p19OK++

			// (a) two loads of one file agree, and the order is total.
			if d := p19ConfigDiff(cfg1, cfg2); d != "" {
				return p19Fail("two loads of the same file differ: %s", d)
			}
			if msg := p19CheckOrder(cfg1); msg != "" {
				return msg
			}
			if len(cfg1.Apps()) != s.Count {
				return p19Fail("document had %d apps but %d were loaded", s.Count, len(cfg1.Apps()))
			}

			// (a) the writing order is irrelevant.
			cfg3, err3 := Load(shuffledPath)
			if err3 != nil {
				return p19Fail("reordering apps rejected an accepted configuration: %v", err3)
			}
			if d := p19ConfigDiff(cfg1, cfg3); d != "" {
				return p19Fail("reordering apps changed the configuration: %s", d)
			}

			// (c) ignored keys change nothing, and Global-only ones are reported.
			logs.Reset()
			cfg4, err4 := Load(injectedPath)
			if err4 != nil {
				return p19Fail("injected ignored keys rejected an accepted configuration: %v", err4)
			}
			if d := p19ConfigDiff(cfg1, cfg4); d != "" {
				return p19Fail("injected ignored keys changed the configuration: %s", d)
			}
			if globalOnly := p19GlobalOnlyNames(s.Injected); len(globalOnly) > 0 {
				reported := p19IgnoredFieldLines(logs.Lines())
				if reported == "" {
					return p19Fail("Global_Config-only keys %v inside apps[] produced no warning naming them", globalOnly)
				}
				for _, key := range globalOnly {
					if !strings.Contains(reported, key) {
						return p19Fail("Global_Config-only key %q inside apps[] is not named in the "+
							"warning:\n%s", key, reported)
					}
				}
				if msg := p19CheckIgnoredFieldAttribution(logs.Lines(), cfg4); msg != "" {
					return msg
				}
			}

			// (b) a rejected document is rejected identically, and neither the
			// writing order nor an ignored key can change that — on the broken
			// twin of this very document.
			if msg := p19CheckBrokenMultiTwin(cfgDir, global, apps, s); msg != "" {
				return msg
			}
			p19TwinRejected++
			return ""
		},
		p19GenMultiScenario(),
	))

	// -----------------------------------------------------------------------
	// Property 19 (d) (f), plus (b) on the failing side: exactly one App, in
	// the raw document drawn without any repair — so every field is empty in
	// each of the three spellings often enough to matter, and many documents
	// are rejected — and in the planned document, which meets the fallback
	// precondition by construction (requirement 2.48).
	// -----------------------------------------------------------------------

	fb := p19NewFallbackCoverage()

	properties.Property("per-field fallback is exact, and id and name never fall back", prop.ForAll(
		func(s p19SingleScenario) string {
			logs.Reset()
			fb.samples++
			effective := false

			global := testutil.CloneConfigMap(s.Global)
			p19SanitizeGlobalOnly(global, dataDir)
			// Requirement 3.4: these two must be ignored at the top level.
			global["id"] = p19GlobalID
			global["name"] = p19GlobalName

			app := testutil.CloneConfigMap(s.App)

			msg, loadErr := p19CheckSingleDoc(cfgDir, global, app)
			if msg != "" {
				return "raw document: " + msg
			}
			if loadErr != nil {
				fb.rawRejected++
			} else {
				fb.rawAccepted++
				effective = fb.recordLoaded(app, global) > 0
			}

			states := p19PlanStates(s.Plan)
			plannedGlobal, plannedApp := p19PlannedDoc(s, states, dataDir)
			if msg := p19CheckPlan(states, plannedApp, plannedGlobal); msg != "" {
				return msg
			}
			msg, loadErr = p19CheckSingleDoc(cfgDir, plannedGlobal, plannedApp)
			if msg != "" {
				return "planned document: " + msg
			}
			if loadErr != nil {
				return p19Fail("planned document: rejected although it was built to load, so its "+
					"fallback went unchecked: %s", loadErr)
			}
			if fb.recordLoaded(plannedApp, plannedGlobal) > 0 {
				effective = true
			}

			if effective {
				fb.effective++
			}
			return ""
		},
		p19GenSingleScenario(),
	))

	// -----------------------------------------------------------------------
	// Property 19 (e), plus (b) on the failing side: a document whose `apps`
	// key is absent or explicitly null.
	// -----------------------------------------------------------------------

	var p19LegOK, p19LegTwinRejected int

	properties.Property("an absent or null apps key synthesizes exactly one default App", prop.ForAll(
		func(s p19LegacyScenario) string {
			logs.Reset()

			global := testutil.CloneConfigMap(s.Global)
			p19SanitizeGlobalOnly(global, dataDir)
			p19SanitizePlatform(global)
			p19SanitizeDomains(global)
			p19SanitizeAdmin(global)
			p19BalanceUpload(global)
			p19EnsureValue(global, "platform", PlatformFeishu)
			p19EnsureValue(global, "mail_domain", p19ValidDomains[0])
			p19EnsureValue(global, "app_id", p19LarkAppIDs[0])
			p19EnsureValue(global, "app_secret", p19AppSecret)
			// Requirement 3.4: a top-level name is never inherited.
			global["name"] = p19GlobalName

			doc := testutil.CloneConfigMap(global)
			if s.NullApps {
				doc["apps"] = nil
			}

			path, err := p19WriteDoc(cfgDir, doc)
			if err != nil {
				return p19Fail("write config: %v", err)
			}

			cfg1, err1 := Load(path)
			cfg2, err2 := Load(path)
			if (err1 == nil) != (err2 == nil) {
				return p19Fail("two loads of the same file disagreed: first=%v, second=%v", err1, err2)
			}
			// Every reason to reject the document was repaired above, so a
			// rejection here means (e) would check nothing; (b) runs on the
			// broken twin below (F-123).
			if err1 != nil {
				return p19Fail("the repaired legacy document was rejected, so component (e) "+
					"would check nothing: %s", err1)
			}
			p19LegOK++
			if d := p19ConfigDiff(cfg1, cfg2); d != "" {
				return p19Fail("two loads of the same file differ: %s", d)
			}

			apps := cfg1.Apps()
			if len(apps) != 1 {
				return p19Fail("a legacy configuration synthesized %d Apps, want exactly 1", len(apps))
			}
			got := apps[0]
			if got.ID != DefaultAppID {
				return p19Fail("synthesized App_ID is %q, want %q", got.ID, DefaultAppID)
			}
			if _, ok := cfg1.App(DefaultAppID); !ok {
				return p19Fail("App(%q) does not find the synthesized App", DefaultAppID)
			}
			if got.Name != "" {
				return p19Fail("synthesized App inherited the top-level name %q", got.Name)
			}
			if msg := p19CheckFallback(got, map[string]any{}, global); msg != "" {
				return msg
			}

			// (b) the broken twin is rejected, with the same error text on
			// both loads.
			breakage := p19LegacyBreakages[s.Break%len(p19LegacyBreakages)]
			twin := testutil.CloneConfigMap(doc)
			breakage.apply(twin)
			twinPath, err := p19WriteDoc(cfgDir, twin)
			if err != nil {
				return p19Fail("write broken twin: %v", err)
			}
			twinCfg1, twinErr1 := Load(twinPath)
			twinCfg2, twinErr2 := Load(twinPath)
			switch {
			case twinErr1 == nil:
				return p19Fail("the broken twin (%s) was accepted", breakage.name)
			case twinErr2 == nil:
				return p19Fail("broken twin (%s): two loads of the same file disagreed: first=%v, "+
					"second=<nil>", breakage.name, twinErr1)
			case twinErr1.Error() != twinErr2.Error():
				return p19Fail("broken twin (%s): two loads produced different errors:\n first: %s\n"+
					"second: %s", breakage.name, twinErr1, twinErr2)
			case twinCfg1 != nil || twinCfg2 != nil:
				return p19Fail("broken twin (%s): a rejected configuration still returned a *Config",
					breakage.name)
			}
			p19LegTwinRejected++
			return ""
		},
		p19GenLegacyScenario(),
	))

	properties.TestingRun(t)

	// COVERAGE (requirement 2.48): floors, asserted. Each is met on every
	// passing run by construction — see p19MinEffectiveSamples and
	// p19FallbackShortfalls for why, and for the miss bounds of the fallback
	// property's per-dimension floors.
	for _, c := range []struct {
		what string
		got  int
	}{
		{"determinism: repaired documents that loaded and reached (a) and (c)", p19OK},
		{"determinism: broken twins rejected and held to (b)", p19TwinRejected},
		{"legacy: repaired documents that loaded and reached (e)", p19LegOK},
		{"legacy: broken twins rejected and held to (b)", p19LegTwinRejected},
	} {
		if c.got < p19MinEffectiveSamples {
			t.Errorf("COVERAGE %s: %d, want at least %d", c.what, c.got, p19MinEffectiveSamples)
		}
	}
	for _, msg := range p19FallbackShortfalls(fb) {
		t.Errorf("COVERAGE fallback: %s", msg)
	}

	t.Logf("COVERAGE determinism accepted=%d broken-twins-rejected=%d (floor %d each)",
		p19OK, p19TwinRejected, p19MinEffectiveSamples)
	t.Logf("COVERAGE fallback effective=%d/%d (floor %d) raw-accepted=%d raw-rejected=%d "+
		"inherited=%s both-empty=%s spellings=absent:%d,null:%d,blank:%d",
		fb.effective, fb.samples, p19MinEffectiveSamples, fb.rawAccepted, fb.rawRejected,
		p19CountList(fb.inherited, testutil.FallbackKeys), p19CountList(fb.bothEmpty, p19OptionalKeyList()),
		fb.spellings[0], fb.spellings[1], fb.spellings[2])
	t.Logf("COVERAGE legacy accepted=%d broken-twins-rejected=%d (floor %d each)",
		p19LegOK, p19LegTwinRejected, p19MinEffectiveSamples)
}

// ---------------------------------------------------------------------------
// Deterministic boundaries of Property 19 (multi-app-support-remediation 2.45)
// ---------------------------------------------------------------------------

// p19BoundaryLoads is how many times the determinism boundary loads one file.
const p19BoundaryLoads = 10

// p19BoundaryGlobal is the top-level object of every boundary document. It
// carries no field an App could fall back to, so every App value under test is
// the App's own.
func p19BoundaryGlobal(dataDir string) map[string]any {
	return map[string]any{
		"default_lang": LangEN,
		"data_dir":     dataDir,
		"mail_domain":  "mx.p19.example.com",
	}
}

// p19BoundaryApp is a fully configured apps[] element for App_ID id. k makes
// every per-App value distinct — Lark_App_ID, both domains, name, credentials,
// administrator, upload pair — so a lookup that returned another App's snapshot
// differs from the right one in every field, and no two Apps trip requirement
// 13.8's duplicate (platform, Lark_App_ID) check.
func p19BoundaryApp(id string, k int) map[string]any {
	platform := PlatformFeishu
	if k%2 == 1 {
		platform = PlatformLark
	}
	host := fmt.Sprintf("b%02d.p19.example.com", k)
	return map[string]any{
		"id":                  id,
		"name":                fmt.Sprintf("P19 boundary %02d", k),
		"platform":            platform,
		"mail_domain":         "mx." + host,
		"default_mail_domain": host,
		"app_id":              fmt.Sprintf("cli_p19b%02d", k),
		"app_secret":          fmt.Sprintf("p19-boundary-secret-%02d", k),
		"verification_token":  fmt.Sprintf("p19-boundary-vtoken-%02d", k),
		"encrypt_key":         fmt.Sprintf("p19-boundary-ekey-%02d", k),
		"admin_open_id":       fmt.Sprintf("ou_p19b%02d", k),
		"upload_url":          "https://up." + host,
		"upload_token":        fmt.Sprintf("p19-boundary-upload-%02d", k),
	}
}

// p19BoundaryDoc writes the boundary document whose apps[] holds, in this
// order, one p19BoundaryApp per entry of ids; k(id) picks each App's values.
func p19BoundaryDoc(t *testing.T, dir, dataDir string, ids []string, k func(string) int) string {
	t.Helper()
	apps := make([]map[string]any, len(ids))
	for i, id := range ids {
		apps[i] = p19BoundaryApp(id, k(id))
	}
	path, err := p19WriteDoc(dir, p19Doc(p19BoundaryGlobal(dataDir), apps))
	if err != nil {
		t.Fatalf("write boundary config: %v", err)
	}
	return path
}

// p19BoundaryValueDiff compares every field of two snapshots by value, walking
// App by reflection (snapFieldsOf) so a field added to App is compared without
// editing this test; a credential is named without either value (requirement
// 14.4). Credential identity is deliberately not compared: two Loads build two
// sets of Credentials.
func p19BoundaryValueDiff(a, b App) string {
	fa, err := snapFieldsOf(a)
	if err != nil {
		return err.Error()
	}
	fb, err := snapFieldsOf(b)
	if err != nil {
		return err.Error()
	}
	for i := range fa {
		switch {
		case fa[i].value == fb[i].value:
		case fa[i].secret:
			return fa[i].name + " differs (values withheld)"
		default:
			return fmt.Sprintf("%s: %q != %q", fa[i].name, fa[i].value, fb[i].value)
		}
	}
	return ""
}

// p19BoundaryCheckApp asserts that cfg.App(id) finds the snapshot built from
// p19BoundaryApp(id, k) — the App's own values, not a prefix sibling's — and
// that it is the same snapshot Apps() lists at position at.
func p19BoundaryCheckApp(t *testing.T, cfg *Config, id string, k, at int) {
	t.Helper()
	got, ok := cfg.App(id)
	if !ok {
		t.Errorf("App(%q) reports a configured App as unknown", id)
		return
	}
	want := p19BoundaryApp(id, k)
	for _, f := range []struct{ key, got string }{
		{"id", got.ID},
		{"name", got.Name},
		{"app_id", got.LarkAppID},
		{"mail_domain", got.MailDomain},
		{"admin_open_id", got.AdminOpenID},
	} {
		if f.got != want[f.key] {
			t.Errorf("App(%q).%s = %q, want %q (another App's snapshot?)", id, f.key, f.got, want[f.key])
		}
	}
	if got.AppSecret.Reveal() != want["app_secret"] {
		t.Errorf("App(%q).app_secret is not this App's own (values withheld)", id)
	}
	if apps := cfg.Apps(); at >= len(apps) {
		t.Errorf("Apps() has %d entries, want App %q at position %d", len(apps), id, at)
	} else if d := p19BoundaryValueDiff(apps[at], got); d != "" {
		t.Errorf("App(%q) differs from Apps()[%d]: %s", id, at, d)
	}
}

// TestAppsLoadDeterministicBoundaries holds the three boundaries of Property 19
// that its random draws reach only by chance or not at all (requirement 2.45,
// F-045), each as a named subtest with a fixed document:
//
//   - one file loaded p19BoundaryLoads (10) times yields snapshots equal field
//     by field, Global values and App index included;
//   - an apps array of exactly 64 elements — requirement 1.1's maximum —
//     loads into 64 Apps in strict App_ID byte order with no id twice, while
//     the same 64 with one id repeated, and 65 distinct ones, are rejected;
//   - the prefix pair "a" / "ab", written in either order, yields
//     AppIDs() = [a ab] and App() finds each App's own snapshot, never its
//     prefix sibling's, and nothing for "", "b", "abc", "A" or " a".
//
// Validates: Requirements 2.45, 3.30
func TestAppsLoadDeterministicBoundaries(t *testing.T) {
	t.Run("ten loads of one file are equal field by field", func(t *testing.T) {
		dir, dataDir := t.TempDir(), t.TempDir()
		// Written out of byte order, with one-byte ids and two prefix chains.
		ids := []string{"team-a", "a", "z", "ab", "team", "0", "a-", "_"}
		index := map[string]int{}
		for k, id := range ids {
			index[id] = k
		}
		path := p19BoundaryDoc(t, dir, dataDir, ids, func(id string) int { return index[id] })

		first, err := Load(path)
		if err != nil {
			t.Fatalf("Load #1 = %v, want success", err)
		}
		if got := len(first.Apps()); got != len(ids) {
			t.Fatalf("Load #1 has %d Apps, want %d", got, len(ids))
		}
		if msg := p19CheckOrder(first); msg != "" {
			t.Fatalf("Load #1: %s", msg)
		}
		for _, app := range first.Apps() {
			snapRequireEveryFieldSet(t, app)
		}
		for n := 2; n <= p19BoundaryLoads; n++ {
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load #%d = %v, want success like load #1", n, err)
			}
			if d := p19ConfigDiff(first, cfg); d != "" {
				t.Errorf("Load #%d differs from load #1: %s", n, d)
			}
			if !slices.Equal(cfg.AppIDs(), first.AppIDs()) {
				t.Errorf("Load #%d AppIDs() = %q, want %q as in load #1", n, cfg.AppIDs(), first.AppIDs())
			}
			for i, app := range first.Apps() {
				if d := p19BoundaryValueDiff(app, cfg.Apps()[i]); d != "" {
					t.Errorf("Load #%d Apps()[%d] (%s) differs from load #1: %s", n, i, app.ID, d)
				}
				again, ok := cfg.App(app.ID)
				if !ok {
					t.Errorf("Load #%d: App(%q) is unknown", n, app.ID)
				} else if d := p19BoundaryValueDiff(app, again); d != "" {
					t.Errorf("Load #%d App(%q) differs from load #1: %s", n, app.ID, d)
				}
			}
		}
	})

	t.Run("exactly 64 apps load sorted with no id twice", func(t *testing.T) {
		dir, dataDir := t.TempDir(), t.TempDir()
		// One-byte ids, prefix chains, the byte-order corners of AppIDCharset
		// ('-' < '0' < '_' < 'a') and a 64-byte id, filled up to the maximum.
		ids := []string{
			"a", "ab", "abc", "b", "ba", "0", "00", "-", "_", "a-", "a_",
			"team", "team-a", "team-b", "team_a", strings.Repeat("z", maxAppIDLen),
		}
		for k := 0; len(ids) < maxApps; k++ {
			ids = append(ids, fmt.Sprintf("n%02d", k))
		}
		if len(ids) != 64 || maxApps != 64 {
			t.Fatalf("fixture has %d ids for a maximum of %d, want exactly 64 for both", len(ids), maxApps)
		}
		index := map[string]int{}
		for k, id := range ids {
			index[id] = k
		}
		k := func(id string) int { return index[id] }
		// Written in a fixed scrambled order, so the order can only come from
		// the loader's sort.
		written := make([]string, len(ids))
		for i, j := range rand.New(rand.NewSource(64)).Perm(len(ids)) {
			written[i] = ids[j]
		}

		cfg, err := Load(p19BoundaryDoc(t, dir, dataDir, written, k))
		if err != nil {
			t.Fatalf("Load of %d apps = %v, want success: 64 is the maximum, not past it", len(written), err)
		}
		want := slices.Sorted(slices.Values(ids))
		if got := cfg.AppIDs(); !slices.Equal(got, want) {
			t.Fatalf("AppIDs() = %q, want the 64 App_IDs in byte order %q", got, want)
		}
		if msg := p19CheckOrder(cfg); msg != "" {
			t.Fatal(msg)
		}
		for at, id := range want {
			p19BoundaryCheckApp(t, cfg, id, k(id), at)
		}

		// Duplicates are rejected, not folded: the same 64 elements with the
		// last one's id replaced by the first one's.
		dup := slices.Clone(written)
		dup[len(dup)-1] = dup[0]
		cfgDup, err := Load(p19BoundaryDocDup(t, dir, dataDir, written, dup, k))
		if err == nil || cfgDup != nil {
			t.Fatalf("Load of 64 apps with App_ID %q twice = (%v, %v), want a rejection and no *Config",
				dup[0], cfgDup, err)
		}
		if want := fmt.Sprintf("duplicate App id %q at apps indexes ", dup[0]); !strings.Contains(err.Error(), want) {
			t.Errorf("Load of 64 apps with App_ID %q twice: error %q, want it to report %q",
				dup[0], err, want)
		}

		// One past the maximum is rejected.
		over := append(slices.Clone(written), "n99")
		index["n99"] = len(ids)
		cfgOver, err := Load(p19BoundaryDoc(t, dir, dataDir, over, k))
		if err == nil || cfgOver != nil {
			t.Fatalf("Load of %d apps = (%v, %v), want a rejection and no *Config", len(over), cfgOver, err)
		}
		if want := fmt.Sprintf("got %d", len(over)); !strings.Contains(err.Error(), want) {
			t.Errorf("Load of %d apps: error %q, want it to report %q", len(over), err, want)
		}
	})

	t.Run(`prefix pair "a" and "ab"`, func(t *testing.T) {
		dir, dataDir := t.TempDir(), t.TempDir()
		index := map[string]int{"a": 0, "ab": 1}
		k := func(id string) int { return index[id] }

		var loaded []*Config
		for _, order := range [][]string{{"ab", "a"}, {"a", "ab"}} {
			cfg, err := Load(p19BoundaryDoc(t, dir, dataDir, order, k))
			if err != nil {
				t.Fatalf("Load with apps written as %q = %v, want success", order, err)
			}
			if got, want := cfg.AppIDs(), []string{"a", "ab"}; !slices.Equal(got, want) {
				t.Errorf("apps written as %q: AppIDs() = %q, want %q", order, got, want)
			}
			if msg := p19CheckOrder(cfg); msg != "" {
				t.Errorf("apps written as %q: %s", order, msg)
			}
			p19BoundaryCheckApp(t, cfg, "a", 0, 0)
			p19BoundaryCheckApp(t, cfg, "ab", 1, 1)
			for _, miss := range []string{"", "b", "abc", "A", " a"} {
				if got, ok := cfg.App(miss); ok || got != (App{}) {
					t.Errorf("apps written as %q: App(%q) = (%+v, %v), want the zero App and false",
						order, miss, got, ok)
				}
			}
			loaded = append(loaded, cfg)
		}
		if d := p19ConfigDiff(loaded[0], loaded[1]); d != "" {
			t.Errorf("the two writing orders load differently: %s", d)
		}
	})
}

// p19BoundaryDocDup is p19BoundaryDoc for a document whose ids repeat one App_ID:
// element i takes its values from written[i] (so the two elements sharing an id
// still differ in every other field, Lark_App_ID included) and its id from
// ids[i].
func p19BoundaryDocDup(t *testing.T, dir, dataDir string, written, ids []string, k func(string) int) string {
	t.Helper()
	apps := make([]map[string]any, len(written))
	for i := range written {
		apps[i] = p19BoundaryApp(written[i], k(written[i]))
		apps[i]["id"] = ids[i]
	}
	path, err := p19WriteDoc(dir, p19Doc(p19BoundaryGlobal(dataDir), apps))
	if err != nil {
		t.Fatalf("write boundary config: %v", err)
	}
	return path
}
