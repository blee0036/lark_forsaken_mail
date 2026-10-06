package lark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	larksdk "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/smtp"
	"lark-forsaken-mail/internal/testutil"
)

// This file owns Property 21 — "log lines are attributable to exactly one App".
//
// One sample is a one-to-five-App deployment (names present or empty, platforms
// mixed, administrator and upload endpoint configured or not) plus a sequence of
// one to thirty operations drawn by weight from the four classes requirement 14.7
// names: domain bind, domain unbind, mail delivery and broadcast. Every operation
// runs through the production code path — the event wrappers for the two domain
// commands and the /send_all entry, io.HandleMail for delivery, io.StartBroadcast
// for the broadcast worker — with the standard logger captured, and the lines it
// produced are judged on their own:
//
//	(a) every line parses out EXACTLY ONE `app` field whose value equals the
//	    context App_ID byte for byte (requirement 14.1);
//	(b) the set of `app` values parsed out of ALL lines of ONE operation has
//	    cardinality 1, which is what makes `app=<App_ID>` a sufficient filter for
//	    that App's four operation classes (requirement 14.7);
//	(c) an App with a non-empty `name` has `app_name=<name>` on every line
//	    (requirement 14.8); an App with an empty name has NO `app_name` key at all
//	    — not an empty placeholder (requirement 14.9);
//	(d) a delivery line additionally parses out `open_id` and the hit receiving
//	    domain(s) (requirements 8.9, 14.7);
//	(e) (f) (g) every line is a sequence of fields the parse reads back
//	    faithfully (requirement 2.13, invariant RI2): no bare value ends in
//	    glued punctuation, no `key=value` token has a key that is not
//	    identifier-shaped, and no key — in particular none of the four checked
//	    keys `app` / `app_name` / `event_type` / `reject` — occurs twice on one
//	    line. These are judged BEFORE (a)-(d), because a dropped, widened or
//	    shadowed field makes every value claim about that line meaningless.
//
// Two production line families no sampled operation can reach — the
// count-anomaly warning of a corrupt broadcast_job replay (task 5.2) and the
// recovered-panic entry of both event guards (task 5.3) — are judged by the same
// p21CheckLines in the "directed lines" subtest, over every name of p21Names.
//
// THE JUDGEMENT IS PARSED, NEVER SUBSTRING-MATCHED (requirement 15.26). Every
// claim above compares testutil.ParseLogFields / ParseLogFieldsMulti values for
// EQUALITY. A substring judgement is guaranteed to misfire here: a valid App_ID
// may be a single byte (requirement 2.1), so "a" inevitably occurs inside
// domains, prose and other App_IDs — which is why the generator deliberately
// draws single-byte App_IDs and mutually-prefixing App_ID pairs (via
// testutil.GenAppID / GenAppIDPair) and the run asserts it actually saw both.
// Property 20's 8-byte sliding-window substring judgement is the opposite case
// and stays as it is (design "与 Property 20 的判据为何不同").
//
// Failure injection is not decoration: the delivery and reply log points only
// exist on failure paths (a successful card send logs nothing), so each operation
// draws whether THIS App's Sender and Uploader refuse. Without it three of the
// four classes would produce no lines and the property would be vacuous — which
// is why the run also fails if any class was never observed producing a line.
//
// Every delivered mail carries one attachment named from p21AttachmentNames, so
// a refused delivery also reaches the attachment-send failure line — the one
// delivery line whose text carries a value the external sender chose. The pool
// is hostile on purpose (whitespace, quotes, '=', a newline, a forged `app=` key
// of another App of the sample), and the line is held to the whole judgement
// plus p21CheckAttachmentLines (Finding F-151).
//
// Scope note: requirements 14.2 / 14.3 (the per-App and global startup summary
// lines) are emitted by cmd/bot's logAppSummaries / logGlobalSummary, so their
// assertions live in cmd/bot/summary_test.go (design "启动汇总相关断言（需求
// 14.2、14.3）"). This file covers the App-attribution half of Property 21, which
// is everything internal/lark and its io collaborators emit.
//
// The App shapes, the distinct-App_ID draw and the failure formatter build on the
// helpers startup_gate_test.go and commands_test.go already own (sgMessageEvent,
// sgDrawString, sgFailf, newFakeSender, jsonResp), so one definition stays
// authoritative.

// ---------------------------------------------------------------------------
// Bounds, pools and fixed identities
// ---------------------------------------------------------------------------

const (
	// p21MinApps / p21MaxApps are the App-count range. One App is included on
	// purpose: `app=` must be present even when there is nothing to disambiguate.
	p21MinApps = 1
	p21MaxApps = 5

	// p21MinOps / p21MaxOps bound the operation sequence.
	p21MinOps = 1
	p21MaxOps = 30

	// p21MinSuccessfulTests is the number of samples the property must survive.
	p21MinSuccessfulTests = 100

	// Draw probabilities, in percent.
	p21EmptyNamePct  = 40 // App name left empty (requirement 14.9's half)
	p21AdminPct      = 70 // App configures a broadcast administrator
	p21UploadPct     = 50 // App configures an upload endpoint
	p21SendFailPct   = 60 // this operation's Sender refuses every send
	p21UploadFailPct = 50 // this operation's Uploader refuses the upload
	p21PairPct       = 40 // overwrite two App_IDs with a landmark prefix pair
	p21ShortIDPct    = 25 // force a single-byte App_ID into the sample

	// p21UserOpenID owns every seeded domain of every App: the SAME open_id under
	// several App_IDs, which is the shape that makes a mis-attributed log line
	// observable at all.
	p21UserOpenID = "ou_p21_user"
	// p21AdminOpenID is the administrator of every App that configures one, and
	// p21StrangerOpenID is an open_id that is nobody's administrator — the
	// operator variant that produces a `reject=` refusal line.
	p21AdminOpenID    = "ou_p21_admin"
	p21StrangerOpenID = "ou_p21_stranger"

	// p21OrphanAppID owns a domain_user row but is deliberately ABSENT from the
	// configuration, so a delivery to its domain takes the Orphan_App_ID warning
	// path (requirement 8.5). Its log tag degrades to a bare `app=<App_ID>` with
	// no `app_name`, which is criterion (c)'s "key absent" case from a second,
	// independent direction.
	p21OrphanAppID  = "p21-orphan-app"
	p21OrphanOpenID = "ou_p21_orphan"
	p21OrphanDomain = "p21-orphan.seed.test"

	// p21BroadcastWait bounds how long a sample waits for one broadcast worker to
	// reach its terminal exit. It is generous because the wait is deterministic
	// (the finalizer signals it), so it can only be reached by a real hang.
	p21BroadcastWait = 20 * time.Second

	// p21MailFrom is the MIME From of every delivered mail. Its domain is never
	// bound and never blocked, so no delivery is skipped by the sender filter.
	p21MailFrom = "notice@p21-from.test"
)

// p21Names are the display names an App may configure: ASCII, underscores,
// dashes, mixed case, CJK and a single character, plus the two shapes
// requirement 2.8 names — a name containing WHITESPACE and a name containing
// '='. config.App.LogTag used to write `app_name=<Name>` bare, which cut the
// first shape at its first space and turned the second into an extra field (the
// last sample even into a second `app` key, re-attributing the line to another
// App). It now %q-delimits the value, so claims (a) and (c) must see exactly one
// `app` key and the name back whole; the pool carrying both shapes is the
// generator half of that fix, and assertNonVacuous proves both were judged.
var p21Names = []string{
	"p21-app-zero", "app_one", "团队二", "P21-App-Three", "x",
	// whitespace only (requirement 2.8)
	"p21 App Four", "团队 五",
	// '=' only, and '=' + whitespace forging a second `app` key (requirement 2.8)
	"p21=six", "ops app=p21-intruder x",
}

// p21Platforms is the platform draw: a sample is typically a mixed feishu / lark
// deployment (requirement 1.13), which must not change anything about `app=`.
var p21Platforms = []string{config.PlatformFeishu, config.PlatformLark}

// p21OtherApp is the placeholder p21AttachmentName replaces with the App_ID of
// ANOTHER App of the sample — the next App in the sample's order, or
// p21OrphanAppID when the sample has a single App.
const p21OtherApp = "{other-app}"

// p21AttachmentNames are the file names a delivered mail's one attachment may
// carry. The name is the external sender's choice (smtp.ParseMail takes it from
// the Content-Disposition filename) and LarkSender's upload error repeats it, so
// the pool is mostly hostile: whitespace, a forged `app=` key of another App
// (with whitespace, with quotes, after a newline), '=' with punctuation and a
// non-ASCII name with a space. Before Finding F-151 was fixed the delivery line
// wrote the name as a bare %q word of its message text and the Sender's error
// after it, where such a name parsed as fields of its own — the forged `app=`
// re-attributing the line to another App.
var p21AttachmentNames = []string{
	"p21-note.txt",
	"p21 quarterly report.pdf",
	"q app=" + p21OtherApp + " x.pdf",
	`say "hi" app=` + p21OtherApp + `.txt`,
	"k=v;w=(1).txt",
	"line1\napp=" + p21OtherApp + ".txt",
	"报告 二.pdf",
}

// ---------------------------------------------------------------------------
// Scenario
// ---------------------------------------------------------------------------

// p21OpKind is one of the four operation classes requirement 14.7 enumerates.
type p21OpKind int

const (
	p21OpBind      p21OpKind = iota // /bind <domain>
	p21OpUnbind                     // /dismiss <domain>
	p21OpDeliver                    // inbound mail delivery
	p21OpBroadcast                  // administrator broadcast
	p21OpKindCount
)

func (k p21OpKind) String() string {
	switch k {
	case p21OpBind:
		return "bind"
	case p21OpUnbind:
		return "unbind"
	case p21OpDeliver:
		return "deliver"
	default:
		return "broadcast"
	}
}

// p21Op is one operation: which class, which App's context it runs in, and the
// per-class knobs that decide which log points it reaches.
type p21Op struct {
	Kind p21OpKind
	App  int // index into the sample's Apps

	// SendFail / UploadFail make THIS App's Sender / Uploader refuse for the
	// duration of the operation, which is what brings the delivery and reply log
	// points into existence.
	SendFail   bool
	UploadFail bool

	// Domain is the raw bind / unbind argument, drawn from testutil.GenDomain so
	// unnormalizable spellings occur too (they must log nothing at all).
	Domain string
	// Owned makes an unbind target a domain the user really owns, so the unbind
	// actually removes a row and reaches its confirmation log point.
	Owned bool

	// Orphan makes a delivery target the Orphan_App_ID's domain; TwoAddrs adds a
	// second recipient so the hit-domain field carries more than one domain.
	Orphan   bool
	TwoAddrs bool
	// Attachment indexes p21AttachmentNames: the name of the delivered mail's
	// one attachment.
	Attachment int

	// Direct selects io.StartBroadcast (the worker and its terminal log) over the
	// /send_all command entry; Admin decides whether the command's operator is
	// this App's administrator (authorized) or a stranger (a `reject=` line).
	Direct bool
	Admin  bool
}

// p21Scenario is one sample: the App set and the operation sequence over it.
type p21Scenario struct {
	AppIDs    []string
	Names     []string
	Platforms []string
	HasAdmin  []bool
	HasUpload []bool
	Ops       []p21Op
}

// ---------------------------------------------------------------------------
// Sender / Uploader stubs
// ---------------------------------------------------------------------------

// p21Sender is the switchable outcome of one App's message sends. It is the
// state behind a real *LarkSender (built on the package's fake HTTP transport),
// so the Bot's replies, the mail delivery and the broadcast fan-out of one App
// all go through the SAME instance the way production wires them.
type p21Sender struct {
	fail  atomic.Bool
	calls atomic.Int64
}

// p21NewSender builds the *LarkSender backed by st. A refused send answers with a
// non-zero business code, which LarkSender turns into an error carrying only
// code / msg / log_id — no `app`, `open_id` or `domain` field that could satisfy
// an assertion by accident.
func p21NewSender(st *p21Sender) *LarkSender {
	return newFakeSender(func(req *http.Request, _ []byte) *http.Response {
		if !strings.HasSuffix(req.URL.Path, "/im/v1/messages") &&
			!strings.HasSuffix(req.URL.Path, "/im/v1/files") {
			return jsonResp(`{"code":0,"msg":"ok"}`)
		}
		st.calls.Add(1)
		if st.fail.Load() {
			return jsonResp(`{"code":230001,"msg":"p21 refused"}`)
		}
		return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_p21","file_key":"file_p21"}}`)
	})
}

// p21Uploader is one App's HTML uploader. Only Apps whose configuration carries
// both upload_url and upload_token get one (requirement 11.3), so the nil case is
// covered as well.
type p21Uploader struct {
	fail  atomic.Bool
	calls atomic.Int64
}

// p21ErrUpload is the upload refusal. Its text carries no '=' so it cannot
// contribute a log field.
var p21ErrUpload = errors.New("p21 upload endpoint refused the document")

func (u *p21Uploader) UploadHTML(context.Context, string) (string, error) {
	u.calls.Add(1)
	if u.fail.Load() {
		return "", p21ErrUpload
	}
	return "p21-uuid", nil
}

// ---------------------------------------------------------------------------
// Broadcast completion signal
// ---------------------------------------------------------------------------

// p21Finalizer is the BroadcastFinalizer the Bot_Manager supplies in production
// (drop the staging entry unconditionally), plus a completion signal.
//
// The signal is what makes the broadcast assertion deterministic: the worker's
// single terminal exit emits the terminal log, then the administrator
// notification, and only THEN calls the finalizer (io/broadcast.go
// emitBroadcastTerminal ① ② ③). So a sample that waits for this callback knows
// every line that broadcast will ever produce is already in the buffer.
type p21Finalizer struct {
	store *pendingBroadcastStore

	mu      sync.Mutex
	pending map[string]chan struct{}
}

func newP21Finalizer(store *pendingBroadcastStore) *p21Finalizer {
	return &p21Finalizer{store: store, pending: make(map[string]chan struct{})}
}

// expect registers the completion channel BEFORE the broadcast is started, so the
// signal cannot be missed by a worker that finishes immediately.
func (f *p21Finalizer) expect(appID, requestID string) chan struct{} {
	ch := make(chan struct{})
	f.mu.Lock()
	f.pending[p21BroadcastKey(appID, requestID)] = ch
	f.mu.Unlock()
	return ch
}

func (f *p21Finalizer) BroadcastFinalized(appID, requestID, _ string) {
	f.store.consume(appID, requestID)

	f.mu.Lock()
	key := p21BroadcastKey(appID, requestID)
	ch, ok := f.pending[key]
	delete(f.pending, key)
	f.mu.Unlock()
	if ok {
		close(ch)
	}
}

// p21BroadcastKey pairs an App_ID with a request_id. NUL separates the parts, so
// no two pairs can collapse onto one key.
func p21BroadcastKey(appID, requestID string) string { return appID + "\x00" + requestID }

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// p21AppFixture is one App's slice of the deployment.
type p21AppFixture struct {
	app      config.App
	sender   *p21Sender
	uploader *p21Uploader // nil when this App configures no upload endpoint
	bot      *Bot

	// seedDomain is the domain bound to (App_ID, p21UserOpenID) before the run;
	// defaultDomain is the quick-start allocation under this App's own
	// default_mail_domain. Both belong to the same User_Key, which is how a
	// delivery can hit two domains of one owner.
	seedDomain    string
	defaultDomain string
}

// p21Fixture is one sample's world, built in the production startup order.
type p21Fixture struct {
	cfg   *config.Config
	d     *db.DB
	io    *appio.IO
	gate  *StartupGate
	cache *dedup.Cache
	fin   *p21Finalizer
	apps  []*p21AppFixture
}

// newP21Fixture builds one sample: config -> DB -> migrate -> seed -> IO ->
// SetContexts -> Init -> one Bot per App -> register every App's runtime. The
// Startup_Gate is already OPEN (the running phase), because a closed gate would
// refuse every event before any operation could log anything.
func newP21Fixture(t *testing.T, s p21Scenario) *p21Fixture {
	t.Helper()
	ctx := context.Background()

	dataDir := filepath.ToSlash(t.TempDir())
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(p21ConfigJSON(dataDir, s)), 0o644); err != nil {
		t.Fatalf("p21: write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("p21: config.Load: %v", err)
	}

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("p21: db.New: %v", err)
	}
	// db.New creates no tables: all DDL belongs to the Migrator.
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("p21: Migrate: %v", err)
	}

	fx := &p21Fixture{cfg: cfg, d: database, gate: openGate()}

	// Seeding goes straight through the db layer — not through the code under
	// test — so the pre-state exists before the routing map is loaded.
	for i, app := range cfg.Apps() {
		af := &p21AppFixture{app: app, sender: &p21Sender{}, seedDomain: p21SeedDomain(i)}
		if err := database.InsertDomain(ctx, af.seedDomain, app.ID, p21UserOpenID); err != nil {
			fx.close()
			t.Fatalf("p21: seed domain %s for %s: %v", af.seedDomain, app.ID, err)
		}
		def, err := database.BindDefaultDomainTx(ctx, app.ID, p21UserOpenID, app.DefaultMailDomain)
		if err != nil {
			fx.close()
			t.Fatalf("p21: seed default domain for %s: %v", app.ID, err)
		}
		af.defaultDomain = def
		fx.apps = append(fx.apps, af)
	}
	// The orphan row: a binding owned by an App_ID that is not configured
	// (requirement 8.5). It is written last so it cannot collide with an App's
	// allocation.
	if err := database.InsertDomain(ctx, p21OrphanDomain, p21OrphanAppID, p21OrphanOpenID); err != nil {
		fx.close()
		t.Fatalf("p21: seed orphan domain: %v", err)
	}

	fx.io = appio.NewWithRegistry(cfg, database, appio.NewAppRegistry())
	fx.io.SetContexts(ctx)
	if err := fx.io.Init(ctx); err != nil {
		fx.close()
		t.Fatalf("p21: io.Init: %v", err)
	}

	// The shared collaborators are built per sample (not through
	// newSharedDeps(t)) so the dedup janitor stops with the sample rather than
	// with the whole test.
	fx.cache = dedup.New(dedupMaxEntries, dedupTTL)
	shared := sharedDeps{
		Dedup:     fx.cache,
		PendingBc: newPendingBroadcastStore(maxPendingPerApp, pendingBroadcastTTL),
	}
	fx.fin = newP21Finalizer(shared.PendingBc)
	fx.io.SetBroadcastFinalizer(fx.fin)

	for _, af := range fx.apps {
		b, err := newBot(ctx, cfg, af.app, fx.io, fx.gate, shared)
		if err != nil {
			fx.close()
			t.Fatalf("p21: newBot(%s): %v", af.app.ID, err)
		}
		// One Sender instance per App, used by its replies AND by its deliveries
		// and broadcasts, exactly as the Bot_Manager registers it.
		sender := p21NewSender(af.sender)
		b.sender = sender
		af.bot = b

		rt := &appio.AppRuntime{App: af.app, Sender: sender}
		if af.app.HasUpload() {
			af.uploader = &p21Uploader{}
			// Assigned inside the branch: a typed nil in the interface field would
			// read as "an uploader is configured" and change the delivery path.
			rt.Uploader = af.uploader
		}
		if err := fx.io.Registry().Register(rt); err != nil {
			fx.close()
			t.Fatalf("p21: register app %s: %v", af.app.ID, err)
		}
	}
	return fx
}

// close releases the sample's world. Each sample closes its own rather than
// deferring to the end of the test, so a 100-sample run does not accumulate a
// hundred SQLite pools, checkpoint tickers and dedup janitors.
func (fx *p21Fixture) close() {
	if fx.io != nil {
		_ = fx.io.StopBroadcasts()
	}
	if fx.cache != nil {
		fx.cache.Close()
	}
	if fx.d != nil {
		_ = fx.d.Close()
	}
}

// p21SeedDomain is the domain pre-bound to App index i's user.
func p21SeedDomain(i int) string { return fmt.Sprintf("p21-%d.seed.test", i) }

// p21ConfigJSON renders the sample's configuration. Every value is written with
// %q, so no draw can produce malformed JSON, and every App gets its own
// credentials, platform, domains and (optionally) upload endpoint.
func p21ConfigJSON(dataDir string, s p21Scenario) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"default_lang":%q,"data_dir":%q,"mail_domain":%q,"apps":[`,
		config.LangEN, dataDir, "mx.p21.test")
	for i, id := range s.AppIDs {
		if i > 0 {
			b.WriteString(",")
		}
		admin := ""
		if s.HasAdmin[i] {
			admin = p21AdminOpenID
		}
		uploadURL, uploadToken := "", ""
		if s.HasUpload[i] {
			uploadURL = fmt.Sprintf("https://upload-%d.p21.test", i)
			uploadToken = fmt.Sprintf("p21-upload-token-%d", i)
		}
		fmt.Fprintf(&b, `{"id":%q,"name":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,`+
			`"app_id":%q,"app_secret":%q,"verification_token":%q,"admin_open_id":%q,`+
			`"upload_url":%q,"upload_token":%q}`,
			id, s.Names[i], s.Platforms[i],
			fmt.Sprintf("p21-%d.mx.test", i), fmt.Sprintf("p21-%d.alloc.test", i),
			fmt.Sprintf("cli_p21_%d", i), fmt.Sprintf("p21-secret-%d", i),
			fmt.Sprintf("p21-token-%d", i), admin, uploadURL, uploadToken)
	}
	b.WriteString(`]}`)
	return b.String()
}

// ---------------------------------------------------------------------------
// Expectation
// ---------------------------------------------------------------------------

// p21Want is what every log line of ONE operation must parse out. Empty fields
// are not asserted: openID / domains apply to delivery only, requestID to the
// broadcast worker only.
type p21Want struct {
	appID     string
	name      string
	openID    string
	domains   map[string]bool
	requestID string
}

// p21Rule names the claim of p21CheckLines that rejected a line. The judgement
// stops at the first failing claim, so without this a counterexample could be
// "caught" by whichever claim happens to run first; TestP21LineRuleSelfCheck
// uses it to prove each counterexample is caught by the claim written for it.
type p21Rule string

const (
	p21RuleGluedValue   p21Rule = "(e) no glued punctuation after a bare value"
	p21RuleInvalidKey   p21Rule = "(f) every key is identifier-shaped"
	p21RuleDuplicateKey p21Rule = "(g) no key twice on one line"
	p21RuleAppKey       p21Rule = "(a) exactly one app key equal to the App_ID"
	p21RuleAppSet       p21Rule = "(b) one app value per operation"
	p21RuleAppName      p21Rule = "(c) app_name iff the App has a name"
	p21RuleDelivery     p21Rule = "(d) delivery names open_id and hit domains"
	p21RuleRequestID    p21Rule = "broadcast lines name their request_id"
)

// p21CheckedKeys are the four keys review finding F-036 names as the ones whose
// repetition on a line went unasserted. Claim (g) holds for EVERY key of a line
// — the strict parse reports any repeat — so the four are covered by
// construction; the self-check still proves it key by key, because two of them
// (event_type, reject) are read by no other claim.
var p21CheckedKeys = []string{"app", "app_name", "event_type", "reject"}

// p21AnomalyRule maps a strict-parse anomaly onto the claim it violates. A kind
// the strict parse may learn later still rejects the line: the caller fails on
// ANY anomaly and only uses the rule to name the failure.
func p21AnomalyRule(kind testutil.LogFieldAnomalyKind) p21Rule {
	switch kind {
	case testutil.LogAnomalyGluedValue:
		return p21RuleGluedValue
	case testutil.LogAnomalyInvalidKey:
		return p21RuleInvalidKey
	case testutil.LogAnomalyDuplicateKey:
		return p21RuleDuplicateKey
	default:
		return p21Rule("strict-parse anomaly: " + kind.String())
	}
}

// p21CheckLines is the whole judgement: claims (e) (f) (g), then (a) .. (d), over
// the lines one operation produced. It returns "" when every claim holds, and
// otherwise the failure message together with the claim that failed.
//
// Every comparison is an equality comparison on a PARSED field value — never
// strings.Contains (requirement 15.26). The shape claims (e) (f) (g) are the
// anomalies testutil.ParseLogFieldsStrict reports, deliberately not a second copy
// of its rules here: the strict parse is the one definition of "a field the
// parser cannot read back faithfully" (identifier-shaped key =
// [A-Za-z_][A-Za-z0-9_]*, glued terminator or unpaired closer, repeated key),
// so this judgement and every other strict-parse caller cannot drift apart.
func p21CheckLines(lines []string, want p21Want, cov *p21Coverage) (p21Rule, string) {
	appValues := make(map[string]bool, 1)

	for _, line := range lines {
		// (e) (f) (g): the line's shape, judged before any of its values. A field
		// with a glued byte parses one byte wide, a non-identifier key drops the
		// field entirely, and a repeated key hides every occurrence after the
		// first — each of which would make a value claim below read the wrong
		// thing (requirement 2.13, invariant RI2; a repeated `app` is RI1).
		if _, anomalies := testutil.ParseLogFieldsStrict(line); len(anomalies) > 0 {
			reported := make([]string, 0, len(anomalies))
			for _, a := range anomalies {
				reported = append(reported, a.String())
			}
			return p21AnomalyRule(anomalies[0].Kind), sgFailf("line %q is not a sequence of fields the "+
				"parse reads back faithfully (requirement 2.13): %s", line, strings.Join(reported, "; "))
		}

		multi := testutil.ParseLogFieldsMulti(line)

		// (a) exactly one `app` field, equal to the context App_ID.
		got := multi["app"]
		if len(got) != 1 {
			return p21RuleAppKey, sgFailf("line %q parses out %d `app` field(s), want exactly 1 equal to %q "+
				"(requirement 14.1)", line, len(got), want.appID)
		}
		if got[0] != want.appID {
			return p21RuleAppKey, sgFailf("line %q has app=%q, want %q (requirement 14.7: filtering on "+
				"app=<App_ID> must select exactly this App's lines)", line, got[0], want.appID)
		}
		appValues[got[0]] = true

		// (c) `app_name` iff the App configures a name.
		names := multi["app_name"]
		if want.name == "" {
			if len(names) != 0 {
				return p21RuleAppName, sgFailf("line %q carries app_name=%q although this App configures "+
					"no name: the key must be omitted entirely, not emitted as a placeholder "+
					"(requirement 14.9)", line, names[0])
			}
			cov.unnamedLines++
		} else {
			if len(names) != 1 {
				return p21RuleAppName, sgFailf("line %q parses out %d `app_name` field(s), want exactly 1 "+
					"equal to %q (requirement 14.8)", line, len(names), want.name)
			}
			if names[0] != want.name {
				return p21RuleAppName, sgFailf("line %q has app_name=%q, want %q (requirement 14.8)",
					line, names[0], want.name)
			}
			cov.namedLines++
			if strings.IndexFunc(want.name, unicode.IsSpace) >= 0 {
				cov.spacedNameLines++
			}
			if strings.Contains(want.name, "=") {
				cov.equalsNameLines++
			}
		}

		fields := testutil.ParseLogFields(line)

		// (d) a delivery line also identifies the target user and the hit domains.
		if want.openID != "" {
			if got := fields["open_id"]; got != want.openID {
				return p21RuleDelivery, sgFailf("delivery line %q has open_id=%q, want %q (requirement 8.9)",
					line, got, want.openID)
			}
			domains, ok := p21HitDomains(fields)
			if !ok {
				return p21RuleDelivery, sgFailf("delivery line %q parses out no hit-domain field (neither "+
					"`domain` nor `domains`), want %v (requirement 8.9)", line, p21SortedSet(want.domains))
			}
			if !p21SameSet(domains, want.domains) {
				return p21RuleDelivery, sgFailf("delivery line %q reports hit domains %v, want %v "+
					"(requirement 8.9)", line, p21SortedSet(domains), p21SortedSet(want.domains))
			}
		}

		// The broadcast worker's lines identify the job they belong to, so a
		// filter on app= plus request_id selects one broadcast (requirement 14.7).
		if want.requestID != "" {
			if got := fields["request_id"]; got != want.requestID {
				return p21RuleRequestID, sgFailf("broadcast line %q has request_id=%q, want %q",
					line, got, want.requestID)
			}
		}
	}

	// (b) the App_ID values of ONE operation form a single-valued set.
	if len(lines) > 0 && (len(appValues) != 1 || !appValues[want.appID]) {
		return p21RuleAppSet, sgFailf("the %d log line(s) of this operation parse out the app value set %v, "+
			"want exactly the single value %q (requirement 14.7)",
			len(lines), p21SortedSet(appValues), want.appID)
	}
	return "", ""
}

// p21AssertLines applies the whole of p21CheckLines to the lines a DIRECTED test
// captured — a production line the sampled operations cannot reach — and fails
// t on any claim. An empty capture fails as well: every claim is quantified over
// lines, so judging none would prove nothing.
func p21AssertLines(t *testing.T, lines []string, want p21Want) {
	t.Helper()
	if len(lines) == 0 {
		t.Errorf("no log line was captured for app %q: Property 21's line judgement would hold vacuously",
			want.appID)
		return
	}
	if rule, msg := p21CheckLines(lines, want, &p21Coverage{}); msg != "" {
		t.Errorf("Property 21's line judgement rejects the captured lines — claim %s: %s", rule, msg)
	}
}

// p21HitDomains returns the hit receiving domains a delivery line reports.
//
// Two field names carry them, both by design: `domain` when the line is about
// ONE address (the Orphan_App_ID warning is emitted per address), and `domains`
// when it is about a User_Key's whole hit set, where io.domainsOf joins the
// distinct domains into ONE comma-separated token precisely so the line stays a
// sequence of whitespace-separated key=value fields (requirement 8.9). Either
// way the value is split and compared as a SET — never searched for.
func p21HitDomains(fields map[string]string) (map[string]bool, bool) {
	raw, ok := fields["domain"]
	if !ok {
		raw, ok = fields["domains"]
	}
	if !ok {
		return nil, false
	}
	out := make(map[string]bool)
	for _, d := range strings.Split(raw, ",") {
		if d != "" {
			out[d] = true
		}
	}
	return out, true
}

// p21SameSet reports whether two string sets are equal.
func p21SameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// p21SortedSet renders a set for a failure message in a stable order.
func p21SortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Operations
// ---------------------------------------------------------------------------

// p21RunOp performs one operation and judges the lines it produced.
func p21RunOp(ctx context.Context, t *testing.T, logs *testutil.LogBuffer,
	fx *p21Fixture, idx int, op p21Op, cov *p21Coverage) string {
	t.Helper()

	af := fx.apps[op.App]
	af.sender.fail.Store(op.SendFail)
	if af.uploader != nil {
		af.uploader.fail.Store(op.UploadFail)
	}
	defer func() {
		af.sender.fail.Store(false)
		if af.uploader != nil {
			af.uploader.fail.Store(false)
		}
	}()

	want := p21Want{appID: af.app.ID, name: af.app.Name}
	var setupErr, attachment string

	switch op.Kind {
	case p21OpBind:
		logs.Reset()
		_ = fx.dispatchMessage(ctx, op.App, p21UserOpenID, "/bind "+op.Domain, idx)

	case p21OpUnbind:
		target := op.Domain
		if op.Owned {
			// Pre-bind a throwaway domain through the db layer (not through the
			// code under test), so the unbind really deletes a row and reaches its
			// confirmation log point. The seeded and quick-start domains stay
			// untouched: later delivery operations route on them.
			target = fmt.Sprintf("p21-%d-op%d.tmp.test", op.App, idx)
			if err := fx.d.InsertDomain(ctx, target, af.app.ID, p21UserOpenID); err != nil {
				setupErr = sgFailf("pre-binding the unbind target %q: %v", target, err)
				break
			}
		}
		logs.Reset()
		_ = fx.dispatchMessage(ctx, op.App, p21UserOpenID, "/dismiss "+target, idx)

	case p21OpDeliver:
		var rcpts []string
		if op.Orphan {
			// The Orphan_App_ID case: the owner is the App_ID absent from the
			// configuration, so THAT is the App_ID its warning must name.
			want.appID, want.name, want.openID = p21OrphanAppID, "", p21OrphanOpenID
			rcpts = []string{"alice@" + p21OrphanDomain}
			if op.TwoAddrs {
				rcpts = append(rcpts, "bob@"+p21OrphanDomain)
			}
			want.domains = map[string]bool{p21OrphanDomain: true}
		} else {
			want.openID = p21UserOpenID
			rcpts = []string{"alice@" + af.seedDomain}
			want.domains = map[string]bool{af.seedDomain: true}
			if op.TwoAddrs {
				rcpts = append(rcpts, "bob@"+af.defaultDomain)
				want.domains[af.defaultDomain] = true
			}
		}
		attachment = fx.attachmentName(op)
		logs.Reset()
		fx.io.HandleMail(p21Mail(rcpts, attachment))

	case p21OpBroadcast:
		if op.Direct {
			want.requestID = fmt.Sprintf("p21-req-%d", idx)
			done := fx.fin.expect(af.app.ID, want.requestID)
			logs.Reset()
			res, err := fx.io.StartBroadcast(af.app.ID, want.requestID, "p21 broadcast")
			if err != nil {
				setupErr = sgFailf("StartBroadcast = %v, want nil", err)
				break
			}
			if res.Status != appio.BroadcastStatusAccepted {
				setupErr = sgFailf("StartBroadcast status = %q, want %q", res.Status, appio.BroadcastStatusAccepted)
				break
			}
			// The worker emits its terminal log and its administrator
			// notification BEFORE calling the finalizer, so this wait makes the
			// captured set complete.
			select {
			case <-done:
				cov.terminals++
			case <-time.After(p21BroadcastWait):
				setupErr = sgFailf("broadcast %q did not reach its terminal exit within %s",
					want.requestID, p21BroadcastWait)
			}
		} else {
			operator := p21StrangerOpenID
			if op.Admin {
				operator = p21AdminOpenID
			}
			logs.Reset()
			_ = fx.dispatchMessage(ctx, op.App, operator, "/send_all p21 broadcast", idx)
		}
	}

	lines := logs.Lines()
	if setupErr != "" {
		return setupErr
	}

	cov.ops++
	cov.opsBy[op.Kind]++
	cov.linesBy[op.Kind] += len(lines)
	if len(lines) > 0 {
		cov.opsWithLines[op.Kind]++
	} else {
		cov.silentOps++
	}
	if op.Kind == p21OpDeliver && op.Orphan {
		cov.orphanDeliveries++
	}
	for _, line := range lines {
		if testutil.ParseLogFields(line)["reject"] != "" {
			cov.rejects++
		}
	}
	_, msg := p21CheckLines(lines, want, cov)
	if msg == "" && op.Kind == p21OpDeliver {
		msg = p21CheckAttachmentLines(lines, op, attachment, cov)
	}
	return msg
}

// attachmentName renders the name of a delivery operation's one attachment:
// p21AttachmentNames[op.Attachment] with p21OtherApp replaced by the App_ID of
// another App of the sample — the next one in the sample's order, or the
// Orphan_App_ID (which owns a real binding) when the sample has a single App.
func (fx *p21Fixture) attachmentName(op p21Op) string {
	other := p21OrphanAppID
	if len(fx.apps) > 1 {
		other = fx.apps[(op.App+1)%len(fx.apps)].app.ID
	}
	return strings.ReplaceAll(p21AttachmentNames[op.Attachment], p21OtherApp, other)
}

// p21CheckAttachmentLines judges the attachment-send failure line of ONE
// delivery operation (Finding F-151). The mail carries one attachment, so a
// delivery that reaches its App's Sender while that Sender refuses logs exactly
// one line naming the file (requirement 5.6), and any other delivery — Sender
// accepting, or an orphan binding that never reaches a Sender — logs none.
//
// The line has already passed p21CheckLines: zero strict-parse anomalies and
// exactly one `app` field equal to the App_ID, so no part of a hostile name
// leaked out of its field. What remains is that the name and the Sender's error
// each sit in a field of their own: `filename` reads back exactly the name the
// external sender gave the attachment, and `err` exactly once and non-empty.
func p21CheckAttachmentLines(lines []string, op p21Op, attachment string, cov *p21Coverage) string {
	want := 0
	if !op.Orphan && op.SendFail {
		want = 1
	}
	got := 0
	for _, line := range lines {
		multi := testutil.ParseLogFieldsMulti(line)
		names, ok := multi["filename"]
		if !ok {
			continue
		}
		got++
		if len(names) != 1 || names[0] != attachment {
			return sgFailf("attachment-failure line %q parses out filename=%q, want exactly %q: the "+
				"external sender's file name must read back whole from its own field (Finding F-151)",
				line, names, attachment)
		}
		if errs := multi["err"]; len(errs) != 1 || errs[0] == "" {
			return sgFailf("attachment-failure line %q parses out err=%q, want exactly one non-empty value "+
				"carrying the Sender's error (Finding F-151)", line, errs)
		}
		cov.attachmentLines++
		if strings.Contains(attachment, "app=") {
			cov.forgedAttachmentLines++
		}
	}
	if got != want {
		return sgFailf("delivery (orphan=%t, send_fail=%t) produced %d line(s) carrying a filename field "+
			"for its attachment %q, want %d: a refused file send is logged exactly once, the name in its "+
			"own filename field (requirement 5.6, Finding F-151)", op.Orphan, op.SendFail, got, attachment, want)
	}
	return ""
}

// dispatchMessage sends one private-chat message through the PRODUCTION wrapper
// chain (both gates, the App_ID context annotation and the dedup guard) into
// onMessage, which is how a /bind, /dismiss or /send_all really arrives. The
// event_id is unique per operation, so no operation is answered from the dedup
// cache instead of being executed.
func (fx *p21Fixture) dispatchMessage(ctx context.Context, appIdx int, operator, text string, idx int) error {
	b := fx.apps[appIdx].bot
	handler := wrapEvent(b, b.onMessage)
	return handler(ctx, sgMessageEvent(operator, text, fmt.Sprintf("p21-ev-%d", idx)))
}

// p21Mail builds the inbound mail one delivery operation routes. It carries an
// HTML part so an App with an upload endpoint really reaches the upload step,
// and one attachment named attachment, so a refused delivery also reaches the
// attachment-send failure line — the line that writes the external sender's
// file name (Finding F-151).
func p21Mail(rcpts []string, attachment string) *smtp.ParsedMail {
	return &smtp.ParsedMail{
		From:        p21MailFrom,
		Subject:     "p21 subject",
		Text:        "p21 body",
		HTML:        "<p>p21 body</p>",
		Attachments: []smtp.Attachment{{Filename: attachment, Content: []byte("p21 attachment")}},
		Envelope:    smtp.Envelope{MailFrom: p21MailFrom, Rcpts: rcpts},
	}
}

// ---------------------------------------------------------------------------
// Generator
// ---------------------------------------------------------------------------

// p21GenScenario draws one sample from the gopter RNG, so it is reproducible from
// its seed. No shrinker is attached: a shrunk App list would no longer cover the
// App indices the operations refer to, and the sample could not express the
// property at all.
func p21GenScenario() gopter.Gen {
	appIDGen, pairGen, domainGen := testutil.GenAppID(), testutil.GenAppIDPair(), testutil.GenDomain()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(p21Draw(params, appIDGen, pairGen, domainGen), gopter.NoShrinker)
	}
}

// p21Draw draws the App shapes and the operation sequence.
func p21Draw(params *gopter.GenParameters, appIDGen, pairGen, domainGen gopter.Gen) p21Scenario {
	rng := params.Rng
	n := p21MinApps + rng.Intn(p21MaxApps-p21MinApps+1)

	s := p21Scenario{AppIDs: p21DrawAppIDs(params, appIDGen, pairGen, n)}
	for i := 0; i < n; i++ {
		name := ""
		if rng.Intn(100) >= p21EmptyNamePct {
			name = p21Names[rng.Intn(len(p21Names))]
		}
		s.Names = append(s.Names, name)
		s.Platforms = append(s.Platforms, p21Platforms[rng.Intn(len(p21Platforms))])
		s.HasAdmin = append(s.HasAdmin, rng.Intn(100) < p21AdminPct)
		s.HasUpload = append(s.HasUpload, rng.Intn(100) < p21UploadPct)
	}

	count := p21MinOps + rng.Intn(p21MaxOps-p21MinOps+1)
	s.Ops = make([]p21Op, 0, count)
	for i := 0; i < count; i++ {
		s.Ops = append(s.Ops, p21Op{
			Kind:       p21DrawKind(rng.Intn(12)),
			App:        rng.Intn(n),
			SendFail:   rng.Intn(100) < p21SendFailPct,
			UploadFail: rng.Intn(100) < p21UploadFailPct,
			Domain:     sgDrawString(params, domainGen),
			Owned:      rng.Intn(2) == 0,
			Orphan:     rng.Intn(4) == 0,
			TwoAddrs:   rng.Intn(2) == 0,
			Direct:     rng.Intn(2) == 0,
			Admin:      rng.Intn(2) == 0,
			Attachment: rng.Intn(len(p21AttachmentNames)),
		})
	}
	return s
}

// p21DrawKind maps a 0..11 bucket onto the four operation classes by weight:
// delivery is the richest log source, the broadcast worker the most expensive to
// run, and the two domain commands sit in between.
func p21DrawKind(bucket int) p21OpKind {
	switch {
	case bucket < 3:
		return p21OpBind
	case bucket < 6:
		return p21OpUnbind
	case bucket < 10:
		return p21OpDeliver
	default:
		return p21OpBroadcast
	}
}

// p21DrawAppIDs draws n DISTINCT App_IDs and guarantees the sample space really
// contains the two shapes requirement 15.26 names as the robustness premise of a
// parsed log judgement:
//
//   - a SINGLE-BYTE App_ID (requirement 2.1's length floor), which necessarily
//     occurs as a substring of domains, prose and other App_IDs;
//   - a MUTUALLY PREFIXING PAIR (testutil.GenAppIDPair's landmarks include
//     ("a","ab") and ("team","team-a") in both orders), so each App_ID occurs
//     inside the other's `app=` value.
//
// Both are injected with a probability rather than always, so the uniform draw
// over the whole alphabet and length range keeps its share of the samples.
// Distinctness matters twice: the configuration rejects a duplicate id
// (requirement 2.2), and a parsed `app=` value can only attribute a line to one
// App when the App_IDs differ. p21OrphanAppID is reserved, so the unconfigured
// owner of the orphan binding can never coincide with a configured App.
func p21DrawAppIDs(params *gopter.GenParameters, appIDGen, pairGen gopter.Gen, n int) []string {
	rng := params.Rng
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, sgDrawString(params, appIDGen))
	}
	if n >= 2 && rng.Intn(100) < p21PairPct {
		if value, ok := pairGen(params).Retrieve(); ok {
			if pair, ok := value.(testutil.AppIDPair); ok && pair.A != pair.B {
				out[0], out[1] = pair.A, pair.B
			}
		}
	}
	if rng.Intn(100) < p21ShortIDPct {
		out[rng.Intn(n)] = string(rune('a' + rng.Intn(26)))
	}

	// Repair pass: replace an empty, reserved or repeated id with an indexed
	// fallback that is valid per requirement 2.1 and cannot collide.
	seen := map[string]bool{p21OrphanAppID: true}
	for i, id := range out {
		if id == "" || seen[id] {
			id = fmt.Sprintf("p21-app-%d", i)
		}
		seen[id] = true
		out[i] = id
	}
	return out
}

// ---------------------------------------------------------------------------
// Coverage
// ---------------------------------------------------------------------------

// p21Coverage counts the shapes a run actually reached, so the run can report —
// and assert — that it was not vacuous. gopter runs a property's samples
// sequentially in the calling goroutine, so plain counters are safe.
type p21Coverage struct {
	samples           int
	apps              int
	ops               int
	opsBy             [p21OpKindCount]int
	opsWithLines      [p21OpKindCount]int
	linesBy           [p21OpKindCount]int
	silentOps         int
	namedLines        int
	unnamedLines      int
	spacedNameLines   int // named lines whose App name contains whitespace (requirement 2.8)
	equalsNameLines   int // named lines whose App name contains '=' (requirement 2.8)
	orphanDeliveries  int
	rejects           int
	terminals         int
	shortIDSamples    int
	prefixPairSamples int
	emptyNameApps     int
	// attachmentLines / forgedAttachmentLines count the attachment-send failure
	// lines judged by p21CheckAttachmentLines, and those among them whose file
	// name forges another App's `app=` key (Finding F-151).
	attachmentLines       int
	forgedAttachmentLines int
}

func (c *p21Coverage) log(t *testing.T) {
	t.Helper()
	t.Logf("COVERAGE samples=%d apps=%d (unnamed=%d) ops=%d silent=%d "+
		"bind(ops=%d with-lines=%d lines=%d) unbind(ops=%d with-lines=%d lines=%d) "+
		"deliver(ops=%d with-lines=%d lines=%d orphan=%d) broadcast(ops=%d with-lines=%d lines=%d terminal=%d) "+
		"lines(app_name=%d spaced-name=%d equals-name=%d no-app_name=%d reject=%d) "+
		"app_ids(single-byte-samples=%d prefix-pair-samples=%d) "+
		"attachments(failure-lines=%d forged-app-lines=%d)",
		c.samples, c.apps, c.emptyNameApps, c.ops, c.silentOps,
		c.opsBy[p21OpBind], c.opsWithLines[p21OpBind], c.linesBy[p21OpBind],
		c.opsBy[p21OpUnbind], c.opsWithLines[p21OpUnbind], c.linesBy[p21OpUnbind],
		c.opsBy[p21OpDeliver], c.opsWithLines[p21OpDeliver], c.linesBy[p21OpDeliver], c.orphanDeliveries,
		c.opsBy[p21OpBroadcast], c.opsWithLines[p21OpBroadcast], c.linesBy[p21OpBroadcast], c.terminals,
		c.namedLines, c.spacedNameLines, c.equalsNameLines, c.unnamedLines, c.rejects,
		c.shortIDSamples, c.prefixPairSamples,
		c.attachmentLines, c.forgedAttachmentLines)
}

// assertNonVacuous fails the test when a claim was never exercised. Claims (a)
// .. (c) are universally quantified over log lines, so a class that produced no
// line at all would let the property pass while proving nothing about it.
func (c *p21Coverage) assertNonVacuous(t *testing.T) {
	t.Helper()
	for kind := p21OpKind(0); kind < p21OpKindCount; kind++ {
		if c.linesBy[kind] == 0 {
			t.Errorf("no log line was observed for the %s operation class: claims (a)-(c) are "+
				"quantified over log lines, so the property would hold vacuously for it "+
				"(requirement 14.7 names all four classes)", kind)
		}
	}
	if c.namedLines == 0 {
		t.Error("no line carried app_name: requirement 14.8's half of claim (c) was never exercised")
	}
	if c.spacedNameLines == 0 {
		t.Error("no line came from an App whose name contains whitespace: requirement 2.8's first " +
			"name shape was never judged by claims (a) and (c)")
	}
	if c.equalsNameLines == 0 {
		t.Error("no line came from an App whose name contains '=': requirement 2.8's second " +
			"name shape was never judged by claims (a) and (c)")
	}
	if c.unnamedLines == 0 {
		t.Error("no line came from an App without a name: requirement 14.9's half of claim (c) " +
			"(the key must be ABSENT) was never exercised")
	}
	if c.orphanDeliveries == 0 {
		t.Error("no delivery hit an Orphan_App_ID binding: requirement 8.5's warning line was never judged")
	}
	if c.terminals == 0 {
		t.Error("no broadcast reached its terminal exit: the broadcast worker's log line was never judged")
	}
	if c.shortIDSamples == 0 {
		t.Error("no sample contained a single-byte App_ID: requirement 15.26 requires that shape " +
			"in the sample space, because it is what makes a substring judgement impossible")
	}
	if c.prefixPairSamples == 0 {
		t.Error("no sample contained a mutually prefixing App_ID pair: requirement 15.26 requires " +
			"that shape in the sample space")
	}
	if c.attachmentLines == 0 {
		t.Error("no refused delivery logged its attachment send: the attachment-failure line, which " +
			"carries the external sender's file name, was never judged (Finding F-151)")
	}
	if c.forgedAttachmentLines == 0 {
		t.Error("no attachment-failure line named a file forging another App's app= key: Finding " +
			"F-151's hostile sample was never judged")
	}
}

// recordShapes counts the App_ID shapes of one sample.
func (c *p21Coverage) recordShapes(s p21Scenario) {
	c.samples++
	c.apps += len(s.AppIDs)
	for _, name := range s.Names {
		if name == "" {
			c.emptyNameApps++
		}
	}
	for _, id := range s.AppIDs {
		if len(id) == 1 {
			c.shortIDSamples++
			break
		}
	}
	for i, a := range s.AppIDs {
		for j, b := range s.AppIDs {
			if i != j && strings.HasPrefix(a, b) {
				c.prefixPairSamples++
				return
			}
		}
	}
}

// p21Params returns the gopter parameters for this file.
func p21Params() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p21MinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestLogAppAttributionProperty is Property 21.
//
// Validates: Requirements 8.9, 14.1, 14.2, 14.3, 14.7, 14.8, 14.9
//
// Feature: multi-app-support, Property 21: 对于任意 App 集合（name 可空、platform 可混部）与任意操作序列（域名绑定、域名解绑、邮件投递、广播）：把捕获的每一条由 Bot_Manager、Router、Mail_Deliverer、Domain_Service、Block_Service、Broadcast_Manager 或 App_Registry 产生的日志行按结构化键值解析——逐行取出 app=<App_ID> 与 app_name=<name> 两个键的值——则（a）每一行都解析出恰好一个 app 键，其值等于该上下文 App_ID 的字符串原值；（b）某一次操作产生的全部日志行解析出的 App_ID 取值集合恰为期望的那个单值（集合基数为 1）。
func TestLogAppAttributionProperty(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	cov := &p21Coverage{}

	properties := gopter.NewProperties(p21Params())
	properties.Property("every log line of a bind / unbind / delivery / broadcast operation parses out "+
		"exactly one app field equal to that operation's App_ID, carries app_name iff the App "+
		"configures a name, and — for delivery — also names the target open_id and the hit domains",
		prop.ForAll(
			func(s p21Scenario) string { return p21RunScenario(t, logs, s, cov) },
			p21GenScenario(),
		))
	properties.TestingRun(t)

	cov.log(t)
	cov.assertNonVacuous(t)

	t.Run("directed lines", func(t *testing.T) { p21JudgeDirectedLines(t, logs) })
}

// p21DirectedAppIDs are the App_IDs the directed lines are produced under: a
// single byte and an id it prefixes, the two shapes that make a substring
// judgement misfire (requirement 15.26).
var p21DirectedAppIDs = []string{"a", "ab"}

// p21DirectedTrigger drives one production log point the sampled operations
// cannot reach, and names a key its line must parse out — the proof that the
// judged capture really holds that line and not merely some other one.
type p21DirectedTrigger struct {
	name string
	key  string
	run  func(b *Bot) p21Want
}

// p21DirectedTriggers are the two line families task 5.5 brings into the check
// surface:
//
//   - the count-anomaly warning of an idempotent replay over a corrupt
//     broadcast_job row (task 5.2) — emitting it needs a row with
//     sent+failed>total, which the property's fixture never writes;
//   - the recovered-panic entry of the event guard and of the card guard (task
//     5.3) — no production handler panics on purpose, so the guards are handed
//     one that does, exactly as their own unit tests do.
var p21DirectedTriggers = []p21DirectedTrigger{
	{
		name: "count-anomaly warning (task 5.2)",
		key:  "reported_total",
		run: func(b *Bot) p21Want {
			const reqID = "p21-directed-req"
			b.broadcastReceipt(reqID, db.BroadcastResult{
				RequestID: reqID, Status: db.BroadcastStatusDone, Total: 1, Sent: 3, Failed: 2,
			}, nil, config.LangEN)
			return p21Want{appID: b.AppID(), name: b.app.Name, requestID: reqID}
		},
	},
	{
		name: "event-guard panic recovery (task 5.3)",
		key:  "stack",
		run: func(b *Bot) p21Want {
			_ = b.guardErr(dedupKey(b.AppID(), "p21-directed-ev"), lcMsg("p21-directed-ev"),
				func() (dedup.Outcome, error) { panic(panicRecoveryValue) })
			return p21Want{appID: b.AppID(), name: b.app.Name}
		},
	},
	{
		name: "card-guard panic recovery (task 5.3)",
		key:  "stack",
		run: func(b *Bot) p21Want {
			_, _ = b.guardCard(dedupKey(b.AppID(), "p21-directed-card"), lcCard("p21-directed-card"),
				func() (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
					panic(panicRecoveryValue)
				})
			return p21Want{appID: b.AppID(), name: b.app.Name}
		},
	},
}

// p21JudgeDirectedLines runs every directed trigger for every App shape — each
// directed App_ID, unnamed and under every name of p21Names (so the two
// requirement 2.8 name shapes reach these lines too) — and judges each capture
// with the same p21CheckLines the property uses.
func p21JudgeDirectedLines(t *testing.T, logs *testutil.LogBuffer) {
	t.Helper()
	names := append([]string{""}, p21Names...)
	for _, id := range p21DirectedAppIDs {
		for _, name := range names {
			app := testApp(id, "cli_p21_directed_"+id, config.PlatformFeishu)
			app.Name = name
			b := newBotWith(t, app, openGate(), newSharedDeps(t))

			for _, trig := range p21DirectedTriggers {
				logs.Reset()
				want := trig.run(b)
				lines := logs.Lines()

				produced := false
				for _, line := range lines {
					if _, ok := testutil.ParseLogFields(line)[trig.key]; ok {
						produced = true
						break
					}
				}
				if !produced {
					t.Errorf("%s for app %q name %q: no captured line parses out %q, so the line under "+
						"judgement was never produced; captured: %q", trig.name, id, name, trig.key, lines)
					continue
				}
				if rule, msg := p21CheckLines(lines, want, &p21Coverage{}); msg != "" {
					t.Errorf("%s for app %q name %q — claim %s: %s", trig.name, id, name, rule, msg)
				}
			}
		}
	}
}

// TestP21LineRuleSelfCheck is invariant RI7's self-check for the three claims
// task 5.5 adds to p21CheckLines: a constructed violation is fed to
// p21CheckLines ITSELF — never to a copy of its rules, which would drift from
// the real one — and must be rejected by the claim written for it. Each
// counterexample is paired with its defect-free twin, which must be accepted,
// so the rejection is provably caused by that one defect.
//
//   - `app=a request_id=x:` — a colon glued to a bare value (the shape of F-076's
//     `request_id=%s:`) → claim (e);
//   - `app=a (dedup_key="k")` — a key that is not identifier-shaped (the shape
//     of F-075's `(dedup_key=%q)`) → claim (f);
//   - `app=a app=b` — a second `app` key, i.e. one line attributed to two Apps
//     (invariant RI1) → claim (g), not claim (a): the shape claims run first.
//
// A last subtest repeats each of the four checked keys in turn, with the SAME
// value, so "at most once" is judged apart from "equal to the expected value".
//
// Validates: Requirements 2.13, 3.15
func TestP21LineRuleSelfCheck(t *testing.T) {
	want := p21Want{appID: "a"}
	for _, c := range []struct {
		name  string
		line  string
		twin  string
		wantR p21Rule
	}{
		{"glued punctuation after a value (F-076)", "app=a request_id=x:", "app=a request_id=x", p21RuleGluedValue},
		{"key that is not identifier-shaped (F-075)", `app=a (dedup_key="k")`, `app=a dedup_key="k"`, p21RuleInvalidKey},
		{"app key repeated on one line (RI1)", "app=a app=b", "app=a", p21RuleDuplicateKey},
	} {
		t.Run(c.name, func(t *testing.T) {
			rule, msg := p21CheckLines([]string{c.line}, want, &p21Coverage{})
			if msg == "" {
				t.Fatalf("p21CheckLines accepted the counterexample %q: claim %s is not enforced", c.line, c.wantR)
			}
			if rule != c.wantR {
				t.Errorf("p21CheckLines rejected %q by claim %s, want claim %s\nmessage: %s",
					c.line, rule, c.wantR, msg)
			}
			if rule, msg := p21CheckLines([]string{c.twin}, want, &p21Coverage{}); msg != "" {
				t.Errorf("p21CheckLines rejects the defect-free twin %q (claim %s: %s), so the "+
					"counterexample does not isolate its defect", c.twin, rule, msg)
			}
		})
	}

	t.Run("each of the four checked keys at most once (F-036)", func(t *testing.T) {
		named := p21Want{appID: "a", name: "n"}
		const clean = `app=a app_name="n" event_type=e reject=r`
		if rule, msg := p21CheckLines([]string{clean}, named, &p21Coverage{}); msg != "" {
			t.Fatalf("p21CheckLines rejects the clean line %q (claim %s: %s)", clean, rule, msg)
		}
		repeat := map[string]string{"app": "a", "app_name": `"n"`, "event_type": "e", "reject": "r"}
		for _, key := range p21CheckedKeys {
			value, ok := repeat[key]
			if !ok {
				t.Errorf("no repeat sample for checked key %q: add one so the key is judged", key)
				continue
			}
			line := clean + " " + key + "=" + value
			rule, msg := p21CheckLines([]string{line}, named, &p21Coverage{})
			if msg == "" || rule != p21RuleDuplicateKey {
				t.Errorf("p21CheckLines judged %q as (claim %q, message %q), want a rejection by claim %s",
					line, rule, msg, p21RuleDuplicateKey)
			}
		}
	})
}

// p21RunScenario replays one sample and returns "" when the property held, or the
// failure message gopter should report.
func p21RunScenario(t *testing.T, logs *testutil.LogBuffer, s p21Scenario, cov *p21Coverage) string {
	t.Helper()
	ctx := context.Background()

	cov.recordShapes(s)

	fx := newP21Fixture(t, s)
	defer fx.close()

	for i, op := range s.Ops {
		if msg := p21RunOp(ctx, t, logs, fx, i, op, cov); msg != "" {
			return sgFailf("operation %d/%d (%s on app %q, name %q, send_fail=%t upload_fail=%t): %s",
				i+1, len(s.Ops), op.Kind, fx.apps[op.App].app.ID, fx.apps[op.App].app.Name,
				op.SendFail, op.UploadFail, msg)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// The attachment-send failure line on the production path (Finding F-151)
// ---------------------------------------------------------------------------

const (
	// t151AppID delivers the mail; t151OtherID is another configured App, which
	// t151AppID prefixes. Every hostile file name below forges t151OtherID's
	// `app=` key, the shape that used to re-attribute App "a"'s line to "ab".
	t151AppID   = "a"
	t151OtherID = "ab"
	t151AppName = "Team A"
	t151OpenID  = "ou_t151"
	t151Domain  = "t151.a.test"

	// t151UploadRefused marks the one attachment whose UPLOAD the transport
	// refuses; the other two upload fine and fail at the file-message step.
	t151UploadRefused = "x.pdf"
)

// t151Attachments are the file names smtp.ParseMail must decode out of
// t151RawMail, in order: a quoted string with whitespace and a forged `app=`
// key, an RFC 2231 extended value carrying a newline, and a quoted string with
// escaped quotes and '='.
var t151Attachments = []string{
	"q app=" + t151OtherID + " " + t151UploadRefused,
	"line1\napp=" + t151OtherID + ".txt",
	`say "hi" k=v.txt`,
}

// t151RawMail is the inbound message as an external sender writes it. The
// three attachment names reach the parser in the three encodings listed above.
const t151RawMail = "From: Ext Sender <sender@ext.t151.test>\r\n" +
	"To: rcpt@" + t151Domain + "\r\n" +
	"Subject: t151 attachments\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=\"t151-boundary\"\r\n" +
	"\r\n" +
	"--t151-boundary\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"t151 body\r\n" +
	"--t151-boundary\r\n" +
	"Content-Type: application/pdf\r\n" +
	"Content-Disposition: attachment; filename=\"q app=" + t151OtherID + " " + t151UploadRefused + "\"\r\n" +
	"\r\n" +
	"t151 pdf bytes\r\n" +
	"--t151-boundary\r\n" +
	"Content-Type: text/plain\r\n" +
	"Content-Disposition: attachment; filename*=UTF-8''line1%0Aapp%3D" + t151OtherID + ".txt\r\n" +
	"\r\n" +
	"t151 text bytes\r\n" +
	"--t151-boundary\r\n" +
	"Content-Type: text/plain\r\n" +
	"Content-Disposition: attachment; filename=\"say \\\"hi\\\" k=v.txt\"\r\n" +
	"\r\n" +
	"t151 quoted bytes\r\n" +
	"--t151-boundary--\r\n"

// errT151Transport is what the transport answers a refused request with. The
// HTTP client wraps it into a *url.Error, so the Sender's error text embeds the
// request URL — for a message create, `?receive_id_type=open_id` included.
var errT151Transport = errors.New("t151 transport refused")

// t151Transport is App "a"'s HTTP transport: it answers the token fetch and the
// card send, and fails every attachment at the TRANSPORT level — the upload of
// the attachment named with t151UploadRefused, and the file-message create of
// the others — the way an unreachable Lark API does.
type t151Transport struct{}

func (t151Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		body = b
	}
	switch {
	case strings.HasSuffix(req.URL.Path, "/tenant_access_token/internal"):
		return jsonResp(`{"code":0,"msg":"ok","tenant_access_token":"t-test-token","expire":7200}`), nil
	case strings.HasSuffix(req.URL.Path, "/im/v1/files"):
		if bytes.Contains(body, []byte(t151UploadRefused)) {
			return nil, errT151Transport
		}
		return jsonResp(`{"code":0,"msg":"ok","data":{"file_key":"file_t151"}}`), nil
	case strings.HasSuffix(req.URL.Path, "/im/v1/messages"):
		var m messageBody
		if err := json.Unmarshal(body, &m); err == nil && m.MsgType == "file" {
			return nil, errT151Transport
		}
		return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_t151"}}`), nil
	default:
		return jsonResp(`{"code":0,"msg":"ok"}`), nil
	}
}

// t151Sender is App "a"'s Sender: the real LarkSender over t151Transport, with
// the error of every SendFile recorded by file name, so a log line's err field
// can be compared with the error the Sender really returned.
type t151Sender struct {
	*LarkSender

	mu   sync.Mutex
	errs map[string]string
}

func (s *t151Sender) SendFile(ctx context.Context, openID, name string, content []byte) error {
	err := s.LarkSender.SendFile(ctx, openID, name, content)
	if err != nil {
		s.mu.Lock()
		s.errs[name] = err.Error()
		s.mu.Unlock()
	}
	return err
}

// newT151Delivery builds the delivery side in the production startup order —
// config -> DB -> migrate -> bind -> IO -> Init -> register — with App "a"'s
// runtime on a t151Sender and t151Domain bound to (a, t151OpenID). App "ab" is
// configured but receives nothing: it exists so the forged `app=ab` names a
// real App.
func newT151Delivery(t *testing.T) (*appio.IO, *t151Sender) {
	t.Helper()
	ctx := context.Background()

	cfgJSON := fmt.Sprintf(`{"default_lang":%q,"data_dir":%q,"mail_domain":"mx.t151.test","apps":[`+
		`{"id":%q,"name":%q,"platform":%q,"mail_domain":"a.mx.t151.test","app_id":"cli_t151_a","app_secret":"t151-secret-a"},`+
		`{"id":%q,"platform":%q,"mail_domain":"ab.mx.t151.test","app_id":"cli_t151_ab","app_secret":"t151-secret-ab"}]}`,
		config.LangEN, filepath.ToSlash(t.TempDir()), t151AppID, t151AppName, config.PlatformFeishu,
		t151OtherID, config.PlatformLark)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(cfgJSON), 0o644); err != nil {
		t.Fatalf("t151: write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("t151: config.Load: %v", err)
	}
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("t151: db.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		t.Fatalf("t151: Migrate: %v", err)
	}
	if err := database.InsertDomain(ctx, t151Domain, t151AppID, t151OpenID); err != nil {
		t.Fatalf("t151: bind %s: %v", t151Domain, err)
	}

	core := appio.NewWithRegistry(cfg, database, appio.NewAppRegistry())
	core.SetContexts(ctx)
	if err := core.Init(ctx); err != nil {
		t.Fatalf("t151: io.Init: %v", err)
	}
	app, ok := cfg.App(t151AppID)
	if !ok {
		t.Fatalf("t151: app %q absent from the loaded configuration", t151AppID)
	}
	client := larksdk.NewClient(app.LarkAppID, app.AppSecret.Reveal(),
		larksdk.WithHttpClient(&http.Client{Transport: t151Transport{}}),
		larksdk.WithOpenBaseUrl(app.APIBaseURL()),
	)
	sender := &t151Sender{LarkSender: NewLarkSender(client), errs: make(map[string]string)}
	if err := core.Registry().Register(&appio.AppRuntime{App: app, Sender: sender}); err != nil {
		t.Fatalf("t151: register app %s: %v", t151AppID, err)
	}
	return core, sender
}

// TestDeliveryAttachmentFailureLineQuotesFilenameAndError pins Finding F-151 on
// the production path end to end: an external sender's mail is parsed by
// smtp.ParseMail, delivered by io.HandleMail through App "a"'s real LarkSender,
// and every attachment send fails at the transport level. The card goes through
// and no uploader is configured, so the only lines are the three
// attachment-send failure lines — every captured line is one this test judges.
//
// Each line must be one physical line of fields the parse reads back
// faithfully: zero ParseLogFieldsStrict anomalies, exactly one `app` field equal
// to "a" (none of the forged `app=ab` keys may become a field), App "a"'s
// app_name / open_id / domains, a `filename` field equal to the decoded name and
// an `err` field equal to the exact error the Sender returned — whose text
// repeats the file name or embeds a URL with a query string. The same lines are
// then handed to Property 21's p21CheckLines.
//
// Validates: Requirements 5.6, 8.9, 14.1, 14.7
func TestDeliveryAttachmentFailureLineQuotesFilenameAndError(t *testing.T) {
	logs := testutil.CaptureLogs(t)

	mail, err := smtp.ParseMail(strings.NewReader(t151RawMail), 1<<20, 20)
	if err != nil {
		t.Fatalf("smtp.ParseMail: %v", err)
	}
	names := make([]string, 0, len(mail.Attachments))
	for _, att := range mail.Attachments {
		names = append(names, att.Filename)
	}
	if strings.Join(names, "\x00") != strings.Join(t151Attachments, "\x00") {
		t.Fatalf("fixture: smtp.ParseMail decoded the attachment names %q, want %q", names, t151Attachments)
	}
	mail.Envelope = smtp.Envelope{MailFrom: "sender@ext.t151.test", Rcpts: []string{"rcpt@" + t151Domain}}

	core, sender := newT151Delivery(t)
	logs.Reset()
	core.HandleMail(mail)

	// The samples are what this test is about: the upload error repeats the
	// hostile name, and the file-message errors embed a URL with a query string.
	sender.mu.Lock()
	errs := make(map[string]string, len(sender.errs))
	for k, v := range sender.errs {
		errs[k] = v
	}
	sender.mu.Unlock()
	for _, name := range t151Attachments {
		if errs[name] == "" {
			t.Fatalf("fixture: the send of attachment %q did not fail; recorded errors: %q", name, errs)
		}
	}
	if e := errs[t151Attachments[0]]; !strings.Contains(e, strconv.Quote(t151Attachments[0])) {
		t.Fatalf("fixture: the refused upload's error %q does not repeat the file name", e)
	}
	for _, name := range t151Attachments[1:] {
		if e := errs[name]; !strings.Contains(e, "?receive_id_type=open_id") {
			t.Fatalf("fixture: the refused file message's error %q embeds no URL query string", e)
		}
	}

	entries := logs.Entries()
	if len(entries) != len(t151Attachments) {
		t.Fatalf("captured %d log entries, want exactly one per attachment (%d): %q",
			len(entries), len(t151Attachments), entries)
	}
	judged := make(map[string]int, len(t151Attachments))
	for _, entry := range entries {
		if strings.Contains(entry, "\n") {
			t.Errorf("attachment-failure entry spans more than one physical line: %q", entry)
			continue
		}
		if lvl := testutil.LogLineLevel(entry); lvl != testutil.LogLevelError {
			t.Errorf("attachment-failure line level = %s, want error: %q", lvl, entry)
		}
		if _, anomalies := testutil.ParseLogFieldsStrict(entry); len(anomalies) != 0 {
			t.Errorf("attachment-failure line has %d field anomalies %v, want 0: %q", len(anomalies), anomalies, entry)
			continue
		}
		multi := testutil.ParseLogFieldsMulti(entry)
		for key, want := range map[string]string{
			"app": t151AppID, "app_name": t151AppName, "open_id": t151OpenID, "domains": t151Domain,
		} {
			if got := multi[key]; len(got) != 1 || got[0] != want {
				t.Errorf("attachment-failure line parses out %s=%q, want exactly %q: %q", key, got, want, entry)
			}
		}
		files := multi["filename"]
		if len(files) != 1 {
			t.Errorf("attachment-failure line parses out filename=%q, want exactly one: %q", files, entry)
			continue
		}
		name := files[0]
		if _, sent := errs[name]; !sent {
			t.Errorf("attachment-failure line names the file %q, which is none of the attachments %q: %q",
				name, t151Attachments, entry)
			continue
		}
		judged[name]++
		if got := multi["err"]; len(got) != 1 || got[0] != errs[name] {
			t.Errorf("attachment-failure line for %q parses out err=%q, want exactly the Sender's error %q: %q",
				name, got, errs[name], entry)
		}
	}
	for _, name := range t151Attachments {
		if judged[name] != 1 {
			t.Errorf("attachment %q is named by %d attachment-failure line(s), want exactly 1", name, judged[name])
		}
	}

	want := p21Want{appID: t151AppID, name: t151AppName, openID: t151OpenID,
		domains: map[string]bool{t151Domain: true}}
	if rule, msg := p21CheckLines(entries, want, &p21Coverage{}); msg != "" {
		t.Errorf("Property 21's line judgement rejects the attachment-failure lines — claim %s: %s", rule, msg)
	}
}
