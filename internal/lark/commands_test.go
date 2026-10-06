package lark

import (
	"context"
	"encoding/json"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	appio "lark-forsaken-mail/internal/io"
)

// These tests exercise the text-command layer (requirement 8) directly at the
// runCommand / parseCommand level, bypassing the event lifecycle + dedup guard
// (task 14.5 owns those). Commands route through a real IO backed by an
// on-disk temp DB, and replies are captured by a recording Sender built on the
// same fake-HTTP transport as sender_test.go, so assertions can check both the
// io side effect and the delivered message.
//
// This file also owns the MULTI-APP command harness the dispatch / broadcast
// tests build on: a real two-App configuration, ONE database, ONE IO with a
// populated App_Registry, and one Bot per App constructed exactly the way the
// Bot_Manager does it (newBot + shared Startup_Gate + shared dedup cache +
// shared pending-broadcast store). Two Apps rather than one is what makes the
// App dimension assertable: every user-scoped read/write the command layer
// performs is keyed by (App_ID, open_id), so the same open_id under app-a and
// app-b must behave as two unrelated users (requirements 4.7, 4.10, 12.1, 12.4).

// Administrator open_ids of the two harness Apps. They are DIFFERENT values so a
// test can prove that app-b's administrator is not an administrator of app-a
// (requirement 10.2) — a shared value would make that assertion vacuous.
const (
	testAdminOpenID  = "ou_admin"   // app-a's admin_open_id
	testAdminBOpenID = "ou_admin_b" // app-b's admin_open_id
)

// recordedSends captures every message the command layer sends, so a test can
// assert the reply's msg_type and content.
type recordedSends struct {
	mu   sync.Mutex
	msgs []messageBody
}

func (r *recordedSends) add(mb messageBody) {
	r.mu.Lock()
	r.msgs = append(r.msgs, mb)
	r.mu.Unlock()
}

func (r *recordedSends) reset() {
	r.mu.Lock()
	r.msgs = nil
	r.mu.Unlock()
}

func (r *recordedSends) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.msgs)
}

// all returns a snapshot copy of every recorded message, so a test can assert
// over the full set of sends (e.g. that no particular card was ever sent).
func (r *recordedSends) all() []messageBody {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]messageBody, len(r.msgs))
	copy(out, r.msgs)
	return out
}

// last returns the most recently sent message, failing the test if none was
// sent.
func (r *recordedSends) last(t *testing.T) messageBody {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.msgs) == 0 {
		t.Fatal("no message was sent")
	}
	return r.msgs[len(r.msgs)-1]
}

// recordingSender builds a *LarkSender whose HTTP transport records every
// im/v1/messages request into rec and answers success.
func recordingSender(rec *recordedSends) *LarkSender {
	return newFakeSender(func(req *http.Request, body []byte) *http.Response {
		if strings.HasSuffix(req.URL.Path, "/im/v1/messages") {
			var mb messageBody
			_ = json.Unmarshal(body, &mb)
			rec.add(mb)
		}
		return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_test"}}`)
	})
}

// commandFixture is the two-App command harness: ONE database, ONE IO whose
// App_Registry carries a runtime per App, and one Bot per App sharing the
// process-level collaborators (Startup_Gate, dedup cache, pending-broadcast
// store) exactly as the Bot_Manager wires them (requirements 9.1, 9.4, 9.13,
// 10.7).
type commandFixture struct {
	cfg  *config.Config
	io   *appio.IO
	gate *StartupGate
	bots map[string]*Bot
	recs map[string]*recordedSends
}

// commandConfigJSON is the two-App configuration the harness loads. The App_IDs
// and Lark_App_IDs deliberately match bot_test.go's synthetic snapshots, so an
// identity means the same thing in both fixtures. app-a is feishu with an
// administrator; app-b is lark with a DIFFERENT administrator — a cross-platform
// pair in one deployment (requirement 1.13) whose admin sets do not overlap
// (requirement 10.2). Neither declares an upload endpoint: the command layer
// never uploads (that is the mail path, covered in internal/io).
func commandConfigJSON(dataDir string) string {
	return `{
	  "default_lang": "en",
	  "data_dir": "` + dataDir + `",
	  "mail_domain": "mx.mailhost.test",
	  "apps": [
	    {
	      "id": "` + testAppAID + `",
	      "name": "App A",
	      "platform": "feishu",
	      "mail_domain": "a.mx.test",
	      "default_mail_domain": "a.alloc.test",
	      "app_id": "` + testLarkAppIDA + `",
	      "app_secret": "secret-a",
	      "verification_token": "token-a",
	      "admin_open_id": "` + testAdminOpenID + `"
	    },
	    {
	      "id": "` + testAppBID + `",
	      "name": "App B",
	      "platform": "lark",
	      "mail_domain": "b.mx.test",
	      "default_mail_domain": "b.alloc.test",
	      "app_id": "` + testLarkAppIDB + `",
	      "app_secret": "secret-b",
	      "verification_token": "token-b",
	      "admin_open_id": "` + testAdminBOpenID + `"
	    }
	  ]
	}`
}

// newCommandFixture builds the whole harness in the production startup order:
// config -> DB -> migrate -> IO -> SetContexts -> Init -> construct every Bot ->
// register every App's runtime. The registry is complete before any test event is
// dispatched, mirroring requirement 9.5 ("all Senders registered before the first
// WebSocket opens").
//
// The pending-broadcast staging release is wired through a finalizer that mirrors
// lark.Manager.BroadcastFinalized, so an accepted broadcast's entry is removed
// exactly once, by its worker's exit (requirements 10.14, 10.18) — without it,
// every accepted broadcast would leak its App's capacity and the harness would
// diverge from production.
func newCommandFixture(t *testing.T) *commandFixture {
	t.Helper()
	return newCommandFixtureFrom(t, commandConfigJSON)
}

// newCommandFixtureFrom is newCommandFixture over a caller-rendered configuration
// (render receives the fixture's data_dir). It lets a test load a variant of the
// two-App deployment — e.g. an App with no admin_open_id — through the real
// config.Load validation instead of editing a Bot's App snapshot after the fact.
func newCommandFixtureFrom(t *testing.T, render func(dataDir string) string) *commandFixture {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(render(dir)), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	// db.New creates no tables: all DDL belongs to the Migrator.
	if _, err := db.NewMigrator(database).Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	core := appio.NewWithRegistry(cfg, database, appio.NewAppRegistry())
	core.SetContexts(context.Background())
	if err := core.Init(context.Background()); err != nil {
		t.Fatalf("io.Init: %v", err)
	}
	// Registered before the DB cleanup above runs (cleanups are LIFO), so no
	// broadcast worker can still be touching a closed database.
	t.Cleanup(func() { _ = core.StopBroadcasts() })

	f := &commandFixture{
		cfg:  cfg,
		io:   core,
		gate: openGate(), // running phase: refusals can only come from an App's own gate
		bots: make(map[string]*Bot),
		recs: make(map[string]*recordedSends),
	}
	shared := newSharedDeps(t)
	core.SetBroadcastFinalizer(pendingReleaser{store: shared.PendingBc})

	for _, app := range cfg.Apps() {
		b, err := newBot(context.Background(), cfg, app, core, f.gate, shared)
		if err != nil {
			t.Fatalf("newBot(%s): %v", app.ID, err)
		}
		rec := &recordedSends{}
		// The Bot's own Sender and the one registered under its App_ID must be the
		// SAME instance, so a reply and a broadcast fan-out are recorded together
		// and "app-b's Sender was never used for app-a" stays observable.
		b.sender = recordingSender(rec)
		if err := core.Registry().Register(&appio.AppRuntime{App: app, Sender: b.sender}); err != nil {
			t.Fatalf("register app %s: %v", app.ID, err)
		}
		f.bots[app.ID] = b
		f.recs[app.ID] = rec
	}
	return f
}

// pendingReleaser mirrors lark.Manager's BroadcastFinalizer: it drops the staging
// entry of a (App_ID, request_id) unconditionally when the worker exits, which is
// the single owed removal for an accepted broadcast (requirements 10.14, 10.18).
type pendingReleaser struct{ store *pendingBroadcastStore }

func (p pendingReleaser) BroadcastFinalized(appID, requestID, _ string) {
	p.store.consume(appID, requestID)
}

// bot returns the Bot of appID together with that App's recorded sends.
func (f *commandFixture) bot(t *testing.T, appID string) (*Bot, *recordedSends) {
	t.Helper()
	b, ok := f.bots[appID]
	if !ok {
		t.Fatalf("fixture has no bot for app %q", appID)
	}
	return b, f.recs[appID]
}

// newCommandBot returns the Bot of app-a from a fresh two-App fixture, the
// single-App view most command / dispatch tests want. The second App still
// exists behind it (same DB, same IO, same registry), so a test that only uses
// app-a is nevertheless running against a multi-App deployment.
func newCommandBot(t *testing.T) (*Bot, *recordedSends) {
	t.Helper()
	return newCommandFixture(t).bot(t, testAppAID)
}

// newCommandBotPair returns both Apps' Bots and recorders from ONE fixture, i.e.
// two Bots over one database and one IO. It is the fixture for every cross-App
// isolation assertion: the two Bots differ only in their App snapshot, so any
// leakage between them is a real App-dimension defect rather than a test artifact.
func newCommandBotPair(t *testing.T) (a, b *Bot, recA, recB *recordedSends) {
	t.Helper()
	f := newCommandFixture(t)
	a, recA = f.bot(t, testAppAID)
	b, recB = f.bot(t, testAppBID)
	return a, b, recA, recB
}

// textOf decodes the {"text":"..."} content of a text message.
func textOf(t *testing.T, mb messageBody) string {
	t.Helper()
	if mb.MsgType != "text" {
		t.Fatalf("expected a text message, got msg_type=%q", mb.MsgType)
	}
	var c struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(mb.Content), &c); err != nil {
		t.Fatalf("decode text content %q: %v", mb.Content, err)
	}
	return c.Text
}

// --- parseCommand (requirement 8.1) ----------------------------------------

func TestParseCommand(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		wantName string
		wantArg  string
	}{
		{"empty", "", "", ""},
		{"whitespace only", "   \t ", "", ""},
		{"slash only", "/", "", ""},
		{"slash then spaces", "/   ", "", ""},
		{"bare command", "/help", "help", ""},
		{"command no slash", "help", "help", ""},
		{"leading/trailing space", "   /help   ", "help", ""},
		{"bind with arg", "/bind example.com", "bind", "example.com"},
		{"bind no slash", "bind example.com", "bind", "example.com"},
		{"extra inner spaces", "/bind    example.com", "bind", "example.com"},
		{"surrounding whitespace + arg", "   /bind   example.com  ", "bind", "example.com"},
		{"uppercase command lowercased", "/BIND Example.COM", "bind", "Example.COM"},
		{"mixed case command", "/Help", "help", ""},
		{"send_all multiword arg preserved", "/send_all Hello there world", "send_all", "Hello there world"},
		{"send_all keeps inner case+spacing", "/send_all  Hi  You ", "send_all", "Hi  You"},
		{"tab separator", "/bind\texample.com", "bind", "example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseCommand(tt.in)
			if got.name != tt.wantName {
				t.Errorf("parseCommand(%q).name = %q, want %q", tt.in, got.name, tt.wantName)
			}
			if got.arg != tt.wantArg {
				t.Errorf("parseCommand(%q).arg = %q, want %q", tt.in, got.arg, tt.wantArg)
			}
		})
	}
}

// TestParseCommandProperty checks that for a randomly generated command word and
// argument, parseCommand recovers the lowercased name and the trimmed argument
// regardless of an optional leading slash and surrounding whitespace
// (requirement 8.1).
func TestParseCommandProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	const nameChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_"
	const wordChars = "abcdefghijklmnopqrstuvwxyz"

	randStr := func(n int, alphabet string) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteByte(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}

	for i := 0; i < 500; i++ {
		name := randStr(1+rng.Intn(12), nameChars)

		// arg: 0..4 single-space-joined words (no leading/trailing whitespace).
		words := make([]string, rng.Intn(5))
		for w := range words {
			words[w] = randStr(1+rng.Intn(6), wordChars)
		}
		arg := strings.Join(words, " ")

		lead := strings.Repeat(" ", rng.Intn(3))
		trail := strings.Repeat(" ", rng.Intn(3))
		slash := ""
		if rng.Intn(2) == 0 {
			slash = "/"
		}
		mid := ""
		if arg != "" {
			mid = strings.Repeat(" ", 1+rng.Intn(2)) + arg
		}
		raw := lead + slash + name + mid + trail

		got := parseCommand(raw)
		if got.name != strings.ToLower(name) {
			t.Fatalf("iter %d: parseCommand(%q).name = %q, want %q", i, raw, got.name, strings.ToLower(name))
		}
		if got.arg != arg {
			t.Fatalf("iter %d: parseCommand(%q).arg = %q, want %q", i, raw, got.arg, arg)
		}
	}
}

func TestIsCommandWord(t *testing.T) {
	executable := []string{cmdHelp, cmdList, cmdBind, cmdDismiss, cmdBlocks,
		cmdUnblockSender, cmdUnblockDomain, cmdUnblockReceiver, cmdLang, cmdSendAll}
	for _, name := range executable {
		if !isCommandWord(name) {
			t.Errorf("isCommandWord(%q) = false, want true", name)
		}
	}
	// start / empty / unrecognized are welcome-flow triggers, not executable
	// commands (requirement 8.6).
	for _, name := range []string{cmdStart, "", "whatever", "hello", "sendall"} {
		if isCommandWord(name) {
			t.Errorf("isCommandWord(%q) = true, want false", name)
		}
	}
}

// --- domain commands -------------------------------------------------------

func TestCmdBind(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	// Success: normalized, persisted, and echoed with the MX hint (req 3.1/3.7).
	oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/bind Example.COM"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("bind success: outcome=%v err=%v", oc, err)
	}
	domains, err := b.io.GetUserDomains(ctx, b.AppID(), "ou_user")
	if err != nil || len(domains) != 1 || domains[0] != "example.com" {
		t.Fatalf("after bind, domains=%v err=%v", domains, err)
	}
	if got := textOf(t, rec.last(t)); !strings.Contains(got, "example.com") {
		t.Errorf("bind reply %q does not mention the domain", got)
	}

	// Missing argument -> usage hint (requirement 8.3).
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/bind")); oc != dedup.Committed || err != nil {
		t.Fatalf("bind missing arg: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("usage_bind", "en"); got != want {
		t.Errorf("bind missing arg reply = %q, want %q", got, want)
	}

	// Invalid domain -> deterministic rejection, no write (requirement 8.5/3.2).
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/bind bad!")); oc != dedup.Committed || err != nil {
		t.Fatalf("bind invalid: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_domain_invalid", "en"); got != want {
		t.Errorf("bind invalid reply = %q, want %q", got, want)
	}

	// Cross-user collision -> "already bound to another" (requirement 3.3).
	if _, e := b.io.Bind(ctx, b.AppID(), "ou_owner", "taken.com"); e != nil {
		t.Fatalf("seed owner bind: %v", e)
	}
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/bind taken.com")); oc != dedup.Committed || err != nil {
		t.Fatalf("bind cross-user: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_domain_already_other", "en"); got != want {
		t.Errorf("bind cross-user reply = %q, want %q", got, want)
	}
}

func TestCmdDismiss(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	if _, err := b.io.Bind(ctx, b.AppID(), "ou_user", "mine.com"); err != nil {
		t.Fatalf("seed bind: %v", err)
	}

	// Owner unbinds -> success + removed from routing (requirement 3.4).
	oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/dismiss mine.com"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("dismiss: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_unbound", "en"); got != want {
		t.Errorf("dismiss reply = %q, want %q", got, want)
	}
	if domains, _ := b.io.GetUserDomains(ctx, b.AppID(), "ou_user"); len(domains) != 0 {
		t.Errorf("domains after dismiss = %v, want empty", domains)
	}

	// Not owned -> "not yours", never affects another user (requirement 17.3).
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/dismiss notmine.com")); oc != dedup.Committed || err != nil {
		t.Fatalf("dismiss not-owned: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_domain_not_yours", "en"); got != want {
		t.Errorf("dismiss not-owned reply = %q, want %q", got, want)
	}

	// Missing argument -> usage hint (requirement 8.3).
	rec.reset()
	if _, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/dismiss")); err != nil {
		t.Fatalf("dismiss missing arg: %v", err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("usage_dismiss", "en"); got != want {
		t.Errorf("dismiss missing arg reply = %q, want %q", got, want)
	}
}

func TestCmdListSendsCard(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()
	if _, err := b.io.Bind(ctx, b.AppID(), "ou_user", "a.com"); err != nil {
		t.Fatalf("seed bind: %v", err)
	}
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/list")); oc != dedup.Committed || err != nil {
		t.Fatalf("list: outcome=%v err=%v", oc, err)
	}
	last := rec.last(t)
	if last.MsgType != "interactive" {
		t.Errorf("list msg_type = %q, want interactive", last.MsgType)
	}
	if !strings.Contains(last.Content, "a.com") {
		t.Errorf("list card %q does not contain the bound domain", last.Content)
	}
}

func TestCmdBlocksSendsMenuCard(t *testing.T) {
	b, rec := newCommandBot(t)
	if oc, err := b.runCommand(context.Background(), "ou_user", "en", parseCommand("/blocks")); oc != dedup.Committed || err != nil {
		t.Fatalf("blocks: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("blocks msg_type = %q, want interactive", last.MsgType)
	}
}

func TestCmdHelpSendsCard(t *testing.T) {
	b, rec := newCommandBot(t)
	if oc, err := b.runCommand(context.Background(), "ou_user", "en", parseCommand("/help")); oc != dedup.Committed || err != nil {
		t.Fatalf("help: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("help msg_type = %q, want interactive", last.MsgType)
	}
}

// --- unblock commands (requirement 6.4/8.3/8.5) ----------------------------

func TestCmdUnblock(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	if _, err := b.io.BlockSender(ctx, b.AppID(), "ou_user", "spam@evil.com"); err != nil {
		t.Fatalf("seed block: %v", err)
	}

	// Success removes the block through the io domain layer.
	oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/unblock_sender spam@evil.com"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("unblock: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.Tf("toast_unblocked", "en", "spam@evil.com"); got != want {
		t.Errorf("unblock reply = %q, want %q", got, want)
	}
	if list, _ := b.io.GetBlockedSenders(ctx, b.AppID(), "ou_user"); len(list) != 0 {
		t.Errorf("blocked senders after unblock = %v, want empty", list)
	}

	// Missing argument -> usage hint (requirement 8.3).
	rec.reset()
	if _, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/unblock_sender")); err != nil {
		t.Fatalf("unblock missing arg: %v", err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("usage_unblock_sender", "en"); got != want {
		t.Errorf("unblock missing arg reply = %q, want %q", got, want)
	}

	// Invalid target (no '@') -> deterministic email-format rejection (req 8.5).
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/unblock_sender not-an-email")); oc != dedup.Committed || err != nil {
		t.Fatalf("unblock invalid: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_email_invalid", "en"); got != want {
		t.Errorf("unblock invalid reply = %q, want %q", got, want)
	}

	// unblock_domain uses domain validation (a bare "!" is not a valid domain).
	rec.reset()
	if _, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/unblock_domain bad!")); err != nil {
		t.Fatalf("unblock_domain invalid: %v", err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_domain_invalid", "en"); got != want {
		t.Errorf("unblock_domain invalid reply = %q, want %q", got, want)
	}
}

// --- language command (requirement 9.4 / 8.5) ------------------------------

func TestCmdLang(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	// No argument -> language-select card.
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/lang")); oc != dedup.Committed || err != nil {
		t.Fatalf("lang no-arg: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("lang no-arg msg_type = %q, want interactive", last.MsgType)
	}

	// Set to zh -> persisted as manual, confirmed in the new language.
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/lang zh")); oc != dedup.Committed || err != nil {
		t.Fatalf("lang zh: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("lang_set", "zh"); got != want {
		t.Errorf("lang set reply = %q, want %q", got, want)
	}
	lang, source, found, err := b.io.GetUserLang(ctx, b.AppID(), "ou_user")
	if err != nil || !found || lang != config.LangZH || source != db.LangSourceManual {
		t.Fatalf("stored lang = (%q,%q,%v,%v), want (zh,manual,true,nil)", lang, source, found, err)
	}

	// Invalid argument -> rejected without executing (requirement 8.5); the
	// stored preference is unchanged.
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/lang klingon")); oc != dedup.Committed || err != nil {
		t.Fatalf("lang invalid: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("err_invalid_args", "en"); got != want {
		t.Errorf("lang invalid reply = %q, want %q", got, want)
	}
	if lang, _, _, _ := b.io.GetUserLang(ctx, b.AppID(), "ou_user"); lang != config.LangZH {
		t.Errorf("stored lang after invalid = %q, want unchanged zh", lang)
	}
}

// --- App dimension of the command layer (requirements 4.7, 4.10, 12.1, 12.4) --

// TestCommandsAreAppScoped is the App-dimension red line for the whole text
// command surface: the SAME open_id issuing the SAME commands through two
// different Apps' bots must end up with two INDEPENDENT users. It runs one
// command per data kind on each App and asserts that neither App can see or
// disturb the other's rows:
//
//   - /bind — a domain bound through app-a is not in app-b's domain list, and the
//     GLOBAL uniqueness of `domain` means app-b binding the same name is refused
//     without touching app-a's binding (requirements 4.1, 6.5, 13.2);
//   - /unblock_sender — a block seeded under app-b survives app-a's unblock of the
//     same target (requirements 12.1, 12.6, 12.8);
//   - /lang — a language preference set through app-a leaves app-b's row untouched
//     (requirement 12.4).
//
// Both Bots share one database, one IO and one registry, so any leak here would
// be a real defect rather than a fixture artifact.
func TestCommandsAreAppScoped(t *testing.T) {
	a, bb, recA, recB := newCommandBotPair(t)
	ctx := context.Background()
	const user = "ou_shared" // the same open_id in both Apps

	// --- domains ------------------------------------------------------------
	if oc, err := a.runCommand(ctx, user, "en", parseCommand("/bind shared.example")); oc != dedup.Committed || err != nil {
		t.Fatalf("app-a bind: outcome=%v err=%v", oc, err)
	}
	if domains, err := a.io.GetUserDomains(ctx, a.AppID(), user); err != nil || len(domains) != 1 || domains[0] != "shared.example" {
		t.Fatalf("app-a domains = %v (err=%v), want [shared.example]", domains, err)
	}
	if domains, err := bb.io.GetUserDomains(ctx, bb.AppID(), user); err != nil || len(domains) != 0 {
		t.Fatalf("app-b domains = %v (err=%v), want empty: (App_ID, open_id) is the identity", domains, err)
	}

	// `domain` is globally unique, so app-b's user cannot take the same name and
	// app-a's binding is untouched — and the refusal names no other App.
	recB.reset()
	if oc, err := bb.runCommand(ctx, user, "en", parseCommand("/bind shared.example")); oc != dedup.Committed || err != nil {
		t.Fatalf("app-b bind of a taken domain: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, recB.last(t)), i18n.T("toast_domain_already_other", "en"); got != want {
		t.Errorf("app-b duplicate-bind reply = %q, want %q", got, want)
	}
	for _, leak := range []string{a.AppID(), a.app.Name, user} {
		if strings.Contains(textOf(t, recB.last(t)), leak) {
			t.Errorf("duplicate-bind refusal leaks the holder's identity %q: %q", leak, textOf(t, recB.last(t)))
		}
	}
	if domains, _ := a.io.GetUserDomains(ctx, a.AppID(), user); len(domains) != 1 {
		t.Errorf("app-a domains after app-b's refused bind = %v, want unchanged", domains)
	}

	// --- block lists --------------------------------------------------------
	if _, err := bb.io.BlockSender(ctx, bb.AppID(), user, "spam@evil.com"); err != nil {
		t.Fatalf("seed app-b block: %v", err)
	}
	recA.reset()
	if oc, err := a.runCommand(ctx, user, "en", parseCommand("/unblock_sender spam@evil.com")); oc != dedup.Committed || err != nil {
		t.Fatalf("app-a unblock: outcome=%v err=%v", oc, err)
	}
	if list, _ := bb.io.GetBlockedSenders(ctx, bb.AppID(), user); len(list) != 1 || list[0] != "spam@evil.com" {
		t.Errorf("app-b block list after app-a's unblock = %v, want [spam@evil.com] (req 12.1/12.8)", list)
	}

	// --- language preference -------------------------------------------------
	if oc, err := a.runCommand(ctx, user, "en", parseCommand("/lang zh")); oc != dedup.Committed || err != nil {
		t.Fatalf("app-a lang: outcome=%v err=%v", oc, err)
	}
	if lang, _, found, err := a.io.GetUserLang(ctx, a.AppID(), user); err != nil || !found || lang != config.LangZH {
		t.Fatalf("app-a lang = (%q,%v,%v), want (zh,true,nil)", lang, found, err)
	}
	if lang, _, found, err := bb.io.GetUserLang(ctx, bb.AppID(), user); err != nil || found || lang != "" {
		t.Errorf("app-b lang = (%q,found=%v,err=%v), want unset: language is per (App_ID, open_id) (req 12.4)", lang, found, err)
	}
}

// TestCmdSendAllAdminIsPerApp locks requirement 10.2's App dimension: app-b's
// administrator is NOT an administrator of app-a. Issuing /send_all through
// app-a's bot as app-b's admin is refused with the app-agnostic
// broadcast_forbidden text, creates no staging entry under either App, and the
// refusal does not hint that the operator is an administrator somewhere else.
func TestCmdSendAllAdminIsPerApp(t *testing.T) {
	a, bb, recA, _ := newCommandBotPair(t)
	ctx := context.Background()

	oc, err := a.runCommand(ctx, testAdminBOpenID, "en", parseCommand("/send_all hello"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("foreign-admin send_all: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, recA.last(t)), i18n.T("broadcast_forbidden", "en"); got != want {
		t.Errorf("foreign-admin reply = %q, want %q", got, want)
	}
	for _, leak := range []string{bb.AppID(), bb.app.Name, testAdminBOpenID} {
		if strings.Contains(textOf(t, recA.last(t)), leak) {
			t.Errorf("refusal leaks %q, want an app-agnostic message (req 10.2)", leak)
		}
	}
	if n := pendingCount(a); n != 0 {
		t.Errorf("app-a pending after foreign-admin send_all = %d, want 0", n)
	}
	if n := pendingCount(bb); n != 0 {
		t.Errorf("app-b pending after foreign-admin send_all = %d, want 0", n)
	}

	// ...and each App's own administrator IS accepted on that App.
	if oc, err := bb.runCommand(ctx, testAdminBOpenID, "en", parseCommand("/send_all hello")); oc != dedup.Committed || err != nil {
		t.Fatalf("own-admin send_all on app-b: outcome=%v err=%v", oc, err)
	}
	if n := pendingCount(bb); n != 1 {
		t.Errorf("app-b pending after its own admin's send_all = %d, want 1", n)
	}
	if n := pendingCount(a); n != 0 {
		t.Errorf("app-a pending after app-b's send_all = %d, want 0 (per-App buckets, req 10.7)", n)
	}
}

// --- unknown command (requirement 8.4) -------------------------------------

func TestReplyUnknownCommandCard(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.replyUnknownCommand(context.Background(), "ou_user", "en")
	if oc != dedup.Committed || err != nil {
		t.Fatalf("replyUnknownCommand: outcome=%v err=%v", oc, err)
	}
	last := rec.last(t)
	if last.MsgType != "interactive" {
		t.Fatalf("unknown-command msg_type = %q, want interactive", last.MsgType)
	}
	// The card must offer Help and Main Menu buttons (requirement 8.4).
	if !strings.Contains(last.Content, `"action":"`+actionHelp+`"`) {
		t.Errorf("unknown card missing help button: %s", last.Content)
	}
	if !strings.Contains(last.Content, `"action":"`+actionMainMenu+`"`) {
		t.Errorf("unknown card missing main-menu button: %s", last.Content)
	}
}

// runCommand's defensive default branch (a non-command word) renders the
// unknown-command card rather than doing nothing.
func TestRunCommandUnknownWordFallsBackToHint(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.runCommand(context.Background(), "ou_user", "en", parsedCommand{name: "whatever"})
	if oc != dedup.Committed || err != nil {
		t.Fatalf("runCommand unknown word: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("unknown-word fallback msg_type = %q, want interactive", last.MsgType)
	}
}
