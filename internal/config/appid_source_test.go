// multi-app-support-remediation 2.46 / 3.36 (remediation invariant RI10): the
// source-level guard of Source_Spec invariant I8 and requirement 4.14 — every
// App_ID comparison is Go's `==`. No case folding, no Unicode normalization, and
// no trimming anywhere except the one whitespace trim at configuration load.
//
// ValidAppID admitting only the lowercase form removes the ambiguity at the
// door; this file makes sure no later layer reintroduces it. Before it existed
// the invariant held (review F-049: invariant I8 judged conformant) but nothing
// would fail if a strings.EqualFold or a runtime strings.TrimSpace crept into an
// App_ID comparison.
//
// What is scanned: every NON-test .go file of the module, resolved by the shared
// testutil.ModuleSourceFiles (module root located from go.mod, then
// filepath.WalkDir), the same scan root internal/db's sql_source_test.go and
// migrate_schema_test.go use. No package directory is excluded.
//
// What is forbidden — a call that applies one of these operations to an App_ID:
//
//   - case folding: EqualFold, ToLower, ToUpper, ToTitle, the *Special variants,
//     unicode.SimpleFold, strings/bytes.Title, and golang.org/x/text/cases;
//   - Unicode normalization: golang.org/x/text/unicode/norm (NFC / NFD / NFKC /
//     NFKD), IDNA mapping (idna, ToASCII / ToUnicode — IDNA case-maps and
//     NFC-normalizes), the module's own internal/normalize, and any callee
//     whose name starts with "normalize";
//   - trimming: TrimSpace and its whitespace relatives Trim, TrimLeft,
//     TrimRight, TrimFunc, TrimLeftFunc, TrimRightFunc.
//
// The names are matched per segment of the callee, so strings.ToLower,
// bytes.ToLower, unicode.ToLower and a method spelled ToLower all count, and an
// operation passed as a function value (strings.Map(unicode.ToLower, appID))
// counts too. TrimPrefix / TrimSuffix are deliberately not in the list: they
// remove a fixed affix rather than normalize a form, and the module's one use
// that involves an App_ID (internal/io/registry.go invalidAppLogTag) passes the
// App_ID as the affix, not as the value being transformed.
//
// What is an App_ID — the scan is syntactic and name-based, because App_ID is
// a plain string (Source_Spec design "2.1 为什么是 string") and has no type to
// look for:
//
//   - a name (identifier, selected field, called function) is an App_ID when,
//     lower-cased without underscores, it is "id", "ids" or "rawid", or
//     contains "appid": appID, AppIDs(), rt.App.ID, d.id, DefaultAppID. That
//     also covers Lark_App_ID (LarkAppID), on purpose: requirement 15.8 gives it
//     the same discipline (trimmed at load, compared case-sensitively), and no
//     production call trims or folds it outside the load pipeline;
//   - a selector is judged by its last name only: rt.App.UploadURL is not an
//     App_ID even though rt.App carries one, and cfg.App(appID).Name is a name;
//   - a local identifier bound to an App_ID value — by assignment, by ranging
//     over an App_ID collection, as a closure parameter of a call over one, or
//     as a parameter of an App_ID-named function such as ValidAppID — is an
//     App_ID for the rest of its declaration (flow-insensitive, by name).
//
// A forbidden call is about an App_ID when an argument mentions one (also
// inside a conversion, a concatenation or a nested call), or when its result
// is delivered into one: assigned to an App_ID, stored in an App_ID field of a
// composite literal, returned by an App_ID-named function, or passed to one.
//
// The one exemption, aidsrcLoadTimeTrim, is the load-time trim requirement
// 4.14 allows ("除配置加载期首尾空白裁剪之外"), keyed by file, function, call
// text and reason, not by directory. It can only ever exempt a
// strings.TrimSpace, its function must be reachable from Load inside
// internal/config, and it must match exactly one call, so it cannot rot or
// widen silently. Adding entries is not a remedy for a failure: the Source_Spec
// design names exactly one load-time trim.
//
// Limits, stated so they are not mistaken for coverage: the scan is
// intra-procedural (a helper that folds a parameter it does not call an App_ID
// is out of its sight), and it does not follow function values stored in
// variables. TestAppIDComparisonRuleSelfCheck pins what it does detect, one
// constructed counterexample per operation class and per route, each with a
// defect-free twin that must pass.
//
// Every package-level identifier in this file is prefixed `aidsrc`.
package config

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/testutil"
)

// aidsrcClass is one of the three transformations requirement 4.14 forbids.
type aidsrcClass string

const (
	aidsrcFold aidsrcClass = "case folding"
	aidsrcNorm aidsrcClass = "Unicode normalization"
	aidsrcTrim aidsrcClass = "trimming"
)

var aidsrcClasses = []aidsrcClass{aidsrcFold, aidsrcNorm, aidsrcTrim}

var (
	// aidsrcFoldOps are case-folding operations, by exact name. strings.Title /
	// bytes.Title are matched only when qualified (see aidsrcSegmentClass),
	// because a bare Title is an ordinary method name elsewhere.
	aidsrcFoldOps = map[string]bool{
		"EqualFold": true, "ToLower": true, "ToUpper": true, "ToTitle": true,
		"ToLowerSpecial": true, "ToUpperSpecial": true, "ToTitleSpecial": true,
		"SimpleFold": true,
	}

	// aidsrcNormForms are normalization forms and IDNA conversions, by exact
	// name; aidsrcNormPackages are packages whose every call normalizes.
	aidsrcNormForms    = map[string]bool{"NFC": true, "NFD": true, "NFKC": true, "NFKD": true, "ToASCII": true, "ToUnicode": true}
	aidsrcNormPackages = map[string]bool{"norm": true, "normalize": true, "idna": true}

	// aidsrcTrimOps are whitespace-trimming operations, by exact name.
	aidsrcTrimOps = map[string]bool{
		"TrimSpace": true, "Trim": true, "TrimLeft": true, "TrimRight": true,
		"TrimFunc": true, "TrimLeftFunc": true, "TrimRightFunc": true,
	}

	aidsrcSpaceRe = regexp.MustCompile(`\s+`)
)

// aidsrcExemptKey identifies one call by where it is and what it says, the way
// sqlsrcExempt identifies a statement by its text: it stops matching the moment
// the call is moved, reworded or given another reason.
type aidsrcExemptKey struct {
	file string // module-relative, slash-separated
	fn   string // enclosing declaration, as aidsrcFuncName spells it
	call string // the call, as aidsrcRender prints it
	via  string // why it is about an App_ID, as the scan reports it
}

// aidsrcLoadTimeTrim is the complete list of App_ID transformations the
// specification allows. Requirement 4.14 permits exactly one — the whitespace
// trim at configuration load — and the Source_Spec design ("2.2 比较语义") names
// its one site: "唯一的裁剪发生在配置加载期（strings.TrimSpace(raw id)）".
// Requirements 2.1 and 2.2 judge the id "去首尾空白后", which is this value.
var aidsrcLoadTimeTrim = map[aidsrcExemptKey]string{
	{
		file: "internal/config/apps_parse.go",
		fn:   "parseAppDraft",
		call: "strings.TrimSpace(s)",
		via:  "assigned to d.id",
	}: "requirement 4.14: the only App_ID transformation allowed is the whitespace trim at configuration load; " +
		"parseAppDraft (Load -> parseApps -> parseAppDraft) trims the decoded `id` once, and requirements 2.1 / 2.2 " +
		"validate and de-duplicate that trimmed value",
}

// aidsrcLoadEntry is the configuration loader's entry point; an exempt trim's
// function must be reachable from it within internal/config.
const (
	aidsrcLoadEntry   = "Load"
	aidsrcLoadPackage = "internal/config"
)

// aidsrcAppIDPackages are the packages that hold requirement 4.14's comparison
// sites (configuration de-duplication, SQL equality conditions, routing-map
// lookup, administrator check, cache keys). Each must contribute recognized
// App_ID names, so a renaming that blinds the name rule in one of them is loud.
var aidsrcAppIDPackages = []string{"cmd/bot", "internal/config", "internal/db", "internal/io", "internal/lark"}

// The module currently yields 653 recognized App_ID names and 95 calls of a
// forbidden operation, App_ID or not (10 case folding, 22 normalization, 63
// trimming). The floors keep a margin of about 10%, so a scanner that stops
// recognizing either side fails instead of passing on an empty conjunction.
const (
	aidsrcMinAppIDRefs = 590
	aidsrcMinOpCalls   = 85
)

// aidsrcOp is a forbidden operation as it is spelled at the call site.
type aidsrcOp struct {
	name  string
	class aidsrcClass
}

// aidsrcHit is one call that applies a forbidden operation to an App_ID.
type aidsrcHit struct {
	file string
	line int
	fn   string
	call string
	op   aidsrcOp
	via  []string // why the call is about an App_ID, arguments first
}

func (h aidsrcHit) exemptKey() aidsrcExemptKey {
	return aidsrcExemptKey{file: h.file, fn: h.fn, call: h.call, via: strings.Join(h.via, "; ")}
}

// aidsrcScan is what one file contributes to the module-wide verdict.
type aidsrcScan struct {
	hits      []aidsrcHit
	opCalls   map[aidsrcClass]int // calls of a forbidden operation, App_ID or not
	appIDRefs int                 // names the name rule recognizes as an App_ID
}

// ---------------------------------------------------------------------------
// Requirement 4.14 / invariant I8 — the module-wide scan
// ---------------------------------------------------------------------------

// TestAppIDComparisonUsesPlainEquality asserts that no non-test source file of
// the module applies case folding, Unicode normalization or trimming to an
// App_ID, except the single load-time trim of aidsrcLoadTimeTrim
// (multi-app-support-remediation 2.46; requirement 4.14, invariant I8).
func TestAppIDComparisonUsesPlainEquality(t *testing.T) {
	root, files := testutil.ModuleSourceFiles(t)

	var (
		hits      []aidsrcHit
		opCalls   = map[aidsrcClass]int{}
		appIDRefs int
		perPkg    = map[string]int{}
	)
	for _, file := range files {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		scan, err := aidsrcScanSource(file, src)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		hits = append(hits, scan.hits...)
		for c, n := range scan.opCalls {
			opCalls[c] += n
		}
		appIDRefs += scan.appIDRefs
		perPkg[path.Dir(file)] += scan.appIDRefs
	}

	violations, used := aidsrcViolations(hits)
	for _, v := range violations {
		t.Errorf("%s:%d in %s: %s applies %s to an App_ID (%s):\n\t%s\n"+
			"requirement 4.14 / invariant I8: App_IDs are compared with Go's == as they are: no case folding, "+
			"no Unicode normalization, no trimming outside configuration loading (ValidAppID already admits only "+
			"the lowercase form, so there is nothing to fold)",
			v.file, v.line, v.fn, v.op.name, v.op.class, strings.Join(v.via, "; "), v.call)
	}

	t.Run("the load-time trim exemption is justified and used", func(t *testing.T) {
		if len(aidsrcLoadTimeTrim) != 1 {
			t.Errorf("aidsrcLoadTimeTrim has %d entries, want exactly 1: the Source_Spec design names one load-time "+
				"trim of the App_ID (strings.TrimSpace(raw id)) and requirement 4.14 allows no other transformation",
				len(aidsrcLoadTimeTrim))
		}
		for key, why := range aidsrcLoadTimeTrim {
			if !strings.HasPrefix(key.file, aidsrcLoadPackage+"/") {
				t.Errorf("exemption %+v lies outside %s, so it is not configuration loading", key, aidsrcLoadPackage)
			}
			if !strings.HasPrefix(key.call, "strings.TrimSpace(") {
				t.Errorf("exemption %+v is not a strings.TrimSpace: requirement 4.14 allows only the whitespace trim", key)
			}
			if !strings.Contains(why, "4.14") {
				t.Errorf("exemption %+v does not cite requirement 4.14 as its authority: %q", key, why)
			}
			if p := aidsrcLoadPath(t, root, files, key.fn); p == nil {
				t.Errorf("exemption %+v: %s is not reachable from %s within %s, so it is not a load-time trim",
					key, key.fn, aidsrcLoadEntry, aidsrcLoadPackage)
			} else {
				t.Logf("exempt load-time trim %s in %s, reached as %s", key.call, key.file, strings.Join(p, " -> "))
			}
			if n := used[key]; n != 1 {
				t.Errorf("exemption %+v matched %d call(s), want exactly 1 (reword it or drop it)\n\treason on file: %s",
					key, n, why)
			}
		}
	})

	t.Run("the scan is not vacuous", func(t *testing.T) {
		if appIDRefs < aidsrcMinAppIDRefs {
			t.Errorf("only %d App_ID name(s) recognized across %d file(s), want at least %d: the name rule no longer "+
				"sees the module's App_IDs, so the scan would pass for the wrong reason", appIDRefs, len(files), aidsrcMinAppIDRefs)
		}
		for _, pkg := range aidsrcAppIDPackages {
			if perPkg[pkg] == 0 {
				t.Errorf("no App_ID name recognized in %s, which holds requirement 4.14 comparison sites", pkg)
			}
		}
		total := 0
		for _, c := range aidsrcClasses {
			total += opCalls[c]
			if opCalls[c] == 0 {
				t.Errorf("no %s call recognized anywhere in the module: the operation rule for that class is not "+
					"exercised by real code", c)
			}
		}
		if total < aidsrcMinOpCalls {
			t.Errorf("only %d forbidden-operation call(s) recognized, want at least %d: the operation rule no longer "+
				"sees the module's calls", total, aidsrcMinOpCalls)
		}
		t.Logf("scanned %d non-test file(s): %d App_ID name(s), %d forbidden-operation call(s) (%s %d, %s %d, %s %d), "+
			"%d about an App_ID, %d exempt",
			len(files), appIDRefs, total, aidsrcFold, opCalls[aidsrcFold], aidsrcNorm, opCalls[aidsrcNorm],
			aidsrcTrim, opCalls[aidsrcTrim], len(hits), len(hits)-len(violations))
	})
}

// ---------------------------------------------------------------------------
// Self-check (remediation invariant RI7, the TestSQLSourceRuleSelfCheck form)
// ---------------------------------------------------------------------------

// aidsrcSelfCase is one constructed violation and its defect-free twin. The
// twin differs only in the defect, so "bad is reported, good is not" shows the
// report is caused by the defect.
type aidsrcSelfCase struct {
	name  string
	bad   string
	good  string
	class aidsrcClass
	via   string
}

// TestAppIDComparisonRuleSelfCheck feeds constructed violations to the same
// two functions the module scan uses (aidsrcScanSource, aidsrcViolations) and
// requires each to be reported — with the right class and the right reason —
// while its twin is not. The module is clean today, so without this the scan
// above could be blind and still pass (requirement 3.36: "以免成为空规则").
func TestAppIDComparisonRuleSelfCheck(t *testing.T) {
	const runtimeFile = "internal/lark/aidsrc_selfcheck.go"

	run := func(t *testing.T, cases []aidsrcSelfCase) {
		t.Helper()
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				hits, violations, _ := aidsrcSelfCheckScan(t, runtimeFile, c.bad)
				if !aidsrcReported(violations, c.class, c.via) {
					t.Errorf("the scan did not report %s with reason %q in:\n\t%s\nhits: %v",
						c.class, c.via, c.bad, aidsrcDescribe(hits))
				}
				if hits, _, _ := aidsrcSelfCheckScan(t, runtimeFile, c.good); len(hits) != 0 {
					t.Errorf("the defect-free twin was reported, so the report above is not caused by the defect:\n\t%s\nhits: %v",
						c.good, aidsrcDescribe(hits))
				}
			})
		}
	}

	// Validates: Requirements 2.46, 3.36
	t.Run("each forbidden operation is detectable", func(t *testing.T) {
		run(t, []aidsrcSelfCase{
			{
				name:  "strings.EqualFold",
				bad:   `func owns(appID, other string) bool { return strings.EqualFold(appID, other) }`,
				good:  `func owns(appID, other string) bool { return appID == other }`,
				class: aidsrcFold, via: "argument appID",
			},
			{
				name:  "strings.ToLower on Bot.AppID()",
				bad:   `func (b *Bot) owns(x string) bool { return strings.ToLower(b.AppID()) == x }`,
				good:  `func (b *Bot) owns(x string) bool { return b.AppID() == x }`,
				class: aidsrcFold, via: "argument b.AppID()",
			},
			{
				name:  "strings.ToUpper on a snapshot's ID",
				bad:   `func key(rt *AppRuntime) string { return strings.ToUpper(rt.App.ID) }`,
				good:  `func key(rt *AppRuntime) string { return rt.App.ID }`,
				class: aidsrcFold, via: "argument rt.App.ID",
			},
			{
				name:  "bytes.EqualFold through a conversion",
				bad:   `func owns(appID string, raw []byte) bool { return bytes.EqualFold([]byte(appID), raw) }`,
				good:  `func owns(appID string, raw []byte) bool { return bytes.Equal([]byte(appID), raw) }`,
				class: aidsrcFold, via: "argument appID",
			},
			{
				name:  "x/text/cases",
				bad:   `func key(appID string) string { return cases.Fold().String(appID) }`,
				good:  `func key(appID string) string { return appID }`,
				class: aidsrcFold, via: "argument appID",
			},
			{
				name:  "a folding function passed by value",
				bad:   `func key(appID string) string { return strings.Map(unicode.ToLower, appID) }`,
				good:  `func key(appID string) string { return strings.Map(keep, appID) }`,
				class: aidsrcFold, via: "argument appID",
			},
			{
				name:  "norm.NFC",
				bad:   `func key(appID string) string { return norm.NFC.String(appID) }`,
				good:  `func key(appID string) string { return appID }`,
				class: aidsrcNorm, via: "argument appID",
			},
			{
				name:  "the module's own normalizer",
				bad:   `func key(app config.App) (string, error) { return normalize.Domain(app.ID) }`,
				good:  `func key(app config.App) (string, error) { return normalize.Domain(app.MailDomain) }`,
				class: aidsrcNorm, via: "argument app.ID",
			},
			{
				name:  "IDNA mapping",
				bad:   `func key(appID string) (string, error) { return idna.Lookup.ToASCII(appID) }`,
				good:  `func key(host string) (string, error) { return idna.Lookup.ToASCII(host) }`,
				class: aidsrcNorm, via: "argument appID",
			},
			{
				name:  "strings.TrimSpace at run time",
				bad:   `func (b *Bot) owns(x string) bool { return strings.TrimSpace(b.app.ID) == x }`,
				good:  `func (b *Bot) owns(x string) bool { return b.app.ID == x }`,
				class: aidsrcTrim, via: "argument b.app.ID",
			},
			{
				name:  "strings.Trim with a whitespace cutset",
				bad:   `func key(appID string) string { return strings.Trim(appID, " \t") }`,
				good:  `func key(appID string) string { return appID }`,
				class: aidsrcTrim, via: "argument appID",
			},
		})
	})

	// Validates: Requirements 2.46, 3.36
	t.Run("each route to an App_ID is detectable", func(t *testing.T) {
		run(t, []aidsrcSelfCase{
			{
				name:  "result assigned to an App_ID",
				bad:   `func f(raw string) { appID := strings.ToLower(raw); use(appID) }`,
				good:  `func f(raw string) { lang := strings.ToLower(raw); use(lang) }`,
				class: aidsrcFold, via: "assigned to appID",
			},
			{
				name:  "result stored in an App_ID field",
				bad:   `func f(raw string) config.App { return config.App{ID: strings.TrimSpace(raw)} }`,
				good:  `func f(raw string) config.App { return config.App{Name: strings.TrimSpace(raw)} }`,
				class: aidsrcTrim, via: "stored in field ID",
			},
			{
				name:  "result returned by an App_ID function",
				bad:   `func canonicalAppID(raw string) string { return strings.ToLower(raw) }`,
				good:  `func canonicalLang(raw string) string { return strings.ToLower(raw) }`,
				class: aidsrcFold, via: "returned by canonicalAppID",
			},
			{
				name:  "result passed to an App_ID function",
				bad:   `func f(raw string) error { return requireAppID(strings.TrimSpace(raw)) }`,
				good:  `func f(raw string) error { return requireAppID(raw) }`,
				class: aidsrcTrim, via: "passed to requireAppID",
			},
			{
				name:  "a local bound to an App_ID",
				bad:   `func f(rt *AppRuntime, x string) bool { owner := rt.App.ID; return strings.EqualFold(owner, x) }`,
				good:  `func f(rt *AppRuntime, x string) bool { owner := rt.App.ID; return owner == x }`,
				class: aidsrcFold, via: "argument owner",
			},
			{
				name: "a range variable over App_IDs",
				bad: `func f(cfg *Config, want string) bool {
	for _, s := range cfg.AppIDs() {
		if strings.EqualFold(s, want) {
			return true
		}
	}
	return false
}`,
				good: `func f(cfg *Config, want string) bool {
	for _, s := range cfg.AppIDs() {
		if s == want {
			return true
		}
	}
	return false
}`,
				class: aidsrcFold, via: "argument s",
			},
			{
				name:  "a closure parameter over App_IDs",
				bad:   `func f(ids []string, want string) bool { return slices.ContainsFunc(ids, func(s string) bool { return strings.EqualFold(s, want) }) }`,
				good:  `func f(ids []string, want string) bool { return slices.ContainsFunc(ids, func(s string) bool { return s == want }) }`,
				class: aidsrcFold, via: "argument s",
			},
			{
				name:  "a parameter of an App_ID function",
				bad:   `func ValidAppID(s string) bool { s = strings.TrimSpace(s); return len(s) > 0 }`,
				good:  `func ValidAppID(s string) bool { return len(s) > 0 }`,
				class: aidsrcTrim, via: "argument s",
			},
		})
	})

	// The precision side, from the module's own shapes: each of these calls a
	// forbidden operation (or touches an App_ID) without transforming an App_ID,
	// and must not be reported. Without this, a rule that flags every call would
	// pass every case above.
	t.Run("other values and plain equality pass", func(t *testing.T) {
		for _, src := range []string{
			// internal/db/db.go: folding a PRAGMA result, not an App_ID.
			`func f(journalMode string) bool { return strings.EqualFold(journalMode, "wal") }`,
			// internal/io/registry.go: the App_ID is the affix of an affix
			// removal, and TrimPrefix is not a forbidden operation.
			`func f(app config.App) string { return "app=" + strconv.Quote(app.ID) + strings.TrimPrefix(app.LogTag(), "app="+app.ID) }`,
			// internal/upload/upload.go: a field of an App, not its ID.
			`func f(app config.App) string { return strings.TrimRight(app.UploadURL, "/") }`,
			// internal/lark/broadcast.go and internal/io/handle.go: identifiers
			// that end in "ID" / "id" without being App_IDs.
			`func f(rawRequestID, uuid string) (string, string) { return strings.TrimSpace(rawRequestID), strings.TrimSpace(uuid) }`,
			// A value looked up BY App_ID is not an App_ID.
			`func f(cfg *Config, appID string) string { a, _ := cfg.App(appID); return strings.ToLower(cfg.mustApp(appID).Name) + a.Name }`,
			// internal/io/domain_ops.go: normalizing a domain.
			`func f(rawDomain string) (string, error) { return normalize.Domain(rawDomain) }`,
			// Plain equality and membership.
			`func f(appID, other string, ids []string) bool { return appID == other || slices.Contains(ids, other) }`,
		} {
			if hits, _, _ := aidsrcSelfCheckScan(t, runtimeFile, src); len(hits) != 0 {
				t.Errorf("a call that does not transform an App_ID was reported:\n\t%s\nhits: %v", src, aidsrcDescribe(hits))
			}
		}
	})

	// Validates: Requirements 2.46, 3.36
	t.Run("the load-time trim is exempt only where it is listed", func(t *testing.T) {
		var key aidsrcExemptKey
		for k := range aidsrcLoadTimeTrim {
			key = k
		}
		decl := func(fn, rhs string) string {
			return "func " + fn + "(index int, elem json.RawMessage) (appDraft, error) {\n" +
				"\tvar s string\n" +
				"\td.id = " + rhs + "\n" +
				"\treturn d, nil\n}"
		}

		// At its listed position the call is detected — so the exemption, not
		// blindness, is why the module scan passes it — and exempted.
		hits, violations, used := aidsrcSelfCheckScan(t, key.file, decl(key.fn, key.call))
		if len(hits) != 1 || len(violations) != 0 || used[key] != 1 {
			t.Errorf("at its listed position the load-time trim gave %d hit(s), %d violation(s), exemption used %d time(s); "+
				"want 1, 0, 1\nhits: %v", len(hits), len(violations), used[key], aidsrcDescribe(hits))
		}

		for _, c := range []struct {
			name, file, fn, rhs string
			class               aidsrcClass
		}{
			{"same call in another function", key.file, "parseLater", key.call, aidsrcTrim},
			{"same call in a run-time package", "internal/lark/bot.go", key.fn, key.call, aidsrcTrim},
			{"case folding at the listed position", key.file, key.fn, "strings.ToLower(s)", aidsrcFold},
		} {
			_, violations, _ := aidsrcSelfCheckScan(t, c.file, decl(c.fn, c.rhs))
			if !aidsrcReported(violations, c.class, key.via) {
				t.Errorf("%s: %s in %s / %s was exempted, want it reported as %s",
					c.name, c.rhs, c.file, c.fn, c.class)
			}
		}
	})

	t.Run("the name rule", func(t *testing.T) {
		for _, name := range []string{"appID", "AppID", "appIDs", "AppIDs", "ID", "id", "ids", "rawID", "DefaultAppID", "ownerAppID", "app_id", "LarkAppID"} {
			if !aidsrcIsAppIDName(name) {
				t.Errorf("aidsrcIsAppIDName(%q) = false, want true: the module spells App_IDs this way", name)
			}
		}
		for _, name := range []string{"requestID", "RequestID", "larkID", "openID", "AdminOpenID", "uuid", "uid", "idx", "OwnerIdx", "idIsStr", "lang", "UploadURL", "app"} {
			if aidsrcIsAppIDName(name) {
				t.Errorf("aidsrcIsAppIDName(%q) = true, want false: it is not an App_ID", name)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// The scanner
// ---------------------------------------------------------------------------

// aidsrcIsAppIDName is the name rule: lower-cased without underscores, the
// name is "id", "ids" or "rawid", or contains "appid".
func aidsrcIsAppIDName(name string) bool {
	n := strings.ToLower(strings.ReplaceAll(name, "_", ""))
	switch n {
	case "id", "ids", "rawid":
		return true
	}
	return strings.Contains(n, "appid")
}

// aidsrcScanSource parses one file and returns the forbidden-operation calls
// that are about an App_ID, with the counters the non-vacuity floors read.
// Both tests call it: the module scan with real files, the self-check with
// constructed ones.
func aidsrcScanSource(file string, src []byte) (aidsrcScan, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		return aidsrcScan{}, err
	}
	scan := aidsrcScan{opCalls: map[aidsrcClass]int{}}
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && aidsrcIsAppIDName(id.Name) {
			scan.appIDRefs++
		}
		return true
	})
	for _, decl := range f.Decls {
		aidsrcNewScope(fset, decl).scan(file, decl, &scan)
	}
	return scan, nil
}

// aidsrcViolations removes the exempt load-time trim from hits. An exemption
// applies only to a strings.TrimSpace, so even a listed position cannot
// exempt a fold or a normalization. used counts the calls each entry matched.
func aidsrcViolations(hits []aidsrcHit) (violations []aidsrcHit, used map[aidsrcExemptKey]int) {
	used = map[aidsrcExemptKey]int{}
	for _, h := range hits {
		key := h.exemptKey()
		if _, ok := aidsrcLoadTimeTrim[key]; ok && h.op.class == aidsrcTrim && h.op.name == "strings.TrimSpace" {
			used[key]++
			continue
		}
		violations = append(violations, h)
	}
	return violations, used
}

// aidsrcScope is one top-level declaration and the local names in it that are
// bound to an App_ID.
type aidsrcScope struct {
	fset      *token.FileSet
	fn        string
	fnIsAppID bool
	tainted   map[string]bool
}

func aidsrcNewScope(fset *token.FileSet, decl ast.Decl) *aidsrcScope {
	s := &aidsrcScope{fset: fset, fn: "package scope", tainted: map[string]bool{}}
	if fd, ok := decl.(*ast.FuncDecl); ok {
		s.fn = aidsrcFuncName(fd)
		if aidsrcIsAppIDName(fd.Name.Name) {
			s.fnIsAppID = true
			for _, field := range fd.Type.Params.List {
				for _, name := range field.Names {
					s.tainted[name.Name] = true
				}
			}
		}
	}
	s.propagate(decl)
	return s
}

// propagate marks, until nothing changes, every local name bound to an App_ID
// value: by assignment or var declaration, by ranging over an App_ID
// collection, or as a parameter of a closure passed to a call over one.
func (s *aidsrcScope) propagate(decl ast.Node) {
	for changed := true; changed; {
		changed = false
		mark := func(name string) {
			if name != "_" && !s.tainted[name] {
				s.tainted[name] = true
				changed = true
			}
		}
		bind := func(lhs, rhs ast.Expr) {
			if id, ok := lhs.(*ast.Ident); ok {
				if _, ok := s.denotes(rhs); ok {
					mark(id.Name)
				}
			}
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, l := range x.Lhs {
					bind(l, aidsrcPaired(x.Rhs, i))
				}
			case *ast.ValueSpec:
				for i, name := range x.Names {
					bind(name, aidsrcPaired(x.Values, i))
				}
			case *ast.RangeStmt:
				bind(x.Key, x.X)
				bind(x.Value, x.X)
			case *ast.CallExpr:
				over := false
				for _, a := range x.Args {
					if _, ok := s.denotes(a); ok {
						over = true
					}
				}
				for _, a := range x.Args {
					if lit, ok := a.(*ast.FuncLit); ok && over {
						for _, field := range lit.Type.Params.List {
							for _, name := range field.Names {
								mark(name.Name)
							}
						}
					}
				}
			}
			return true
		})
	}
}

// scan records every forbidden-operation call of decl, and those about an
// App_ID as hits.
func (s *aidsrcScope) scan(file string, decl ast.Decl, out *aidsrcScan) {
	sinks := map[*ast.CallExpr][]string{}
	deliver := func(e ast.Expr, why string) {
		aidsrcEachCall(e, func(c *ast.CallExpr) {
			if _, ok := aidsrcOpOf(c); ok {
				sinks[c] = append(sinks[c], why)
			}
		})
	}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, l := range x.Lhs {
				if ref, ok := s.denotes(l); ok {
					deliver(aidsrcPaired(x.Rhs, i), "assigned to "+ref)
				}
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if ref, ok := s.denotes(name); ok {
					deliver(aidsrcPaired(x.Values, i), "assigned to "+ref)
				}
			}
		case *ast.KeyValueExpr:
			if k, ok := x.Key.(*ast.Ident); ok && aidsrcIsAppIDName(k.Name) {
				deliver(x.Value, "stored in field "+k.Name)
			}
		case *ast.ReturnStmt:
			if s.fnIsAppID {
				for _, r := range x.Results {
					deliver(r, "returned by "+s.fn)
				}
			}
		case *ast.CallExpr:
			if aidsrcIsAppIDName(aidsrcCalleeName(x.Fun)) {
				for _, a := range x.Args {
					deliver(a, "passed to "+aidsrcRender(s.fset, x.Fun))
				}
			}
		}
		return true
	})

	ast.Inspect(decl, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		op, ok := aidsrcOpOf(call)
		if !ok {
			return true
		}
		out.opCalls[op.class]++
		var via []string
		for _, a := range call.Args {
			if ref, ok := s.mentions(a); ok {
				via = append(via, "argument "+ref)
			}
		}
		via = append(via, sinks[call]...)
		if len(via) > 0 {
			out.hits = append(out.hits, aidsrcHit{
				file: file,
				line: s.fset.Position(call.Pos()).Line,
				fn:   s.fn,
				call: aidsrcRender(s.fset, call),
				op:   op,
				via:  via,
			})
		}
		return true
	})
}

// denotes reports whether e's value is itself an App_ID (or a collection of
// them, or a string built from one), and how it is spelled.
func (s *aidsrcScope) denotes(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.Ident:
		if x.Name != "_" && (aidsrcIsAppIDName(x.Name) || s.tainted[x.Name]) {
			return x.Name, true
		}
	case *ast.SelectorExpr:
		if aidsrcIsAppIDName(x.Sel.Name) {
			return aidsrcRender(s.fset, x), true
		}
	case *ast.CallExpr:
		if aidsrcIsAppIDName(aidsrcCalleeName(x.Fun)) {
			return aidsrcRender(s.fset, x), true
		}
		if aidsrcIsConversion(x) {
			return s.denotes(x.Args[0])
		}
	case *ast.IndexExpr:
		return s.denotes(x.X)
	case *ast.SliceExpr:
		return s.denotes(x.X)
	case *ast.ParenExpr:
		return s.denotes(x.X)
	case *ast.StarExpr:
		return s.denotes(x.X)
	case *ast.UnaryExpr:
		return s.denotes(x.X)
	case *ast.TypeAssertExpr:
		return s.denotes(x.X)
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			if ref, ok := s.denotes(x.X); ok {
				return ref, true
			}
			return s.denotes(x.Y)
		}
	}
	return "", false
}

// mentions reports whether an App_ID occurs anywhere in an argument: as its
// value, or inside a nested call, conversion, concatenation or literal.
// Selector bases and map keys are not descended into — rt.App.UploadURL and
// names[appID] are not App_IDs — and neither are closure bodies, whose calls
// are judged on their own.
func (s *aidsrcScope) mentions(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		return s.denotes(x)
	case *ast.CallExpr:
		if ref, ok := s.denotes(x); ok {
			return ref, true
		}
		for _, a := range x.Args {
			if ref, ok := s.mentions(a); ok {
				return ref, true
			}
		}
	case *ast.IndexExpr:
		return s.mentions(x.X)
	case *ast.SliceExpr:
		return s.mentions(x.X)
	case *ast.ParenExpr:
		return s.mentions(x.X)
	case *ast.StarExpr:
		return s.mentions(x.X)
	case *ast.UnaryExpr:
		return s.mentions(x.X)
	case *ast.TypeAssertExpr:
		return s.mentions(x.X)
	case *ast.BinaryExpr:
		if ref, ok := s.mentions(x.X); ok {
			return ref, true
		}
		return s.mentions(x.Y)
	case *ast.CompositeLit:
		for _, elt := range x.Elts {
			if ref, ok := s.mentions(elt); ok {
				return ref, true
			}
		}
	case *ast.KeyValueExpr:
		return s.mentions(x.Value)
	}
	return "", false
}

// aidsrcOpOf classifies a call: its callee, segment by segment, or an
// operation it is handed as a function value.
func aidsrcOpOf(call *ast.CallExpr) (aidsrcOp, bool) {
	chain := aidsrcChain(call.Fun)
	for i := range chain {
		if c, ok := aidsrcSegmentClass(chain, i, true); ok {
			return aidsrcOp{name: strings.Join(chain, "."), class: c}, true
		}
	}
	for _, a := range call.Args {
		switch a.(type) {
		case *ast.Ident, *ast.SelectorExpr:
			v := aidsrcChain(a)
			if len(v) == 0 {
				continue
			}
			if c, ok := aidsrcSegmentClass(v, len(v)-1, false); ok {
				return aidsrcOp{name: strings.Join(v, ".") + " passed to " + strings.Join(chain, "."), class: c}, true
			}
		}
	}
	return aidsrcOp{}, false
}

// aidsrcSegmentClass classifies segment i of a dotted name. Package names and
// the "normalize" prefix only classify a callee: a bare package name is never
// a function value, and a variable named "normalized" is not an operation.
func aidsrcSegmentClass(chain []string, i int, callee bool) (aidsrcClass, bool) {
	seg, prev := chain[i], ""
	if i > 0 {
		prev = chain[i-1]
	}
	switch {
	case aidsrcFoldOps[seg], seg == "Title" && (prev == "strings" || prev == "bytes"):
		return aidsrcFold, true
	case callee && seg == "cases":
		return aidsrcFold, true
	case aidsrcTrimOps[seg]:
		return aidsrcTrim, true
	case aidsrcNormForms[seg]:
		return aidsrcNorm, true
	case callee && (aidsrcNormPackages[seg] || strings.HasPrefix(strings.ToLower(seg), "normalize")):
		return aidsrcNorm, true
	}
	return "", false
}

// aidsrcChain spells a callee as its dotted segments, looking through calls,
// instantiation, parentheses and dereferences: strings.EqualFold ->
// [strings EqualFold], cases.Fold().String -> [cases Fold String].
func aidsrcChain(e ast.Expr) []string {
	switch x := e.(type) {
	case *ast.Ident:
		return []string{x.Name}
	case *ast.SelectorExpr:
		return append(aidsrcChain(x.X), x.Sel.Name)
	case *ast.CallExpr:
		return aidsrcChain(x.Fun)
	case *ast.IndexExpr:
		return aidsrcChain(x.X)
	case *ast.IndexListExpr:
		return aidsrcChain(x.X)
	case *ast.ParenExpr:
		return aidsrcChain(x.X)
	case *ast.StarExpr:
		return aidsrcChain(x.X)
	}
	return nil
}

// aidsrcCalleeName is the last segment of a callee ("" for a func literal or
// a conversion to a composite type).
func aidsrcCalleeName(fun ast.Expr) string {
	if chain := aidsrcChain(fun); len(chain) > 0 {
		return chain[len(chain)-1]
	}
	return ""
}

// aidsrcIsConversion reports a one-argument conversion to string, []byte or
// []rune, which carries its operand's value through unchanged.
func aidsrcIsConversion(call *ast.CallExpr) bool {
	if len(call.Args) != 1 {
		return false
	}
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name == "string"
	case *ast.ArrayType:
		return f.Len == nil
	}
	return false
}

// aidsrcEachCall visits every call inside e, closures excluded.
func aidsrcEachCall(e ast.Expr, visit func(*ast.CallExpr)) {
	if e == nil {
		return
	}
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			visit(x)
		}
		return true
	})
}

// aidsrcPaired is the right-hand side bound to the i-th left-hand name: the
// i-th value, or the single multi-value expression.
func aidsrcPaired(rhs []ast.Expr, i int) ast.Expr {
	switch {
	case len(rhs) == 1:
		return rhs[0]
	case i < len(rhs):
		return rhs[i]
	}
	return nil
}

// aidsrcFuncName spells a declaration as parseAppDraft or (*Bot).AppID.
func aidsrcFuncName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	return "(" + aidsrcRecvType(fd.Recv.List[0].Type) + ")." + fd.Name.Name
}

func aidsrcRecvType(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return "*" + aidsrcRecvType(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.IndexExpr:
		return aidsrcRecvType(x.X)
	case *ast.IndexListExpr:
		return aidsrcRecvType(x.X)
	}
	return "?"
}

// aidsrcRender prints a node on one line.
func aidsrcRender(fset *token.FileSet, n ast.Node) string {
	var b strings.Builder
	if err := printer.Fprint(&b, fset, n); err != nil {
		return "<unprintable>"
	}
	return aidsrcSpaceRe.ReplaceAllString(b.String(), " ")
}

// aidsrcLoadPath returns the chain of calls by which Load reaches fn inside
// internal/config, or nil. Nodes are bare declaration names and an edge is a
// call to a function or method declared in the package, so the path may
// over-approximate across same-named methods — enough to tell a load-pipeline
// function from one that Load never calls.
func aidsrcLoadPath(t *testing.T, root string, files []string, fn string) []string {
	t.Helper()
	if i := strings.LastIndex(fn, "."); i >= 0 {
		fn = fn[i+1:]
	}
	calls := map[string][]string{}
	fset := token.NewFileSet()
	for _, file := range files {
		if path.Dir(file) != aidsrcLoadPackage {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(file)), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			name := fd.Name.Name
			if _, ok := calls[name]; !ok {
				calls[name] = nil // declared, even if it calls nothing
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					switch f := c.Fun.(type) {
					case *ast.Ident:
						calls[name] = append(calls[name], f.Name)
					case *ast.SelectorExpr:
						calls[name] = append(calls[name], f.Sel.Name)
					}
				}
				return true
			})
		}
	}
	prev := map[string]string{aidsrcLoadEntry: ""}
	queue := []string{aidsrcLoadEntry}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == fn {
			var p []string
			for n := cur; n != ""; n = prev[n] {
				p = append([]string{n}, p...)
			}
			return p
		}
		next := slices.Clone(calls[cur])
		sort.Strings(next)
		for _, n := range next {
			if _, declared := calls[n]; !declared {
				continue
			}
			if _, seen := prev[n]; !seen {
				prev[n] = cur
				queue = append(queue, n)
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Self-check helpers
// ---------------------------------------------------------------------------

// aidsrcSelfCheckScan runs the module scan's own two steps over one
// constructed declaration.
func aidsrcSelfCheckScan(t *testing.T, file, decl string) (hits, violations []aidsrcHit, used map[aidsrcExemptKey]int) {
	t.Helper()
	scan, err := aidsrcScanSource(file, []byte("package p\n\n"+decl+"\n"))
	if err != nil {
		t.Fatalf("self-check fixture does not parse: %v\n%s", err, decl)
	}
	violations, used = aidsrcViolations(scan.hits)
	return scan.hits, violations, used
}

// aidsrcReported reports whether some violation has the class and gives the
// reason.
func aidsrcReported(violations []aidsrcHit, class aidsrcClass, via string) bool {
	for _, v := range violations {
		if v.op.class == class && slices.Contains(v.via, via) {
			return true
		}
	}
	return false
}

func aidsrcDescribe(hits []aidsrcHit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.fn+": "+h.call+" ["+string(h.op.class)+" via "+h.op.name+"; "+strings.Join(h.via, "; ")+"]")
	}
	return out
}
