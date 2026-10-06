package lark

import (
	"context"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
)

// ---------------------------------------------------------------------------
// Property 2: Preservation — the menu dispatch table (multi-app-support-remediation)
// ---------------------------------------------------------------------------
//
// This file is the PRESERVATION baseline of the bot-menu entry point. Task 7.1 of
// the remediation plan wires the administrator broadcast key into onBotMenu by
// inserting an isBroadcastMenuKey consultation BEFORE menuAction and by hoisting
// the detectLang call above the dispatch. Requirements 3.9 / 3.10 forbid that
// rewiring from disturbing anything else the dispatcher does, so the values below
// were OBSERVED on the unfixed workspace (Baseline b2051aab, `go test -run
// TestPres ./internal/lark`) and are written down as assertions rather than
// derived from what the code "should" do.
//
// Every identifier added here is prefixed `pres` so the file can sit beside the
// existing lark fixtures without colliding with them.
//
// Requirements: 3.9, 3.10, 3.11

// presLang is the language every assertion below resolves to: the command
// fixture's default_lang is "en" and a menu event carries no locale, so
// detectLang falls back to it for every tap (requirement 9.3).
const presLang = "en"

// presMenuUser is the tapping operator. It is not an administrator of either
// fixture App, which is what makes the five navigation keys the only thing under
// observation here.
const presMenuUser = "ou_pres_user"

// presNavCase is one row of the observed navigation dispatch table.
//
// receiptKind / titleKey pin WHERE the tap lands: a card receipt identifies its
// handler by the i18n key of its header title, and quick start is the one
// navigation key whose handler answers with a text receipt instead. wantDomains
// pins the only navigation key that writes user data.
type presNavCase struct {
	name        string
	key         string
	wantAction  string
	receiptKind string // "interactive" (a card) or "text"
	titleKey    string // i18n key of the card header title; empty for text receipts
	wantDomains int    // domains bound to presMenuUser afterwards
}

// presNavCases is the observed table. The five rows are requirement 7.1's
// mandated navigation entries; the broadcast key is deliberately absent because
// it is the SUBJECT of the fix (task 7.1), not part of the baseline being
// preserved.
var presNavCases = []presNavCase{
	// Quick start is the one navigation entry that mutates: it allocates a
	// default domain and answers with the toast_bound_default text.
	{
		name:        "quick_start",
		key:         menuKeyQuickStart,
		wantAction:  actionQuickStart,
		receiptKind: "text",
		wantDomains: 1,
	},
	{
		name:        "my_domains",
		key:         menuKeyMyDomains,
		wantAction:  actionMyDomains,
		receiptKind: "interactive",
		titleKey:    "menu_my_domains",
	},
	{
		name:        "block_mgmt",
		key:         menuKeyBlockMgmt,
		wantAction:  actionBlockMgmt,
		receiptKind: "interactive",
		titleKey:    "menu_block_mgmt",
	},
	{
		name:        "help",
		key:         menuKeyHelp,
		wantAction:  actionHelp,
		receiptKind: "interactive",
		titleKey:    "menu_help",
	},
	{
		name:        "lang",
		key:         menuKeyLang,
		wantAction:  actionLang,
		receiptKind: "interactive",
		titleKey:    "menu_lang",
	},
}

// TestPresMenuNavigationDispatchIsUnchanged is the table-driven preservation pin
// of requirement 3.9: for each of the five navigation keys it records, on the
// UNFIXED code, (a) the action menuAction resolves the key to, (b) the dedup
// outcome and error onBotMenu returns, (c) the receipt — how many messages, of
// which msg_type, carrying which handler's title — and (d) the data written.
//
// It also pins two facts the broadcast wiring must not disturb: a navigation tap
// stages NO pending broadcast (the broadcast key is the only key that may reach
// pendingBc), and it stores NO language preference, because a menu event carries
// no locale (requirement 9.3).
func TestPresMenuNavigationDispatchIsUnchanged(t *testing.T) {
	for _, c := range presNavCases {
		t.Run(c.name, func(t *testing.T) {
			b, rec := newCommandBot(t)
			ctx := context.Background()

			action, ok := menuAction(c.key)
			if action != c.wantAction || !ok {
				t.Fatalf("menuAction(%q) = (%q,%v), want (%q,true)", c.key, action, ok, c.wantAction)
			}

			oc, err := b.onBotMenu(ctx, botMenu(presMenuUser, c.key))
			if oc != dedup.Committed || err != nil {
				t.Fatalf("onBotMenu(%q) = (%v,%v), want (dedup.Committed,nil)", c.key, oc, err)
			}

			// Exactly one receipt: a navigation tap answers once, never twice
			// and never silently.
			if got := rec.count(); got != 1 {
				t.Fatalf("onBotMenu(%q) sent %d message(s), want exactly 1", c.key, got)
			}
			last := rec.last(t)
			if last.MsgType != c.receiptKind {
				t.Errorf("onBotMenu(%q) receipt msg_type = %q, want %q", c.key, last.MsgType, c.receiptKind)
			}
			if last.ReceiveID != presMenuUser {
				t.Errorf("onBotMenu(%q) receipt receive_id = %q, want the tapping operator %q",
					c.key, last.ReceiveID, presMenuUser)
			}

			domains, derr := b.io.GetUserDomains(ctx, b.AppID(), presMenuUser)
			if derr != nil {
				t.Fatalf("GetUserDomains: %v", derr)
			}
			if len(domains) != c.wantDomains {
				t.Fatalf("onBotMenu(%q) left %d bound domain(s) %v, want %d",
					c.key, len(domains), domains, c.wantDomains)
			}

			switch c.receiptKind {
			case "interactive":
				// The header title is the handler's fingerprint: a key routed
				// to the wrong card would still send "an interactive message".
				if got, want := cardHeaderTitle(t, last.Content), i18n.T(c.titleKey, presLang); got != want {
					t.Errorf("onBotMenu(%q) card title = %q, want i18n %q = %q",
						c.key, got, c.titleKey, want)
				}
			case "text":
				// quick start: the receipt is the bound domain's confirmation,
				// rendered from the very domain that was allocated.
				want := i18n.Tf("toast_bound_default", presLang, domains[0], domains[0])
				if got := textOf(t, last); got != want {
					t.Errorf("onBotMenu(%q) text receipt = %q, want %q", c.key, got, want)
				}
				// The allocation parent is this App's default_mail_domain, never
				// its mail_domain (requirements 1.6, 6.7).
				if !strings.HasSuffix(domains[0], "."+b.app.DefaultMailDomain) {
					t.Errorf("onBotMenu(%q) allocated %q, want a subdomain of %q",
						c.key, domains[0], b.app.DefaultMailDomain)
				}
			}

			// A navigation key never reaches the broadcast staging store.
			if n := pendingCount(b); n != 0 {
				t.Errorf("onBotMenu(%q) staged %d pending broadcast(s), want 0", c.key, n)
			}
			// A menu event carries no locale, so no preference is written
			// (requirement 9.3): "not found" is the observed state.
			if lang, source, found, lerr := b.io.GetUserLang(ctx, b.AppID(), presMenuUser); lerr != nil ||
				found || lang != "" || source != "" {
				t.Errorf("onBotMenu(%q) stored a language preference (lang=%q source=%q found=%v err=%v),"+
					" want none: a menu event carries no locale", c.key, lang, source, found, lerr)
			}
		})
	}
}

// presIgnoredKeys are the event_key values onBotMenu must keep ignoring. They are
// the empty key, an unknown key, and the two near-misses that prove the match is
// exact rather than trimmed or case-folded (requirements 17.1, 17.5).
//
// The broadcast key `send_all` is NOT in this list: it is currently ignored too,
// but that is the defect task 7.1 fixes, so preserving it would contradict the
// fix.
var presIgnoredKeys = []string{"", "not_a_real_key", "Quick_Start", "quick_start "}

// TestPresMenuUnknownEventKeyStaysASafeNoOp is the preservation pin of
// requirement 3.10: an empty or unknown event_key returns dedup.Committed with a
// nil error and produces NO receipt and NO data write.
//
// "No data write" is asserted across the three stores a menu tap could otherwise
// touch — bound domains, the language preference, and the pending-broadcast
// staging store — because the broadcast wiring of task 7.1 adds a branch in front
// of this one, and a key that falls into the wrong branch would show up here.
func TestPresMenuUnknownEventKeyStaysASafeNoOp(t *testing.T) {
	for _, key := range presIgnoredKeys {
		name := key
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			b, rec := newCommandBot(t)
			ctx := context.Background()

			if action, ok := menuAction(key); action != "" || ok {
				t.Fatalf("menuAction(%q) = (%q,%v), want (\"\",false)", key, action, ok)
			}

			oc, err := b.onBotMenu(ctx, botMenu(presMenuUser, key))
			if oc != dedup.Committed || err != nil {
				t.Fatalf("onBotMenu(%q) = (%v,%v), want (dedup.Committed,nil)", key, oc, err)
			}
			if got := rec.count(); got != 0 {
				t.Errorf("onBotMenu(%q) sent %d message(s), want 0 (safe ignore, requirement 17.1)",
					key, got)
			}
			if domains, derr := b.io.GetUserDomains(ctx, b.AppID(), presMenuUser); derr != nil ||
				len(domains) != 0 {
				t.Errorf("onBotMenu(%q) bound %v (err=%v), want no domain", key, domains, derr)
			}
			if lang, source, found, lerr := b.io.GetUserLang(ctx, b.AppID(), presMenuUser); lerr != nil ||
				found || lang != "" || source != "" {
				t.Errorf("onBotMenu(%q) stored a language preference (lang=%q source=%q found=%v err=%v),"+
					" want none", key, lang, source, found, lerr)
			}
			if n := pendingCount(b); n != 0 {
				t.Errorf("onBotMenu(%q) staged %d pending broadcast(s), want 0", key, n)
			}
		})
	}
}
