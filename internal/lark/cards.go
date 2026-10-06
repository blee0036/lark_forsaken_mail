package lark

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"lark-forsaken-mail/internal/i18n"
)

// ---------------------------------------------------------------------------
// Card action model (requirement 7.9 / 17.2)
// ---------------------------------------------------------------------------
//
// Every interactive card button / form submit carries a STRUCTURED callback
// value (cardValue) whose "action" field names the operation the channel layer
// (task 14.5) must perform, plus only the minimal target/params needed. The
// value NEVER carries a user identifier / open_id: the operator is derived from
// the event sender on the server side, so a client cannot forge it
// (requirement 17.2). It likewise never carries an app_id: the App a callback
// belongs to is always the App that owns the connection which delivered it
// (requirements 10.1, 12.7). The action strings are the single routing vocabulary
// shared by the bot menu (menu.go), the menu/form cards below, and the mail
// card built in internal/io/card.go — the two "block" actions deliberately use
// the SAME string values as io/card.go's actionBlockSender / actionBlockDomain
// so task 14.5 can route mail-card buttons and menu-card buttons uniformly.
const (
	actionQuickStart = "quick_start" // welcome/menu -> create a default domain
	actionMyDomains  = "my_domains"  // open the domain list
	actionBlockMgmt  = "block_mgmt"  // open the block-management menu
	actionHelp       = "help"        // open the help category menu
	actionHelpDetail = "help_detail" // open a help detail card (with Category)
	actionLang       = "lang"        // open the language-selection card
	actionSetLang    = "set_lang"    // set the language (with Lang)
	actionMainMenu   = "main_menu"   // open the main menu
	actionBack       = "back"        // generic back navigation

	actionAddDomain  = "add_domain"  // open the bind form
	actionBindSubmit = "bind_submit" // bind-form submit (form_value carries domain)
	actionDismiss    = "dismiss"     // open the unbind confirmation (with Domain)
	actionDismissYes = "dismiss_yes" // confirm unbind (with Domain)
	actionCancel     = "cancel"      // dismiss_no / generic cancel

	// The two block actions MUST match internal/io/card.go's string values so
	// mail-card block buttons and menu cards route through the same handler.
	actionBlockSender = "block_sender" // block a sender address (with Target)
	actionBlockDomain = "block_domain" // block a sender domain (with Target)

	actionUnblockSender   = "unblock_sender"   // unblock a sender (with Target)
	actionUnblockDomain   = "unblock_domain"   // unblock a domain (with Target)
	actionUnblockReceiver = "unblock_receiver" // unblock a receiver (with Target)

	actionBlockedDomains   = "blocked_domains"   // list blocked domains (with Page)
	actionBlockedSenders   = "blocked_senders"   // list blocked senders (with Page)
	actionBlockedReceivers = "blocked_receivers" // list blocked receivers (with Page)

	actionDomainsPage = "domains_page" // domain-list pagination (with Page)

	actionBroadcastConfirm = "broadcast_confirm" // admin broadcast confirm (with RequestID)
	actionBroadcastCancel  = "broadcast_cancel"  // admin broadcast cancel (with RequestID)
)

// Block-list categories. They identify which blocked-entry list a card renders
// and which unblock / list action its buttons carry. They are also the value of
// cardValue.Category for help/blocked navigation.
const (
	blockCatDomains   = "domains"
	blockCatSenders   = "senders"
	blockCatReceivers = "receivers"
)

// Help categories carried in cardValue.Category for help_detail navigation.
const (
	helpCatDomain = "domain"
	helpCatBlock  = "block"
	helpCatOther  = "other"
)

// listPageSize is the number of entries shown per page in the domain list and
// block lists (requirement 7.6). It is intentionally small so a paginated card
// stays well within the card byte budget without a per-card degradation loop.
const listPageSize = 5

// Rune caps for untrusted display values embedded in menu/confirm cards. The
// values are still safe regardless (they are JSON-marshaled data values, never
// templated — requirement 4.4), but capping keeps cards a sane size.
const (
	maxDisplayRunes = 256  // domains / targets shown in a list
	maxPreviewRunes = 2000 // broadcast message preview
)

// cardValue is the structured callback payload carried by every interactive
// button / form submit. Only the fields relevant to an action are populated;
// omitempty keeps the JSON minimal and well within the platform's value size
// budget (requirement 7.9 — no 64-byte limit issue).
//
// Two fields are deliberately ABSENT, and their absence is the STRUCTURAL reason
// a forged / replayed card value cannot reassign ownership (requirements 10.1,
// 12.7, 17.2):
//
//   - no open_id / user field: the operator is always the trusted event sender
//     resolved server-side (dispatch.go's cardOperator);
//   - no app_id field: the App is always b.app.ID, the App that owns the
//     connection which delivered the callback.
//
// So neither of the two halves of a User_Key (App_ID, open_id) can be expressed
// in this struct at all — a client that fully controls the value still cannot
// name a different App or a different user. Do NOT add either field: every
// handler reached from a card callback derives both from the connection and the
// event, and adding a field here would create exactly the payload-sourced
// attribution path requirement 10.1 forbids. The RequestID below is safe by
// contrast: it is an unguessable, server-generated token that only ever
// identifies an entry already scoped to (App_ID, request_id) on the server side
// (requirements 13.1, 17.2).
type cardValue struct {
	Action    string `json:"action"`
	Domain    string `json:"domain,omitempty"`
	Target    string `json:"target,omitempty"`
	Lang      string `json:"lang,omitempty"`
	Category  string `json:"category,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Page      int    `json:"page,omitempty"`
}

// ---------------------------------------------------------------------------
// Card 2.0 JSON structures (built with structs + json.Marshal only)
// ---------------------------------------------------------------------------
//
// Requirement 4.4 forbids string-templated JSON: every value below is a Go
// struct field so json.Marshal escapes untrusted content and it can never break
// the card structure. The shape mirrors internal/io/card.go's Card 2.0 (schema
// "2.0", header{title,template}, body{elements:[...]}, button behaviors
// [{type:callback,value} / {type:open_url,default_url}]) for consistency, and
// adds the interactive form container + input element for the bind form
// (requirement 7.4 / 18.4).
//
// Card 2.0 form contract locked in for oapi-sdk-go/v3 v3.9.9 (see doc comment on
// buildBindFormCard):
//   - card:   {"schema":"2.0","header":{...},"body":{"elements":[...]}}
//   - form:   {"tag":"form","name":"<form name>","elements":[<input>,<submit button>]}
//   - input:  {"tag":"input","name":"<field>","label":{...},"placeholder":{...}}
//   - submit: {"tag":"button","form_action_type":"submit",
//              "behaviors":[{"type":"callback","value":{"action":"bind_submit"}}]}
//   On submit the callback event carries action.form_value = {"<input name>": "<value>"}
//   and action.value = the submit button's callback value (task 14.5 reads both).

type card2 struct {
	Schema string      `json:"schema"` // always "2.0"
	Header *cardHeader `json:"header,omitempty"`
	Body   cardBody    `json:"body"`
}

type cardHeader struct {
	Title    plainText `json:"title"`
	Template string    `json:"template,omitempty"`
}

type cardBody struct {
	// Elements is heterogeneous (markdown / hr / button / form); each concrete
	// element type marshals its own fields.
	Elements []any `json:"elements"`
}

// plainText is a Card 2.0 plain_text object used for titles, button text, input
// labels, and placeholders.
type plainText struct {
	Tag     string `json:"tag"` // always "plain_text"
	Content string `json:"content"`
}

type markdownElement struct {
	Tag     string `json:"tag"` // always "markdown"
	Content string `json:"content"`
}

type hrElement struct {
	Tag string `json:"tag"` // always "hr"
}

type buttonElement struct {
	Tag  string    `json:"tag"` // always "button"
	Text plainText `json:"text"`
	Type string    `json:"type"` // primary / danger / default
	// FormActionType is set to "submit" only for a form's submit button; empty
	// (omitted) for ordinary callback buttons.
	FormActionType string `json:"form_action_type,omitempty"`
	// Name is optional; used to name the submit button inside a form.
	Name      string           `json:"name,omitempty"`
	Behaviors []buttonBehavior `json:"behaviors,omitempty"`
}

type buttonBehavior struct {
	Type string `json:"type"` // "callback" or "open_url"
	// Value is present only for callback behaviors and carries the structured
	// action + params (requirement 7.9) — never a user identifier.
	Value *cardValue `json:"value,omitempty"`
	// DefaultURL is present only for open_url behaviors (unused by menu cards
	// today but kept for parity with io/card.go's Card 2.0 shape).
	DefaultURL string `json:"default_url,omitempty"`
}

// formElement is the Card 2.0 interactive form container (requirement 7.4). It
// groups an input plus a submit button; on submit the callback event carries a
// form_value map keyed by the child input names.
type formElement struct {
	Tag      string `json:"tag"`  // always "form"
	Name     string `json:"name"` // form container name (required)
	Elements []any  `json:"elements"`
}

// inputElement is the Card 2.0 single-line text input (requirement 7.4). Its
// Name is the key under which the entered value appears in the submit callback's
// form_value map.
type inputElement struct {
	Tag         string     `json:"tag"`  // always "input"
	Name        string     `json:"name"` // form_value key
	Label       *plainText `json:"label,omitempty"`
	Placeholder *plainText `json:"placeholder,omitempty"`
	MaxLength   int        `json:"max_length,omitempty"`
}

// bindFormName / bindDomainField are the form container name and the input field
// name for the bind form. bindDomainField is the key task 14.5 reads out of the
// submit callback's form_value map.
const (
	bindFormName    = "bind_form"
	bindDomainField = "domain"
)

// ---------------------------------------------------------------------------
// Small construction helpers
// ---------------------------------------------------------------------------

// header builds a card header with a plain-text title and a template color.
func header(title, template string) *cardHeader {
	return &cardHeader{Title: plainText{Tag: "plain_text", Content: title}, Template: template}
}

// md builds a markdown body element.
func md(content string) markdownElement { return markdownElement{Tag: "markdown", Content: content} }

// hr builds a horizontal-rule body element.
func hr() hrElement { return hrElement{Tag: "hr"} }

// callbackButton builds a button whose single behavior is a callback carrying v.
// A copy of v is captured so callers can pass a composite literal safely.
func callbackButton(label, btnType string, v cardValue) buttonElement {
	val := v
	return buttonElement{
		Tag:       "button",
		Text:      plainText{Tag: "plain_text", Content: label},
		Type:      btnType,
		Behaviors: []buttonBehavior{{Type: "callback", Value: &val}},
	}
}

// marshalCard serializes a card to a JSON string. json.Marshal of these
// controlled struct types does not fail in practice, but the error is
// propagated so a builder never returns a silently-invalid card.
func marshalCard(c card2) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("lark: marshal card: %w", err)
	}
	return string(raw), nil
}

// truncateRunes limits s to at most max runes on a rune boundary so the result
// is valid UTF-8 (requirement 4.5). max <= 0 yields "".
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

// ---------------------------------------------------------------------------
// Pagination (requirement 7.6 / 18.4)
// ---------------------------------------------------------------------------

// clampPage clamps a requested page into the valid range [0, lastPage] for a
// list of total items shown pageSize per page, and returns the clamped page and
// the last valid page index. It is a pure function so it is exhaustively table-
// tested (negative, over-max, empty, delete-last-item):
//   - pageSize < 1 is treated as 1 (defensive; callers pass listPageSize).
//   - total <= 0 (empty list) => (0, 0): a single, empty page 0.
//   - a negative requested page clamps up to 0.
//   - a requested page beyond the last clamps down to lastPage (this also covers
//     "after deleting the last item", where total shrank so lastPage shrank).
func clampPage(total, pageSize, requested int) (page, lastPage int) {
	if pageSize < 1 {
		pageSize = 1
	}
	if total <= 0 {
		return 0, 0
	}
	lastPage = (total - 1) / pageSize
	page = requested
	if page < 0 {
		page = 0
	}
	if page > lastPage {
		page = lastPage
	}
	return page, lastPage
}

// pageSlice returns the sub-slice of items belonging to the given (already
// clamped) page. It is bounds-safe: a page past the end yields nil.
func pageSlice(items []string, page, pageSize int) []string {
	if pageSize < 1 {
		pageSize = 1
	}
	start := page * pageSize
	if start < 0 || start >= len(items) {
		return nil
	}
	end := start + pageSize
	if end > len(items) {
		end = len(items)
	}
	return items[start:end]
}

// paginationElements renders the page indicator plus Prev/Next buttons for a
// paginated list. The buttons carry listAction with the clamped neighbour page,
// so a click can never request an out-of-range page. When there is only one
// page (lastPage == 0) no controls are rendered.
func paginationElements(listAction, lang string, page, lastPage int) []any {
	if lastPage <= 0 {
		return nil
	}
	els := []any{md(i18n.Tf("page_indicator", lang, page+1, lastPage+1))}
	if page > 0 {
		els = append(els, callbackButton(i18n.T("btn_prev", lang), "default",
			cardValue{Action: listAction, Page: page - 1}))
	}
	if page < lastPage {
		els = append(els, callbackButton(i18n.T("btn_next", lang), "default",
			cardValue{Action: listAction, Page: page + 1}))
	}
	return els
}

// ---------------------------------------------------------------------------
// Card builders — all return a JSON string (or an error) via json.Marshal only
// ---------------------------------------------------------------------------

// buildBindFormCard builds the Card 2.0 form for binding a custom domain
// (requirement 7.4). It is the canonical minimal, valid Card 2.0 form:
//
//	{"schema":"2.0","header":{...},"body":{"elements":[
//	  {"tag":"form","name":"bind_form","elements":[
//	    {"tag":"input","name":"domain","label":{...},"placeholder":{...}},
//	    {"tag":"button","form_action_type":"submit","text":{...},
//	     "behaviors":[{"type":"callback","value":{"action":"bind_submit"}}]}
//	  ]}
//	]}}
//
// On submit the callback event carries action.form_value = {"domain": "<typed>"}
// (keyed by the input Name) and action.value = {"action":"bind_submit"}; task
// 14.5 reads the domain from form_value["domain"], normalizes it, and binds it.
func buildBindFormCard(lang string) (string, error) {
	input := inputElement{
		Tag:         "input",
		Name:        bindDomainField,
		Label:       &plainText{Tag: "plain_text", Content: i18n.T("form_bind_input_label", lang)},
		Placeholder: &plainText{Tag: "plain_text", Content: i18n.T("form_bind_placeholder", lang)},
		MaxLength:   maxDisplayRunes,
	}
	submit := buttonElement{
		Tag:            "button",
		Text:           plainText{Tag: "plain_text", Content: i18n.T("form_bind_submit", lang)},
		Type:           "primary",
		FormActionType: "submit",
		Name:           "bind_submit_btn",
		Behaviors:      []buttonBehavior{{Type: "callback", Value: &cardValue{Action: actionBindSubmit}}},
	}
	form := formElement{Tag: "form", Name: bindFormName, Elements: []any{input, submit}}

	c := card2{
		Schema: "2.0",
		Header: header(i18n.T("form_bind_title", lang), "blue"),
		Body:   cardBody{Elements: []any{form}},
	}
	return marshalCard(c)
}

// buildWelcomeCard builds the welcome card (requirement 7.2). For a new
// (unbound) user it shows the new-user copy with a prominent Quick Start button
// so the first address can be created in one tap; for a returning user it shows
// the welcome-back copy with the everyday entry points.
func buildWelcomeCard(lang string, isNew bool) (string, error) {
	var els []any
	if isNew {
		els = []any{
			md(i18n.T("welcome_new", lang)),
			callbackButton(i18n.T("btn_quick_start", lang), "primary", cardValue{Action: actionQuickStart}),
			callbackButton(i18n.T("btn_help", lang), "default", cardValue{Action: actionHelp}),
		}
	} else {
		els = []any{
			md(i18n.T("welcome_back", lang)),
			callbackButton(i18n.T("btn_my_domains", lang), "primary", cardValue{Action: actionMyDomains}),
			callbackButton(i18n.T("btn_block_mgmt", lang), "default", cardValue{Action: actionBlockMgmt}),
			callbackButton(i18n.T("btn_help", lang), "default", cardValue{Action: actionHelp}),
			callbackButton(i18n.T("btn_lang", lang), "default", cardValue{Action: actionLang}),
		}
	}
	c := card2{Schema: "2.0", Header: header(i18n.T("main_menu", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// buildMainMenuCard builds the main menu card (requirement 7.3): the everyday
// entry points, each a callback button carrying its action.
func buildMainMenuCard(lang string) (string, error) {
	els := []any{
		md(i18n.T("main_menu", lang)),
		callbackButton(i18n.T("btn_quick_start", lang), "primary", cardValue{Action: actionQuickStart}),
		callbackButton(i18n.T("btn_my_domains", lang), "default", cardValue{Action: actionMyDomains}),
		callbackButton(i18n.T("btn_block_mgmt", lang), "default", cardValue{Action: actionBlockMgmt}),
		callbackButton(i18n.T("btn_help", lang), "default", cardValue{Action: actionHelp}),
		callbackButton(i18n.T("btn_lang", lang), "default", cardValue{Action: actionLang}),
	}
	c := card2{Schema: "2.0", Header: header(i18n.T("main_menu", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// buildDomainListCard builds the paginated domain list (requirements 7.4/7.6).
// Each domain shows its name plus an Unbind button (action=dismiss, carrying the
// domain so task 14.5 opens the confirmation for it); an Add Domain entry opens
// the bind form; Prev/Next paginate with a clamped page. An empty list shows the
// no-domains hint and the Add Domain entry only.
//
// requestedPage is the (untrusted) page from a pagination click; it is clamped
// so a negative / out-of-range value collapses to a valid page (requirement
// 18.4).
func buildDomainListCard(domains []string, requestedPage int, lang string) (string, error) {
	page, lastPage := clampPage(len(domains), listPageSize, requestedPage)

	els := []any{md(i18n.T("domain_list_title", lang)), hr()}
	if len(domains) == 0 {
		els = append(els, md(i18n.T("no_domains", lang)))
	} else {
		for _, d := range pageSlice(domains, page, listPageSize) {
			dd := truncateRunes(d, maxDisplayRunes)
			els = append(els,
				md("`"+dd+"`"),
				callbackButton(i18n.T("btn_dismiss", lang), "danger", cardValue{Action: actionDismiss, Domain: dd}),
			)
		}
		els = append(els, paginationElements(actionDomainsPage, lang, page, lastPage)...)
	}
	els = append(els, hr(), callbackButton(i18n.T("btn_add_domain", lang), "primary", cardValue{Action: actionAddDomain}))

	c := card2{Schema: "2.0", Header: header(i18n.T("menu_my_domains", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// buildDismissConfirmCard builds the unbind second-confirmation card
// (requirement 7.7). Confirm carries action=dismiss_yes with the domain (task
// 14.5 re-verifies the domain still belongs to the operator before deleting —
// requirement 17.3); Cancel carries action=cancel.
func buildDismissConfirmCard(domain, lang string) (string, error) {
	d := truncateRunes(domain, maxDisplayRunes)
	els := []any{
		md(i18n.Tf("dismiss_confirm_prompt", lang, d)),
		callbackButton(i18n.T("btn_confirm", lang), "danger", cardValue{Action: actionDismissYes, Domain: d}),
		callbackButton(i18n.T("btn_cancel", lang), "default", cardValue{Action: actionCancel}),
	}
	c := card2{Schema: "2.0", Header: header(i18n.T("btn_dismiss", lang), "red"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// buildBlockMenuCard builds the block-management category menu (requirement
// 6.6/7.8-style navigation): one button per blocked-entry category plus Back to
// the main menu. Each category button carries its list action starting at page
// 0.
func buildBlockMenuCard(lang string) (string, error) {
	els := []any{
		md(i18n.T("block_menu_title", lang)),
		callbackButton(i18n.T("btn_blocked_domains", lang), "default", cardValue{Action: actionBlockedDomains}),
		callbackButton(i18n.T("btn_blocked_senders", lang), "default", cardValue{Action: actionBlockedSenders}),
		callbackButton(i18n.T("btn_blocked_receivers", lang), "default", cardValue{Action: actionBlockedReceivers}),
		callbackButton(i18n.T("btn_back", lang), "default", cardValue{Action: actionMainMenu}),
	}
	c := card2{Schema: "2.0", Header: header(i18n.T("menu_block_mgmt", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// blockCatActions maps a block-list category to its list (pagination) action and
// its per-entry unblock action, and reports whether the category is known. It
// keeps the menu button, the pagination button, and the unblock button in sync
// for a given category.
func blockCatActions(category string) (listAction, unblockAction string, ok bool) {
	switch category {
	case blockCatDomains:
		return actionBlockedDomains, actionUnblockDomain, true
	case blockCatSenders:
		return actionBlockedSenders, actionUnblockSender, true
	case blockCatReceivers:
		return actionBlockedReceivers, actionUnblockReceiver, true
	default:
		return "", "", false
	}
}

// buildBlockListCard builds a paginated blocked-entry list for one category
// (requirement 6.6/7.6). Each entry shows its target plus an Unblock button
// (action=unblock_*, carrying the target); Prev/Next paginate with a clamped
// page reusing the category's list action; a Back button returns to the block
// menu. An empty list shows the no-blocks hint. An unknown category yields an
// error so task 14.5 can fall back safely (requirement 17.5).
func buildBlockListCard(category string, entries []string, requestedPage int, lang string) (string, error) {
	listAction, unblockAction, ok := blockCatActions(category)
	if !ok {
		return "", fmt.Errorf("lark: unknown block category %q", category)
	}
	page, lastPage := clampPage(len(entries), listPageSize, requestedPage)

	els := []any{md(i18n.T("block_list_title", lang)), hr()}
	if len(entries) == 0 {
		els = append(els, md(i18n.T("no_blocks", lang)))
	} else {
		for _, e := range pageSlice(entries, page, listPageSize) {
			t := truncateRunes(e, maxDisplayRunes)
			els = append(els,
				md("`"+t+"`"),
				callbackButton(i18n.T("btn_unblock", lang), "danger", cardValue{Action: unblockAction, Target: t}),
			)
		}
		els = append(els, paginationElements(listAction, lang, page, lastPage)...)
	}
	els = append(els, hr(), callbackButton(i18n.T("btn_back", lang), "default", cardValue{Action: actionBlockMgmt}))

	c := card2{Schema: "2.0", Header: header(i18n.T("menu_block_mgmt", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// helpCategory pairs a help category id with its button label and detail body
// i18n keys. The list drives both the help menu (buttons) and help detail
// lookup, so a category can never appear in one without the other.
type helpCategory struct {
	id        string
	titleKey  string
	detailKey string
}

var helpCategories = []helpCategory{
	{helpCatDomain, "help_cat_domain", "help_detail_domain"},
	{helpCatBlock, "help_cat_block", "help_detail_block"},
	{helpCatOther, "help_cat_other", "help_detail_other"},
}

// buildHelpCard builds the categorized help menu (requirement 7.8): one button
// per category (action=help_detail, carrying the category) plus Back to the main
// menu.
func buildHelpCard(lang string) (string, error) {
	els := []any{md(i18n.T("help_title", lang))}
	for _, hc := range helpCategories {
		els = append(els, callbackButton(i18n.T(hc.titleKey, lang), "default",
			cardValue{Action: actionHelpDetail, Category: hc.id}))
	}
	els = append(els, callbackButton(i18n.T("btn_back", lang), "default", cardValue{Action: actionMainMenu}))

	c := card2{Schema: "2.0", Header: header(i18n.T("menu_help", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// buildHelpDetailCard builds a help detail card for one category with a Back
// button to the help menu (requirement 7.8). An unknown category yields an error
// so task 14.5 can ignore it safely (requirement 17.5).
func buildHelpDetailCard(category, lang string) (string, error) {
	var detailKey string
	for _, hc := range helpCategories {
		if hc.id == category {
			detailKey = hc.detailKey
			break
		}
	}
	if detailKey == "" {
		return "", fmt.Errorf("lark: unknown help category %q", category)
	}
	els := []any{
		md(i18n.T(detailKey, lang)),
		callbackButton(i18n.T("btn_back", lang), "default", cardValue{Action: actionHelp}),
	}
	c := card2{Schema: "2.0", Header: header(i18n.T("menu_help", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// buildLangCard builds the language-selection card (requirement 9.4): one button
// per supported language carrying action=set_lang with the chosen lang code.
func buildLangCard(lang string) (string, error) {
	els := []any{
		md(i18n.T("lang_select", lang)),
		callbackButton(i18n.T("lang_zh", lang), "default", cardValue{Action: actionSetLang, Lang: "zh"}),
		callbackButton(i18n.T("lang_en", lang), "default", cardValue{Action: actionSetLang, Lang: "en"}),
	}
	c := card2{Schema: "2.0", Header: header(i18n.T("menu_lang", lang), "blue"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}

// buildBroadcastConfirmCard builds the admin broadcast confirmation card
// (requirement 13.1). It previews the message and offers Confirm / Cancel, both
// carrying ONLY the request_id — never the message, never an App_ID, never an
// open_id — so the confirmed broadcast is idempotent by (App_ID, request_id)
// (requirement 13.3). The request_id is generated server-side (newRequestID),
// never taken from the client.
//
// Both buttons route (dispatch.go's onCardAction: actionBroadcastConfirm ->
// cardBroadcastConfirm, actionBroadcastCancel -> cardBroadcastCancel) into
// handlers whose FIRST step is the shared requireBroadcastAdmin gate, so the card
// entry point runs the very same two-step judgement in the very same order as the
// /send_all command and the bot menu (requirements 10.17, 13.2):
//
//	① this App has no admin_open_id -> "该应用未配置管理员" (requirement 10.6)
//	② the operator is not that admin -> "无权执行" (requirement 10.2)
//
// Because ① is asked before ②, the no-administrator branch is REACHABLE from a
// card tap too — an isAdmin-first check would collapse it into ②'s
// permission-denied text forever (isAdmin is false whenever admin_open_id is
// empty). The App whose admin_open_id is consulted is always the one that owns
// the connection delivering the callback, never a value on this card.
func buildBroadcastConfirmCard(requestID, message, lang string) (string, error) {
	preview := truncateRunes(message, maxPreviewRunes)
	els := []any{
		md(i18n.Tf("broadcast_confirm_preview", lang, preview)),
		callbackButton(i18n.T("btn_confirm", lang), "danger", cardValue{Action: actionBroadcastConfirm, RequestID: requestID}),
		callbackButton(i18n.T("btn_cancel", lang), "default", cardValue{Action: actionBroadcastCancel, RequestID: requestID}),
	}
	c := card2{Schema: "2.0", Header: header(i18n.T("broadcast_confirm_title", lang), "red"), Body: cardBody{Elements: els}}
	return marshalCard(c)
}
