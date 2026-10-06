package lark

import (
	"context"
	"errors"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Bot custom menu (application.bot.menu_v6) event_key -> action mapping
// (requirement 7.1 / 17.1)
// ---------------------------------------------------------------------------
//
// The bot custom menu is configured in the Lark / Feishu developer console; each
// menu entry carries a developer-chosen event_key that arrives on the
// application.bot.menu_v6 event. This file owns the single, static mapping from
// those event_key strings to the same action vocabulary the cards use
// (cards.go), so a menu tap and the equivalent card button route through one
// handler: task 14.5's onBotMenu translates the event_key to an action via
// menuAction and then reuses the card action handling.
//
// The five menu entries mandated by requirement 7.1 are quick start, my domains,
// block management, help, and language. The event_key values below are the
// canonical keys the README documents (requirement 7.1: "文档给出 event_key 清单")
// and that operators must enter when configuring the menu; they are kept equal
// to the corresponding action string values so the console configuration, this
// mapping, and the card actions all read the same.
//
// event_key is UNTRUSTED input (requirement 17.1): menuAction therefore reports
// ok=false for an empty or unrecognized key instead of guessing, so the
// dispatcher (task 14.5) can safely ignore it with a harmless response rather
// than panicking or mutating state (requirement 17.5).
//
// event_key is ALSO never an attribution source (requirements 10.1, 12.7): it
// selects WHICH operation runs and nothing else. The App an operation belongs to
// is always b.app.ID — the App that owns the connection that delivered the menu
// event — and the user is always the tapping operator's open_id resolved from the
// event by dispatch.go. No mapping in this file returns, or can be made to
// return, an App_ID or an open_id, so a console-configured (or forged) event_key
// cannot move an operation to another App or another user.
const (
	menuKeyQuickStart = "quick_start"
	menuKeyMyDomains  = "my_domains"
	menuKeyBlockMgmt  = "block_mgmt"
	menuKeyHelp       = "help"
	menuKeyLang       = "lang"

	// menuKeySendAll is the OPTIONAL administrator broadcast menu entry. It is
	// deliberately NOT part of menuAction's mapping: menuAction's five entries are
	// requirement 7.1's mandated navigation entries, each of which resolves to a
	// card action any user may reach, whereas this key resolves to an admin-only,
	// state-CREATING operation that must run the broadcast judgement order first
	// (requirements 10.6, 10.17). Keeping it out of the navigation vocabulary is
	// what makes "a menu tap == the equivalent card button" stay true for the five
	// navigation entries while the broadcast entry goes through menuSendAll.
	menuKeySendAll = "send_all"
)

// menuAction maps a bot-menu event_key to the card action it triggers, and
// reports whether the key is recognized. It is a pure lookup with no side
// effects. An empty or unknown event_key yields ("", false) so the caller can
// safely ignore untrusted / unexpected keys (requirements 17.1, 17.5).
//
// The returned action is one of the menu-entry actions defined in cards.go
// (actionQuickStart / actionMyDomains / actionBlockMgmt / actionHelp /
// actionLang), letting task 14.5 dispatch a menu tap through the very same
// action handling as the equivalent card button.
func menuAction(eventKey string) (action string, ok bool) {
	switch eventKey {
	case menuKeyQuickStart:
		return actionQuickStart, true
	case menuKeyMyDomains:
		return actionMyDomains, true
	case menuKeyBlockMgmt:
		return actionBlockMgmt, true
	case menuKeyHelp:
		return actionHelp, true
	case menuKeyLang:
		return actionLang, true
	default:
		return "", false
	}
}

// ---------------------------------------------------------------------------
// Administrator broadcast menu entry (requirements 10.1, 10.6, 10.17, 12.7)
// ---------------------------------------------------------------------------

// isBroadcastMenuKey reports whether a bot-menu event_key is the administrator
// broadcast entry. It is a pure lookup, kept separate from menuAction because the
// broadcast entry is not a navigation action: it must be routed to menuSendAll,
// which runs the broadcast judgement order, instead of being translated into a
// card action every user may trigger.
//
// The dispatcher (onBotMenu) consults this BEFORE menuAction and routes a match
// to menuSendAll; menuAction reports this key as unknown, so the broadcast key
// can never be mistaken for a navigation entry (requirements 17.1, 17.5).
func isBroadcastMenuKey(eventKey string) bool {
	return eventKey == menuKeySendAll
}

// menuSendAll is the bot-menu administrator broadcast entry for THIS App
// (requirements 10.1, 10.6, 10.7, 10.11, 10.17, 12.7, 13.1, 13.5). It is the
// third of the three broadcast-initiating entry points and walks cmdSendAll's
// five steps in the SAME fixed order, through the SAME shared helpers, so the
// order cannot drift per entry (requirement 10.17):
//
//	① admin configured?       requireBroadcastAdmin -> broadcast_no_admin        (10.6, 10.17)
//	② operator IS that admin? requireBroadcastAdmin -> broadcast_forbidden       (10.2)
//	③ Sender registered?      broadcastSenderReady  -> broadcast_app_unavailable (10.11)
//	④ staging                 pendingBc.put         -> broadcast_too_many_pending (10.7)
//	⑤ start                   NOT here — the confirm card's cardBroadcastConfirm
//
// The only per-entry difference is the event_type reported with a refusal:
// evTypeBotMenu, so a menu refusal is distinguishable in the logs from the
// command (evTypeMessage) and card (evTypeCardAction) refusals (requirement
// 14.5). Because ① runs before ②, a menu tap on an App with an empty
// admin_open_id yields "该应用未配置管理员" rather than the permission-denied text
// (requirement 10.17) — the same answer the other two entries give.
//
// Attribution: the App is ALWAYS b.app.ID, taken from the connection that
// delivered the menu event, and the operator is the trusted tapping open_id
// resolved by the dispatcher. Neither is ever read from event_key, which is why
// this function takes no appID parameter — an entry point that cannot be told an
// App_ID cannot be tricked into using another App's (requirements 10.1, 12.7).
// lang likewise arrives already resolved for the User_Key (b.app.ID, operator)
// (requirement 9.2); a menu event carries no locale, so it is this App's
// default_lang unless that user has a stored preference.
//
// rawMessage is the broadcast text. A bot-menu event itself carries no text, so
// the plain menu tap passes "" and gets the usage hint that points at
// "/send_all <message>" (requirement 8.3) — ① and ② have already run at that
// point, so the refusals above are reachable from a bare tap, which is exactly
// what requirements 10.6 / 10.17 demand of the menu entry. A message-carrying
// menu flow reaches ④ and stages the pending entry under (App_ID, request_id)
// exactly like the command does; nothing is sent until the administrator taps
// Confirm on the returned card (requirement 13.1).
func (b *Bot) menuSendAll(ctx context.Context, operator, lang, rawMessage string) (dedup.Outcome, error) {
	appID := b.app.ID // the receiving connection's App — never the event_key (10.1, 12.7)

	// ① + ② in that fixed order, logged as a bot-menu refusal (10.17, 14.5).
	if reason, ok := b.requireBroadcastAdmin(operator, lang, evTypeBotMenu); !ok {
		return b.reply(ctx, operator, reason)
	}
	msg := strings.TrimSpace(rawMessage)
	if msg == "" {
		// A bare menu tap: the gate above already ran, so nothing is staged and no
		// job exists — only the hint on how to supply the message.
		return b.reply(ctx, operator, i18n.T("usage_send_all", lang))
	}
	// Cap at the preview length so the confirmation card shows the full message
	// (what the admin confirms is exactly what will be sent) — requirement 13.5.
	if utf8.RuneCountInString(msg) > maxPreviewRunes {
		return b.reply(ctx, operator, i18n.T("broadcast_too_long", lang))
	}
	// ③ requirement 10.11: an App with no usable Sender must not even reach the
	// staging store, so a refusal here leaves store and database untouched.
	if !b.broadcastSenderReady() {
		return b.reply(ctx, operator, i18n.T("broadcast_app_unavailable", lang))
	}

	requestID, err := newRequestID()
	if err != nil {
		// Fail closed: without an unguessable id, create NO pending entry and NO
		// confirmation card; a retryable backend error lets the platform redeliver.
		return b.backendError(operator, err)
	}
	// ④ staging, keyed by (App_ID, request_id): the same request_id under another
	// App_ID is a different entry and can never overwrite this one (10.7).
	if err := b.pendingBc.put(appID, requestID, msg); err != nil {
		if errors.Is(err, ErrTooManyPending) {
			// The App is at its valid-entry ceiling even after the purge: reject this
			// request and leave every existing valid entry intact (10.7).
			return b.reply(ctx, operator, i18n.T("broadcast_too_many_pending", lang))
		}
		return b.backendError(operator, err)
	}

	card, err := buildBroadcastConfirmCard(requestID, msg, lang)
	if err != nil {
		b.pendingBc.consume(appID, requestID) // roll back the freshly-put (open) entry
		return b.backendError(operator, err)
	}
	// A menu tap has no original card to update, so the confirmation is SENT as a
	// new card (requirement 7.5's send path).
	outcome, serr := b.replyCard(ctx, operator, card)
	if outcome != dedup.Committed {
		// The confirmation could not be delivered; drop the pending entry so a retry
		// starts a clean confirmation under a fresh request_id.
		b.pendingBc.consume(appID, requestID)
	}
	return outcome, serr
}
