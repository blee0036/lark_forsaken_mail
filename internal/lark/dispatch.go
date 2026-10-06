package lark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	appio "lark-forsaken-mail/internal/io"
)

// ---------------------------------------------------------------------------
// Event routing (task 14.5) — the concrete handlers wired by bot.go's
// buildDispatcher and run INSIDE the dedup guard.
// ---------------------------------------------------------------------------
//
// Layering contract (requirements 2.9, 16.6): these handlers do NOT touch the
// event lifecycle (evLC) or the dedup cache. The single lifecycle owner is the
// outermost wrapEvent/wrapCardEvent (bot.go); the dedup Begin/Commit/Abort is the
// guard (bot.go). A handler's only job is to (a) apply the security invariants
// — p2p-only gating (18.1), trusted-operator authorization (17.2/17.3), safe
// handling of untrusted values / unknown actions (17.5) — and (b) return the
// dedup.Outcome the guard uses to Commit or Abort:
//
//   - a definite conclusion (success OR a deterministic rejection that must not
//     be retried) => dedup.Committed;
//   - a retryable backend/send failure => dedup.Aborted (+ the raw error, for
//     logging only), so the platform re-delivers and the idempotent action runs
//     again. A card handler additionally returns a nil *CardActionTriggerResponse
//     on the retryable path so no stale card/toast is cached.
//
// UI strategy (requirement 7.5 — "就地更新原卡片或 toast，不刷屏"): the two input
// paths differ by whether an ORIGINAL card exists to update:
//   - onCardAction NAVIGATION (a tap on an existing card): the callback response
//     carries the target card (CardActionTriggerResponse.Card, type "raw"), so
//     the platform REPLACES the tapped card in place — no new message, no chat
//     spam. See updateCard / cardUpdateResponse.
//   - onCardAction MUTATIONS (bind / unbind / block / set-lang / broadcast): a
//     small Toast in the callback response, no new card.
//   - onBotMenu taps and text commands have NO original card to update, so they
//     legitimately SEND a new card via the HTTP Sender (replyCard).

// chatTypeP2P is the single-chat value of message.chat_type; only p2p messages
// are processed (requirement 18.1). "group"/"topic_group" are ignored.
const chatTypeP2P = "p2p"

// msgTypeText is the message_type this bot understands as a text command / free
// text. Any other type (image, post, file, ...) is treated as empty input, which
// falls into the welcome flow.
const msgTypeText = "text"

// larkLocaleMarker is the token that precedes the client locale inside a message
// event's user_agent (e.g. "... Lark/6.7.5 LarkLocale/en_US ttnet ..."). It is
// the only trusted locale signal a message event carries (requirement 9.3); menu
// and card-callback events carry no locale, so they always fall back to
// default_lang without a DB write.
const larkLocaleMarker = "LarkLocale/"

// onMessage routes an inbound message event (requirements 8.6, 18.1, 17.2, 7.2).
//
// Order matters: the p2p gate runs first (group chats are ignored harmlessly),
// then the trusted operator (the event sender's open_id — never a payload value)
// is resolved, then the display language, then routing. A legal command as the
// first message executes immediately via runCommand (requirement 8.6); only
// start / empty / unrecognized input enters the welcome flow (welcome card for
// start/empty, the unknown-command hint card for unrecognized text —
// requirement 8.4).
func (b *Bot) onMessage(ctx context.Context, ev *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
	// Requirement 18.1: only single (p2p) chats carry management interactions;
	// group / topic-group messages are ignored (a committed no-op so the platform
	// does not redeliver).
	if messageChatType(ev) != chatTypeP2P {
		return dedup.Committed, nil
	}
	operator := messageOperator(ev) // trusted sender open_id (requirement 17.2)
	if operator == "" {
		// No identifiable sender: nothing to act on or reply to.
		return dedup.Committed, nil
	}

	// The App_ID is this Bot's own b.app.ID — the connection that received the
	// event — never anything read from the payload (requirements 6.2, 12.7).
	lang := b.detectLang(ctx, b.app.ID, operator, localeFromUserAgent(messageUserAgent(ev)))
	cmd := parseCommand(messageText(ev))

	// Requirement 8.6: a recognized command as the first message executes and
	// replies immediately, never swallowed by the welcome flow.
	if isCommandWord(cmd.name) {
		return b.runCommand(ctx, operator, lang, cmd)
	}
	// start / empty -> welcome card (requirement 7.2); anything else non-empty is
	// an unrecognized message -> friendly hint + Help / Main Menu (requirement 8.4).
	if cmd.isEmpty() || cmd.name == cmdStart {
		return b.sendWelcome(ctx, operator, lang)
	}
	return b.replyUnknownCommand(ctx, operator, lang)
}

// onBotMenu routes a bot custom-menu tap by event_key (requirements 7.1, 17.1).
// The operator is the tapping user's open_id. The administrator broadcast key is
// routed to menuSendAll (requirements 10.6, 10.17); the five navigation keys are
// routed through menuAction; an empty or unrecognized event_key is ignored safely
// (requirements 17.1, 17.5) — untrusted input never routes to a guessed action.
// Menu events carry no locale, so detectLang falls back to default_lang without a
// DB write (requirement 9.3).
func (b *Bot) onBotMenu(ctx context.Context, ev *larkapplication.P2BotMenuV6) (dedup.Outcome, error) {
	operator := menuOperator(ev)
	if operator == "" {
		return dedup.Committed, nil
	}
	eventKey := menuEventKey(ev)
	// App_ID from this Bot's connection, never from the menu event_key
	// (requirements 6.2, 12.7). Resolved before the dispatch so both the
	// navigation and the broadcast branch share one resolution.
	lang := b.detectLang(ctx, b.app.ID, operator, "")
	// The broadcast entry is consulted FIRST: it is not a navigation action and
	// must run the broadcast judgement order instead of a card action
	// (requirements 10.6, 10.17). menuAction reports this key as unknown, which
	// is why an unrouted broadcast key used to be swallowed here.
	if isBroadcastMenuKey(eventKey) {
		// A menu tap carries no text, so the bare tap reaches the usage hint
		// after ① and ② have already run (requirement 8.3).
		return b.menuSendAll(ctx, operator, lang, "")
	}
	action, ok := menuAction(eventKey)
	if !ok {
		// Unknown / empty event_key: safe ignore (requirement 17.1 / 17.5).
		return dedup.Committed, nil
	}

	switch action {
	case actionQuickStart:
		text, oc, err := b.doQuickStart(ctx, operator, lang)
		if oc != dedup.Committed {
			return oc, err
		}
		return b.replyDone(ctx, operator, text)
	case actionMyDomains:
		return b.showMyDomains(ctx, operator, lang, 0)
	case actionBlockMgmt:
		return b.showBlockMenu(ctx, operator, lang)
	case actionHelp:
		return b.showHelp(ctx, operator, lang)
	case actionLang:
		return b.showLang(ctx, operator, lang)
	default:
		// menuAction only ever returns the five actions above; default is
		// defensive so an added menu key can never fall through unhandled.
		return dedup.Committed, nil
	}
}

// onCardAction routes a card button / form-submit callback (requirements 7.5,
// 7.9, 17.2, 17.3, 17.5, 13.2). The operator is taken from the event operator's
// open_id (never from the callback value — requirement 17.2). The structured
// value is decoded defensively: a missing/undecodable value or unknown action is
// ignored safely with a harmless toast and no state change (requirement 17.5).
// Ownership-scoped operations (dismiss_yes, unblock, dismiss) re-verify against
// the operator inside the io layer (requirement 17.3); the broadcast confirm
// re-checks admin_open_id (requirement 13.2).
//
// Two feedback modes (requirement 7.5, "就地更新原卡片或 toast，不刷屏"):
//   - NAVIGATION actions (main menu / back, my domains + pagination, add-domain
//     form, block menu + blocked lists, help + help detail, language, dismiss
//     confirm) return an in-place card update via updateCard — the tapped card
//     is REPLACED with the target card (no new message is sent).
//   - MUTATION actions (quick start, bind submit, dismiss yes, cancel, set lang,
//     block / unblock, broadcast confirm / cancel) return a Toast.
func (b *Bot) onCardAction(ctx context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	operator := cardOperator(ev) // trusted operator open_id (requirement 17.2)
	if operator == "" {
		// No identifiable operator and no one to toast: safe no-op.
		return nil, dedup.Committed, nil
	}
	// App_ID from this Bot's connection, never from the callback value /
	// form_value (requirements 6.2, 12.7). Card callbacks carry no locale, so
	// detectLang falls back to default_lang (requirement 9.3).
	lang := b.detectLang(ctx, b.app.ID, operator, "")

	v, ok := decodeCardValue(ev)
	if !ok || strings.TrimSpace(v.Action) == "" {
		// Missing / malformed value: safe ignore, no state change (requirement 17.5).
		return cardToast(toastError, i18n.T("toast_action_unavailable", lang)), dedup.Committed, nil
	}

	switch v.Action {
	// --- navigation: update the tapped card IN PLACE (return Card) ----------
	case actionMainMenu, actionBack:
		return updateCard(buildMainMenuCard(lang))
	case actionMyDomains:
		return updateCard(b.domainsCardJSON(ctx, operator, lang, 0))
	case actionDomainsPage:
		return updateCard(b.domainsCardJSON(ctx, operator, lang, v.Page))
	case actionAddDomain:
		return updateCard(buildBindFormCard(lang))
	case actionBlockMgmt:
		return updateCard(buildBlockMenuCard(lang))
	case actionBlockedDomains:
		return updateCard(b.blockListCardJSON(ctx, operator, lang, blockCatDomains, v.Page))
	case actionBlockedSenders:
		return updateCard(b.blockListCardJSON(ctx, operator, lang, blockCatSenders, v.Page))
	case actionBlockedReceivers:
		return updateCard(b.blockListCardJSON(ctx, operator, lang, blockCatReceivers, v.Page))
	case actionHelp:
		return updateCard(buildHelpCard(lang))
	case actionHelpDetail:
		if !isHelpCategory(v.Category) {
			// Unknown category from an untrusted value: safe ignore (req 17.5).
			return cardToast(toastError, i18n.T("toast_action_unavailable", lang)), dedup.Committed, nil
		}
		return updateCard(buildHelpDetailCard(v.Category, lang))
	case actionLang:
		return updateCard(buildLangCard(lang))
	case actionDismiss:
		domain := strings.TrimSpace(v.Domain)
		if domain == "" {
			return cardToast(toastError, i18n.T("toast_action_unavailable", lang)), dedup.Committed, nil
		}
		return updateCard(buildDismissConfirmCard(domain, lang))

	// --- confirmations / mutations: return a toast -------------------------
	case actionQuickStart:
		text, oc, err := b.doQuickStart(ctx, operator, lang)
		if oc != dedup.Committed {
			return nil, oc, err
		}
		return cardToast(toastSuccess, text), dedup.Committed, nil
	case actionBindSubmit:
		return b.cardBind(ctx, operator, lang, formValueString(ev, bindDomainField))
	case actionDismissYes:
		return b.cardDismissYes(ctx, operator, lang, v.Domain)
	case actionCancel:
		return b.cardCancel(ctx, operator, lang)
	case actionBroadcastCancel:
		return b.cardBroadcastCancel(ctx, operator, lang, v.RequestID)
	case actionSetLang:
		return b.cardSetLang(ctx, operator, lang, v.Lang)
	case actionBlockSender:
		return b.cardBlock(ctx, operator, lang, v.Target, b.io.BlockSender, "toast_email_invalid")
	case actionBlockDomain:
		return b.cardBlock(ctx, operator, lang, v.Target, b.io.BlockDomain, "toast_domain_invalid")
	case actionUnblockSender:
		return b.cardUnblock(ctx, operator, lang, v.Target, b.io.RemoveBlockSender, "toast_email_invalid")
	case actionUnblockDomain:
		return b.cardUnblock(ctx, operator, lang, v.Target, b.io.RemoveBlockDomain, "toast_domain_invalid")
	case actionUnblockReceiver:
		return b.cardUnblock(ctx, operator, lang, v.Target, b.io.RemoveBlockReceiver, "toast_email_invalid")
	case actionBroadcastConfirm:
		return b.cardBroadcastConfirm(ctx, operator, lang, v.RequestID)
	default:
		// Unknown action: safe ignore, no state change (requirement 17.5).
		return cardToast(toastError, i18n.T("toast_action_unavailable", lang)), dedup.Committed, nil
	}
}

// cardTypeRaw is the callback.Card.Type value that carries a RAW Card JSON
// payload (our schema-2.0 {"schema":"2.0",...} cards) in Card.Data, so the
// platform REPLACES the tapped card in place (requirement 7.5).
//
// It must be "raw", NOT "card_json": in a card.action.trigger callback response
// the SDK maps type "card_json" to the LEGACY v1 larkcard.MessageCard
// ({config,header,elements}) and type "template" to a TemplateCard, leaving
// "raw" as the only type whose data is an as-is Card JSON. Feeding a schema-2.0
// body under type "card_json" makes the client fail to render the update and
// surface the toast "出错了，请稍后重试 code: 200672"; "raw" renders it correctly.
// (Note: the cardkit OpenAPI's create-card endpoint uses "card_json" for a 2.0
// string, but that is a DIFFERENT API from this callback response.)
const cardTypeRaw = "raw"

// cardUpdateResponse builds an in-place card-update callback response from an
// already-serialized Card 2.0 JSON string. Populating Card (not Toast) makes the
// platform REPLACE the tapped card with cardJSON, so navigation never spams a new
// message (requirement 7.5). cardJSON is emitted verbatim as the data object via
// json.RawMessage (Card.Data is an interface{} the SDK marshals into the
// response body).
func cardUpdateResponse(cardJSON string) *callback.CardActionTriggerResponse {
	return &callback.CardActionTriggerResponse{
		Card: &callback.Card{
			Type: cardTypeRaw,
			Data: json.RawMessage(cardJSON),
		},
	}
}

// updateCard adapts a card builder's (cardJSON, error) result into the card
// callback's (*response, Outcome, error) shape for a NAVIGATION action, mirroring
// the (build -> respond) pattern the mutations use. A build/fetch failure is
// retryable (Aborted) and returns a nil card so nothing stale is cached; on
// success it returns the in-place update (Committed). No new message is sent —
// the returned Card is the entire feedback (requirement 7.5).
func updateCard(cardJSON string, err error) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	if err != nil {
		return nil, dedup.Aborted, fmt.Errorf("lark: build card update: %w", err)
	}
	return cardUpdateResponse(cardJSON), dedup.Committed, nil
}

// ---------------------------------------------------------------------------
// Send-path helpers + shared card-JSON builders
// ---------------------------------------------------------------------------
//
// These helpers SEND a new card via the Sender for the paths that have NO
// original card to update (onMessage welcome, onBotMenu taps, text commands).
// The *CardJSON builders are the single fetch+build shared between the SEND path
// and the in-place UPDATE path (onCardAction navigation), so both render an
// identical card (requirement 7.5).

// sendWelcome pushes the welcome card, choosing the new-user variant when the
// operator has no bound domains yet (requirement 7.2). A DB read failure is
// retryable.
func (b *Bot) sendWelcome(ctx context.Context, operator, lang string) (dedup.Outcome, error) {
	domains, err := b.io.GetUserDomains(ctx, b.app.ID, operator)
	if err != nil {
		return b.backendError(operator, err)
	}
	card, err := buildWelcomeCard(lang, len(domains) == 0)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// domainsCardJSON reads the operator's domains and builds the paginated domain-
// list card JSON at the (untrusted, clamped) page (requirements 7.4, 7.6, 18.4).
// It is the single build shared by the SEND path (showMyDomains / cmdList) and
// the in-place UPDATE path (onCardAction my_domains / domains_page). The error is
// returned raw so each caller maps it to its own outcome.
func (b *Bot) domainsCardJSON(ctx context.Context, operator, lang string, page int) (string, error) {
	domains, err := b.io.GetUserDomains(ctx, b.app.ID, operator)
	if err != nil {
		return "", err
	}
	return buildDomainListCard(domains, page, lang)
}

// showMyDomains SENDS the paginated domain list as a new card (the onBotMenu /
// text-command path). The card-callback path updates the tapped card in place
// instead (updateCard + domainsCardJSON).
func (b *Bot) showMyDomains(ctx context.Context, operator, lang string, page int) (dedup.Outcome, error) {
	card, err := b.domainsCardJSON(ctx, operator, lang, page)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// showBlockMenu pushes the block-management category menu (requirement 6.6).
func (b *Bot) showBlockMenu(ctx context.Context, operator, lang string) (dedup.Outcome, error) {
	card, err := buildBlockMenuCard(lang)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// blockListCardJSON reads the operator's blocked entries for a category and
// builds the paginated block-list card JSON (requirements 6.6, 7.6, 18.4). The
// category is derived from the (known) action, so it is always valid here. It is
// used by the in-place UPDATE path (onCardAction blocked_domains / _senders /
// _receivers); the block category MENU is a separate card (showBlockMenu).
func (b *Bot) blockListCardJSON(ctx context.Context, operator, lang, category string, page int) (string, error) {
	entries, err := b.blockedEntries(ctx, operator, category)
	if err != nil {
		return "", err
	}
	return buildBlockListCard(category, entries, page, lang)
}

// blockedEntries reads the operator's blocked entries for a category through the
// UI-facing (error-propagating) io readers. Every read is scoped to the User_Key
// (b.app.ID, operator), so one App's list can never be read under another App
// (requirements 12.6, 12.7).
func (b *Bot) blockedEntries(ctx context.Context, operator, category string) ([]string, error) {
	switch category {
	case blockCatDomains:
		return b.io.GetBlockedDomains(ctx, b.app.ID, operator)
	case blockCatSenders:
		return b.io.GetBlockedSenders(ctx, b.app.ID, operator)
	case blockCatReceivers:
		return b.io.GetBlockedReceivers(ctx, b.app.ID, operator)
	default:
		return nil, fmt.Errorf("lark: unknown block category %q", category)
	}
}

// showHelp pushes the categorized help menu (requirement 7.8).
func (b *Bot) showHelp(ctx context.Context, operator, lang string) (dedup.Outcome, error) {
	card, err := buildHelpCard(lang)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// showLang pushes the language-selection card (requirement 9.4).
func (b *Bot) showLang(ctx context.Context, operator, lang string) (dedup.Outcome, error) {
	card, err := buildLangCard(lang)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// ---------------------------------------------------------------------------
// Mutating card actions (return a Toast)
// ---------------------------------------------------------------------------

// doQuickStart runs the quick-start flow for the User_Key (b.app.ID, operator):
// it creates (or idempotently returns) that user's default routable domain —
// allocated under THIS App's own default_mail_domain, which io.BindDefault
// resolves from the App_ID we pass (requirement 6.7) — and yields the
// confirmation text (requirement 3.5).
//
// Every failure is Aborted with the raw cause wrapped, so no success receipt is
// ever shown (requirements 6.11, 6.14) and the platform re-delivers into the
// idempotent BindDefault. That covers the exhausted-candidate case
// (appio.ErrDefaultDomainUnavailable, requirement 6.12) and the two
// unreachable-by-construction cases — appio.ErrAppNotConfigured (we always pass
// the Bot's own configured App_ID) and appio.ErrDomainOwnershipMismatch — which
// stay named in the wrapped error for the log instead of being mistaken for a
// success.
//
// The confirmation uses toast_bound_default, NOT the toast_bound variant used by
// manual binds: a default domain lives under this App's default_mail_domain,
// whose DNS (including the wildcard MX pointing at the App's mail_domain) is the
// service operator's responsibility. Telling the user to add an MX record for a
// domain they do not control would be wrong, so the MX hint — and with it
// b.app.MailDomain — is deliberately absent here (requirement 3.7).
func (b *Bot) doQuickStart(ctx context.Context, operator, lang string) (string, dedup.Outcome, error) {
	domain, err := b.io.BindDefault(ctx, b.app.ID, operator)
	if err != nil {
		return "", dedup.Aborted, fmt.Errorf("lark: app %s quick start for %s: %w", b.app.ID, operator, err)
	}
	return i18n.Tf("toast_bound_default", lang, domain, domain), dedup.Committed, nil
}

// cardBind binds the domain typed into the bind form (requirements 3.1, 3.2,
// 3.3, 7.4). An empty / invalid domain is a deterministic rejection (toast, no
// write); a cross-user collision reports the domain is taken; any other DB error
// is retryable. The bind is keyed on the User_Key (b.app.ID, operator), and the
// collision case covers the same open_id under a different App_ID as well
// (requirement 6.5).
//
// The success toast shows THIS App's own b.app.MailDomain — not the Global_Config
// mirror, which is only the SMTP greeting host — purely as the MX-record target
// the user must point their own domain at (requirements 6.9, 7.1).
func (b *Bot) cardBind(ctx context.Context, operator, lang, rawDomain string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	if strings.TrimSpace(rawDomain) == "" {
		return cardToast(toastError, i18n.T("toast_domain_invalid", lang)), dedup.Committed, nil
	}
	domain, err := b.io.Bind(ctx, b.app.ID, operator, rawDomain)
	if err != nil {
		switch {
		case errors.Is(err, appio.ErrInvalidDomain):
			return cardToast(toastError, i18n.T("toast_domain_invalid", lang)), dedup.Committed, nil
		case errors.Is(err, db.ErrDomainBoundToOther):
			return cardToast(toastError, i18n.T("toast_domain_already_other", lang)), dedup.Committed, nil
		default:
			return nil, dedup.Aborted, fmt.Errorf("lark: app %s card bind for %s: %w", b.app.ID, operator, err)
		}
	}
	return cardToast(toastSuccess, i18n.Tf("toast_bound", lang, domain, b.app.MailDomain, domain)), dedup.Committed, nil
}

// cardDismissYes confirms an unbind. It re-verifies ownership before deleting by
// using the ownership-scoped io.RemoveDomain, whose delete is scoped to the full
// User_Key (b.app.ID, operator): removed == false means the domain is not bound
// to this operator IN THIS App — it may not exist, or belong to another App_ID,
// or to another open_id — so nothing is deleted and the operator is told "not
// yours" without disclosing the owner (requirements 7.1, 7.6, 17.3).
func (b *Bot) cardDismissYes(ctx context.Context, operator, lang, rawDomain string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	domain := strings.TrimSpace(rawDomain)
	if domain == "" {
		return cardToast(toastError, i18n.T("toast_action_unavailable", lang)), dedup.Committed, nil
	}
	removed, err := b.io.RemoveDomain(ctx, b.app.ID, operator, domain)
	if err != nil {
		if errors.Is(err, appio.ErrInvalidDomain) {
			return cardToast(toastError, i18n.T("toast_domain_invalid", lang)), dedup.Committed, nil
		}
		return nil, dedup.Aborted, fmt.Errorf("lark: app %s card dismiss for %s: %w", b.app.ID, operator, err)
	}
	if !removed {
		return cardToast(toastError, i18n.T("toast_domain_not_yours", lang)), dedup.Committed, nil
	}
	return cardToast(toastSuccess, i18n.T("toast_unbound", lang)), dedup.Committed, nil
}

// cardSetLang persists an explicit language choice as a MANUAL preference (which
// overrides an auto-detected value) and confirms in the newly chosen language
// (requirement 9.4). An unrecognized language code is rejected without writing.
// The write is keyed on the User_Key (b.app.ID, operator), so the same open_id's
// language under any other App_ID is untouched (requirement 12.7).
func (b *Bot) cardSetLang(ctx context.Context, operator, lang, rawLang string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	code, ok := normalizeLangArg(rawLang)
	if !ok {
		return cardToast(toastError, i18n.T("err_invalid_args", lang)), dedup.Committed, nil
	}
	if err := b.io.SetUserLang(ctx, b.app.ID, operator, code, db.LangSourceManual); err != nil {
		return nil, dedup.Aborted, fmt.Errorf("lark: app %s card set lang for %s: %w", b.app.ID, operator, err)
	}
	return cardToast(toastSuccess, i18n.T("lang_set", code)), dedup.Committed, nil
}

// cardCancel is the GENERIC cancel / dismiss acknowledgement (requirements 7.5,
// 17.4, 17.5). It deliberately performs NO state change: broadcast cancellation
// is an admin-only action handled separately (cardBroadcastCancel), so a generic
// cancel — even one whose untrusted value smuggles a request_id — can never evict
// an administrator's pending broadcast confirmation. It just returns the generic
// cancelled toast.
func (b *Bot) cardCancel(ctx context.Context, operator, lang string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	return cardToast(toastInfo, i18n.T("dismiss_cancelled", lang)), dedup.Committed, nil
}

// blockFunc / unblockFunc match the io block / remove-block method signatures so
// the three sender/domain/receiver variants share one card handler each. The
// App_ID sits right after ctx, exactly as in the io layer, so a handler cannot
// call one of these without supplying it (requirements 12.6, 12.7).
type blockFunc func(ctx context.Context, appID, larkID, rawTarget string) (string, error)
type unblockFunc func(ctx context.Context, appID, larkID, rawTarget string) (bool, error)

// cardBlock blocks a target (sender / domain) from a mail-card button
// (requirements 6.3, 6.5). An empty target is a safe no-op; an invalid format is
// a deterministic rejection; any other DB error is retryable.
func (b *Bot) cardBlock(ctx context.Context, operator, lang, rawTarget string, block blockFunc, invalidKey string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return cardToast(toastError, i18n.T("toast_action_unavailable", lang)), dedup.Committed, nil
	}
	normalized, err := block(ctx, b.app.ID, operator, target)
	if err != nil {
		if errors.Is(err, appio.ErrInvalidTarget) {
			return cardToast(toastError, i18n.T(invalidKey, lang)), dedup.Committed, nil
		}
		return nil, dedup.Aborted, fmt.Errorf("lark: app %s card block for %s: %w", b.app.ID, operator, err)
	}
	return cardToast(toastSuccess, i18n.Tf("toast_blocked", lang, normalized)), dedup.Committed, nil
}

// cardUnblock removes a block with an ownership-scoped delete (requirements 6.4,
// 17.3). The removal is idempotent from the user's view, so success is reported
// whether or not a row was present. An invalid format is a deterministic
// rejection; any other DB error is retryable.
func (b *Bot) cardUnblock(ctx context.Context, operator, lang, rawTarget string, unblock unblockFunc, invalidKey string) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return cardToast(toastError, i18n.T("toast_action_unavailable", lang)), dedup.Committed, nil
	}
	if _, err := unblock(ctx, b.app.ID, operator, target); err != nil {
		if errors.Is(err, appio.ErrInvalidTarget) {
			return cardToast(toastError, i18n.T(invalidKey, lang)), dedup.Committed, nil
		}
		return nil, dedup.Aborted, fmt.Errorf("lark: app %s card unblock for %s: %w", b.app.ID, operator, err)
	}
	return cardToast(toastSuccess, i18n.Tf("toast_unblocked", lang, target)), dedup.Committed, nil
}

// ---------------------------------------------------------------------------
// Language detection (requirement 9.2 / 9.3)
// ---------------------------------------------------------------------------

// detectLang resolves the display language for an interaction (requirements 9.2,
// 9.3):
//
//  1. a DB-stored preference (manual or auto) is authoritative;
//  2. otherwise, if the event supplied a trusted locale (only message events do,
//     via the client user_agent), infer the language, persist it as source=auto
//     (which never clobbers a manual choice), and use it;
//  3. otherwise fall back to default_lang WITHOUT writing the DB (menu / card
//     callbacks always land here — they carry no locale).
//
// A DB read error is treated as "no usable preference" and falls through to the
// locale / default path without surfacing an error (language selection must
// never fail an interaction).
//
// appID is the App_ID of the connection that received the event (the caller
// always passes b.app.ID), so both the read and the auto-persist are keyed on the
// User_Key (appID, operator): the same open_id under another App_ID resolves an
// independent language and is never written by this call (requirements 9.2,
// 12.7). The fallback default_lang stays a Global_Config value.
func (b *Bot) detectLang(ctx context.Context, appID, operator, rawLocale string) string {
	if operator != "" {
		if lang, _, found, err := b.io.GetUserLang(ctx, appID, operator); err == nil && found && lang != "" {
			return lang
		}
	}
	if code, ok := normalizeLocale(rawLocale); ok {
		if operator != "" {
			// Best-effort auto persist; a failure only means we skip caching the
			// inferred locale, never that we fail the interaction.
			if err := b.io.SetUserLang(ctx, appID, operator, code, db.LangSourceAuto); err != nil {
				b.logf("persist auto locale %q for %s failed: %v", code, operator, err)
			}
		}
		return code
	}
	return b.cfg.DefaultLang
}

// normalizeLocale maps a raw event locale (e.g. "en_US", "zh-Hans", "zh_CN") to a
// supported language code, reporting ok=false for an empty or unsupported locale
// so the caller falls back to default_lang without a DB write (requirement 9.3).
func normalizeLocale(raw string) (string, bool) {
	l := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case l == "":
		return "", false
	case l == config.LangZH || strings.HasPrefix(l, "zh-") || strings.HasPrefix(l, "zh_"):
		return config.LangZH, true
	case l == config.LangEN || strings.HasPrefix(l, "en-") || strings.HasPrefix(l, "en_"):
		return config.LangEN, true
	default:
		return "", false
	}
}

// localeFromUserAgent extracts the "LarkLocale/<locale>" token from a message
// event's user_agent, or "" when absent. This is the only trusted locale a
// message event carries; menu and card events have none.
func localeFromUserAgent(ua string) string {
	i := strings.Index(ua, larkLocaleMarker)
	if i < 0 {
		return ""
	}
	rest := ua[i+len(larkLocaleMarker):]
	for idx, r := range rest {
		if unicode.IsSpace(r) {
			return rest[:idx]
		}
	}
	return rest
}

// ---------------------------------------------------------------------------
// Toast helpers
// ---------------------------------------------------------------------------

// Toast type vocabulary understood by the platform for a card callback response.
const (
	toastInfo    = "info"
	toastSuccess = "success"
	toastError   = "error"
	toastWarning = "warning"
)

// cardToast builds a minimal card-callback response carrying only a toast, so a
// button/form action gives feedback without pushing a new message (requirement
// 7.5). content is already localized; an empty content yields a nil response
// (nothing to show).
func cardToast(kind, content string) *callback.CardActionTriggerResponse {
	if content == "" {
		return nil
	}
	return &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{Type: kind, Content: content},
	}
}

// isHelpCategory reports whether category is a known help category, so an
// untrusted help_detail value can be rejected safely (requirement 17.5).
func isHelpCategory(category string) bool {
	for _, hc := range helpCategories {
		if hc.id == category {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Untrusted event field extractors (all nil-safe; requirement 17.1 / 17.2)
// ---------------------------------------------------------------------------

// messageChatType returns the message event's chat_type ("" when absent).
func messageChatType(ev *larkim.P2MessageReceiveV1) string {
	if ev == nil || ev.Event == nil || ev.Event.Message == nil || ev.Event.Message.ChatType == nil {
		return ""
	}
	return *ev.Event.Message.ChatType
}

// messageOperator returns the trusted sender open_id of a message event ("" when
// absent). The sender is the authorization principal; payload user ids are never
// trusted (requirement 17.2).
func messageOperator(ev *larkim.P2MessageReceiveV1) string {
	if ev == nil || ev.Event == nil || ev.Event.Sender == nil ||
		ev.Event.Sender.SenderId == nil || ev.Event.Sender.SenderId.OpenId == nil {
		return ""
	}
	return *ev.Event.Sender.SenderId.OpenId
}

// messageText returns the plain text of a text message ("" for any other message
// type or malformed content). The content is JSON: {"text":"..."}.
func messageText(ev *larkim.P2MessageReceiveV1) string {
	if ev == nil || ev.Event == nil || ev.Event.Message == nil {
		return ""
	}
	m := ev.Event.Message
	if m.MessageType == nil || *m.MessageType != msgTypeText || m.Content == nil {
		return ""
	}
	var c struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(*m.Content), &c); err != nil {
		return ""
	}
	return c.Text
}

// messageUserAgent returns the message event's user_agent ("" when absent).
func messageUserAgent(ev *larkim.P2MessageReceiveV1) string {
	if ev == nil || ev.Event == nil || ev.Event.Message == nil || ev.Event.Message.UserAgent == nil {
		return ""
	}
	return *ev.Event.Message.UserAgent
}

// menuOperator returns the trusted operator open_id of a bot-menu event.
func menuOperator(ev *larkapplication.P2BotMenuV6) string {
	if ev == nil || ev.Event == nil || ev.Event.Operator == nil ||
		ev.Event.Operator.OperatorId == nil || ev.Event.Operator.OperatorId.OpenId == nil {
		return ""
	}
	return *ev.Event.Operator.OperatorId.OpenId
}

// menuEventKey returns the bot-menu event_key ("" when absent). It is untrusted
// input, validated by menuAction (requirement 17.1).
func menuEventKey(ev *larkapplication.P2BotMenuV6) string {
	if ev == nil || ev.Event == nil || ev.Event.EventKey == nil {
		return ""
	}
	return *ev.Event.EventKey
}

// cardOperator returns the trusted operator open_id of a card-action event ("")
// when absent. The value is a plain string in this SDK version.
func cardOperator(ev *callback.CardActionTriggerEvent) string {
	if ev == nil || ev.Event == nil || ev.Event.Operator == nil {
		return ""
	}
	return ev.Event.Operator.OpenID
}

// decodeCardValue decodes the structured callback value into cardValue. The SDK
// delivers it as a map[string]interface{}; round-tripping through JSON reuses the
// exact json tags cards.go marshals with, so keys and the int Page decode
// consistently. ok is false for a missing / undecodable value (requirement 17.5).
func decodeCardValue(ev *callback.CardActionTriggerEvent) (cardValue, bool) {
	if ev == nil || ev.Event == nil || ev.Event.Action == nil || len(ev.Event.Action.Value) == 0 {
		return cardValue{}, false
	}
	raw, err := json.Marshal(ev.Event.Action.Value)
	if err != nil {
		return cardValue{}, false
	}
	var v cardValue
	if err := json.Unmarshal(raw, &v); err != nil {
		return cardValue{}, false
	}
	return v, true
}

// formValueString reads a string field from the submit callback's form_value map
// ("" when absent or not a string). This is how the bind form's typed domain
// reaches the handler (requirement 7.4).
func formValueString(ev *callback.CardActionTriggerEvent, key string) string {
	if ev == nil || ev.Event == nil || ev.Event.Action == nil || ev.Event.Action.FormValue == nil {
		return ""
	}
	if val, ok := ev.Event.Action.FormValue[key]; ok {
		if s, ok := val.(string); ok {
			return s
		}
	}
	return ""
}
