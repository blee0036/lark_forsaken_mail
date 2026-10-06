package lark

import (
	"context"
	"encoding/json"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// These tests exercise the bot custom-menu event_key -> action mapping (menu.go)
// as a pure function (menu.go had no test file of its own). They lock:
//   - that the five menu entries mandated by requirement 7.1 (quick start, my
//     domains, block management, help, language) each map to the card action the
//     equivalent card button uses, so a menu tap and a card button converge on
//     one handler;
//   - that an empty or unrecognized event_key is reported as unknown rather than
//     guessed, since event_key is untrusted input (requirements 17.1, 17.5);
//   - that the documented (README) event_key literals do not drift.
// The onBotMenu routing of the five navigation keys is exercised in
// dispatch_test.go; the routing of the broadcast key is exercised at the end of
// this file.

func TestMenuAction(t *testing.T) {
	tests := []struct {
		name       string
		eventKey   string
		wantAction string
		wantOK     bool
	}{
		{"quick start", menuKeyQuickStart, actionQuickStart, true},
		{"my domains", menuKeyMyDomains, actionMyDomains, true},
		{"block management", menuKeyBlockMgmt, actionBlockMgmt, true},
		{"help", menuKeyHelp, actionHelp, true},
		{"language", menuKeyLang, actionLang, true},
		// The broadcast key is deliberately NOT a navigation action: it is an
		// admin-only, state-creating operation that must run the broadcast
		// judgement order, so it routes to menuSendAll instead (req 10.6, 10.17).
		{"broadcast key is not a navigation action", menuKeySendAll, "", false},
		// Untrusted / unexpected keys are rejected, not guessed (req 17.1 / 17.5).
		{"empty", "", "", false},
		{"unknown", "not_a_real_key", "", false},
		// event_key is matched exactly; a whitespaced variant is not fuzzily matched.
		{"trailing space not tolerated", "quick_start ", "", false},
		{"case sensitive", "Quick_Start", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action, ok := menuAction(tt.eventKey)
			if action != tt.wantAction || ok != tt.wantOK {
				t.Errorf("menuAction(%q) = (%q,%v), want (%q,%v)",
					tt.eventKey, action, ok, tt.wantAction, tt.wantOK)
			}
		})
	}
}

// TestMenuActionKeyLiterals locks the documented event_key wire values. Operators
// enter these strings when configuring the bot menu in the developer console
// (requirement 7.1: "文档给出 event_key 清单"); a silent change here would break
// every already-configured menu.
func TestMenuActionKeyLiterals(t *testing.T) {
	literals := map[string]string{
		menuKeyQuickStart: "quick_start",
		menuKeyMyDomains:  "my_domains",
		menuKeyBlockMgmt:  "block_mgmt",
		menuKeyHelp:       "help",
		menuKeyLang:       "lang",
	}
	for got, want := range literals {
		if got != want {
			t.Errorf("menu key literal = %q, want %q", got, want)
		}
	}
}

// TestIsBroadcastMenuKey locks the split between the navigation vocabulary and the
// admin-only broadcast entry: only the exact literal "send_all" is the broadcast
// key, and — like every other event_key comparison — the match is exact, never
// trimmed or case-folded (requirements 17.1, 17.5).
func TestIsBroadcastMenuKey(t *testing.T) {
	cases := map[string]bool{
		menuKeySendAll:    true,
		"":                false,
		"send_all ":       false,
		"Send_All":        false,
		"sendall":         false,
		menuKeyQuickStart: false,
	}
	for key, want := range cases {
		if got := isBroadcastMenuKey(key); got != want {
			t.Errorf("isBroadcastMenuKey(%q) = %v, want %v", key, got, want)
		}
	}
	if menuKeySendAll != "send_all" {
		t.Errorf("menuKeySendAll = %q, want the documented literal \"send_all\"", menuKeySendAll)
	}
}

// --- the bot-menu broadcast entry (requirements 10.1, 10.2, 10.6, 10.17) ----

// TestMenuSendAll_AdminGateIsPerApp is the App dimension of the THIRD broadcast
// entry point: like the command and the card confirm, the bot menu authorizes
// against the admin_open_id of the App that owns the connection which delivered
// the event, never against any other App's (requirements 10.1, 10.2, 12.7).
//
// It also pins the shared judgement order (requirement 10.17): a bare tap by the
// App's OWN administrator passes ① and ② and reaches the usage hint, which is only
// reachable after both gates, so the menu entry cannot be silently more permissive
// or more restrictive than the command entry.
func TestMenuSendAll_AdminGateIsPerApp(t *testing.T) {
	a, bb, recA, _ := newCommandBotPair(t)
	ctx := context.Background()

	// app-b's administrator is a stranger on app-a's connection.
	if oc, err := a.menuSendAll(ctx, testAdminBOpenID, "en", "hello"); oc != dedup.Committed || err != nil {
		t.Fatalf("foreign-admin menu send_all: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, recA.last(t)), i18n.T("broadcast_forbidden", "en"); got != want {
		t.Errorf("foreign-admin menu reply = %q, want %q", got, want)
	}
	for _, leak := range []string{bb.AppID(), bb.app.Name, testAdminBOpenID} {
		if strings.Contains(textOf(t, recA.last(t)), leak) {
			t.Errorf("menu refusal leaks %q, want an app-agnostic message (req 10.2)", leak)
		}
	}
	if n := pendingCount(a); n != 0 {
		t.Errorf("app-a pending after a foreign-admin menu tap = %d, want 0", n)
	}
	if n := pendingCount(bb); n != 0 {
		t.Errorf("app-b pending after a foreign-admin menu tap on app-a = %d, want 0", n)
	}

	// A bare tap by app-a's OWN administrator gets past ① and ② to the usage hint,
	// and still stages nothing (nothing to broadcast yet).
	recA.reset()
	if oc, err := a.menuSendAll(ctx, testAdminOpenID, "en", ""); oc != dedup.Committed || err != nil {
		t.Fatalf("own-admin bare menu tap: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, recA.last(t)), i18n.T("usage_send_all", "en"); got != want {
		t.Errorf("own-admin bare menu reply = %q, want %q", got, want)
	}
	if n := pendingCount(a); n != 0 {
		t.Errorf("app-a pending after a bare menu tap = %d, want 0", n)
	}

	// A message-carrying tap stages exactly one entry, under THIS App's bucket only.
	recA.reset()
	if oc, err := a.menuSendAll(ctx, testAdminOpenID, "en", "hello everyone"); oc != dedup.Committed || err != nil {
		t.Fatalf("own-admin menu send_all: outcome=%v err=%v", oc, err)
	}
	reqID, msg, n := singlePending(t, a)
	if n != 1 || msg != "hello everyone" {
		t.Fatalf("app-a staging = (%q,%q,%d), want exactly 1 entry holding the message", reqID, msg, n)
	}
	if n := pendingCount(bb); n != 0 {
		t.Errorf("app-b pending after app-a's menu send_all = %d, want 0 (per-App buckets, req 10.7)", n)
	}
	// The confirmation card carries only the server-generated request_id.
	last := recA.last(t)
	if last.MsgType != "interactive" || !strings.Contains(last.Content, reqID) {
		t.Errorf("menu confirmation = (%q, %s), want an interactive card carrying %q", last.MsgType, last.Content, reqID)
	}
	if !strings.Contains(last.Content, "hello everyone") {
		t.Errorf("menu confirmation card does not preview the message: %s", last.Content)
	}
}

// --- the DISPATCHED broadcast menu entry (bug condition: root cause A-R1) ----

// TestOnBotMenuSendAllReachesTheBroadcastGate drives the broadcast menu key
// through the PRODUCTION dispatcher (onBotMenu) rather than through menuSendAll
// directly, which is the difference between "the entry point exists" and "the
// entry point is reachable".
//
// A `send_all` tap must leave the dispatcher with one of the four receipts the
// broadcast judgement order can produce (requirements 10.6, 10.17):
//
//	① no administrator configured -> broadcast_no_admin
//	② operator is not that admin  -> broadcast_forbidden
//	③ admin taps with no message  -> usage_send_all
//	④ a message-carrying flow     -> the confirmation card
//
// A menu event carries no text, so ③ is what the App's own administrator gets and
// ② is what any other open_id gets; ① needs an App without admin_open_id and ④
// needs a message, neither of which a bare tap on this fixture can produce, so
// both are asserted by the fix-side test rather than here.
//
// Validates: Requirements 1.1, 2.1
func TestOnBotMenuSendAllReachesTheBroadcastGate(t *testing.T) {
	a, _, recA, _ := newCommandBotPair(t)
	ctx := context.Background()

	// The receipt catalog, so a failure can say what was expected instead of the
	// silence the dispatcher currently produces.
	catalog := []string{
		i18n.T("broadcast_no_admin", "en"),
		i18n.T("broadcast_forbidden", "en"),
		i18n.T("usage_send_all", "en"),
	}

	cases := []struct {
		name     string
		operator string
		want     string
	}{
		// ③ this App's own administrator: both gates pass, so the usage hint is
		// the answer — it is only reachable AFTER ① and ②.
		{"own administrator", testAdminOpenID, i18n.T("usage_send_all", "en")},
		// ② another App's administrator is a stranger here (requirement 10.2).
		{"another App's administrator", testAdminBOpenID, i18n.T("broadcast_forbidden", "en")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			recA.reset()
			oc, err := a.onBotMenu(ctx, botMenu(c.operator, menuKeySendAll))
			if oc != dedup.Committed || err != nil {
				t.Fatalf("menu send_all: outcome=%v err=%v", oc, err)
			}
			if recA.count() == 0 {
				t.Fatalf("a send_all menu tap produced NO receipt at all (0 sends): the key never"+
					" reached the broadcast judgement order, so the tap is silently ignored"+
					" and its dedup entry is committed as done. Want one of %q (req 2.1)", catalog)
			}
			if got := textOf(t, recA.last(t)); got != c.want {
				t.Errorf("menu send_all reply = %q, want %q", got, c.want)
			}
			// A refusal or a hint stages nothing: the gate ran before any state
			// was created (requirement 10.17).
			if n := pendingCount(a); n != 0 {
				t.Errorf("pending entries after a bare send_all tap = %d, want 0", n)
			}
		})
	}
}

// --- the wired broadcast menu entry: receipts and dedup outcome (task 7.1) ---

// menuNoAdminConfigJSON is the command harness configuration with app-a's
// admin_open_id emptied (requirement 2.7 allows an App without an administrator)
// while app-b keeps its own. It is loaded through config.Load like every other
// fixture, so the Bot's App snapshot is exactly what production would build.
func menuNoAdminConfigJSON(dataDir string) string {
	return strings.Replace(commandConfigJSON(dataDir),
		`"admin_open_id": "`+testAdminOpenID+`"`, `"admin_open_id": ""`, 1)
}

// newMenuNoAdminBot returns app-a's Bot and recorder from a two-App fixture in
// which app-a has NO administrator. The guard fails the test as a fixture error
// if the rendered configuration did not take effect.
func newMenuNoAdminBot(t *testing.T) (*Bot, *recordedSends) {
	t.Helper()
	f := newCommandFixtureFrom(t, menuNoAdminConfigJSON)
	a, recA := f.bot(t, testAppAID)
	bb, _ := f.bot(t, testAppBID)
	if a.app.HasAdmin() || !bb.app.HasAdmin() {
		t.Fatalf("fixture: app-a HasAdmin=%v (want false), app-b HasAdmin=%v (want true)",
			a.app.HasAdmin(), bb.app.HasAdmin())
	}
	return a, recA
}

// TestOnBotMenuSendAllReceipts is the fix-side table of requirement 2.1: now that
// onBotMenu consults isBroadcastMenuKey before menuAction, a `send_all` tap
// produces exactly one of the four receipts of the broadcast judgement order,
// through the helpers the command and card entries share (requirements 10.6,
// 10.17, 3.11):
//
//	① no administrator configured -> broadcast_no_admin  (HasAdmin)
//	② operator is not that admin  -> broadcast_forbidden (isAdmin)
//	③ admin taps with no message  -> usage_send_all      (msg == "")
//	④ a message-carrying flow     -> the confirmation card (③ Sender → ④ staging → ⑤ card)
//
// ①–③ are driven through the PRODUCTION dispatcher. A bot-menu event carries no
// text, so ④ is unreachable from a dispatched tap by construction; it is driven
// through menuSendAll — the very function the dispatcher now calls — with a
// message body.
//
// The last group pins the other half of requirement 3.10 on the new branch:
// near-misses of the broadcast key are NOT the broadcast key. They are tapped by
// app-a's administrator, the operator for whom a false match would be most
// visible (it would produce the usage hint), and must stay a silent committed
// no-op.
//
// Validates: Requirements 2.1, 3.10, 3.11
func TestOnBotMenuSendAllReceipts(t *testing.T) {
	ctx := context.Background()
	const lang = "en" // the harness default_lang: a menu event carries no locale

	// assertOneText checks the single receipt a dispatched tap must leave behind,
	// and that the tap wrote nothing: no staging entry, no language preference
	// (lang is resolved before the dispatch now, and must still never persist).
	assertOneText := func(t *testing.T, b *Bot, rec *recordedSends, operator, want string) {
		t.Helper()
		if got := rec.count(); got != 1 {
			t.Fatalf("send_all tap sent %d message(s), want exactly 1 receipt", got)
		}
		last := rec.last(t)
		if last.ReceiveID != operator {
			t.Errorf("receipt receive_id = %q, want the tapping operator %q", last.ReceiveID, operator)
		}
		if got := textOf(t, last); got != want {
			t.Errorf("receipt = %q, want %q", got, want)
		}
		if n := pendingCount(b); n != 0 {
			t.Errorf("pending entries after a bare send_all tap = %d, want 0", n)
		}
		if l, src, found, err := b.io.GetUserLang(ctx, b.AppID(), operator); err != nil || found || l != "" || src != "" {
			t.Errorf("send_all tap stored a language preference (lang=%q source=%q found=%v err=%v), want none",
				l, src, found, err)
		}
	}

	t.Run("① no administrator configured", func(t *testing.T) {
		b, rec := newMenuNoAdminBot(t)
		// A non-admin operator: were ② checked first it would get the permission
		// text, so broadcast_no_admin here proves ① runs before ② (requirement 10.17).
		const operator = "ou_notadmin"
		oc, err := b.onBotMenu(ctx, botMenu(operator, menuKeySendAll))
		if oc != dedup.Committed || err != nil {
			t.Fatalf("menu send_all: outcome=%v err=%v, want Committed, nil", oc, err)
		}
		assertOneText(t, b, rec, operator, i18n.T("broadcast_no_admin", lang))
	})

	t.Run("② operator is not the administrator", func(t *testing.T) {
		b, rec := newCommandBot(t)
		const operator = "ou_notadmin"
		oc, err := b.onBotMenu(ctx, botMenu(operator, menuKeySendAll))
		if oc != dedup.Committed || err != nil {
			t.Fatalf("menu send_all: outcome=%v err=%v, want Committed, nil", oc, err)
		}
		assertOneText(t, b, rec, operator, i18n.T("broadcast_forbidden", lang))
	})

	t.Run("③ administrator taps with no message", func(t *testing.T) {
		b, rec := newCommandBot(t)
		oc, err := b.onBotMenu(ctx, botMenu(testAdminOpenID, menuKeySendAll))
		if oc != dedup.Committed || err != nil {
			t.Fatalf("menu send_all: outcome=%v err=%v, want Committed, nil", oc, err)
		}
		assertOneText(t, b, rec, testAdminOpenID, i18n.T("usage_send_all", lang))
	})

	t.Run("④ message-carrying flow gets the confirmation card", func(t *testing.T) {
		b, rec := newCommandBot(t)
		const msg = "menu broadcast body"
		oc, err := b.menuSendAll(ctx, testAdminOpenID, lang, msg)
		if oc != dedup.Committed || err != nil {
			t.Fatalf("menuSendAll: outcome=%v err=%v, want Committed, nil", oc, err)
		}
		if got := rec.count(); got != 1 {
			t.Fatalf("message-carrying menu flow sent %d message(s), want exactly 1 confirmation card", got)
		}
		reqID, staged, n := singlePending(t, b)
		if n != 1 || staged != msg {
			t.Fatalf("staging = (%q,%q,%d), want exactly 1 entry holding the message", reqID, staged, n)
		}
		last := rec.last(t)
		if last.MsgType != "interactive" || last.ReceiveID != testAdminOpenID {
			t.Fatalf("receipt = (%q to %q), want an interactive card to the administrator", last.MsgType, last.ReceiveID)
		}
		if !strings.Contains(last.Content, reqID) || !strings.Contains(last.Content, msg) {
			t.Errorf("confirmation card does not carry request_id %q and the message: %s", reqID, last.Content)
		}
	})

	nearMisses := []struct{ name, key string }{
		{"case folded", "Send_All"},
		{"trailing space", "send_all "},
		{"leading space", " send_all"},
		{"no separator", "sendall"},
		{"hyphen separator", "send-all"},
	}
	for _, nm := range nearMisses {
		key := nm.key
		t.Run("near-miss key stays ignored: "+nm.name, func(t *testing.T) {
			b, rec := newCommandBot(t)
			oc, err := b.onBotMenu(ctx, botMenu(testAdminOpenID, key))
			if oc != dedup.Committed || err != nil {
				t.Fatalf("onBotMenu(%q) = (%v,%v), want (Committed,nil)", key, oc, err)
			}
			if got := rec.count(); got != 0 {
				t.Errorf("onBotMenu(%q) sent %d message(s), want 0 (safe ignore, requirement 17.1)", key, got)
			}
			if n := pendingCount(b); n != 0 {
				t.Errorf("onBotMenu(%q) staged %d pending broadcast(s), want 0", key, n)
			}
		})
	}
}

// menuFlakySends is a Sender transport whose message sends fail with a non-zero
// business code while fail is set. attempts counts every message request that
// reached the transport; delivered records only the ones that succeeded.
type menuFlakySends struct {
	fail      atomic.Bool
	attempts  atomic.Int64
	delivered recordedSends
}

// sender builds a *LarkSender over f, on the same fake HTTP transport the rest
// of the package's senders use. A non-zero business code is what SendText /
// SendCard turn into an error, and neither retries it.
func (f *menuFlakySends) sender() *LarkSender {
	return newFakeSender(func(req *http.Request, body []byte) *http.Response {
		if !strings.HasSuffix(req.URL.Path, "/im/v1/messages") {
			return jsonResp(`{"code":0,"msg":"ok"}`)
		}
		f.attempts.Add(1)
		if f.fail.Load() {
			return jsonResp(`{"code":230001,"msg":"menu injected send failure"}`)
		}
		var mb messageBody
		_ = json.Unmarshal(body, &mb)
		f.delivered.add(mb)
		return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_menu"}}`)
	})
}

// TestOnBotMenuSendAllReceiptFailureLeavesDedupEntryRetryable pins the dedup half
// of requirement 2.1: the receipt of a `send_all` tap decides the dedup outcome.
// While the tap was unrouted the handler returned dedup.Committed with no
// receipt, so the platform's redelivery was swallowed as "done". Now every
// receipt is b.reply / b.replyCard's own outcome: a failed delivery is NOT
// Committed, so the guard aborts the (App_ID, event_id) entry and the SAME key
// is processed again on redelivery; once the receipt is delivered the entry is
// committed and a further replay is answered from the cache without re-running.
//
// The three dispatched receipts go through the production wrapper chain
// (wrapEvent -> guardErr -> onBotMenu). The Bot's reply Sender is swapped for
// the flaky one; the App_Registry keeps the fixture's Sender, which only step ③
// of a message-carrying flow consults. The confirmation card (④) is driven
// through menuSendAll, where a failed delivery must also roll the staging entry
// back so a retry starts a clean confirmation.
//
// Validates: Requirements 2.1, 3.11
func TestOnBotMenuSendAllReceiptFailureLeavesDedupEntryRetryable(t *testing.T) {
	ctx := context.Background()
	const lang = "en"

	cases := []struct {
		name     string
		bot      func(t *testing.T) *Bot
		operator string
		wantKey  string
	}{
		{"broadcast_no_admin", func(t *testing.T) *Bot { b, _ := newMenuNoAdminBot(t); return b }, "ou_notadmin", "broadcast_no_admin"},
		{"broadcast_forbidden", func(t *testing.T) *Bot { b, _ := newCommandBot(t); return b }, "ou_notadmin", "broadcast_forbidden"},
		{"usage_send_all", func(t *testing.T) *Bot { b, _ := newCommandBot(t); return b }, testAdminOpenID, "usage_send_all"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := c.bot(t)
			flaky := &menuFlakySends{}
			b.sender = flaky.sender()
			flaky.fail.Store(true)

			// The handler's own verdict on a failed receipt: not Committed.
			if oc, err := b.onBotMenu(ctx, botMenu(c.operator, menuKeySendAll)); oc == dedup.Committed || err == nil {
				t.Fatalf("send_all tap with an undeliverable receipt: outcome=%v err=%v, want a non-Committed outcome and an error", oc, err)
			}

			handle := wrapEvent(b, b.onBotMenu)
			ev := sgMenuEvent(c.operator, menuKeySendAll, "menu-retry-"+c.name)
			before := flaky.attempts.Load()

			// 1st delivery: the receipt cannot be sent -> retryable error, entry aborted.
			if err := handle(ctx, ev); err == nil {
				t.Fatalf("1st delivery with a failing Sender returned nil, want a retryable error")
			}
			if got := flaky.attempts.Load() - before; got != 1 {
				t.Fatalf("1st delivery made %d send attempt(s), want 1", got)
			}

			// 2nd delivery of the SAME key: re-processed (not answered from the cache).
			flaky.fail.Store(false)
			if err := handle(ctx, ev); err != nil {
				t.Fatalf("redelivery with a healthy Sender returned %v, want nil", err)
			}
			if got := flaky.attempts.Load() - before; got != 2 {
				t.Fatalf("redelivery made %d cumulative send attempt(s), want 2: the aborted entry was not retried", got)
			}
			if got := flaky.delivered.count(); got != 1 {
				t.Fatalf("delivered %d receipt(s), want exactly 1", got)
			}
			if got, want := textOf(t, flaky.delivered.last(t)), i18n.T(c.wantKey, lang); got != want {
				t.Errorf("retried receipt = %q, want %q", got, want)
			}

			// 3rd delivery: the entry is committed now, so the replay is not re-run.
			if err := handle(ctx, ev); err != nil {
				t.Fatalf("replay after a delivered receipt returned %v, want nil", err)
			}
			if got := flaky.attempts.Load() - before; got != 2 {
				t.Errorf("replay after commit made %d cumulative send attempt(s), want 2 (answered from the dedup cache)", got)
			}
			if n := pendingCount(b); n != 0 {
				t.Errorf("pending entries after the bare-tap flow = %d, want 0", n)
			}
		})
	}

	t.Run("confirmation card", func(t *testing.T) {
		b, _ := newCommandBot(t)
		flaky := &menuFlakySends{}
		b.sender = flaky.sender()
		flaky.fail.Store(true)

		oc, err := b.menuSendAll(ctx, testAdminOpenID, lang, "menu broadcast body")
		if oc == dedup.Committed || err == nil {
			t.Fatalf("undeliverable confirmation card: outcome=%v err=%v, want a non-Committed outcome and an error", oc, err)
		}
		if n := pendingCount(b); n != 0 {
			t.Fatalf("pending entries after an undeliverable confirmation = %d, want 0 (rolled back)", n)
		}

		flaky.fail.Store(false)
		if oc, err := b.menuSendAll(ctx, testAdminOpenID, lang, "menu broadcast body"); oc != dedup.Committed || err != nil {
			t.Fatalf("retried confirmation: outcome=%v err=%v, want Committed, nil", oc, err)
		}
		if n := pendingCount(b); n != 1 {
			t.Errorf("pending entries after the retried confirmation = %d, want exactly 1", n)
		}
		if got := flaky.delivered.count(); got != 1 || flaky.delivered.last(t).MsgType != "interactive" {
			t.Errorf("delivered %d message(s), want exactly 1 interactive confirmation card", got)
		}
	})
}
