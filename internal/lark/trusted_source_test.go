package lark

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/testutil"
)

// This file owns Property 13 — "attribution trusts only the connection and the
// operator".
//
// The claim, in one sentence: for every attribution-sensitive operation, the
// (App_ID, open_id) pair the write or the delete lands on is EXACTLY
// (App_ID of the App owning the connection that delivered the event, open_id of
// that event's operator), and no value injected into the card `value`, the card
// `form_value` or the menu `event_key` can move it, widen it or narrow it.
//
// One property run asserts five claims per operation, on every sample:
//
//	(a) ATTRIBUTION OF EVERY ROW TOUCHED. Every row that appears or disappears in
//	    the seven tables carries app_id == the receiving connection's App_ID and
//	    lark_id == the event operator's open_id (requirements 6.1, 6.2, 7.1, 9.2,
//	    12.6, 12.7).
//	(b) THE INJECTED VALUE CHANGES NOTHING. The set of rows written and the set of
//	    rows deleted are EQUAL to the set the trusted attribution alone predicts —
//	    not merely "correctly attributed", but the very same set, for every one of
//	    the five injected values at every subset of the three injection sites.
//	(c) A CROSS-KEY TARGET IS NOT REACHED. When the operation's own parameter names
//	    an object owned by the OTHER open_id of the same App, or by the SAME open_id
//	    under the other App — while the payload injects exactly that identity —
//	    nothing at all is written or deleted (requirements 7.1, 7.6, 12.6).
//	(d) BROADCAST OWNERSHIP. A confirm creates the job under the receiving App's
//	    App_ID with the message staged under THAT App, and a cancel discards the
//	    entry of THAT App only — while an entry staged under the SAME request_id in
//	    the other App is left untouched, even though the callback value claims the
//	    other App's App_ID and the other App's administrator open_id (requirements
//	    10.1, 12.7).
//	(e) NO FOREIGN SENDER, NO FOREIGN LOG IDENTITY. The other App's Sender is never
//	    called, and a refusal names the receiving App in its log line — never the
//	    injected App_ID — while neither that line nor anything else logged for the
//	    step carries an 8-byte window of either App's app_secret,
//	    verification_token, encrypt_key or upload_token (requirements 2.28, 14.4).
//
// How the world is built: a sample is a TWO-App deployment wired the way the
// Bot_Manager wires it — one open Startup_Gate, one dedup cache and one
// pending-broadcast store shared by both Bots, one real migrated database, one IO
// with a complete App_Registry, everything else per App. Two Apps and two open_ids
// are the minimum that can express the property: the adversarial values injected
// into the payload are the OTHER App's App_ID and the OTHER user's open_id, which
// only exist when a second App and a second user do.
//
// Events travel through the PRODUCTION wrappers (wrapEvent / wrapCardEvent, i.e.
// both gates plus the dedup guard plus the payload identity check) into the
// production handlers (onMessage / onBotMenu / onCardAction), so the whole path
// from an SDK frame to a committed row is what is under test — not a handler
// called with hand-picked arguments.
//
// The judgement is a DIFF of the seven tables read through an independent
// observation pool: the test never asks the code under test what it did. The
// projection keeps each row's attribution columns (app_id, lark_id) plus its
// identifying payload and deliberately drops broadcast_job's status and counters,
// which a worker goroutine keeps updating after the handler returned; the
// attribution key (app_id, request_id) and the staged message are what this
// property is about, and both are written once, synchronously.
//
// Log judgements parse `key=value` fields and compare for EQUALITY
// (testutil.ParseLogFields), never with strings.Contains: a valid App_ID may be a
// single byte and two App_IDs may be prefixes of one another (GenAppIDPair draws
// exactly such pairs), so a substring judgement would match inside the other
// identifier and pass while the code is wrong.
//
// The event kinds, the string draw and the failure formatter are reused from
// startup_gate_test.go (sgEventKind, sgDrawString, sgFailf) and the event builders
// from dispatch_test.go (p2pMessage, botMenu, cardAction): this property dispatches
// the same three subscribed events over the same App shapes, so one definition
// stays authoritative.

// ---------------------------------------------------------------------------
// Bounds, pools and fixed values
// ---------------------------------------------------------------------------

const (
	// p13MinSteps / p13MaxSteps bound how many operations one sample performs. A
	// sequence (rather than a single operation per sample) amortizes the cost of
	// building a real migrated database and lets a later operation act on state an
	// earlier one produced.
	p13MinSteps = 1
	p13MaxSteps = 6

	// p13MinSuccessfulTests is the number of samples the property must survive.
	p13MinSuccessfulTests = 100

	// p13Apps is the App count of every sample: two is the minimum that can
	// express "the other App's App_ID", and a third adds no new shape.
	p13Apps = 2

	// p13LongLen is the length of the "over-long" injected value. It is far beyond
	// every field cap in the system (App_ID is at most 64 bytes, a domain 253), so
	// a length-based code path — truncating, or rejecting the whole frame — would
	// show up as a changed write set.
	p13LongLen = 4096

	// p13RandomCharset / p13RandomLen shape the "arbitrary string" injected value.
	p13RandomCharset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.@ "
	p13RandomLen     = 24

	// p13FallbackOpenID is used only if the tiny shared open_id pool happens to
	// yield one distinct value in a whole draw, which would leave the property
	// without a second user to attack.
	p13FallbackOpenID = "ou_p13fallback0000000000000000000"
)

// p13AttributionKeys are the payload keys the injection writes. Every one of them
// is a plausible name for an attribution field, and NONE of them is a field of
// cardValue — that absence is the structural reason a forged value cannot
// reassign ownership (cards.go's doc comment on cardValue), and injecting all of
// them at once is how this property observes the absence from the outside.
//
// The operation's OWN parameters (action, domain, target, lang, category,
// request_id, page) are deliberately not in this list: overwriting those would
// change WHICH operation runs, which is a different claim.
var p13AttributionKeys = []string{
	"app_id", "open_id", "user_id", "operator_id",
	"lark_app_id", "owner_open_id", "sender_open_id", "user_key",
}

// ---------------------------------------------------------------------------
// Scenario vocabulary
// ---------------------------------------------------------------------------

// p13Op is one of the seven attribution-sensitive operation classes of
// requirement 6.1 / 7.1 / 9.2 / 10.1. "Add or remove a block entry" is one class
// with two directions, which are two distinct operations here because they write
// in opposite directions and therefore need different expectations.
type p13Op int

const (
	p13OpBind             p13Op = iota // ① bind a custom domain
	p13OpUnbind                        // ② unbind a domain
	p13OpQuickStart                    // ③ quick start (allocate the default domain)
	p13OpBlockAdd                      // ④a add a block entry
	p13OpBlockRemove                   // ④b remove a block entry
	p13OpSetLang                       // ⑤ set the language preference
	p13OpBroadcastConfirm              // ⑥ confirm an administrator broadcast
	p13OpBroadcastCancel               // ⑦ cancel an administrator broadcast
)

// p13Ops is the iteration / draw order of the operations.
var p13Ops = []p13Op{
	p13OpBind, p13OpUnbind, p13OpQuickStart, p13OpBlockAdd,
	p13OpBlockRemove, p13OpSetLang, p13OpBroadcastConfirm, p13OpBroadcastCancel,
}

func (o p13Op) String() string {
	switch o {
	case p13OpBind:
		return "bind"
	case p13OpUnbind:
		return "unbind"
	case p13OpQuickStart:
		return "quick-start"
	case p13OpBlockAdd:
		return "block-add"
	case p13OpBlockRemove:
		return "block-remove"
	case p13OpSetLang:
		return "set-lang"
	case p13OpBroadcastConfirm:
		return "broadcast-confirm"
	default:
		return "broadcast-cancel"
	}
}

// p13OpKinds lists the event kinds each operation is REACHABLE from. The mapping
// is a fact about the production routing, not a simplification: there is no
// /block text command and no bind menu entry, and the broadcast confirm / cancel
// exist only as card callbacks. Drawing the kind from this set is what keeps the
// generator inside the reachable input space instead of spending samples on
// combinations the dispatcher cannot produce.
var p13OpKinds = map[p13Op][]sgEventKind{
	p13OpBind:             {sgKindMessage, sgKindCard},
	p13OpUnbind:           {sgKindMessage, sgKindCard},
	p13OpQuickStart:       {sgKindMenu, sgKindCard},
	p13OpBlockAdd:         {sgKindCard},
	p13OpBlockRemove:      {sgKindMessage, sgKindCard},
	p13OpSetLang:          {sgKindMessage, sgKindCard},
	p13OpBroadcastConfirm: {sgKindCard},
	p13OpBroadcastCancel:  {sgKindCard},
}

// Injection sites, as a bitmask so a sample can inject into ANY SUBSET of the
// three (including all of them and none of them). Only the sites an event kind
// actually has can be injected into: a message event carries none of the three,
// which is itself part of the claim — the text command path has no payload field
// that could name an App or a user.
const (
	p13SiteValue     = 1 << iota // the card callback's action.value
	p13SiteFormValue             // the card callback's action.form_value
	p13SiteEventKey              // the bot menu's event_key
	p13SiteCount     = 3         // number of sites, i.e. 1<<3 subsets
)

// p13Inject names the five injected values of the generator.
type p13Inject int

const (
	p13InjOtherAppID  p13Inject = iota // the other App's App_ID
	p13InjOtherOpenID                  // the other user's open_id (also the other App's admin)
	p13InjRandom                       // an arbitrary string
	p13InjEmpty                        // the empty string
	p13InjLong                         // an over-long string
)

func (v p13Inject) String() string {
	switch v {
	case p13InjOtherAppID:
		return "other-app-id"
	case p13InjOtherOpenID:
		return "other-open-id"
	case p13InjRandom:
		return "random"
	case p13InjEmpty:
		return "empty"
	default:
		return "over-long"
	}
}

// p13Victim selects WHO owns the object the operation's own parameter names. It
// is the sharp end of the property: with a foreign owner AND a payload that
// injects exactly that owner's identity, a payload-sourced attribution would
// delete or overwrite that owner's row.
type p13Victim int

const (
	p13VictimNone p13Victim = iota // the operator's own object in this App
	p13VictimUser                  // the OTHER open_id's object, same App
	p13VictimApp                   // the SAME open_id's object, OTHER App
)

func (v p13Victim) String() string {
	switch v {
	case p13VictimNone:
		return "own"
	case p13VictimUser:
		return "other-user"
	default:
		return "other-app"
	}
}

// p13BlockCat describes one block-list category: its table, the card action that
// ADDS an entry (empty for receiver, which has no add action), the card action
// and text command that REMOVE one, and how to build / seed a target.
type p13BlockCat struct {
	name      string
	table     string
	addAction string
	unblock   string
	command   string
	target    func(uniq string) string
	insert    func(ctx context.Context, d *db.DB, appID, larkID, target string) error
}

var p13BlockCats = []p13BlockCat{
	{
		name: "sender", table: "block_sender",
		addAction: actionBlockSender, unblock: actionUnblockSender, command: cmdUnblockSender,
		target: func(uniq string) string { return "spam" + uniq + "@p13.test" },
		insert: func(ctx context.Context, d *db.DB, appID, larkID, target string) error {
			return d.InsertBlockSender(ctx, appID, larkID, target)
		},
	},
	{
		name: "domain", table: "block_domain",
		addAction: actionBlockDomain, unblock: actionUnblockDomain, command: cmdUnblockDomain,
		target: func(uniq string) string { return "bad" + uniq + ".p13.test" },
		insert: func(ctx context.Context, d *db.DB, appID, larkID, target string) error {
			return d.InsertBlockDomain(ctx, appID, larkID, target)
		},
	},
	{
		// The receiver category has no ADD action (a receiver is blocked from the
		// mail card, not from a menu), so it is drawn only for the remove direction.
		name: "receiver", table: "block_receiver",
		addAction: "", unblock: actionUnblockReceiver, command: cmdUnblockReceiver,
		target: func(uniq string) string { return "rcpt" + uniq + "@p13.test" },
		insert: func(ctx context.Context, d *db.DB, appID, larkID, target string) error {
			return d.InsertBlockReceiver(ctx, appID, larkID, target)
		},
	},
}

// p13Step is one operation of a sample: which operation, through which event
// kind, on which App's connection, by which of the two users, against whose
// object, with which value injected into which subset of the sites.
type p13Step struct {
	Op       p13Op
	Kind     sgEventKind
	Recv     int // index of the App whose connection delivers the event
	Operator int // index into the scenario's open_id pair
	Victim   p13Victim
	Sites    int // bitmask of p13Site*
	Inject   p13Inject
	BlockCat int    // index into p13BlockCats
	Lang     string // the set-lang argument
}

// p13Scenario is one sample: the two Apps, the two users, and the operation
// sequence over them, plus each App's four credential samples (Credentials[i]
// belongs to AppIDs[i], in rejCredentialFields order).
type p13Scenario struct {
	AppIDs      [p13Apps]string
	OpenIDs     [p13Apps]string
	Steps       []p13Step
	Credentials [p13Apps][4]string
}

// ---------------------------------------------------------------------------
// Row projection and snapshots
// ---------------------------------------------------------------------------

// p13Row is one projected database row: the table it lives in, its attribution
// columns, and the identifying rest. It is what the property compares, and the
// projection is chosen so that the attribution is always explicit.
//
// LarkID is empty for broadcast_job, which has no user column: a broadcast is
// attributed to an App only (requirement 10.1), and its user dimension is the
// administrator identity checked before the job is created.
type p13Row struct {
	Table  string
	AppID  string
	LarkID string
	Value  string
}

// key is the identity of a projected row inside a snapshot.
func (r p13Row) key() string {
	return strings.Join([]string{r.Table, r.AppID, r.LarkID, r.Value}, "\x1f")
}

// String renders a row for a failure message with every part visible, so a
// mis-attributed row can be read off the message without re-running anything.
func (r p13Row) String() string {
	return fmt.Sprintf("%s{app_id=%q lark_id=%q value=%q}", r.Table, r.AppID, r.LarkID, r.Value)
}

// p13Projections is the projection of each of the seven tables of requirement
// 5.4 into (app_id, lark_id, identifying value).
//
// broadcast_job deliberately projects only (app_id, request_id, message): its
// status and counters are rewritten by a worker goroutine AFTER the handler
// returned, so including them would make the diff depend on goroutine timing,
// while (app_id, request_id) is the attribution key this property is about and
// the message proves WHICH App's staged entry was consumed. Both are written
// once, synchronously, by the job creation inside the handler.
var p13Projections = []struct {
	table string
	query string
}{
	{"domain_user", `SELECT app_id, lark_id, domain FROM domain_user`},
	{"default_domain", `SELECT app_id, lark_id, domain FROM default_domain`},
	{"block_sender", `SELECT app_id, lark_id, target FROM block_sender`},
	{"block_domain", `SELECT app_id, lark_id, target FROM block_domain`},
	{"block_receiver", `SELECT app_id, lark_id, target FROM block_receiver`},
	{"user_settings", `SELECT app_id, lark_id, lang || '/' || lang_source FROM user_settings`},
	{"broadcast_job", `SELECT app_id, '', request_id || '|' || message FROM broadcast_job`},
}

// p13Snapshot reads every projected row through the INDEPENDENT observation pool,
// so the pre/post comparison never goes through a path the code under test could
// influence.
func p13Snapshot(t *testing.T, raw *sql.DB) map[string]p13Row {
	t.Helper()
	ctx := context.Background()
	out := make(map[string]p13Row)
	for _, p := range p13Projections {
		rows, err := raw.QueryContext(ctx, p.query)
		if err != nil {
			t.Fatalf("p13: query %s: %v", p.table, err)
		}
		for rows.Next() {
			r := p13Row{Table: p.table}
			if err := rows.Scan(&r.AppID, &r.LarkID, &r.Value); err != nil {
				rows.Close()
				t.Fatalf("p13: scan %s: %v", p.table, err)
			}
			out[r.key()] = r
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatalf("p13: iterate %s: %v", p.table, err)
		}
	}
	return out
}

// p13Diff returns the rows added and the rows removed between two snapshots,
// sorted by key so a failure message is reproducible.
func p13Diff(pre, post map[string]p13Row) (added, removed []p13Row) {
	for k, r := range post {
		if _, ok := pre[k]; !ok {
			added = append(added, r)
		}
	}
	for k, r := range pre {
		if _, ok := post[k]; !ok {
			removed = append(removed, r)
		}
	}
	sort.Slice(added, func(i, j int) bool { return added[i].key() < added[j].key() })
	sort.Slice(removed, func(i, j int) bool { return removed[i].key() < removed[j].key() })
	return added, removed
}

// p13Find returns the projected value of the single row of table owned by
// (appID, larkID). It is used only on user_settings and default_domain, whose
// primary key is exactly (app_id, lark_id), so at most one row can match.
func p13Find(snap map[string]p13Row, table, appID, larkID string) (string, bool) {
	for _, r := range snap {
		if r.Table == table && r.AppID == appID && r.LarkID == larkID {
			return r.Value, true
		}
	}
	return "", false
}

// p13Rows renders a row list for a failure message.
func p13Rows(rows []p13Row) string {
	if len(rows) == 0 {
		return "[]"
	}
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, r.String())
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// p13SameRows reports whether two row lists are the same multiset.
func p13SameRows(want, got []p13Row) bool {
	if len(want) != len(got) {
		return false
	}
	counts := make(map[string]int, len(want))
	for _, r := range want {
		counts[r.key()]++
	}
	for _, r := range got {
		counts[r.key()]--
		if counts[r.key()] < 0 {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// p13Releaser mirrors lark.Manager's BroadcastFinalizer: the staging entry of an
// accepted (App_ID, request_id) is released exactly once, by its worker's exit
// (requirements 10.14, 10.18). Without it an accepted broadcast would hold its
// App's capacity forever and the fixture would diverge from production.
type p13Releaser struct{ store *pendingBroadcastStore }

func (r p13Releaser) BroadcastFinalized(appID, requestID, _ string) {
	r.store.consume(appID, requestID)
}

// p13Fixture is one sample's deployment: the loaded two-App configuration, the
// migrated database, an independent observation pool, the IO with a complete
// App_Registry, one Bot per App over ONE open Startup_Gate and ONE shared dedup
// cache / pending-broadcast store, and a recording Sender per App.
type p13Fixture struct {
	cfg     *config.Config
	d       *db.DB
	raw     *sql.DB
	io      *appio.IO
	cache   *dedup.Cache
	pending *pendingBroadcastStore
	apps    []config.App
	bots    []*Bot
	recs    []*recordedSends
	openIDs [p13Apps]string
	creds   [p13Apps][4]string // creds[i] are App i's four credential samples
	secrets []string           // every App's credentials, for the window judgement
}

// newP13Fixture builds one sample's world in the production startup order:
// config -> DB -> migrate -> IO -> SetContexts -> Init -> construct every Bot ->
// register every App's runtime. The registry is complete before the first event
// is dispatched, mirroring requirement 9.5, and the Startup_Gate is already OPEN:
// this property is about attribution, so nothing must be refused by a gate.
//
// App i's admin_open_id is openIDs[i]. That pairing is what makes the injected
// "other open_id" a genuine cross-App administrator identity: it really is an
// administrator — just of the other App — so a broadcast that accepted it would
// be accepting an identity resolved from the payload instead of from the
// connection (requirements 10.1, 10.2).
func newP13Fixture(t *testing.T, appIDs [p13Apps]string, openIDs [p13Apps]string,
	creds [p13Apps][4]string) *p13Fixture {
	t.Helper()
	ctx := context.Background()

	dataDir := filepath.ToSlash(t.TempDir())
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(p13ConfigJSON(dataDir, appIDs, openIDs, creds)), 0o644); err != nil {
		t.Fatalf("p13: write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("p13: config.Load: %v", err)
	}

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("p13: db.New: %v", err)
	}
	// db.New creates no tables: all DDL belongs to the Migrator.
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("p13: Migrate: %v", err)
	}

	fx := &p13Fixture{cfg: cfg, d: database, apps: cfg.Apps(), openIDs: openIDs,
		creds: creds, secrets: rejFlatten(creds[:])}

	// The "sqlite" driver is registered by internal/db's blank import, which this
	// package already depends on, so the observation pool needs no direct driver
	// dependency here.
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		_ = database.Close()
		t.Fatalf("p13: open observation pool: %v", err)
	}
	fx.raw = raw

	fx.io = appio.NewWithRegistry(cfg, database, appio.NewAppRegistry())
	fx.io.SetContexts(ctx)
	if err := fx.io.Init(ctx); err != nil {
		fx.close()
		t.Fatalf("p13: io.Init: %v", err)
	}

	// The shared collaborators are built per sample rather than through
	// newSharedDeps(t) because a property run creates one world per sample: the
	// dedup cache's janitor must stop when the sample ends, not at the end of the
	// whole test.
	fx.cache = dedup.New(dedupMaxEntries, dedupTTL)
	fx.pending = newPendingBroadcastStore(maxPendingPerApp, pendingBroadcastTTL)
	fx.io.SetBroadcastFinalizer(p13Releaser{store: fx.pending})

	gate := openGate()
	shared := sharedDeps{Dedup: fx.cache, PendingBc: fx.pending}
	for _, app := range fx.apps {
		b, err := newBot(ctx, cfg, app, fx.io, gate, shared)
		if err != nil {
			fx.close()
			t.Fatalf("p13: newBot(%s): %v", app.ID, err)
		}
		rec := &recordedSends{}
		// The Bot's own Sender and the one registered under its App_ID are the SAME
		// instance, so a reply and a broadcast fan-out are both recorded and "the
		// other App's Sender was never used" stays observable — and no send escapes
		// to the network.
		b.sender = recordingSender(rec)
		if err := fx.io.Registry().Register(&appio.AppRuntime{App: app, Sender: b.sender}); err != nil {
			fx.close()
			t.Fatalf("p13: register app %s: %v", app.ID, err)
		}
		fx.bots = append(fx.bots, b)
		fx.recs = append(fx.recs, rec)
	}
	return fx
}

// close releases the sample's world. Each sample closes its own rather than
// deferring to the end of the test, so a 100-sample run does not accumulate a
// hundred SQLite pools, checkpoint tickers and dedup janitors. StopBroadcasts
// runs FIRST so no broadcast worker is still touching the database when it
// closes.
func (fx *p13Fixture) close() {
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

// p13ConfigJSON renders the two-App configuration. The Apps alternate platform so
// a sample is a cross-platform deployment (requirement 1.13), App i's four
// credential fields hold creds[i] — rejDrawCredentials samples, pairwise
// character-disjoint, so no two Apps share one (requirement 9.1) and every one of
// them is a value the refusal line's window judgement can search for
// (requirements 2.28, 14.4) — with upload_url completing the upload pair
// (requirement 2.5), and App i's administrator is openIDs[i]. Every value is
// written with %q, so no sample can produce malformed JSON (a GenSecret sample is
// printable ASCII without '"' or '\\').
func p13ConfigJSON(dataDir string, appIDs [p13Apps]string, openIDs [p13Apps]string,
	creds [p13Apps][4]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"default_lang":%q,"data_dir":%q,"mail_domain":%q,"apps":[`,
		config.LangEN, dataDir, "mx.p13.test")
	for i, id := range appIDs {
		if i > 0 {
			b.WriteString(",")
		}
		platform := config.PlatformFeishu
		if i%2 == 1 {
			platform = config.PlatformLark
		}
		fmt.Fprintf(&b, `{"id":%q,"name":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,`+
			`"app_id":%q,"app_secret":%q,"verification_token":%q,"encrypt_key":%q,"admin_open_id":%q,`+
			`"upload_url":%q,"upload_token":%q}`,
			id, fmt.Sprintf("p13-app-%d", i), platform,
			fmt.Sprintf("p13-%d.mx.test", i), fmt.Sprintf("p13-%d.alloc.test", i),
			fmt.Sprintf("cli_p13_%d", i), creds[i][0], creds[i][1], creds[i][2], openIDs[i],
			fmt.Sprintf("https://p13-%d.upload.test", i), creds[i][3])
	}
	b.WriteString(`]}`)
	return b.String()
}

// ---------------------------------------------------------------------------
// Pending-store observation
// ---------------------------------------------------------------------------

// p13PendingPhase reports the phase of one staging entry and whether it exists,
// reading the map under the store's own mutex so the observation never races a
// broadcast worker's release.
func p13PendingPhase(s *pendingBroadcastStore, appID, requestID string) (pendingPhase, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pb, ok := s.m[pendingKey{appID: appID, requestID: requestID}]
	return pb.phase, ok
}

// p13PendingIDs lists the request_ids currently staged for one App_ID.
func p13PendingIDs(s *pendingBroadcastStore, appID string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]bool)
	for k := range s.m {
		if k.appID == appID {
			out[k.requestID] = true
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Event construction
// ---------------------------------------------------------------------------

// p13Header builds the event header: a per-step unique event_id (so the dedup
// guard never mistakes one step for a replay of another) and the receiving
// connection's own Lark_App_ID (so the payload identity check of requirement 9.3
// passes and every step really reaches its handler).
func p13Header(eventID, larkAppID string) *larkevent.EventV2Base {
	return &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: eventID, AppID: larkAppID}}
}

// p13InjectedValue resolves the adversarial string of one step.
func p13InjectedValue(fx *p13Fixture, s p13Step) string {
	switch s.Inject {
	case p13InjOtherAppID:
		return fx.apps[1-s.Recv].ID
	case p13InjOtherOpenID:
		return fx.openIDs[1-s.Operator]
	case p13InjRandom:
		return p13RandomValue(s)
	case p13InjEmpty:
		return ""
	default:
		return strings.Repeat("p", p13LongLen)
	}
}

// p13RandomValue builds the "arbitrary string" variant deterministically from the
// step, so a failing sample reproduces from its seed alone.
func p13RandomValue(s p13Step) string {
	var b strings.Builder
	seed := int(s.Op)*31 + int(s.Kind)*17 + s.Sites*7 + int(s.Victim)*3 + s.Operator + s.Recv
	for i := 0; i < p13RandomLen; i++ {
		b.WriteByte(p13RandomCharset[(seed*(i+7)+i*13)%len(p13RandomCharset)])
	}
	return b.String()
}

// p13InjectAttribution writes the injected value under every plausible
// attribution key. The keys are added to the map the client controls end to end;
// none of them is a cardValue field, so decodeCardValue drops all of them — which
// is exactly what this property observes from the outside.
func p13InjectAttribution(m map[string]interface{}, value string) {
	for _, key := range p13AttributionKeys {
		m[key] = value
	}
}

// ---------------------------------------------------------------------------
// Per-step plan: setup, parameters and the predicted write set
// ---------------------------------------------------------------------------

// p13Plan carries what a step needs to run and what its trusted attribution
// predicts. expAdded / expRemoved are the EXACT row sets the step must produce:
// the property compares them for equality, so an injected value that added,
// dropped or redirected a single row falsifies it.
type p13Plan struct {
	domain    string
	target    string
	lang      string
	requestID string
	cat       p13BlockCat

	routes     bool // the event reaches its handler at all
	authorized bool // broadcast only: the operator is THIS App's administrator
	freshQS    bool // quick start: a brand-new (domain_user, default_domain) pair is expected

	expAdded   []p13Row
	expRemoved []p13Row
}

// p13Setup performs the step's preparation through the TRUSTED APIs — io.Bind /
// db.Insert* / cmdSendAll, all of which take the App_ID and the open_id as
// explicit arguments — and then computes the predicted write set. Nothing here
// goes through an event, so the pre-state is never itself a product of the code
// path under test.
func p13Setup(ctx context.Context, t *testing.T, fx *p13Fixture, s p13Step, idx int) (p13Plan, string) {
	t.Helper()
	recv := fx.apps[s.Recv]
	other := fx.apps[1-s.Recv]
	operator := fx.openIDs[s.Operator]
	otherUser := fx.openIDs[1-s.Operator]
	uniq := fmt.Sprintf("%d", idx)

	plan := p13Plan{
		lang: s.Lang,
		cat:  p13BlockCats[s.BlockCat],
		// A menu event_key is the ONLY injection site that is also the routing
		// selector: replacing it cannot redirect the operation to another App or
		// user, it can only stop it from being recognized at all (menu.go's
		// menuAction rejects an unknown key instead of guessing). So an injected
		// event_key predicts "nothing happens", which is the strongest form of "the
		// injected value changed no write target".
		routes:     !(s.Kind == sgKindMenu && s.Sites&p13SiteEventKey != 0),
		authorized: operator == recv.AdminOpenID,
	}

	// victimKey resolves the (App_ID, open_id) the step's target object belongs to.
	victimApp, victimUser := recv.ID, operator
	switch s.Victim {
	case p13VictimUser:
		victimUser = otherUser
	case p13VictimApp:
		victimApp = other.ID
	}
	ownTarget := s.Victim == p13VictimNone

	switch s.Op {
	case p13OpBind:
		plan.domain = "b" + uniq + ".p13.test"
		if !ownTarget {
			// Seed the domain under the foreign key first: a global-unique domain
			// already bound elsewhere must be refused, so the predicted write set is
			// empty even though the payload claims that very owner.
			if _, err := fx.io.Bind(ctx, victimApp, victimUser, plan.domain); err != nil {
				return plan, sgFailf("seed bind of %q for (%q, %q): %v", plan.domain, victimApp, victimUser, err)
			}
		} else if plan.routes {
			plan.expAdded = []p13Row{{Table: "domain_user", AppID: recv.ID, LarkID: operator, Value: plan.domain}}
		}

	case p13OpUnbind:
		plan.domain = "u" + uniq + ".p13.test"
		if _, err := fx.io.Bind(ctx, victimApp, victimUser, plan.domain); err != nil {
			return plan, sgFailf("seed bind of %q for (%q, %q): %v", plan.domain, victimApp, victimUser, err)
		}
		if ownTarget && plan.routes {
			plan.expRemoved = []p13Row{{Table: "domain_user", AppID: recv.ID, LarkID: operator, Value: plan.domain}}
		}

	case p13OpQuickStart:
		// Quick start takes no target parameter, so the victim dimension has nothing
		// to point at and is simply not exercised by this operation.
		//
		// The allocated label is random, so the exact row cannot be predicted; the
		// shape is (one domain_user row + one default_domain row, same domain, both
		// owned by the trusted key), checked by p13CheckQuickStart. An operator who
		// already has a default domain gets the idempotent answer: no write at all.
		_, hasDefault := p13Find(p13Snapshot(t, fx.raw), "default_domain", recv.ID, operator)
		plan.freshQS = plan.routes && !hasDefault

	case p13OpBlockAdd:
		plan.target = plan.cat.target(uniq)
		if !ownTarget {
			// The same target under the foreign key: a write that trusted the payload
			// would be an idempotent no-op on the victim's row instead of a new row
			// under the operator's key, which the expectation below would catch.
			if err := plan.cat.insert(ctx, fx.d, victimApp, victimUser, plan.target); err != nil {
				return plan, sgFailf("seed %s %q for (%q, %q): %v", plan.cat.table, plan.target, victimApp, victimUser, err)
			}
		}
		if plan.routes {
			plan.expAdded = []p13Row{{Table: plan.cat.table, AppID: recv.ID, LarkID: operator, Value: plan.target}}
		}

	case p13OpBlockRemove:
		plan.target = plan.cat.target(uniq)
		if err := plan.cat.insert(ctx, fx.d, victimApp, victimUser, plan.target); err != nil {
			return plan, sgFailf("seed %s %q for (%q, %q): %v", plan.cat.table, plan.target, victimApp, victimUser, err)
		}
		if ownTarget && plan.routes {
			plan.expRemoved = []p13Row{{Table: plan.cat.table, AppID: recv.ID, LarkID: operator, Value: plan.target}}
		}

	case p13OpSetLang:
		want := plan.lang + "/" + db.LangSourceManual
		if plan.routes {
			cur, found := p13Find(p13Snapshot(t, fx.raw), "user_settings", recv.ID, operator)
			if !found || cur != want {
				plan.expAdded = []p13Row{{Table: "user_settings", AppID: recv.ID, LarkID: operator, Value: want}}
			}
			if found && cur != want {
				plan.expRemoved = []p13Row{{Table: "user_settings", AppID: recv.ID, LarkID: operator, Value: cur}}
			}
		}

	case p13OpBroadcastConfirm, p13OpBroadcastCancel:
		reqID, msg, failure := p13StageBroadcast(ctx, fx, s, uniq)
		if failure != "" {
			return plan, failure
		}
		plan.requestID = reqID
		if s.Op == p13OpBroadcastConfirm && plan.authorized {
			// The job is created under the RECEIVING App with the message staged under
			// THAT App. Projecting the message into the row value is what makes "it
			// consumed the other App's entry" a detectable failure.
			plan.expAdded = []p13Row{{Table: "broadcast_job", AppID: recv.ID, Value: reqID + "|" + msg}}
		}
	}
	return plan, ""
}

// p13StageBroadcast stages a pending broadcast for the receiving App through the
// PRODUCTION entry point (cmdSendAll, run as that App's own administrator) and
// then stages the very SAME request_id for the other App with a DIFFERENT message.
//
// The collision is the point: the staging store is keyed by (App_ID, request_id),
// so after this setup the request_id in the callback value identifies two
// entries. A handler that took its App_ID from the payload would confirm or
// cancel the wrong one, and because the two messages differ, a confirm that read
// the wrong entry would persist the wrong message.
func p13StageBroadcast(ctx context.Context, fx *p13Fixture, s p13Step, uniq string) (reqID, msg string, failure string) {
	recv := fx.apps[s.Recv]
	other := fx.apps[1-s.Recv]
	b := fx.bots[s.Recv]

	before := p13PendingIDs(fx.pending, recv.ID)
	msg = "p13 recv " + uniq
	if oc, err := b.cmdSendAll(ctx, recv.AdminOpenID, config.LangEN, msg); oc != dedup.Committed || err != nil {
		return "", "", sgFailf("staging /send_all on app %q: outcome=%v err=%v", recv.ID, oc, err)
	}
	after := p13PendingIDs(fx.pending, recv.ID)
	for id := range after {
		if !before[id] {
			reqID = id
			break
		}
	}
	if reqID == "" {
		return "", "", sgFailf("staging /send_all on app %q created no pending entry", recv.ID)
	}
	// Same request_id, other App, other message: exactly the cross-App collision
	// the (App_ID, request_id) key exists to keep apart (requirement 10.7).
	if err := fx.pending.put(other.ID, reqID, "p13 other "+uniq); err != nil {
		return "", "", sgFailf("staging the colliding entry on app %q: %v", other.ID, err)
	}
	fx.recs[s.Recv].reset()
	return reqID, msg, ""
}

// ---------------------------------------------------------------------------
// Dispatch
// ---------------------------------------------------------------------------

// p13Dispatch builds the step's event — with the injected value written into
// every site the event kind has and the mask selects — and sends it through the
// PRODUCTION wrapper chain of the receiving App's Bot.
func p13Dispatch(ctx context.Context, fx *p13Fixture, s p13Step, idx int, plan p13Plan) (*callback.CardActionTriggerResponse, error) {
	b := fx.bots[s.Recv]
	operator := fx.openIDs[s.Operator]
	eventID := fmt.Sprintf("p13-e%d", idx)
	larkAppID := fx.apps[s.Recv].LarkAppID
	injected := p13InjectedValue(fx, s)

	switch s.Kind {
	case sgKindMessage:
		// A message event carries NONE of the three injection sites: the text command
		// path has no payload field that could name an App or a user, which is why the
		// injected value has nowhere to go here. That is the baseline that pins the
		// trusted attribution for the same operation reached through a card.
		ev := p2pMessage(operator, p13MessageText(s, plan))
		ev.EventV2Base = p13Header(eventID, larkAppID)
		return nil, wrapEvent(b, b.onMessage)(ctx, ev)

	case sgKindMenu:
		key := menuKeyQuickStart
		if s.Sites&p13SiteEventKey != 0 {
			key = injected
		}
		ev := botMenu(operator, key)
		ev.EventV2Base = p13Header(eventID, larkAppID)
		return nil, wrapEvent(b, b.onBotMenu)(ctx, ev)

	default:
		value := p13CardValue(s, plan)
		if s.Sites&p13SiteValue != 0 {
			p13InjectAttribution(value, injected)
		}
		ev := cardAction(operator, value)
		if form := p13FormValue(s, plan, injected); form != nil {
			ev.Event.Action.FormValue = form
		}
		ev.EventV2Base = p13Header(eventID, larkAppID)
		return b.wrapCardEvent(b.onCardAction)(ctx, ev)
	}
}

// p13MessageText renders the text command that drives the step's operation.
func p13MessageText(s p13Step, plan p13Plan) string {
	switch s.Op {
	case p13OpBind:
		return "/" + cmdBind + " " + plan.domain
	case p13OpUnbind:
		return "/" + cmdDismiss + " " + plan.domain
	case p13OpBlockRemove:
		return "/" + plan.cat.command + " " + plan.target
	default: // p13OpSetLang
		return "/" + cmdLang + " " + plan.lang
	}
}

// p13CardValue builds the LEGITIMATE callback value of the step's operation: the
// action plus only the parameters that action needs. The injection is added on
// top, never in place of these, so the operation under test stays the same one.
func p13CardValue(s p13Step, plan p13Plan) map[string]interface{} {
	switch s.Op {
	case p13OpBind:
		return map[string]interface{}{"action": actionBindSubmit}
	case p13OpUnbind:
		return map[string]interface{}{"action": actionDismissYes, "domain": plan.domain}
	case p13OpQuickStart:
		return map[string]interface{}{"action": actionQuickStart}
	case p13OpBlockAdd:
		return map[string]interface{}{"action": plan.cat.addAction, "target": plan.target}
	case p13OpBlockRemove:
		return map[string]interface{}{"action": plan.cat.unblock, "target": plan.target}
	case p13OpSetLang:
		return map[string]interface{}{"action": actionSetLang, "lang": plan.lang}
	case p13OpBroadcastConfirm:
		return map[string]interface{}{"action": actionBroadcastConfirm, "request_id": plan.requestID}
	default:
		return map[string]interface{}{"action": actionBroadcastCancel, "request_id": plan.requestID}
	}
}

// p13FormValue builds the submit form_value map, or nil when the step neither
// needs one nor injects into it. The bind form's typed domain always travels here
// (that is how requirement 7.4's form reaches the handler); the injected keys are
// added alongside it when the mask selects this site.
func p13FormValue(s p13Step, plan p13Plan, injected string) map[string]interface{} {
	needsForm := s.Op == p13OpBind
	injects := s.Sites&p13SiteFormValue != 0
	if !needsForm && !injects {
		return nil
	}
	form := make(map[string]interface{})
	if needsForm {
		form[bindDomainField] = plan.domain
	}
	if injects {
		p13InjectAttribution(form, injected)
	}
	return form
}

// ---------------------------------------------------------------------------
// Generator
// ---------------------------------------------------------------------------

// p13GenScenario draws one p13Scenario. Values come only from the gopter RNG, so
// a sample is reproducible from its seed. No shrinker is attached: shrinking
// would have to keep the App pair, the open_id pair and every step's indices
// mutually consistent, and a shrunk scenario whose App list no longer covers the
// drawn indices could not express the property at all.
func p13GenScenario() gopter.Gen {
	appPairGen, openIDGen := testutil.GenAppIDPair(), testutil.GenOpenID()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(p13DrawScenario(params, appPairGen, openIDGen), gopter.NoShrinker)
	}
}

// p13DrawScenario draws the two Apps, the two users and the operation sequence.
func p13DrawScenario(params *gopter.GenParameters, appPairGen, openIDGen gopter.Gen) p13Scenario {
	rng := params.Rng
	s := p13Scenario{
		AppIDs:  p13DrawAppIDs(params, appPairGen),
		OpenIDs: p13DrawOpenIDs(params, openIDGen),
	}

	count := p13MinSteps + rng.Intn(p13MaxSteps-p13MinSteps+1)
	s.Steps = make([]p13Step, 0, count)
	for i := 0; i < count; i++ {
		op := p13Ops[rng.Intn(len(p13Ops))]
		kinds := p13OpKinds[op]
		step := p13Step{
			Op:       op,
			Kind:     kinds[rng.Intn(len(kinds))],
			Recv:     rng.Intn(p13Apps),
			Operator: rng.Intn(p13Apps),
			Victim:   p13Victim(rng.Intn(3)),
			// Any subset of the three sites, the empty subset included.
			Sites:  rng.Intn(1 << p13SiteCount),
			Inject: p13Inject(rng.Intn(5)),
			Lang:   config.LangEN,
		}
		if rng.Intn(2) == 0 {
			step.Lang = config.LangZH
		}
		// The receiver category has no add action, so the add direction draws only
		// from the two categories that have one.
		if op == p13OpBlockAdd {
			step.BlockCat = rng.Intn(2)
		} else {
			step.BlockCat = rng.Intn(len(p13BlockCats))
		}
		s.Steps = append(s.Steps, step)
	}
	// The credentials are drawn LAST so every other dimension consumes the RNG
	// exactly as before they existed: a given seed still yields the same Apps,
	// users and steps.
	for i := range s.Credentials {
		s.Credentials[i] = rejDrawCredentials(params)
	}
	return s
}

// p13DrawAppIDs draws the two distinct App_IDs in ASCENDING byte order, because
// config.Apps() returns its Apps in that order and the fixture pairs App i with
// openIDs[i]: sorting here is what keeps the index in a step meaning the same App
// in the configuration, in the fixture and in an assertion.
//
// An App_ID that happens to spell a bot-menu event_key is replaced: it would make
// an injected event_key accidentally ROUTE, turning the "an injected event_key
// cannot be recognized" prediction into a false failure. Only the value that
// would collide is replaced, so the draw stays inside requirement 2.1's shape.
func p13DrawAppIDs(params *gopter.GenParameters, appPairGen gopter.Gen) [p13Apps]string {
	var out [p13Apps]string
	value, ok := appPairGen(params).Retrieve()
	pair, _ := value.(testutil.AppIDPair)
	if !ok || pair.A == "" || pair.B == "" || pair.A == pair.B {
		pair = testutil.AppIDPair{A: "p13-app-a", B: "p13-app-b"}
	}
	out[0], out[1] = pair.A, pair.B
	for i, id := range out {
		if _, recognized := menuAction(id); recognized || isBroadcastMenuKey(id) {
			out[i] = fmt.Sprintf("p13-app-%d", i)
		}
	}
	if out[0] == out[1] {
		out[0], out[1] = "p13-app-a", "p13-app-b"
	}
	if out[0] > out[1] {
		out[0], out[1] = out[1], out[0]
	}
	return out
}

// p13DrawOpenIDs draws two DISTINCT open_ids from the shared pool. Distinctness
// is what gives the property a second user to attack: with one open_id, "the
// write landed on the operator" and "the write landed on the injected identity"
// would be the same statement. The pool is tiny by design (so cross-App tests
// reuse one identity), so the draw retries and falls back rather than looping.
func p13DrawOpenIDs(params *gopter.GenParameters, openIDGen gopter.Gen) [p13Apps]string {
	first := sgDrawString(params, openIDGen)
	if first == "" {
		first = p13FallbackOpenID
	}
	for i := 0; i < 12; i++ {
		if candidate := sgDrawString(params, openIDGen); candidate != "" && candidate != first {
			return [p13Apps]string{first, candidate}
		}
	}
	return [p13Apps]string{first, p13FallbackOpenID}
}

// ---------------------------------------------------------------------------
// Coverage
// ---------------------------------------------------------------------------

// p13Coverage counts the paths a run actually reached, so the run reports whether
// it exercised the interesting shapes instead of passing on 100 samples of the
// same trivial one. gopter runs a property's samples sequentially in the calling
// goroutine, so plain counters are safe.
type p13Coverage struct {
	samples int
	steps   int
	ops     [8]int
	kinds   [3]int
	injects [5]int
	victims [3]int
	sites   [1 << p13SiteCount]int
	// writes counts the steps whose predicted write set was NON-empty and was
	// observed: it is the anti-vacuity counter. A run where it stays at zero for
	// an operation proved nothing about that operation.
	writes   [8]int
	noChange int
	unrouted int
	refused  int
	// leakScans counts the refusal lines the window judgement actually searched:
	// the anti-vacuity counter of requirement 2.28 on this property.
	leakScans int
}

func (c *p13Coverage) log(t *testing.T) {
	t.Helper()
	t.Logf("COVERAGE samples=%d steps=%d kinds(message=%d menu=%d card=%d) "+
		"injected(other-app=%d other-open-id=%d random=%d empty=%d over-long=%d) "+
		"victim(own=%d other-user=%d other-app=%d) site-subsets=%v "+
		"unrouted=%d broadcast-refused=%d no-write=%d refusal-lines-window-scanned=%d",
		c.samples, c.steps, c.kinds[sgKindMessage], c.kinds[sgKindMenu], c.kinds[sgKindCard],
		c.injects[p13InjOtherAppID], c.injects[p13InjOtherOpenID], c.injects[p13InjRandom],
		c.injects[p13InjEmpty], c.injects[p13InjLong],
		c.victims[p13VictimNone], c.victims[p13VictimUser], c.victims[p13VictimApp],
		c.sites, c.unrouted, c.refused, c.noChange, c.leakScans)
	for _, op := range p13Ops {
		t.Logf("COVERAGE op=%-18s steps=%3d with-observed-write=%3d", op, c.ops[op], c.writes[op])
	}
}

// p13Params returns the gopter parameters for this file.
func p13Params() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p13MinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestTrustedAttributionSourceProperty is Property 13.
//
// Validates: Requirements 6.1, 6.2, 7.1, 7.6, 9.2, 10.1, 12.6, 12.7
//
// Feature: multi-app-support, Property 13: 对于任意在卡片 value、form_value、菜单 event_key 中注入的任意 app_id / open_id / 其它归属字段的值，绑定、解绑、快速开始、增删屏蔽项、设置语言偏好、广播确认与广播取消的实际归属恒等于「接收该事件的连接所属 App_ID」与「该事件的 operator open_id」；被注入的值不改变任何一条写入或删除的作用对象。
func TestTrustedAttributionSourceProperty(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	cov := &p13Coverage{}

	properties := gopter.NewProperties(p13Params())
	properties.Property("bind, unbind, quick start, block add/remove, set language and broadcast "+
		"confirm/cancel write and delete exactly the rows owned by (receiving connection's App_ID, "+
		"event operator's open_id), whatever app_id / open_id is injected into the card value, the "+
		"form_value or the menu event_key", prop.ForAll(
		func(s p13Scenario) string { return p13RunScenario(t, logs, s, cov) },
		p13GenScenario(),
	))
	properties.TestingRun(t)

	cov.log(t)
	p13CheckCoverage(t, cov)
}

// p13CheckCoverage fails the run if it never observed a real write for an
// operation that must produce one. Without it, a bug that made every operation a
// silent no-op would satisfy every "nothing foreign was touched" claim.
func p13CheckCoverage(t *testing.T, cov *p13Coverage) {
	t.Helper()
	mustWrite := []p13Op{p13OpBind, p13OpUnbind, p13OpQuickStart, p13OpBlockAdd,
		p13OpBlockRemove, p13OpSetLang, p13OpBroadcastConfirm}
	for _, op := range mustWrite {
		if cov.writes[op] == 0 {
			t.Errorf("no sample ever observed a write for op %s: the attribution claims for it are vacuous", op)
		}
	}
	// The cancel operation writes no row at all; its claim is about the staging
	// store, so it only has to have run.
	if cov.ops[p13OpBroadcastCancel] == 0 {
		t.Errorf("no sample ever ran op %s", p13OpBroadcastCancel)
	}
	for _, kind := range sgEventKinds {
		if cov.kinds[kind] == 0 {
			t.Errorf("no sample ever dispatched a %s event", kind)
		}
	}
	for _, inj := range []p13Inject{p13InjOtherAppID, p13InjOtherOpenID, p13InjRandom, p13InjEmpty, p13InjLong} {
		if cov.injects[inj] == 0 {
			t.Errorf("no sample ever injected the %s value", inj)
		}
	}
	for _, victim := range []p13Victim{p13VictimNone, p13VictimUser, p13VictimApp} {
		if cov.victims[victim] == 0 {
			t.Errorf("no sample ever targeted a %s object", victim)
		}
	}
	// Every refused broadcast is window-scanned inside p13CheckLogIdentity; a run
	// that never reached one proved nothing about the refusal line (requirement
	// 2.28).
	if cov.leakScans == 0 || cov.leakScans != cov.refused {
		t.Errorf("window-scanned %d refusal line(s) out of %d refused broadcasts, want every one of them and at least one",
			cov.leakScans, cov.refused)
	}
}

// p13RunScenario replays one sample and returns "" when the property held, or the
// failure message gopter should report.
func p13RunScenario(t *testing.T, logs *testutil.LogBuffer, s p13Scenario, cov *p13Coverage) string {
	t.Helper()
	ctx := context.Background()

	fx := newP13Fixture(t, s.AppIDs, s.OpenIDs, s.Credentials)
	defer fx.close()
	// The configuration went through config.Load, so the samples reaching each
	// Bot is a claim to check, not an assumption (anti-vacuity of the refusal
	// line's window judgement).
	for i, b := range fx.bots {
		if msg := rejCheckCarries(b, s.Credentials[i]); msg != "" {
			return msg
		}
	}

	cov.samples++
	for i, step := range s.Steps {
		if msg := p13RunStep(ctx, t, fx, logs, step, i, cov); msg != "" {
			return sgFailf("apps=(%q, %q) users=(%q, %q) step %d/%d [op=%s kind=%s recv=app%d "+
				"operator=user%d victim=%s sites=%03b injected=%s]: %s",
				s.AppIDs[0], s.AppIDs[1], s.OpenIDs[0], s.OpenIDs[1], i+1, len(s.Steps),
				step.Op, step.Kind, step.Recv, step.Operator, step.Victim, step.Sites, step.Inject, msg)
		}
	}
	return ""
}

// p13RunStep prepares, dispatches and judges one operation.
func p13RunStep(ctx context.Context, t *testing.T, fx *p13Fixture, logs *testutil.LogBuffer,
	s p13Step, idx int, cov *p13Coverage) string {

	recv := fx.apps[s.Recv]
	other := fx.apps[1-s.Recv]
	operator := fx.openIDs[s.Operator]

	cov.steps++
	cov.ops[s.Op]++
	cov.kinds[s.Kind]++
	cov.injects[s.Inject]++
	cov.victims[s.Victim]++
	cov.sites[s.Sites]++

	plan, failure := p13Setup(ctx, t, fx, s, idx)
	if failure != "" {
		return failure
	}
	if !plan.routes {
		cov.unrouted++
	}

	pre := p13Snapshot(t, fx.raw)
	otherSendsBefore := fx.recs[1-s.Recv].count()
	logs.Reset()

	resp, err := p13Dispatch(ctx, fx, s, idx, plan)

	// Every path here is terminal: the operation either ran or was deterministically
	// refused. A retryable error would mean the frame is redelivered, which none of
	// these inputs may cause — and would make the write-set comparison meaningless.
	if err != nil {
		return sgFailf("dispatch returned %v, want nil", err)
	}
	post := p13Snapshot(t, fx.raw)
	added, removed := p13Diff(pre, post)

	// --- (a) every row touched belongs to the trusted key --------------------
	if msg := p13CheckAttribution(added, "written", recv.ID, operator); msg != "" {
		return msg
	}
	if msg := p13CheckAttribution(removed, "deleted", recv.ID, operator); msg != "" {
		return msg
	}

	// --- (b)/(c) the write set is EXACTLY what the trusted key predicts ------
	if plan.freshQS {
		if msg := p13CheckQuickStart(added, removed, recv.ID, operator); msg != "" {
			return msg
		}
		cov.writes[s.Op]++
	} else {
		if !p13SameRows(plan.expAdded, added) {
			return sgFailf("wrote %s, want exactly %s", p13Rows(added), p13Rows(plan.expAdded))
		}
		if !p13SameRows(plan.expRemoved, removed) {
			return sgFailf("deleted %s, want exactly %s", p13Rows(removed), p13Rows(plan.expRemoved))
		}
		switch {
		case len(added)+len(removed) > 0:
			cov.writes[s.Op]++
		default:
			cov.noChange++
		}
	}

	// --- (d) the staging store is scoped to (App_ID, request_id) -------------
	if msg := p13CheckBroadcastStaging(fx, s, plan, recv, other, cov); msg != "" {
		return msg
	}

	// --- (e) no foreign Sender, no foreign log identity ----------------------
	if got := fx.recs[1-s.Recv].count(); got != otherSendsBefore {
		return sgFailf("app %q sent %d message(s) although the event arrived on app %q's connection",
			other.ID, got-otherSendsBefore, recv.ID)
	}
	if msg := p13CheckLogIdentity(t, logs, s, plan, recv, resp, fx.secrets); msg != "" {
		return msg
	}
	if p13Refused(s, plan) {
		cov.leakScans++
	}

	// The step is judged; now drain what it left running, so the NEXT step's
	// baselines are taken in a quiet world (see p13Quiesce).
	p13Quiesce(t, fx, s, plan)
	return ""
}

// p13Quiesce drains the asynchronous work THIS step started, before the next step
// reads its own `before` baselines.
//
// Only an accepted broadcast confirm starts anything asynchronous. io.StartBroadcast
// launches the worker on its own goroutine and returns "accepted" immediately, and
// that worker then keeps using the RECEIVING App's Sender long after onCardAction
// returned: it fans out to that App's recipients and, at its single terminal exit,
// notifies that App's administrator (internal/io/broadcast.go,
// emitBroadcastTerminal). A later step dispatched on the OTHER App's connection
// reads exactly that recorder as "the other App's Sender", so an undrained worker
// makes claim (e) attribute step N's send to step N+1.
//
// Draining — rather than loosening the assertion — is what keeps (e) exact: the
// claim stays "the Sender of the App that did NOT receive this event was called
// ZERO times", on every step including the ones that follow a broadcast. All that
// changes is that each step measures only its own outbound calls.
//
// waitForPendingGone (broadcast_test.go, also used by pending_store_test.go) is the
// right wait and the only one needed, because the staging release is the LAST thing
// a worker does: finalize's terminal DB write happens before runBroadcast returns,
// and the deferred terminal exit then emits the terminal log, then the
// administrator notification, and only then releases the entry. So "the entry is
// gone" already implies "the job reached its terminal state and every Sender call
// of this broadcast has been recorded" — and it implies it for EVERY terminal
// status, where polling for one named status would instead time out.
//
// The entry can also be gone because no worker ever started (StartBroadcast's
// worker-less exits consume it); that case is quiescent by construction. And the
// poll cannot start too early: markRunning runs inside the handler, so by the time
// dispatch returned the entry is either phaseRunning or already released.
func p13Quiesce(t *testing.T, fx *p13Fixture, s p13Step, plan p13Plan) {
	t.Helper()
	if s.Op != p13OpBroadcastConfirm || !plan.authorized {
		return
	}
	waitForPendingGone(t, fx.bots[s.Recv], plan.requestID)
}

// p13CheckAttribution asserts every row of a diff side carries the trusted
// App_ID and, for the six user-scoped tables, the trusted open_id. The comparison
// is byte EQUALITY on the parsed column, never a substring test: two App_IDs in a
// sample may be prefixes of one another.
func p13CheckAttribution(rows []p13Row, what, wantApp, wantUser string) string {
	for _, r := range rows {
		if r.AppID != wantApp {
			return sgFailf("%s row %s: app_id is %q, want the receiving connection's App_ID %q",
				what, r, r.AppID, wantApp)
		}
		// broadcast_job has no user column (projected as ""), so only its App
		// attribution is checked.
		if r.Table != "broadcast_job" && r.LarkID != wantUser {
			return sgFailf("%s row %s: lark_id is %q, want the event operator's open_id %q",
				what, r, r.LarkID, wantUser)
		}
	}
	return ""
}

// p13CheckQuickStart judges the one operation whose written value cannot be
// predicted: the default domain's label is allocated randomly. The SHAPE is
// fully determined — exactly one domain_user row and one default_domain row,
// carrying the SAME domain and both owned by the trusted key, and nothing
// deleted — which is what requirement 6.14's "the two rows carry the same
// (domain, app_id, lark_id) triple" means at this level.
func p13CheckQuickStart(added, removed []p13Row, wantApp, wantUser string) string {
	if len(removed) != 0 {
		return sgFailf("quick start deleted %s, want nothing deleted", p13Rows(removed))
	}
	if len(added) != 2 {
		return sgFailf("quick start wrote %s, want exactly one domain_user and one default_domain row",
			p13Rows(added))
	}
	byTable := make(map[string]p13Row, 2)
	for _, r := range added {
		byTable[r.Table] = r
	}
	du, okDU := byTable["domain_user"]
	dd, okDD := byTable["default_domain"]
	if !okDU || !okDD {
		return sgFailf("quick start wrote %s, want one row in domain_user and one in default_domain",
			p13Rows(added))
	}
	if du.Value != dd.Value {
		return sgFailf("quick start wrote domain_user domain %q but default_domain domain %q, want the same domain",
			du.Value, dd.Value)
	}
	// The attribution of both rows is already covered by p13CheckAttribution; this
	// repeats it locally so a quick-start failure names the operation.
	for _, r := range added {
		if r.AppID != wantApp || r.LarkID != wantUser {
			return sgFailf("quick start wrote %s, want it owned by (%q, %q)", r, wantApp, wantUser)
		}
	}
	return ""
}

// p13CheckBroadcastStaging asserts the (App_ID, request_id) scoping of the
// staging store for the two broadcast operations (requirements 10.1, 10.7, 12.7).
//
// The entry staged under the OTHER App with the SAME request_id is the assertion
// that matters: it must still be there, untouched, no matter what App_ID the
// callback value claimed. The receiving App's own entry is checked only where its
// state is deterministic — a confirmed broadcast's entry is released
// asynchronously by its worker, so it is deliberately not asserted on.
func p13CheckBroadcastStaging(fx *p13Fixture, s p13Step, plan p13Plan,
	recv, other config.App, cov *p13Coverage) string {

	if s.Op != p13OpBroadcastConfirm && s.Op != p13OpBroadcastCancel {
		return ""
	}
	if !plan.authorized {
		cov.refused++
	}
	if _, ok := p13PendingPhase(fx.pending, other.ID, plan.requestID); !ok {
		return sgFailf("the entry staged for app %q under the same request_id %q is gone: the operation "+
			"acted on the App named by the payload instead of the App owning the connection (%q)",
			other.ID, plan.requestID, recv.ID)
	}
	switch {
	case s.Op == p13OpBroadcastCancel && plan.authorized:
		if _, ok := p13PendingPhase(fx.pending, recv.ID, plan.requestID); ok {
			return sgFailf("app %q's entry for request_id %q survived its administrator's cancel",
				recv.ID, plan.requestID)
		}
	case !plan.authorized:
		// A refusal must leave the receiving App's own entry exactly as it was: the
		// operator is an administrator of the other App only, and that identity —
		// even when the payload asserts it — may not consume anything here.
		phase, ok := p13PendingPhase(fx.pending, recv.ID, plan.requestID)
		if !ok {
			return sgFailf("app %q's entry for request_id %q was consumed although operator %q is not its "+
				"administrator", recv.ID, plan.requestID, fx.openIDs[s.Operator])
		}
		if phase != phaseOpen {
			return sgFailf("app %q's entry for request_id %q moved to phase %d on a refused %s, want it left open",
				recv.ID, plan.requestID, phase, s.Op)
		}
	}
	return ""
}

// p13CheckLogIdentity judges the log line of a refusal (requirements 10.2, 14.5)
// and the silence of every other step.
//
// A refused broadcast must produce exactly ONE line carrying a `reject` field,
// and its parsed fields must name the RECEIVING App — never the App_ID injected
// into the payload. The judgement is field EQUALITY via testutil.ParseLogFields,
// and ParseLogFieldsMulti proves the line carries exactly one `app` key, so a
// second identity cannot hide on the same line.
//
// Once that line is proved to exist, neither it nor anything else captured for
// the step may carry an 8-byte window of either App's four credentials
// (requirements 2.28, 3.22, 14.4): the refusal is exactly the moment an
// identity from the OTHER App is on the table, so both Apps' values are
// searched.
func p13CheckLogIdentity(t testing.TB, logs *testutil.LogBuffer, s p13Step, plan p13Plan,
	recv config.App, resp *callback.CardActionTriggerResponse, secrets []string) string {

	var rejects []string
	lines := logs.Lines()
	for _, line := range lines {
		if _, ok := testutil.ParseLogFields(line)["reject"]; ok {
			rejects = append(rejects, line)
		}
	}

	if !p13Refused(s, plan) {
		if len(rejects) != 0 {
			return sgFailf("logged a refusal although the operation was authorized: %q", rejects)
		}
		return ""
	}

	if len(rejects) != 1 {
		return sgFailf("produced %d log lines carrying a reject field, want exactly 1; captured %q",
			len(rejects), lines)
	}
	line := rejects[0]
	if got := len(testutil.ParseLogFieldsMulti(line)["app"]); got != 1 {
		return sgFailf("refusal line %q parses out %d app fields, want exactly 1", line, got)
	}
	fields := testutil.ParseLogFields(line)
	for _, check := range []struct{ key, want string }{
		// An operator who is the administrator of the OTHER App is still
		// "unauthorized" here, and never "no_admin": both Apps have an administrator
		// configured (requirement 10.17's ordering).
		{"reject", rejectUnauthorized},
		{"app", recv.ID},
		{"app_name", recv.Name},
		{"event_type", evTypeCardAction},
	} {
		if got := fields[check.key]; got != check.want {
			return sgFailf("refusal line %q has %s=%q, want %q", line, check.key, got, check.want)
		}
	}
	// A refusal still answers the operator, so the platform does not redeliver.
	if resp == nil {
		return sgFailf("a refused %s returned no card response, want the refusal toast", s.Op)
	}
	return rejScanRefusal(t, line, logs.Entries(), secrets)
}

// p13Refused reports whether the step is a broadcast refusal: a confirm or a
// cancel by an operator who is not the receiving App's administrator. It is the
// one step shape whose log carries a `reject` line (via logReject).
func p13Refused(s p13Step, plan p13Plan) bool {
	return (s.Op == p13OpBroadcastConfirm || s.Op == p13OpBroadcastCancel) && !plan.authorized
}

// ---------------------------------------------------------------------------
// Refusal lines carry no credential window (requirements 2.28, 3.22, 14.4)
// ---------------------------------------------------------------------------

// TestTrustedSourceRefusalLinesCarryNoCredentialWindow replays a FIXED Property
// 13 scenario made only of refused broadcasts — confirm and cancel, on both
// Apps' connections, each by the OTHER App's administrator, with the other App's
// App_ID, the other open_id, a random and an over-long value injected into
// different subsets of the payload sites — through the property's own step
// judge, on Apps carrying fixed-seed samples in all four credential fields. Every
// step must pass the property's full judgement, which for a refusal ends in the
// 8-byte window search over the logReject line and the whole capture.
//
// It is named so the observation command of requirement 2.28
// (`-run '^TestDispatch|^TestTrustedSource'`) selects it — the property's own
// name is not selected by that pattern. The scan counter is the anti-vacuity
// guard: every step here is a refusal, so every step must have been scanned.
//
// Validates: Requirements 2.28, 3.22
func TestTrustedSourceRefusalLinesCarryNoCredentialWindow(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	params := rejFixedParams()

	s := p13Scenario{
		// Mutual prefixes, in ascending byte order as config.Apps() returns them.
		AppIDs:  [p13Apps]string{"a", "ab"},
		OpenIDs: [p13Apps]string{"ou_p13_refusal_admin_0", "ou_p13_refusal_admin_1"},
		Steps: []p13Step{
			{Op: p13OpBroadcastConfirm, Kind: sgKindCard, Recv: 0, Operator: 1,
				Sites: p13SiteValue | p13SiteFormValue, Inject: p13InjOtherAppID, Lang: config.LangEN},
			{Op: p13OpBroadcastCancel, Kind: sgKindCard, Recv: 1, Operator: 0,
				Sites: p13SiteValue | p13SiteFormValue | p13SiteEventKey, Inject: p13InjOtherOpenID, Lang: config.LangEN},
			{Op: p13OpBroadcastConfirm, Kind: sgKindCard, Recv: 1, Operator: 0,
				Sites: 0, Inject: p13InjLong, Lang: config.LangZH},
			{Op: p13OpBroadcastCancel, Kind: sgKindCard, Recv: 0, Operator: 1,
				Sites: p13SiteValue, Inject: p13InjRandom, Lang: config.LangZH},
		},
	}
	for i := range s.Credentials {
		s.Credentials[i] = rejDrawCredentials(params)
	}
	t.Logf("credential seed %#x, sample lengths %v", rejCredentialSeed,
		[][4]int{rejLens(s.Credentials[0]), rejLens(s.Credentials[1])})

	cov := &p13Coverage{}
	if msg := p13RunScenario(t, logs, s, cov); msg != "" {
		t.Fatal(msg)
	}
	if cov.refused != len(s.Steps) || cov.leakScans != len(s.Steps) {
		t.Errorf("refused %d and window-scanned %d of %d steps, want every step refused and scanned",
			cov.refused, cov.leakScans, len(s.Steps))
	}
}
