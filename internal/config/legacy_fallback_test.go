package config

// Task 4.7 / requirement 15.2: the legacy single-App compatibility shim and its
// deprecation warnings, exercised end to end through the public Load(path).
//
// Everything here goes through a real temp-dir JSON file rather than calling
// parseApps/applyFallback directly, because the properties under test are
// pipeline-order properties (requirement 3.9): "apps absent" only means
// "synthesize" at step S3, and "field empty on both sides stays empty" is only
// observable once validation (S6) and snapshot building (S7) have run.
//
// Package-level identifiers in this file are all prefixed `lf` (legacy
// fallback) so they cannot collide with the helpers of the sibling test files
// in this same package.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/testutil"
)

// The Global_Config values every case below inherits from. They are long and
// high-entropy on purpose: requirement 3.6 forbids the deprecation warning from
// printing a field *value*, and testutil.AssertNoSecretSubstring judges that by
// searching every 8-byte window, which only works when the values cannot occur
// in the message text by accident.
//
// Bugfix 2.43 fixes their shape, and TestLegacySampleWindowsAreDisjoint checks
// it: the nine samples other than platform fall into four classes — domain,
// URL, identifier, credential — no 8-byte window of a sample occurs in a sample
// of another class, and every sample is at least testutil.MinSecretLen (32)
// bytes long. The three non-credential classes each embed their own 8-byte
// landmark: as a DNS label in the two domains and in the upload URL's host, so
// they stay a valid domain and a valid URL, and right after the "cli_" / "ou_"
// prefix in the two identifiers, so admin_open_id still starts with "ou_"
// (requirement 2.6). The domains end in ".invalid" and the URL's host in
// ".test": both are reserved TLDs, and ".invalid" is itself an 8-byte window,
// which before 2.43 sat in both domains and the URL alike (and four samples
// were only 17..23 bytes long).
//
// lfGlobalPlatform is the one exception. platform is a closed enum ("feishu"
// or "lark", compared case-sensitively — requirement 2.13), so it can carry
// neither a landmark nor padding. It stays in every scan: AssertNoSecretSubstring
// searches a value shorter than a window as one piece, and the self-check keeps
// that piece out of every classified sample instead.
const (
	lfDomainLandmark     = "lfdomn01"
	lfURLLandmark        = "lfurlp02"
	lfIdentifierLandmark = "lfidnt03"
)

const (
	lfGlobalPlatform          = "feishu"
	lfGlobalMailDomain        = lfDomainLandmark + ".legacy-mx-7kw2p9zt.invalid"
	lfGlobalDefaultMailDomain = lfDomainLandmark + ".legacy-parent-3hv6r1.invalid"
	lfGlobalLarkAppID         = "cli_" + lfIdentifierLandmark + "_9f3b7d21ac8e40557c16"
	lfGlobalAppSecret         = "sk-Qz7Kx2Rm9Tv4Lp8Wb6Nh1Yd5Cg3Jf0"
	lfGlobalVerifyToken       = "vt-Jm4Qs8Ct2Xz6Rf9Bn3Lw7Hk1Pv5Dq0"
	lfGlobalEncryptKey        = "ek-Zt6Nw3Hq9Ds1Lb8Rk5Xy2Mc7Fj4Gp0"
	lfGlobalAdminOpenID       = "ou_" + lfIdentifierLandmark + "_7b41c9ed52fa08d63e1f"
	lfGlobalUploadURL         = "https://" + lfURLLandmark + ".global-drop-8ms4.test/html"
	lfGlobalUploadToken       = "ut-Kd8Rp2Vn6Zs4Lq1Wh9Bx3Ty7Mg5Ha0"
)

// Substrings identifying the three log lines this file asserts on. They are kept
// short so an editorial change to the surrounding prose does not break the test,
// while still being unique to their line.
const (
	lfSynthesisMarker = "was synthesized"
	lfFallbackMarker  = "were filled from the deprecated"
	lfIgnoredMarker   = "belong to Global_Config only"

	// lfShimNote is the fixed fragment of requirement 3.5's note that the
	// fallback is a temporary compatibility capability (「该回退为临时兼容能力」),
	// copied verbatim from logFallbackWarnings' format string in apps_parse.go
	// ("that per-field fallback is a temporary compatibility shim and will be
	// removed"). Bugfix 2.16 asserts it on every per-App deprecation warning, so
	// the note cannot be edited away while the field list and the order survive.
	lfShimNote = "fallback is a temporary compatibility shim"
)

// lfFallbackKeys is the fallback-eligible key set of requirements 3.2/3.3, in
// the order fallbackFields lists them — which is also the order the warning
// prints, so the expectations below can be written in this order.
var lfFallbackKeys = []string{
	"app_secret",
	"verification_token",
	"encrypt_key",
	"admin_open_id",
	"upload_url",
	"upload_token",
	"platform",
	"mail_domain",
	"default_mail_domain",
	"app_id",
}

// lfGlobalBase returns a Global_Config carrying all ten fallback-eligible
// fields, so any App field left empty has somewhere to fall back from.
func lfGlobalBase() map[string]any {
	return map[string]any{
		"default_lang":        "en",
		"platform":            lfGlobalPlatform,
		"mail_domain":         lfGlobalMailDomain,
		"default_mail_domain": lfGlobalDefaultMailDomain,
		"app_id":              lfGlobalLarkAppID,
		"app_secret":          lfGlobalAppSecret,
		"verification_token":  lfGlobalVerifyToken,
		"encrypt_key":         lfGlobalEncryptKey,
		"admin_open_id":       lfGlobalAdminOpenID,
		"upload_url":          lfGlobalUploadURL,
		"upload_token":        lfGlobalUploadToken,
	}
}

// lfCredentialKeys are the four credential keys of requirement 14.4, in the
// order drawCredentials hands its samples out (AppSecret, VerificationToken,
// EncryptKey, UploadToken — the order appWithCredentials assigns them in).
var lfCredentialKeys = [4]string{"app_secret", "verification_token", "encrypt_key", "upload_token"}

// lfGlobalWithCredentials returns lfGlobalBase with its four credential fields
// replaced by secrets, which must come from testutil.GenSecret (bugfix 2.25):
// only a generated credential — 32..64 bytes over an alphabet disjoint from the
// other samples' — makes "no 8-byte window of it occurs in the line" a judgement
// that cannot pass or fail by accident. The six non-credential fields keep their
// lfGlobal* values.
func lfGlobalWithCredentials(secrets [4]string) map[string]any {
	raw := lfGlobalBase()
	for i, key := range lfCredentialKeys {
		raw[key] = secrets[i]
	}
	return raw
}

// lfFieldValues returns the string values raw holds for keys, in keys order —
// the sample list a window scan is handed.
func lfFieldValues(t *testing.T, raw map[string]any, keys []string) []string {
	t.Helper()
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		v, ok := raw[key].(string)
		if !ok || v == "" {
			t.Fatalf("fixture: %s must be a non-empty string to be scanned for, got %v", key, raw[key])
		}
		out = append(out, v)
	}
	return out
}

// lfSamples groups the values a window scan in this file is handed by bugfix
// 2.43's four classes. platform belongs to none of them (see the lfGlobal*
// comment).
type lfSamples struct {
	domain, url, identifier, credential []string
}

// lfGlobalSamples returns the nine lfGlobal* samples other than platform, by
// class.
func lfGlobalSamples() lfSamples {
	return lfSamples{
		domain:     []string{lfGlobalMailDomain, lfGlobalDefaultMailDomain},
		url:        []string{lfGlobalUploadURL},
		identifier: []string{lfGlobalLarkAppID, lfGlobalAdminOpenID},
		credential: []string{lfGlobalAppSecret, lfGlobalVerifyToken, lfGlobalEncryptKey, lfGlobalUploadToken},
	}
}

// lfSampleClass is one of bugfix 2.43's classes: its samples and the 8-byte
// landmark each of them embeds. The credential class has no landmark ("") —
// its members are independent high-entropy strings with no structure to share.
type lfSampleClass struct {
	name     string
	landmark string
	samples  []string
}

func (s lfSamples) classes() []lfSampleClass {
	return []lfSampleClass{
		{name: "domain", landmark: lfDomainLandmark, samples: s.domain},
		{name: "url", landmark: lfURLLandmark, samples: s.url},
		{name: "identifier", landmark: lfIdentifierLandmark, samples: s.identifier},
		{name: "credential", samples: s.credential},
	}
}

// lfWindows returns the set of credentialWindow-byte substrings of s: the
// windows testutil.AssertNoSecretSubstring searches an output for.
func lfWindows(s string) map[string]bool {
	out := make(map[string]bool, len(s))
	for i := 0; i+credentialWindow <= len(s); i++ {
		out[s[i:i+credentialWindow]] = true
	}
	return out
}

// lfAssertSampleClasses is bugfix 2.43's self-check over s, and returns every
// sample of s in class order — the list the caller's window scan is to be
// handed, so nothing can be scanned without having been checked. It asserts:
//
//   - every class is non-empty, and every sample is at least
//     testutil.MinSecretLen bytes long, which also makes each sample's window
//     set non-empty — the pairwise check below can never compare empty sets;
//   - every sample of a landmarked class contains that class's 8-byte landmark;
//   - no sample contains lfGlobalPlatform, the short unclassified sample a scan
//     searches as one piece;
//   - for every pair of classes, the union of the first's 8-byte windows and
//     the union of the second's are disjoint. Sharing within a class is
//     allowed — the landmark is shared by construction.
func lfAssertSampleClasses(t *testing.T, s lfSamples) []string {
	t.Helper()
	classes := s.classes()
	windows := make([]map[string]bool, len(classes))
	var all []string
	for i, c := range classes {
		if len(c.samples) == 0 {
			t.Fatalf("sample class %s is empty: the pairwise window check would pass vacuously", c.name)
		}
		if c.landmark != "" && len(c.landmark) != credentialWindow {
			t.Fatalf("%s landmark %q is %d bytes, want exactly one %d-byte window",
				c.name, c.landmark, len(c.landmark), credentialWindow)
		}
		windows[i] = make(map[string]bool)
		for _, v := range c.samples {
			if len(v) < testutil.MinSecretLen {
				t.Errorf("%s sample %q is %d bytes, want at least %d (bugfix 2.43)",
					c.name, v, len(v), testutil.MinSecretLen)
			}
			if c.landmark != "" && !strings.Contains(v, c.landmark) {
				t.Errorf("%s sample %q lacks the class landmark %q (bugfix 2.43)", c.name, v, c.landmark)
			}
			if strings.Contains(v, lfGlobalPlatform) {
				t.Errorf("%s sample %q contains the platform sample %q, which a scan searches as one piece",
					c.name, v, lfGlobalPlatform)
			}
			for w := range lfWindows(v) {
				windows[i][w] = true
			}
			all = append(all, v)
		}
	}
	for i := range classes {
		for j := i + 1; j < len(classes); j++ {
			var shared []string
			for w := range windows[i] {
				if windows[j][w] {
					shared = append(shared, w)
				}
			}
			if len(shared) != 0 {
				sort.Strings(shared)
				t.Errorf("%s and %s samples share %d %d-byte window(s) %q, want none (bugfix 2.43): "+
					"a hit on one of them could not say which class leaked",
					classes[i].name, classes[j].name, len(shared), credentialWindow, shared)
			}
		}
	}
	return all
}

// lfWriteConfig marshals raw into <t.TempDir()>/config.json and points data_dir
// at that same directory, so step S10's MkdirAll/write probe succeeds without
// touching the working tree.
//
// The map (rather than a struct) is what lets a case distinguish "key absent"
// from "key present with a JSON null" — the two shapes requirement 3.1 treats
// alike and requirement 2.8 treats differently from an empty array.
func lfWriteConfig(t *testing.T, raw map[string]any) string {
	t.Helper()

	dir := t.TempDir()
	if _, ok := raw["data_dir"]; !ok {
		raw["data_dir"] = dir
	}

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		t.Fatalf("marshal test config: %v", err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write test config: %v", err)
	}
	return path
}

// lfLoad writes raw to disk and loads it through the public entry point.
func lfLoad(t *testing.T, raw map[string]any) (*Config, error) {
	t.Helper()
	return Load(lfWriteConfig(t, raw))
}

// lfLinesContaining returns the captured log lines carrying marker. Filtering is
// done per line (not per entry) because ParseLogFields only ever looks at one
// line.
func lfLinesContaining(buf *testutil.LogBuffer, marker string) []string {
	var out []string
	for _, line := range buf.Lines() {
		if strings.Contains(line, marker) {
			out = append(out, line)
		}
	}
	return out
}

// lfAssertStrictLine asserts that ParseLogFieldsStrict reports no anomaly on
// line: no bare value ends in punctuation glued on from the message, every
// key=value token has an identifier-shaped key, and no key repeats. Finding
// F-094 is why this is checked on every line this file reads: before it was
// fixed, each of the three internal/config warnings carried one
// LogAnomalyGluedValue — the clause colon after `app=%s` (synthesis),
// `fields=[%s]` (fallback) and `ignored_fields=[%s]` (Global_Config-only keys).
func lfAssertStrictLine(t *testing.T, line string) {
	t.Helper()
	if _, anomalies := testutil.ParseLogFieldsStrict(line); len(anomalies) != 0 {
		t.Errorf("log line has %d field anomalies %v, want 0: %q", len(anomalies), anomalies, line)
	}
}

// lfLogAppID returns the App_ID a config warning line is attributed to, for an
// *equality* comparison — never a substring search, which a one-byte App_ID
// would make meaningless (requirement 15.26). The line must carry exactly one
// `app` key and parse with zero ParseLogFieldsStrict anomalies, and the value is
// returned exactly as ParseLogFields reads it, nothing trimmed. That covers all
// three shapes read here: the synthesis line `app=default apps is absent …`
// (bugfix 2.15) and the two per-App warnings `app=<id> apps_index=<n> …`, which
// for a named App go on with ` app_name="<name>"` (Finding F-147, judged by
// lfAssertAppName).
func lfLogAppID(t *testing.T, line string) string {
	t.Helper()
	if n := len(testutil.ParseLogFieldsMulti(line)["app"]); n != 1 {
		t.Fatalf("log line carries %d app= fields, want exactly 1: %q", n, line)
	}
	lfAssertStrictLine(t, line)
	return testutil.ParseLogFields(line)["app"]
}

// lfAssertAppName asserts the app_name field of a config warning line
// (requirements 14.8, 14.9; Finding F-147). want is the App's name after
// trimming — the value its snapshot's App.Name holds and App.LogTag() prints.
// A non-empty want must come back as exactly one app_name field equal to it; an
// empty one means the App has no name, and then the line must carry no app_name
// key at all, not an empty placeholder (requirement 3.17). The `app` field is
// lfLogAppID's to judge.
func lfAssertAppName(t *testing.T, line, want string) {
	t.Helper()
	names := testutil.ParseLogFieldsMulti(line)["app_name"]
	if want == "" {
		if len(names) != 0 {
			t.Errorf("log line of an App without a name carries app_name %q, want the key "+
				"omitted entirely (requirement 14.9): %q", names, line)
		}
		return
	}
	if len(names) != 1 || names[0] != want {
		t.Errorf("log line carries app_name %q, want exactly one value %q (requirement 14.8): %q",
			names, want, line)
	}
}

// lfAssertShimNote asserts that a per-App deprecation warning carries
// requirement 3.5's temporary-compatibility note (bugfix 2.16).
func lfAssertShimNote(t *testing.T, line string) {
	t.Helper()
	if !strings.Contains(line, lfShimNote) {
		t.Errorf("deprecation warning lacks the temporary-compatibility note %q (requirement 3.5): %q",
			lfShimNote, line)
	}
}

// lfAppFields returns app's ten fallback-eligible fields keyed by their JSON
// names: the ten requirement 3.1 lists and fallbackFields walks. `id` and `name`
// are not among them — they never fall back (requirement 3.4) — so they are not
// part of the "ten fields" bugfix 2.16 compares.
func lfAppFields(app App) map[string]string {
	return map[string]string{
		"app_secret":          app.AppSecret.Reveal(),
		"verification_token":  app.VerificationToken.Reveal(),
		"encrypt_key":         app.EncryptKey.Reveal(),
		"admin_open_id":       app.AdminOpenID,
		"upload_url":          app.UploadURL,
		"upload_token":        app.UploadToken.Reveal(),
		"platform":            app.Platform,
		"mail_domain":         app.MailDomain,
		"default_mail_domain": app.DefaultMailDomain,
		"app_id":              app.LarkAppID,
	}
}

// lfAssertFieldsEqualInput asserts that each of the ten fallback-eligible fields
// of app equals, byte for byte, the value the apps[] entry wrote for it (bugfix
// 2.16). The fixture guard comes first: entry must assign all ten, each to a
// non-empty value different from the Global_Config one, or "equal to the input"
// could equally be explained by a fallback and the assertion would prove nothing.
// The values must also be in normalized form (trimmed, lowercase ASCII domains),
// since what is compared is the post-load snapshot.
func lfAssertFieldsEqualInput(t *testing.T, app App, entry map[string]any) {
	t.Helper()
	global := lfGlobalBase()
	got := lfAppFields(app)
	for _, key := range lfFallbackKeys {
		in, ok := entry[key].(string)
		if !ok || in == "" {
			t.Fatalf("fixture: apps[] entry %q must assign %s explicitly, got %v", app.ID, key, entry[key])
		}
		if in == global[key] {
			t.Fatalf("fixture: apps[] entry %q assigns %s = %q, the Global_Config value, so the "+
				"comparison could not tell a kept field from an inherited one", app.ID, key, in)
		}
		if got[key] != in {
			t.Errorf("App %q: %s = %q after Load, want the explicitly assigned input %q: a field "+
				"the App set itself must never be overwritten", app.ID, key, got[key], in)
		}
	}
}

// lfListField returns the names listed in line's `<key>=[a,b,...]` field: the
// fallback warning's `fields=[...]` and the Global_Config-only warning's
// `ignored_fields=[...]`. The line must parse with zero ParseLogFieldsStrict
// anomalies, and the parsed value must be exactly one bracketed, comma-separated
// list — only that one pair of brackets is removed, nothing is trimmed off the
// end (before F-094 was fixed both values arrived as `[...]:`).
func lfListField(t *testing.T, line, key string) []string {
	t.Helper()
	lfAssertStrictLine(t, line)
	value, ok := testutil.ParseLogFields(line)[key]
	if !ok {
		t.Fatalf("warning carries no %s= field: %q", key, line)
	}
	if len(value) < 2 || value[0] != '[' || value[len(value)-1] != ']' {
		t.Fatalf("%s = %q, want exactly one bracketed list [a,b,...]: %q", key, value, line)
	}
	if inner := value[1 : len(value)-1]; inner != "" {
		return strings.Split(inner, ",")
	}
	return nil
}

// lfFallbackFields returns the field-name list a deprecation warning printed,
// i.e. the contents of its `fields=[...]` field.
func lfFallbackFields(t *testing.T, line string) []string {
	t.Helper()
	return lfListField(t, line, "fields")
}

// lfAssertStrings compares two string slices element by element, naming the
// position of the first difference.
func lfAssertStrings(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v (len %d), want %v (len %d)", what, got, len(got), want, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s[%d] = %q, want %q (full: %v)", what, i, got[i], want[i], got)
		}
	}
}

// lfAssertInheritedGlobals asserts that every one of the ten fallback-eligible
// fields of app holds, byte for byte, the value global — the Global_Config map
// that was written to disk — carries for it (requirements 3.1, 3.2, 3.3); the
// four credentials are read through Credential.Reveal. Each expected value must
// be a non-empty string, or an App that inherited nothing could match an empty
// expectation. The two domains are compared against their normalized form,
// which for the lowercase ASCII names used here is the input itself.
func lfAssertInheritedGlobals(t *testing.T, app App, global map[string]any) {
	t.Helper()
	got := lfAppFields(app)
	for i, want := range lfFieldValues(t, global, lfFallbackKeys) {
		key := lfFallbackKeys[i]
		if got[key] != want {
			t.Errorf("App %s = %q, want the Global_Config value %q", key, got[key], want)
		}
	}
}

// TestLegacySynthesisFromTopLevelFields covers requirements 3.1, 3.5 and 3.7
// (bugfix 2.15): an absent `apps` key and an explicit `apps: null` both produce
// exactly one App whose App_ID is DefaultAppID, built field by field from the
// deprecated top-level fields, announced by exactly one synthesis line and
// exactly one per-App deprecation warning, both attributed to DefaultAppID.
//
// DefaultAppID matters beyond naming: it is the owner the migrator stamps onto
// every pre-existing row (requirement 5.4), so it is what lets a legacy
// deployment keep its data.
//
// Bugfix 2.25 adds the credential-leak judgement (requirement 14.4 / 3.22): the
// four Global_Config credentials are testutil.GenSecret samples, which the
// synthesized App must inherit byte for byte — so they demonstrably passed
// through the code path that writes the lines — and no 8-byte window of any of
// them may occur in what Load logged. Three surfaces are scanned, each after the
// guard proving it is there:
//
//   - the synthesis line (2.25), for the four credentials;
//   - the per-App deprecation warning, for all ten inherited values, since
//     requirement 3.6 lets it name fields but print no value, not even a
//     fragment;
//   - the whole captured output of the Load, for the four credentials only
//     (3.22 covers every log line; the other lines may print domains).
func TestLegacySynthesisFromTopLevelFields(t *testing.T) {
	// No t.Parallel anywhere in this file: CaptureLogs redirects the process-wide
	// standard logger.
	cases := []struct {
		name  string
		shape func(raw map[string]any) // how the apps key is written
	}{
		{
			name:  "apps key absent",
			shape: func(map[string]any) {},
		},
		{
			name:  "apps is JSON null",
			shape: func(raw map[string]any) { raw["apps"] = nil },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// drawCredentials seeds GenSecret's RNG with credentialSeed and takes
			// four consecutive draws, which land on pairwise-disjoint alphabets.
			secrets := drawCredentials(t)
			global := lfGlobalWithCredentials(secrets)
			tc.shape(global)

			buf := testutil.CaptureLogs(t)

			cfg, err := lfLoad(t, global)
			if err != nil {
				t.Fatalf("Load() = error %v, want a synthesized legacy App", err)
			}

			apps := cfg.Apps()
			if len(apps) != 1 {
				t.Fatalf("len(cfg.Apps()) = %d, want exactly 1 synthesized App", len(apps))
			}
			if apps[0].ID != DefaultAppID {
				t.Errorf("cfg.Apps()[0].ID = %q, want DefaultAppID %q", apps[0].ID, DefaultAppID)
			}
			if _, ok := cfg.App(DefaultAppID); !ok {
				t.Errorf("cfg.App(%q) not found: the synthesized App must be reachable by id", DefaultAppID)
			}
			// Also the anti-vacuity half of the scans below: the four GenSecret
			// samples reached the synthesized App's snapshot, so a clean scan
			// cannot be explained by the credentials never entering the pipeline.
			lfAssertInheritedGlobals(t, apps[0], global)

			// Bugfix 2.15 / requirement 3.7: exactly one synthesis line, attributed
			// to DefaultAppID by ParseLogFields, with zero strict-parse anomalies
			// on the whole line (F-094 removed the colon glued to app=). The count
			// is also bugfix 2.25's anti-vacuity guard: the window scan below runs
			// only once the line was captured (>= 1), so it can never pass over an
			// empty surface.
			lines := lfLinesContaining(buf, lfSynthesisMarker)
			if len(lines) != 1 {
				t.Fatalf("synthesis log lines = %d, want exactly 1; captured:\n%s",
					len(lines), buf.Output())
			}
			// Bugfix 2.25 / requirement 14.4: the synthesis line carries no 8-byte
			// window of any of the four credentials it was synthesized from.
			testutil.AssertNoSecretSubstring(t, lines[0], secrets[:]...)
			if got := lfLogAppID(t, lines[0]); got != DefaultAppID {
				t.Errorf("synthesis line app = %q, want %q (line: %q)", got, DefaultAppID, lines[0])
			}
			// Requirement 14.9: the synthesized App has no name, so neither this
			// line nor its deprecation warning below carries an app_name key.
			lfAssertAppName(t, lines[0], "")
			// Requirement 3.7 also wants the Default_App_ID value in the line; its
			// %q-delimited App_ID= field carries it and parses with no glue.
			if got := testutil.ParseLogFields(lines[0])["App_ID"]; got != DefaultAppID {
				t.Errorf("synthesis line App_ID = %q, want %q (line: %q)", got, DefaultAppID, lines[0])
			}
			if lvl := testutil.LogLineLevel(lines[0]); lvl != testutil.LogLevelWarning {
				t.Errorf("synthesis line level = %s, want warning: the legacy format is deprecated", lvl)
			}

			// Requirement 3.5 via 3.1: the synthesized App inherited all ten
			// fields, so it also gets exactly one per-App deprecation warning —
			// attributed to DefaultAppID, listing the ten names, carrying the
			// temporary-compatibility note.
			deprecations := lfLinesContaining(buf, lfFallbackMarker)
			if len(deprecations) != 1 {
				t.Fatalf("fallback deprecation warnings = %d, want exactly 1; captured:\n%s",
					len(deprecations), buf.Output())
			}
			// Requirement 3.6: the warning names the ten inherited fields but prints
			// none of their values — the four credentials and the six others alike.
			testutil.AssertNoSecretSubstring(t, deprecations[0], lfFieldValues(t, global, lfFallbackKeys)...)
			if got := lfLogAppID(t, deprecations[0]); got != DefaultAppID {
				t.Errorf("fallback warning app = %q, want %q (line: %q)", got, DefaultAppID, deprecations[0])
			}
			lfAssertAppName(t, deprecations[0], "")
			lfAssertStrings(t, "inherited field names", lfFallbackFields(t, deprecations[0]), lfFallbackKeys)
			lfAssertShimNote(t, deprecations[0])
			if lvl := testutil.LogLineLevel(deprecations[0]); lvl != testutil.LogLevelWarning {
				t.Errorf("fallback warning level = %s, want warning (line: %q)", lvl, deprecations[0])
			}

			// Requirement 3.22: no line of the whole Load carries a credential
			// window. The two guards above prove this surface holds at least the
			// synthesis line and the deprecation warning.
			testutil.AssertNoSecretSubstring(t, buf.Output(), secrets[:]...)
		})
	}
}

// TestLegacySynthesisNotTriggeredByAppsArray guards the other side of
// requirement 3.1: a present, non-empty `apps` array must never synthesize an
// App or claim to have done so.
func TestLegacySynthesisNotTriggeredByAppsArray(t *testing.T) {
	buf := testutil.CaptureLogs(t)

	raw := lfGlobalBase()
	raw["apps"] = []any{map[string]any{"id": "team-a"}}

	cfg, err := lfLoad(t, raw)
	if err != nil {
		t.Fatalf("Load() = error %v, want success", err)
	}
	if ids := cfg.AppIDs(); len(ids) != 1 || ids[0] != "team-a" {
		t.Fatalf("cfg.AppIDs() = %v, want [team-a]", ids)
	}
	if lines := lfLinesContaining(buf, lfSynthesisMarker); len(lines) != 0 {
		t.Errorf("synthesis log lines = %d, want 0 when apps is present; got:\n%s",
			len(lines), strings.Join(lines, "\n"))
	}
}

// TestLegacyIgnoredGlobalOnlyKeysWarningParsesStrictly holds requirement 1.11's
// warning to the same strict parse as the synthesis and fallback lines (F-094):
// Global_Config-only keys written inside an apps[] entry produce exactly one
// WARNING line for that App, attributed to it by exactly one `app` field and
// naming the ignored keys in its `ignored_fields=[...]` field in globalOnlyKeys
// order, with zero ParseLogFieldsStrict anomalies on the line. The sibling "ab"
// (which "a" is a prefix of) writes no such key and must get no line.
//
// It runs with "a" unnamed, named, and named with whitespace only (requirements
// 14.8, 14.9; Finding F-147). This warning is emitted at step S3, before
// applyFallback trims `name`, so the named run writes the name padded and the
// line must still carry exactly the trimmed name the snapshot holds, while the
// unnamed and the blank runs — the blank name trims to "", i.e. no name — must
// carry no app_name key at all.
//
// The two keys are harmless ones on purpose: were the value ever applied instead
// of ignored, neither could point step S10 at a real directory.
func TestLegacyIgnoredGlobalOnlyKeysWarningParsesStrictly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		appName  any    // apps[] "name" of App "a" as written; nil leaves the key out
		wantName string // the app_name the warning must carry; "" = no app_name key
	}{
		{name: "unnamed App", appName: nil, wantName: ""},
		{name: "named App, name padded", appName: "  Team A  ", wantName: "Team A"},
		{name: "name is whitespace only", appName: " \t ", wantName: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := testutil.CaptureLogs(t)

			entry := map[string]any{
				"id":     "a",
				"app_id": "cli_a0f1e2d3c4b5a697",
				// Written out of globalOnlyKeys order: the warning must reorder them.
				"max_recipients": 7,
				"default_lang":   LangEN,
			}
			if tc.appName != nil {
				entry["name"] = tc.appName
			}
			raw := lfGlobalBase()
			raw["apps"] = []any{
				// Each App owns a distinct app_id (requirement 13.8); everything else
				// is inherited, which is irrelevant here — the fallback warnings carry
				// a different marker.
				map[string]any{"id": "ab", "app_id": "cli_ab0f1e2d3c4b5a69"},
				entry,
			}

			cfg, err := lfLoad(t, raw)
			if err != nil {
				t.Fatalf("Load() = error %v, want success: Global_Config-only keys inside apps[] are ignored", err)
			}
			lfAssertStrings(t, "cfg.AppIDs()", cfg.AppIDs(), []string{"a", "ab"})
			if app, ok := cfg.App("a"); !ok || app.Name != tc.wantName {
				t.Fatalf("fixture: cfg.App(%q) = %v (found %v), want Name %q", "a", app, ok, tc.wantName)
			}

			lines := lfLinesContaining(buf, lfIgnoredMarker)
			if len(lines) != 1 {
				t.Fatalf("Global_Config-only key warnings = %d, want exactly 1 (for app a); captured:\n%s",
					len(lines), buf.Output())
			}
			if got := lfLogAppID(t, lines[0]); got != "a" {
				t.Errorf("ignored-keys warning app = %q, want %q (line: %q)", got, "a", lines[0])
			}
			lfAssertAppName(t, lines[0], tc.wantName)
			lfAssertStrings(t, "ignored key names", lfListField(t, lines[0], "ignored_fields"),
				[]string{"default_lang", "max_recipients"})
			if lvl := testutil.LogLineLevel(lines[0]); lvl != testutil.LogLevelWarning {
				t.Errorf("ignored-keys warning level = %s, want warning (line: %q)", lvl, lines[0])
			}
		})
	}
}

// lfEntriesContaining returns the captured log ENTRIES carrying marker, each
// whole: an entry that spans several physical lines is returned as one string,
// so a test can assert that it does not.
func lfEntriesContaining(buf *testutil.LogBuffer, marker string) []string {
	var out []string
	for _, entry := range buf.Entries() {
		if strings.Contains(entry, marker) {
			out = append(out, entry)
		}
	}
	return out
}

// TestLegacyInvalidIDWarningsQuoteTheRawID covers Finding F-152. Both per-App
// config warnings — requirement 1.11's Global_Config-only key warning (step S3)
// and requirement 3.5's fallback warning (step S4) — are written before step S6
// validates the ids, so their `app` value can be any trimmed JSON string. One
// that fails ValidAppID is rendered with %q, the rule invalidAppLogTag applies
// to Register's invalid_app_id line: each warning stays one physical line with
// zero ParseLogFieldsStrict anomalies, and parses out exactly one `app` field
// equal to the trimmed id — whitespace, quotes, '=', a newline and a forged
// `app=` key of another configured App included. Load still fails with the
// existing id-shape error, word for word.
//
// The valid sibling "intruder" (whose id the first sample forges) also falls
// back, and its warning keeps the bare `app=<id> apps_index=<n>` bytes of every
// valid App_ID (requirement 3.15).
func TestLegacyInvalidIDWarningsQuoteTheRawID(t *testing.T) {
	const sibling = "intruder"
	// siblingPrefix is the valid sibling's fallback warning up to its field
	// list, byte for byte.
	const siblingPrefix = "config: WARNING app=" + sibling + " apps_index=0 fields=["

	for _, tc := range []struct {
		name string
		id   string // apps[1].id as written in the file
		want string // the app value both warnings must parse back: the id trimmed
	}{
		{name: "whitespace and another App's app= key", id: "x app=" + sibling + " y", want: "x app=" + sibling + " y"},
		{name: "whitespace", id: "Team A", want: "Team A"},
		{name: "newline", id: "a\nb", want: "a\nb"},
		{name: "padded, quotes and '='", id: ` say "hi" k=v `, want: `say "hi" k=v`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := testutil.CaptureLogs(t)

			raw := lfGlobalBase()
			raw["apps"] = []any{
				map[string]any{"id": sibling, "app_id": "cli_intruder0f1e2d3c4b5a6978"},
				map[string]any{
					"id":     tc.id,
					"app_id": "cli_hostile0f1e2d3c4b5a6978",
					// A Global_Config-only key: requirement 1.11's warning. Every
					// fallback-eligible field but app_id is left out, so the App
					// also gets requirement 3.5's warning.
					"default_lang": LangEN,
				},
			}

			_, err := lfLoad(t, raw)
			rawID, merr := json.Marshal(tc.id)
			if merr != nil {
				t.Fatalf("marshal id: %v", merr)
			}
			wantErr := "apps[1]: id " + string(rawID) + " contains characters outside a-z, 0-9, '-' and '_': " +
				"uppercase letters, dots and non-ASCII characters are not allowed"
			if err == nil || err.Error() != wantErr {
				t.Fatalf("Load() error = %v, want exactly %q", err, wantErr)
			}

			for _, w := range []struct {
				what, marker, list string
				items              []string
			}{
				{"Global_Config-only key warning", lfIgnoredMarker, "ignored_fields", []string{"default_lang"}},
				{"fallback warning", lfFallbackMarker, "fields", lfFallbackKeys[:len(lfFallbackKeys)-1]},
			} {
				var hostile []string
				for _, entry := range lfEntriesContaining(buf, w.marker) {
					if strings.HasPrefix(entry, siblingPrefix) {
						continue // the valid sibling's own fallback warning
					}
					hostile = append(hostile, entry)
				}
				if len(hostile) != 1 {
					t.Errorf("%s entries of apps[1] = %d, want exactly 1; captured:\n%s",
						w.what, len(hostile), buf.Output())
					continue
				}
				entry := hostile[0]
				if strings.Contains(entry, "\n") {
					t.Errorf("%s spans more than one physical line: %q", w.what, entry)
					continue
				}
				lfAssertStrictLine(t, entry)
				if apps := testutil.ParseLogFieldsMulti(entry)["app"]; len(apps) != 1 || apps[0] != tc.want {
					t.Errorf("%s parses out app=%q, want exactly one app field equal to the trimmed id %q: %q",
						w.what, apps, tc.want, entry)
				}
				if got := testutil.ParseLogFields(entry)["apps_index"]; got != "1" {
					t.Errorf("%s parses out apps_index=%q, want %q: %q", w.what, got, "1", entry)
				}
				lfAssertAppName(t, entry, "")
				lfAssertStrings(t, w.what+" "+w.list, lfListField(t, entry, w.list), w.items)
			}

			// The valid sibling: exactly one warning, written bare as before.
			var own []string
			for _, entry := range lfEntriesContaining(buf, lfFallbackMarker) {
				if strings.HasPrefix(entry, siblingPrefix) {
					own = append(own, entry)
				}
			}
			if len(own) != 1 {
				t.Errorf("fallback warnings of the valid App %q starting %q = %d, want exactly 1; captured:\n%s",
					sibling, siblingPrefix, len(own), buf.Output())
			} else if got := lfLogAppID(t, own[0]); got != sibling {
				t.Errorf("the valid App's fallback warning parses out app=%q, want %q: %q", got, sibling, own[0])
			}
		})
	}
}

// TestLegacyFallbackFillsEmptyAppFields covers requirements 3.2 and 3.3: the
// three ways an App field can be empty — key absent, JSON null, whitespace only
// — are one and the same state, and each is filled from the identically named
// Global_Config field.
func TestLegacyFallbackFillsEmptyAppFields(t *testing.T) {
	forms := []struct {
		name  string
		value func(key string) (any, bool) // value to write, or false to omit the key
	}{
		{
			name:  "keys absent",
			value: func(string) (any, bool) { return nil, false },
		},
		{
			name:  "keys are JSON null",
			value: func(string) (any, bool) { return nil, true },
		},
		{
			name:  "keys are whitespace only",
			value: func(string) (any, bool) { return " \t ", true },
		},
	}

	for _, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			buf := testutil.CaptureLogs(t)

			entry := map[string]any{"id": "solo"}
			for _, key := range lfFallbackKeys {
				if v, write := form.value(key); write {
					entry[key] = v
				}
			}
			raw := lfGlobalBase()
			raw["apps"] = []any{entry}

			cfg, err := lfLoad(t, raw)
			if err != nil {
				t.Fatalf("Load() = error %v, want every empty field filled from Global_Config", err)
			}

			app, ok := cfg.App("solo")
			if !ok {
				t.Fatalf("cfg.App(%q) not found; ids = %v", "solo", cfg.AppIDs())
			}
			lfAssertInheritedGlobals(t, app, lfGlobalBase())

			// Requirement 3.5/3.6: one warning for this App, listing all ten
			// inherited names in the documented order.
			lines := lfLinesContaining(buf, lfFallbackMarker)
			if len(lines) != 1 {
				t.Fatalf("fallback warnings = %d, want exactly 1; captured:\n%s", len(lines), buf.Output())
			}
			if got := lfLogAppID(t, lines[0]); got != "solo" {
				t.Errorf("fallback warning app = %q, want %q", got, "solo")
			}
			lfAssertStrings(t, "inherited field names", lfFallbackFields(t, lines[0]), lfFallbackKeys)
		})
	}
}

// TestLegacyFallbackEmptyOnBothSidesStaysEmpty covers requirement 3.8: when the
// App and Global_Config are both empty for a field, nothing is invented — the
// field stays empty and requirement 2's validation alone decides whether that is
// acceptable.
func TestLegacyFallbackEmptyOnBothSidesStaysEmpty(t *testing.T) {
	t.Run("optional fields stay empty and load succeeds", func(t *testing.T) {
		buf := testutil.CaptureLogs(t)

		// Global_Config carries only the required fields; the five optional ones
		// are empty on both sides.
		raw := map[string]any{
			"default_lang": "en",
			"platform":     lfGlobalPlatform,
			"mail_domain":  lfGlobalMailDomain,
			"app_id":       lfGlobalLarkAppID,
			"app_secret":   lfGlobalAppSecret,
			"apps": []any{map[string]any{
				"id":                 "solo",
				"verification_token": nil,
				"encrypt_key":        "  ",
				"admin_open_id":      nil,
				"upload_url":         "",
				"upload_token":       " \t ",
			}},
		}

		cfg, err := lfLoad(t, raw)
		if err != nil {
			t.Fatalf("Load() = error %v, want success: the empty fields are all optional", err)
		}
		app, ok := cfg.App("solo")
		if !ok {
			t.Fatalf("cfg.App(%q) not found; ids = %v", "solo", cfg.AppIDs())
		}

		for _, c := range []struct{ field, got string }{
			{"VerificationToken", app.VerificationToken.Reveal()},
			{"EncryptKey", app.EncryptKey.Reveal()},
			{"AdminOpenID", app.AdminOpenID},
			{"UploadURL", app.UploadURL},
			{"UploadToken", app.UploadToken.Reveal()},
		} {
			if c.got != "" {
				t.Errorf("App.%s = %q, want \"\": empty on both sides must stay empty", c.field, c.got)
			}
		}
		if app.HasAdmin() || app.HasUpload() {
			t.Errorf("HasAdmin() = %v, HasUpload() = %v, want both false", app.HasAdmin(), app.HasUpload())
		}
		// default_mail_domain is empty on both sides too, so step S5 substitutes
		// this App's own mail_domain (requirement 1.6) — a substitution, not a
		// Global_Config fallback, so it is absent from the warning below.
		if app.DefaultMailDomain != lfGlobalMailDomain {
			t.Errorf("App.DefaultMailDomain = %q, want the App's own mail_domain %q",
				app.DefaultMailDomain, lfGlobalMailDomain)
		}

		lines := lfLinesContaining(buf, lfFallbackMarker)
		if len(lines) != 1 {
			t.Fatalf("fallback warnings = %d, want exactly 1; captured:\n%s", len(lines), buf.Output())
		}
		lfAssertStrings(t, "inherited field names", lfFallbackFields(t, lines[0]),
			[]string{"app_secret", "platform", "mail_domain", "app_id"})
	})

	t.Run("required field empty on both sides is rejected", func(t *testing.T) {
		raw := lfGlobalBase()
		delete(raw, "app_secret")
		raw["apps"] = []any{map[string]any{"id": "solo", "app_secret": nil}}

		cfg, err := lfLoad(t, raw)
		if err == nil {
			t.Fatalf("Load() = nil error, want a rejection naming app_secret")
		}
		if cfg != nil {
			t.Errorf("Load() returned a non-nil *Config together with an error: %v", err)
		}
		if !strings.Contains(err.Error(), "app_secret") {
			t.Errorf("error %q does not name the missing field app_secret", err)
		}
		if !strings.Contains(err.Error(), "solo") {
			t.Errorf("error %q does not name the offending App id", err)
		}
	})
}

// TestLegacyFallbackWarningsOrderedAndValueFree covers requirements 3.5 and 3.6:
// one warning per affected App, emitted in ascending App_ID order regardless of
// array order, each naming the App and the exact fields it inherited and saying
// the fallback is temporary — and none of them carrying a field *value*, not
// even an 8-byte fragment of one. Bugfix 2.16 adds the other side: an App that
// assigns all ten fields itself keeps them unchanged next to Apps that inherit.
func TestLegacyFallbackWarningsOrderedAndValueFree(t *testing.T) {
	// Per-App values. Each App owns a distinct app_id because one Lark
	// application may only be configured once per platform (requirement 2.2),
	// which also keeps app_id off the inherited lists below.
	//
	// The window scan at the end is handed these next to the lfGlobal* samples,
	// so they follow the same bugfix 2.43 shape (Finding F-104): each joins its
	// lfGlobal* class, embeds that class's landmark and is at least 32 bytes
	// long. Before F-104 they reused ".invalid" across domains and URLs, and 13
	// of them were 14..28 bytes long.
	const (
		alphaLarkAppID = "cli_" + lfIdentifierLandmark + "_1a2b3c4d5e6f70819e2d"
		alphaMailDom   = lfDomainLandmark + ".mx-one-2qd8vn4k.invalid"

		midLarkAppID = "cli_" + lfIdentifierLandmark + "_2b3c4d5e6f708192af3e"
		midMailDom   = lfDomainLandmark + ".mx-two-5rj3wc7h.invalid"
		midSecret    = "sk-Nb7Vt3Zq9Kx5Rm1Ld8Wc4Yh6Pg2Ja0"
		midVerify    = "vt-Hs5Xd1Cw7Nq3Zb9Rk4Ly8Mf2Tp6Ea0"
		midEncrypt   = "ek-Rw9Lm4Yt2Bd8Kq5Xn1Hc7Vs3Zf6Jb0"
		midAdmin     = "ou_" + lfIdentifierLandmark + "_3d92af14be76c05e8b2a"
		midUploadURL = "https://" + lfURLLandmark + ".up-two-3vk7.test/html"
		midUploadTok = "ut-Ty4Gm8Pd2Ls6Wq1Nz9Bk5Xr3Hv7Cf0"

		zetaLarkAppID = "cli_" + lfIdentifierLandmark + "_3c4d5e6f708192a3b04f"
		zetaMailDom   = lfDomainLandmark + ".mx-three-9ft6yb2m.invalid"
		zetaSecret    = "sk-Fj6Dq2Mv8Ry4Kt1Zw7Ln3Hb9Xc5Ps0"
		zetaVerify    = "vt-Bn8Wk4Jz1Qd6Ct9Rf3Lp7Ym2Hs5Vg0"
		zetaEncrypt   = "ek-Cq3Vp7Kn1Zd9Ms5Bt2Xw8Lh4Rj6Yf0"

		// nofallback assigns all ten fields itself, each to a value that differs
		// from Global_Config's — platform included, hence lark rather than the
		// global feishu — so bugfix 2.16's "equal to the input" can only hold
		// because the fields were kept, never because one was inherited.
		nonePlatform  = PlatformLark
		noneLarkAppID = "cli_" + lfIdentifierLandmark + "_4d5e6f708192a3b4c150"
		noneMailDom   = lfDomainLandmark + ".mx-four-4hs8qe1x.invalid"
		noneDefaultDm = lfDomainLandmark + ".parent-four-6nd2ku9c.invalid"
		noneSecret    = "sk-Mp2Zs8Kb4Rv1Yq6Xt9Ld3Nh7Cw5Gj0"
		noneVerify    = "vt-Qk7Nd3Xs9Lw2Bm6Rt1Zy8Hf4Cp5Vb0"
		noneEncrypt   = "ek-Ws5Tb1Yn7Kq3Mz9Dx4Rl8Hj2Pc6Fg0"
		noneAdmin     = "ou_" + lfIdentifierLandmark + "_6f2a84cd93be15a70c4d"
		noneUploadURL = "https://" + lfURLLandmark + ".up-four-7gw2.test/html"
		noneUploadTok = "ut-Gz9Hm5Rq1Xk7Vd3Nb8Lt4Ys2Wp6Cj0"
	)

	buf := testutil.CaptureLogs(t)

	// nofallback inherits nothing, so it must produce no warning and keep every
	// one of its ten fields exactly as written here (bugfix 2.16).
	noFallbackEntry := map[string]any{
		"id":                  "nofallback",
		"app_id":              noneLarkAppID,
		"mail_domain":         noneMailDom,
		"default_mail_domain": noneDefaultDm,
		"platform":            nonePlatform,
		"app_secret":          noneSecret,
		"verification_token":  noneVerify,
		"encrypt_key":         noneEncrypt,
		"admin_open_id":       noneAdmin,
		"upload_url":          noneUploadURL,
		"upload_token":        noneUploadTok,
	}

	// Requirements 14.8 / 14.9 (Finding F-147): every warning names its App the
	// way the App's own snapshot does. zeta and mid are named — zeta's name is
	// written padded and must come back trimmed, as App.Name holds it — and
	// alpha is not, so its warning must carry no app_name key at all. The names
	// share no 8-byte window with any sample the scan below is handed.
	wantNames := map[string]string{"alpha": "", "mid": "Mid Team", "zeta": "Zeta 国际版"}

	raw := lfGlobalBase()
	raw["apps"] = []any{
		// Array order is deliberately not App_ID order.
		map[string]any{ // zeta inherits the admin/upload trio plus default_mail_domain
			"id":                 "zeta",
			"name":               " Zeta 国际版\t",
			"app_id":             zetaLarkAppID,
			"mail_domain":        zetaMailDom,
			"platform":           lfGlobalPlatform,
			"app_secret":         zetaSecret,
			"verification_token": zetaVerify,
			"encrypt_key":        zetaEncrypt,
		},
		map[string]any{ // mid inherits default_mail_domain only
			"id":                 "mid",
			"name":               "Mid Team",
			"app_id":             midLarkAppID,
			"mail_domain":        midMailDom,
			"platform":           lfGlobalPlatform,
			"app_secret":         midSecret,
			"verification_token": midVerify,
			"encrypt_key":        midEncrypt,
			"admin_open_id":      midAdmin,
			"upload_url":         midUploadURL,
			"upload_token":       midUploadTok,
		},
		noFallbackEntry,
		map[string]any{ // alpha inherits everything except its own two fields
			"id":          "alpha",
			"app_id":      alphaLarkAppID,
			"mail_domain": alphaMailDom,
		},
	}

	cfg, err := lfLoad(t, raw)
	if err != nil {
		t.Fatalf("Load() = error %v, want success", err)
	}
	lfAssertStrings(t, "cfg.AppIDs()", cfg.AppIDs(), []string{"alpha", "mid", "nofallback", "zeta"})

	lines := lfLinesContaining(buf, lfFallbackMarker)

	// Requirement 3.5: one line per affected App, in ascending App_ID order.
	// "nofallback" inherited nothing and must be absent entirely.
	wantOrder := []string{"alpha", "mid", "zeta"}
	gotOrder := make([]string, 0, len(lines))
	for _, line := range lines {
		gotOrder = append(gotOrder, lfLogAppID(t, line))
	}
	lfAssertStrings(t, "warning order by App_ID", gotOrder, wantOrder)

	wantFields := map[string][]string{
		"alpha": {
			"app_secret", "verification_token", "encrypt_key", "admin_open_id",
			"upload_url", "upload_token", "platform", "default_mail_domain",
		},
		"mid":  {"default_mail_domain"},
		"zeta": {"admin_open_id", "upload_url", "upload_token", "default_mail_domain"},
	}
	for _, line := range lines {
		id := lfLogAppID(t, line)
		if app, ok := cfg.App(id); !ok || app.Name != wantNames[id] {
			t.Fatalf("fixture: cfg.App(%q) = %v (found %v), want Name %q", id, app, ok, wantNames[id])
		}
		lfAssertAppName(t, line, wantNames[id])
		lfAssertStrings(t, "inherited field names for "+id, lfFallbackFields(t, line), wantFields[id])
		if lvl := testutil.LogLineLevel(line); lvl != testutil.LogLevelWarning {
			t.Errorf("fallback warning for %s is at level %s, want warning (line: %q)", id, lvl, line)
		}
		// Requirement 3.5 / bugfix 2.16: every line also says the fallback is a
		// temporary compatibility capability.
		lfAssertShimNote(t, line)
	}

	// Bugfix 2.16 / requirements 3.2, 3.3: the App that assigned all ten
	// fallback-eligible fields itself keeps each of them byte for byte, even
	// though three siblings in the same file inherit from Global_Config.
	nofallback, ok := cfg.App("nofallback")
	if !ok {
		t.Fatalf("cfg.App(%q) not found; ids = %v", "nofallback", cfg.AppIDs())
	}
	lfAssertFieldsEqualInput(t, nofallback, noFallbackEntry)

	// Bugfix 2.43 over the whole sample set scanned below (Finding F-104): the
	// per-App samples join their lfGlobal* classes, and the scan takes its list
	// from the self-check, so no sample can be scanned without being checked.
	// The list is the same 34 values the scan was handed before: platform, the
	// nine classified lfGlobal* samples and the 24 per-App ones.
	samples := lfGlobalSamples()
	samples.domain = append(samples.domain, alphaMailDom, midMailDom, zetaMailDom, noneMailDom, noneDefaultDm)
	samples.url = append(samples.url, midUploadURL, noneUploadURL)
	samples.identifier = append(samples.identifier,
		alphaLarkAppID, midLarkAppID, midAdmin, zetaLarkAppID, noneLarkAppID, noneAdmin)
	samples.credential = append(samples.credential,
		midSecret, midVerify, midEncrypt, midUploadTok,
		zetaSecret, zetaVerify, zetaEncrypt,
		noneSecret, noneVerify, noneEncrypt, noneUploadTok)
	scanned := append([]string{lfGlobalPlatform}, lfAssertSampleClasses(t, samples)...)
	if len(scanned) != 34 {
		t.Fatalf("fixture: %d samples to scan, want the 34 this test writes", len(scanned))
	}

	// Requirement 3.6: the warnings carry field *names* only. Scanned over the
	// warning lines alone, because other pipeline lines legitimately print
	// domains (the greeting host, the overlap notice). The order check above
	// proved there are exactly three of them, so the surface is not empty.
	testutil.AssertNoSecretSubstring(t, strings.Join(lines, "\n"), scanned...)

	// The inherited values did land in the snapshots — the warning hides the
	// values, it does not drop them.
	alpha, ok := cfg.App("alpha")
	if !ok {
		t.Fatalf("cfg.App(%q) not found", "alpha")
	}
	if alpha.AppSecret.Reveal() != lfGlobalAppSecret || alpha.AdminOpenID != lfGlobalAdminOpenID ||
		alpha.DefaultMailDomain != lfGlobalDefaultMailDomain || alpha.Platform != lfGlobalPlatform {
		t.Errorf("alpha did not inherit the Global_Config values: %v", alpha)
	}
	if alpha.MailDomain != alphaMailDom {
		t.Errorf("alpha.MailDomain = %q, want its own %q: a non-empty field never falls back",
			alpha.MailDomain, alphaMailDom)
	}
}

// TestLegacySampleWindowsAreDisjoint is bugfix 2.43's self-check on the
// lfGlobal* samples (requirement 3.26 keeps every scan in this file judging
// with them): the domain, URL, identifier and credential classes share no
// 8-byte window pairwise, every sample is at least testutil.MinSecretLen bytes
// long and carries its class landmark — see lfAssertSampleClasses.
//
// It also proves the classes are exactly what the scans are handed: the nine
// classified samples plus lfGlobalPlatform are, as a multiset, the ten
// fallback-eligible values lfGlobalBase writes. So a Global_Config sample can
// neither escape the check nor be checked twice.
func TestLegacySampleWindowsAreDisjoint(t *testing.T) {
	got := append(lfAssertSampleClasses(t, lfGlobalSamples()), lfGlobalPlatform)
	want := lfFieldValues(t, lfGlobalBase(), lfFallbackKeys)
	sort.Strings(got)
	sort.Strings(want)
	lfAssertStrings(t, "classified lfGlobal* samples plus platform (sorted)", got, want)
}
