package lark

import (
	"encoding/json"
	"lark-forsaken-mail/internal/i18n"
	"strings"
	"testing"
)

// These tests exercise the pure Card 2.0 builders and pagination helpers in
// cards.go directly (cards.go had no test file of its own). They lock:
//   - the minimal, valid Card 2.0 FORM contract for the bind form against the
//     oapi-sdk-go/v3 v3.9.9 / official schema (requirement 7.4 / 15.4): a
//     fixture-style json.Unmarshal-into-maps assertion of the required keys and
//     values (schema:2.0, form/input(name)/submit button behaviors
//     [{type:callback,value:{action:bind_submit}}]);
//   - that the declared input name is exactly the key the submit callback's
//     form_value is read under (requirement 7.4 — the callback carries
//     form_value);
//   - the pagination clamp/empty/delete-last-item behavior (requirements 7.6,
//     18.4);
//   - that every menu/confirm card is valid schema-2.0 JSON and NO card value
//     ever embeds a user identifier (requirement 17.2).
//
// The end-to-end form-submit routing (form_value -> bind side effect) lives in
// dispatch_test.go; these are the structural / contract-level checks.

// --- small JSON-navigation helpers (fixture assertions) --------------------

func mustCardMap(t *testing.T, cardJSON string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(cardJSON), &m); err != nil {
		t.Fatalf("card is not valid JSON: %v\n%s", err, cardJSON)
	}
	return m
}

func childMap(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %v", key, m)
	}
	cm, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("key %q is %T, want object", key, v)
	}
	return cm
}

func childSlice(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %v", key, m)
	}
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("key %q is %T, want array", key, v)
	}
	return s
}

func idxMap(t *testing.T, s []any, i int) map[string]any {
	t.Helper()
	if i >= len(s) {
		t.Fatalf("index %d out of range (len %d)", i, len(s))
	}
	cm, ok := s[i].(map[string]any)
	if !ok {
		t.Fatalf("element %d is %T, want object", i, s[i])
	}
	return cm
}

func strField(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %v", key, m)
	}
	s, ok := v.(string)
	if !ok {
		t.Fatalf("key %q is %T, want string", key, v)
	}
	return s
}

// --- Card 2.0 bind-form fixture / contract (requirement 7.4 / 15.4) --------

// TestBuildBindFormCard_Card20Contract is the fixture / contract test for the
// bind form. It asserts the on-the-wire Card 2.0 shape by unmarshaling into
// generic maps and checking the required keys and literal values, so a drift in
// the schema (a renamed tag, a missing form_action_type, a changed callback
// value) breaks the build. The literals are asserted directly (not only via the
// package constants) to LOCK the wire contract against oapi-sdk-go/v3 v3.9.9.
func TestBuildBindFormCard_Card20Contract(t *testing.T) {
	cardJSON, err := buildBindFormCard("en")
	if err != nil {
		t.Fatalf("buildBindFormCard: %v", err)
	}
	root := mustCardMap(t, cardJSON)

	// schema:2.0
	if got := strField(t, root, "schema"); got != "2.0" {
		t.Errorf("schema = %q, want 2.0", got)
	}
	body := childMap(t, root, "body")
	elements := childSlice(t, body, "elements")
	if len(elements) == 0 {
		t.Fatal("body.elements is empty; want a form element")
	}

	// body.elements[0] is the form container.
	form := idxMap(t, elements, 0)
	if got := strField(t, form, "tag"); got != "form" {
		t.Errorf("form tag = %q, want form", got)
	}
	if got := strField(t, form, "name"); got != "bind_form" {
		t.Errorf("form name = %q, want literal \"bind_form\"", got)
	}
	formEls := childSlice(t, form, "elements")
	if len(formEls) != 2 {
		t.Fatalf("form has %d elements, want 2 (input + submit)", len(formEls))
	}

	// input(name=domain) with a label + placeholder.
	input := idxMap(t, formEls, 0)
	if got := strField(t, input, "tag"); got != "input" {
		t.Errorf("input tag = %q, want input", got)
	}
	if got := strField(t, input, "name"); got != "domain" {
		t.Errorf("input name = %q, want literal \"domain\"", got)
	}
	if _, ok := input["label"]; !ok {
		t.Error("input missing label")
	}
	if _, ok := input["placeholder"]; !ok {
		t.Error("input missing placeholder")
	}

	// submit button: form_action_type=submit, behaviors=[{callback,{action:bind_submit}}].
	submit := idxMap(t, formEls, 1)
	if got := strField(t, submit, "tag"); got != "button" {
		t.Errorf("submit tag = %q, want button", got)
	}
	if got := strField(t, submit, "form_action_type"); got != "submit" {
		t.Errorf("form_action_type = %q, want submit", got)
	}
	behaviors := childSlice(t, submit, "behaviors")
	if len(behaviors) == 0 {
		t.Fatal("submit button has no behaviors")
	}
	beh := idxMap(t, behaviors, 0)
	if got := strField(t, beh, "type"); got != "callback" {
		t.Errorf("behavior type = %q, want callback", got)
	}
	val := childMap(t, beh, "value")
	if got := strField(t, val, "action"); got != "bind_submit" {
		t.Errorf("callback value.action = %q, want literal \"bind_submit\"", got)
	}
}

// TestBindFormConstants locks the bind-form constants to their wire literals, so
// a rename of the constant VALUE (which the card and the handler both use) is
// caught at its source, alongside the rendered-card fixture above.
func TestBindFormConstants(t *testing.T) {
	if bindFormName != "bind_form" {
		t.Errorf("bindFormName = %q, want \"bind_form\"", bindFormName)
	}
	if bindDomainField != "domain" {
		t.Errorf("bindDomainField = %q, want \"domain\"", bindDomainField)
	}
	if actionBindSubmit != "bind_submit" {
		t.Errorf("actionBindSubmit = %q, want \"bind_submit\"", actionBindSubmit)
	}
}

// TestBindFormContract_InputNameMatchesExtractor ties the two halves of the form
// round-trip together: the input name the card declares MUST be exactly the key
// the submit callback's form_value is read under (requirement 7.4 — the callback
// carries form_value keyed by the input name). If either side drifts, a typed
// domain would silently arrive as "".
func TestBindFormContract_InputNameMatchesExtractor(t *testing.T) {
	cardJSON, err := buildBindFormCard("en")
	if err != nil {
		t.Fatalf("buildBindFormCard: %v", err)
	}
	root := mustCardMap(t, cardJSON)
	form := idxMap(t, childSlice(t, childMap(t, root, "body"), "elements"), 0)
	input := idxMap(t, childSlice(t, form, "elements"), 0)
	inputName := strField(t, input, "name")

	// A submit callback carries form_value keyed by that input name; formValueString
	// must read exactly it.
	ev := cardAction("ou_user", map[string]interface{}{"action": actionBindSubmit})
	ev.Event.Action.FormValue = map[string]interface{}{inputName: "Typed.Example"}
	if got := formValueString(ev, inputName); got != "Typed.Example" {
		t.Errorf("formValueString(%q) = %q, want the typed value", inputName, got)
	}
	// And the handler reads from bindDomainField, so they must be the same key.
	if inputName != bindDomainField {
		t.Errorf("declared input name %q != bindDomainField %q", inputName, bindDomainField)
	}
}

// --- broadcast confirm card header (P2-1 / requirement 13.1) ---------------

// TestBuildBroadcastConfirmCard_HeaderTitle is the P2-1 regression: the admin
// /send_all confirmation card must be titled with the dedicated broadcast key,
// NOT the "Block Management" menu key it previously (wrongly) reused. It reads
// header.title.content out of the marshaled card and asserts it in both
// languages, and re-checks the confirm/cancel actions, the embedded request_id,
// and that the header stays red.
func TestBuildBroadcastConfirmCard_HeaderTitle(t *testing.T) {
	const reqID = "bc-title-1"
	for _, lang := range []string{"en", "zh"} {
		cardJSON, err := buildBroadcastConfirmCard(reqID, "hello everyone", lang)
		if err != nil {
			t.Fatalf("buildBroadcastConfirmCard(%q): %v", lang, err)
		}
		root := mustCardMap(t, cardJSON)
		hdr := childMap(t, root, "header")
		title := childMap(t, hdr, "title")
		got := strField(t, title, "content")

		if want := i18n.T("broadcast_confirm_title", lang); got != want {
			t.Errorf("broadcast confirm header (%s) = %q, want %q", lang, got, want)
		}
		if got == i18n.T("menu_block_mgmt", lang) {
			t.Errorf("broadcast confirm header (%s) still reuses the Block Management title %q", lang, got)
		}
		if tmpl := strField(t, hdr, "template"); tmpl != "red" {
			t.Errorf("broadcast confirm header template (%s) = %q, want red", lang, tmpl)
		}
		if !strings.Contains(cardJSON, actionBroadcastConfirm) || !strings.Contains(cardJSON, actionBroadcastCancel) {
			t.Errorf("broadcast confirm card (%s) missing confirm/cancel actions: %s", lang, cardJSON)
		}
		if !strings.Contains(cardJSON, reqID) {
			t.Errorf("broadcast confirm card (%s) missing request_id %q: %s", lang, reqID, cardJSON)
		}
	}
}

// --- pagination clamp / empty / delete-last-item (req 7.6 / 18.4) ----------

// TestClampPage exhaustively covers the clamp semantics: a negative page clamps
// up to 0, an out-of-range page clamps down to the last page, an empty list
// collapses to a single page 0, and "after deleting the last item" (total
// shrinks so lastPage shrinks) clamps a now-past-the-end page down.
func TestClampPage(t *testing.T) {
	tests := []struct {
		name      string
		total     int
		pageSize  int
		requested int
		wantPage  int
		wantLast  int
	}{
		{"empty list page 0", 0, 5, 0, 0, 0},
		{"empty list negative", 0, 5, -3, 0, 0},
		{"empty list over-range", 0, 5, 7, 0, 0},
		{"single page in range", 3, 5, 0, 0, 0},
		{"negative clamps to 0", 6, 5, -3, 0, 1},
		{"in range last page", 6, 5, 1, 1, 1},
		{"over-range clamps down", 6, 5, 99, 1, 1},
		{"exact page boundary", 10, 5, 1, 1, 1},
		{"eleven items three pages", 11, 5, 2, 2, 2},
		// delete-last-item: was 6 items (lastPage 1) on page 1; after deleting the
		// last, total is 5 (lastPage 0), so a request for page 1 clamps to 0.
		{"delete last item clamps down", 5, 5, 1, 0, 0},
		// defensive: a non-positive pageSize is treated as 1.
		{"zero pagesize treated as one", 6, 0, 3, 3, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, last := clampPage(tt.total, tt.pageSize, tt.requested)
			if page != tt.wantPage || last != tt.wantLast {
				t.Errorf("clampPage(%d,%d,%d) = (%d,%d), want (%d,%d)",
					tt.total, tt.pageSize, tt.requested, page, last, tt.wantPage, tt.wantLast)
			}
			// The clamped page must always be within [0, lastPage].
			if page < 0 || page > last {
				t.Errorf("clamped page %d out of [0,%d]", page, last)
			}
		})
	}
}

// TestClampPageAlwaysInRange is a lightweight property check: for any total /
// pageSize / requested (including negatives and huge values), the clamped page
// is always within [0, lastPage] and lastPage is non-negative.
func TestClampPageAlwaysInRange(t *testing.T) {
	for total := -2; total <= 23; total++ {
		for size := -1; size <= 6; size++ {
			for _, req := range []int{-1000, -1, 0, 1, 3, 7, 1000} {
				page, last := clampPage(total, size, req)
				if last < 0 {
					t.Fatalf("clampPage(%d,%d,%d) lastPage = %d, want >=0", total, size, req, last)
				}
				if page < 0 || page > last {
					t.Fatalf("clampPage(%d,%d,%d) page %d out of [0,%d]", total, size, req, page, last)
				}
			}
		}
	}
}

func TestPageSlice(t *testing.T) {
	items := []string{"a", "b", "c", "d", "e", "f"}
	tests := []struct {
		name string
		page int
		size int
		want []string
	}{
		{"first page", 0, 5, []string{"a", "b", "c", "d", "e"}},
		{"last partial page", 1, 5, []string{"f"}},
		{"page past end", 2, 5, nil},
		{"negative page", -1, 5, nil},
		{"whole list one page", 0, 10, items},
		{"zero size treated as one", 0, 0, []string{"a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pageSlice(items, tt.page, tt.size)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("pageSlice(page=%d,size=%d) = %v, want %v", tt.page, tt.size, got, tt.want)
			}
		})
	}
	// An empty list yields nil for any page.
	if got := pageSlice(nil, 0, 5); got != nil {
		t.Errorf("pageSlice(empty) = %v, want nil", got)
	}
}

// TestPaginationElements checks the rendered controls: no controls for a single
// page, a Next-only first page, Prev+Next in the middle, and a Prev-only last
// page, and that each button carries the given list action with a neighbour page
// that is always within range (so a click can never request out-of-range).
func TestPaginationElements(t *testing.T) {
	// Single page -> no controls.
	if els := paginationElements(actionDomainsPage, "en", 0, 0); els != nil {
		t.Errorf("single-page controls = %v, want nil", els)
	}

	// Collect the (action, page) of every callback button in the elements.
	buttonPages := func(els []any) map[int]string {
		t.Helper()
		out := map[int]string{}
		for _, el := range els {
			if btn, ok := el.(buttonElement); ok {
				if len(btn.Behaviors) == 0 || btn.Behaviors[0].Value == nil {
					t.Fatalf("pagination button missing callback value: %+v", btn)
				}
				out[btn.Behaviors[0].Value.Page] = btn.Behaviors[0].Value.Action
			}
		}
		return out
	}

	// First page of 3 (lastPage 2): Next only, pointing at page 1.
	first := buttonPages(paginationElements(actionDomainsPage, "en", 0, 2))
	if len(first) != 1 || first[1] != actionDomainsPage {
		t.Errorf("first-page buttons = %v, want only Next->page1 with %q", first, actionDomainsPage)
	}

	// Middle page: Prev->0 and Next->2.
	mid := buttonPages(paginationElements(actionDomainsPage, "en", 1, 2))
	if len(mid) != 2 || mid[0] != actionDomainsPage || mid[2] != actionDomainsPage {
		t.Errorf("middle-page buttons = %v, want Prev->0 and Next->2", mid)
	}

	// Last page: Prev only, pointing at page 1.
	last := buttonPages(paginationElements(actionDomainsPage, "en", 2, 2))
	if len(last) != 1 || last[1] != actionDomainsPage {
		t.Errorf("last-page buttons = %v, want only Prev->page1", last)
	}
}

// --- truncateRunes (rune-boundary safety) ----------------------------------

func TestTruncateRunes(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"under cap", "hello", 10, "hello"},
		{"exact cap", "hello", 5, "hello"},
		{"ascii truncated", "hello", 3, "hel"},
		{"zero max", "hello", 0, ""},
		{"negative max", "hello", -1, ""},
		// Multi-byte runes must be cut on a rune boundary, never mid-byte.
		{"multibyte truncated", "你好世界", 2, "你好"},
		{"multibyte under cap", "你好", 5, "你好"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := truncateRunes(tt.in, tt.max); got != tt.want {
				t.Errorf("truncateRunes(%q,%d) = %q, want %q", tt.in, tt.max, got, tt.want)
			}
		})
	}
}

// --- schema + no-identity contract across every card builder ----------------

// namedCard pairs a builder's output with a label for failure messages.
type namedCard struct {
	name string
	json string
}

// allBuilderCards renders one instance of every card builder in cards.go (plus
// the unknown-command card from commands.go), so contract checks can run over
// the whole surface at once.
func allBuilderCards(t *testing.T) []namedCard {
	t.Helper()
	builders := []struct {
		name string
		fn   func() (string, error)
	}{
		{"bind_form", func() (string, error) { return buildBindFormCard("en") }},
		{"welcome_new", func() (string, error) { return buildWelcomeCard("en", true) }},
		{"welcome_back", func() (string, error) { return buildWelcomeCard("en", false) }},
		{"main_menu", func() (string, error) { return buildMainMenuCard("en") }},
		{"domain_list", func() (string, error) { return buildDomainListCard([]string{"a.com", "b.com"}, 0, "en") }},
		{"dismiss_confirm", func() (string, error) { return buildDismissConfirmCard("mine.com", "en") }},
		{"block_menu", func() (string, error) { return buildBlockMenuCard("en") }},
		{"block_list", func() (string, error) { return buildBlockListCard(blockCatSenders, []string{"x@e.com"}, 0, "en") }},
		{"help", func() (string, error) { return buildHelpCard("en") }},
		{"help_detail", func() (string, error) { return buildHelpDetailCard(helpCatDomain, "en") }},
		{"lang", func() (string, error) { return buildLangCard("en") }},
		{"broadcast_confirm", func() (string, error) { return buildBroadcastConfirmCard("bc-1", "hello", "en") }},
		{"unknown_command", func() (string, error) { return buildUnknownCommandCard("en") }},
	}
	cards := make([]namedCard, 0, len(builders))
	for _, bld := range builders {
		s, err := bld.fn()
		if err != nil {
			t.Fatalf("%s: %v", bld.name, err)
		}
		cards = append(cards, namedCard{bld.name, s})
	}
	return cards
}

// TestAllCardsAreValidSchema20 asserts every builder produces valid JSON with
// schema "2.0" and a body.elements array — the minimal Card 2.0 contract shared
// by all menu / confirm / form cards.
func TestAllCardsAreValidSchema20(t *testing.T) {
	for _, c := range allBuilderCards(t) {
		t.Run(c.name, func(t *testing.T) {
			root := mustCardMap(t, c.json)
			if got := strField(t, root, "schema"); got != "2.0" {
				t.Errorf("%s schema = %q, want 2.0", c.name, got)
			}
			body := childMap(t, root, "body")
			if _, ok := body["elements"].([]any); !ok {
				t.Errorf("%s body.elements is not an array", c.name)
			}
		})
	}
}

// identityKey reports whether a JSON key looks like an identity a card must never
// carry. Two families are forbidden for the same reason:
//
//   - USER identifiers (requirement 17.2): the operator is derived server-side
//     from the trusted event sender, never from a client-visible value;
//   - APP identifiers (requirements 6.2, 9.2, 10.1, 12.7): the App an operation
//     belongs to is decided by the connection that delivered the event, so an
//     App_ID in a card value would be an attribution channel that must not exist
//     — a forged value could otherwise move an operation to another App.
func identityKey(k string) bool {
	switch strings.ToLower(k) {
	case "open_id", "openid", "user_id", "userid", "user", "uid",
		"operator", "operator_id", "sender", "sender_id", "union_id", "tenant_key":
		return true
	case "app_id", "appid", "app", "lark_app_id":
		return true
	}
	return false
}

// assertNoIdentityKeys walks a decoded JSON value and fails if any object key is
// an identity key.
func assertNoIdentityKeys(t *testing.T, card string, v any) {
	t.Helper()
	switch val := v.(type) {
	case map[string]any:
		for k, child := range val {
			if identityKey(k) {
				t.Errorf("card %q embeds a forbidden identity key %q", card, k)
			}
			assertNoIdentityKeys(t, card, child)
		}
	case []any:
		for _, child := range val {
			assertNoIdentityKeys(t, card, child)
		}
	}
}

// TestCardValuesCarryNoUserIdentifier verifies that NO card — anywhere in its
// structure, including every button/form callback value — embeds a user OR an App
// identifier (requirements 17.2, 9.2, 10.1). This locks the invariant that both
// attributions are server-side: the user comes from the trusted event operator and
// the App from the connection that delivered the event, never from a
// client-supplied value.
func TestCardValuesCarryNoUserIdentifier(t *testing.T) {
	for _, c := range allBuilderCards(t) {
		assertNoIdentityKeys(t, c.name, mustCardMap(t, c.json))
	}
}

// TestCardsCarryNoAppIdentifierValue is the value-side half of the App-attribution
// red line: beyond forbidding App_ID-looking KEYS (above), no configured App_ID,
// App name or Lark_App_ID may appear anywhere in a rendered card — not in a
// callback value and not in visible text (requirements 10.2, 13.2). A card that
// named its App would let a client echo it back, and a card that named ANOTHER App
// would leak the deployment's tenancy.
func TestCardsCarryNoAppIdentifierValue(t *testing.T) {
	// The identities of the harness Apps; none of them may occur in any card.
	forbidden := []string{testAppAID, testAppBID, testLarkAppIDA, testLarkAppIDB}
	for _, c := range allBuilderCards(t) {
		for _, id := range forbidden {
			if strings.Contains(c.json, id) {
				t.Errorf("card %q embeds the App identity %q: %s", c.name, id, c.json)
			}
		}
	}
}
