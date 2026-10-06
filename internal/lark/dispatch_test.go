package lark

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
)

// These tests exercise the concrete event routing (dispatch.go) directly at the
// onMessage / onBotMenu / onCardAction level, bypassing the lifecycle + dedup
// guard (bot_test.go owns those). They reuse the commands_test.go harness
// (newCommandBot + recording Sender over a real in-memory IO) so both the
// authorization decision and the resulting side effect / pushed message can be
// asserted. Requirement coverage: 18.1 (p2p gate), 8.6 (first-message command),
// 7.2/8.4 (welcome vs hint), 7.1/17.1 (menu event_key), 17.2/17.3/17.5 (operator
// ownership + safe handling of untrusted values), 13.2 (broadcast admin check),
// 9.2/9.3 (locale detection + no-write-on-missing-locale).

// --- SDK event builders ----------------------------------------------------

func sp(s string) *string { return &s }

func p2pMessage(openID, text string) *larkim.P2MessageReceiveV1 {
	return messageWithUA(openID, text, chatTypeP2P, "")
}

func messageWithUA(openID, text, chatType, ua string) *larkim.P2MessageReceiveV1 {
	content, _ := json.Marshal(map[string]string{"text": text})
	c := string(content)
	mt := msgTypeText
	msg := &larkim.EventMessage{ChatType: sp(chatType), MessageType: &mt, Content: &c}
	if ua != "" {
		msg.UserAgent = sp(ua)
	}
	return &larkim.P2MessageReceiveV1{
		EventV2Base: &larkevent.EventV2Base{Header: &larkevent.EventHeader{EventID: "evt"}},
		Event: &larkim.P2MessageReceiveV1Data{
			Sender:  &larkim.EventSender{SenderId: &larkim.UserId{OpenId: sp(openID)}},
			Message: msg,
		},
	}
}

func botMenu(openID, eventKey string) *larkapplication.P2BotMenuV6 {
	return &larkapplication.P2BotMenuV6{
		Event: &larkapplication.P2BotMenuV6Data{
			Operator: &larkapplication.Operator{OperatorId: &larkapplication.UserId{OpenId: sp(openID)}},
			EventKey: sp(eventKey),
		},
	}
}

func cardAction(openID string, value map[string]interface{}) *callback.CardActionTriggerEvent {
	return &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: openID},
			Action:   &callback.CallBackAction{Value: value},
		},
	}
}

// updatedCardJSON asserts resp is an in-place card UPDATE — Card populated with a
// "raw" schema-2.0 payload and NO Toast — and returns the carried Card 2.0 JSON.
// This is the navigation feedback that REPLACES the tapped card instead of
// sending a new message (requirement 7.5, "就地更新原卡片"). It reads the card out of
// the SDK Card.Data field, where onCardAction stashes it as a json.RawMessage.
func updatedCardJSON(t *testing.T, resp *callback.CardActionTriggerResponse) string {
	t.Helper()
	if resp == nil {
		t.Fatal("response is nil, want an in-place card update")
	}
	if resp.Toast != nil {
		t.Fatalf("response carried a Toast %+v, want a Card update only", resp.Toast)
	}
	if resp.Card == nil {
		t.Fatal("response.Card is nil, want an in-place card update")
	}
	if resp.Card.Type != cardTypeRaw {
		t.Errorf("card update type = %q, want %q", resp.Card.Type, cardTypeRaw)
	}
	// Guard against a regression to the legacy value that breaks schema-2.0
	// rendering on the client (surfaces as toast "code: 200672").
	if resp.Card.Type == "card_json" {
		t.Error("card update type is the legacy \"card_json\"; schema-2.0 cards must use \"raw\"")
	}
	raw, ok := resp.Card.Data.(json.RawMessage)
	if !ok {
		t.Fatalf("card update data type = %T, want json.RawMessage", resp.Card.Data)
	}
	if !json.Valid(raw) {
		t.Fatalf("card update data is not valid JSON: %s", raw)
	}
	return string(raw)
}

// cardHeaderTitle decodes header.title.content out of a Card 2.0 JSON string,
// reusing the fixture helpers from cards_test.go.
func cardHeaderTitle(t *testing.T, cardJSON string) string {
	t.Helper()
	root := mustCardMap(t, cardJSON)
	hdr := childMap(t, root, "header")
	title := childMap(t, hdr, "title")
	return strField(t, title, "content")
}

// --- onMessage -------------------------------------------------------------

func TestOnMessage_GroupChatIgnored(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.onMessage(context.Background(), messageWithUA("ou_user", "/bind example.com", "group", ""))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("group message: outcome=%v err=%v", oc, err)
	}
	if rec.count() != 0 {
		t.Errorf("group message produced %d sends, want 0 (ignored per req 18.1)", rec.count())
	}
	if domains, _ := b.io.GetUserDomains(context.Background(), b.AppID(), "ou_user"); len(domains) != 0 {
		t.Errorf("group message must not bind a domain, got %v", domains)
	}
}

func TestOnMessage_FirstCommandExecutesNotSwallowed(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	// A legal command as the very first message must execute (requirement 8.6),
	// not fall into the welcome flow.
	oc, err := b.onMessage(ctx, p2pMessage("ou_user", "/bind Example.COM"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("first command: outcome=%v err=%v", oc, err)
	}
	domains, _ := b.io.GetUserDomains(ctx, b.AppID(), "ou_user")
	if len(domains) != 1 || domains[0] != "example.com" {
		t.Fatalf("first-message /bind did not bind: domains=%v", domains)
	}
	if got := textOf(t, rec.last(t)); !strings.Contains(got, "example.com") {
		t.Errorf("bind confirmation %q missing domain", got)
	}
}

func TestOnMessage_EmptyAndStartEnterWelcome(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	for _, text := range []string{"", "/start"} {
		rec.reset()
		oc, err := b.onMessage(ctx, p2pMessage("ou_user", text))
		if oc != dedup.Committed || err != nil {
			t.Fatalf("welcome trigger %q: outcome=%v err=%v", text, oc, err)
		}
		last := rec.last(t)
		if last.MsgType != "interactive" {
			t.Fatalf("welcome trigger %q msg_type=%q, want interactive", text, last.MsgType)
		}
		// A new (unbound) user gets the welcome card with the Quick Start button.
		if !strings.Contains(last.Content, `"action":"`+actionQuickStart+`"`) {
			t.Errorf("welcome card for %q missing quick_start button: %s", text, last.Content)
		}
	}
}

func TestOnMessage_UnknownTextShowsHint(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.onMessage(context.Background(), p2pMessage("ou_user", "just chatting"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("unknown text: outcome=%v err=%v", oc, err)
	}
	last := rec.last(t)
	if last.MsgType != "interactive" {
		t.Fatalf("hint msg_type=%q, want interactive", last.MsgType)
	}
	// Requirement 8.4: friendly hint with Help + Main Menu buttons.
	if !strings.Contains(last.Content, `"action":"`+actionHelp+`"`) ||
		!strings.Contains(last.Content, `"action":"`+actionMainMenu+`"`) {
		t.Errorf("unknown-text hint missing help/main-menu buttons: %s", last.Content)
	}
}

func TestOnMessage_MissingSenderIgnored(t *testing.T) {
	b, rec := newCommandBot(t)
	ev := p2pMessage("ou_user", "/bind example.com")
	ev.Event.Sender = nil // no trusted operator
	oc, err := b.onMessage(context.Background(), ev)
	if oc != dedup.Committed || err != nil {
		t.Fatalf("missing sender: outcome=%v err=%v", oc, err)
	}
	if rec.count() != 0 {
		t.Errorf("missing sender produced %d sends, want 0", rec.count())
	}
}

// --- onBotMenu -------------------------------------------------------------

func TestOnBotMenu_RoutesKnownEventKey(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.onBotMenu(context.Background(), botMenu("ou_user", menuKeyMyDomains))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("menu my_domains: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("menu my_domains msg_type=%q, want interactive", last.MsgType)
	}
}

func TestOnBotMenu_UnknownEventKeyIgnored(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.onBotMenu(context.Background(), botMenu("ou_user", "not_a_real_key"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("unknown menu key: outcome=%v err=%v", oc, err)
	}
	if rec.count() != 0 {
		t.Errorf("unknown menu key produced %d sends, want 0 (safe ignore per req 17.1)", rec.count())
	}
}

func TestOnBotMenu_QuickStartBindsDefault(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()
	oc, err := b.onBotMenu(ctx, botMenu("ou_user", menuKeyQuickStart))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("menu quick_start: outcome=%v err=%v", oc, err)
	}
	domains, _ := b.io.GetUserDomains(ctx, b.AppID(), "ou_user")
	if len(domains) != 1 {
		t.Fatalf("quick start bound %d domains, want 1", len(domains))
	}
	// Quick start allocates under THIS App's default_mail_domain (the allocation
	// parent), never under its mail_domain (the MX target / SMTP greeting host
	// only) and never under another App's parent (requirements 1.5, 1.6, 6.7).
	if !strings.HasSuffix(domains[0], "."+b.app.DefaultMailDomain) {
		t.Errorf("quick start domain %q is not a subdomain of app %s's default_mail_domain %q",
			domains[0], b.AppID(), b.app.DefaultMailDomain)
	}
	if strings.HasSuffix(domains[0], "."+b.app.MailDomain) {
		t.Errorf("quick start domain %q was allocated under mail_domain %q; mail_domain must never be used for allocation", domains[0], b.app.MailDomain)
	}
	if rec.count() == 0 {
		t.Error("quick start sent no confirmation")
	}
}

// TestOnBotMenu_QuickStartUsesTheReceivingAppsParent is the App dimension of
// quick start (requirements 6.7, 12.7): the allocation parent comes from the App
// that owns the connection which delivered the menu tap, so the SAME open_id
// tapping Quick Start on two Apps gets two domains under two different parents,
// and neither domain appears in the other App's list.
func TestOnBotMenu_QuickStartUsesTheReceivingAppsParent(t *testing.T) {
	a, bb, _, _ := newCommandBotPair(t)
	ctx := context.Background()
	const user = "ou_shared"

	for _, bot := range []*Bot{a, bb} {
		if oc, err := bot.onBotMenu(ctx, botMenu(user, menuKeyQuickStart)); oc != dedup.Committed || err != nil {
			t.Fatalf("app %s quick_start: outcome=%v err=%v", bot.AppID(), oc, err)
		}
	}

	aDomains, err := a.io.GetUserDomains(ctx, a.AppID(), user)
	if err != nil || len(aDomains) != 1 {
		t.Fatalf("app-a domains = %v (err=%v), want exactly 1", aDomains, err)
	}
	bDomains, err := bb.io.GetUserDomains(ctx, bb.AppID(), user)
	if err != nil || len(bDomains) != 1 {
		t.Fatalf("app-b domains = %v (err=%v), want exactly 1", bDomains, err)
	}
	if !strings.HasSuffix(aDomains[0], "."+a.app.DefaultMailDomain) {
		t.Errorf("app-a allocated %q, want a subdomain of %q", aDomains[0], a.app.DefaultMailDomain)
	}
	if !strings.HasSuffix(bDomains[0], "."+bb.app.DefaultMailDomain) {
		t.Errorf("app-b allocated %q, want a subdomain of %q", bDomains[0], bb.app.DefaultMailDomain)
	}
	if aDomains[0] == bDomains[0] {
		t.Fatalf("both Apps allocated the same domain %q; `domain` is globally unique", aDomains[0])
	}
}

// --- onCardAction ----------------------------------------------------------

func TestOnCardAction_MissingOperatorIgnored(t *testing.T) {
	b, rec := newCommandBot(t)
	ev := cardAction("", map[string]interface{}{"action": actionMyDomains})
	resp, oc, err := b.onCardAction(context.Background(), ev)
	if oc != dedup.Committed || err != nil {
		t.Fatalf("missing operator: outcome=%v err=%v", oc, err)
	}
	if resp != nil {
		t.Errorf("missing operator response = %v, want nil", resp)
	}
	if rec.count() != 0 {
		t.Errorf("missing operator produced %d sends, want 0", rec.count())
	}
}

func TestOnCardAction_UnknownActionSafeToast(t *testing.T) {
	b, rec := newCommandBot(t)
	resp, oc, err := b.onCardAction(context.Background(), cardAction("ou_user", map[string]interface{}{"action": "totally_unknown"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("unknown action: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("unknown action must return a harmless toast, got %v", resp)
	}
	if rec.count() != 0 {
		t.Errorf("unknown action produced %d sends, want 0 (no state change)", rec.count())
	}
}

func TestOnCardAction_MissingValueSafeToast(t *testing.T) {
	b, _ := newCommandBot(t)
	// Action present but Value empty -> decodeCardValue fails -> safe toast.
	ev := &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_user"},
			Action:   &callback.CallBackAction{},
		},
	}
	resp, oc, err := b.onCardAction(context.Background(), ev)
	if oc != dedup.Committed || err != nil {
		t.Fatalf("missing value: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("missing value must return a harmless toast, got %v", resp)
	}
}

// TestOnCardAction_NavigationUpdatesInPlace proves every card-callback NAVIGATION
// action updates the TAPPED card in place — the callback response carries the
// target card (type raw) and NO new message is sent — instead of spamming
// the DM with a fresh card on every tap (requirement 7.5, "就地更新原卡片或 toast，
// 不刷屏"). Each case decodes the returned card and asserts a distinguishing
// feature (header title + a button/marker unique to that target card).
func TestOnCardAction_NavigationUpdatesInPlace(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		seed       func(t *testing.T, b *Bot)
		value      map[string]interface{}
		wantTitle  string   // header title (resolved for the default "en" lang)
		wantSubstr []string // distinguishing markers in the target card JSON
	}{
		{
			name:       "main_menu",
			value:      map[string]interface{}{"action": actionMainMenu},
			wantTitle:  i18n.T("main_menu", "en"),
			wantSubstr: []string{`"action":"` + actionQuickStart + `"`, `"action":"` + actionMyDomains + `"`},
		},
		{
			name:       "back",
			value:      map[string]interface{}{"action": actionBack},
			wantTitle:  i18n.T("main_menu", "en"),
			wantSubstr: []string{`"action":"` + actionMyDomains + `"`},
		},
		{
			name:       "my_domains",
			seed:       func(t *testing.T, b *Bot) { mustBind(t, b, "ou_user", "alpha.com") },
			value:      map[string]interface{}{"action": actionMyDomains},
			wantTitle:  i18n.T("menu_my_domains", "en"),
			wantSubstr: []string{"alpha.com", `"action":"` + actionAddDomain + `"`},
		},
		{
			name:       "add_domain form",
			value:      map[string]interface{}{"action": actionAddDomain},
			wantTitle:  i18n.T("form_bind_title", "en"),
			wantSubstr: []string{`"tag":"form"`, `"action":"` + actionBindSubmit + `"`},
		},
		{
			name:       "block_mgmt menu",
			value:      map[string]interface{}{"action": actionBlockMgmt},
			wantTitle:  i18n.T("menu_block_mgmt", "en"),
			wantSubstr: []string{`"action":"` + actionBlockedDomains + `"`, `"action":"` + actionBlockedSenders + `"`},
		},
		{
			name: "blocked_domains list",
			seed: func(t *testing.T, b *Bot) {
				if _, err := b.io.BlockDomain(ctx, b.AppID(), "ou_user", "evil.com"); err != nil {
					t.Fatalf("seed block domain: %v", err)
				}
			},
			value:      map[string]interface{}{"action": actionBlockedDomains},
			wantTitle:  i18n.T("menu_block_mgmt", "en"),
			wantSubstr: []string{"evil.com", `"action":"` + actionUnblockDomain + `"`},
		},
		{
			name:       "help menu",
			value:      map[string]interface{}{"action": actionHelp},
			wantTitle:  i18n.T("menu_help", "en"),
			wantSubstr: []string{`"action":"` + actionHelpDetail + `"`},
		},
		{
			name:       "help_detail",
			value:      map[string]interface{}{"action": actionHelpDetail, "category": helpCatDomain},
			wantTitle:  i18n.T("menu_help", "en"),
			wantSubstr: []string{`"action":"` + actionHelp + `"`}, // back-to-help button
		},
		{
			name:       "lang",
			value:      map[string]interface{}{"action": actionLang},
			wantTitle:  i18n.T("menu_lang", "en"),
			wantSubstr: []string{`"action":"` + actionSetLang + `"`},
		},
		{
			name:       "dismiss confirm",
			value:      map[string]interface{}{"action": actionDismiss, "domain": "gone.com"},
			wantTitle:  i18n.T("btn_dismiss", "en"),
			wantSubstr: []string{"gone.com", `"action":"` + actionDismissYes + `"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, rec := newCommandBot(t)
			if tc.seed != nil {
				tc.seed(t, b)
			}
			rec.reset() // ignore any incidental sends from seeding

			resp, oc, err := b.onCardAction(ctx, cardAction("ou_user", tc.value))
			if oc != dedup.Committed || err != nil {
				t.Fatalf("%s: outcome=%v err=%v", tc.name, oc, err)
			}
			cardJSON := updatedCardJSON(t, resp)
			if got := cardHeaderTitle(t, cardJSON); got != tc.wantTitle {
				t.Errorf("%s: card title = %q, want %q", tc.name, got, tc.wantTitle)
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(cardJSON, sub) {
					t.Errorf("%s: target card missing %q:\n%s", tc.name, sub, cardJSON)
				}
			}
			// The whole point of requirement 7.5: no new message is sent.
			if rec.count() != 0 {
				t.Errorf("%s: sent %d message(s), want 0 (in-place update, no chat spam)", tc.name, rec.count())
			}
		})
	}
}

// mustBind is a tiny seed helper: bind a domain for an operator or fail the test.
func mustBind(t *testing.T, b *Bot, operator, domain string) {
	t.Helper()
	if _, err := b.io.Bind(context.Background(), b.AppID(), operator, domain); err != nil {
		t.Fatalf("seed bind %q for %s in app %s: %v", domain, operator, b.AppID(), err)
	}
}

func TestOnCardAction_DismissYesEnforcesOwnership(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()

	// ou_owner owns the domain; ou_attacker attempts dismiss_yes on it.
	if _, err := b.io.Bind(ctx, b.AppID(), "ou_owner", "victim.com"); err != nil {
		t.Fatalf("seed owner bind: %v", err)
	}
	resp, oc, err := b.onCardAction(ctx, cardAction("ou_attacker",
		map[string]interface{}{"action": actionDismissYes, "domain": "victim.com"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("cross-user dismiss_yes: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("toast_domain_not_yours", "en") {
		t.Fatalf("cross-user dismiss_yes toast = %v, want 'not yours'", resp)
	}
	// Requirement 17.3: the victim's domain must be untouched.
	if domains, _ := b.io.GetUserDomains(ctx, b.AppID(), "ou_owner"); len(domains) != 1 || domains[0] != "victim.com" {
		t.Errorf("owner's domain was affected by another user: %v", domains)
	}
}

func TestOnCardAction_DismissYesOwnerSucceeds(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	if _, err := b.io.Bind(ctx, b.AppID(), "ou_user", "mine.com"); err != nil {
		t.Fatalf("seed bind: %v", err)
	}
	resp, oc, err := b.onCardAction(ctx, cardAction("ou_user",
		map[string]interface{}{"action": actionDismissYes, "domain": "mine.com"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("owner dismiss_yes: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("toast_unbound", "en") {
		t.Fatalf("owner dismiss_yes toast = %v, want unbound", resp)
	}
	if domains, _ := b.io.GetUserDomains(ctx, b.AppID(), "ou_user"); len(domains) != 0 {
		t.Errorf("domain not unbound: %v", domains)
	}
}

// TestOnCardAction_DismissYesIsScopedToTheReceivingApp is the App dimension of
// requirement 7.2: a domain bound under app-b is invisible to app-a, so app-a's
// dismiss_yes for the SAME open_id and the SAME domain deletes nothing and app-b's
// binding survives byte-for-byte. The App_ID comes from the receiving connection,
// never from the (untrusted) card value (requirements 7.1, 12.7).
func TestOnCardAction_DismissYesIsScopedToTheReceivingApp(t *testing.T) {
	a, bb, _, _ := newCommandBotPair(t)
	ctx := context.Background()
	const user = "ou_shared"

	if _, err := bb.io.Bind(ctx, bb.AppID(), user, "bonly.example"); err != nil {
		t.Fatalf("seed app-b bind: %v", err)
	}

	// The same open_id taps Dismiss on app-a's card, and even smuggles app-b's
	// App_ID into the value — which must be ignored entirely.
	resp, oc, err := a.onCardAction(ctx, cardAction(user, map[string]interface{}{
		"action": actionDismissYes,
		"domain": "bonly.example",
		"app_id": bb.AppID(), // forged; must never be read
	}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("cross-app dismiss_yes: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("toast_domain_not_yours", "en") {
		t.Fatalf("cross-app dismiss_yes toast = %v, want 'not yours'", resp)
	}
	if domains, _ := bb.io.GetUserDomains(ctx, bb.AppID(), user); len(domains) != 1 || domains[0] != "bonly.example" {
		t.Errorf("app-b binding was affected by an app-a dismiss: %v (req 7.2)", domains)
	}
}

func TestOnCardAction_BindSubmitFromForm(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	ev := cardAction("ou_user", map[string]interface{}{"action": actionBindSubmit})
	ev.Event.Action.FormValue = map[string]interface{}{bindDomainField: "Form.Example"}
	resp, oc, err := b.onCardAction(ctx, ev)
	if oc != dedup.Committed || err != nil {
		t.Fatalf("bind_submit: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("bind_submit must return a toast, got %v", resp)
	}
	if domains, _ := b.io.GetUserDomains(ctx, b.AppID(), "ou_user"); len(domains) != 1 || domains[0] != "form.example" {
		t.Errorf("bind_submit domains = %v, want [form.example]", domains)
	}
}

func TestOnCardAction_SetLangPersistsManual(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	resp, oc, err := b.onCardAction(ctx, cardAction("ou_user",
		map[string]interface{}{"action": actionSetLang, "lang": "zh"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("set_lang: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("lang_set", "zh") {
		t.Fatalf("set_lang toast = %v, want zh confirmation", resp)
	}
	lang, source, found, err := b.io.GetUserLang(ctx, b.AppID(), "ou_user")
	if err != nil || !found || lang != config.LangZH || source != db.LangSourceManual {
		t.Fatalf("stored lang = (%q,%q,%v,%v), want (zh,manual,true,nil)", lang, source, found, err)
	}
}

func TestOnCardAction_PaginationClampsUntrustedPage(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()
	mustBind(t, b, "ou_user", "a.com")
	rec.reset()

	// A wildly out-of-range page must not error; buildDomainListCard clamps it,
	// and the clamped list is returned as an in-place card update (no new send).
	resp, oc, err := b.onCardAction(ctx, cardAction("ou_user",
		map[string]interface{}{"action": actionDomainsPage, "page": 9999}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("domains_page clamp: outcome=%v err=%v", oc, err)
	}
	cardJSON := updatedCardJSON(t, resp)
	if !strings.Contains(cardJSON, "a.com") {
		t.Errorf("clamped domains_page card did not render the domain list:\n%s", cardJSON)
	}
	if rec.count() != 0 {
		t.Errorf("domains_page sent %d message(s), want 0 (in-place update)", rec.count())
	}
}

// TestOnCardAction_ConsecutivePaginationUpdatesInPlace walks a multi-page domain
// list Next -> Prev (page 0 -> 1 -> 0). Every tap must UPDATE the tapped card in
// place with the correct page, and across the whole walk NOT a single new message
// may be sent — the regression that requirement 7.5 forbids (each tap previously
// spammed a new card into the DM).
func TestOnCardAction_ConsecutivePaginationUpdatesInPlace(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()
	// Seed two pages' worth of domains (listPageSize per page => 7 spans 2 pages).
	for _, d := range []string{"aa.com", "bb.com", "cc.com", "dd.com", "ee.com", "ff.com", "gg.com"} {
		mustBind(t, b, "ou_user", d)
	}
	rec.reset()

	// lastPage index is 1 (2 pages total); the page indicator is 1-based.
	const totalPages = 2
	for i, page := range []int{0, 1, 0} {
		resp, oc, err := b.onCardAction(ctx, cardAction("ou_user",
			map[string]interface{}{"action": actionDomainsPage, "page": page}))
		if oc != dedup.Committed || err != nil {
			t.Fatalf("tap %d (page %d): outcome=%v err=%v", i, page, oc, err)
		}
		cardJSON := updatedCardJSON(t, resp)
		if got := cardHeaderTitle(t, cardJSON); got != i18n.T("menu_my_domains", "en") {
			t.Errorf("tap %d: title = %q, want my-domains", i, got)
		}
		// The page indicator uniquely identifies which page rendered (1-based).
		if want := i18n.Tf("page_indicator", "en", page+1, totalPages); !strings.Contains(cardJSON, want) {
			t.Errorf("tap %d: card missing page indicator %q:\n%s", i, want, cardJSON)
		}
	}
	if rec.count() != 0 {
		t.Fatalf("consecutive pagination sent %d message(s), want 0 (no chat spam)", rec.count())
	}
}

// --- detectLang (requirements 9.2 / 9.3) -----------------------------------

func TestDetectLang_DBPreferenceWins(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	if err := b.io.SetUserLang(ctx, b.AppID(), "ou_user", config.LangZH, db.LangSourceManual); err != nil {
		t.Fatalf("seed manual lang: %v", err)
	}
	// Even with an English event locale, the stored manual preference wins.
	if got := b.detectLang(ctx, b.AppID(), "ou_user", "en_US"); got != config.LangZH {
		t.Errorf("detectLang = %q, want zh (DB preference wins)", got)
	}
}

func TestDetectLang_AutoPersistFromLocale(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	if got := b.detectLang(ctx, b.AppID(), "ou_user", "zh_CN"); got != config.LangZH {
		t.Errorf("detectLang(zh_CN) = %q, want zh", got)
	}
	lang, source, found, err := b.io.GetUserLang(ctx, b.AppID(), "ou_user")
	if err != nil || !found || lang != config.LangZH || source != db.LangSourceAuto {
		t.Fatalf("auto-persisted lang = (%q,%q,%v,%v), want (zh,auto,true,nil)", lang, source, found, err)
	}
}

func TestDetectLang_MissingLocaleUsesDefaultNoDBWrite(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	// No stored preference and no event locale (menu / card callback path).
	if got := b.detectLang(ctx, b.AppID(), "ou_user", ""); got != b.cfg.DefaultLang {
		t.Errorf("detectLang(no locale) = %q, want default %q", got, b.cfg.DefaultLang)
	}
	// Requirement 9.3: a missing locale must NOT persist anything.
	if _, _, found, _ := b.io.GetUserLang(ctx, b.AppID(), "ou_user"); found {
		t.Error("detectLang persisted a preference despite a missing locale")
	}
}

// TestDetectLang_IsAppScoped locks requirement 12.4: the language preference is
// keyed by (App_ID, open_id), so a preference stored for app-a's user is invisible
// to app-b's identically-named user, and app-b's own auto-detection writes only
// its own row.
func TestDetectLang_IsAppScoped(t *testing.T) {
	a, bb, _, _ := newCommandBotPair(t)
	ctx := context.Background()
	const user = "ou_shared"

	if err := a.io.SetUserLang(ctx, a.AppID(), user, config.LangZH, db.LangSourceManual); err != nil {
		t.Fatalf("seed app-a manual lang: %v", err)
	}
	// app-b has no row for this open_id, so an en_US locale resolves to en for it
	// while app-a keeps its stored zh.
	if got := bb.detectLang(ctx, bb.AppID(), user, "en_US"); got != config.LangEN {
		t.Errorf("app-b detectLang = %q, want en (app-a's preference must not leak)", got)
	}
	if lang, source, found, err := a.io.GetUserLang(ctx, a.AppID(), user); err != nil || !found ||
		lang != config.LangZH || source != db.LangSourceManual {
		t.Errorf("app-a lang after app-b's detection = (%q,%q,%v,%v), want (zh,manual,true,nil)", lang, source, found, err)
	}
	if lang, source, found, err := bb.io.GetUserLang(ctx, bb.AppID(), user); err != nil || !found ||
		lang != config.LangEN || source != db.LangSourceAuto {
		t.Errorf("app-b lang = (%q,%q,%v,%v), want (en,auto,true,nil)", lang, source, found, err)
	}
}

func TestLocaleFromUserAgent(t *testing.T) {
	tests := []struct {
		ua   string
		want string
	}{
		{"Mozilla/5.0 Lark/6.7.5 LarkLocale/en_US ttnet SDK-Version/6.7.8", "en_US"},
		{"... LarkLocale/zh_CN", "zh_CN"},
		{"no locale here", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := localeFromUserAgent(tt.ua); got != tt.want {
			t.Errorf("localeFromUserAgent(%q) = %q, want %q", tt.ua, got, tt.want)
		}
	}
}

func TestOnMessage_MissingLocaleDoesNotWriteLang(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	// A p2p message with no LarkLocale in its user_agent must not persist a lang.
	if _, err := b.onMessage(ctx, p2pMessage("ou_user", "")); err != nil {
		t.Fatalf("onMessage: %v", err)
	}
	if _, _, found, _ := b.io.GetUserLang(ctx, b.AppID(), "ou_user"); found {
		t.Error("onMessage persisted a language preference from a locale-less message")
	}
}

// --- operator authorization: never trust identifiers embedded in the value ---

// TestOnCardAction_IgnoresForgedIdentityInValue proves the operator is taken
// only from the trusted event sender, never from the (untrusted) callback value
// (requirements 17.2, 17.3). An attacker forges owner-looking identity fields in
// the value while targeting the victim's domain; the action is still attributed
// to the attacker (ou_attacker), so the ownership-scoped delete finds nothing
// and the victim's domain is untouched.
func TestOnCardAction_IgnoresForgedIdentityInValue(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	if _, err := b.io.Bind(ctx, b.AppID(), "ou_owner", "victim.com"); err != nil {
		t.Fatalf("seed owner bind: %v", err)
	}

	resp, oc, err := b.onCardAction(ctx, cardAction("ou_attacker", map[string]interface{}{
		"action":   actionDismissYes,
		"domain":   "victim.com",
		"open_id":  "ou_owner", // forged; must be ignored
		"operator": "ou_owner", // forged; must be ignored
		"user_id":  "ou_owner", // forged; must be ignored
		"app_id":   testAppBID, // forged App_ID; ownership comes from the connection
	}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("forged-identity dismiss_yes: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("toast_domain_not_yours", "en") {
		t.Fatalf("forged-identity toast = %v, want 'not yours'", resp)
	}
	if domains, _ := b.io.GetUserDomains(ctx, b.AppID(), "ou_owner"); len(domains) != 1 || domains[0] != "victim.com" {
		t.Errorf("victim domain affected by forged identity: %v", domains)
	}
}

// TestOnCardAction_UnblockIsOperatorScoped is the cross-user negative for the
// unblock path (requirements 17.3, 17.6): user A's unblock of a target is scoped
// to A's own block list, so it can never remove user B's block of the same
// target. The unblock is idempotent from A's view (a success toast), but B's
// entry remains intact.
func TestOnCardAction_UnblockIsOperatorScoped(t *testing.T) {
	b, _ := newCommandBot(t)
	ctx := context.Background()
	if _, err := b.io.BlockSender(ctx, b.AppID(), "ou_b", "spam@evil.com"); err != nil {
		t.Fatalf("seed block for ou_b: %v", err)
	}

	resp, oc, err := b.onCardAction(ctx, cardAction("ou_a",
		map[string]interface{}{"action": actionUnblockSender, "target": "spam@evil.com"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("cross-user unblock: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("unblock must return a toast, got %v", resp)
	}
	// Requirement 17.3: ou_b's block must be untouched by ou_a's unblock.
	if list, _ := b.io.GetBlockedSenders(ctx, b.AppID(), "ou_b"); len(list) != 1 || list[0] != "spam@evil.com" {
		t.Errorf("ou_b's block was affected by another user's unblock: %v", list)
	}
	// ou_a never had a block; its list stays empty.
	if list, _ := b.io.GetBlockedSenders(ctx, b.AppID(), "ou_a"); len(list) != 0 {
		t.Errorf("ou_a block list = %v, want empty", list)
	}
}

// TestOnCardAction_UnblockIsAppScoped is the App-dimension counterpart of the
// operator scoping above (requirements 12.6, 12.8): the SAME open_id unblocking
// through app-a cannot remove its own block held under app-b, and app-a's card
// reports no information about the other App's entry.
func TestOnCardAction_UnblockIsAppScoped(t *testing.T) {
	a, bb, _, _ := newCommandBotPair(t)
	ctx := context.Background()
	const user = "ou_shared"

	if _, err := bb.io.BlockSender(ctx, bb.AppID(), user, "spam@evil.com"); err != nil {
		t.Fatalf("seed app-b block: %v", err)
	}

	resp, oc, err := a.onCardAction(ctx, cardAction(user,
		map[string]interface{}{"action": actionUnblockSender, "target": "spam@evil.com"}))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("cross-app unblock: outcome=%v err=%v", oc, err)
	}
	if resp == nil || resp.Toast == nil {
		t.Fatalf("unblock must return a toast, got %v", resp)
	}
	for _, leak := range []string{bb.AppID(), bb.app.Name} {
		if strings.Contains(resp.Toast.Content, leak) {
			t.Errorf("unblock toast leaks %q: %q", leak, resp.Toast.Content)
		}
	}
	if list, _ := bb.io.GetBlockedSenders(ctx, bb.AppID(), user); len(list) != 1 || list[0] != "spam@evil.com" {
		t.Errorf("app-b block list after app-a's unblock = %v, want [spam@evil.com] (req 12.8)", list)
	}
	if list, _ := a.io.GetBlockedSenders(ctx, a.AppID(), user); len(list) != 0 {
		t.Errorf("app-a block list = %v, want empty", list)
	}
}

// --- menu event_key routing completeness (requirement 7.1) -----------------

// TestOnBotMenu_AllKnownKeysRoute confirms every one of the five documented
// menu keys (quick start / my domains / block management / help / language)
// routes to a handler that produces a response (requirement 7.1). The
// per-action side effects are covered by the focused tests above; this locks
// that no mandated menu entry is left unrouted.
func TestOnBotMenu_AllKnownKeysRoute(t *testing.T) {
	keys := []string{menuKeyQuickStart, menuKeyMyDomains, menuKeyBlockMgmt, menuKeyHelp, menuKeyLang}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			b, rec := newCommandBot(t)
			oc, err := b.onBotMenu(context.Background(), botMenu("ou_user", key))
			if oc != dedup.Committed || err != nil {
				t.Fatalf("menu %q: outcome=%v err=%v", key, oc, err)
			}
			if rec.count() == 0 {
				t.Fatalf("menu %q produced no response", key)
			}
		})
	}
}

// --- p2p filtering: non-p2p chat types are ignored (requirement 18.1) ------

// TestOnMessage_NonP2PChatTypesIgnored complements the group-chat case: any
// non-p2p chat_type (topic group, or an absent chat_type) is ignored — no reply
// is sent and no command side effect occurs — so management commands are only
// ever processed in a single chat (requirement 18.1).
func TestOnMessage_NonP2PChatTypesIgnored(t *testing.T) {
	for _, chatType := range []string{"topic_group", ""} {
		t.Run("chat_type="+chatType, func(t *testing.T) {
			b, rec := newCommandBot(t)
			ctx := context.Background()
			oc, err := b.onMessage(ctx, messageWithUA("ou_user", "/bind example.com", chatType, ""))
			if oc != dedup.Committed || err != nil {
				t.Fatalf("chat_type %q: outcome=%v err=%v", chatType, oc, err)
			}
			if rec.count() != 0 {
				t.Errorf("chat_type %q produced %d sends, want 0 (req 18.1)", chatType, rec.count())
			}
			if domains, _ := b.io.GetUserDomains(ctx, b.AppID(), "ou_user"); len(domains) != 0 {
				t.Errorf("chat_type %q bound a domain, want none", chatType)
			}
		})
	}
}
