package lark

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	appio "lark-forsaken-mail/internal/io"
)

// ---------------------------------------------------------------------------
// Text command compatibility layer (requirement 8)
// ---------------------------------------------------------------------------
//
// This file is the SECONDARY, private-chat-only input path. The primary
// interaction is menu-first (bot menu + Card 2.0 forms/buttons, requirement 7);
// text commands only mirror those actions for users who prefer typing.
//
// Design boundaries (kept deliberately narrow so the dispatch wiring in task
// 14.5 owns lifecycle/dedup/gating and this file owns pure command handling):
//
//   - parseCommand is a PURE function of the message text (no SDK types), so it
//     is trivially table-testable (requirement 8.1). Task 14.5 extracts the raw
//     text, the p2p chat_type gate (requirement 18.1), the trusted operator
//     open_id (the event sender — never a value from the payload, requirement
//     17.2), and the resolved language, then calls into this file.
//   - isCommandWord classifies a parsed name as a recognized *executable*
//     command (everything in requirement 8.2 EXCEPT start). Task 14.5 uses it to
//     honor requirement 8.6: a legal command as the first message executes
//     immediately, while start / empty / unrecognized fall into the welcome flow.
//   - runCommand routes an executable command through the io DOMAIN methods
//     (which perform normalization and ownership-scoped writes) and replies. It
//     never enters the event lifecycle or the dedup gate — that is the wrapper's
//     job (requirement 2.9) — it only returns the dedup.Outcome the guard needs.
//   - replyUnknownCommand renders the requirement 8.4 "friendly hint + help /
//     main-menu buttons" card, exposed for task 14.5's welcome flow.
//
// Outcome contract (requirement 16.5 / 16.9): a handler returns dedup.Committed
// once it reaches a definite conclusion AND delivers its reply; it returns
// dedup.Aborted (retryable) only for a retryable backend/send failure. A
// successful DOMAIN write commits even if the confirmation send then fails (the
// side effect already happened, so the idempotent command must not be re-run);
// a deterministic rejection or a reply-only command retries if its single reply
// send fails, so the message is eventually delivered.

// Command words, as they appear after stripping a leading '/' and lowercasing.
// These are exactly the commands documented in the i18n help text and README
// (requirement 8.2). cmdStart is intentionally NOT an executable command word:
// start is a welcome-flow trigger owned by task 14.5 (requirement 8.6).
const (
	cmdStart           = "start"
	cmdHelp            = "help"
	cmdList            = "list"
	cmdBind            = "bind"
	cmdDismiss         = "dismiss"
	cmdBlocks          = "blocks"
	cmdUnblockSender   = "unblock_sender"
	cmdUnblockDomain   = "unblock_domain"
	cmdUnblockReceiver = "unblock_receiver"
	cmdLang            = "lang"
	cmdSendAll         = "send_all"
)

// parsedCommand is the result of parsing a private-chat text message into a
// command name and its argument (requirement 8.1). name is lowercased with any
// leading '/' stripped and is "" for an empty/whitespace-only message; arg is
// the remainder after the command word with surrounding whitespace trimmed
// (internal whitespace, e.g. a multi-word /send_all message, is preserved).
type parsedCommand struct {
	name string
	arg  string
}

// isEmpty reports whether the message carried no command word (empty or
// whitespace only). An empty message is a welcome-flow trigger (requirement 8.6),
// handled by task 14.5.
func (c parsedCommand) isEmpty() bool { return c.name == "" }

// parseCommand parses a private-chat text message into a command name and its
// argument (requirement 8.1). It tolerates surrounding whitespace and a single
// leading '/', and is case-insensitive on the command word (the argument's case
// is preserved, since a /send_all message or a case-sensitive value must survive
// verbatim). It is a pure function with no side effects or SDK dependencies.
func parseCommand(text string) parsedCommand {
	s := strings.TrimSpace(text)
	if s == "" {
		return parsedCommand{}
	}
	// Tolerate a single leading command sigil.
	s = strings.TrimPrefix(s, "/")
	s = strings.TrimSpace(s)
	if s == "" {
		// The message was just "/" (or "/" plus whitespace): no command word.
		return parsedCommand{}
	}

	name, arg := s, ""
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		name = s[:i]
		arg = strings.TrimSpace(s[i:])
	}
	return parsedCommand{name: strings.ToLower(name), arg: arg}
}

// isCommandWord reports whether name is a recognized executable command
// (requirement 8.2, excluding start). Task 14.5 calls it to decide the
// first-message routing of requirement 8.6: true -> execute via runCommand;
// false (empty / start / unrecognized) -> welcome flow.
func isCommandWord(name string) bool {
	switch name {
	case cmdHelp, cmdList, cmdBind, cmdDismiss, cmdBlocks,
		cmdUnblockSender, cmdUnblockDomain, cmdUnblockReceiver, cmdLang, cmdSendAll:
		return true
	default:
		return false
	}
}

// runCommand executes a recognized text command and delivers its reply,
// returning the dedup.Outcome the guard uses to Commit or Abort (requirement
// 16.5). Its precondition is isCommandWord(cmd.name); the default branch is a
// defensive fallback that renders the unknown-command hint (task 14.5 routes
// non-command messages into the welcome flow before ever calling this).
//
// operator is the trusted event-sender open_id used for every ownership-scoped
// io operation and for the admin check (requirements 8.7, 17.2). lang is the
// already-resolved display language. Every io call below is keyed on the full
// User_Key (b.app.ID, operator): the App_ID is always this Bot's own connection
// and is NEVER parsed out of the command text (requirements 6.1, 6.2, 12.7).
//
// /send_all is the one administrator command; its gating lives in broadcast.go's
// cmdSendAll, which checks "this App has an admin configured" and then "you are
// that admin" via requireBroadcastAdmin BEFORE staging anything in pendingBc
// (requirements 10.6, 10.17), so a non-admin can never occupy a pending slot.
func (b *Bot) runCommand(ctx context.Context, operator, lang string, cmd parsedCommand) (dedup.Outcome, error) {
	switch cmd.name {
	case cmdHelp:
		return b.cmdHelp(ctx, operator, lang)
	case cmdList:
		return b.cmdList(ctx, operator, lang)
	case cmdBind:
		return b.cmdBind(ctx, operator, lang, cmd.arg)
	case cmdDismiss:
		return b.cmdDismiss(ctx, operator, lang, cmd.arg)
	case cmdBlocks:
		return b.cmdBlocks(ctx, operator, lang)
	case cmdUnblockSender:
		return b.unblock(ctx, operator, lang, cmd.arg, b.io.RemoveBlockSender, "usage_unblock_sender", "toast_email_invalid")
	case cmdUnblockDomain:
		return b.unblock(ctx, operator, lang, cmd.arg, b.io.RemoveBlockDomain, "usage_unblock_domain", "toast_domain_invalid")
	case cmdUnblockReceiver:
		return b.unblock(ctx, operator, lang, cmd.arg, b.io.RemoveBlockReceiver, "usage_unblock_receiver", "toast_email_invalid")
	case cmdLang:
		return b.cmdLang(ctx, operator, lang, cmd.arg)
	case cmdSendAll:
		return b.cmdSendAll(ctx, operator, lang, cmd.arg)
	default:
		return b.replyUnknownCommand(ctx, operator, lang)
	}
}

// --- individual command handlers ------------------------------------------

// cmdBind binds a domain (requirements 3.1, 3.2, 3.7, 8.3, 8.5). A missing
// argument shows the usage hint that guides toward the Add Domain form
// (requirement 8.3). An unnormalizable domain is a deterministic rejection with
// no write (requirement 8.5 / 3.2). A cross-user collision — including the same
// open_id under a DIFFERENT App_ID — reports the domain is already taken
// (requirement 6.5); any other error is a retryable backend failure.
//
// The bind is keyed on the User_Key (b.app.ID, operator): the App_ID is this
// Bot's own connection, never anything parsed out of the command text
// (requirements 6.1, 6.2). On success the normalized domain, the MX target, and
// an example address are echoed (requirement 3.7); the MX target is THIS App's
// own b.app.MailDomain (requirement 6.9), not the Global_Config mirror, which is
// only the SMTP greeting host.
func (b *Bot) cmdBind(ctx context.Context, operator, lang, arg string) (dedup.Outcome, error) {
	if strings.TrimSpace(arg) == "" {
		return b.reply(ctx, operator, i18n.T("usage_bind", lang))
	}
	domain, err := b.io.Bind(ctx, b.app.ID, operator, arg)
	if err != nil {
		switch {
		case errors.Is(err, appio.ErrInvalidDomain):
			return b.reply(ctx, operator, i18n.T("toast_domain_invalid", lang))
		case errors.Is(err, db.ErrDomainBoundToOther):
			return b.reply(ctx, operator, i18n.T("toast_domain_already_other", lang))
		default:
			return b.backendError(operator, err)
		}
	}
	return b.replyDone(ctx, operator, i18n.Tf("toast_bound", lang, domain, b.app.MailDomain, domain))
}

// cmdDismiss unbinds a domain with a delete scoped to the full User_Key
// (b.app.ID, operator) (requirements 3.4, 6.1, 8.3, 8.5, 17.3). A missing
// argument shows the usage hint; an unnormalizable domain is a deterministic
// rejection. removed == false means the domain was not bound to this operator IN
// THIS App — it may not exist, belong to another App_ID, or to another open_id —
// which is reported as "not yours" so a user can never infer or affect another
// user's (or another App's) binding (requirement 17.3).
func (b *Bot) cmdDismiss(ctx context.Context, operator, lang, arg string) (dedup.Outcome, error) {
	if strings.TrimSpace(arg) == "" {
		return b.reply(ctx, operator, i18n.T("usage_dismiss", lang))
	}
	removed, err := b.io.RemoveDomain(ctx, b.app.ID, operator, arg)
	if err != nil {
		if errors.Is(err, appio.ErrInvalidDomain) {
			return b.reply(ctx, operator, i18n.T("toast_domain_invalid", lang))
		}
		return b.backendError(operator, err)
	}
	if !removed {
		return b.reply(ctx, operator, i18n.T("toast_domain_not_yours", lang))
	}
	return b.replyDone(ctx, operator, i18n.T("toast_unbound", lang))
}

// cmdList shows the operator's domains as the paginated domain-list card
// (requirements 3.6, 6.10, 7.4). It builds through the shared domainsCardJSON
// helper — whose read is scoped to the User_Key (b.app.ID, operator), so a domain
// bound by the same open_id under another App_ID is never listed (requirement
// 6.10); a DB error is retryable — and renders the same card the My Domains menu
// uses, so the text command and the menu converge on one interactive result.
func (b *Bot) cmdList(ctx context.Context, operator, lang string) (dedup.Outcome, error) {
	card, err := b.domainsCardJSON(ctx, operator, lang, 0)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// cmdBlocks opens the block-management category menu card (requirements 6.6,
// 8.2). From there the user picks a category to see its paginated list with
// per-entry Unblock buttons, mirroring the bot menu's Block Management entry.
func (b *Bot) cmdBlocks(ctx context.Context, operator, lang string) (dedup.Outcome, error) {
	card, err := buildBlockMenuCard(lang)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// unblock is the shared handler for the three unblock commands (requirements
// 6.4, 8.3, 8.5, 12.6, 17.3). remove is the User_Key-scoped io remover for the
// category (an unblockFunc, so the App_ID sits right after ctx and cannot be
// omitted); usageKey / invalidKey select the category-appropriate usage hint and
// format-error text. A missing argument shows the usage hint (requirement 8.3);
// an unnormalizable target is a deterministic rejection with no write
// (requirement 8.5). The delete is scoped to (b.app.ID, operator), so one App's
// user can never unblock another App's entry (requirement 12.6) and the App_ID
// never comes from the command text (requirement 12.7). The removal is
// idempotent from the user's view, so a successful call reports "unblocked"
// whether or not a row was actually present.
func (b *Bot) unblock(
	ctx context.Context,
	operator, lang, arg string,
	remove unblockFunc,
	usageKey, invalidKey string,
) (dedup.Outcome, error) {
	target := strings.TrimSpace(arg)
	if target == "" {
		return b.reply(ctx, operator, i18n.T(usageKey, lang))
	}
	if _, err := remove(ctx, b.app.ID, operator, target); err != nil {
		if errors.Is(err, appio.ErrInvalidTarget) {
			return b.reply(ctx, operator, i18n.T(invalidKey, lang))
		}
		return b.backendError(operator, err)
	}
	return b.replyDone(ctx, operator, i18n.Tf("toast_unblocked", lang, target))
}

// cmdLang switches the display language (requirements 8.2, 8.5, 9.4). With no
// argument it opens the language-select card (the same one the Language menu
// shows). With a "zh"/"en" argument it persists the choice as a MANUAL
// preference (which overrides an auto-detected value) and confirms in the newly
// chosen language. Any other argument is an invalid format that is rejected
// without executing (requirement 8.5). The write is keyed on the User_Key
// (b.app.ID, operator) — the App_ID of the receiving connection, never a value
// from the command text — so the same open_id's language under any other App_ID
// is left untouched (requirement 12.7).
func (b *Bot) cmdLang(ctx context.Context, operator, lang, arg string) (dedup.Outcome, error) {
	if strings.TrimSpace(arg) == "" {
		card, err := buildLangCard(lang)
		if err != nil {
			return b.backendError(operator, err)
		}
		return b.replyCard(ctx, operator, card)
	}
	chosen, ok := normalizeLangArg(arg)
	if !ok {
		return b.reply(ctx, operator, i18n.T("err_invalid_args", lang))
	}
	if err := b.io.SetUserLang(ctx, b.app.ID, operator, chosen, db.LangSourceManual); err != nil {
		return b.backendError(operator, err)
	}
	// Confirm in the newly selected language.
	return b.replyDone(ctx, operator, i18n.T("lang_set", chosen))
}

// cmdHelp opens the categorized help card (requirements 7.8, 8.2), the same one
// the Help menu shows.
func (b *Bot) cmdHelp(ctx context.Context, operator, lang string) (dedup.Outcome, error) {
	card, err := buildHelpCard(lang)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// replyUnknownCommand renders the requirement 8.4 response: a friendly hint plus
// buttons that open Help and the Main Menu. It is exposed for task 14.5's
// welcome flow, which shows it for an unrecognized (non-command) message.
func (b *Bot) replyUnknownCommand(ctx context.Context, operator, lang string) (dedup.Outcome, error) {
	card, err := buildUnknownCommandCard(lang)
	if err != nil {
		return b.backendError(operator, err)
	}
	return b.replyCard(ctx, operator, card)
}

// --- small helpers ---------------------------------------------------------

// normalizeLangArg validates a /lang argument and returns the canonical language
// code. Only the two supported locales are accepted (requirement 9); anything
// else is an invalid argument the caller rejects without executing (requirement
// 8.5).
func normalizeLangArg(arg string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case config.LangZH:
		return config.LangZH, true
	case config.LangEN:
		return config.LangEN, true
	default:
		return "", false
	}
}

// reply sends a plain-text reply and maps the send result to a dedup outcome for
// a NO-side-effect path (usage hints, deterministic rejections, reply-only
// commands): success commits, a send failure is retryable so the platform
// re-delivers and the message is eventually delivered.
func (b *Bot) reply(ctx context.Context, operator, text string) (dedup.Outcome, error) {
	if err := b.sender.SendText(ctx, operator, text); err != nil {
		return dedup.Aborted, fmt.Errorf("lark: reply to %s: %w", operator, err)
	}
	return dedup.Committed, nil
}

// replyCard sends an interactive-card reply for a NO-side-effect path (list /
// blocks / help / language / broadcast-confirm / unknown-command). Like reply, a
// send failure is retryable.
func (b *Bot) replyCard(ctx context.Context, operator, card string) (dedup.Outcome, error) {
	if err := b.sender.SendCard(ctx, operator, card); err != nil {
		return dedup.Aborted, fmt.Errorf("lark: card reply to %s: %w", operator, err)
	}
	return dedup.Committed, nil
}

// replyDone sends a confirmation AFTER a successful domain side effect and always
// commits (requirement 16.5: the side effect already happened, so the idempotent
// command must not be re-run just because the confirmation send failed). A send
// failure is logged, not retried.
//
// The failure goes through b.logf, not log.Printf: this log point sits on the
// domain bind / unbind path, so its line must carry `app=<App_ID>` (plus
// `app_name=` for a named App) like every other line of those two operation
// classes, otherwise filtering on app=<App_ID> would miss it (requirements 14.1,
// 14.7, 14.8, 14.9).
func (b *Bot) replyDone(ctx context.Context, operator, text string) (dedup.Outcome, error) {
	if err := b.sender.SendText(ctx, operator, text); err != nil {
		b.logf("confirmation reply to %s failed (side effect already applied): %v", operator, err)
	}
	return dedup.Committed, nil
}

// backendError handles a retryable backend failure from an io/domain call: the
// entry is aborted so the platform re-delivers and the (idempotent) command runs
// again. No toast is sent, to avoid a spurious message before a successful retry.
// The raw error is returned for logging by the dispatch layer, never surfaced to
// the user.
func (b *Bot) backendError(operator string, err error) (dedup.Outcome, error) {
	return dedup.Aborted, fmt.Errorf("lark: command backend error for %s: %w", operator, err)
}

// buildUnknownCommandCard builds the requirement 8.4 unknown-command card: a
// friendly hint plus Help and Main Menu buttons (both carry only an action, no
// user identifier — requirement 17.2). It uses the shared card helpers so it
// stays consistent with the menu cards in cards.go.
func buildUnknownCommandCard(lang string) (string, error) {
	els := []any{
		md(i18n.T("err_unknown_cmd", lang)),
		callbackButton(i18n.T("btn_help", lang), "primary", cardValue{Action: actionHelp}),
		callbackButton(i18n.T("btn_main_menu", lang), "default", cardValue{Action: actionMainMenu}),
	}
	c := card2{Schema: "2.0", Header: header(i18n.T("main_menu", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}
