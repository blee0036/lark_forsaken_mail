package lark

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/testutil"
)

// This file owns Property 15 — "Startup_Gate safety and the fixed check order".
//
// The claim has four independent parts, and one property run asserts all four on
// every sample:
//
//	(a) SAFETY. Every message / menu / card event that arrives BEFORE the
//	    Startup_Gate opens is refused with a RETRYABLE error (a card callback with
//	    `(nil, retryable error)`) and never with a success no-op, no matter how
//	    many Apps already reached `ready` or whether the SMTP listener bound
//	    (requirements 9.13, 13.13). Because the refusal happens before any
//	    business processing, the seven tables of requirement 5.4 are byte-identical
//	    before and after the whole sequence and NO App's Sender and NO App's
//	    Uploader is ever called — which is also why a startup rollback can never
//	    have to undo an event-driven write, a sent message or a finished upload
//	    (requirement 9.15).
//	(b) MONOTONICITY. IsOpen() never goes from true back to false, and it turns
//	    true only after "every App ready" AND "SMTP bound" both hold
//	    (requirement 9.14). The transition is driven concurrently with readers, so
//	    the claim is checked under the race detector too.
//	(c) ORDER. For all FOUR combinations of (Startup_Gate state × that App's event
//	    admission state), the sentinel error and the `reject=` identifier uniquely
//	    name the gate that refused first, and the order is Startup_Gate FIRST:
//	    (closed, closed) is reported as a startup refusal, never as a shutdown one
//	    (requirements 9.16, 13.9, 14.5).
//	(d) NON-VACUITY. On the samples where the gate legitimately opens, one control
//	    event goes through the very same wrapper chain and IS processed (it binds a
//	    domain and replies), proving the refusals above were caused by the gate and
//	    not by a fixture that cannot process anything at all (requirement 15.19).
//
// How the world is built: one sample is a real multi-App deployment — a loaded
// two-to-four-App configuration, ONE migrated database seeded in all seven
// tables, ONE IO whose App_Registry carries a recording Sender and a counting
// Uploader per App, and one Bot per App wired exactly as the Bot_Manager wires
// them (newBot + ONE Startup_Gate + ONE dedup cache + ONE pending-broadcast
// store). Events are dispatched through the production wrappers around the
// production handlers (`wrapEvent(b, b.onMessage)` etc., what buildDispatcher
// builds), so a leaked event really would write to the database and really would
// send — that is what makes assertion (a) meaningful rather than tautological.
//
// Readiness is driven by calling each Bot's own signalReady, and the gate-open
// decision mirrors main's step ④ ("StartAll returned, SMTP bound ⇒ gate.Open()"),
// with "every App ready" read back from the Bots' own state machines rather than
// from the generator.
//
// Log judgements parse `key=value` fields and compare for EQUALITY
// (testutil.ParseLogFields), never with strings.Contains: a valid App_ID may be a
// single byte, so a substring judgement would produce false positives on domains,
// prose and other App_IDs (requirement 15.26).

// ---------------------------------------------------------------------------
// Bounds, pools and fixed identities
// ---------------------------------------------------------------------------

const (
	// sgMinApps / sgMaxApps are Property 15's App-count range. One App is
	// included on purpose: the Startup_Gate is process-level, so its claims must
	// hold for a single-App deployment too.
	sgMinApps = 1
	sgMaxApps = 4

	// sgMinEvents / sgMaxEvents bound the pre-open event sequence.
	sgMinEvents = 1
	sgMaxEvents = 30

	// sgMaxTick is the last tick of the simulated pre-open timeline. Ticks are
	// the discrete "moments" at which an App becomes ready and at which events
	// arrive, which is how "any number of Apps already ready" is expressed
	// without real time.
	sgMaxTick = 4

	// sgNeverReady marks an App that never reports readiness within the timeline,
	// i.e. the startup-timeout / failed-App case in which the gate must stay shut.
	sgNeverReady = -1

	// sgMinSuccessfulTests is the number of samples the property must survive.
	sgMinSuccessfulTests = 100

	// sgGateReaders / sgGateReads size the concurrent monotonicity probe run
	// across the single closed->open transition.
	sgGateReaders = 4
	sgGateReads   = 64
)

// Fixed identities. The seeded user shares one open_id across every App on
// purpose: the pre-state then contains rows that differ ONLY in app_id, so any
// leaked write shows up as a row-level difference rather than a whole new user.
const (
	sgSeedOpenID    = "ou_sg_seed"
	sgAdminOpenID   = "ou_sg_admin"
	sgControlOpenID = "ou_sg_control"
	sgControlDomain = "sg-control.example"
	sgSeedRequestID = "sg-seed-request"
	sgBlockedDomain = "sg-blocked.example"
)

// sgEventIDPool is the event_id pool. The empty id models a header-less frame
// (non-dedupable pass-through), and the three named ids repeat within a sequence
// so a REPLAY of an already-refused (App_ID, event_id) is exercised: a refused
// event must never have been recorded as "done", so the replay must be refused
// again rather than mirrored as a success no-op (requirement 13.13).
var sgEventIDPool = []string{"", "sg-e1", "sg-e2", "sg-e3"}

// ---------------------------------------------------------------------------
// Scenario
// ---------------------------------------------------------------------------

// sgEventKind is one of the three subscribed event types requirement 9.13 names.
type sgEventKind int

const (
	sgKindMessage sgEventKind = iota
	sgKindMenu
	sgKindCard
)

// sgEventKinds is the iteration order used wherever all three kinds must be
// covered.
var sgEventKinds = []sgEventKind{sgKindMessage, sgKindMenu, sgKindCard}

// String names the kind for failure messages.
func (k sgEventKind) String() string {
	switch k {
	case sgKindMessage:
		return "message"
	case sgKindMenu:
		return "menu"
	default:
		return "card"
	}
}

// eventType is the value the rejection log line must carry in `event_type=`
// (requirement 14.5). These frames carry no header event type, so the wrapper
// falls back to the static name of the subscribed event.
func (k sgEventKind) eventType() string {
	switch k {
	case sgKindMessage:
		return "im.message.receive_v1"
	case sgKindMenu:
		return "application.bot.menu_v6"
	default:
		return "card.action.trigger"
	}
}

// sgEvent is one inbound frame: which App's connection received it, when it
// arrived, its event_id, and which side-effecting payload it carries.
type sgEvent struct {
	Kind     sgEventKind
	App      int    // index into the fixture's Apps
	Tick     int    // arrival moment inside the pre-open timeline
	EventID  string // from sgEventIDPool, "" included
	Payload  int    // selector into the per-kind payload table
	Domain   string // generated domain used by the message / card payloads
	Operator string // trusted event sender; sometimes the App's administrator
}

// sgScenario is one sample: the App set, each App's readiness moment, whether
// SMTP bound, the pre-open event sequence, and which App the four-combination
// probe runs on.
type sgScenario struct {
	AppIDs    []string
	ReadyAt   []int // per App: tick of signalReady, or sgNeverReady
	SMTPBound bool
	Events    []sgEvent
	ProbeApp  int
}

// sgCombo is one point of the (Startup_Gate × per-App admission) state space.
type sgCombo struct{ GateOpen, AdmissionOpen bool }

// sgCombos enumerates the four combinations of requirement 9.16. Every sample
// exercises all four, so the mapping "combination -> (sentinel, reject reason)"
// is asserted as a total function rather than sampled.
var sgCombos = []sgCombo{
	{GateOpen: false, AdmissionOpen: true},  // startup phase, App admitting
	{GateOpen: false, AdmissionOpen: false}, // both shut: the ORDER decides
	{GateOpen: true, AdmissionOpen: false},  // shutdown phase
	{GateOpen: true, AdmissionOpen: true},   // running phase: event is processed
}

// ---------------------------------------------------------------------------
// Payload tables — every payload WOULD have an observable effect if it ran
// ---------------------------------------------------------------------------

// sgMessageText returns the text command of a message frame. Each variant either
// writes a user-scoped row or sends a reply, so a leak past the gate cannot be
// silent.
func sgMessageText(ev sgEvent) string {
	switch ev.Payload % 6 {
	case 0:
		return "/bind " + ev.Domain
	case 1:
		return "/unbind " + ev.Domain
	case 2:
		return "/block_sender spam@" + ev.Domain
	case 3:
		return "/lang zh"
	case 4:
		return "/send_all sg broadcast"
	default:
		return "" // welcome flow: sends a card
	}
}

// sgMenuKey returns the bot-menu event_key of a menu frame.
func sgMenuKey(ev sgEvent) string {
	switch ev.Payload % 5 {
	case 0:
		return menuKeyQuickStart // allocates a default domain: two table writes
	case 1:
		return menuKeyMyDomains
	case 2:
		return menuKeyBlockMgmt
	case 3:
		return menuKeySendAll
	default:
		return menuKeyLang
	}
}

// sgCardValue returns the structured callback value of a card frame. appIndex
// selects the seeded domain of the receiving App, so the dismiss_yes variant
// targets a row that really exists and would really be deleted.
func sgCardValue(ev sgEvent, appIndex int) map[string]interface{} {
	switch ev.Payload % 5 {
	case 0:
		return map[string]interface{}{"action": actionQuickStart}
	case 1:
		return map[string]interface{}{"action": actionBlockSender, "target": "spam@" + ev.Domain}
	case 2:
		return map[string]interface{}{"action": actionSetLang, "lang": config.LangZH}
	case 3:
		return map[string]interface{}{"action": actionDismissYes, "domain": sgSeedDomain(appIndex)}
	default:
		return map[string]interface{}{"action": actionBroadcastConfirm, "request_id": sgSeedRequestID}
	}
}

// sgSeedDomain is the seeded domain of the App at appIndex. It is derived from
// the INDEX rather than the App_ID because an App_ID may be 64 bytes long and may
// contain '_', neither of which is a legal DNS label.
func sgSeedDomain(appIndex int) string { return fmt.Sprintf("sg-seed-%d.example", appIndex) }

// ---------------------------------------------------------------------------
// Event builders — the header-carrying variants of dispatch_test.go's builders
// ---------------------------------------------------------------------------

// sgHeader is the payload header the gate machinery reads: only the event_id
// matters here (the Lark app id is left empty, which requirement 9.3 explicitly
// does NOT treat as a mismatch, so no sample is refused for the wrong reason).
func sgHeader(eventID string) *larkevent.EventV2Base {
	return &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: eventID}}
}

func sgMessageEvent(openID, text, eventID string) *larkim.P2MessageReceiveV1 {
	ev := p2pMessage(openID, text)
	ev.EventV2Base = sgHeader(eventID)
	return ev
}

func sgMenuEvent(openID, key, eventID string) *larkapplication.P2BotMenuV6 {
	ev := botMenu(openID, key)
	ev.EventV2Base = sgHeader(eventID)
	return ev
}

func sgCardEvent(openID string, value map[string]interface{}, eventID string) *callback.CardActionTriggerEvent {
	ev := cardAction(openID, value)
	ev.EventV2Base = sgHeader(eventID)
	return ev
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// sgUploader is a counting Uploader. Property 15 claims no App's Uploader is
// called at all before the gate opens, which needs a registered Uploader to be
// observable — a nil one would make the claim vacuous.
type sgUploader struct{ calls atomic.Int64 }

func (u *sgUploader) UploadHTML(context.Context, string) (string, error) {
	u.calls.Add(1)
	return "sg-uuid", nil
}

// sgFixture is one sample's deployment: the loaded configuration, the migrated
// and seeded database, an independent observation pool, the IO with a complete
// App_Registry, the ONE process-level Startup_Gate (initially CLOSED) and one Bot
// per App.
//
// The observation pool exists because testutil.SnapshotAllTables takes a *sql.DB
// while db.DB keeps its own unexported, and because the pre/post comparison
// should read the database through a path the code under test cannot influence.
type sgFixture struct {
	cfg    *config.Config
	d      *db.DB
	raw    *sql.DB
	io     *appio.IO
	gate   *StartupGate
	shared sharedDeps
	cache  *dedup.Cache
	apps   []config.App
	bots   []*Bot
	recs   []*recordedSends
	ups    []*sgUploader
}

// newSgFixture builds one sample's world in the production startup order:
// config -> DB -> migrate -> seed -> IO -> SetContexts -> Init -> construct every
// Bot -> register every App's runtime. The registry is complete before the first
// event is dispatched, mirroring requirement 9.5.
//
// The Startup_Gate is left CLOSED: that is the state the process is in for the
// whole startup phase, and the state this property is about.
func newSgFixture(t *testing.T, appIDs []string) *sgFixture {
	t.Helper()
	ctx := context.Background()

	dataDir := filepath.ToSlash(t.TempDir())
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(sgConfigJSON(dataDir, appIDs)), 0o644); err != nil {
		t.Fatalf("sg: write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("sg: config.Load: %v", err)
	}

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("sg: db.New: %v", err)
	}
	// db.New creates no tables: all DDL belongs to the Migrator.
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("sg: Migrate: %v", err)
	}

	fx := &sgFixture{cfg: cfg, d: database, gate: NewStartupGate(), apps: cfg.Apps()}
	for i, app := range fx.apps {
		sgSeedApp(ctx, t, database, app, i)
	}

	// The "sqlite" driver is registered by internal/db's blank import, which this
	// package already depends on, so the observation pool needs no direct driver
	// dependency here.
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		_ = database.Close()
		t.Fatalf("sg: open observation pool: %v", err)
	}
	fx.raw = raw

	fx.io = appio.NewWithRegistry(cfg, database, appio.NewAppRegistry())
	fx.io.SetContexts(ctx)
	if err := fx.io.Init(ctx); err != nil {
		fx.close()
		t.Fatalf("sg: io.Init: %v", err)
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
	fx.io.SetBroadcastFinalizer(pendingReleaser{store: fx.shared.PendingBc})

	for _, app := range fx.apps {
		b, err := newBot(ctx, cfg, app, fx.io, fx.gate, fx.shared)
		if err != nil {
			fx.close()
			t.Fatalf("sg: newBot(%s): %v", app.ID, err)
		}
		rec := &recordedSends{}
		// The Bot's own Sender and the one registered under its App_ID are the
		// SAME instance, so a reply and a broadcast fan-out are both recorded —
		// and no send can escape to the network.
		b.sender = recordingSender(rec)
		up := &sgUploader{}
		if err := fx.io.Registry().Register(&appio.AppRuntime{App: app, Sender: b.sender, Uploader: up}); err != nil {
			fx.close()
			t.Fatalf("sg: register app %s: %v", app.ID, err)
		}
		fx.bots = append(fx.bots, b)
		fx.recs = append(fx.recs, rec)
		fx.ups = append(fx.ups, up)
	}
	return fx
}

// close releases the sample's world. Each sample closes its own rather than
// deferring to the end of the test, so a 100-sample run does not accumulate a
// hundred SQLite pools, checkpoint tickers and dedup janitors.
func (fx *sgFixture) close() {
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

// sgConfigJSON renders an N-App configuration. Every App declares its own
// credentials, its own platform (alternating, so a sample is a cross-platform
// deployment per requirement 1.13), its own upload endpoint (so a registered
// Uploader is the production shape) and the same administrator open_id, which
// makes the /send_all and broadcast_confirm payloads reach an authorized path if
// they ever ran.
//
// App_IDs contain only [a-z0-9_-] (requirement 2.1), and every value is written
// with %q, so no sample can produce malformed JSON.
func sgConfigJSON(dataDir string, appIDs []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"default_lang":%q,"data_dir":%q,"mail_domain":%q,"apps":[`,
		config.LangEN, dataDir, "mx.sg.test")
	for i, id := range appIDs {
		if i > 0 {
			b.WriteString(",")
		}
		platform := config.PlatformFeishu
		if i%2 == 1 {
			platform = config.PlatformLark
		}
		fmt.Fprintf(&b, `{"id":%q,"name":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,`+
			`"app_id":%q,"app_secret":%q,"verification_token":%q,"admin_open_id":%q,`+
			`"upload_url":%q,"upload_token":%q}`,
			id, fmt.Sprintf("sg-app-%d", i), platform,
			fmt.Sprintf("sg%d.mx.test", i), fmt.Sprintf("sg%d.alloc.test", i),
			fmt.Sprintf("cli_sg_%d", i), fmt.Sprintf("sg-secret-%d", i),
			fmt.Sprintf("sg-token-%d", i), sgAdminOpenID,
			fmt.Sprintf("https://upload-%d.sg.test", i), fmt.Sprintf("sg-upload-token-%d", i))
	}
	b.WriteString(`]}`)
	return b.String()
}

// sgSeedApp fills all seven tables of requirement 5.4 for one App, straight
// through the db layer (not through the code under test), so the pre-state exists
// before the routing map is loaded and is not itself a product of the gates.
func sgSeedApp(ctx context.Context, t *testing.T, d *db.DB, app config.App, appIndex int) {
	t.Helper()
	domain := sgSeedDomain(appIndex)
	if err := d.InsertDomain(ctx, domain, app.ID, sgSeedOpenID); err != nil {
		t.Fatalf("sg: seed domain %s for %s: %v", domain, app.ID, err)
	}
	if _, err := d.BindDefaultDomainTx(ctx, app.ID, sgSeedOpenID, app.DefaultMailDomain); err != nil {
		t.Fatalf("sg: seed default domain for %s: %v", app.ID, err)
	}
	if err := d.InsertBlockSender(ctx, app.ID, sgSeedOpenID, "spam@"+sgBlockedDomain); err != nil {
		t.Fatalf("sg: seed blocked sender for %s: %v", app.ID, err)
	}
	if err := d.InsertBlockDomain(ctx, app.ID, sgSeedOpenID, sgBlockedDomain); err != nil {
		t.Fatalf("sg: seed blocked domain for %s: %v", app.ID, err)
	}
	if err := d.InsertBlockReceiver(ctx, app.ID, sgSeedOpenID, "alice@"+domain); err != nil {
		t.Fatalf("sg: seed blocked receiver for %s: %v", app.ID, err)
	}
	if err := d.SetUserLang(ctx, app.ID, sgSeedOpenID, config.LangZH, db.LangSourceManual); err != nil {
		t.Fatalf("sg: seed lang for %s: %v", app.ID, err)
	}
	if _, _, err := d.CreateBroadcastJob(ctx, app.ID, sgSeedRequestID, "sg seed broadcast"); err != nil {
		t.Fatalf("sg: seed broadcast job for %s: %v", app.ID, err)
	}
}

// ---------------------------------------------------------------------------
// Generator
// ---------------------------------------------------------------------------

// sgGenScenario draws one sgScenario. Values come only from the gopter RNG, so a
// sample is reproducible from its seed. No shrinker is attached: shrinking would
// have to keep the App set, the per-App ready ticks and the events' App indices
// consistent, and a shrunk scenario whose App list no longer covers the chosen
// indices could not express the property at all.
func sgGenScenario() gopter.Gen {
	appIDGen, openIDGen, domainGen := testutil.GenAppID(), testutil.GenOpenID(), testutil.GenDomain()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(sgDrawScenario(params, appIDGen, openIDGen, domainGen), gopter.NoShrinker)
	}
}

// sgDrawScenario draws the App count, the App_IDs, each App's readiness moment,
// the SMTP bind outcome, the event sequence and the probe App.
//
// One App in four never becomes ready and SMTP binds only half the time, so the
// samples split between "the gate legitimately opens at the end" and "the gate
// must stay shut" (the rollback case of requirement 9.15).
func sgDrawScenario(params *gopter.GenParameters, appIDGen, openIDGen, domainGen gopter.Gen) sgScenario {
	rng := params.Rng
	n := sgMinApps + rng.Intn(sgMaxApps-sgMinApps+1)

	s := sgScenario{
		AppIDs:    sgDrawDistinct(params, appIDGen, n),
		ReadyAt:   make([]int, n),
		SMTPBound: rng.Intn(2) == 0,
		ProbeApp:  rng.Intn(n),
	}
	for i := range s.ReadyAt {
		if rng.Intn(4) == 0 {
			s.ReadyAt[i] = sgNeverReady
			continue
		}
		s.ReadyAt[i] = rng.Intn(sgMaxTick + 1)
	}

	count := sgMinEvents + rng.Intn(sgMaxEvents-sgMinEvents+1)
	s.Events = make([]sgEvent, 0, count)
	for i := 0; i < count; i++ {
		operator := sgAdminOpenID
		if rng.Intn(10) >= 3 {
			operator = sgDrawString(params, openIDGen)
		}
		s.Events = append(s.Events, sgEvent{
			Kind:     sgEventKind(rng.Intn(len(sgEventKinds))),
			App:      rng.Intn(n),
			Tick:     rng.Intn(sgMaxTick + 1),
			EventID:  sgEventIDPool[rng.Intn(len(sgEventIDPool))],
			Payload:  rng.Intn(6),
			Domain:   sgDrawString(params, domainGen),
			Operator: operator,
		})
	}
	return s
}

// sgDrawDistinct draws n DISTINCT App_IDs. Distinctness matters twice over: the
// configuration rejects a duplicate `id` (requirement 2.2), and an assertion that
// parses `app=<App_ID>` out of a log line can only attribute a rejection when the
// App_IDs differ. The indexed fallback keeps the draw terminating while staying
// inside requirement 2.1's shape.
func sgDrawDistinct(params *gopter.GenParameters, g gopter.Gen, n int) []string {
	out := make([]string, 0, n)
	seen := make(map[string]bool, n)
	for i := 0; len(out) < n; i++ {
		id := sgDrawString(params, g)
		if id == "" || seen[id] {
			id = fmt.Sprintf("sg-app-%d", i)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// sgDrawString retrieves one string from a string generator.
func sgDrawString(params *gopter.GenParameters, g gopter.Gen) string {
	value, ok := g(params).Retrieve()
	if !ok {
		return ""
	}
	s, _ := value.(string)
	return s
}

// ---------------------------------------------------------------------------
// Coverage
// ---------------------------------------------------------------------------

// sgCoverage counts the paths a run actually reached, so the run reports whether
// it exercised the interesting shapes instead of passing on 100 samples of the
// same trivial one. gopter runs a property's samples sequentially in the calling
// goroutine, so plain counters are safe.
type sgCoverage struct {
	samples   int
	apps      int
	events    int
	kinds     [3]int
	combos    []int
	replays   int
	opened    int
	notOpened int
	controls  int
}

func (c *sgCoverage) log(t *testing.T) {
	t.Helper()
	t.Logf("COVERAGE samples=%d apps=%d pre-open-events=%d (message=%d menu=%d card=%d) "+
		"event_id-replays=%d gate-opened=%d gate-stayed-shut=%d controls=%d combos=%v",
		c.samples, c.apps, c.events, c.kinds[sgKindMessage], c.kinds[sgKindMenu], c.kinds[sgKindCard],
		c.replays, c.opened, c.notOpened, c.controls, c.combos)
}

// sgParams returns the gopter parameters for this file.
func sgParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = sgMinSuccessfulTests
	return params
}

// sgFailf builds the non-empty string a gopter check function returns to falsify
// the property. The empty string means the property held for the sample.
func sgFailf(format string, args ...interface{}) string {
	return fmt.Sprintf(format, args...)
}

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestStartupGateSafetyAndOrderProperty is Property 15.
//
// Validates: Requirements 9.13, 9.14, 9.15, 9.16, 13.9, 13.13, 14.5
//
// Feature: multi-app-support, Property 15: 对于任意在 Startup_Gate 打开之前到达的消息 / 菜单 / 卡片事件序列（无论有多少 App 已进入 ready、SMTP 是否已绑定），每个事件都返回可重试错误（卡片回调返回 (nil, 可重试错误)）、不返回成功 no-op；序列执行前后数据库七张表的行数与内容完全相等；任何 App 的 Sender 与任何 Uploader 的调用次数均为 0。
func TestStartupGateSafetyAndOrderProperty(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	cov := &sgCoverage{combos: make([]int, len(sgCombos))}

	properties := gopter.NewProperties(sgParams())
	properties.Property("no event is processed before the Startup_Gate opens, IsOpen is "+
		"monotone, and the gate that refused first is uniquely identified", prop.ForAll(
		func(s sgScenario) string { return sgRunScenario(t, logs, s, cov) },
		sgGenScenario(),
	))
	properties.TestingRun(t)

	cov.log(t)
}

// sgRunScenario replays one sample and returns "" when the property held, or the
// failure message gopter should report.
func sgRunScenario(t *testing.T, logs *testutil.LogBuffer, s sgScenario, cov *sgCoverage) string {
	t.Helper()
	ctx := context.Background()

	fx := newSgFixture(t, s.AppIDs)
	defer fx.close()

	cov.samples++
	cov.apps += len(fx.apps)
	cov.events += len(s.Events)

	before := testutil.SnapshotAllTables(t, fx.raw)

	// --- ① the pre-open timeline (requirements 9.13, 13.13, 14.5) ------------
	if msg := sgRunTimeline(ctx, t, logs, fx, s, cov); msg != "" {
		return msg
	}

	// --- ② the gate-open decision (requirement 9.14) -------------------------
	want, msg := sgOpenDecision(fx, s)
	if msg != "" {
		return msg
	}
	if want {
		cov.opened++
	} else {
		cov.notOpened++
	}

	// --- ③ the four (gate × admission) combinations (requirements 9.16, 13.9) -
	if msg := sgRunCombos(ctx, t, logs, fx, s, cov); msg != "" {
		return msg
	}

	// --- ④ nothing at all happened (requirements 9.15, 13.13) ----------------
	after := testutil.SnapshotAllTables(t, fx.raw)
	if !before.Equal(after) {
		return sgFailf("the database changed although no event was ever admitted:\n%s", before.Diff(after))
	}
	for i, rec := range fx.recs {
		if n := rec.count(); n != 0 {
			return sgFailf("app %q Sender was called %d times before the Startup_Gate opened, want 0",
				fx.apps[i].ID, n)
		}
	}
	for i, up := range fx.ups {
		if n := up.calls.Load(); n != 0 {
			return sgFailf("app %q Uploader was called %d times before the Startup_Gate opened, want 0",
				fx.apps[i].ID, n)
		}
	}

	// --- ⑤ non-vacuity: with the gate open the same chain DOES process --------
	if want {
		if msg := sgRunControl(ctx, t, logs, fx); msg != "" {
			return msg
		}
		cov.controls++
	}
	return ""
}

// sgRunTimeline replays the readiness signals and the event sequence tick by
// tick with the Startup_Gate CLOSED throughout, asserting that every event is
// refused as a retryable startup refusal and that the gate never reports open.
func sgRunTimeline(ctx context.Context, t *testing.T, logs *testutil.LogBuffer, fx *sgFixture, s sgScenario, cov *sgCoverage) string {
	t.Helper()
	seen := make(map[string]bool, len(s.Events))

	for tick := 0; tick <= sgMaxTick; tick++ {
		for i, at := range s.ReadyAt {
			if at == tick {
				// Readiness is signalled on the Bot's own state machine, exactly as
				// the SDK's OnReady callback would (requirement 9.10).
				fx.bots[i].signalReady()
			}
		}
		if fx.gate.IsOpen() {
			return sgFailf("the Startup_Gate reported open at tick %d, before the startup decision", tick)
		}
		for _, ev := range s.Events {
			if ev.Tick != tick {
				continue
			}
			cov.kinds[ev.Kind]++
			key := fmt.Sprintf("%d/%s", ev.App, ev.EventID)
			if ev.EventID != "" && seen[key] {
				cov.replays++
			}
			seen[key] = true

			if msg := sgCheckRefused(ctx, logs, fx, ev); msg != "" {
				return msg
			}
			if fx.gate.IsOpen() {
				return sgFailf("the Startup_Gate reported open after a %s event at tick %d", ev.Kind, tick)
			}
		}
	}
	return ""
}

// sgCheckRefused dispatches one event through EXACTLY the wrapper chain
// buildDispatcher wires in production — the real business handler behind the two
// gates — and asserts the refusal contract: a retryable sentinel (never nil,
// never a success no-op), a nil card for a card callback, and exactly one log
// line whose parsed fields name this App and the startup gate.
func sgCheckRefused(ctx context.Context, logs *testutil.LogBuffer, fx *sgFixture, ev sgEvent) string {
	b, app := fx.bots[ev.App], fx.apps[ev.App]
	logs.Reset()

	var err error
	var resp *callback.CardActionTriggerResponse
	switch ev.Kind {
	case sgKindMessage:
		err = wrapEvent(b, b.onMessage)(ctx, sgMessageEvent(ev.Operator, sgMessageText(ev), ev.EventID))
	case sgKindMenu:
		err = wrapEvent(b, b.onBotMenu)(ctx, sgMenuEvent(ev.Operator, sgMenuKey(ev), ev.EventID))
	default:
		resp, err = b.wrapCardEvent(b.onCardAction)(ctx, sgCardEvent(ev.Operator, sgCardValue(ev, ev.App), ev.EventID))
	}

	if err == nil {
		return sgFailf("app %q %s event before the gate opened returned a success no-op (nil error), "+
			"want a retryable error", app.ID, ev.Kind)
	}
	if !errors.Is(err, errStartupGateClosed) {
		return sgFailf("app %q %s event before the gate opened returned %v, want errStartupGateClosed",
			app.ID, ev.Kind, err)
	}
	// The two sentinels are distinct concerns: a startup refusal must not also
	// satisfy the shutdown one (requirements 9.16, 14.5).
	if errors.Is(err, errShuttingDown) {
		return sgFailf("app %q %s event: the startup refusal also matches errShuttingDown, "+
			"so the two phases are indistinguishable", app.ID, ev.Kind)
	}
	if ev.Kind == sgKindCard && resp != nil {
		return sgFailf("app %q card callback before the gate opened returned card %+v, want nil", app.ID, resp)
	}
	return sgCheckRejectLog(logs, app, ev.Kind, rejectStartupGate)
}

// sgCheckRejectLog asserts the captured output carries exactly ONE line with a
// `reject` field and that its parsed fields equal the expected App_ID, App name,
// event type and reason (requirement 14.5).
//
// Fields are compared for EQUALITY after parsing, never with strings.Contains: a
// valid App_ID may be one byte long, so a substring judgement would match inside
// domains, prose and other App_IDs (requirement 15.26).
func sgCheckRejectLog(logs *testutil.LogBuffer, app config.App, kind sgEventKind, wantReason string) string {
	lines := logs.Lines()
	var hits []string
	for _, line := range lines {
		if _, ok := testutil.ParseLogFields(line)["reject"]; ok {
			hits = append(hits, line)
		}
	}
	if len(hits) != 1 {
		return sgFailf("app %q %s event produced %d log lines carrying a reject field, want exactly 1; captured %q",
			app.ID, kind, len(hits), lines)
	}
	fields := testutil.ParseLogFields(hits[0])
	multi := testutil.ParseLogFieldsMulti(hits[0])
	if got := len(multi["app"]); got != 1 {
		return sgFailf("rejection line %q parses out %d app fields, want exactly 1", hits[0], got)
	}
	for _, check := range []struct{ key, want string }{
		{"reject", wantReason},
		{"app", app.ID},
		{"app_name", app.Name},
		{"event_type", kind.eventType()},
	} {
		if got := fields[check.key]; got != check.want {
			return sgFailf("rejection line %q has %s=%q, want %q", hits[0], check.key, got, check.want)
		}
	}
	return ""
}

// sgCheckNoRejectLog asserts nothing in the captured output claims a rejection.
func sgCheckNoRejectLog(logs *testutil.LogBuffer, what string) string {
	for _, line := range logs.Lines() {
		if fields := testutil.ParseLogFields(line); fields["reject"] != "" {
			return sgFailf("%s logged a rejection (%s) although the event must be processed: %q",
				what, fields["reject"], line)
		}
	}
	return ""
}

// sgOpenDecision performs the startup decision the way main does at step ④:
// the gate opens if and only if EVERY App reported ready AND the SMTP listener
// bound (requirement 9.14). "Every App ready" is read back from the Bots' own
// state machines, not from the generator, so the condition is observed rather
// than assumed.
//
// The transition runs CONCURRENTLY with readers, so monotonicity (never true then
// false again) is asserted under the race detector as well. A second Open proves
// idempotence, and the absence of any Close method makes the one-way direction a
// compile-time property.
func sgOpenDecision(fx *sgFixture, s sgScenario) (bool, string) {
	allReady := true
	for _, b := range fx.bots {
		if readyState(b.state.Load()) != stReady {
			allReady = false
			break
		}
	}
	want := allReady && s.SMTPBound

	regressed := make([]bool, sgGateReaders)
	var wg sync.WaitGroup
	for r := 0; r < sgGateReaders; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			sawOpen := false
			for k := 0; k < sgGateReads; k++ {
				switch open := fx.gate.IsOpen(); {
				case open:
					sawOpen = true
				case sawOpen:
					regressed[r] = true
				}
			}
		}(r)
	}
	if want {
		fx.gate.Open()
	}
	wg.Wait()

	for r, bad := range regressed {
		if bad {
			return want, sgFailf("reader %d observed IsOpen() go from true back to false: the gate is not one-way", r)
		}
	}
	if got := fx.gate.IsOpen(); got != want {
		return want, sgFailf("IsOpen() = %t after the startup decision (all apps ready=%t, smtp bound=%t), want %t",
			got, allReady, s.SMTPBound, want)
	}
	if want {
		fx.gate.Open() // idempotent
		if !fx.gate.IsOpen() {
			return want, sgFailf("IsOpen() = false after a second Open(): the gate is not idempotent")
		}
	}
	return want, ""
}

// sgRunCombos asserts the FIXED check order over all four (Startup_Gate ×
// per-App admission) combinations (requirements 9.16, 13.9, 14.5).
//
// Each combination gets its own gate and its own Bot for the probe App, because
// both switches are one-way: a Startup_Gate cannot be closed again and an
// admission gate cannot be reopened, so the four states are only reachable from
// fresh instances. The probe uses STUB handlers, so "did the chain reach the
// handler" is observed directly; whether the business handler then does the right
// thing is other properties' subject.
func sgRunCombos(ctx context.Context, t *testing.T, logs *testutil.LogBuffer, fx *sgFixture, s sgScenario, cov *sgCoverage) string {
	t.Helper()
	app := fx.apps[s.ProbeApp]

	for idx, combo := range sgCombos {
		gate := NewStartupGate()
		if combo.GateOpen {
			gate.Open()
		}
		pb, err := newBot(ctx, fx.cfg, app, fx.io, gate, fx.shared)
		if err != nil {
			t.Fatalf("sg: newBot(probe %s): %v", app.ID, err)
		}
		// Recording Sender even though the stubs never send: were a leak to make a
		// handler run, the send would be captured locally instead of reaching the
		// network, and step ④'s "Sender never called" check would catch it.
		pb.sender = recordingSender(fx.recs[s.ProbeApp])
		if !combo.AdmissionOpen {
			pb.CloseEventAdmission()
		}
		for _, kind := range sgEventKinds {
			if msg := sgCheckCombo(ctx, logs, pb, app, combo, idx, kind); msg != "" {
				return msg
			}
			cov.combos[idx]++
		}
	}
	return ""
}

// sgCheckCombo dispatches one stub-backed event on a Bot in the given gate
// combination and asserts the outcome the combination uniquely determines.
func sgCheckCombo(ctx context.Context, logs *testutil.LogBuffer, pb *Bot, app config.App, combo sgCombo, comboIdx int, kind sgEventKind) string {
	wantSentinel, wantReason := sgComboExpectation(combo)
	// A unique event_id per (combination, kind): the dedup cache is shared, and a
	// repeated key would make the processed case mirror an earlier outcome
	// instead of reaching the handler.
	eventID := fmt.Sprintf("sg-probe-c%d-k%d", comboIdx, int(kind))
	logs.Reset()

	ran := false
	var err error
	var resp *callback.CardActionTriggerResponse
	switch kind {
	case sgKindMessage:
		h := wrapEvent(pb, func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
			ran = true
			return dedup.Committed, nil
		})
		err = h(ctx, lcMsg(eventID))
	case sgKindMenu:
		h := wrapEvent(pb, func(context.Context, *larkapplication.P2BotMenuV6) (dedup.Outcome, error) {
			ran = true
			return dedup.Committed, nil
		})
		err = h(ctx, lcMenu(eventID))
	default:
		h := pb.wrapCardEvent(func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
			ran = true
			return &callback.CardActionTriggerResponse{}, dedup.Committed, nil
		})
		resp, err = h(ctx, lcCard(eventID))
	}

	where := fmt.Sprintf("app %q %s event with gate_open=%t admission_open=%t",
		app.ID, kind, combo.GateOpen, combo.AdmissionOpen)

	if wantSentinel == nil { // both gates pass: the event must be PROCESSED
		if !ran {
			return sgFailf("%s did not reach the handler", where)
		}
		if err != nil {
			return sgFailf("%s returned %v, want nil", where, err)
		}
		if kind == sgKindCard && resp == nil {
			return sgFailf("%s returned a nil card although the handler produced one", where)
		}
		return sgCheckNoRejectLog(logs, where)
	}

	if ran {
		return sgFailf("%s reached the handler although a gate must have refused it", where)
	}
	if !errors.Is(err, wantSentinel) {
		return sgFailf("%s returned %v, want %v", where, err, wantSentinel)
	}
	if other := sgOtherSentinel(wantSentinel); errors.Is(err, other) {
		return sgFailf("%s returned an error matching BOTH %v and %v, so the refusing gate is ambiguous",
			where, wantSentinel, other)
	}
	if kind == sgKindCard && resp != nil {
		return sgFailf("%s returned card %+v, want nil", where, resp)
	}
	return sgCheckRejectLog(logs, app, kind, wantReason)
}

// sgComboExpectation maps a gate combination to the sentinel and the `reject=`
// identifier it must produce, which is the whole content of requirement 9.16:
// the Startup_Gate is checked FIRST, so a closed gate decides the outcome even
// when the App's admission gate is closed as well. A nil sentinel means "both
// gates pass, the event is processed".
func sgComboExpectation(combo sgCombo) (error, string) {
	switch {
	case !combo.GateOpen:
		return errStartupGateClosed, rejectStartupGate
	case !combo.AdmissionOpen:
		return errShuttingDown, rejectShuttingDown
	default:
		return nil, ""
	}
}

// sgOtherSentinel returns the sentinel of the OTHER gate, used to assert that a
// refusal matches exactly one of the two.
func sgOtherSentinel(sentinel error) error {
	if errors.Is(sentinel, errStartupGateClosed) {
		return errShuttingDown
	}
	return errStartupGateClosed
}

// sgRunControl is the non-vacuity control (requirement 15.19): with the gate
// legitimately open, one /bind message goes through the very same wrapper chain
// the refused events used and IS processed — it writes the binding and replies.
// Without it, a fixture that could not process anything would satisfy every
// assertion above.
func sgRunControl(ctx context.Context, t *testing.T, logs *testutil.LogBuffer, fx *sgFixture) string {
	t.Helper()
	b, app, rec := fx.bots[0], fx.apps[0], fx.recs[0]
	logs.Reset()

	ev := sgMessageEvent(sgControlOpenID, "/bind "+sgControlDomain, "sg-control-event")
	if err := wrapEvent(b, b.onMessage)(ctx, ev); err != nil {
		return sgFailf("control /bind with the gate open returned %v, want nil", err)
	}
	if msg := sgCheckNoRejectLog(logs, "the control event"); msg != "" {
		return msg
	}
	domains, err := fx.d.SelectUserDomains(ctx, app.ID, sgControlOpenID)
	if err != nil {
		t.Fatalf("sg: read control domains: %v", err)
	}
	if len(domains) != 1 || domains[0] != sgControlDomain {
		return sgFailf("control /bind with the gate open bound %v, want [%s]: the refusals above "+
			"would be vacuous if the chain could not process an event at all", domains, sgControlDomain)
	}
	if rec.count() == 0 {
		return sgFailf("control /bind with the gate open sent no reply, so a leaked event would have " +
			"been invisible to the Sender assertions")
	}
	return ""
}
