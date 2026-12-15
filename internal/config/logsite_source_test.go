// multi-app-support-remediation Finding F-150 (task 10.5, batch B): the
// source-level half of remediation invariants RI1 and RI2. RI1 says every
// production log line written in an App's context parses out exactly one `app`
// key equal to that App_ID, and its enforcement row names a "unique exit" —
// (*Bot).logf / App.LogTag(). The module actually has five identity renderers,
// and before this file nothing at the source level held a log call to any of
// them: task 10.5's per-site mutations found 19 of the 45 App-context sites
// where a second `app` key or a glued field made no test fail.
//
// What is scanned: every non-test .go file of the module, resolved by the shared
// testutil.ModuleSourceFiles (module root from go.mod, then filepath.WalkDir),
// the scan root of the SQL and App_ID guards. What is a log call site: a call of
// the standard logger's writers (log.Print*, plus Fatal* / Panic* / Output,
// which production does not use) and, inside internal/lark, a call of
// (*Bot).logf or (*Bot).logReject.
//
// Every site is one of two kinds, and a site that is neither fails:
//
//   - App-context: it takes its App identity from exactly one of the five
//     renderers — (*Bot).logf (its exit, its callers and (*Bot).logReject),
//     App.LogTag() / Config.LogTag(id), appDraft.logTag(), the legacy synthesis
//     line's literal `app=%s` (filled by DefaultAppID; the one named exemption)
//     and invalidAppLogTag;
//   - process-level: it has no identity at all and is named in lsgProcessLevel
//     with a written reason.
//
// For an App-context site the guard also asserts:
//
//   - exactly one renderer: a logf / logReject call carries no renderer of its
//     own, and a direct site carries exactly one, as a top-level argument whose
//     verb is a standalone %s (whitespace or the string boundary on both sides),
//     so the rendered `app=<id> app_name="…"` reaches the line as fields;
//   - every `key=%verb` of its format is a field: an identifier-shaped key at a
//     token start, and after the verb whitespace or the end of the string — or,
//     for a %q value, which its own quotes delimit, one of lsgAfterQuoted (the
//     parser hands that byte to the next token, as in `App_ID=%q;`);
//   - its format, every verb filled with a placeholder value (a quoted word for
//     %q, a bare word otherwise), and every string literal among its other
//     arguments parse with no testutil.ParseLogFieldsStrict anomaly: a field
//     written literally (`reason=x:`), a key that is not identifier-shaped and a
//     key written twice are rejected as they would be on the line itself;
//   - its format is a constant the guard can read.
//
// On every site, process-level included, no string literal of the call may write
// an `app=` key; the legacy line's one `app=%s` is the exemption.
//
// Three things are pinned rather than judged: the (*Bot).logf exit itself
// (lsgExitCall), the legacy synthesis line (lsgLegacy*), and — because the
// renderers are recognized by name — the declarations that carry those names
// (lsgRendererDecls): a second LogTag, logTag, invalidAppLogTag, logf or
// logReject anywhere in the module fails the guard instead of being taken for a
// renderer.
//
// Limits, stated so they are not mistaken for coverage: the guard reads the
// source, not the argument values, so a %s filled at run time with text that
// contains `app=` is the runtime tests' business (Findings F-151, F-152,
// F-154); a renderer's own output is judged by TestAppLogTag and its siblings;
// a logger other than the standard one is out of sight.
// TestLogCallSiteRuleSelfCheck pins what the guard does detect: one constructed
// counterexample per rule, each with a defect-free twin that must pass
// (remediation invariant RI7).
//
// Every package-level identifier in this file is prefixed `lsg`.
package config

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/testutil"
)

// lsgVia is where an App-context site takes its identity from.
type lsgVia string

const (
	lsgViaExit    lsgVia = "(*Bot).logf exit"
	lsgViaLogf    lsgVia = "(*Bot).logf"
	lsgViaReject  lsgVia = "(*Bot).logReject"
	lsgViaApp     lsgVia = "App.LogTag()"
	lsgViaConfig  lsgVia = "Config.LogTag(id)"
	lsgViaDraft   lsgVia = "appDraft.logTag()"
	lsgViaLegacy  lsgVia = "legacy literal app=%s"
	lsgViaInvalid lsgVia = "invalidAppLogTag"
)

// lsgRenderers are the five renderers Finding F-150 counts, each with the
// identity sources it covers.
var lsgRenderers = []struct {
	name string
	via  []lsgVia
}{
	{"(*Bot).logf / logReject", []lsgVia{lsgViaExit, lsgViaLogf, lsgViaReject}},
	{"App.LogTag() / Config.LogTag()", []lsgVia{lsgViaApp, lsgViaConfig}},
	{"appDraft.logTag()", []lsgVia{lsgViaDraft}},
	{"legacy synthesis literal", []lsgVia{lsgViaLegacy}},
	{"invalidAppLogTag", []lsgVia{lsgViaInvalid}},
}

// lsgRule names the claim a violation breaks, so the self-check can prove each
// counterexample is caught by the claim written for it.
type lsgRule string

const (
	lsgRuleUnlisted      lsgRule = "a site without an App identity is a listed process-level site"
	lsgRuleOneIdentity   lsgRule = "an App-context site takes its identity from exactly one renderer"
	lsgRuleIdentityField lsgRule = "the identity fills a standalone %s"
	lsgRuleNoAppLiteral  lsgRule = "no string literal of a log call writes an app= key"
	lsgRuleKeyVerb       lsgRule = "every key=%verb is a field followed by whitespace or the end"
	lsgRuleStrictParse   lsgRule = "the filled format and every literal argument parse with no strict-parse anomaly"
	lsgRuleFormat        lsgRule = "an App-context site formats through a constant format"
	lsgRuleExit          lsgRule = "the (*Bot).logf exit keeps its pinned shape"
	lsgRuleLegacy        lsgRule = "the legacy synthesis line's app=%s is filled by DefaultAppID"
)

// The (*Bot).logf exit: the one log.Printf every logf / logReject line goes
// through, which prepends the App's LogTag() as the line's first fields.
const (
	lsgExitFile = "internal/lark/bot.go"
	lsgExitFunc = "(*Bot).logf"
	lsgExitCall = `log.Printf("lark: %s "+format, append([]any{b.app.LogTag()}, args...)...)`
)

// The legacy synthesis line writes its identity as a literal: the App it
// announces is the synthesized Default_App_ID, which has no App snapshot to
// render yet. It is the only `app=` a log call's literal may carry.
const (
	lsgLegacyFile  = "internal/config/apps_parse.go"
	lsgLegacyFunc  = "synthesizeLegacy"
	lsgLegacyToken = "app=%s"
	lsgLegacyArg   = "DefaultAppID"
)

// lsgDecl is a declaration by file and name, as lsgFuncName spells it.
type lsgDecl struct {
	file string
	fn   string
}

// lsgRendererNames are the names the renderers are recognized by.
var lsgRendererNames = map[string]bool{
	"LogTag": true, "logTag": true, "invalidAppLogTag": true, "logf": true, "logReject": true,
}

// lsgRendererDecls are the only declarations allowed to carry those names.
var lsgRendererDecls = []lsgDecl{
	{"internal/config/apps.go", "(App).LogTag"},
	{"internal/config/apps_parse.go", "(*appDraft).logTag"},
	{"internal/config/config.go", "(*Config).LogTag"},
	{"internal/io/registry.go", "invalidAppLogTag"},
	{"internal/lark/bot.go", "(*Bot).logReject"},
	{"internal/lark/bot.go", "(*Bot).logf"},
}

// lsgKey names a process-level site by where it is and what it writes: the
// folded format constant, the folded argument of a one-argument Print, or else
// the call itself. It stops matching the moment the line is moved or reworded.
type lsgKey struct {
	file string // module-relative, slash-separated
	fn   string // enclosing declaration, as lsgFuncName spells it
	text string
}

// lsgEntry is one process-level site (or several identical ones) and why it
// carries no App identity.
type lsgEntry struct {
	count  int // how many call sites the key must match
	reason string
}

// lsgProcessLevel is the complete list of production log lines written outside
// any single App's context (Finding F-148's ruling: requirement 14.1 covers the
// lines this repository writes in one App's context; process-level lines are
// not among them). An entry must match exactly its count of sites, so the list
// cannot rot; adding an entry is a claim that the line belongs to no App, and
// its reason is what a reviewer checks.
var lsgProcessLevel = map[lsgKey]lsgEntry{
	{"cmd/bot/main.go", "main", "fatal: %v"}: {1,
		"the process's exit line: it reports whatever ended startup or the run, whose text may name an App in prose (Finding F-148: process-level lines are outside requirement 14.1)"},
	{"cmd/bot/main.go", "run", "received signal %v; shutting down"}: {1,
		"an OS signal stops the whole process, not one App"},
	{"cmd/bot/main.go", "run", "%v; shutting down"}: {2,
		"the error that ends the run (a fatal WebSocket error or the SMTP server's exit); the Manager already logged the fatal error with app= (manager.go deliverFatal)"},
	{"cmd/bot/main.go", "run", "shutdown complete"}: {1,
		"the end of the process-wide shutdown"},
	{"cmd/bot/main.go", "logMigrationReport", "migration skipped schema_version_from=%d schema_version_to=%d duration_ms=%d"}: {1,
		"the database and its Schema_Version are shared by every App"},
	{"cmd/bot/main.go", "logGlobalSummary", "log.Print(b.String())"}: {1,
		"the one process-level startup summary (requirement 14.3); greet_source=app=<id> names an App as a value, not as an app key"},
	{"cmd/bot/main.go", "gracefulShutdown", "shutdown: broadcast workers reported errors: %v"}: {1,
		"broadcast worker errors aggregated across every App (each worker's own lines carry app=)"},
	{"cmd/bot/main.go", "gracefulShutdown", "shutdown: closing database: %v"}: {1,
		"the database is shared by every App"},
	{"cmd/bot/main.go", "drainSMTP", "shutdown: smtp graceful shutdown did not finish within %s (%v); hard-closing connections"}: {1,
		"the single SMTP listener serves every App"},
	{"cmd/bot/main.go", "drainSMTP", "shutdown: WARNING: smtp delivery queue did not drain within %s; cancelled in-flight delivery and dropped %d accepted mail(s)"}: {1,
		"the single SMTP delivery queue holds mails of every App"},
	{"internal/config/config.go", "logDefaultDomainOverlaps",
		"config: apps [%s] have related default_mail_domain values [%s]: identical or parent/child quick-start parents are accepted, because the global uniqueness constraint on allocated domains already rules out an ownership conflict"}: {1,
		"one line about a relation between several Apps' default_mail_domain values, naming all of them"},
	{"internal/db/db.go", "New", "db: WARNING: SQLite journal_mode is %q, not WAL; checkpointing disabled"}: {1,
		"the shared database"},
	{"internal/db/db.go", "(*DB).startPeriodicCheckpoint", "db: WARNING: periodic WAL checkpoint failed: %v"}: {1,
		"the shared database"},
	{"internal/db/migrate.go", "(*Migrator).Migrate", "db: ERROR migration connection pragma restore failed, discarding connection and closing the pool: %v"}: {1,
		"the migration connection of the shared database"},
	{"internal/db/migrate.go", "(*Migrator).Migrate", "db: ERROR closing database pool after pragma restore failure: %v"}: {1,
		"the shared database's pool"},
	{"internal/db/migrate.go", "(*Migrator).Migrate", "db: WARNING: database Schema_Version is %d, newer than this build's target Schema_Version %d; skipping migration and leaving the database untouched"}: {1,
		"the shared database's Schema_Version"},
	{"internal/db/migrate.go", "(*Migrator).Migrate", "db: WARNING: migration discarded %d orphan default_domain row(s) whose (domain, lark_id) has no matching owner in domain_user; %d row(s) migrated"}: {1,
		"a whole-table count of the migration, before any row has an App_ID (requirement 15.3(c))"},
	{"internal/db/migrate.go", "(*Migrator).Migrate", "db: migration committed schema_version_from=%d schema_version_to=%d %s duration_ms=%d"}: {1,
		"the migration summary (M19, invariant RI3) covers every table of the shared database"},
	{"internal/db/migrate.go", "migrationFailure", "db: ERROR migration rolled back: reason=%s stage=%s table=%s rows_before=%d rows_after=%d err=%v; %s"}: {1,
		"the rollback of the shared database's migration"},
	{"internal/db/migrate.go", "migrationFailure", "db: ERROR migration rolled back: reason=%s stage=%s table=%s err=%v; %s"}: {1,
		"the rollback of the shared database's migration"},
	{"internal/dedup/dedup.go", "(*Cache).Begin", "dedup: empty event id; processing without deduplication"}: {1,
		"the dedup cache is shared by every App and does not know which App asked (its keys are opaque)"},
	{"internal/io/registry.go", "(*AppRegistry).Register", "io: ERROR register app failed reason=nil_runtime"}: {1,
		"a nil AppRuntime carries no App_ID at all, so requirement 14.1 does not apply (task 5.7)"},
	{"internal/smtp/server.go", "deliverRecovered", "smtp: ERROR mail delivery panicked: %v"}: {1,
		"a panic in the delivery handler: the worker does not know which App(s) the mail was being routed to"},
	{"internal/smtp/parse.go", "logMailError", "log.Printf(format, args...)"}: {1,
		"the rate-limited MIME parse error exit: the single SMTP listener parses a mail before it is routed to any App, so no App is known yet; its three callers (smtp: error reading mail part / inline part / attachment) write go-message's error, which can echo a sender's part header line, whole in one err=%q field (Finding F-154; TestParseMailErrorLinesQuoteTheGoMessageError)"},
}

// lsgMinSites and lsgMinAppContext keep the scan from passing on an empty or
// half-blind enumeration. The module has 70 sites, 45 of them App-context.
const (
	lsgMinSites      = 60
	lsgMinAppContext = 40
)

// lsgLogWriters are the standard logger's writing functions; lsgLogFormatted
// those of them that take a format.
var (
	lsgLogWriters = map[string]bool{
		"Print": true, "Printf": true, "Println": true,
		"Fatal": true, "Fatalf": true, "Fatalln": true,
		"Panic": true, "Panicf": true, "Panicln": true,
		"Output": true,
	}
	lsgLogFormatted = map[string]bool{"Printf": true, "Fatalf": true, "Panicf": true}
)

// lsgAppKeyRe finds an `app=` key in literal text: `app=` not preceded by an
// identifier byte (`lark_app=` is another key).
var lsgAppKeyRe = regexp.MustCompile(`(^|[^A-Za-z0-9_])app=`)

// lsgAfterQuoted are the bytes that may follow a %q value: its quotes delimit
// it, so the parser hands such a byte to the next token instead of the value.
const lsgAfterQuoted = ":;,.!?)]}"

// lsgSpaceRe collapses the whitespace of a rendered call.
var lsgSpaceRe = regexp.MustCompile(`\s+`)

// lsgCallee is what a site calls.
type lsgCallee int

const (
	lsgCalleeLog    lsgCallee = iota // a writer of the standard logger
	lsgCalleeLogf                    // (*Bot).logf
	lsgCalleeReject                  // (*Bot).logReject
)

// lsgSite is one log call site.
type lsgSite struct {
	file   string
	fn     string
	line   int
	kind   lsgCallee
	callee string // as spelled: log.Printf, b.logf, b.logReject
	call   string // the call on one line
	expr   *ast.CallExpr
	fset   *token.FileSet
}

// lsgScan is what one file contributes.
type lsgScan struct {
	sites    []lsgSite
	decls    []lsgDecl // declarations carrying a renderer's name
	problems []string
}

// lsgViolation is one broken claim at one site.
type lsgViolation struct {
	site   lsgSite
	rule   lsgRule
	detail string
}

// lsgVerdict is the judgement of a set of sites.
type lsgVerdict struct {
	via        map[lsgVia]int // App-context sites per identity source
	appContext int
	process    int
	exits      int // log calls inside the (*Bot).logf exit
	legacy     int // log calls inside the legacy synthesis function
	used       map[lsgKey]int
	violations []lsgViolation
}

// ---------------------------------------------------------------------------
// Findings F-150 / RI1 / RI2 — the module-wide guard
// ---------------------------------------------------------------------------

// TestLogCallSitesCarryOneAppIdentity asserts that every production log call
// site of the module either takes its App identity from exactly one of the five
// renderers, with the field shape RI1 / RI2 need, or is a listed process-level
// site — and that no log call's literal writes an `app=` key (Finding F-150;
// remediation invariants RI1, RI2).
func TestLogCallSitesCarryOneAppIdentity(t *testing.T) {
	root, files := testutil.ModuleSourceFiles(t)

	var (
		sites []lsgSite
		decls []lsgDecl
	)
	for _, file := range files {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		scan, err := lsgScanSource(file, src)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, p := range scan.problems {
			t.Error(p)
		}
		sites = append(sites, scan.sites...)
		decls = append(decls, scan.decls...)
	}

	verdict := lsgJudge(sites, lsgProcessLevel)
	for _, v := range verdict.violations {
		t.Errorf("%s:%d in %s — %s:\n\t%s\n\t%s\n"+
			"remediation invariants RI1 / RI2: an App-context line takes its one `app` key from a renderer "+
			"and writes every other value as a parseable field; a line outside any App is listed in "+
			"lsgProcessLevel with its reason", v.site.file, v.site.line, v.site.fn, v.rule, v.detail, v.site.call)
	}

	t.Run("the process-level list is justified and current", func(t *testing.T) {
		for _, p := range lsgListProblems(lsgProcessLevel, verdict.used) {
			t.Error(p)
		}
	})

	t.Run("the renderers are the declared ones", func(t *testing.T) {
		for _, p := range lsgDeclProblems(decls) {
			t.Error(p)
		}
	})

	t.Run("the exit and the legacy line exist once each", func(t *testing.T) {
		if verdict.exits != 1 {
			t.Errorf("%d log call(s) inside %s %s, want exactly 1: the exit every (*Bot).logf line goes through",
				verdict.exits, lsgExitFile, lsgExitFunc)
		}
		if verdict.legacy != 1 {
			t.Errorf("%d log call(s) inside %s %s, want exactly 1: the legacy synthesis line, the one literal "+
				"app=%%s exemption", verdict.legacy, lsgLegacyFile, lsgLegacyFunc)
		}
	})

	t.Run("the scan is not vacuous", func(t *testing.T) {
		if len(sites) < lsgMinSites {
			t.Errorf("only %d log call site(s) found across %d file(s), want at least %d: the enumeration "+
				"no longer sees the module's log calls", len(sites), len(files), lsgMinSites)
		}
		if verdict.appContext < lsgMinAppContext {
			t.Errorf("only %d App-context site(s), want at least %d", verdict.appContext, lsgMinAppContext)
		}
		var counts []string
		for _, r := range lsgRenderers {
			n := 0
			var parts []string
			for _, via := range r.via {
				n += verdict.via[via]
				parts = append(parts, fmt.Sprintf("%s %d", via, verdict.via[via]))
			}
			if n == 0 {
				t.Errorf("no App-context site takes its identity from %s: that renderer's recognition is "+
					"not exercised by real code", r.name)
			}
			counts = append(counts, fmt.Sprintf("%s %d (%s)", r.name, n, strings.Join(parts, ", ")))
		}
		t.Logf("scanned %d non-test file(s): %d log call site(s) = %d App-context [%s] + %d process-level "+
			"(%d named entries), %d violation(s)", len(files), len(sites), verdict.appContext,
			strings.Join(counts, "; "), verdict.process, len(lsgProcessLevel), len(verdict.violations))
	})
}

// ---------------------------------------------------------------------------
// Self-check (remediation invariant RI7, the TestSQLSourceRuleSelfCheck form)
// ---------------------------------------------------------------------------

// lsgSelfCase is one constructed defect and its defect-free twin, placed in the
// file the case names (the package decides whether logf / logReject count).
type lsgSelfCase struct {
	name string
	file string
	bad  string
	good string
	rule lsgRule
}

// TestLogCallSiteRuleSelfCheck feeds constructed call sites to the two functions
// the module scan uses (lsgScanSource, lsgJudge) and requires each defect to be
// reported under the rule written for it while its twin is not reported at all.
// The module is clean today, so without this the guard above could be blind and
// still pass. The first three cases are the shapes Finding F-150 names.
func TestLogCallSiteRuleSelfCheck(t *testing.T) {
	const (
		lark = "internal/lark/lsg_selfcheck.go"
		io   = "internal/io/lsg_selfcheck.go"
	)

	run := func(t *testing.T, cases []lsgSelfCase) {
		t.Helper()
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				if v := lsgSelfCheckJudge(t, c.file, c.bad, nil); !lsgReported(v, c.rule) {
					t.Errorf("the guard did not report %q for:\n\t%s\nverdict: %s", c.rule, c.bad, lsgDescribe(v))
				}
				if v := lsgSelfCheckJudge(t, c.file, c.good, nil); len(v.violations) != 0 || v.appContext != 1 {
					t.Errorf("the defect-free twin is not one clean App-context site, so the report above is "+
						"not caused by the defect:\n\t%s\nverdict: %s", c.good, lsgDescribe(v))
				}
			})
		}
	}

	t.Run("the shapes Finding F-150 names are rejected", func(t *testing.T) {
		run(t, []lsgSelfCase{
			{
				name: "a log.Printf that bypasses (*Bot).logf",
				file: lark,
				bad:  `func (b *Bot) onReconnecting() { log.Printf("lark: websocket reconnecting") }`,
				good: `func (b *Bot) onReconnecting() { b.logf("websocket reconnecting") }`,
				rule: lsgRuleUnlisted,
			},
			{
				name: "an app=%s literal next to the renderer",
				file: io,
				bad:  `func f(rt *AppRuntime, appID string) { log.Printf("io: WARNING %s app=%s skipped", rt.App.LogTag(), appID) }`,
				good: `func f(rt *AppRuntime, appID string) { log.Printf("io: WARNING %s skipped", rt.App.LogTag()) }`,
				rule: lsgRuleNoAppLiteral,
			},
			{
				name: "a key=%s glued to a colon",
				file: lark,
				bad:  `func (b *Bot) f(id string) { b.logf("WARNING broadcast request_id=%s: accepted", id) }`,
				good: `func (b *Bot) f(id string) { b.logf("WARNING broadcast request_id=%s accepted", id) }`,
				rule: lsgRuleKeyVerb,
			},
		})
	})

	t.Run("each other rule is detectable", func(t *testing.T) {
		run(t, []lsgSelfCase{
			{
				name: "an identity written by hand instead of a renderer",
				file: io,
				bad:  `func f(appID string) { log.Printf("io: WARNING app=%s skipped", appID) }`,
				good: `func f(cfg *config.Config, appID string) { log.Printf("io: WARNING %s skipped", cfg.LogTag(appID)) }`,
				rule: lsgRuleNoAppLiteral,
			},
			{
				name: "an app= key appended to a logReject argument",
				file: lark,
				bad:  `func (b *Bot) f(evType string) { b.logReject(rejectNoAdmin+" app=x", evType) }`,
				good: `func (b *Bot) f(evType string) { b.logReject(rejectNoAdmin, evType) }`,
				rule: lsgRuleNoAppLiteral,
			},
			{
				name: "two renderers on one line",
				file: io,
				bad:  `func (o *IO) f(rt *AppRuntime, id string) { log.Printf("io: %s %s x", rt.App.LogTag(), o.cfg.LogTag(id)) }`,
				good: `func (o *IO) f(rt *AppRuntime, id string) { log.Printf("io: %s x", rt.App.LogTag()) }`,
				rule: lsgRuleOneIdentity,
			},
			{
				name: "a renderer handed to (*Bot).logf",
				file: lark,
				bad:  `func (b *Bot) f() { b.logf("%s x", b.app.LogTag()) }`,
				good: `func (b *Bot) f() { b.logf("x") }`,
				rule: lsgRuleOneIdentity,
			},
			{
				name: "the identity quoted",
				file: io,
				bad:  `func f(rt *AppRuntime) { log.Printf("io: %q x", rt.App.LogTag()) }`,
				good: `func f(rt *AppRuntime) { log.Printf("io: %s x", rt.App.LogTag()) }`,
				rule: lsgRuleIdentityField,
			},
			{
				name: "the identity glued to the text before it",
				file: io,
				bad:  `func f(rt *AppRuntime) { log.Printf("io:%s x", rt.App.LogTag()) }`,
				good: `func f(rt *AppRuntime) { log.Printf("io: %s x", rt.App.LogTag()) }`,
				rule: lsgRuleIdentityField,
			},
			{
				name: "the identity transformed before it reaches the line",
				file: io,
				bad:  `func f(rt *AppRuntime) { log.Printf("io: %s x", strings.ToUpper(rt.App.LogTag())) }`,
				good: `func f(rt *AppRuntime) { log.Printf("io: %s x", rt.App.LogTag()) }`,
				rule: lsgRuleIdentityField,
			},
			{
				name: "a bare value glued to a comma",
				file: io,
				bad:  `func f(rt *AppRuntime, n int) { log.Printf("io: %s total=%d, done", rt.App.LogTag(), n) }`,
				good: `func f(rt *AppRuntime, n int) { log.Printf("io: %s total=%d done", rt.App.LogTag(), n) }`,
				rule: lsgRuleKeyVerb,
			},
			{
				name: "a key that is not identifier-shaped (the F-075 shape)",
				file: lark,
				bad:  `func (b *Bot) f(id string) { b.logf("recovered panic (dedup_key=%q)", id) }`,
				good: `func (b *Bot) f(id string) { b.logf("recovered panic dedup_key=%q", id) }`,
				rule: lsgRuleKeyVerb,
			},
			{
				name: "a quoted value followed by an identifier byte",
				file: lark,
				bad:  `func (b *Bot) f(id string) { b.logf("x name=%qrest", id) }`,
				good: `func (b *Bot) f(id string) { b.logf("x name=%q; rest", id) }`,
				rule: lsgRuleKeyVerb,
			},
			{
				name: "a literal field glued to a colon (task 10.5's GLUE shape)",
				file: io,
				bad:  `func f(rt *AppRuntime) { log.Printf("io: WARNING %s reason=no_sender: skipping", rt.App.LogTag()) }`,
				good: `func f(rt *AppRuntime) { log.Printf("io: WARNING %s reason=no_sender skipping", rt.App.LogTag()) }`,
				rule: lsgRuleStrictParse,
			},
			{
				name: "a literal key that is not identifier-shaped",
				file: io,
				bad:  `func f(rt *AppRuntime) { log.Printf("io: %s skipped (reason=orphan)", rt.App.LogTag()) }`,
				good: `func f(rt *AppRuntime) { log.Printf("io: %s skipped reason=orphan", rt.App.LogTag()) }`,
				rule: lsgRuleStrictParse,
			},
			{
				name: "a key written twice on one line",
				file: io,
				bad:  `func f(rt *AppRuntime, a, b string) { log.Printf("io: %s open_id=%s x open_id=%s", rt.App.LogTag(), a, b) }`,
				good: `func f(rt *AppRuntime, a, b string) { log.Printf("io: %s open_id=%s x peer_open_id=%s", rt.App.LogTag(), a, b) }`,
				rule: lsgRuleStrictParse,
			},
			{
				name: "a constant argument glued to its field",
				file: io,
				bad:  `func f(rt *AppRuntime) { log.Printf("io: %s state=%s x", rt.App.LogTag(), "done:") }`,
				good: `func f(rt *AppRuntime) { log.Printf("io: %s state=%s x", rt.App.LogTag(), "done") }`,
				rule: lsgRuleStrictParse,
			},
			{
				name: "glued text appended to a logReject reason (the GLUE shape at a refusal)",
				file: lark,
				bad:  `func (b *Bot) f(evType string) { b.logReject(rejectNoAdmin+" extra=v:", evType) }`,
				good: `func (b *Bot) f(evType string) { b.logReject(rejectNoAdmin+" extra=v", evType) }`,
				rule: lsgRuleStrictParse,
			},
			{
				name: "a constant logReject reason glued to its field",
				file: lark,
				bad:  `func (b *Bot) f(evType string) { b.logReject("no_admin:", evType) }`,
				good: `func (b *Bot) f(evType string) { b.logReject("no_admin", evType) }`,
				rule: lsgRuleStrictParse,
			},
			{
				name: "an App-context line without a format",
				file: io,
				bad:  `func f(rt *AppRuntime) { log.Print(rt.App.LogTag(), " x") }`,
				good: `func f(rt *AppRuntime) { log.Printf("%s x", rt.App.LogTag()) }`,
				rule: lsgRuleFormat,
			},
			{
				name: "an App-context format held in a variable",
				file: io,
				bad:  `func f(rt *AppRuntime, format string) { log.Printf(format, rt.App.LogTag()) }`,
				good: `func f(rt *AppRuntime) { log.Printf("io: %s x", rt.App.LogTag()) }`,
				rule: lsgRuleFormat,
			},
		})
	})

	t.Run("the pinned shapes hold only where they are pinned", func(t *testing.T) {
		run(t, []lsgSelfCase{
			{
				name: "the exit with a second app= key",
				file: lsgExitFile,
				bad:  `func (b *Bot) logf(format string, args ...any) { log.Printf("lark: %s app=x "+format, append([]any{b.app.LogTag()}, args...)...) }`,
				good: `func (b *Bot) logf(format string, args ...any) { ` + lsgExitCall + ` }`,
				rule: lsgRuleExit,
			},
			{
				name: "the exit without its identity",
				file: lsgExitFile,
				bad:  `func (b *Bot) logf(format string, args ...any) { log.Printf("lark: "+format, args...) }`,
				good: `func (b *Bot) logf(format string, args ...any) { ` + lsgExitCall + ` }`,
				rule: lsgRuleExit,
			},
			{
				name: "the legacy app=%s filled by a literal",
				file: lsgLegacyFile,
				bad:  `func synthesizeLegacy(fc *fileConfig) appDraft { log.Printf("config: WARNING app=%s x App_ID=%q; y", "default", DefaultAppID); return appDraft{} }`,
				good: `func synthesizeLegacy(fc *fileConfig) appDraft { log.Printf("config: WARNING app=%s x App_ID=%q; y", DefaultAppID, DefaultAppID); return appDraft{} }`,
				rule: lsgRuleLegacy,
			},
			{
				name: "a second app= key on the legacy line",
				file: lsgLegacyFile,
				bad:  `func synthesizeLegacy(fc *fileConfig) appDraft { log.Printf("config: WARNING app=%s app=x y", DefaultAppID); return appDraft{} }`,
				good: `func synthesizeLegacy(fc *fileConfig) appDraft { log.Printf("config: WARNING app=%s y", DefaultAppID); return appDraft{} }`,
				rule: lsgRuleNoAppLiteral,
			},
		})

		// The legacy literal is exempt only at its listed position: the same line
		// anywhere else is a hand-written identity.
		for _, c := range []struct{ file, decl string }{
			{lsgLegacyFile, `func warnLater() { log.Printf("config: WARNING app=%s x", DefaultAppID) }`},
			{"internal/io/lsg_selfcheck.go", `func synthesizeLegacy() { log.Printf("config: WARNING app=%s x", DefaultAppID) }`},
		} {
			if v := lsgSelfCheckJudge(t, c.file, c.decl, nil); !lsgReported(v, lsgRuleNoAppLiteral) || !lsgReported(v, lsgRuleUnlisted) {
				t.Errorf("the legacy literal outside %s %s was not reported as a hand-written, unlisted identity:\n\t%s\n"+
					"verdict: %s", lsgLegacyFile, lsgLegacyFunc, c.decl, lsgDescribe(v))
			}
		}
	})

	// The precision side, from the module's own shapes: each is one clean
	// App-context site. Without this, a guard that rejects everything would pass
	// every case above.
	t.Run("the module's own shapes pass", func(t *testing.T) {
		for _, c := range []struct{ file, decl string }{
			{"internal/io/handle.go", `func (o *IO) deliverToUser(rt *AppRuntime) { log.Printf("io: ERROR %s open_id=%s domains=%s send attachment failed (continuing) filename=%q err=%q", rt.App.LogTag(), own.LarkID, domains, att.Filename, serr.Error()) }`},
			{"internal/io/handle.go", `func (o *IO) userLang(own Owner) { log.Printf("io: WARNING %s open_id=%s get user lang failed, using default %q: %v", o.cfg.LogTag(own.AppID), own.LarkID, o.cfg.DefaultLang, err) }`},
			{"internal/config/config.go", `func (c *Config) resolveGreetDomain() { log.Printf("config: %s Global_Config has no mail_domain, so the SMTP greeting host name is "+"%q, taken from the mail_domain of the App with the smallest App_ID", first.LogTag(), c.GreetDomain) }`},
			{"internal/config/apps_parse.go", `func (d *appDraft) warn() { log.Printf("config: WARNING %s fields=[%s] these fields were filled", d.logTag(), strings.Join(d.fallbacks, ",")) }`},
			{lsgLegacyFile, `func synthesizeLegacy(fc *fileConfig) appDraft { log.Printf("config: WARNING app=%s apps is absent or null, so one App was synthesized "+"with App_ID=%q; the legacy format is a temporary compatibility shim", DefaultAppID, DefaultAppID); return appDraft{} }`},
			{"internal/io/registry.go", `func (r *AppRegistry) Register(rt *AppRuntime) error { log.Printf("io: ERROR %s register app failed reason=invalid_app_id", invalidAppLogTag(rt.App)); return nil }`},
			{lark, `func (b *Bot) guardErr(id string) { b.logf("recovered panic in event handler dedup_key=%q panic=%q stack=%q", id, fmt.Sprint(r), debug.Stack()) }`},
			{lark, `func (b *Bot) replyDone(operator string) { b.logf("confirmation reply to %s failed (side effect already applied): %v", operator, err) }`},
			{lark, `func (b *Bot) gate(ev any) { b.logReject(rejectStartupGate, eventTypeOf(ev)) }`},
			{lsgExitFile, `func (b *Bot) logf(format string, args ...any) { ` + lsgExitCall + ` }`},
		} {
			if v := lsgSelfCheckJudge(t, c.file, c.decl, nil); len(v.violations) != 0 || v.appContext != 1 {
				t.Errorf("a shape the module uses is not one clean App-context site:\n\t%s\nverdict: %s", c.decl, lsgDescribe(v))
			}
		}
	})

	t.Run("the process-level list is enforced both ways", func(t *testing.T) {
		const file = "internal/db/lsg_selfcheck.go"
		listed := lsgKey{file, "f", "db: WARNING: listed"}
		gone := lsgKey{file, "f", "db: WARNING: gone"}
		reasonless := lsgKey{file, "f", "db: WARNING: reasonless"}
		list := map[lsgKey]lsgEntry{
			listed:     {1, "the self-check's listed line"},
			gone:       {1, "a line that no longer exists"},
			reasonless: {1, " "},
		}
		v := lsgSelfCheckJudge(t, file, `func f() {
	log.Printf("db: WARNING: listed")
	log.Printf("db: WARNING: listed")
	log.Printf("db: WARNING: reasonless")
	log.Printf("db: WARNING: unlisted %d", 1)
}`, list)
		if v.process != 3 || len(v.violations) != 1 || !lsgReported(v, lsgRuleUnlisted) {
			t.Errorf("want the three listed sites counted and only the unlisted one reported; verdict: %s", lsgDescribe(v))
		}
		problems := strings.Join(lsgListProblems(list, v.used), "\n")
		for key, want := range map[lsgKey]string{
			listed:     "matched 2 site(s), want 1",
			gone:       "matched 0 site(s), want 1",
			reasonless: "gives no reason",
		} {
			if !strings.Contains(problems, strconv.Quote(key.text)) || !strings.Contains(problems, want) {
				t.Errorf("the list check does not report %q for entry %q; it reported:\n%s", want, key.text, problems)
			}
		}
	})

	t.Run("a renderer name is reserved for the declared renderers", func(t *testing.T) {
		if p := lsgDeclProblems(slices.Clone(lsgRendererDecls)); len(p) != 0 {
			t.Fatalf("the declared renderers themselves are reported: %q", p)
		}
		extra := append(slices.Clone(lsgRendererDecls), lsgDecl{"internal/io/lsg_selfcheck.go", "(*Other).LogTag"})
		if p := strings.Join(lsgDeclProblems(extra), "\n"); !strings.Contains(p, "(*Other).LogTag") {
			t.Errorf("a second LogTag declaration is not reported: %q", p)
		}
		missing := slices.Clone(lsgRendererDecls[1:])
		if p := strings.Join(lsgDeclProblems(missing), "\n"); !strings.Contains(p, lsgRendererDecls[0].fn) {
			t.Errorf("a missing renderer declaration is not reported: %q", p)
		}
		scan, err := lsgScanSource("internal/io/lsg_selfcheck.go", []byte("package p\n\n"+
			"func (o *Other) LogTag() string { return \"\" }\nfunc logf(format string, args ...any) {}\n"))
		if err != nil {
			t.Fatalf("self-check fixture does not parse: %v", err)
		}
		if got := len(scan.decls); got != 2 {
			t.Errorf("the scan collected %d renderer-named declaration(s) from the fixture, want 2: %v", got, scan.decls)
		}
	})
}

// ---------------------------------------------------------------------------
// The scanner
// ---------------------------------------------------------------------------

// lsgScanSource parses one file and returns its log call sites and the
// declarations that carry a renderer's name. Both tests call it: the module
// scan with real files, the self-check with constructed ones.
func lsgScanSource(file string, src []byte) (lsgScan, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		return lsgScan{}, err
	}
	var scan lsgScan

	logName := "log"
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p != "log" || imp.Name == nil {
			continue
		}
		switch imp.Name.Name {
		case ".":
			scan.problems = append(scan.problems, file+": dot-imports \"log\", which hides its calls from this guard")
		case "_":
		default:
			logName = imp.Name.Name
		}
	}
	inLark := strings.HasPrefix(file, "internal/lark/")

	for _, decl := range f.Decls {
		fn := "package scope"
		if fd, ok := decl.(*ast.FuncDecl); ok {
			fn = lsgFuncName(fd)
			if lsgRendererNames[fd.Name.Name] {
				scan.decls = append(scan.decls, lsgDecl{file: file, fn: fn})
			}
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			kind, ok := lsgCalleeOf(sel, logName, inLark)
			if !ok {
				return true
			}
			scan.sites = append(scan.sites, lsgSite{
				file:   file,
				fn:     fn,
				line:   fset.Position(call.Pos()).Line,
				kind:   kind,
				callee: lsgRender(fset, sel),
				call:   lsgRender(fset, call),
				expr:   call,
				fset:   fset,
			})
			return true
		})
	}
	return scan, nil
}

// lsgCalleeOf classifies a selector call as a log call site.
func lsgCalleeOf(sel *ast.SelectorExpr, logName string, inLark bool) (lsgCallee, bool) {
	if id, ok := sel.X.(*ast.Ident); ok && id.Name == logName && lsgLogWriters[sel.Sel.Name] {
		return lsgCalleeLog, true
	}
	if inLark {
		switch sel.Sel.Name {
		case "logf":
			return lsgCalleeLogf, true
		case "logReject":
			return lsgCalleeReject, true
		}
	}
	return 0, false
}

// lsgJudge classifies every site and collects the violations, together with how
// often each entry of list was matched.
func lsgJudge(sites []lsgSite, list map[lsgKey]lsgEntry) lsgVerdict {
	v := lsgVerdict{via: map[lsgVia]int{}, used: map[lsgKey]int{}}
	for _, s := range sites {
		lsgJudgeSite(s, list, &v)
	}
	return v
}

func lsgJudgeSite(s lsgSite, list map[lsgKey]lsgEntry, v *lsgVerdict) {
	report := func(rule lsgRule, msg string, a ...any) {
		v.violations = append(v.violations, lsgViolation{site: s, rule: rule, detail: fmt.Sprintf(msg, a...)})
	}

	formatExpr, formatted := lsgFormatOf(s)
	format, constant := "", false
	if formatted {
		format, constant = lsgConst(formatExpr)
	}
	args := s.expr.Args
	if formatted {
		args = args[1:]
	}

	// The exit is pinned: every logf / logReject line takes its identity here.
	if s.kind == lsgCalleeLog && s.file == lsgExitFile && s.fn == lsgExitFunc {
		v.exits++
		if s.call != lsgExitCall {
			report(lsgRuleExit, "the exit is %s, want exactly %s", s.call, lsgExitCall)
			return
		}
		v.via[lsgViaExit]++
		v.appContext++
		return
	}

	var via []lsgVia
	switch s.kind {
	case lsgCalleeLogf:
		via = append(via, lsgViaLogf)
	case lsgCalleeReject:
		via = append(via, lsgViaReject)
	}
	renderers := lsgRenderersIn(s.fset, s.expr.Args)
	for _, r := range renderers {
		via = append(via, r.via)
	}
	allowedApp := 0
	if s.kind == lsgCalleeLog && s.file == lsgLegacyFile && s.fn == lsgLegacyFunc {
		v.legacy++
		if p := lsgLegacyProblem(s, format, constant, args); p != "" {
			report(lsgRuleLegacy, "%s", p)
		} else {
			via = append(via, lsgViaLegacy)
			allowedApp = 1
		}
	}

	if n, lits := lsgAppKeys(formatExpr, format, constant, args); n > allowedApp {
		report(lsgRuleNoAppLiteral, "%d app= key(s) written in %s (%d allowed): the identity comes from a renderer, "+
			"never from a literal", n, strings.Join(lits, ", "), allowedApp)
	}

	if len(via) == 0 {
		key := lsgKeyOf(s, format, constant)
		if _, ok := list[key]; ok {
			v.used[key]++
			v.process++
			return
		}
		report(lsgRuleUnlisted, "no renderer gives this line an App identity, and lsgProcessLevel names no "+
			"process-level site {file: %q, fn: %q, text: %q}", key.file, key.fn, key.text)
		return
	}

	v.appContext++
	v.via[via[0]]++
	if len(via) != 1 {
		report(lsgRuleOneIdentity, "identities %v: the line would carry %d app keys", via, len(via))
		return
	}
	if s.kind == lsgCalleeReject {
		// logReject's format lives in its body, a logf site of its own, and fills
		// both arguments into bare `reject=%s event_type=%s` values: a literal
		// handed to it reaches the line as written.
		for _, p := range lsgLiteralArgProblems(args, nil) {
			report(lsgRuleStrictParse, "%s", p)
		}
		return
	}
	if !formatted {
		report(lsgRuleFormat, "%s writes an App-context line without a format: use Printf with the identity as a "+
			"%%s argument, or (*Bot).logf", s.callee)
		return
	}
	if !constant {
		report(lsgRuleFormat, "the format %s is not a constant, so its fields cannot be judged",
			lsgRender(s.fset, formatExpr))
		return
	}
	verbs, ok := lsgVerbs(format)
	if !ok {
		report(lsgRuleFormat, "the format %q uses an explicit argument index, a '*' width or a dangling %%", format)
		return
	}
	if len(renderers) == 1 {
		if p := lsgIdentityProblem(renderers[0], format, verbs); p != "" {
			report(lsgRuleIdentityField, "%s", p)
		}
	}
	for _, p := range lsgKeyVerbProblems(format, verbs) {
		report(lsgRuleKeyVerb, "%s", p)
	}
	if p := lsgStrictProblem("the format "+strconv.Quote(format)+", filled as", lsgFillFormat(format, verbs, args)); p != "" {
		report(lsgRuleStrictParse, "%s", p)
	}
	for _, p := range lsgLiteralArgProblems(args, verbs) {
		report(lsgRuleStrictParse, "%s", p)
	}
}

// lsgFillFormat renders format the way a line carries it: a verb whose argument
// is a constant string and that does not quote it is filled with that constant,
// exactly as it reaches the line; every other verb with a placeholder value — a
// quoted word for %q (its quotes delimit it on the line), a bare word otherwise.
// A literal %% becomes the % it prints.
func lsgFillFormat(format string, verbs []lsgVerb, args []ast.Expr) string {
	var b strings.Builder
	last := 0
	for i, vb := range verbs {
		b.WriteString(strings.ReplaceAll(format[last:vb.start], "%%", "%"))
		c, constant := "", false
		if i < len(args) {
			c, constant = lsgConst(args[i])
		}
		switch {
		case vb.verb == 'q':
			b.WriteString(`"v"`)
		case constant:
			b.WriteString(c)
		default:
			b.WriteString("v")
		}
		last = vb.end
	}
	b.WriteString(strings.ReplaceAll(format[last:], "%%", "%"))
	return b.String()
}

// lsgStrictProblem strict-parses text as one log line and describes its
// anomalies, or returns "" when it has none. The parse is the one definition of
// "a field the reader cannot get back as written" every runtime judgement of
// RI2 uses (p21CheckLines, the delivery and summary checks), so the source guard
// and those judgements cannot drift apart.
func lsgStrictProblem(what, text string) string {
	_, anomalies := testutil.ParseLogFieldsStrict(text)
	if len(anomalies) == 0 {
		return ""
	}
	reported := make([]string, 0, len(anomalies))
	for _, a := range anomalies {
		reported = append(reported, a.String())
	}
	return fmt.Sprintf("%s %q, does not read back as written (remediation invariant RI2): %s",
		what, text, strings.Join(reported, "; "))
}

// lsgLiteralArgProblems strict-parses every string literal written inside the
// non-constant arguments of args (closures excluded), the part of a line the
// filled format cannot see: a literal joined to a variable reaches the line as
// written, next to whatever the variable holds. args[i] fills verbs[i]; a %q
// verb delimits whatever it is given and a constant argument is already part of
// the filled format, so neither is judged here.
//
// A nil verbs is a (*Bot).logReject site, whose arguments fill the bare values
// of `reject=%s event_type=%s` in logReject's own body: a constant argument is
// judged as such a value (`k=` + the constant), a literal inside any other
// argument on its own.
func lsgLiteralArgProblems(args []ast.Expr, verbs []lsgVerb) []string {
	var out []string
	for i, a := range args {
		if i < len(verbs) && verbs[i].verb == 'q' {
			continue
		}
		if c, constant := lsgConst(a); constant {
			if verbs == nil {
				if p := lsgStrictProblem("the constant argument, as the bare value", "k="+c); p != "" {
					out = append(out, p)
				}
			}
			continue
		}
		for _, lit := range lsgLiterals(a) {
			if p := lsgStrictProblem("the literal argument", lit); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// lsgFormatOf returns the format argument of a site, if its callee takes one.
func lsgFormatOf(s lsgSite) (ast.Expr, bool) {
	if len(s.expr.Args) == 0 {
		return nil, false
	}
	switch s.kind {
	case lsgCalleeLogf:
		return s.expr.Args[0], true
	case lsgCalleeLog:
		if sel, ok := s.expr.Fun.(*ast.SelectorExpr); ok && lsgLogFormatted[sel.Sel.Name] {
			return s.expr.Args[0], true
		}
	}
	return nil, false
}

// lsgKeyOf is the process-level key of a site.
func lsgKeyOf(s lsgSite, format string, constant bool) lsgKey {
	text := s.call
	switch {
	case constant:
		text = format
	case s.kind == lsgCalleeLog && len(s.expr.Args) == 1:
		if c, ok := lsgConst(s.expr.Args[0]); ok {
			text = c
		}
	}
	return lsgKey{file: s.file, fn: s.fn, text: text}
}

// lsgRendererCall is one renderer call found in a site's arguments.
type lsgRendererCall struct {
	via  lsgVia
	arg  int // index of the call argument it is, or -1 when it is nested in one
	text string
}

// lsgRenderersIn finds every renderer call in args, closures excluded.
func lsgRenderersIn(fset *token.FileSet, args []ast.Expr) []lsgRendererCall {
	var out []lsgRendererCall
	for i, a := range args {
		top := lsgUnparen(a)
		ast.Inspect(a, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				if via, ok := lsgRendererOf(x); ok {
					idx := -1
					if ast.Expr(x) == top {
						idx = i
					}
					out = append(out, lsgRendererCall{via: via, arg: idx, text: lsgRender(fset, x)})
				}
			}
			return true
		})
	}
	return out
}

// lsgRendererOf recognizes a renderer call by name and arity. lsgRendererDecls
// keeps the names unambiguous.
func lsgRendererOf(call *ast.CallExpr) (lsgVia, bool) {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		switch {
		case f.Sel.Name == "LogTag" && len(call.Args) == 0:
			return lsgViaApp, true
		case f.Sel.Name == "LogTag" && len(call.Args) == 1:
			return lsgViaConfig, true
		case f.Sel.Name == "logTag" && len(call.Args) == 0:
			return lsgViaDraft, true
		}
	case *ast.Ident:
		if f.Name == "invalidAppLogTag" {
			return lsgViaInvalid, true
		}
	}
	return "", false
}

// lsgLegacyProblem checks the legacy synthesis line's pin: its format carries
// app=%s exactly once, as the first verb, filled by DefaultAppID.
func lsgLegacyProblem(s lsgSite, format string, constant bool, args []ast.Expr) string {
	if !constant {
		return "the legacy synthesis line's format is not a constant"
	}
	at := strings.Index(format, lsgLegacyToken)
	if at < 0 || strings.Count(format, lsgLegacyToken) != 1 {
		return fmt.Sprintf("the format %q does not carry %s exactly once", format, lsgLegacyToken)
	}
	verbs, ok := lsgVerbs(format)
	if !ok || len(verbs) == 0 || verbs[0].start != at+len("app=") {
		return fmt.Sprintf("%s is not the first verb of %q", lsgLegacyToken, format)
	}
	if len(args) == 0 {
		return "no argument fills " + lsgLegacyToken
	}
	if id, ok := lsgUnparen(args[0]).(*ast.Ident); !ok || id.Name != lsgLegacyArg {
		return fmt.Sprintf("%s is filled by %s, want %s", lsgLegacyToken, lsgRender(s.fset, args[0]), lsgLegacyArg)
	}
	return ""
}

// lsgAppKeys counts the `app=` keys written in the site's literals: in the
// folded format when it is a constant (that is what reaches the line), in each
// literal otherwise, and in every literal of the other arguments.
func lsgAppKeys(formatExpr ast.Expr, format string, constant bool, args []ast.Expr) (int, []string) {
	n := 0
	var where []string
	count := func(s string) {
		if k := len(lsgAppKeyRe.FindAllStringIndex(s, -1)); k > 0 {
			n += k
			where = append(where, strconv.Quote(s))
		}
	}
	switch {
	case constant:
		count(format)
	case formatExpr != nil:
		for _, lit := range lsgLiterals(formatExpr) {
			count(lit)
		}
	}
	for _, a := range args {
		for _, lit := range lsgLiterals(a) {
			count(lit)
		}
	}
	return n, where
}

// lsgIdentityProblem checks that a direct renderer is a call argument whose
// verb is a standalone %s.
func lsgIdentityProblem(r lsgRendererCall, format string, verbs []lsgVerb) string {
	if r.arg < 1 {
		return fmt.Sprintf("%s is not itself an argument of the call: it is transformed or embedded before "+
			"it reaches the line", r.text)
	}
	k := r.arg - 1 // argument 0 is the format
	if k >= len(verbs) {
		return fmt.Sprintf("the format %q has no verb for %s", format, r.text)
	}
	vb := verbs[k]
	before := vb.start == 0 || lsgIsSpace(format[vb.start-1])
	after := vb.end == len(format) || lsgIsSpace(format[vb.end])
	if vb.verb != 's' || !before || !after {
		return fmt.Sprintf("%s fills %q in %q, want a %%s with whitespace or the string boundary on both sides, "+
			"so its app= / app_name= fields reach the line whole", r.text, format[vb.start:vb.end], format)
	}
	return ""
}

// lsgVerb is one formatting verb, format[start:end].
type lsgVerb struct {
	start, end int
	verb       byte
}

// lsgVerbs lists the verbs of format in order. ok is false for a shape the
// guard does not map onto arguments: an explicit argument index, a '*' width or
// precision, or a dangling '%'.
func lsgVerbs(format string) (verbs []lsgVerb, ok bool) {
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		j := i + 1
		if j < len(format) && format[j] == '%' {
			i = j
			continue
		}
		for j < len(format) && strings.IndexByte("+-# 0", format[j]) >= 0 {
			j++
		}
		for j < len(format) && format[j] >= '0' && format[j] <= '9' {
			j++
		}
		if j < len(format) && format[j] == '.' {
			j++
			for j < len(format) && format[j] >= '0' && format[j] <= '9' {
				j++
			}
		}
		if j >= len(format) || format[j] == '[' || format[j] == '*' {
			return nil, false
		}
		verbs = append(verbs, lsgVerb{start: i, end: j + 1, verb: format[j]})
		i = j
	}
	return verbs, true
}

// lsgKeyVerbProblems reports every `key=%verb` of format the parser would not
// read back as written: a key that is not identifier-shaped at a token start, or
// a byte glued to the value.
func lsgKeyVerbProblems(format string, verbs []lsgVerb) []string {
	var out []string
	for _, vb := range verbs {
		if vb.start == 0 || format[vb.start-1] != '=' {
			continue // a verb of the message text, not a field value
		}
		eq := vb.start - 1
		tok := eq
		for tok > 0 && !lsgIsSpace(format[tok-1]) {
			tok--
		}
		key, field := format[tok:eq], format[tok:vb.end]
		if !lsgIdentifier(key) {
			out = append(out, fmt.Sprintf("in %q the key %q is not identifier-shaped, so the parser drops the "+
				"whole field", format, key))
			continue
		}
		if vb.end == len(format) || lsgIsSpace(format[vb.end]) {
			continue
		}
		next := format[vb.end]
		if vb.verb == 'q' && strings.IndexByte(lsgAfterQuoted, next) >= 0 {
			continue
		}
		out = append(out, fmt.Sprintf("in %q the field %s is followed by %q: a value must end at whitespace or "+
			"the end of the line, or the byte is glued to it (a %%q value may also be followed by one of %q)",
			format, field, string(next), lsgAfterQuoted))
	}
	return out
}

// lsgListProblems reports every entry of list that gives no reason or does not
// match exactly its count of sites.
func lsgListProblems(list map[lsgKey]lsgEntry, used map[lsgKey]int) []string {
	keys := make([]lsgKey, 0, len(list))
	for key := range list {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.file != b.file {
			return a.file < b.file
		}
		if a.fn != b.fn {
			return a.fn < b.fn
		}
		return a.text < b.text
	})
	var out []string
	for _, key := range keys {
		e := list[key]
		name := fmt.Sprintf("process-level entry {file: %q, fn: %q, text: %s}", key.file, key.fn, strconv.Quote(key.text))
		if strings.TrimSpace(e.reason) == "" {
			out = append(out, name+" gives no reason why the line has no App context")
		}
		if got := used[key]; got != e.count || e.count < 1 {
			out = append(out, fmt.Sprintf("%s matched %d site(s), want %d: reword it with its line or drop it",
				name, got, e.count))
		}
	}
	return out
}

// lsgDeclProblems compares the declarations carrying a renderer's name with
// lsgRendererDecls.
func lsgDeclProblems(found []lsgDecl) []string {
	key := func(d lsgDecl) string { return d.file + " " + d.fn }
	want := map[string]bool{}
	for _, d := range lsgRendererDecls {
		want[key(d)] = true
	}
	got := map[string]bool{}
	var out []string
	for _, d := range found {
		got[key(d)] = true
		if !want[key(d)] {
			out = append(out, fmt.Sprintf("%s declares %s: the renderer names %v are reserved for %v, so a call of "+
				"it would be taken for an App identity", d.file, d.fn, lsgSortedNames(), lsgRendererDecls))
		}
	}
	for _, d := range lsgRendererDecls {
		if !got[key(d)] {
			out = append(out, fmt.Sprintf("renderer %s is no longer declared in %s: update lsgRendererDecls "+
				"together with the renderer", d.fn, d.file))
		}
	}
	return out
}

func lsgSortedNames() []string {
	names := make([]string, 0, len(lsgRendererNames))
	for n := range lsgRendererNames {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// lsgConst folds e into the string constant it spells: a string literal, or a
// parenthesized concatenation of them.
func lsgConst(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			s, err := strconv.Unquote(x.Value)
			return s, err == nil
		}
	case *ast.ParenExpr:
		return lsgConst(x.X)
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			a, okA := lsgConst(x.X)
			b, okB := lsgConst(x.Y)
			return a + b, okA && okB
		}
	}
	return "", false
}

// lsgLiterals returns every string literal written inside e, closures excluded.
func lsgLiterals(e ast.Expr) []string {
	var out []string
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if s, err := strconv.Unquote(x.Value); err == nil {
					out = append(out, s)
				}
			}
		}
		return true
	})
	return out
}

func lsgUnparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// lsgIsSpace reports a byte that separates two tokens of a log line.
func lsgIsSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\v' || c == '\f' || c == '\n'
}

// lsgIdentifier reports an identifier-shaped key: [A-Za-z_][A-Za-z0-9_]*.
func lsgIdentifier(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// lsgFuncName spells a declaration as synthesizeLegacy or (*Bot).logf.
func lsgFuncName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	return "(" + lsgRecvType(fd.Recv.List[0].Type) + ")." + fd.Name.Name
}

func lsgRecvType(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return "*" + lsgRecvType(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.IndexExpr:
		return lsgRecvType(x.X)
	case *ast.IndexListExpr:
		return lsgRecvType(x.X)
	}
	return "?"
}

// lsgRender prints a node on one line.
func lsgRender(fset *token.FileSet, n ast.Node) string {
	var b strings.Builder
	if err := printer.Fprint(&b, fset, n); err != nil {
		return "<unprintable>"
	}
	return lsgSpaceRe.ReplaceAllString(b.String(), " ")
}

// ---------------------------------------------------------------------------
// Self-check helpers
// ---------------------------------------------------------------------------

// lsgSelfCheckJudge runs the module scan's own two steps over one constructed
// declaration placed in file.
func lsgSelfCheckJudge(t *testing.T, file, decl string, list map[lsgKey]lsgEntry) lsgVerdict {
	t.Helper()
	scan, err := lsgScanSource(file, []byte("package p\n\n"+decl+"\n"))
	if err != nil {
		t.Fatalf("self-check fixture does not parse: %v\n%s", err, decl)
	}
	if len(scan.sites) == 0 {
		t.Fatalf("self-check fixture holds no log call site, so it judges nothing:\n%s", decl)
	}
	return lsgJudge(scan.sites, list)
}

// lsgReported reports whether some violation of v breaks rule.
func lsgReported(v lsgVerdict, rule lsgRule) bool {
	for _, viol := range v.violations {
		if viol.rule == rule {
			return true
		}
	}
	return false
}

func lsgDescribe(v lsgVerdict) string {
	parts := []string{fmt.Sprintf("app-context=%d process=%d", v.appContext, v.process)}
	for _, viol := range v.violations {
		parts = append(parts, fmt.Sprintf("[%s: %s]", viol.rule, viol.detail))
	}
	return strings.Join(parts, " ")
}
