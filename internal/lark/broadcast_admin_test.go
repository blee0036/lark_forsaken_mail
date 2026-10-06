package lark

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/testutil"
)

// This file owns Property 17 — "broadcast authorization, scope and idempotency".
//
// One property run asserts four groups of claims on every sample:
//
//	(a) AUTHORIZATION IFF BYTE EQUALITY. A broadcast is carried out if and only if
//	    the operator equals the NON-EMPTY admin_open_id of the App that owns the
//	    connection which delivered the event, compared byte for byte
//	    (requirements 10.1, 10.2). Every refusal creates no broadcast job, leaves
//	    the broadcast_job row count unchanged, performs ZERO broadcast sends on
//	    every App's Sender, and leaves the staging store exactly as it was.
//	(b) THE JUDGEMENT ORDER DECIDES THE REFUSAL CLASS. When the receiving App has
//	    no admin_open_id, ALL FOUR entries — command, bot menu, card confirm and
//	    card cancel — answer "this app has no administrator configured"
//	    (`reject=no_admin`), whatever the operator is and even when that operator
//	    administrates another App; only a configured-but-different administrator
//	    yields the permission refusal (`reject=unauthorized`) — requirements 10.6,
//	    10.17.
//	(c) EXECUTION SCOPE. An authorized broadcast fans out to exactly the
//	    deduplicated open_ids that own a domain under THIS App_ID, in strictly
//	    ascending byte order, persists that set's size as the recipient total, and
//	    uses only the Sender registered under this App_ID (requirements 10.3,
//	    10.5, 10.12).
//	(d) IDEMPOTENCY. Any number of replays of one (App_ID, request_id) sends
//	    nothing more and echoes the persisted status; the SAME request_id under two
//	    different App_IDs becomes two independent jobs; and every terminal state
//	    satisfies delivered + failed <= recipient total (requirements 10.4, 10.9).
//
// How the world is built: a sample is a real two-to-four-App deployment — a
// loaded configuration in which each App declares its OWN admin_open_id (empty
// for one App in five), ONE migrated database seeded with a generated
// domain -> owner table (deliberately including the same open_id under several
// Apps), ONE IO whose App_Registry carries a per-App recording Sender, and one Bot
// per App wired exactly as the Bot_Manager wires them (newBot + ONE open
// Startup_Gate + ONE dedup cache + ONE pending-broadcast store). Flows go through
// the PRODUCTION entry points — runCommand("/send_all ..."), menuSendAll,
// onCardAction(broadcast_confirm) and onCardAction(broadcast_cancel) — so all four
// really do funnel through requireBroadcastAdmin rather than through a test-local
// copy of the decision.
//
// Two judgement rules are applied deliberately and must not be swapped:
//
//   - Refusal TEXTS are compared for EXACT EQUALITY with the i18n catalog entry,
//     and the refusal LOG line is judged by parsing `key=value` fields
//     (testutil.ParseLogFields) and comparing values for equality. A substring
//     search over App_IDs is never used: a valid App_ID may be a single byte
//     (requirement 2.1), so "a" inevitably occurs inside prose, domains and other
//     identifiers (requirement 15.26).
//   - Leakage of the LONG per-App secrets (another App's admin_open_id, its
//     configured `name`, its app_secret / verification_token) is judged by
//     testutil.AssertNoSecretSubstring, which searches every 8-byte window — the
//     right judgement for values that are long enough that a window cannot
//     collide by accident (requirement 14.4).
//
// The menu entry is driven through menuSendAll directly, the way menu_test.go
// does: onBotMenu routes the send_all key to menuSendAll with an EMPTY message
// (a bot-menu event carries no text), so calling menuSendAll is the only way to
// hand the menu entry a message body. The dispatched bare tap itself is covered
// in menu_test.go.
//
// Validates: Requirements 2.7, 10.1, 10.2, 10.3, 10.4, 10.5, 10.6, 10.8, 10.9,
// 10.12, 10.17

// ---------------------------------------------------------------------------
// Bounds, pools and fixed identities
// ---------------------------------------------------------------------------

const (
	// p17MinApps / p17MaxApps are Property 17's App-count range. Two is the
	// minimum that can express "the administrator of another App".
	p17MinApps = 2
	p17MaxApps = 4

	// p17MinSuccessfulTests is the number of samples the property must survive.
	p17MinSuccessfulTests = 100

	// p17NoAdminPercent is the probability (in percent) that a generated App is
	// configured WITHOUT an admin_open_id, which is legal (requirement 2.7) and is
	// the precondition of the `reject=no_admin` branch (requirements 10.6, 10.17).
	p17NoAdminPercent = 20

	// p17MaxBindings bounds the domain bindings drawn per App. Zero is included on
	// purpose: an App with no bound user is requirement 10.12's empty-recipient
	// broadcast.
	p17MaxBindings = 4

	// p17FailPercent is the probability (in percent) that a drawn recipient is put
	// into its App's send-failure set, which is how the "send failure
	// distribution" dimension of the generator is expressed.
	p17FailPercent = 30

	// p17MinReplays / p17MaxReplays bound how often one accepted
	// (App_ID, request_id) is re-confirmed, i.e. the replay count of the
	// idempotency claim (requirement 10.4).
	p17MinReplays = 1
	p17MaxReplays = 5

	// p17Lang is the language every flow is rendered in. It is also the
	// deployment's default_lang, so the card entries — which resolve the language
	// themselves and find no stored preference — render in the same language as
	// the command and menu entries, and one expected text serves all four.
	p17Lang = config.LangEN

	// p17MsgPrefix marks a broadcast BODY. A send is counted as broadcast fan-out
	// only when its text is byte-equal to the body of the broadcast under test, so
	// a refusal reply, a confirmation card or a terminal notification can never be
	// mistaken for a fan-out send — not even when the operator happens to be one
	// of the recipients.
	p17MsgPrefix = "p17-broadcast"

	// p17WaitTimeout / p17PollInterval bound the wait for a worker's terminal
	// state. Polling the PERSISTED status is what makes the replay assertions
	// deterministic instead of racing the worker.
	p17WaitTimeout  = 10 * time.Second
	p17PollInterval = 2 * time.Millisecond

	// p17TokenLen / p17TokenCharset shape the per-sample token that makes every
	// generated identity (admin open_ids, App names, domains, request_ids) unique
	// to its sample and long enough for the 8-byte-window leak assertion.
	p17TokenLen     = 8
	p17TokenCharset = "abcdefghijklmnopqrstuvwxyz0123456789"
)

// p17AdminOpenID is the admin_open_id of the App at index i. It is derived from
// the index and the sample token, so (i) no two Apps share an administrator —
// which is what makes "the administrator of another App" a genuine stranger here
// — and (ii) it is all-lowercase, so the upper-cased near-miss operator below is
// guaranteed to differ from it byte-wise. The "ou_" prefix is required by
// requirement 2.6.
func p17AdminOpenID(token string, i int) string {
	return fmt.Sprintf("ou_p17_admin_%d_%s", i, token)
}

// p17AppName is the configured `name` of the App at index i. It is long and
// sample-unique so AssertNoSecretSubstring can prove no receipt carries another
// App's name (requirement 10.2).
func p17AppName(token string, i int) string {
	return fmt.Sprintf("p17-app-%d-%s", i, token)
}

// p17AppSecret / p17VerifyToken are the per-App credentials. They are long and
// pairwise distinct so the same window search also covers requirement 14.4 for
// the refusal texts.
func p17AppSecret(token string, i int) string {
	return fmt.Sprintf("p17-secret-%d-%s", i, token)
}

func p17VerifyToken(token string, i int) string {
	return fmt.Sprintf("p17-verify-%d-%s", i, token)
}

// p17Domain is the domain of binding j of App i. Domains are globally unique
// (domain_user.domain is the primary key), which is why the App index, the
// binding index and the sample token all appear.
func p17Domain(token string, i, j int) string {
	return fmt.Sprintf("p17-%d-%d-%s.example", i, j, token)
}

// p17BroadcastBody builds the body of one broadcast. The request_id is part of it
// so the fan-out sends of two broadcasts can never be confused, and it starts with
// p17MsgPrefix so the injected send failures apply to fan-out sends only.
func p17BroadcastBody(requestID string) string {
	return p17MsgPrefix + " " + requestID
}

// ---------------------------------------------------------------------------
// Entries and operators
// ---------------------------------------------------------------------------

// p17Entry is one of the four broadcast entries requirement 10.17 covers: the
// three initiating entries plus the cancel entry, which follows the same order.
type p17Entry int

const (
	p17EntryCommand p17Entry = iota // "/send_all <message>" (commands.go -> cmdSendAll)
	p17EntryMenu                    // bot-menu broadcast tap (menu.go -> menuSendAll)
	p17EntryConfirm                 // confirm-card callback (broadcast.go -> cardBroadcastConfirm)
	p17EntryCancel                  // cancel-card callback (broadcast.go -> cardBroadcastCancel)
)

// p17Entries is the iteration order every App is swept in.
var p17Entries = []p17Entry{p17EntryCommand, p17EntryMenu, p17EntryConfirm, p17EntryCancel}

func (e p17Entry) String() string {
	switch e {
	case p17EntryCommand:
		return "command"
	case p17EntryMenu:
		return "menu"
	case p17EntryConfirm:
		return "card-confirm"
	default:
		return "card-cancel"
	}
}

// eventType is the value a refusal log line must carry in `event_type=` for this
// entry, so a refusal stays attributable to the entry that produced it
// (requirement 14.5).
func (e p17Entry) eventType() string {
	switch e {
	case p17EntryCommand:
		return evTypeMessage
	case p17EntryMenu:
		return evTypeBotMenu
	default:
		return evTypeCardAction
	}
}

// isCard reports whether this entry arrives as a card callback, i.e. whether it
// answers with a toast and needs a staged (App_ID, request_id) to act on.
func (e p17Entry) isCard() bool { return e == p17EntryConfirm || e == p17EntryCancel }

// p17OpKind is one of the operator shapes the generator draws. The three shapes
// the design names are joined by two NEAR MISSES of this App's own administrator,
// which is what makes requirement 10.1's "byte for byte, case-sensitive, no
// trimming" assertable rather than assumed.
type p17OpKind int

const (
	p17OpOwnAdmin    p17OpKind = iota // exactly this App's admin_open_id
	p17OpOtherAdmin                   // the admin_open_id of a DIFFERENT App
	p17OpStranger                     // an arbitrary open_id belonging to no administrator
	p17OpUpperAdmin                   // this App's admin_open_id, upper-cased
	p17OpPaddedAdmin                  // this App's admin_open_id with surrounding blanks
)

// p17OpKinds is the iteration order every (App, entry) pair is swept in.
var p17OpKinds = []p17OpKind{
	p17OpOwnAdmin, p17OpOtherAdmin, p17OpStranger, p17OpUpperAdmin, p17OpPaddedAdmin,
}

func (k p17OpKind) String() string {
	switch k {
	case p17OpOwnAdmin:
		return "own-admin"
	case p17OpOtherAdmin:
		return "other-app-admin"
	case p17OpStranger:
		return "stranger"
	case p17OpUpperAdmin:
		return "own-admin-uppercased"
	default:
		return "own-admin-padded"
	}
}

// ---------------------------------------------------------------------------
// Scenario
// ---------------------------------------------------------------------------

// p17Scenario is one sample: the App set, which Apps have an administrator, the
// generated domain -> owner table, the per-App send-failure sets, the stranger
// open_id and the replay count.
//
// INDEX CONTRACT. Every per-App value in this struct — HasAdmin[i], Bindings[i],
// Failing[i] — and every identity derived from an index — p17AdminOpenID,
// p17AppName, p17AppSecret, p17VerifyToken, p17Domain — is keyed by the App's
// position in AppIDs. The fixture reads the loaded deployment back through
// config.Apps(), which returns the Apps in App_ID BYTE ORDER (requirement 1.2),
// not in the order the configuration file listed them. AppIDs is therefore held
// in ascending byte order (see p17DrawScenario), so index i means the same App on
// both sides: cfg.Apps()[i].ID == s.AppIDs[i]. Without that, a generated App_ID
// list that happens not to be ascending would give every App its neighbour's
// administrator, and the property would refuse even its own administrator's
// broadcast.
type p17Scenario struct {
	Token string
	// AppIDs are the deployment's App_IDs in ascending byte order — the order
	// config.Apps() hands them back. See the index contract above.
	AppIDs   []string
	HasAdmin []bool
	// Bindings[i] are the open_ids bound to App i, one domain each. Duplicates are
	// deliberate (a user owning several domains must be messaged once) and values
	// recur across Apps (the same open_id under two App_IDs is two distinct
	// recipients).
	Bindings [][]string
	// Failing[i] are the open_ids whose fan-out send fails on App i, i.e. the
	// generator's send-failure distribution.
	Failing  [][]string
	Stranger string
	Replays  int
}

// admin returns the configured admin_open_id of App i, or "" when that App has
// none.
func (s p17Scenario) admin(i int) string {
	if !s.HasAdmin[i] {
		return ""
	}
	return p17AdminOpenID(s.Token, i)
}

// adminCandidate returns the administrator IDENTITY of App i: its configured
// admin_open_id when it has one, and otherwise the value it WOULD have carried had
// the generator given it an administrator. It is never empty.
//
// That matters because the three "own administrator" operator shapes are built
// from it, and an operator must be a real operator. An event carrying no operator
// open_id is not attributable to anybody — a card callback without one is dropped
// as a safe no-op, since there is nobody to answer (requirement 17.2) — so an
// empty operator would test the trusted-operator rule, not the authorization
// rule this property is about. Using the would-be identity instead keeps the
// no_admin branch judged against the most demanding operator there is: someone
// who looks EXACTLY like the administrator this App does not have still gets
// `reject=no_admin`, which is requirement 10.17's "whatever the operator is".
func (s p17Scenario) adminCandidate(i int) string {
	return p17AdminOpenID(s.Token, i)
}

// operator resolves one operator shape against App i. For p17OpOtherAdmin it
// picks the first OTHER App that actually has an administrator, so the shape is a
// real "administrator of another App"; when no other App has one it falls back to
// an unconfigured administrator identity, which is still a value belonging to no
// App in this deployment.
func (s p17Scenario) operator(i int, kind p17OpKind) string {
	switch kind {
	case p17OpOwnAdmin:
		return s.adminCandidate(i)
	case p17OpOtherAdmin:
		for off := 1; off < len(s.AppIDs); off++ {
			j := (i + off) % len(s.AppIDs)
			if admin := s.admin(j); admin != "" {
				return admin
			}
		}
		return p17AdminOpenID(s.Token, len(s.AppIDs)) // no such App exists
	case p17OpStranger:
		return s.Stranger
	case p17OpUpperAdmin:
		return strings.ToUpper(s.adminCandidate(i))
	default:
		return " " + s.adminCandidate(i) + " "
	}
}

// ---------------------------------------------------------------------------
// Recording, failure-injecting Sender
// ---------------------------------------------------------------------------

// p17Send is one message the channel or io layer handed to a Sender.
type p17Send struct {
	ReceiveID string
	MsgType   string
	Text      string // decoded {"text":...} body; empty for a card
}

// p17Recorder captures every send of ONE App's Sender in order and decides which
// fan-out sends fail. It is mutex-guarded because a broadcast worker sends from
// its own goroutine while the property's goroutine reads.
type p17Recorder struct {
	mu      sync.Mutex
	sends   []p17Send
	failing map[string]bool
}

func (r *p17Recorder) add(s p17Send) {
	r.mu.Lock()
	r.sends = append(r.sends, s)
	r.mu.Unlock()
}

// fails reports whether a fan-out send to receiveID must fail.
func (r *p17Recorder) fails(receiveID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failing[receiveID]
}

// len returns how many sends have been recorded so far; it is the watermark the
// per-flow assertions measure from.
func (r *p17Recorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sends)
}

// since returns the sends recorded after the given watermark, in order.
func (r *p17Recorder) since(mark int) []p17Send {
	r.mu.Lock()
	defer r.mu.Unlock()
	if mark >= len(r.sends) {
		return nil
	}
	out := make([]p17Send, len(r.sends)-mark)
	copy(out, r.sends[mark:])
	return out
}

// p17FanOut returns, in order, the receive_ids of the sends in window whose text
// is byte-equal to body — the fan-out of exactly one broadcast.
func p17FanOut(window []p17Send, body string) []string {
	var out []string
	for _, s := range window {
		if s.MsgType == "text" && s.Text == body {
			out = append(out, s.ReceiveID)
		}
	}
	return out
}

// p17NewSender builds a *LarkSender whose fake HTTP transport records every
// im/v1/messages request and answers a non-zero business code — which SendText
// turns into an error — for a fan-out send to a recipient in failing. Only sends
// carrying a broadcast body can fail, so a refusal reply is always delivered and
// the outcome of a refused flow stays deterministic.
func p17NewSender(failing map[string]bool) (*LarkSender, *p17Recorder) {
	rec := &p17Recorder{failing: failing}
	sender := newFakeSender(func(req *http.Request, body []byte) *http.Response {
		if !strings.HasSuffix(req.URL.Path, "/im/v1/messages") {
			return jsonResp(`{"code":0,"msg":"ok"}`)
		}
		var mb messageBody
		_ = json.Unmarshal(body, &mb)
		text := ""
		if mb.MsgType == "text" {
			var content struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal([]byte(mb.Content), &content)
			text = content.Text
		}
		rec.add(p17Send{ReceiveID: mb.ReceiveID, MsgType: mb.MsgType, Text: text})
		if strings.HasPrefix(text, p17MsgPrefix) && rec.fails(mb.ReceiveID) {
			return jsonResp(`{"code":230001,"msg":"p17 injected send failure"}`)
		}
		return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_p17"}}`)
	})
	return sender, rec
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// p17Fixture is one sample's deployment: the loaded configuration, the migrated
// and seeded database, an independent observation pool (used to count
// broadcast_job rows through a path the code under test cannot influence), the IO
// with a complete App_Registry, the ONE already-open Startup_Gate and one Bot per
// App.
type p17Fixture struct {
	cfg    *config.Config
	d      *db.DB
	raw    *sql.DB
	io     *appio.IO
	cache  *dedup.Cache
	shared sharedDeps
	apps   []config.App
	bots   []*Bot
	recs   []*p17Recorder
	// recipients[i] is the expected recipient set of App i: the deduplicated
	// open_ids bound under it, in ascending byte order.
	recipients [][]string
	failing    []map[string]bool
}

// newP17Fixture builds one sample's world in the production startup order:
// config -> DB -> migrate -> seed -> IO -> SetContexts -> Init -> construct every
// Bot -> register every App's runtime (requirement 9.5). The Startup_Gate is open,
// so the only thing that can refuse a flow is the broadcast authorization gate —
// which is what this property is about.
func newP17Fixture(t *testing.T, s p17Scenario) *p17Fixture {
	t.Helper()
	ctx := context.Background()

	dataDir := filepath.ToSlash(t.TempDir())
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(p17ConfigJSON(dataDir, s)), 0o644); err != nil {
		t.Fatalf("p17: write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("p17: config.Load: %v", err)
	}

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("p17: db.New: %v", err)
	}
	// db.New creates no tables: all DDL belongs to the Migrator.
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("p17: Migrate: %v", err)
	}

	fx := &p17Fixture{cfg: cfg, d: database, apps: cfg.Apps()}
	// The index contract on p17Scenario: the loaded order (App_ID byte order,
	// requirement 1.2) must be the scenario's order, or every per-App value derived
	// from an index below would belong to a different App. Checked here so a drift
	// fails as a fixture error rather than as a baffling property falsification.
	for i := range fx.apps {
		if fx.apps[i].ID != s.AppIDs[i] {
			_ = database.Close()
			t.Fatalf("p17: loaded app %d = %q, scenario app %d = %q: the fixture's and the "+
				"generator's App index spaces disagree", i, fx.apps[i].ID, i, s.AppIDs[i])
		}
	}
	// The domain -> owner table is seeded straight through the db layer, so the
	// recipient sets exist before the code under test runs and are not themselves
	// a product of it.
	for i, app := range fx.apps {
		for j, uid := range s.Bindings[i] {
			if err := database.InsertDomain(ctx, p17Domain(s.Token, i, j), app.ID, uid); err != nil {
				_ = database.Close()
				t.Fatalf("p17: seed binding %d/%d for %s: %v", i, j, app.ID, err)
			}
		}
		fx.recipients = append(fx.recipients, p17SortedUnique(s.Bindings[i]))
		fx.failing = append(fx.failing, p17Set(s.Failing[i]))
	}

	// The "sqlite" driver is registered by internal/db's blank import, which this
	// package already depends on, so the observation pool needs no direct driver
	// dependency here.
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		_ = database.Close()
		t.Fatalf("p17: open observation pool: %v", err)
	}
	fx.raw = raw

	fx.io = appio.NewWithRegistry(cfg, database, appio.NewAppRegistry())
	fx.io.SetContexts(ctx)
	if err := fx.io.Init(ctx); err != nil {
		fx.close()
		t.Fatalf("p17: io.Init: %v", err)
	}

	// The shared collaborators are built here rather than through
	// newSharedDeps(t) because a property run creates one world per sample: the
	// dedup cache's janitor must stop when the sample ends, not at the end of the
	// whole test.
	fx.cache = dedup.New(dedupMaxEntries, dedupTTL)
	fx.shared = sharedDeps{
		Dedup:     fx.cache,
		PendingBc: newPendingBroadcastStore(maxPendingPerApp, pendingBroadcastTTL),
	}
	// Mirrors lark.Manager.BroadcastFinalized: the single owed staging removal of
	// an accepted broadcast is performed by its worker's exit (requirements 10.14,
	// 10.18).
	fx.io.SetBroadcastFinalizer(pendingReleaser{store: fx.shared.PendingBc})

	gate := openGate() // running phase: the broadcast gate is the only refusal source
	for i, app := range fx.apps {
		b, err := newBot(ctx, cfg, app, fx.io, gate, fx.shared)
		if err != nil {
			fx.close()
			t.Fatalf("p17: newBot(%s): %v", app.ID, err)
		}
		sender, rec := p17NewSender(fx.failing[i])
		// The Bot's own Sender and the one registered under its App_ID are the SAME
		// instance, so a reply and a broadcast fan-out are recorded together and
		// "another App's Sender was never used" stays observable.
		b.sender = sender
		if err := fx.io.Registry().Register(&appio.AppRuntime{App: app, Sender: sender}); err != nil {
			fx.close()
			t.Fatalf("p17: register app %s: %v", app.ID, err)
		}
		fx.bots = append(fx.bots, b)
		fx.recs = append(fx.recs, rec)
	}
	return fx
}

// close releases the sample's world. Each sample closes its own rather than
// deferring to the end of the test, so a 100-sample run does not accumulate a
// hundred SQLite pools, checkpoint tickers and dedup janitors. StopBroadcasts
// runs FIRST so no worker can still be touching a closing database.
func (fx *p17Fixture) close() {
	if fx.io != nil {
		_ = fx.io.StopBroadcasts()
	}
	if fx.cache != nil {
		fx.cache.Close()
	}
	if fx.raw != nil {
		_ = fx.raw.Close()
	}
	if fx.d != nil {
		_ = fx.d.Close()
	}
}

// p17ConfigJSON renders the N-App configuration of one sample. Every App declares
// its own credentials and platform (alternating, so a sample is a cross-platform
// deployment) and its OWN admin_open_id — empty for the Apps the generator left
// without an administrator, which requirement 2.7 explicitly allows. Every value
// is written with %q, so no sample can produce malformed JSON.
//
// The apps are written in s.AppIDs order, which is ascending byte order, so
// cfg.Apps()[i] is the App this loop wrote from index i — the index contract on
// p17Scenario.
func p17ConfigJSON(dataDir string, s p17Scenario) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"default_lang":%q,"data_dir":%q,"mail_domain":%q,"apps":[`,
		p17Lang, dataDir, "mx.p17.test")
	for i, id := range s.AppIDs {
		if i > 0 {
			b.WriteString(",")
		}
		platform := config.PlatformFeishu
		if i%2 == 1 {
			platform = config.PlatformLark
		}
		fmt.Fprintf(&b, `{"id":%q,"name":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,`+
			`"app_id":%q,"app_secret":%q,"verification_token":%q,"admin_open_id":%q}`,
			id, p17AppName(s.Token, i), platform,
			fmt.Sprintf("p17-%d-%s.mx.test", i, s.Token),
			fmt.Sprintf("p17-%d-%s.alloc.test", i, s.Token),
			fmt.Sprintf("cli_p17_%d_%s", i, s.Token),
			p17AppSecret(s.Token, i), p17VerifyToken(s.Token, i),
			s.admin(i))
	}
	b.WriteString(`]}`)
	return b.String()
}

// jobRows counts the broadcast_job rows of the WHOLE database through the
// observation pool. "No job was created" is asserted on this total rather than per
// App, so a refusal that wrote a row under any App_ID would be caught.
func (fx *p17Fixture) jobRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := fx.raw.QueryRow(`SELECT COUNT(*) FROM broadcast_job`).Scan(&n); err != nil {
		t.Fatalf("p17: count broadcast_job rows: %v", err)
	}
	return n
}

// marks returns the current send watermark of every App's Sender.
func (fx *p17Fixture) marks() []int {
	out := make([]int, len(fx.recs))
	for i, rec := range fx.recs {
		out[i] = rec.len()
	}
	return out
}

// secretsOf returns the long per-App values that must never appear in another
// App's user-visible text: the App's administrator, its configured name and its
// two credentials. App_IDs are deliberately absent — a one-byte App_ID would make
// a window search report false positives, which is why App_ID non-disclosure is
// asserted by exact text equality instead (requirement 15.26).
func (fx *p17Fixture) secretsOf(s p17Scenario, i int) []string {
	return []string{
		p17AdminOpenID(s.Token, i),
		p17AppName(s.Token, i),
		p17AppSecret(s.Token, i),
		p17VerifyToken(s.Token, i),
	}
}

// ---------------------------------------------------------------------------
// Entry driving
// ---------------------------------------------------------------------------

// p17Result is what one flow through an entry produced: the user-visible text
// (the reply for the two text entries, the toast content for the two card
// entries), the dedup outcome and the error.
type p17Result struct {
	Text    string
	Outcome dedup.Outcome
	Err     error
}

// runEntry drives ONE production entry point of App i. The command and menu
// entries answer by SENDING a message, so their user-visible text is read back
// from that App's recorded sends; the two card entries answer with a toast.
func (fx *p17Fixture) runEntry(ctx context.Context, i int, e p17Entry,
	operator, body, requestID string, mark int) p17Result {

	b := fx.bots[i]
	switch e {
	case p17EntryCommand:
		oc, err := b.runCommand(ctx, operator, p17Lang, parseCommand("/send_all "+body))
		return p17Result{Text: p17LastText(fx.recs[i].since(mark)), Outcome: oc, Err: err}
	case p17EntryMenu:
		oc, err := b.menuSendAll(ctx, operator, p17Lang, body)
		return p17Result{Text: p17LastText(fx.recs[i].since(mark)), Outcome: oc, Err: err}
	case p17EntryConfirm:
		resp, oc, err := b.onCardAction(ctx, cardAction(operator,
			map[string]interface{}{"action": actionBroadcastConfirm, "request_id": requestID}))
		return p17Result{Text: p17ToastText(resp), Outcome: oc, Err: err}
	default:
		resp, oc, err := b.onCardAction(ctx, cardAction(operator,
			map[string]interface{}{"action": actionBroadcastCancel, "request_id": requestID}))
		return p17Result{Text: p17ToastText(resp), Outcome: oc, Err: err}
	}
}

// p17LastText returns the text of the last text message in a send window, i.e.
// the reply a text entry answered with.
func p17LastText(window []p17Send) string {
	for i := len(window) - 1; i >= 0; i-- {
		if window[i].MsgType == "text" {
			return window[i].Text
		}
	}
	return ""
}

// p17ToastText returns the toast content of a card callback response, or "" when
// the response carries none.
func p17ToastText(resp *callback.CardActionTriggerResponse) string {
	if resp == nil || resp.Toast == nil {
		return ""
	}
	return resp.Toast.Content
}

// ---------------------------------------------------------------------------
// Generator
// ---------------------------------------------------------------------------

// p17GenScenario draws one p17Scenario from the gopter RNG, so a sample is
// reproducible from its seed. No shrinker is attached: a shrunk scenario whose App
// list no longer covers the per-App binding / administrator slices could not
// express the property at all.
func p17GenScenario() gopter.Gen {
	appIDGen, openIDGen := testutil.GenAppID(), testutil.GenOpenID()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(p17DrawScenario(params, appIDGen, openIDGen), gopter.NoShrinker)
	}
}

// p17DrawScenario draws the App count and App_IDs, which Apps have an
// administrator, the domain -> owner table, the send-failure sets, the stranger
// open_id and the replay count.
func p17DrawScenario(params *gopter.GenParameters, appIDGen, openIDGen gopter.Gen) p17Scenario {
	rng := params.Rng
	n := p17MinApps + rng.Intn(p17MaxApps-p17MinApps+1)

	// sgDrawDistinct guarantees distinct App_IDs: the configuration rejects a
	// duplicate `id` (requirement 2.2), and an assertion that parses
	// `app=<App_ID>` out of a log line can only attribute a refusal when they
	// differ.
	//
	// The drawn ids are then put in ascending byte order, which is the order
	// config.Apps() returns them in (requirement 1.2). This is what makes the
	// scenario's index space and the loaded deployment's index space one and the
	// same, as the index contract on p17Scenario requires. It narrows nothing: the
	// sample space of App_ID SETS is untouched — every shape testutil.GenAppID
	// draws, including single-byte ids and mutually-prefixing pairs
	// (requirement 15.26), still occurs — only the listing order in the
	// configuration file is fixed, and the property makes no claim about it.
	appIDs := sgDrawDistinct(params, appIDGen, n)
	sort.Strings(appIDs)

	s := p17Scenario{
		Token:    p17DrawToken(params),
		AppIDs:   appIDs,
		HasAdmin: make([]bool, n),
		Bindings: make([][]string, n),
		Failing:  make([][]string, n),
		Stranger: sgDrawString(params, openIDGen),
		Replays:  p17MinReplays + rng.Intn(p17MaxReplays-p17MinReplays+1),
	}
	for i := 0; i < n; i++ {
		s.HasAdmin[i] = rng.Intn(100) >= p17NoAdminPercent
		for j := 0; j < rng.Intn(p17MaxBindings+1); j++ {
			// Most recipients come from testutil's tiny shared open_id pool, so the
			// same open_id recurs within an App (a user owning several domains) and
			// across Apps (two distinct recipients that differ only in App_ID); the
			// rest are App-local, so the sets are not always identical.
			uid := sgDrawString(params, openIDGen)
			if rng.Intn(10) < 4 {
				uid = fmt.Sprintf("ou_p17_user_%d_%d_%s", i, j, s.Token)
			}
			s.Bindings[i] = append(s.Bindings[i], uid)
			if rng.Intn(100) < p17FailPercent {
				s.Failing[i] = append(s.Failing[i], uid)
			}
		}
	}
	return s
}

// p17DrawToken draws the per-sample token used by every generated identity.
func p17DrawToken(params *gopter.GenParameters) string {
	buf := make([]byte, p17TokenLen)
	for i := range buf {
		buf[i] = p17TokenCharset[params.Rng.Intn(len(p17TokenCharset))]
	}
	return string(buf)
}

// p17SortedUnique returns the deduplicated values in ascending byte order, which
// is the recipient set requirement 10.3 defines.
func p17SortedUnique(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// p17Set turns a slice into a lookup set.
func p17Set(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, v := range values {
		out[v] = true
	}
	return out
}

// ---------------------------------------------------------------------------
// Coverage
// ---------------------------------------------------------------------------

// p17Coverage counts the paths a run actually reached, so the run reports whether
// it exercised the interesting shapes instead of passing on 100 samples of the
// same trivial one. gopter runs a property's samples sequentially in the calling
// goroutine, so plain counters are safe.
type p17Coverage struct {
	samples       int
	apps          int
	noAdminApps   int
	flows         int
	entries       [4]int
	operators     [5]int
	noAdminReject int
	unauthReject  int
	authorized    int
	broadcasts    int
	emptySets     int
	failedSends   int
	replays       int
	sharedIDPairs int
	skippedShared int
}

func (c *p17Coverage) log(t *testing.T) {
	t.Helper()
	t.Logf("COVERAGE samples=%d apps=%d apps-without-admin=%d flows=%d "+
		"(command=%d menu=%d confirm=%d cancel=%d) operators=(own=%d other-admin=%d stranger=%d "+
		"uppercased=%d padded=%d) reject-no_admin=%d reject-unauthorized=%d authorized-flows=%d "+
		"broadcasts=%d empty-recipient-sets=%d injected-send-failures=%d replays=%d "+
		"shared-request_id-pairs=%d shared-skipped=%d",
		c.samples, c.apps, c.noAdminApps, c.flows,
		c.entries[p17EntryCommand], c.entries[p17EntryMenu],
		c.entries[p17EntryConfirm], c.entries[p17EntryCancel],
		c.operators[p17OpOwnAdmin], c.operators[p17OpOtherAdmin], c.operators[p17OpStranger],
		c.operators[p17OpUpperAdmin], c.operators[p17OpPaddedAdmin],
		c.noAdminReject, c.unauthReject, c.authorized, c.broadcasts, c.emptySets,
		c.failedSends, c.replays, c.sharedIDPairs, c.skippedShared)
}

// p17Params returns the gopter parameters for this file.
func p17Params() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p17MinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestBroadcastAdminScopeAndIdempotencyProperty is Property 17.
//
// Validates: Requirements 2.7, 10.1, 10.2, 10.3, 10.4, 10.5, 10.6, 10.8, 10.9,
// 10.12, 10.17
//
// Feature: multi-app-support, Property 17: 对于任意 App 集合（各自随机配置 admin_open_id，可为空）、任意 operator、任意广播入口 ∈ {管理员命令, 卡片确认, 菜单} 与任意 (App_ID, request_id) 重放次数，广播被执行当且仅当 operator 与事件所属 App 的 admin_open_id 按字节完全相等且该 admin_open_id 非空；被拒绝时不创建任何广播任务、broadcast_job 行数不变、Sender 广播调用次数为 0，且提示文本不含其它 App 的 App_ID、name、admin_open_id 或该 operator 在其它 App 的管理员身份。
func TestBroadcastAdminScopeAndIdempotencyProperty(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	cov := &p17Coverage{}

	properties := gopter.NewProperties(p17Params())
	properties.Property("a broadcast runs iff the operator byte-equals the receiving App's non-empty "+
		"admin_open_id, an App without an administrator refuses every entry as no_admin, an executed "+
		"broadcast reaches exactly its own App's deduplicated recipients in byte order, and any replay "+
		"of one (App_ID, request_id) sends nothing more", prop.ForAll(
		func(s p17Scenario) string { return p17RunScenario(t, logs, s, cov) },
		p17GenScenario(),
	))
	properties.TestingRun(t)

	cov.log(t)
}

// p17RunScenario replays one sample and returns "" when the property held, or the
// failure message gopter should report.
func p17RunScenario(t *testing.T, logs *testutil.LogBuffer, s p17Scenario, cov *p17Coverage) string {
	t.Helper()
	ctx := context.Background()

	fx := newP17Fixture(t, s)
	defer fx.close()

	cov.samples++
	cov.apps += len(fx.apps)
	for i := range fx.apps {
		if !fx.apps[i].HasAdmin() {
			cov.noAdminApps++
		}
		if len(fx.recipients[i]) == 0 {
			cov.emptySets++
		}
	}

	// --- ① the authorization sweep: every App × every entry × every operator ---
	if msg := p17RunSweep(ctx, t, logs, fx, s, cov); msg != "" {
		return msg
	}

	// --- ② the execution + replay claims, per App with an administrator --------
	for i := range fx.apps {
		if !fx.apps[i].HasAdmin() {
			continue
		}
		if msg := p17RunBroadcast(ctx, t, logs, fx, s, i, cov); msg != "" {
			return msg
		}
	}

	// --- ③ one request_id under two App_IDs = two independent jobs -------------
	return p17RunSharedRequestID(ctx, t, fx, s, cov)
}

// ---------------------------------------------------------------------------
// ① the authorization sweep
// ---------------------------------------------------------------------------

// p17RunSweep drives all four entries with all five operator shapes on every App
// and asserts the refusal side of the property: nothing is created, nothing is
// sent, nothing is staged, the refusal class is the one the judgement order
// prescribes, and the text is the app-agnostic catalog entry.
//
// The AUTHORIZED confirm is the one combination left out here: it is the positive
// side of the property and is asserted end to end by p17RunBroadcast, which needs
// the broadcast to actually run.
func p17RunSweep(ctx context.Context, t *testing.T, logs *testutil.LogBuffer,
	fx *p17Fixture, s p17Scenario, cov *p17Coverage) string {

	for i, app := range fx.apps {
		// The two rejection texts these Apps must answer with. Both are
		// app-agnostic by construction; the assertion below pins them byte for byte.
		for _, e := range p17Entries {
			receipts := make(map[p17OpKind]string, len(p17OpKinds))
			for _, kind := range p17OpKinds {
				operator := s.operator(i, kind)
				authorized := app.HasAdmin() && operator == app.AdminOpenID
				if authorized && e == p17EntryConfirm {
					continue // the positive side: p17RunBroadcast owns it
				}
				text, msg := p17RunFlow(ctx, t, logs, fx, s, i, e, kind, operator, authorized, cov)
				if msg != "" {
					return sgFailf("app %q (%s) entry %s operator %s: %s",
						app.ID, p17AdminState(app), e, kind, msg)
				}
				receipts[kind] = text
			}
			// Requirement 10.2's last clause: the answer given to the administrator
			// of ANOTHER App must be indistinguishable from the answer given to a
			// complete stranger — the refusal may not acknowledge that the operator
			// administrates something, somewhere.
			if got, want := receipts[p17OpOtherAdmin], receipts[p17OpStranger]; got != want {
				return sgFailf("app %q entry %s answered the administrator of another App %q but a "+
					"stranger %q: the refusal must not reveal that the operator administrates another App",
					app.ID, e, got, want)
			}
		}
	}
	return ""
}

// p17AdminState renders whether an App has an administrator, for failure messages.
func p17AdminState(app config.App) string {
	if app.HasAdmin() {
		return "admin configured"
	}
	return "no admin configured"
}

// p17RunFlow drives ONE (App, entry, operator) flow and asserts everything that
// flow must and must not do. It returns the user-visible text it produced.
//
// A card entry needs something to act on, so an OPEN staging entry is put under
// (App_ID, request_id) first — exactly the state a successful /send_all leaves
// behind. A refused card flow must leave that entry untouched: a non-admin who can
// see or forge a card value must not be able to evict the administrator's pending
// confirmation (requirement 10.2 / 17.4).
func p17RunFlow(ctx context.Context, t *testing.T, logs *testutil.LogBuffer,
	fx *p17Fixture, s p17Scenario, i int, e p17Entry, kind p17OpKind,
	operator string, authorized bool, cov *p17Coverage) (string, string) {

	t.Helper()
	app := fx.apps[i]
	b := fx.bots[i]
	requestID := fmt.Sprintf("bc-p17-%s-%d-%d-%d", s.Token, i, int(e), int(kind))
	body := p17BroadcastBody(requestID)

	// A card entry acts on a staged entry; the two text entries stage one themselves.
	if e.isCard() {
		mustPut(t, b.pendingBc, app.ID, requestID, body)
	}

	pendingBefore := p17PendingIDs(b.pendingBc, app.ID)
	jobsBefore := fx.jobRows(t)
	marks := fx.marks()
	logs.Reset()

	res := fx.runEntry(ctx, i, e, operator, body, requestID, marks[i])

	cov.flows++
	cov.entries[e]++
	cov.operators[kind]++

	// Every flow in this sweep is terminal: a refusal and an accepted staging are
	// both committed outcomes, never a retryable error the platform would redeliver.
	if res.Outcome != dedup.Committed || res.Err != nil {
		return res.Text, sgFailf("outcome=%v err=%v, want Committed with a nil error",
			res.Outcome, res.Err)
	}

	// Nothing anywhere may have broadcast this body — not on this App, not on any
	// other (requirements 10.2, 10.5, 10.6).
	for j, rec := range fx.recs {
		if fan := p17FanOut(rec.since(marks[j]), body); len(fan) != 0 {
			return res.Text, sgFailf("app %q Sender broadcast to %v, want no broadcast send at all",
				fx.apps[j].ID, fan)
		}
		if j != i && rec.len() != marks[j] {
			return res.Text, sgFailf("app %q Sender was called %d time(s) while app %q handled the flow",
				fx.apps[j].ID, rec.len()-marks[j], app.ID)
		}
	}

	var msg string
	if !authorized {
		msg = p17CheckRefused(t, logs, fx, s, i, e, res, requestID, pendingBefore, jobsBefore, cov)
	} else {
		msg = p17CheckAuthorized(t, logs, fx, i, e, res, requestID, body, pendingBefore, jobsBefore, cov)
	}
	// The card entries of this sweep bring their own staged entry along, and the
	// assertions above have just judged what became of it — a refusal must have left
	// it open, an authorized cancel must have discarded it. Once that judgement is
	// made, the entry has served its purpose, so it is dropped here: bookkeeping,
	// not part of the claim. Leaving the refused ones behind would let this App's
	// store fill up across the sweep and would leave the broadcast phase unable to
	// tell the request_id its own /send_all staged from the sweep's leftovers.
	if msg == "" && e.isCard() {
		b.pendingBc.consume(app.ID, requestID)
	}
	return res.Text, msg
}

// p17CheckRefused asserts everything a REFUSED flow must satisfy: the catalog
// text the judgement order prescribes, no broadcast job, an untouched staging
// store, exactly one refusal log line carrying this App's identity and the right
// reason, and no trace of any other App in the text (requirements 10.2, 10.6,
// 10.17).
func p17CheckRefused(t *testing.T, logs *testutil.LogBuffer, fx *p17Fixture, s p17Scenario,
	i int, e p17Entry, res p17Result, requestID string,
	pendingBefore []string, jobsBefore int, cov *p17Coverage) string {

	t.Helper()
	app := fx.apps[i]

	// The refusal CLASS is decided by the order "is an administrator configured?"
	// before "is the operator that administrator?" (requirement 10.17).
	wantReason, wantKey := rejectUnauthorized, "broadcast_forbidden"
	if !app.HasAdmin() {
		wantReason, wantKey = rejectNoAdmin, "broadcast_no_admin"
		cov.noAdminReject++
	} else {
		cov.unauthReject++
	}
	if want := i18n.T(wantKey, p17Lang); res.Text != want {
		return sgFailf("refusal text = %q, want %q (%s)", res.Text, want, wantKey)
	}

	if got := fx.jobRows(t); got != jobsBefore {
		return sgFailf("broadcast_job rows %d -> %d: a refused broadcast must create no job",
			jobsBefore, got)
	}
	if got := p17PendingIDs(fx.bots[i].pendingBc, app.ID); !p17SameIDs(got, pendingBefore) {
		return sgFailf("staging entries %v -> %v: a refused broadcast must not touch the store",
			pendingBefore, got)
	}
	if e.isCard() {
		if _, phase, ok := peekPending(fx.bots[i].pendingBc, app.ID, requestID); !ok || phase != phaseOpen {
			return sgFailf("staged entry %q after the refusal = (phase=%d, present=%v), want still open: "+
				"a refused card action must not consume or claim it", requestID, phase, ok)
		}
	}
	if msg := p17CheckRejectLog(logs, app, e, wantReason); msg != "" {
		return msg
	}
	// No other App's long-lived identity may surface in the text. App_IDs are
	// excluded on purpose: they may be a single byte, so the exact-equality check
	// above is what rules them out (requirement 15.26).
	for j := range fx.apps {
		if j == i {
			continue
		}
		testutil.AssertNoSecretSubstring(t, res.Text, fx.secretsOf(s, j)...)
	}
	return ""
}

// p17CheckAuthorized asserts what an AUTHORIZED non-confirm flow must do: the
// command and menu entries stage exactly one new open entry carrying the message
// server-side and answer with a confirmation card without creating a job or
// sending anything; the cancel entry discards the staged entry and says so. The
// flow leaves the store as it found it, so the store is empty per App by the time
// the broadcast phase runs.
func p17CheckAuthorized(t *testing.T, logs *testutil.LogBuffer, fx *p17Fixture,
	i int, e p17Entry, res p17Result, requestID, body string,
	pendingBefore []string, jobsBefore int, cov *p17Coverage) string {

	t.Helper()
	app := fx.apps[i]
	b := fx.bots[i]
	cov.authorized++

	if msg := p17CheckNoRejectLog(logs, "an authorized flow"); msg != "" {
		return msg
	}
	if got := fx.jobRows(t); got != jobsBefore {
		return sgFailf("broadcast_job rows %d -> %d: no job may be created before the confirm",
			jobsBefore, got)
	}

	switch e {
	case p17EntryCommand, p17EntryMenu:
		// Exactly one NEW staged entry, holding the message server-side (the card
		// carries only the request_id — requirement 13.1 / 17.2).
		staged := p17PendingIDs(b.pendingBc, app.ID)
		if len(staged) != len(pendingBefore)+1 {
			return sgFailf("staging entries %v -> %v, want exactly one more", pendingBefore, staged)
		}
		fresh := p17NewIDs(pendingBefore, staged)
		if len(fresh) != 1 {
			return sgFailf("staged ids %v are not the previous ids %v plus exactly one new id",
				staged, pendingBefore)
		}
		msg, phase, ok := peekPending(b.pendingBc, app.ID, fresh[0])
		if !ok || phase != phaseOpen || msg != body {
			return sgFailf("staged entry %q = (message=%q, phase=%d, present=%v), want the message %q, open",
				fresh[0], msg, phase, ok, body)
		}
		// Clean up so the broadcast phase starts from an empty per-App store.
		b.pendingBc.consume(app.ID, fresh[0])

	default: // p17EntryCancel
		if want := i18n.T("dismiss_cancelled", p17Lang); res.Text != want {
			return sgFailf("cancel toast = %q, want %q", res.Text, want)
		}
		if _, _, ok := peekPending(b.pendingBc, app.ID, requestID); ok {
			return sgFailf("staged entry %q survived an authorized cancel", requestID)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// ② execution scope, counts and idempotency
// ---------------------------------------------------------------------------

// p17RunBroadcast asserts the POSITIVE side of the property for App i, end to
// end through the production entries: the administrator's /send_all stages a
// server-generated request_id, the confirm card starts the broadcast, and the
// broadcast reaches exactly this App's deduplicated recipients in ascending byte
// order using only this App's Sender. Then it replays the same confirm — and
// finally a cancel — and asserts nothing more is sent and no row changes
// (requirements 10.3, 10.4, 10.5, 10.9, 10.12).
func p17RunBroadcast(ctx context.Context, t *testing.T, logs *testutil.LogBuffer,
	fx *p17Fixture, s p17Scenario, i int, cov *p17Coverage) string {

	t.Helper()
	app := fx.apps[i]
	b := fx.bots[i]
	admin := app.AdminOpenID

	// --- the command entry stages a SERVER-generated request_id ---------------
	stageMark := fx.recs[i].len()
	jobsBefore := fx.jobRows(t)
	body := fmt.Sprintf("%s run %s %d", p17MsgPrefix, s.Token, i)
	if oc, err := b.runCommand(ctx, admin, p17Lang, parseCommand("/send_all "+body)); oc != dedup.Committed || err != nil {
		return sgFailf("app %q admin /send_all: outcome=%v err=%v, want Committed with a nil error",
			app.ID, oc, err)
	}
	staged := p17PendingIDs(b.pendingBc, app.ID)
	if len(staged) != 1 {
		return sgFailf("app %q staged %v after /send_all, want exactly one entry", app.ID, staged)
	}
	requestID := staged[0]
	if msg, phase, ok := peekPending(b.pendingBc, app.ID, requestID); !ok || phase != phaseOpen || msg != body {
		return sgFailf("app %q staged entry %q = (message=%q, phase=%d, present=%v), want %q open",
			app.ID, requestID, msg, phase, ok, body)
	}
	if got := fx.jobRows(t); got != jobsBefore {
		return sgFailf("app %q broadcast_job rows %d -> %d after staging: the job is created by the confirm",
			app.ID, jobsBefore, got)
	}
	if fan := p17FanOut(fx.recs[i].since(stageMark), body); len(fan) != 0 {
		return sgFailf("app %q broadcast to %v before the confirm", app.ID, fan)
	}

	// --- the confirm entry starts it ------------------------------------------
	marks := fx.marks()
	logs.Reset()
	res := fx.runEntry(ctx, i, p17EntryConfirm, admin, body, requestID, marks[i])
	cov.flows++
	cov.entries[p17EntryConfirm]++
	cov.operators[p17OpOwnAdmin]++
	cov.authorized++
	cov.broadcasts++
	if res.Outcome != dedup.Committed || res.Err != nil {
		return sgFailf("app %q admin confirm: outcome=%v err=%v, want Committed with a nil error",
			app.ID, res.Outcome, res.Err)
	}
	if want := i18n.T("broadcast_accepted", p17Lang); res.Text != want {
		return sgFailf("app %q acceptance receipt = %q, want %q", app.ID, res.Text, want)
	}
	if msg := p17CheckNoRejectLog(logs, "an authorized confirm"); msg != "" {
		return msg
	}
	if got, want := fx.jobRows(t), jobsBefore+1; got != want {
		return sgFailf("app %q broadcast_job rows = %d after the confirm, want %d", app.ID, got, want)
	}

	// The worker's terminal exit is the point at which every observable effect of
	// this broadcast has landed, so waiting for it makes the assertions below
	// deterministic rather than racy.
	result, msg := p17WaitTerminal(fx, i, requestID)
	if msg != "" {
		return msg
	}
	if msg := p17CheckExecution(fx, s, i, requestID, body, result, marks, cov); msg != "" {
		return msg
	}

	// --- replays: same (App_ID, request_id), nothing more is sent -------------
	for r := 0; r < s.Replays; r++ {
		replayMarks := fx.marks()
		jobs := fx.jobRows(t)
		rep := fx.runEntry(ctx, i, p17EntryConfirm, admin, body, requestID, replayMarks[i])
		cov.replays++
		if rep.Outcome != dedup.Committed || rep.Err != nil {
			return sgFailf("app %q replay %d: outcome=%v err=%v, want Committed with a nil error",
				app.ID, r+1, rep.Outcome, rep.Err)
		}
		// Requirement 10.9: the idempotent-replay receipt names the request_id it
		// replays. A substring check is sound here — a request_id is an unguessable
		// 128-bit token, not a one-byte identifier.
		if !strings.Contains(rep.Text, requestID) {
			return sgFailf("app %q replay %d receipt %q does not name request_id %q",
				app.ID, r+1, rep.Text, requestID)
		}
		if !strings.Contains(rep.Text, result.Status) {
			return sgFailf("app %q replay %d receipt %q does not carry the persisted status %q",
				app.ID, r+1, rep.Text, result.Status)
		}
		for j, rec := range fx.recs {
			if fan := p17FanOut(rec.since(replayMarks[j]), body); len(fan) != 0 {
				return sgFailf("app %q replay %d re-sent the broadcast to %v via app %q's Sender",
					app.ID, r+1, fan, fx.apps[j].ID)
			}
		}
		if got := fx.jobRows(t); got != jobs {
			return sgFailf("app %q replay %d changed broadcast_job rows %d -> %d", app.ID, r+1, jobs, got)
		}
		again, err := fx.io.GetBroadcast(app.ID, requestID)
		if err != nil {
			return sgFailf("app %q replay %d GetBroadcast: %v", app.ID, r+1, err)
		}
		if again != result {
			return sgFailf("app %q replay %d changed the persisted job %+v -> %+v", app.ID, r+1, result, again)
		}
	}

	// A cancel of the very same key after the terminal state must not claim a
	// cancel happened, must send nothing and must not touch the row.
	cancelMarks := fx.marks()
	jobs := fx.jobRows(t)
	can := fx.runEntry(ctx, i, p17EntryCancel, admin, body, requestID, cancelMarks[i])
	cov.flows++
	cov.entries[p17EntryCancel]++
	cov.operators[p17OpOwnAdmin]++
	if can.Outcome != dedup.Committed || can.Err != nil {
		return sgFailf("app %q post-terminal cancel: outcome=%v err=%v", app.ID, can.Outcome, can.Err)
	}
	if want := i18n.T("broadcast_expired", p17Lang); can.Text != want {
		return sgFailf("app %q post-terminal cancel toast = %q, want %q", app.ID, can.Text, want)
	}
	for j, rec := range fx.recs {
		if fan := p17FanOut(rec.since(cancelMarks[j]), body); len(fan) != 0 {
			return sgFailf("app %q post-terminal cancel sent the broadcast to %v via app %q's Sender",
				app.ID, fan, fx.apps[j].ID)
		}
	}
	if got := fx.jobRows(t); got != jobs {
		return sgFailf("app %q post-terminal cancel changed broadcast_job rows %d -> %d", app.ID, jobs, got)
	}
	return ""
}

// p17CheckExecution asserts the recipient scope, the ordering, the persisted
// counts and the Sender isolation of ONE executed broadcast (requirements 10.3,
// 10.5, 10.9, 10.12).
func p17CheckExecution(fx *p17Fixture, s p17Scenario, i int, requestID, body string,
	result db.BroadcastResult, marks []int, cov *p17Coverage) string {

	app := fx.apps[i]
	want := fx.recipients[i]

	// (a) the fan-out is exactly this App's deduplicated recipient set, in
	// strictly ascending byte order, each recipient messaged once.
	got := p17FanOut(fx.recs[i].since(marks[i]), body)
	if !p17SameSequence(got, want) {
		return sgFailf("app %q broadcast fan-out = %v, want exactly its own deduplicated recipients "+
			"in ascending byte order %v", app.ID, got, want)
	}
	for k := 1; k < len(got); k++ {
		if got[k-1] >= got[k] {
			return sgFailf("app %q fan-out %v is not strictly ascending at index %d", app.ID, got, k)
		}
	}
	// (b) no other App's Sender took part in this broadcast at all.
	for j, rec := range fx.recs {
		if j == i {
			continue
		}
		if rec.len() != marks[j] {
			return sgFailf("app %q Sender was called %d time(s) during app %q's broadcast",
				fx.apps[j].ID, rec.len()-marks[j], app.ID)
		}
	}
	// (c) the persisted totals: the recipient count is the set size, the counts
	// match the injected failure distribution, and delivered + failed never
	// exceeds the total (requirement 10.9).
	failed := 0
	for _, uid := range want {
		if fx.failing[i][uid] {
			failed++
		}
	}
	cov.failedSends += failed
	if result.Status != db.BroadcastStatusDone {
		return sgFailf("app %q broadcast status = %q, want %q", app.ID, result.Status, db.BroadcastStatusDone)
	}
	if result.Total != len(want) {
		return sgFailf("app %q persisted recipient total = %d, want the set size %d",
			app.ID, result.Total, len(want))
	}
	if result.Failed != failed || result.Sent != len(want)-failed {
		return sgFailf("app %q persisted counts sent=%d failed=%d, want sent=%d failed=%d "+
			"from the injected failure set", app.ID, result.Sent, result.Failed, len(want)-failed, failed)
	}
	if result.Sent+result.Failed > result.Total {
		return sgFailf("app %q persisted sent=%d + failed=%d exceeds total=%d",
			app.ID, result.Sent, result.Failed, result.Total)
	}
	if result.AppID != app.ID || result.RequestID != requestID {
		return sgFailf("app %q persisted job identity = (%q,%q), want (%q,%q)",
			app.ID, result.AppID, result.RequestID, app.ID, requestID)
	}
	// (d) requirement 10.12: an empty recipient set calls the Sender not at all
	// for fan-out and still lands on `done` with three zero counts.
	if len(want) == 0 && (result.Total != 0 || result.Sent != 0 || result.Failed != 0) {
		return sgFailf("app %q empty recipient set persisted total=%d sent=%d failed=%d, want all zero",
			app.ID, result.Total, result.Sent, result.Failed)
	}
	return ""
}

// ---------------------------------------------------------------------------
// ③ one request_id, two App_IDs
// ---------------------------------------------------------------------------

// p17RunSharedRequestID stages the SAME request_id under two different App_IDs
// and confirms both, asserting they become two independent jobs: two rows, each
// with its OWN recipient set, counts and identity, and neither confirm replaying
// the other's job (requirement 10.4).
//
// The entry is staged directly here rather than through /send_all: production
// request_ids are unguessable 128-bit tokens, so a collision across Apps cannot be
// produced from the outside, while the claim itself is about the database key.
func p17RunSharedRequestID(ctx context.Context, t *testing.T, fx *p17Fixture,
	s p17Scenario, cov *p17Coverage) string {

	t.Helper()
	var admins []int
	for i := range fx.apps {
		if fx.apps[i].HasAdmin() {
			admins = append(admins, i)
		}
	}
	if len(admins) < 2 {
		cov.skippedShared++
		return ""
	}
	cov.sharedIDPairs++

	requestID := "bc-p17-shared-" + s.Token
	jobsBefore := fx.jobRows(t)
	results := make(map[int]db.BroadcastResult, 2)

	for _, i := range admins[:2] {
		app := fx.apps[i]
		b := fx.bots[i]
		body := fmt.Sprintf("%s shared %s %d", p17MsgPrefix, s.Token, i)
		mustPut(t, b.pendingBc, app.ID, requestID, body)

		marks := fx.marks()
		res := fx.runEntry(ctx, i, p17EntryConfirm, app.AdminOpenID, body, requestID, marks[i])
		cov.broadcasts++
		if res.Outcome != dedup.Committed || res.Err != nil {
			return sgFailf("app %q shared-request_id confirm: outcome=%v err=%v", app.ID, res.Outcome, res.Err)
		}
		if want := i18n.T("broadcast_accepted", p17Lang); res.Text != want {
			return sgFailf("app %q shared-request_id receipt = %q, want %q (a fresh job, not a replay "+
				"of the other App's job)", app.ID, res.Text, want)
		}
		result, msg := p17WaitTerminal(fx, i, requestID)
		if msg != "" {
			return msg
		}
		if msg := p17CheckExecution(fx, s, i, requestID, body, result, marks, cov); msg != "" {
			return msg
		}
		results[i] = result
	}

	// Two rows, not one: the same request_id under two App_IDs is two jobs.
	if got, want := fx.jobRows(t), jobsBefore+2; got != want {
		return sgFailf("broadcast_job rows = %d after confirming request_id %q under two App_IDs, want %d",
			got, requestID, want)
	}
	a, bIdx := admins[0], admins[1]
	if results[a].AppID == results[bIdx].AppID {
		return sgFailf("both shared-request_id jobs report app_id=%q", results[a].AppID)
	}
	// Each job still reports ITS OWN recipient total after the other App ran the
	// same request_id, so neither overwrote nor read the other.
	for _, i := range admins[:2] {
		again, err := fx.io.GetBroadcast(fx.apps[i].ID, requestID)
		if err != nil {
			return sgFailf("app %q shared-request_id GetBroadcast: %v", fx.apps[i].ID, err)
		}
		if again != results[i] {
			return sgFailf("app %q shared-request_id job changed %+v -> %+v after the other App ran it",
				fx.apps[i].ID, results[i], again)
		}
		if again.Total != len(fx.recipients[i]) {
			return sgFailf("app %q shared-request_id total = %d, want its own set size %d",
				fx.apps[i].ID, again.Total, len(fx.recipients[i]))
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Assertion helpers
// ---------------------------------------------------------------------------

// p17WaitTerminal polls the PERSISTED job until it reaches a terminal state and
// its staging entry has been released, then returns the persisted result. The
// staging release is the LAST step of a worker's terminal exit, so once it has
// happened every observable effect of that broadcast has landed.
func p17WaitTerminal(fx *p17Fixture, i int, requestID string) (db.BroadcastResult, string) {
	app := fx.apps[i]
	deadline := time.Now().Add(p17WaitTimeout)
	var last db.BroadcastResult
	var lastErr error
	for time.Now().Before(deadline) {
		result, err := fx.io.GetBroadcast(app.ID, requestID)
		last, lastErr = result, err
		terminal := err == nil && (result.Status == db.BroadcastStatusDone ||
			result.Status == db.BroadcastStatusFailed ||
			result.Status == db.BroadcastStatusInterrupted)
		if terminal {
			if _, _, staged := peekPending(fx.bots[i].pendingBc, app.ID, requestID); !staged {
				return result, ""
			}
		}
		time.Sleep(p17PollInterval)
	}
	return last, sgFailf("app %q broadcast %q did not reach a released terminal state within %v "+
		"(last status=%q err=%v)", app.ID, requestID, p17WaitTimeout, last.Status, lastErr)
}

// p17CheckRejectLog asserts the captured output carries exactly ONE line with a
// `reject` field and that its parsed fields EQUAL the receiving App's identity,
// the entry's event type and the expected reason (requirements 14.5, 15.26).
func p17CheckRejectLog(logs *testutil.LogBuffer, app config.App, e p17Entry, wantReason string) string {
	var hits []string
	lines := logs.Lines()
	for _, line := range lines {
		if _, ok := testutil.ParseLogFields(line)["reject"]; ok {
			hits = append(hits, line)
		}
	}
	if len(hits) != 1 {
		return sgFailf("produced %d log lines carrying a reject field, want exactly 1; captured %q",
			len(hits), lines)
	}
	fields := testutil.ParseLogFields(hits[0])
	if got := len(testutil.ParseLogFieldsMulti(hits[0])["app"]); got != 1 {
		return sgFailf("refusal line %q parses out %d app fields, want exactly 1", hits[0], got)
	}
	for _, check := range []struct{ key, want string }{
		{"reject", wantReason},
		{"app", app.ID},
		{"app_name", app.Name},
		{"event_type", e.eventType()},
	} {
		if got := fields[check.key]; got != check.want {
			return sgFailf("refusal line %q has %s=%q, want %q", hits[0], check.key, got, check.want)
		}
	}
	return ""
}

// p17CheckNoRejectLog asserts nothing in the captured output claims a refusal.
func p17CheckNoRejectLog(logs *testutil.LogBuffer, what string) string {
	for _, line := range logs.Lines() {
		if reason := testutil.ParseLogFields(line)["reject"]; reason != "" {
			return sgFailf("%s logged a refusal (reject=%s): %q", what, reason, line)
		}
	}
	return ""
}

// p17PendingIDs returns the staged request_ids of ONE App_ID, sorted, so a
// before/after comparison is order-independent.
func p17PendingIDs(s *pendingBroadcastStore, appID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.m {
		if k.appID == appID {
			out = append(out, k.requestID)
		}
	}
	sort.Strings(out)
	return out
}

// p17SameIDs reports whether two sorted id lists are equal.
func p17SameIDs(a, b []string) bool { return p17SameSequence(a, b) }

// p17SameSequence reports whether two string sequences are element-wise equal.
func p17SameSequence(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// p17NewIDs returns the ids present in after but not in before.
func p17NewIDs(before, after []string) []string {
	old := p17Set(before)
	var out []string
	for _, id := range after {
		if !old[id] {
			out = append(out, id)
		}
	}
	return out
}
