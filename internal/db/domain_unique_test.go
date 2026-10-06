package db

// domain_unique_test.go owns Property 2 of the multi-app-support design:
// a domain is GLOBALLY UNIQUE and binding it is IDEMPOTENT for its owner.
//
// For an arbitrary sequence of (App_ID, open_id, domain) binding requests:
//
//   - every domain occurs exactly 0 or 1 times in domain_user (requirement 4.1);
//   - an unowned domain is written and belongs to the requester afterwards
//     (requirement 6.3);
//   - a domain already owned by the requester is an idempotent success whose row
//     count stays 1, with no second row (requirement 6.4);
//   - a domain owned by ANY other User_Key — a different open_id in the same App,
//     or the very same open_id under a different App — is rejected with
//     ErrDomainBoundToOther, leaves domain_user byte-for-byte unchanged, and
//     reports nothing about the occupant: not its App_ID, not that App's name,
//     not its open_id (requirements 6.5, 13.2);
//   - a manual binding receipt is rendered from cfg.App(appID).MailDomain and
//     from nothing else — it carries the bound domain and this App's own MX
//     target, and never another App's mail_domain, this App's
//     default_mail_domain or the Global_Config greeting host
//     (requirements 1.5, 6.9);
//   - an infrastructure write failure is propagated as an error distinct from
//     ErrDomainBoundToOther and changes nothing (requirement 6.11, db-layer half:
//     the App_ID is added to the message by the io-layer Domain_Service).
//
// Everything here is p2-prefixed: the package's other test files own the
// unprefixed helper names, and the other property files own idem / mdata /
// rollback / prst.
//
// The candidate pools are deliberately NOT drawn from testutil.GenAppID: two of
// the assertions above are absence-of-substring claims, and a one-byte App_ID
// like "a" would match inside any English sentence. Every p2 candidate is a
// distinctive multi-byte token, and TestP2FixturesAreDistinctive proves the
// pools are pairwise non-substring so the absence claims cannot false-positive.
// Byte-comparison pressure is kept by the near-miss pair
// ("p2app-team-a", "p2app-team-b"), which differs in its last byte only.
//
// Validates: Requirements 1.5, 4.1, 6.3, 6.4, 6.5, 6.9, 6.11, 13.2

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/i18n"
	"lark-forsaken-mail/internal/normalize"
	"lark-forsaken-mail/internal/testutil"
)

// p2MinSuccessfulTests is the number of samples the property must survive.
const p2MinSuccessfulTests = 100

// Sequence and candidate-pool bounds, straight from the Property 2 generator
// spec: 1..40 requests drawn over 2..4 Apps, 2..3 open_ids and 3..6 domains. The
// pools are small so collisions — the whole point of the property — are frequent
// rather than rare.
const (
	p2MinReqs    = 1
	p2MaxReqs    = 40
	p2MinApps    = 2
	p2MaxApps    = 4
	p2MinUsers   = 2
	p2MaxUsers   = 3
	p2MinDomains = 3
	p2MaxDomains = 6
)

// p2AppIDs are the App_ID candidates. All four satisfy requirement 2.1 (1..64
// bytes of a-z / 0-9 / '-' / '_'), and the last two differ in their final byte
// only, so a comparison that folded or truncated App_IDs instead of comparing
// bytes (requirement 4.14) would show up as a wrong owner.
var p2AppIDs = []string{
	"p2app-alpha",
	"p2app-bravo",
	"p2app-team-a",
	"p2app-team-b",
}

// p2AppNames are the apps[].name values. Requirement 6.5 forbids the name of the
// occupying App from appearing in a rejection, so each one is a distinctive token
// that could not occur in an error sentence by chance.
var p2AppNames = []string{
	"P2NameAlpha",
	"P2NameBravo",
	"P2NameTeamA",
	"P2NameTeamB",
}

// p2MailDomains are the per-App MX targets — the only value requirement 6.9
// allows in a manual binding receipt. Same shape and same label length for all
// four, so none is a substring of another and "receipt does not mention another
// App's mail_domain" is decidable by substring search.
var p2MailDomains = []string{
	"mxa.p2host.example",
	"mxb.p2host.example",
	"mxc.p2host.example",
	"mxd.p2host.example",
}

// p2DefaultMailDomains are the per-App "quick start" parent domains. They are
// deliberately DIFFERENT from p2MailDomains: a manual binding receipt that leaked
// one of them would be using the wrong field of the same App (requirement 1.5
// restricts mail_domain to the MX target and the greeting-host fallback).
var p2DefaultMailDomains = []string{
	"dfa.p2host.example",
	"dfb.p2host.example",
	"dfc.p2host.example",
	"dfd.p2host.example",
}

// p2LarkAppIDs are pairwise distinct Lark_App_IDs, so a multi-App document is not
// rejected by requirement 13.8's duplicate (platform, Lark_App_ID) check.
var p2LarkAppIDs = []string{
	"cli_p2a0000000000001",
	"cli_p2b0000000000002",
	"cli_p2c0000000000003",
	"cli_p2d0000000000004",
}

// p2Platforms alternates the two open-platform endpoints across the generated
// Apps, so every sample is a mixed feishu/lark deployment (requirement 1.13).
var p2Platforms = []string{config.PlatformFeishu, config.PlatformLark}

// p2OpenIDs are the open_id candidates, shared by every App on purpose: the same
// open_id acting under two App_IDs is two unrelated users, and the second one
// must NOT be able to take over the first one's domain (requirement 6.5). Values
// follow the Lark shape, "ou_" plus 32 hex bytes, which also makes them long
// enough for the absence-of-substring claim to be sound.
var p2OpenIDs = []string{
	"ou_p2000000000000000000000000000001",
	"ou_p2000000000000000000000000000002",
	"ou_p2000000000000000000000000000003",
}

// p2Domains are the domains being bound. They are already in normalized form
// (lowercase ASCII, total <= 253, every label <= 63), which is the precondition
// requirement 6.3 puts on the value reaching the domain PRIMARY KEY:
// normalization happens one layer up, so the db layer receives canonical keys.
// TestP2FixturesAreDistinctive asserts the normalizer agrees.
var p2Domains = []string{
	"d1.p2bind.example",
	"d2.p2bind.example",
	"d3.p2bind.example",
	"d4.p2bind.example",
	"d5.p2bind.example",
	"d6.p2bind.example",
}

// p2GreetDomain is the Global_Config mail_domain: the SMTP greeting host
// (requirement 1.4). It must never turn up in a binding receipt, which is what
// separates it from the per-App MX target of requirement 1.5.
const p2GreetDomain = "greet.p2host.example"

// p2CancelDomain is bound by nobody. It only ever appears in the
// canceled-context write of requirement 6.11, so it can never collide with the
// generated sequence.
const p2CancelDomain = "cancelled.p2bind.example"

// p2AppSecret is a placeholder credential: validation only requires app_secret to
// be non-empty, and nothing in this file asserts anything about its value.
const p2AppSecret = "p2-app-secret-placeholder"

// p2Langs are the languages each receipt is rendered in. Both are checked because
// the MX target is a format argument, not a translated word: it must survive
// every translation of the same key.
var p2Langs = []string{config.LangEN, config.LangZH}

// p2UserKey is the ownership identity of requirement 4.7: an open_id alone is
// not one, so the model is keyed on the pair.
type p2UserKey struct {
	appID  string
	larkID string
}

// p2Req is one drawn binding request. The three fields are raw integers reduced
// modulo the drawn pool sizes at replay time, so the pools can change size
// without touching the generator.
type p2Req struct {
	AppI    int
	UserI   int
	DomainI int
}

// p2Scenario is one complete sample: how wide the three candidate pools are for
// this run, and the request sequence to replay over them.
type p2Scenario struct {
	Apps    int
	Users   int
	Domains int
	Reqs    []p2Req
}

// p2GenScenario draws a p2Scenario: pool widths inside the Property 2 bounds and
// a request sequence of 1..40 entries.
func p2GenScenario() gopter.Gen {
	return gen.IntRange(p2MinReqs, p2MaxReqs).FlatMap(func(v interface{}) gopter.Gen {
		return gopter.CombineGens(
			gen.IntRange(p2MinApps, p2MaxApps),
			gen.IntRange(p2MinUsers, p2MaxUsers),
			gen.IntRange(p2MinDomains, p2MaxDomains),
			gen.SliceOfN(v.(int), p2GenReq()),
		).Map(func(vals []interface{}) p2Scenario {
			return p2Scenario{
				Apps:    vals[0].(int),
				Users:   vals[1].(int),
				Domains: vals[2].(int),
				Reqs:    vals[3].([]p2Req),
			}
		})
	}, reflect.TypeOf(p2Scenario{}))
}

// p2GenReq draws one request as three unbiased selectors.
func p2GenReq() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) p2Req {
		return p2Req{
			AppI:    vals[0].(int),
			UserI:   vals[1].(int),
			DomainI: vals[2].(int),
		}
	})
}

// p2Outcome counts how often each of the three branches was exercised, so a
// passing run can report that the generator really produced fresh writes,
// idempotent re-binds AND cross-user conflicts rather than only the easy case.
type p2Outcome struct {
	fresh      int
	idempotent int
	conflict   int
}

// ---------------------------------------------------------------------------
// Property 2
// ---------------------------------------------------------------------------

// TestDomainGlobalUniquenessProperty is Property 2.
//
// Each sample loads a real multi-App configuration from disk, migrates a fresh
// database, replays the drawn binding sequence through the public InsertDomain,
// and after EVERY request compares the whole domain_user table against an
// independent in-memory model of "the first User_Key to bind a domain owns it
// forever". The model is what makes the three outcomes decidable without asking
// the implementation what it thinks the state is.
//
// Validates: Requirements 1.5, 4.1, 6.3, 6.4, 6.5, 6.9, 6.11, 13.2
//
// Feature: multi-app-support, Property 2: 对于任意 User_Key 序列与域名序列构成的绑定请求序列，执行后 domain_user 中每个 domain 恰好出现 0 或 1 次；且对任意单个请求：若目标域名当前无归属则写入成功并归属请求方；若已归属请求方自身则返回幂等成功且该域名行数保持为 1、不新增行；若已归属任何其它 User_Key（含同一 App 的其它 open_id 与其它 App 的任意 open_id）则返回「域名已被占用」、domain_user 内容不变、内存路由映射不变，且错误信息与回执文本不含占用方的 App_ID、App 的 name 与 open_id。
func TestDomainGlobalUniquenessProperty(t *testing.T) {
	// config.Load and the migration both log; capture the output so 100 samples
	// do not bury a real failure message.
	testutil.CaptureLogs(t)

	cfgDir := t.TempDir()
	dataRoot := t.TempDir()

	var seen p2Outcome
	defer func() {
		t.Logf("COVERAGE fresh=%d idempotent=%d conflict=%d",
			seen.fresh, seen.idempotent, seen.conflict)
	}()

	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p2MinSuccessfulTests
	properties := gopter.NewProperties(params)

	properties.Property("a domain has at most one owner, re-binding it is idempotent, "+
		"and taking it from another User_Key is refused without naming them", prop.ForAll(
		func(s p2Scenario) string {
			return p2RunScenario(t, cfgDir, dataRoot, s, &seen)
		},
		p2GenScenario(),
	))

	properties.TestingRun(t)
}

// p2RunScenario replays one sample and returns "" when the property held, or the
// failure message gopter should report.
func p2RunScenario(t *testing.T, cfgDir, dataRoot string, s p2Scenario, seen *p2Outcome) string {
	t.Helper()

	cfg, err := p2LoadConfig(cfgDir, dataRoot, s.Apps)
	if err != nil {
		return fmt.Sprintf("build %d-App configuration: %v", s.Apps, err)
	}

	d, err := New(cfg)
	if err != nil {
		return fmt.Sprintf("db.New: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()
	if _, err := NewMigrator(d).Migrate(ctx); err != nil {
		return fmt.Sprintf("Migrate: %v", err)
	}

	// owners is the oracle: domain -> the User_Key that bound it first.
	owners := make(map[string]p2UserKey, s.Domains)

	for i, r := range s.Reqs {
		domain := p2Domains[r.DomainI%s.Domains]
		requester := p2UserKey{
			appID:  p2AppIDs[r.AppI%s.Apps],
			larkID: p2OpenIDs[r.UserI%s.Users],
		}
		occupant, taken := owners[domain]

		err := d.InsertDomain(ctx, domain, requester.appID, requester.larkID)

		switch {
		case !taken:
			// Requirement 6.3: an unowned domain is written and belongs to the
			// requester from now on.
			if err != nil {
				return fmt.Sprintf("request %d: binding the unowned domain %s to %v failed: %v",
					i, domain, requester, err)
			}
			owners[domain] = requester
			seen.fresh++
			if msg := p2CheckReceipt(cfg, requester.appID, domain); msg != "" {
				return fmt.Sprintf("request %d: %s", i, msg)
			}

		case occupant == requester:
			// Requirement 6.4: re-binding your own domain succeeds and adds no row.
			if err != nil {
				return fmt.Sprintf("request %d: re-binding %s to its own owner %v is not "+
					"idempotent: %v", i, domain, requester, err)
			}
			seen.idempotent++
			if msg := p2CheckReceipt(cfg, requester.appID, domain); msg != "" {
				return fmt.Sprintf("request %d: %s", i, msg)
			}

		default:
			// Requirements 6.5 / 13.2: any other User_Key is refused, and the
			// refusal says nothing about who holds the domain.
			if !errors.Is(err, ErrDomainBoundToOther) {
				return fmt.Sprintf("request %d: %v tried to bind %s, held by %v: got err %v, "+
					"want ErrDomainBoundToOther", i, requester, domain, occupant, err)
			}
			seen.conflict++
			if msg := p2CheckNoOccupantDisclosure(err, occupant); msg != "" {
				return fmt.Sprintf("request %d: %s", i, msg)
			}
		}

		// The owner of record is the model's owner in every branch, including the
		// refused one — a rejected request must not have moved the binding.
		gotApp, gotLark, found, err := d.SelectByDomain(ctx, domain)
		if err != nil {
			return fmt.Sprintf("request %d: SelectByDomain(%s): %v", i, domain, err)
		}
		want := owners[domain]
		if !found || gotApp != want.appID || gotLark != want.larkID {
			return fmt.Sprintf("request %d: %s is owned by (%q,%q) found=%t, want (%q,%q)",
				i, domain, gotApp, gotLark, found, want.appID, want.larkID)
		}

		// Requirement 4.1, per request: this domain holds exactly one row, and the
		// table as a whole still equals the model.
		if n, err := p2CountDomainRows(d, domain); err != nil {
			return fmt.Sprintf("request %d: count rows of %s: %v", i, domain, err)
		} else if n != 1 {
			return fmt.Sprintf("request %d: domain_user holds %d rows for %s, want exactly 1",
				i, n, domain)
		}
		if msg := p2CheckTable(ctx, d, owners); msg != "" {
			return fmt.Sprintf("request %d: %s", i, msg)
		}
	}

	// Requirement 4.1, over the whole run: no domain is duplicated, asked of SQL
	// rather than of the model.
	dup, err := p2CountDuplicateDomains(d)
	if err != nil {
		return fmt.Sprintf("count duplicate domains: %v", err)
	}
	if dup != 0 {
		return fmt.Sprintf("%d domain(s) occur more than once in domain_user, want none", dup)
	}
	if got := countRows(t, d, "domain_user"); got != len(owners) {
		return fmt.Sprintf("domain_user holds %d rows, want %d (one per bound domain)",
			got, len(owners))
	}

	// Requirement 6.11 (db-layer half): an infrastructure write failure is
	// propagated as something other than a conflict and changes nothing. A
	// canceled context is checked by database/sql before a connection is even
	// acquired, so no statement can reach SQLite.
	return p2CheckWriteFailure(ctx, d, owners)
}

// p2CheckWriteFailure asserts that a failing write is reported and leaves the
// table untouched (requirement 6.11).
func p2CheckWriteFailure(ctx context.Context, d *DB, owners map[string]p2UserKey) string {
	dead, cancel := context.WithCancel(ctx)
	cancel()

	err := d.InsertDomain(dead, p2CancelDomain, p2AppIDs[0], p2OpenIDs[0])
	if err == nil {
		return fmt.Sprintf("binding %s on a failed connection reported success", p2CancelDomain)
	}
	if errors.Is(err, ErrDomainBoundToOther) {
		return fmt.Sprintf("a write failure was reported as a domain conflict: %v", err)
	}
	if _, _, found, ferr := d.SelectByDomain(ctx, p2CancelDomain); ferr != nil {
		return fmt.Sprintf("SelectByDomain(%s) after the failed write: %v", p2CancelDomain, ferr)
	} else if found {
		return fmt.Sprintf("%s was bound even though the write failed", p2CancelDomain)
	}
	if msg := p2CheckTable(ctx, d, owners); msg != "" {
		return "after a failed write: " + msg
	}
	return ""
}

// p2CheckTable compares the entire domain_user table against the model: same
// number of rows, every domain present exactly once, and every row carrying the
// full User_Key the model expects (requirement 4.1).
func p2CheckTable(ctx context.Context, d *DB, owners map[string]p2UserKey) string {
	rows, err := d.SelectAllDomainUser(ctx)
	if err != nil {
		return fmt.Sprintf("SelectAllDomainUser: %v", err)
	}
	if len(rows) != len(owners) {
		return fmt.Sprintf("domain_user holds %d row(s), want %d", len(rows), len(owners))
	}

	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		if seen[row.Domain] {
			return fmt.Sprintf("domain %s occurs more than once in domain_user", row.Domain)
		}
		seen[row.Domain] = true

		want, ok := owners[row.Domain]
		if !ok {
			return fmt.Sprintf("domain_user holds %s, which was never bound", row.Domain)
		}
		if row.AppID != want.appID || row.LarkID != want.larkID {
			return fmt.Sprintf("%s is owned by (%q,%q), want (%q,%q)",
				row.Domain, row.AppID, row.LarkID, want.appID, want.larkID)
		}
	}
	for domain := range owners {
		if !seen[domain] {
			return fmt.Sprintf("%s was bound but is missing from domain_user", domain)
		}
	}
	return ""
}

// p2CheckReceipt asserts the manual binding receipt of requirements 1.5 and 6.9:
// cfg.App(appID).MailDomain is its ONLY source of an MX target. The rendering
// goes through the same i18n key and argument order the channel layer uses, in
// both languages, and the receipt must not mention
//
//   - any other App's mail_domain (that would be a cross-App leak),
//   - this App's default_mail_domain (the quick-start parent, requirement 6.13
//     keeps it out of the manual receipt), or
//   - the Global_Config greeting host (requirement 1.4 reserves it for EHLO).
func p2CheckReceipt(cfg *config.Config, appID, domain string) string {
	app, ok := cfg.App(appID)
	if !ok {
		return fmt.Sprintf("cfg.App(%q) reports a configured App as unknown", appID)
	}
	if app.MailDomain == "" {
		return fmt.Sprintf("App %q has no mail_domain to render as the MX target", appID)
	}

	for _, lang := range p2Langs {
		receipt := i18n.Tf("toast_bound", lang, domain, app.MailDomain, domain)
		if receipt == "" {
			return fmt.Sprintf("the %s binding receipt is empty", lang)
		}
		if !strings.Contains(receipt, domain) {
			return fmt.Sprintf("the %s receipt does not name the bound domain %s: %q",
				lang, domain, receipt)
		}
		if !strings.Contains(receipt, app.MailDomain) {
			return fmt.Sprintf("the %s receipt does not name App %q's MX target %s: %q",
				lang, appID, app.MailDomain, receipt)
		}
		if strings.Contains(receipt, app.DefaultMailDomain) {
			return fmt.Sprintf("the %s receipt leaks App %q's default_mail_domain %s: %q",
				lang, appID, app.DefaultMailDomain, receipt)
		}
		if strings.Contains(receipt, p2GreetDomain) {
			return fmt.Sprintf("the %s receipt leaks the Global_Config greeting host %s: %q",
				lang, p2GreetDomain, receipt)
		}
		for _, other := range cfg.Apps() {
			if other.ID == appID {
				continue
			}
			if strings.Contains(receipt, other.MailDomain) {
				return fmt.Sprintf("the %s receipt of App %q leaks App %q's mail_domain %s: %q",
					lang, appID, other.ID, other.MailDomain, receipt)
			}
		}
	}
	return ""
}

// p2CheckNoOccupantDisclosure asserts the confidentiality half of requirements
// 6.5 and 13.2: the rejection may say the domain is unavailable, but not who
// holds it. All three identity values are distinctive tokens
// (TestP2FixturesAreDistinctive), so a substring search here cannot false-report.
func p2CheckNoOccupantDisclosure(err error, occupant p2UserKey) string {
	text := err.Error()

	if strings.Contains(text, occupant.appID) {
		return fmt.Sprintf("the rejection discloses the occupying App_ID %q: %q", occupant.appID, text)
	}
	if strings.Contains(text, occupant.larkID) {
		return fmt.Sprintf("the rejection discloses the occupying open_id: %q", text)
	}
	for i, id := range p2AppIDs {
		if id != occupant.appID {
			continue
		}
		if name := p2AppNames[i]; strings.Contains(text, name) {
			return fmt.Sprintf("the rejection discloses the occupying App's name %q: %q", name, text)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Fixture construction
// ---------------------------------------------------------------------------

// p2LoadConfig writes a real configuration document with apps Apps and loads it
// through the public config.Load, so the App snapshots the receipt assertions
// read are produced by the same code path the running bot uses. Each sample gets
// its own data directory, hence its own database file.
func p2LoadConfig(cfgDir, dataRoot string, apps int) (*config.Config, error) {
	dataDir, err := os.MkdirTemp(dataRoot, "p2-data-*")
	if err != nil {
		return nil, err
	}

	elems := make([]string, 0, apps)
	for i := 0; i < apps; i++ {
		elems = append(elems, fmt.Sprintf(
			`{"id": %q, "name": %q, "platform": %q, "mail_domain": %q, `+
				`"default_mail_domain": %q, "app_id": %q, "app_secret": %q}`,
			p2AppIDs[i], p2AppNames[i], p2Platforms[i%len(p2Platforms)],
			p2MailDomains[i], p2DefaultMailDomains[i], p2LarkAppIDs[i], p2AppSecret,
		))
	}

	// The top-level mail_domain is the greeting host only (requirement 1.4); every
	// App states its own mail_domain and default_mail_domain, so no field falls
	// back and the document is free of deprecation warnings.
	body := fmt.Sprintf(`{
	  "default_lang": %q,
	  "data_dir": %q,
	  "mail_domain": %q,
	  "apps": [%s]
	}`,
		config.LangZH,
		filepath.ToSlash(dataDir),
		p2GreetDomain,
		strings.Join(elems, ",\n"),
	)

	f, err := os.CreateTemp(cfgDir, "p2-config-*.json")
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return config.Load(f.Name())
}

// p2CountDomainRows counts the rows domain_user holds for one domain. Under a
// correct schema the answer is 0 or 1 by construction — domain is the PRIMARY KEY
// — which is exactly the claim of requirement 4.1 and therefore worth asking
// rather than assuming.
func p2CountDomainRows(d *DB, domain string) (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM domain_user WHERE domain = ?`, domain).Scan(&n)
	return n, err
}

// p2CountDuplicateDomains returns how many distinct domains hold more than one
// row in domain_user (requirement 4.1).
func p2CountDuplicateDomains(d *DB) (int, error) {
	var n int
	err := d.db.QueryRow(
		`SELECT COUNT(*) FROM (SELECT domain FROM domain_user GROUP BY domain HAVING COUNT(*) > 1)`,
	).Scan(&n)
	return n, err
}

// ---------------------------------------------------------------------------
// Fixture self-check
// ---------------------------------------------------------------------------

// TestP2FixturesAreDistinctive validates the two structural assumptions the
// property's absence-of-substring assertions rest on, so a fixture edit cannot
// silently weaken them:
//
//   - every generated domain is already normalized, which is the form
//     requirement 6.3 puts into the domain PRIMARY KEY;
//   - no App_ID, App name, open_id, mail_domain, default_mail_domain or greeting
//     host is a substring of any other value in the fixture set, and none of them
//     occurs in the text of ErrDomainBoundToOther.
//
// The second point is what makes "the rejection does not mention the occupant"
// and "the receipt does not mention another App's mail_domain" decidable by
// substring search at all.
func TestP2FixturesAreDistinctive(t *testing.T) {
	for _, domain := range p2Domains {
		got, err := normalize.Domain(domain)
		if err != nil {
			t.Fatalf("normalize.Domain(%q): %v", domain, err)
		}
		if got != domain {
			t.Errorf("normalize.Domain(%q) = %q; the fixture must already be normalized", domain, got)
		}
	}
	if got, err := normalize.Domain(p2CancelDomain); err != nil || got != p2CancelDomain {
		t.Errorf("normalize.Domain(%q) = %q, %v; want the input unchanged and no error",
			p2CancelDomain, got, err)
	}

	var values []string
	values = append(values, p2AppIDs...)
	values = append(values, p2AppNames...)
	values = append(values, p2OpenIDs...)
	values = append(values, p2MailDomains...)
	values = append(values, p2DefaultMailDomains...)
	values = append(values, p2Domains...)
	values = append(values, p2GreetDomain, p2CancelDomain)

	for i, a := range values {
		if a == "" {
			t.Fatalf("fixture value %d is empty", i)
		}
		if strings.Contains(ErrDomainBoundToOther.Error(), a) {
			t.Errorf("fixture value %q occurs in the ErrDomainBoundToOther text, so an absence "+
				"assertion about it would always fail", a)
		}
		for j, b := range values {
			if i == j {
				continue
			}
			if a == b {
				t.Errorf("fixture values %d and %d are both %q; every value must be distinct", i, j, a)
				continue
			}
			if strings.Contains(b, a) {
				t.Errorf("fixture value %q contains %q; a substring search for the shorter one "+
					"would false-report on text carrying the longer one", b, a)
			}
		}
	}

	// The near-miss pair is the point of p2AppIDs[2] / p2AppIDs[3]: equal length,
	// differing in the last byte only, so they are neither substrings of each
	// other (which the loop above requires) nor distinguishable by a comparison
	// that folded or truncated App_IDs (which requirement 4.14 forbids).
	a, b := p2AppIDs[2], p2AppIDs[3]
	if len(a) != len(b) || a == b || a[:len(a)-1] != b[:len(b)-1] {
		t.Errorf("p2AppIDs must keep a near-miss pair differing in the last byte only, got %q / %q",
			a, b)
	}
}
