package config

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"lark-forsaken-mail/internal/testutil"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/leanovate/gopter"
)

// ---------------------------------------------------------------------------
// ValidAppID (requirement 2.1)
// ---------------------------------------------------------------------------

// TestValidAppIDAccepts pins the positive side of requirement 2.1: 1..64 bytes
// drawn from a-z / 0-9 / '-' / '_'. No position is special, so an ID may start
// or end with '-' or '_' and may be a single character.
func TestValidAppIDAccepts(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{"single letter", "a"},
		{"two letters", "ab"},
		{"hyphen", "team-a"},
		{"underscore", "team_a"},
		{"single digit", "0"},
		{"leading digit", "1a"},
		{"leading hyphen", "-a"},
		{"trailing underscore", "a_"},
		{"only punctuation", "-_"},
		{"default app id", DefaultAppID},
		{"max length", strings.Repeat("z", maxAppIDLen)},
		{"max length mixed", strings.Repeat("a1-_", maxAppIDLen/4)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !ValidAppID(c.id) {
				t.Errorf("ValidAppID(%q) = false, want true", c.id)
			}
		})
	}
}

// TestValidAppIDRejects pins the negative side of requirement 2.1. Every case
// is invalid for exactly one reason, so a validator that drops one of the three
// checks (length lower bound, length upper bound, charset) is caught.
func TestValidAppIDRejects(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{"empty", ""},
		{"uppercase", "Team-A"},
		{"single uppercase", "A"},
		{"all uppercase", "TEAM"},
		{"dot", "a.b"},
		{"only dot", "."},
		{"trailing dot", "app."},
		{"space", " "},
		{"inner space", "team a"},
		{"tab", "\t"},
		{"slash", "a/b"},
		{"colon", "a:b"},
		{"at sign", "a@b"},
		{"plus", "a+b"},
		{"over max length", strings.Repeat("z", maxAppIDLen+1)},
		{"over max length by many", strings.Repeat("z", 100)},
		{"cjk", "团队"},
		{"latin1 diacritic", "tëam"},
		{"sharp s", "straße"},
		{"fullwidth letter", "ｔeam"},
		{"emoji", "app-🚀"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if ValidAppID(c.id) {
				t.Errorf("ValidAppID(%q) = true, want false", c.id)
			}
		})
	}
}

// TestValidAppIDMatchesTestutilCharset keeps the generator's literal App_ID
// shape (testutil.AppIDCharset / MinAppIDLen / MaxAppIDLen) aligned with the
// single decision point here. testutil deliberately does not import config —
// this test is the seam that stops the two definitions from drifting apart.
func TestValidAppIDMatchesTestutilCharset(t *testing.T) {
	if testutil.MinAppIDLen != 1 {
		t.Errorf("testutil.MinAppIDLen = %d, want 1", testutil.MinAppIDLen)
	}
	if testutil.MaxAppIDLen != maxAppIDLen {
		t.Errorf("testutil.MaxAppIDLen = %d, want %d", testutil.MaxAppIDLen, maxAppIDLen)
	}
	// Every character the generator may emit is accepted on its own.
	for i := 0; i < len(testutil.AppIDCharset); i++ {
		id := string(testutil.AppIDCharset[i])
		if !ValidAppID(id) {
			t.Errorf("ValidAppID(%q) = false, want true (byte in testutil.AppIDCharset)", id)
		}
	}
	// And nothing outside that set is accepted: sweep the whole byte range.
	for b := 0; b < 256; b++ {
		id := string([]byte{byte(b)})
		want := strings.ContainsRune(testutil.AppIDCharset, rune(b))
		if got := ValidAppID(id); got != want {
			t.Errorf("ValidAppID(%q) = %v, want %v (byte %d)", id, got, want, b)
		}
	}
	// Length bounds agree in both directions.
	if !ValidAppID(strings.Repeat("a", testutil.MaxAppIDLen)) {
		t.Errorf("ValidAppID(%d bytes) = false, want true", testutil.MaxAppIDLen)
	}
	if ValidAppID(strings.Repeat("a", testutil.MaxAppIDLen+1)) {
		t.Errorf("ValidAppID(%d bytes) = true, want false", testutil.MaxAppIDLen+1)
	}
}

// ---------------------------------------------------------------------------
// HasAdmin / HasUpload truth tables (requirement 14.2)
// ---------------------------------------------------------------------------

// TestAppHasAdmin covers both rows of the "admin configured" flag: it is true
// exactly when admin_open_id is non-empty (requirements 2.7, 14.2).
func TestAppHasAdmin(t *testing.T) {
	cases := []struct {
		name        string
		adminOpenID string
		want        bool
	}{
		{"empty", "", false},
		{"configured", "ou_0f5e1b7c4a2d9e8f3b6c1a4d7e0f2b59", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := App{ID: "team-a", AdminOpenID: c.adminOpenID}
			if got := a.HasAdmin(); got != c.want {
				t.Errorf("App{AdminOpenID:%q}.HasAdmin() = %v, want %v", c.adminOpenID, got, c.want)
			}
		})
	}
}

// TestAppHasUpload is the full 2x2 truth table of the "upload configured" flag:
// true only when url and token are both non-empty (requirements 2.5, 14.2).
func TestAppHasUpload(t *testing.T) {
	cases := []struct {
		name  string
		url   string
		token string
		want  bool
	}{
		{"neither", "", "", false},
		{"url only", "https://up.example.com", "", false},
		{"token only", "", "tok", false},
		{"both", "https://up.example.com", "tok", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := App{ID: "team-a", UploadURL: c.url, UploadToken: NewCredential(c.token)}
			if got := a.HasUpload(); got != c.want {
				t.Errorf("App{UploadURL:%q,UploadToken:%q}.HasUpload() = %v, want %v",
					c.url, c.token, got, c.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// LogTag (requirements 14.1, 14.8, 14.9)
// ---------------------------------------------------------------------------

// TestAppLogTag covers both shapes of the log identity prefix. With a non-empty
// name the `app_name=` key is present (requirement 14.8); with an empty name the
// key is omitted entirely rather than emitted as an empty placeholder
// (requirement 14.9) — an empty `app_name=` would still be a key to whitespace
// splitting, so the assertion checks for the key name, not for the value.
//
// The name is %q-delimited (requirement 2.8), so the expected strings of the
// named rows carry the quotes. Requirement 3.16 names this as the planned update
// of this test's expectations, not a regression; what 3.16 protects — the parsed
// app_name equals the configured name — is asserted on every named row, and the
// `app=<ID>` prefix keeps its undelimited bytes (requirement 3.15).
func TestAppLogTag(t *testing.T) {
	cases := []struct {
		name    string
		app     App
		want    string
		wantKey bool
	}{
		{
			name:    "name empty",
			app:     App{ID: "team-a"},
			want:    "app=team-a",
			wantKey: false,
		},
		{
			name:    "name set",
			app:     App{ID: "team-a", Name: "Team-A"},
			want:    `app=team-a app_name="Team-A"`,
			wantKey: true,
		},
		{
			name:    "default app id, name empty",
			app:     App{ID: DefaultAppID},
			want:    "app=default",
			wantKey: false,
		},
		{
			// The bytes a bare value cannot carry and the quoting itself has to
			// escape: an inner quote, a backslash and a newline.
			name:    "name with quote, backslash and newline",
			app:     App{ID: "team-a", Name: "say \"hi\" \\ bye\nnext"},
			want:    `app=team-a app_name="say \"hi\" \\ bye\nnext"`,
			wantKey: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.app.LogTag()
			if got != c.want {
				t.Errorf("LogTag() = %q, want %q", got, c.want)
			}
			if hasKey := strings.Contains(got, "app_name="); hasKey != c.wantKey {
				t.Errorf("LogTag() = %q: app_name key present = %v, want %v", got, hasKey, c.wantKey)
			}
			if strings.ContainsAny(got, "\r\n") {
				t.Errorf("LogTag() = %q spans more than one line: a line-oriented log reader"+
					" would attribute the continuation to no App", got)
			}
			// The tag must survive the shared log-field parser every consumer
			// uses: `app` resolves to the raw App_ID exactly once, and app_name
			// (when present) to the configured name byte for byte.
			fields := testutil.ParseLogFieldsMulti(got)
			if apps := fields["app"]; len(apps) != 1 || apps[0] != c.app.ID {
				t.Errorf("LogTag() = %q: app = %q, want exactly one value %q", got, apps, c.app.ID)
			}
			if c.wantKey {
				if names := fields["app_name"]; len(names) != 1 || names[0] != c.app.Name {
					t.Errorf("LogTag() = %q: app_name = %q, want exactly one value %q",
						got, names, c.app.Name)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// String / MarshalJSON redaction (requirement 14.4)
// ---------------------------------------------------------------------------

// credentialWindow is the length of the substring windows requirement 14.4
// forbids: no run of 8 or more characters of a credential may appear anywhere.
const credentialWindow = 8

// credentialSeed fixes the generator RNG so a leak assertion is reproducible.
const credentialSeed = 0x5EC2E7

// credentialFieldNames are the four credential fields as String() labels them.
// Assertions name each one so "four masks somewhere in the output" cannot stand
// in for "every credential field is masked" (requirement 2.22).
var credentialFieldNames = []string{"AppSecret", "VerificationToken", "EncryptKey", "UploadToken"}

// appWithCredentials returns an App whose four credential fields hold the given
// high-entropy values and whose remaining fields hold values a log reader needs
// to keep seeing.
func appWithCredentials(secrets [4]string) App {
	return App{
		ID:                "team-a",
		Name:              "Team-A",
		Platform:          PlatformFeishu,
		MailDomain:        "mx.team-a.example.com",
		DefaultMailDomain: "team-a.example.com",
		LarkAppID:         "cli_team_a_0001",
		AppSecret:         NewCredential(secrets[0]),
		VerificationToken: NewCredential(secrets[1]),
		EncryptKey:        NewCredential(secrets[2]),
		AdminOpenID:       "ou_0f5e1b7c4a2d9e8f3b6c1a4d7e0f2b59",
		UploadURL:         "https://up.team-a.example.com",
		UploadToken:       NewCredential(secrets[3]),
	}
}

// drawCredentials pulls four credentials from testutil.GenSecret. Consecutive
// draws come from pairwise-disjoint alphabets, so no window of one secret can be
// mistaken for a window of another.
func drawCredentials(t *testing.T) [4]string {
	t.Helper()
	params := gopter.DefaultGenParameters()
	params.Rng = rand.New(rand.NewSource(credentialSeed))
	g := testutil.GenSecret()

	var secrets [4]string
	for i := range secrets {
		value, ok := g(params).Retrieve()
		if !ok {
			t.Fatalf("GenSecret draw %d: no value", i)
		}
		s, ok := value.(string)
		if !ok {
			t.Fatalf("GenSecret draw %d = %T, want string", i, value)
		}
		if len(s) < credentialWindow {
			t.Fatalf("GenSecret draw %d = %q (%d bytes), want at least %d bytes",
				i, s, len(s), credentialWindow)
		}
		secrets[i] = s
	}
	return secrets
}

// assertNoCredentialWindow fails when output contains any credentialWindow-long
// window of any secret — the exact wording of requirement 14.4, which forbids
// truncated fragments and not just the full value.
func assertNoCredentialWindow(t *testing.T, what, output string, secrets ...string) {
	t.Helper()
	for i, s := range secrets {
		for start := 0; start+credentialWindow <= len(s); start++ {
			window := s[start : start+credentialWindow]
			if strings.Contains(output, window) {
				t.Errorf("%s leaks credential %d: window %q (offset %d) found in output %s",
					what, i, window, start, output)
				break // one report per credential is enough
			}
		}
	}
}

// TestAppStringRedactsCredentials asserts that %v / %s / %+v of an App carry no
// fragment of any credential and instead render the fixed mask, while still
// showing the fields an operator needs (requirement 14.4).
func TestAppStringRedactsCredentials(t *testing.T) {
	secrets := drawCredentials(t)
	a := appWithCredentials(secrets)

	outputs := map[string]string{
		"String()": a.String(),
		"%v":       fmt.Sprintf("%v", a),
		"%s":       fmt.Sprintf("%s", a),
		"%+v":      fmt.Sprintf("%+v", a),
		"%v ptr":   fmt.Sprintf("%v", &a),
		"%v slice": fmt.Sprintf("%v", []App{a}),
	}
	for what, out := range outputs {
		assertNoCredentialWindow(t, what, out, secrets[:]...)
		// Each of the four credential fields is masked, asserted per field rather
		// than by a total count: a count of 4 also passes when one field is masked
		// twice and another not at all (requirement 2.22).
		for _, field := range credentialFieldNames {
			if want := field + ":" + credentialMask; !strings.Contains(out, want) {
				t.Errorf("%s = %s: want it to contain %q", what, out, want)
			}
		}
	}

	// Redaction must not swallow the diagnostic fields.
	out := a.String()
	for _, want := range []string{a.ID, a.Name, a.Platform, a.MailDomain, a.DefaultMailDomain,
		a.LarkAppID, a.AdminOpenID, a.UploadURL} {
		if !strings.Contains(out, want) {
			t.Errorf("String() = %s, want it to contain %q", out, want)
		}
	}
}

// TestAppStringUnsetCredentials witnesses that there is only ONE mask text: an
// App with no credential configured renders the very same bytes as the same App
// with all four configured. A second, "unset" mask would state whether each
// credential is configured — information about the value — which requirement 2.19
// forbids on this surface; HasAdmin() / HasUpload() and the startup summary's
// boolean flags are the sanctioned carriers of that fact.
func TestAppStringUnsetCredentials(t *testing.T) {
	set := appWithCredentials(drawCredentials(t))
	unset := set
	unset.AppSecret, unset.VerificationToken, unset.EncryptKey, unset.UploadToken =
		Credential{}, Credential{}, Credential{}, Credential{}

	// The two Apps differ in nothing but the credential values, and both render
	// the same mask there, so the whole renderings must be byte-identical.
	if set.String() != unset.String() {
		t.Errorf("String() differs between a fully configured App and the same App with no credential"+
			" configured; the mask must be emptiness-invariant (requirement 2.19)\n set: %s\n unset: %s",
			set.String(), unset.String())
	}
	for _, field := range credentialFieldNames {
		want := field + ":" + credentialMask
		if !strings.Contains(unset.String(), want) {
			t.Errorf("String() of an App with no credential configured = %s, want it to contain %q",
				unset.String(), want)
		}
	}
}

// TestAppMarshalJSONRedactsCredentials asserts the JSON form is redacted too,
// including when an App is nested inside another value — the accidental
// `json.Marshal(cfg)` path requirement 14.4 has to cover.
func TestAppMarshalJSONRedactsCredentials(t *testing.T) {
	secrets := drawCredentials(t)
	a := appWithCredentials(secrets)

	direct, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("json.Marshal(App): %v", err)
	}
	nested, err := json.Marshal(struct {
		Apps []App `json:"apps"`
	}{Apps: []App{a}})
	if err != nil {
		t.Fatalf("json.Marshal(struct with App): %v", err)
	}
	assertNoCredentialWindow(t, "json.Marshal(App)", string(direct), secrets[:]...)
	assertNoCredentialWindow(t, "json.Marshal(nested App)", string(nested), secrets[:]...)

	var got map[string]string
	if err := json.Unmarshal(direct, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", direct, err)
	}
	for _, key := range []string{"app_secret", "verification_token", "encrypt_key", "upload_token"} {
		if got[key] != credentialMask {
			t.Errorf("json %s = %q, want %q", key, got[key], credentialMask)
		}
	}
	// The mask reaches the JSON surface as the SAME BYTES the %v path renders:
	// it holds no '<', '>' or '&', so encoding/json's HTML escaping leaves it
	// alone and the 8-byte window judgement means the same thing on both surfaces
	// (requirement 2.20).
	if !strings.Contains(string(direct), credentialMask) {
		t.Errorf("json.Marshal(App) = %s, want the raw bytes to carry the mask %q", direct, credentialMask)
	}
	if strings.Contains(string(direct), `\u003c`) {
		t.Errorf("json.Marshal(App) = %s, want no \\u003c escape: the mask must not be HTML-escaped",
			direct)
	}
	// Non-credential fields keep their real values.
	wantFields := map[string]string{
		"id":                  a.ID,
		"name":                a.Name,
		"platform":            a.Platform,
		"mail_domain":         a.MailDomain,
		"default_mail_domain": a.DefaultMailDomain,
		"app_id":              a.LarkAppID,
		"admin_open_id":       a.AdminOpenID,
		"upload_url":          a.UploadURL,
	}
	for key, want := range wantFields {
		if got[key] != want {
			t.Errorf("json %s = %q, want %q", key, got[key], want)
		}
	}
}

// TestAppMarshalJSONUnsetCredentials asserts the JSON form uses the same single
// mask for an unconfigured credential, so the wire form cannot be read as
// "configured versus not configured" either (requirement 2.19).
func TestAppMarshalJSONUnsetCredentials(t *testing.T) {
	raw, err := json.Marshal(App{ID: "team-a", Platform: PlatformLark})
	if err != nil {
		t.Fatalf("json.Marshal(App): %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	for _, key := range []string{"app_secret", "verification_token", "encrypt_key", "upload_token"} {
		if got[key] != credentialMask {
			t.Errorf("json %s = %q, want %q", key, got[key], credentialMask)
		}
	}
	if strings.Contains(string(raw), `\u003c`) {
		t.Errorf("json.Marshal(App) = %s, want no \\u003c escape: the mask must not be HTML-escaped", raw)
	}
}

// TestAppMaskIsIdenticalForValueAndPointerForms pins that the mask does not
// depend on which form reaches the formatter. String() is declared on the value
// receiver, so fmt finds it for both App and *App; a move to a pointer receiver
// would leave the value form falling back to the default struct printing, which
// prints every credential in full. The two renderings must be byte-identical
// (requirements 2.20, 2.22).
func TestAppMaskIsIdenticalForValueAndPointerForms(t *testing.T) {
	secrets := drawCredentials(t)
	a := appWithCredentials(secrets)

	value := fmt.Sprintf("%v", a)
	pointer := fmt.Sprintf("%v", &a)
	if value != pointer {
		t.Errorf("%%v of the value form and of the pointer form differ\n value: %s\n pointer: %s",
			value, pointer)
	}
	for _, out := range []string{value, pointer} {
		assertNoCredentialWindow(t, "%v", out, secrets[:]...)
		for _, field := range credentialFieldNames {
			if want := field + ":" + credentialMask; !strings.Contains(out, want) {
				t.Errorf("%%v = %s, want it to contain %q", out, want)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Containers holding an App (requirement 2.21)
// ---------------------------------------------------------------------------

// The struct shapes an App can sit in. containerHidden is the shape production
// actually uses: config.Config keeps its Apps in the unexported apps / appByID
// fields and lark.Bot keeps its App in the unexported app field.
type (
	containerField    struct{ A App }
	containerPtrField struct{ A *App }
	containerEmbed    struct {
		App
		Note string
	}
	containerHidden struct{ app App }
)

// containerVerbs is every verb the container sweep applies. %d stands for all
// verbs fmt does not route to String(): on those it walks the value by
// reflection even when the value is reachable through exported fields.
var containerVerbs = []string{"%v", "%+v", "%s", "%#v", "%d"}

// TestAppMaskedInContainers pins that no credential escapes when a value holding
// an App is formatted (requirement 2.21), whichever route fmt takes to the
// credential fields:
//
//   - through exported paths fmt consults methods: App.String for %v / %+v / %s,
//     and Credential.GoString for %#v, so every credential field renders the mask;
//   - through an unexported field it may not consult methods at all and walks the
//     value by reflection. There the Credential type is what holds: its value sits
//     behind a pointer, and reflection prints a nested pointer as an address.
//
// Before the credential fields became Credential values, fmt printed all four in
// full for %+v of any containerHidden-shaped holder (including *Config and
// *lark.Bot), and for %#v / %d of every shape, a bare App included. A named string
// type with a masking String() would not have closed that: reflection prints a
// string-kinded field's bytes without asking the type.
//
// Where fmt consults no method there is nothing that could render the mask, so on
// those routes the guard is "no value, and the field itself was reached": its
// label is printed, just not its value.
//
// Validates: Requirements 2.21, 3.22, 3.23
func TestAppMaskedInContainers(t *testing.T) {
	secrets := drawCredentials(t)
	a := appWithCredentials(secrets)
	b := appWithCredentials(secrets)
	b.ID, b.LarkAppID = "team-b", "cli_team_b_0002"

	// The verbs under which fmt reaches every App through methods, and so every
	// credential field renders Field:<mask>. %#v prints a pointer held below the
	// top level as a bare address, so containers of *App mask under the string
	// verbs only (and under %#v render no App content at all).
	stringVerbs := []string{"%v", "%+v", "%s"}
	methodVerbs := []string{"%v", "%+v", "%s", "%#v"}

	cases := []struct {
		name   string
		value  any
		masked []string // verbs under which every credential field renders the mask
	}{
		{"App", a, methodVerbs},
		{"*App", &a, methodVerbs},
		{"[]App", []App{a, b}, methodVerbs},
		{"[]*App", []*App{&a, &b}, stringVerbs},
		{"[2]App", [2]App{a, b}, methodVerbs},
		{"map[string]App", map[string]App{a.ID: a, b.ID: b}, methodVerbs},
		{"map[string]*App", map[string]*App{a.ID: &a, b.ID: &b}, stringVerbs},
		{"struct{A App}", containerField{A: a}, methodVerbs},
		{"struct{A *App}", containerPtrField{A: &a}, stringVerbs},
		{"struct{App} embedded", containerEmbed{App: a, Note: "n"}, methodVerbs},
		{"struct{app App} unexported", containerHidden{app: a}, nil},
		{"*Config", &Config{apps: []App{a, b}, appByID: map[string]App{a.ID: a, b.ID: b}}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			masked := make(map[string]bool, len(c.masked))
			for _, verb := range c.masked {
				masked[verb] = true
			}
			for _, verb := range containerVerbs {
				out := fmt.Sprintf(verb, c.value)
				t.Run(verb, func(t *testing.T) {
					// Every window of every credential, on every verb and shape
					// (requirement 3.22).
					testutil.AssertNoSecretSubstring(t, out, secrets[:]...)
					if !masked[verb] {
						return
					}
					// Asserted per field, not by count (requirements 2.22, 3.23).
					for _, field := range credentialFieldNames {
						if want := field + ":" + credentialMask; !strings.Contains(out, want) {
							t.Errorf("%s of %s = %s: want it to contain %q", verb, c.name, out, want)
						}
					}
				})
			}

			// Anti-vacuity: under %+v the App's own fields really were rendered,
			// so "no window" above is not explained by fmt printing only an
			// address. On the reflection-only routes also require every
			// credential field label: the field was reached and printed without
			// its value.
			out := fmt.Sprintf("%+v", c.value)
			if !strings.Contains(out, a.LarkAppID) {
				t.Errorf("%%+v of %s = %s: want the App's fields rendered (LarkAppID %q missing)",
					c.name, out, a.LarkAppID)
			}
			if !masked["%+v"] {
				for _, field := range credentialFieldNames {
					if !strings.Contains(out, field+":") {
						t.Errorf("%%+v of %s = %s: want the credential field %s rendered", c.name, out, field)
					}
				}
			}
		})
	}
}

// TestAppCredentialRevealIsTheOnlyValueAccessor pins the Credential contract the
// container guard relies on: Reveal returns the value, every rendering and
// encoding surface returns the mask, the empty value has a single
// representation, and decoding into a Credential fails instead of storing
// whatever text arrives (requirement 2.21).
func TestAppCredentialRevealIsTheOnlyValueAccessor(t *testing.T) {
	secrets := drawCredentials(t)
	c := NewCredential(secrets[0])

	if got := c.Reveal(); got != secrets[0] {
		t.Errorf("NewCredential(s).Reveal() = %q, want the wrapped value", got)
	}
	if c.IsZero() {
		t.Error("NewCredential(non-empty).IsZero() = true, want false")
	}
	if zero := NewCredential(""); zero != (Credential{}) || !zero.IsZero() || zero.Reveal() != "" {
		t.Errorf("NewCredential(\"\") = %#v (IsZero %t, Reveal %q), want the zero Credential",
			zero, zero.IsZero(), zero.Reveal())
	}

	rendered := map[string]string{
		"%v":    fmt.Sprintf("%v", c),
		"%s":    fmt.Sprintf("%s", c),
		"%+v":   fmt.Sprintf("%+v", c),
		"%#v":   fmt.Sprintf("%#v", c),
		"%q":    fmt.Sprintf("%q", c),
		"%d":    fmt.Sprintf("%d", c),
		"%v []": fmt.Sprintf("%v", []Credential{c}),
	}
	for what, out := range rendered {
		testutil.AssertNoSecretSubstring(t, out, secrets[0])
		if what != "%d" && !strings.Contains(out, credentialMask) {
			t.Errorf("%s of a Credential = %s, want it to carry the mask %q", what, out, credentialMask)
		}
	}

	text, err := c.MarshalText()
	if err != nil || string(text) != credentialMask {
		t.Errorf("MarshalText() = (%q, %v), want (%q, nil)", text, err, credentialMask)
	}
	raw, err := json.Marshal(struct{ C Credential }{c})
	if err != nil {
		t.Fatalf("json.Marshal(struct{C Credential}): %v", err)
	}
	if want := `{"C":"` + credentialMask + `"}`; string(raw) != want {
		t.Errorf("json.Marshal(struct{C Credential}) = %s, want %s", raw, want)
	}

	var decoded Credential
	if err := json.Unmarshal([]byte(`"`+secrets[1]+`"`), &decoded); err == nil {
		t.Errorf("json.Unmarshal into a Credential succeeded (Reveal %q): want an error, so a"+
			" round-tripped mask can never become a credential value", decoded.Reveal())
	}
}

// ---------------------------------------------------------------------------
// Endpoints (requirement 1.13)
// ---------------------------------------------------------------------------

// TestAppEndpoints asserts each platform maps to its own SDK endpoint constant,
// which is what lets one deployment host feishu and lark Apps at once
// (requirement 1.13). The literal URLs are pinned alongside the constants so a
// swap of the two SDK values cannot pass unnoticed, and WSDomain is asserted to
// track APIBaseURL.
func TestAppEndpoints(t *testing.T) {
	cases := []struct {
		name     string
		platform string
		wantSDK  string
		wantURL  string
	}{
		{"feishu", PlatformFeishu, lark.FeishuBaseUrl, "https://open.feishu.cn"},
		{"lark", PlatformLark, lark.LarkBaseUrl, "https://open.larksuite.com"},
		// Load rejects any other platform value (requirement 2.13), and the
		// zero value resolves to NO endpoint rather than silently to feishu
		// (requirement 2.3, invariant RI11). This row used to pin the defective
		// "unset falls back to feishu" answer; task 7.3 turned it to the new
		// contract instead of deleting it.
		{"unset resolves no endpoint", "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := App{ID: "team-a", Platform: c.platform}
			if got := a.APIBaseURL(); got != c.wantSDK {
				t.Errorf("APIBaseURL() = %q, want SDK constant %q", got, c.wantSDK)
			}
			if got := a.APIBaseURL(); got != c.wantURL {
				t.Errorf("APIBaseURL() = %q, want %q", got, c.wantURL)
			}
			if got := a.WSDomain(); got != a.APIBaseURL() {
				t.Errorf("WSDomain() = %q, want APIBaseURL() = %q", got, a.APIBaseURL())
			}
		})
	}
	if lark.FeishuBaseUrl == lark.LarkBaseUrl {
		t.Fatalf("SDK base URLs are identical (%q): the two platforms would be indistinguishable",
			lark.FeishuBaseUrl)
	}
}

// ---------------------------------------------------------------------------
// Bug conditions of multi-app-support-remediation (A-R3 / B-R2 / C-R1)
// ---------------------------------------------------------------------------

// TestAppAPIBaseURLEmptyPlatformResolvesNoEndpoint is the bug condition of root
// cause A-R3: APIBaseURL()'s switch uses `default` to carry PlatformFeishu, so a
// platform value the configuration layer would have rejected — the empty string —
// is silently resolved to a concrete Feishu endpoint at the data layer instead of
// being reported as the impossible state it is (requirement 2.13).
//
// The assertion is deliberately negative and covers BOTH platforms: the point is
// not which endpoint an unset platform should yield, it is that it must not yield
// a usable one.
//
// Validates: Requirements 1.3, 2.3
func TestAppAPIBaseURLEmptyPlatformResolvesNoEndpoint(t *testing.T) {
	a := App{ID: "team-a"} // Platform is the zero value; Load never produces this
	got := a.APIBaseURL()

	for _, endpoint := range []struct {
		name string
		url  string
	}{
		{"feishu", lark.FeishuBaseUrl},
		{"lark", lark.LarkBaseUrl},
	} {
		if got == endpoint.url {
			t.Errorf("App{Platform:\"\"}.APIBaseURL() = %q, the %s endpoint: an unset platform must not"+
				" resolve to any concrete endpoint (requirement 2.3)", got, endpoint.name)
		}
	}
}

// TestAppEndpointsHaveNoSilentDefault pins invariant RI11 past the empty-string
// witness above. Every platform value configuration validation rejects — the
// empty string and the near-miss spellings requirement 2.13 names as errors —
// resolves to "" on BOTH surfaces the Bot hands to the SDK (APIBaseURL for the
// HTTP client, WSDomain for the WebSocket client). It also ties the two
// decision points together: a value resolves to an endpoint exactly when
// validatePlatform accepts it, so the "" branch is unreachable for any App that
// came out of Load, and the two can never drift into "Load accepts it but no
// endpoint exists" or "Load rejects it but it still connects somewhere".
//
// Validates: Requirements 2.3, 3.13
func TestAppEndpointsHaveNoSilentDefault(t *testing.T) {
	cases := []struct {
		platform string
		accepted bool
	}{
		{PlatformFeishu, true},
		{PlatformLark, true},
		{"", false},
		{"Feishu", false},
		{"LARK", false},
		{" feishu", false},
		{"lark ", false},
		{"larksuite", false},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("platform=%q", c.platform), func(t *testing.T) {
			a := App{ID: "team-a", Platform: c.platform}
			err := validatePlatform(&appDraft{id: a.ID, app: fileApp{Platform: c.platform}})
			if accepted := err == nil; accepted != c.accepted {
				t.Fatalf("validatePlatform(%q) accepted = %t (err %v), want %t", c.platform, accepted, err, c.accepted)
			}
			api, ws := a.APIBaseURL(), a.WSDomain()
			if c.accepted {
				if api == "" || ws != api {
					t.Errorf("App{Platform:%q}: APIBaseURL() = %q, WSDomain() = %q; want one non-empty"+
						" endpoint on both surfaces for a platform Load accepts (requirement 3.13)", c.platform, api, ws)
				}
				return
			}
			for _, s := range []struct{ surface, got string }{{"APIBaseURL", api}, {"WSDomain", ws}} {
				if s.got != "" {
					t.Errorf("App{Platform:%q}.%s() = %q, want \"\": a platform Load rejects must resolve to"+
						" no endpoint rather than a silent default (requirement 2.3, invariant RI11)",
						c.platform, s.surface, s.got)
				}
			}
		})
	}
}

// TestAppLogTagNameWithWhitespaceIsRecoverable is the bug condition of root cause
// B-R2: LogTag() used to concatenate the App `name` into the line without
// delimiters, so the "split on whitespace, then at the first '='" rule every log
// consumer uses (testutil.ParseLogFields) recovered a TRUNCATED app_name, and a
// name shaped like `app=x` injected a SECOND `app` key into the line — which is
// what made the "one `app` key per line" property (requirement 14.1) forgeable
// from configuration.
//
// Configuration validation accepts both names, so neither input is hypothetical.
//
// Task 5.4 closed it by rendering the name with strconv.Quote, and this test
// flipped from FAIL to PASS. It stays as the standing guard against the name
// going back to a bare value.
//
// Validates: Requirements 1.8, 2.8
func TestAppLogTagNameWithWhitespaceIsRecoverable(t *testing.T) {
	t.Run("whitespace in name", func(t *testing.T) {
		const name = "Team A Ops"
		tag := App{ID: "team-a", Name: name}.LogTag()
		if got := testutil.ParseLogFields(tag)["app_name"]; got != name {
			t.Errorf("LogTag() = %q: app_name parses back as %q, want the configured %q"+
				" (requirement 2.8): the bare value ends at the first space", tag, got, name)
		}
	})

	t.Run("name carrying an app= field", func(t *testing.T) {
		tag := App{ID: "team-a", Name: "ops app=team-b"}.LogTag()
		if got := testutil.ParseLogFieldsMulti(tag)["app"]; len(got) != 1 || got[0] != "team-a" {
			t.Errorf("LogTag() = %q: parses out app=%v, want exactly one `app` key equal to \"team-a\""+
				" (requirement 14.1): an undelimited name can inject a second one", tag, got)
		}
	})
}

// TestAppMaskBytesAreIdenticalOnBothRenderPaths is the bug condition of root
// cause C-R1: the mask text used to contain '<' and '>', so encoding/json
// HTML-escaped it and the JSON surface carried \u003credacted\u003e where the %v
// surface carried <redacted>. The two surfaces therefore did not present the same
// bytes, which is what made the 8-byte credential window judgement non-equivalent
// between them (requirement 14.4).
//
// Task 4.4 closed it by making credentialMask = "[redacted]" — no '<', '>' or '&'
// in it, so the default HTML escaping is a no-op — and this test flipped from FAIL
// to PASS. It stays as the standing guard against the mask re-acquiring a byte
// that encoding/json escapes.
//
// The expected mask is taken from mask() itself rather than from a mask constant,
// so the assertion survives a change of the mask text and states only the
// property: whatever the mask is, both paths must show the same bytes.
//
// Validates: Requirements 1.20, 2.20
func TestAppMaskBytesAreIdenticalOnBothRenderPaths(t *testing.T) {
	secrets := drawCredentials(t)
	a := appWithCredentials(secrets)
	want := mask(a.AppSecret)

	value := fmt.Sprintf("%v", a)
	if !strings.Contains(value, want) {
		t.Fatalf("%%v of an App does not carry the mask %q at all: %s", want, value)
	}

	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("json.Marshal(App): %v", err)
	}
	if !strings.Contains(string(raw), want) {
		t.Errorf("json.Marshal(App) does not carry the mask bytes %q that the %%v path renders"+
			" (requirement 2.20): the two credential surfaces are not byte-identical.\nraw JSON: %s",
			want, raw)
	}
}

// ---------------------------------------------------------------------------
// Config.App snapshot contract (requirements 1.9, 2.9; remediation 2.44)
// ---------------------------------------------------------------------------

// snapAppIDs are the fixture's App_IDs in the order they are written to the
// file. The order is deliberately not ascending, so the byte order Apps() and
// AppIDs() report is the loader's doing (requirement 1.2).
var snapAppIDs = []string{"team-b", "a", "z_9", "ab"}

// snapMissingID is an App_ID the fixture does not configure.
const snapMissingID = "snap-missing"

// snapScribble is what the tests write over the values they got back.
const snapScribble = "-scribbled"

const (
	// snapGoroutines is how many goroutines read the Config at once.
	snapGoroutines = 16
	// snapRounds is how many rounds each goroutine makes. One round is one
	// Apps(), one AppIDs(), one App(id) per configured id and one App(id) for
	// snapMissingID.
	snapRounds = 200
)

// snapCredentialType identifies the four credential fields when App is walked
// by reflection.
var snapCredentialType = reflect.TypeOf(Credential{})

// snapLoad writes a configuration in which every App sets every field and loads
// it through the public Load, so the snapshots under test are the ones the whole
// pipeline (parse -> normalize -> validate -> buildSnapshots) produces. Nothing
// is left for the deprecated top level to fill, so no fallback is involved.
func snapLoad(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()

	apps := make([]map[string]string, len(snapAppIDs))
	for i, id := range snapAppIDs {
		platform := PlatformFeishu
		if i%2 == 1 {
			platform = PlatformLark
		}
		host := fmt.Sprintf("h%d.snap.example", i)
		apps[i] = map[string]string{
			"id":                  id,
			"name":                "Snap " + id,
			"platform":            platform,
			"mail_domain":         "mx." + host,
			"default_mail_domain": host,
			"app_id":              fmt.Sprintf("cli_snap_%d", i),
			"app_secret":          "snap-secret-" + id,
			"verification_token":  "snap-vtoken-" + id,
			"encrypt_key":         "snap-ekey-" + id,
			"admin_open_id":       fmt.Sprintf("ou_snap_%d", i),
			"upload_url":          "https://up." + host,
			"upload_token":        "snap-upload-" + id,
		}
	}
	data, err := json.MarshalIndent(map[string]any{
		"default_lang": LangEN,
		"data_dir":     dir,
		"mail_domain":  "mx.snap.example",
		"apps":         apps,
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal test config: %v", err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write test config %q: %v", path, err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load(%s) = %v, want success", path, err)
	}
	return cfg
}

// snapField is one field of an App as the snapshot contract compares it: a
// string field by its bytes, a Credential by its value (Reveal) and by its
// identity. Copies of one snapshot share the Credential, so == holds between
// them (see Credential); a re-wrapped value with the same text is not a copy.
type snapField struct {
	name   string
	secret bool
	value  string
	cred   Credential
}

// snapFieldsOf walks every field of a in declaration order. It is driven by
// reflection on purpose: a field added to App joins the contract without anyone
// editing this test, and a field of a kind the contract cannot compare or rewrite
// (a slice, a map, a pointer: exactly the kinds through which a caller could
// reach shared state) is reported instead of being skipped.
func snapFieldsOf(a App) ([]snapField, error) {
	v := reflect.ValueOf(a)
	fields := make([]snapField, v.NumField())
	for i := range fields {
		f, sf := v.Field(i), v.Type().Field(i)
		switch {
		case sf.Type == snapCredentialType:
			c := f.Interface().(Credential)
			fields[i] = snapField{name: sf.Name, secret: true, value: c.Reveal(), cred: c}
		case sf.Type.Kind() == reflect.String:
			fields[i] = snapField{name: sf.Name, value: f.String()}
		default:
			return nil, fmt.Errorf("App.%s has type %s: the snapshot contract only knows string and"+
				" Credential fields; extend snapFieldsOf and snapMutate so the new field is covered", sf.Name, sf.Type)
		}
	}
	return fields, nil
}

// snapMustFields is snapFieldsOf for the test goroutine.
func snapMustFields(t *testing.T, a App) []snapField {
	t.Helper()
	fields, err := snapFieldsOf(a)
	if err != nil {
		t.Fatal(err)
	}
	return fields
}

// snapDiff lists every field in which got differs from want, or returns "". A
// credential field is named without either value (requirement 14.4). It never
// calls t, so the reader goroutines can use it.
func snapDiff(want, got App) string {
	wf, err := snapFieldsOf(want)
	if err != nil {
		return err.Error()
	}
	gf, err := snapFieldsOf(got)
	if err != nil {
		return err.Error()
	}
	var diffs []string
	for i := range wf {
		w, g := wf[i], gf[i]
		switch {
		case w.value != g.value && w.secret:
			diffs = append(diffs, w.name+" differs (values withheld)")
		case w.value != g.value:
			diffs = append(diffs, fmt.Sprintf("%s = %q, want %q", w.name, g.value, w.value))
		case w.secret && w.cred != g.cred:
			diffs = append(diffs, w.name+" holds the same value in a different Credential, so it is"+
				" not a copy of the same snapshot")
		}
	}
	return strings.Join(diffs, "; ")
}

// snapDiffApps compares two App lists element by element.
func snapDiffApps(want, got []App) string {
	if len(got) != len(want) {
		return fmt.Sprintf("%d App(s), want %d", len(got), len(want))
	}
	var diffs []string
	for i := range want {
		if d := snapDiff(want[i], got[i]); d != "" {
			diffs = append(diffs, fmt.Sprintf("[%d] (want %q): %s", i, want[i].ID, d))
		}
	}
	return strings.Join(diffs, "; ")
}

// snapRequireEveryFieldSet stops the test when a fixture App leaves a field
// empty: equality after a rewrite proves nothing about a field both reads would
// have left at its zero value anyway.
func snapRequireEveryFieldSet(t *testing.T, a App) {
	t.Helper()
	for _, f := range snapMustFields(t, a) {
		if f.value == "" {
			t.Fatalf("fixture App %q leaves %s empty: every field must hold a value", a.ID, f.name)
		}
	}
}

// snapMutate rewrites every field of *a through the only surface a caller has:
// assignment to the exported fields of its own copy. A Credential cannot be
// rewritten in place (its pointee is unexported and written only by
// NewCredential), so the field is replaced by a fresh Credential instead.
func snapMutate(t *testing.T, a *App) {
	t.Helper()
	v := reflect.ValueOf(a).Elem()
	for i := 0; i < v.NumField(); i++ {
		f, sf := v.Field(i), v.Type().Field(i)
		switch {
		case sf.Type == snapCredentialType:
			old := f.Interface().(Credential)
			f.Set(reflect.ValueOf(NewCredential(old.Reveal() + snapScribble)))
		case sf.Type.Kind() == reflect.String:
			f.SetString(f.String() + snapScribble)
		default:
			t.Fatalf("App.%s has type %s: extend snapMutate so the new field is rewritten", sf.Name, sf.Type)
		}
	}
}

// TestConfigAppSnapshotIsUnaffectedByCallerMutation pins the first half of the
// snapshot contract (requirements 1.9, 2.9): whatever a caller does to the App
// that Config.App returned, the next App(id) returns a value equal to the first
// one, field by field.
//
// Every field of every configured App is rewritten, through the only surface a
// caller has, before any App is read again, so a rewrite leaking into another
// App's snapshot is caught as well. The rewrite is checked to have changed every
// field, which rules out an equality explained by a field the test never
// touched. Fields are enumerated by reflection (snapFieldsOf), so an App field
// added later is covered without editing this test.
//
// The expected values are captured as field values before the rewrite and the
// re-read is compared with them and with an untouched copy of the first result.
// The copy also has to be == to the re-read: both are copies of one snapshot, so
// they share every Credential (see Credential).
//
// Validates: Requirements 2.44 (multi-app-support 1.9, 2.9)
func TestConfigAppSnapshotIsUnaffectedByCallerMutation(t *testing.T) {
	cfg := snapLoad(t)
	ids := cfg.AppIDs()
	if len(ids) != len(snapAppIDs) {
		t.Fatalf("cfg.AppIDs() = %v, want the %d fixture Apps", ids, len(snapAppIDs))
	}

	type entry struct {
		id         string
		got        App         // the value App(id) returned; rewritten below
		want       App         // an untouched copy of it
		wantFields []snapField // its field values, captured before the rewrite
	}
	entries := make([]entry, len(ids))
	for i, id := range ids {
		got, ok := cfg.App(id)
		if !ok || got.ID != id {
			t.Fatalf("cfg.App(%q) = (ID %q, found %t), want the configured App", id, got.ID, ok)
		}
		snapRequireEveryFieldSet(t, got)
		entries[i] = entry{id: id, got: got, want: got, wantFields: snapMustFields(t, got)}
	}

	for i := range entries {
		e := &entries[i]
		snapMutate(t, &e.got)
		after := snapMustFields(t, e.got)
		for j, f := range after {
			if f.value == e.wantFields[j].value {
				t.Fatalf("App(%q).%s still holds its loaded value after the rewrite: the rewrite must"+
					" change every field, or equality afterwards proves nothing", e.id, f.name)
			}
		}
	}

	apps := cfg.Apps()
	if len(apps) != len(entries) {
		t.Errorf("cfg.Apps() has %d App(s) after the rewrite, want %d", len(apps), len(entries))
	}
	for i, e := range entries {
		again, ok := cfg.App(e.id)
		if !ok {
			t.Errorf("cfg.App(%q) reports the configured App as unknown after the caller rewrote its copy", e.id)
			continue
		}
		gotFields := snapMustFields(t, again)
		for j, w := range e.wantFields {
			g := gotFields[j]
			switch {
			case g.value == w.value:
			case w.secret:
				t.Errorf("App(%q).%s changed after the caller rewrote its copy (values withheld)", e.id, w.name)
			default:
				t.Errorf("App(%q).%s = %q after the caller rewrote its copy, want the first result %q",
					e.id, w.name, g.value, w.value)
			}
		}
		if d := snapDiff(e.want, again); d != "" {
			t.Errorf("App(%q) after the rewrite differs from the first result: %s", e.id, d)
		}
		if again != e.want {
			t.Errorf("App(%q) after the rewrite is not == to the first result", e.id)
		}
		// The other accessor of the same snapshot is unaffected too.
		if i >= len(apps) {
			continue
		}
		if d := snapDiff(e.want, apps[i]); d != "" {
			t.Errorf("Apps()[%d] after the rewrite differs from the first App(%q): %s", i, e.id, d)
		}
	}
	if got := cfg.AppIDs(); !slices.Equal(got, ids) {
		t.Errorf("cfg.AppIDs() = %v after the rewrite, want %v", got, ids)
	}
}

// snapReader is one reader goroutine's record. Only its own goroutine writes it,
// and the test reads it after done.Wait, so it needs no lock.
type snapReader struct {
	apps, ids, hits, misses int
	failure                 string
}

// TestConfigAppConcurrentReadsAreRaceFreeAndConsistent pins the second half of
// the snapshot contract (requirements 1.9, 2.9): App, Apps and AppIDs may be
// called from any number of goroutines at once, and every call returns the same
// content.
//
// snapGoroutines goroutines are released together from one barrier, and each
// makes snapRounds rounds of Apps(), AppIDs(), App(id) for every configured id
// (starting from a different id per goroutine and round) and App(id) for an id
// that is not configured. Every result is compared with a baseline read before
// any goroutine started. Each goroutine then overwrites every element of both
// slices it got back, which a caller may do with a fresh copy. If an accessor
// handed out shared storage instead, those writes would race with the other
// goroutines' reads, and the comparisons would see the scribbles.
//
// The race detector checks the race-free half. Under -race (the command 2.44
// names) any unsynchronized conflicting access fails this test with "race
// detected during execution of test", whether or not the two accesses
// overlapped in time: goroutines released by one barrier are not ordered with
// respect to each other. This test checks the consistency half itself: each
// call is compared with the baseline, each goroutine's call counts show that
// every round ran, and a final read must still equal the baseline.
//
// Validates: Requirements 2.44, 3.4 (multi-app-support 1.9, 2.9)
func TestConfigAppConcurrentReadsAreRaceFreeAndConsistent(t *testing.T) {
	cfg := snapLoad(t)

	// The baseline is copied element by element, so it does not share storage
	// with whatever Apps() / AppIDs() handed out.
	baseApps := append([]App(nil), cfg.Apps()...)
	baseIDs := append([]string(nil), cfg.AppIDs()...)
	if len(baseApps) != len(snapAppIDs) || len(baseIDs) != len(snapAppIDs) {
		t.Fatalf("baseline: %d App(s) and %d App_ID(s), want %d of each",
			len(baseApps), len(baseIDs), len(snapAppIDs))
	}
	baseByID := make(map[string]App, len(baseIDs))
	for i, id := range baseIDs {
		if i > 0 && !(baseIDs[i-1] < id) {
			t.Fatalf("baseline: AppIDs() = %v is not strictly ascending", baseIDs)
		}
		if baseApps[i].ID != id {
			t.Fatalf("baseline: Apps()[%d].ID = %q but AppIDs()[%d] = %q", i, baseApps[i].ID, i, id)
		}
		snapRequireEveryFieldSet(t, baseApps[i])
		app, ok := cfg.App(id)
		if !ok {
			t.Fatalf("baseline: cfg.App(%q) reports the configured App as unknown", id)
		}
		if d := snapDiff(baseApps[i], app); d != "" {
			t.Fatalf("baseline: cfg.App(%q) differs from Apps()[%d]: %s", id, i, d)
		}
		baseByID[id] = app
	}
	if _, ok := baseByID[snapMissingID]; ok {
		t.Fatalf("baseline: %q is configured; it must name an App the fixture does not have", snapMissingID)
	}

	readers := make([]snapReader, snapGoroutines)
	start := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(snapGoroutines)
	done.Add(snapGoroutines)
	for g := range readers {
		go func(g int, r *snapReader) {
			defer done.Done()
			ready.Done()
			<-start
			fail := func(round int, format string, args ...any) {
				r.failure = fmt.Sprintf("goroutine %d, round %d: ", g, round) + fmt.Sprintf(format, args...)
			}
			for round := 0; round < snapRounds; round++ {
				apps := cfg.Apps()
				r.apps++
				if d := snapDiffApps(baseApps, apps); d != "" {
					fail(round, "Apps() differs from the baseline: %s", d)
					return
				}
				ids := cfg.AppIDs()
				r.ids++
				if !slices.Equal(ids, baseIDs) {
					fail(round, "AppIDs() = %v, want %v", ids, baseIDs)
					return
				}
				for k := range baseIDs {
					id := baseIDs[(g+round+k)%len(baseIDs)]
					app, ok := cfg.App(id)
					r.hits++
					if !ok {
						fail(round, "App(%q) reports the configured App as unknown", id)
						return
					}
					if d := snapDiff(baseByID[id], app); d != "" {
						fail(round, "App(%q) differs from the baseline: %s", id, d)
						return
					}
				}
				miss, ok := cfg.App(snapMissingID)
				r.misses++
				if ok || miss != (App{}) {
					fail(round, "App(%q) = (ID %q, found %t), want the zero App and false", snapMissingID, miss.ID, ok)
					return
				}
				// A caller owns the slices it got back.
				for i := range apps {
					apps[i] = App{ID: snapScribble}
				}
				for i := range ids {
					ids[i] = snapScribble
				}
			}
		}(g, &readers[g])
	}
	ready.Wait()
	close(start)
	done.Wait()

	for g, r := range readers {
		if r.failure != "" {
			t.Error(r.failure)
			continue
		}
		if r.apps != snapRounds || r.ids != snapRounds || r.misses != snapRounds ||
			r.hits != snapRounds*len(baseIDs) {
			t.Errorf("goroutine %d made %d Apps(), %d AppIDs(), %d App(configured) and %d App(missing) call(s),"+
				" want %d, %d, %d and %d", g, r.apps, r.ids, r.hits, r.misses,
				snapRounds, snapRounds, snapRounds*len(baseIDs), snapRounds)
		}
	}

	if d := snapDiffApps(baseApps, cfg.Apps()); d != "" {
		t.Errorf("Apps() after the concurrent reads differs from the baseline: %s", d)
	}
	if got := cfg.AppIDs(); !slices.Equal(got, baseIDs) {
		t.Errorf("AppIDs() after the concurrent reads = %v, want %v", got, baseIDs)
	}
	for _, id := range baseIDs {
		if app, ok := cfg.App(id); !ok || snapDiff(baseByID[id], app) != "" {
			t.Errorf("App(%q) after the concurrent reads differs from the baseline (found %t): %s",
				id, ok, snapDiff(baseByID[id], app))
		}
	}
}
