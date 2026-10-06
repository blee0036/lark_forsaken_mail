// multi-app-support-remediation Finding F-150 (task 10.5, batch B): the runtime
// half of remediation invariants RI1 / RI2 for the internal/lark log sites that
// task 10.5's per-site mutations found unjudged. Inserting a second `app` key or
// a glued field at any of the twelve sites below made no test fail, because no
// test both produced the line and judged its fields: the WebSocket lifecycle
// lines, the four gate refusals, the foreign-payload warning, the
// staging-entry-gone warning, the auto-locale persistence failure and the
// Manager's additional-startup-failure line.
//
// Each site is triggered directly — the very callback, wrapper or method its
// line lives in — under every directed App shape (p21DirectedAppIDs × an unnamed
// App and every name of p21Names, so a single-byte App_ID, an App_ID it
// prefixes, names with whitespace and names forging another `app=` all reach
// these lines), and the capture is handed to p21CheckLines, the judgement
// Property 21 applies to its sampled operations: no strict-parse anomaly, exactly
// one `app` key equal to the App_ID, `app_name` iff the App has a name, one App
// per operation, and a broadcast's request_id.
//
// The source-level half — every App-context site takes its identity from one
// renderer and writes a format that parses — is
// internal/config/logsite_source_test.go.
//
// Every package-level identifier in this file is prefixed `lsl`.
package lark

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/testutil"
)

const (
	// lslSiblingID is the second App of the database-backed shapes. It sorts
	// before every directed App_ID, so in the Manager's App_ID order the App
	// under test is the one whose startup failure StartAll logs rather than
	// returns.
	lslSiblingID = "0"
	// lslAdminOpenID administers the App under test (the broadcast confirm needs
	// one); lslUserOpenID is the operator of the auto-locale path.
	lslAdminOpenID = "ou_lsl_admin"
	lslUserOpenID  = "ou_lsl_user"
	// lslWait bounds every wait for a line written on another goroutine.
	lslWait = 5 * time.Second
)

// lslShape is one directed App shape.
type lslShape struct {
	id   string
	name string
}

func (s lslShape) String() string { return fmt.Sprintf("app %q name %q", s.id, s.name) }

// lslShapes are the shapes the directed lines of Property 21 use
// (p21JudgeDirectedLines): each directed App_ID, unnamed and under every name.
func lslShapes() []lslShape {
	var out []lslShape
	for _, id := range p21DirectedAppIDs {
		for _, name := range append([]string{""}, p21Names...) {
			out = append(out, lslShape{id: id, name: name})
		}
	}
	return out
}

// lslApp is the shape as the App snapshot newBot receives.
func (s lslShape) lslApp() config.App {
	app := testApp(s.id, "cli_lsl_"+strings.ReplaceAll(s.id, "-", "_"), config.PlatformFeishu)
	app.Name = s.name
	return app
}

// lslOutcome is what one trigger hands the judgement: the expectation every
// judged line must meet and, for a capture that also holds other Apps' lines,
// the restriction of the judgement to the site's own lines.
type lslOutcome struct {
	want     p21Want
	siteOnly bool
}

// lslSite is one production log site and how to make it write its line.
type lslSite struct {
	name string
	// mark recognizes the site's own line in a capture: the proof that the
	// judged capture holds the line under test and not merely some other one.
	mark    func(line string) bool
	trigger func(t *testing.T, logs *testutil.LogBuffer, s lslShape) lslOutcome
}

// lslText marks a site by the fixed text of its message.
func lslText(text string) func(string) bool {
	return func(line string) bool { return strings.Contains(line, text) }
}

// lslField marks a site by the value of one of its fields.
func lslField(key, value string) func(string) bool {
	return func(line string) bool {
		got, ok := testutil.ParseLogFields(line)[key]
		return ok && got == value
	}
}

// lslSites are the twelve internal/lark sites of Finding F-150, by current
// position.
var lslSites = []lslSite{
	{
		name: "bot.go:395 newBot's OnReconnecting callback",
		mark: lslText("websocket reconnecting"),
		trigger: func(t *testing.T, _ *testutil.LogBuffer, s lslShape) lslOutcome {
			b := newBotWith(t, s.lslApp(), openGate(), newSharedDeps(t))
			lslWSCallback(t, b, "onReconnecting")()
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name: "bot.go:396 newBot's OnDisconnected callback",
		mark: lslText("websocket disconnected"),
		trigger: func(t *testing.T, _ *testutil.LogBuffer, s lslShape) lslOutcome {
			b := newBotWith(t, s.lslApp(), openGate(), newSharedDeps(t))
			lslWSCallback(t, b, "onDisconnected")()
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name: "bot.go:456 onWSError, a non-fatal error",
		mark: lslText("websocket error (non-fatal, will reconnect)"),
		trigger: func(t *testing.T, _ *testutil.LogBuffer, s lslShape) lslOutcome {
			b := newBotWith(t, s.lslApp(), openGate(), newSharedDeps(t))
			onError, ok := lslSDKField(t, b, "onError").Interface().(func(error))
			if !ok || onError == nil {
				t.Fatalf("lsl: SDK drift: the ws client holds no func(error) onError callback")
			}
			onError(errors.New("dial tcp 127.0.0.1:443: connect: connection refused"))
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name: "bot.go:485 Start, the SDK receive loop returned",
		mark: lslText("websocket start returned"),
		trigger: func(t *testing.T, logs *testutil.LogBuffer, s lslShape) lslOutcome {
			// Without a secret the SDK refuses to connect before it dials anything
			// (a *ClientError from its endpoint lookup), so Start fails at once and
			// its receive-loop goroutine logs the return — no network involved.
			app := s.lslApp()
			app.AppSecret = config.NewCredential("")
			b := newBotWith(t, app, openGate(), newSharedDeps(t))
			if err := b.Start(); err == nil {
				t.Fatalf("%s: Start succeeded without a secret", s)
			}
			lslAwait(t, logs, lslText("websocket start returned"), 1)
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name: "bot.go:652 wrapEvent, Startup_Gate closed",
		mark: lslRejectMark(rejectStartupGate, evTypeMessage),
		trigger: func(t *testing.T, _ *testutil.LogBuffer, s lslShape) lslOutcome {
			b := newBotWith(t, s.lslApp(), NewStartupGate(), newSharedDeps(t))
			if err := wrapEvent(b, lslNoMessageHandler(t))(context.Background(), lcMsg("ev-lsl-gate")); !errors.Is(err, errStartupGateClosed) {
				t.Fatalf("%s: wrapEvent behind a closed gate = %v, want errStartupGateClosed", s, err)
			}
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name: "bot.go:656 wrapEvent, admission closed",
		mark: lslRejectMark(rejectShuttingDown, evTypeMessage),
		trigger: func(t *testing.T, _ *testutil.LogBuffer, s lslShape) lslOutcome {
			b := newBotWith(t, s.lslApp(), openGate(), newSharedDeps(t))
			b.CloseEventAdmission()
			if err := wrapEvent(b, lslNoMessageHandler(t))(context.Background(), lcMsg("ev-lsl-down")); !errors.Is(err, errShuttingDown) {
				t.Fatalf("%s: wrapEvent after admission closed = %v, want errShuttingDown", s, err)
			}
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name: "bot.go:674 wrapCardEvent, Startup_Gate closed",
		mark: lslRejectMark(rejectStartupGate, evTypeCardAction),
		trigger: func(t *testing.T, _ *testutil.LogBuffer, s lslShape) lslOutcome {
			b := newBotWith(t, s.lslApp(), NewStartupGate(), newSharedDeps(t))
			if _, err := b.wrapCardEvent(lslNoCardHandler(t))(context.Background(), lcCard("ev-lsl-gate-card")); !errors.Is(err, errStartupGateClosed) {
				t.Fatalf("%s: wrapCardEvent behind a closed gate = %v, want errStartupGateClosed", s, err)
			}
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name: "bot.go:678 wrapCardEvent, admission closed",
		mark: lslRejectMark(rejectShuttingDown, evTypeCardAction),
		trigger: func(t *testing.T, _ *testutil.LogBuffer, s lslShape) lslOutcome {
			b := newBotWith(t, s.lslApp(), openGate(), newSharedDeps(t))
			b.CloseEventAdmission()
			if _, err := b.wrapCardEvent(lslNoCardHandler(t))(context.Background(), lcCard("ev-lsl-down-card")); !errors.Is(err, errShuttingDown) {
				t.Fatalf("%s: wrapCardEvent after admission closed = %v, want errShuttingDown", s, err)
			}
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name: "bot.go:816 logForeignPayload",
		mark: lslRejectMark(rejectForeignApp, ""),
		trigger: func(t *testing.T, _ *testutil.LogBuffer, s lslShape) lslOutcome {
			b := newBotWith(t, s.lslApp(), openGate(), newSharedDeps(t))
			ev := lcMsgFrom("ev-lsl-foreign", "cli_lsl_foreign")
			if err := wrapEvent(b, lslNoMessageHandler(t))(context.Background(), ev); err != nil {
				t.Fatalf("%s: a foreign payload = %v, want nil (discarded as done)", s, err)
			}
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name:    "broadcast.go:316 cardBroadcastConfirm, the staging entry is gone after acceptance",
		mark:    lslText("accepted but its staging entry was already gone"),
		trigger: lslTriggerEntryGone,
	},
	{
		name: "dispatch.go:602 detectLang, persisting the auto locale fails",
		mark: lslText("persist auto locale"),
		trigger: func(t *testing.T, logs *testutil.LogBuffer, s lslShape) lslOutcome {
			f := newCommandFixtureFrom(t, lslConfigJSON(s))
			b, _ := f.bot(t, s.id)
			// Only the language table goes: the read before the write fails too,
			// which detectLang treats as "no stored preference".
			lslExec(t, f.cfg, `DROP TABLE user_settings`)
			logs.Reset() // the fixture's own start-up lines (the migration summary) are not this operation's
			if got := b.detectLang(context.Background(), b.AppID(), lslUserOpenID, "en-US"); got != config.LangEN {
				t.Fatalf("%s: detectLang = %q, want %q (the event locale)", s, got, config.LangEN)
			}
			return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name}}
		},
	},
	{
		name:    "manager.go:239 StartAll, a further App's startup failure",
		mark:    lslText("additional startup failure"),
		trigger: lslTriggerAdditionalStartupFailure,
	},
}

// TestLarkLogSiteLinesPassTheLineJudgement triggers each of the twelve
// internal/lark log sites of Finding F-150 under every directed App shape and
// judges the capture with p21CheckLines (remediation invariants RI1 / RI2):
// every line parses strictly, carries exactly one `app` key equal to the App_ID
// it was written for and `app_name` iff that App has a name. Each site must
// write exactly one line of its own per trigger.
//
// Validates: Requirements 2.7, 2.8, 2.10, 2.13
func TestLarkLogSiteLinesPassTheLineJudgement(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	shapes := lslShapes()

	for _, site := range lslSites {
		t.Run(site.name, func(t *testing.T) {
			for _, s := range shapes {
				logs.Reset()
				out := site.trigger(t, logs, s)
				lines := logs.Lines()

				var own []string
				for _, line := range lines {
					if site.mark(line) {
						own = append(own, line)
					}
				}
				if len(own) != 1 {
					t.Errorf("%s: %d captured line(s) are this site's, want exactly 1; captured: %q", s, len(own), lines)
					continue
				}
				judged := lines
				if out.siteOnly {
					judged = own
				}
				if rule, msg := p21CheckLines(judged, out.want, &p21Coverage{}); msg != "" {
					t.Errorf("%s — claim %s: %s", s, rule, msg)
				}
			}
		})
	}
}

// lslTriggerEntryGone drives cardBroadcastConfirm to the one exit that finds its
// staging entry gone after StartBroadcast accepted the broadcast. The window is
// held open deterministically: a second connection takes SQLite's write lock,
// so StartBroadcast blocks in creating the job row (busy_timeout 5 s) after the
// confirm has claimed the entry; the entry is consumed in that window — as the
// worker-less exit or a finalizer would — and the lock is released.
func lslTriggerEntryGone(t *testing.T, logs *testutil.LogBuffer, s lslShape) lslOutcome {
	t.Helper()
	ctx := context.Background()
	f := newCommandFixtureFrom(t, lslConfigJSON(s))
	b, _ := f.bot(t, s.id)
	const reqID = "lsl-entry-gone"
	putPending(t, b, reqID, "lsl broadcast")

	raw, err := sql.Open("sqlite", f.cfg.DSN())
	if err != nil {
		t.Fatalf("%s: open a second pool: %v", s, err)
	}
	defer func() { _ = raw.Close() }()
	conn, err := raw.Conn(ctx)
	if err != nil {
		t.Fatalf("%s: take a connection: %v", s, err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("%s: take the write lock: %v", s, err)
	}
	locked := true
	defer func() {
		if locked {
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		}
	}()

	logs.Reset() // the fixture's own start-up lines (the migration summary) are not this operation's
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = b.cardBroadcastConfirm(ctx, lslAdminOpenID, config.LangEN, reqID)
	}()
	deadline := time.Now().Add(lslWait)
	for {
		if _, phase, ok := peekPending(b.pendingBc, b.AppID(), reqID); ok && phase == phaseConfirming {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: the confirm never claimed its staging entry", s)
		}
		time.Sleep(time.Millisecond)
	}
	b.pendingBc.consume(b.AppID(), reqID)
	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatalf("%s: release the write lock: %v", s, err)
	}
	locked = false
	select {
	case <-done:
	case <-time.After(lslWait):
		t.Fatalf("%s: the confirm did not return after the write lock was released", s)
	}
	// The broadcast was accepted: its worker runs to done, and draining it
	// puts its terminal line in the capture before the judgement reads it.
	waitForBroadcastStatus(t, b, reqID, db.BroadcastStatusDone)
	if err := f.io.StopBroadcasts(); err != nil {
		t.Fatalf("%s: drain the broadcast worker: %v", s, err)
	}
	return lslOutcome{want: p21Want{appID: b.AppID(), name: b.app.Name, requestID: reqID}}
}

// lslTriggerAdditionalStartupFailure builds the Manager of the shape's two-App
// deployment and makes both Apps fail to start: each SDK client's credential is
// emptied, so each Start fails before it dials anything. StartAll returns the
// first failure in App_ID order (the sibling's) and logs the other one — the App
// under test. The capture also holds lines of the sibling and of the receive
// loops, so only the site's own line is judged.
func lslTriggerAdditionalStartupFailure(t *testing.T, logs *testutil.LogBuffer, s lslShape) lslOutcome {
	t.Helper()
	cfg := lslLoadConfig(t, s)
	m, err := NewManager(context.Background(), cfg, appio.NewWithRegistry(cfg, nil, appio.NewAppRegistry()), openGate())
	if err != nil {
		t.Fatalf("%s: NewManager: %v", s, err)
	}
	t.Cleanup(m.Close)
	if got := strings.Join(m.ids, ","); got != lslSiblingID+","+s.id {
		t.Fatalf("%s: the Manager's App_ID order is %s, want the sibling first", s, got)
	}
	for _, id := range m.ids {
		secret := lslSDKField(t, m.bots[id], "appSecret")
		if secret.Kind() != reflect.String {
			t.Fatalf("lsl: SDK drift: the ws client's appSecret is %s, want a string", secret.Kind())
		}
		secret.SetString("")
	}
	logs.Reset() // only StartAll's own lines are this operation's
	if err := m.StartAll(); err == nil || !strings.Contains(err.Error(), "app "+lslSiblingID+" ") {
		t.Fatalf("%s: StartAll = %v, want the sibling's startup failure", s, err)
	}
	// Each Bot's receive-loop goroutine logs its return after Start has already
	// been answered; wait for both so no line lands in the next capture.
	lslAwait(t, logs, lslText("websocket start returned"), len(m.ids))
	app, ok := cfg.App(s.id)
	if !ok {
		t.Fatalf("%s: the App is not configured", s)
	}
	return lslOutcome{want: p21Want{appID: app.ID, name: app.Name}, siteOnly: true}
}

// lslRejectMark marks a refusal line by its reject reason and, when eventType is
// not empty, its event type.
func lslRejectMark(reason, eventType string) func(string) bool {
	return func(line string) bool {
		fields := testutil.ParseLogFields(line)
		if fields["reject"] != reason {
			return false
		}
		return eventType == "" || fields["event_type"] == eventType
	}
}

// lslNoMessageHandler and lslNoCardHandler stand in for the business handlers
// behind a refusal: a refused event must never reach them.
func lslNoMessageHandler(t *testing.T) func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
	return func(context.Context, *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
		t.Error("a refused or foreign event reached the message handler")
		return dedup.Committed, nil
	}
}

func lslNoCardHandler(t *testing.T) func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	return func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
		t.Error("a refused event reached the card handler")
		return nil, dedup.Committed, nil
	}
}

// lslSDKField returns the named field of the WebSocket client newBot built, as a
// value that can be called or set. The SDK keeps the callbacks newBot registers
// and the credential unexported and offers no getter, so the only way to run
// exactly what newBot registered — not a stand-in — is to reach the field
// through reflection; a missing field fails as SDK drift (mgrField).
func lslSDKField(t *testing.T, b *Bot, name string) reflect.Value {
	t.Helper()
	f := mgrField(t, b.wsCli, name)
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
}

// lslWSCallback returns the func() newBot registered with the SDK under name.
func lslWSCallback(t *testing.T, b *Bot, name string) func() {
	t.Helper()
	fn, ok := lslSDKField(t, b, name).Interface().(func())
	if !ok || fn == nil {
		t.Fatalf("lsl: SDK drift: the ws client holds no func() %s callback", name)
	}
	return fn
}

// lslAwait waits until n captured lines satisfy mark.
func lslAwait(t *testing.T, logs *testutil.LogBuffer, mark func(string) bool, n int) {
	t.Helper()
	deadline := time.Now().Add(lslWait)
	for {
		got := 0
		for _, line := range logs.Lines() {
			if mark(line) {
				got++
			}
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d expected line(s) were logged within %v; captured: %q", got, n, lslWait, logs.Lines())
		}
		time.Sleep(time.Millisecond)
	}
}

// lslConfigJSON renders the shape's two-App deployment: the sibling App (unnamed)
// and the App under test with the shape's App_ID and name and an administrator.
// Every value is written with %q, so no name can produce malformed JSON.
func lslConfigJSON(s lslShape) func(dataDir string) string {
	return func(dataDir string) string {
		return fmt.Sprintf(`{"default_lang":%q,"data_dir":%q,"mail_domain":%q,"apps":[`+
			`{"id":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,"app_id":%q,"app_secret":%q,"verification_token":%q},`+
			`{"id":%q,"name":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,"app_id":%q,"app_secret":%q,"verification_token":%q,"admin_open_id":%q}]}`,
			config.LangEN, dataDir, "mx.lsl.test",
			lslSiblingID, config.PlatformLark, "lsl-0.mx.test", "lsl-0.alloc.test", "cli_lsl_0", "lsl-secret-0", "lsl-token-0",
			s.id, s.name, config.PlatformFeishu, "lsl-1.mx.test", "lsl-1.alloc.test", "cli_lsl_1", "lsl-secret-1", "lsl-token-1",
			lslAdminOpenID)
	}
}

// lslLoadConfig loads the shape's deployment without a database.
func lslLoadConfig(t *testing.T, s lslShape) *config.Config {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(lslConfigJSON(s)(dir)), 0o644); err != nil {
		t.Fatalf("%s: write config: %v", s, err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("%s: config.Load: %v", s, err)
	}
	return cfg
}

// lslExec runs one statement against the deployment's database through a
// second pool, the way the io tests break one table and leave the rest.
func lslExec(t *testing.T, cfg *config.Config, stmt string) {
	t.Helper()
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		t.Fatalf("open a second pool: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(context.Background(), stmt); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}
