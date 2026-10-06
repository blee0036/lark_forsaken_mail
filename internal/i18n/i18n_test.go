package i18n

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// TestT_LanguageSelection verifies the language family selection: Chinese-family
// locales (including zh-Hans / zh_CN / uppercase / padded) resolve to ZH, and
// everything else resolves to EN (requirement 9.5, zh-prefix handling).
func TestT_LanguageSelection(t *testing.T) {
	// welcome_back has distinct EN and ZH strings, so the returned value
	// unambiguously identifies which language was chosen.
	want := texts["welcome_back"]

	tests := []struct {
		name string
		lang string
		want string
	}{
		{"exact zh", "zh", want.ZH},
		{"zh-Hans", "zh-Hans", want.ZH},
		{"zh-Hant", "zh-Hant", want.ZH},
		{"zh_CN underscore", "zh_CN", want.ZH},
		{"zh-TW", "zh-TW", want.ZH},
		{"uppercase ZH", "ZH", want.ZH},
		{"uppercase ZH-HANS", "ZH-HANS", want.ZH},
		{"padded zh", "  zh  ", want.ZH},

		{"exact en", "en", want.EN},
		{"en-US", "en-US", want.EN},
		{"french falls to en", "fr", want.EN},
		{"empty falls to en", "", want.EN},
		{"unknown word falls to en", "english", want.EN},
		{"zho is not zh family", "zho", want.EN},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := T("welcome_back", tt.lang); got != tt.want {
				t.Errorf("T(welcome_back, %q) = %q, want %q", tt.lang, got, tt.want)
			}
		})
	}
}

// TestT_UnknownKeyReturnsEmpty verifies that a key absent from the catalog
// returns "" for any language (requirement 9.5).
func TestT_UnknownKeyReturnsEmpty(t *testing.T) {
	for _, lang := range []string{"zh", "en", "fr", ""} {
		if got := T("__definitely_missing_key__", lang); got != "" {
			t.Errorf("T(missing, %q) = %q, want empty string", lang, got)
		}
	}
}

// TestT_FallbackToEnglishWhenTargetEmpty verifies that when a key exists but the
// requested language's string is empty, the lookup falls back to English
// (requirement 9.5). English is both the default and the fallback language, so a
// key whose EN is empty returns "" even for an EN request.
func TestT_FallbackToEnglishWhenTargetEmpty(t *testing.T) {
	const enOnlyKey = "__test_en_only__"
	const zhOnlyKey = "__test_zh_only__"
	texts[enOnlyKey] = LangTexts{EN: "english-only", ZH: ""}
	texts[zhOnlyKey] = LangTexts{EN: "", ZH: "仅中文"}
	defer func() {
		delete(texts, enOnlyKey)
		delete(texts, zhOnlyKey)
	}()

	// zh requested but ZH empty -> fall back to EN.
	if got := T(enOnlyKey, "zh"); got != "english-only" {
		t.Errorf("T(enOnly, zh) = %q, want fallback to English %q", got, "english-only")
	}
	// A zh-family variant also falls back.
	if got := T(enOnlyKey, "zh-Hans"); got != "english-only" {
		t.Errorf("T(enOnly, zh-Hans) = %q, want fallback to English %q", got, "english-only")
	}
	// zh requested and ZH present -> ZH is used.
	if got := T(zhOnlyKey, "zh"); got != "仅中文" {
		t.Errorf("T(zhOnly, zh) = %q, want %q", got, "仅中文")
	}
	// English is the fallback target itself: an empty EN yields "".
	if got := T(zhOnlyKey, "en"); got != "" {
		t.Errorf("T(zhOnly, en) = %q, want empty string (English is the fallback)", got)
	}
}

// TestTf verifies parameter formatting for templated entries and the missing-key
// short-circuit (no fmt noise for unknown keys).
func TestTf(t *testing.T) {
	// toast_bound carries three %s verbs (bound domain, MX target, example domain).
	boundEN := Tf("toast_bound", "en", "a.com", "mx.example", "a.com")
	for _, sub := range []string{"a.com", "mx.example"} {
		if !strings.Contains(boundEN, sub) {
			t.Errorf("Tf(toast_bound, en) = %q, expected to contain %q", boundEN, sub)
		}
	}
	if strings.Contains(boundEN, "%s") {
		t.Errorf("Tf(toast_bound, en) = %q, still contains an unfilled verb", boundEN)
	}

	// toast_bound_default is the Quick Start variant: two %s verbs (bound domain,
	// example domain) and — because the default domain's DNS belongs to the
	// service operator, not the user — it must NEVER instruct the user to add an
	// MX record.
	for _, lang := range []string{"en", "zh"} {
		got := Tf("toast_bound_default", lang, "rand.example.com", "rand.example.com")
		if !strings.Contains(got, "rand.example.com") {
			t.Errorf("Tf(toast_bound_default, %s) = %q, expected the bound domain", lang, got)
		}
		if strings.Contains(got, "%s") {
			t.Errorf("Tf(toast_bound_default, %s) = %q, still contains an unfilled verb", lang, got)
		}
		if strings.Contains(strings.ToUpper(got), "MX") {
			t.Errorf("Tf(toast_bound_default, %s) = %q, must not mention MX records for a default-allocated domain", lang, got)
		}
	}

	// broadcast_done carries two %d verbs (sent, failed).
	doneZH := Tf("broadcast_done", "zh", 3, 1)
	for _, sub := range []string{"3", "1"} {
		if !strings.Contains(doneZH, sub) {
			t.Errorf("Tf(broadcast_done, zh) = %q, expected to contain %q", doneZH, sub)
		}
	}

	// Missing key -> "" without invoking fmt.Sprintf (no "%!(EXTRA ...)").
	if got := Tf("__missing__", "en", "x"); got != "" {
		t.Errorf("Tf(missing) = %q, want empty string", got)
	}

	// A verb-less template with no args is returned unchanged.
	if got := Tf("btn_confirm", "en"); got != texts["btn_confirm"].EN {
		t.Errorf("Tf(btn_confirm, en) = %q, want %q", got, texts["btn_confirm"].EN)
	}
}

// TestHas verifies presence detection.
func TestHas(t *testing.T) {
	if !Has("welcome_new") {
		t.Error("Has(welcome_new) = false, want true")
	}
	if Has("__missing__") {
		t.Error("Has(__missing__) = true, want false")
	}
}

// TestCatalogComplete enforces requirement 9.1: every catalog entry must provide
// both an English and a Chinese string.
func TestCatalogComplete(t *testing.T) {
	for _, k := range AllKeys() {
		entry := texts[k]
		if strings.TrimSpace(entry.EN) == "" {
			t.Errorf("key %q has empty EN text", k)
		}
		if strings.TrimSpace(entry.ZH) == "" {
			t.Errorf("key %q has empty ZH text", k)
		}
	}
}

// TestNoTelegramWording verifies that the migration removed all Telegram-specific
// wording; interaction wording is Lark / menu-first.
func TestNoTelegramWording(t *testing.T) {
	for _, k := range AllKeys() {
		entry := texts[k]
		for _, v := range []string{entry.EN, entry.ZH} {
			if strings.Contains(strings.ToLower(v), "telegram") {
				t.Errorf("key %q contains Telegram wording: %q", k, v)
			}
		}
	}
}

// TestMenuKeysPresent checks that the bot-menu labels required by requirement
// 7.1 (quick start / my domains / block management / help / language) exist.
func TestMenuKeysPresent(t *testing.T) {
	for _, k := range []string{
		"menu_quick_start", "menu_my_domains", "menu_block_mgmt", "menu_help", "menu_lang",
	} {
		if !Has(k) {
			t.Errorf("required bot-menu key %q is missing", k)
		}
	}
}

// TestIsZh exercises the local zh-family detector directly.
func TestIsZh(t *testing.T) {
	zh := []string{"zh", "ZH", "zh-Hans", "zh-Hant", "zh_CN", "zh-TW", "  zh  "}
	notZh := []string{"", "en", "en-US", "fr", "english", "zho", "z"}
	for _, l := range zh {
		if !isZh(l) {
			t.Errorf("isZh(%q) = false, want true", l)
		}
	}
	for _, l := range notZh {
		if isZh(l) {
			t.Errorf("isZh(%q) = true, want false", l)
		}
	}
}

// ---------------------------------------------------------------------------
// Multi-app support keys (task 14.1) — requirements 10.6 / 10.17
// ---------------------------------------------------------------------------

// verbRe matches a single fmt verb, tolerating flags / width / precision
// between the '%' and the verb letter. "%%" (an escaped percent) also matches
// and is filtered out by fmtVerbs.
var verbRe = regexp.MustCompile(`%[-#+ 0-9.*']*[a-zA-Z%]`)

// fmtVerbs returns the fmt verbs of a template in order, normalized to their
// verb letter (e.g. "a `%s` — %d/%d" -> ["%s", "%d", "%d"]). Escaped "%%" is
// not a verb and is skipped. It is used to compare the placeholder shape of the
// EN and ZH sides of a catalog entry.
func fmtVerbs(s string) []string {
	out := []string{}
	for _, m := range verbRe.FindAllString(s, -1) {
		if m == "%%" {
			continue
		}
		out = append(out, "%"+m[len(m)-1:])
	}
	return out
}

// argsForVerbs builds one distinguishable argument per verb so a rendered
// template can be checked for leftover / surplus verbs.
func argsForVerbs(verbs []string) []any {
	args := make([]any, 0, len(verbs))
	for i, v := range verbs {
		if v == "%d" {
			args = append(args, i+1)
			continue
		}
		args = append(args, fmt.Sprintf("arg%d", i))
	}
	return args
}

// multiAppKeys is the authoritative shape of the keys added or renamed for
// multi-app support (task 14.1): the key plus the exact ordered verb list that
// BOTH languages must carry.
//
// Note on broadcast_replay: it carries FIVE verbs — request_id, status, then
// the three counts — because requirement 10.9 requires the idempotent-replay
// receipt to identify the request as well as report its state.
var multiAppKeys = []struct {
	key   string
	verbs []string
}{
	// Broadcast authorization vs. configuration rejections (req 10.2 / 10.6).
	{"broadcast_forbidden", nil},
	{"broadcast_no_admin", nil},
	// Per-app capacity / availability rejections (req 10.7 / 10.11).
	{"broadcast_too_many_pending", nil},
	{"broadcast_app_unavailable", nil},
	// Quick Start default-domain allocation exhausted (req 6.12).
	{"domain_default_unavailable", nil},
	// Confirm / cancel racing an in-flight confirm.
	{"broadcast_cancel_in_progress", nil},
	{"broadcast_confirm_in_progress", nil},
	// Idempotent-replay receipt: request_id, status, total, sent, failed.
	{"broadcast_replay", []string{"%s", "%s", "%d", "%d", "%d"}},
	// Terminal notifications: request_id, total, sent, failed (req 10.16, 10.9).
	{"broadcast_terminal_done", []string{"%s", "%d", "%d", "%d"}},
	{"broadcast_terminal_failed", []string{"%s", "%d", "%d", "%d"}},
	{"broadcast_terminal_interrupted", []string{"%s", "%d", "%d", "%d"}},
}

// TestMultiAppKeysBilingual verifies that every multi-app key exists and
// resolves to a non-empty string in both en and zh — no key may rely on the
// English fallback (requirement 10.6 needs its own wording in both languages).
func TestMultiAppKeysBilingual(t *testing.T) {
	for _, tc := range multiAppKeys {
		t.Run(tc.key, func(t *testing.T) {
			if !Has(tc.key) {
				t.Fatalf("key %q is missing from the catalog", tc.key)
			}
			entry := texts[tc.key]
			if strings.TrimSpace(entry.EN) == "" {
				t.Errorf("key %q has empty EN text", tc.key)
			}
			if strings.TrimSpace(entry.ZH) == "" {
				t.Errorf("key %q has empty ZH text", tc.key)
			}
			// T must return each language's own string, not a fallback.
			if got := T(tc.key, "en"); got != entry.EN {
				t.Errorf("T(%q, en) = %q, want %q", tc.key, got, entry.EN)
			}
			if got := T(tc.key, "zh"); got != entry.ZH {
				t.Errorf("T(%q, zh) = %q, want %q", tc.key, got, entry.ZH)
			}
			if entry.EN == entry.ZH {
				t.Errorf("key %q has identical EN and ZH text %q, expected a translated Chinese string", tc.key, entry.EN)
			}
		})
	}
}

// TestMultiAppKeysVerbShape verifies that each multi-app key carries exactly the
// documented verbs, in the same order, in BOTH languages — so a single Tf call
// site can format either language with one argument list — and that formatting
// with that argument list leaves no unfilled verb and no fmt error marker.
func TestMultiAppKeysVerbShape(t *testing.T) {
	for _, tc := range multiAppKeys {
		t.Run(tc.key, func(t *testing.T) {
			entry := texts[tc.key]
			want := tc.verbs
			if want == nil {
				want = []string{}
			}

			enVerbs := fmtVerbs(entry.EN)
			zhVerbs := fmtVerbs(entry.ZH)
			if !equalStrings(enVerbs, want) {
				t.Errorf("key %q EN verbs = %v, want %v (text %q)", tc.key, enVerbs, want, entry.EN)
			}
			if !equalStrings(zhVerbs, want) {
				t.Errorf("key %q ZH verbs = %v, want %v (text %q)", tc.key, zhVerbs, want, entry.ZH)
			}

			args := argsForVerbs(want)
			for _, lang := range []string{"en", "zh"} {
				got := Tf(tc.key, lang, args...)
				if got == "" {
					t.Fatalf("Tf(%q, %s) = empty", tc.key, lang)
				}
				if left := fmtVerbs(got); len(left) != 0 {
					t.Errorf("Tf(%q, %s) = %q, still contains unfilled verbs %v", tc.key, lang, got, left)
				}
				if strings.Contains(got, "%!") {
					t.Errorf("Tf(%q, %s) = %q, contains a fmt error marker (argument count mismatch)", tc.key, lang, got)
				}
			}
		})
	}
}

// TestBroadcastNoAdminDistinctFromForbidden enforces requirement 10.17: the
// "this app has no administrator configured" rejection (req 10.6) and the "you
// are not the administrator" rejection (req 10.2) must be distinguishable on the
// user side, in each language.
func TestBroadcastNoAdminDistinctFromForbidden(t *testing.T) {
	noAdmin := texts["broadcast_no_admin"]
	forbidden := texts["broadcast_forbidden"]

	if noAdmin.EN == forbidden.EN {
		t.Errorf("broadcast_no_admin and broadcast_forbidden share the same EN text %q; requirement 10.17 needs them distinguishable", noAdmin.EN)
	}
	if noAdmin.ZH == forbidden.ZH {
		t.Errorf("broadcast_no_admin and broadcast_forbidden share the same ZH text %q; requirement 10.17 needs them distinguishable", noAdmin.ZH)
	}
	// Same through the public lookup, for every language family.
	for _, lang := range []string{"en", "zh", "zh-Hans", "fr", ""} {
		if T("broadcast_no_admin", lang) == T("broadcast_forbidden", lang) {
			t.Errorf("T(broadcast_no_admin, %q) == T(broadcast_forbidden, %q); the two rejection reasons must differ", lang, lang)
		}
	}

	// The renamed key replaced the old one outright: no stale alias survives.
	if Has("broadcast_not_admin") {
		t.Error("stale key broadcast_not_admin is still in the catalog; it was renamed to broadcast_forbidden")
	}
}

// TestMultiAppKeysDoNotLeakAppIdentity verifies that no multi-app message text
// exposes app-scoped identifiers. Per-app diagnostics (App_ID, admin_open_id,
// pending counts) belong in logs; a user-facing receipt must not hint that other
// apps exist (requirements 10.2, 10.9).
func TestMultiAppKeysDoNotLeakAppIdentity(t *testing.T) {
	forbidden := []string{"app=", "app_id", "open_id", "ou_"}
	for _, tc := range multiAppKeys {
		t.Run(tc.key, func(t *testing.T) {
			entry := texts[tc.key]
			for _, v := range []string{entry.EN, entry.ZH} {
				lower := strings.ToLower(v)
				for _, bad := range forbidden {
					if strings.Contains(lower, bad) {
						t.Errorf("key %q leaks app-scoped identifier %q in %q", tc.key, bad, v)
					}
				}
			}
		})
	}
}

// TestBroadcastReceiptArgOrder pins the argument ORDER of the receipts that
// carry a request_id plus counts (requirements 10.9, 10.16): one Tf argument
// list must render correctly in both languages. Distinct, non-overlapping
// numbers make the positional check unambiguous.
func TestBroadcastReceiptArgOrder(t *testing.T) {
	const (
		reqID  = "req-abc-123"
		status = "running"
		total  = 97
		sent   = 61
		failed = 25
	)

	for _, lang := range []string{"en", "zh"} {
		// Replay receipt: request_id, status, total, sent, failed.
		got := Tf("broadcast_replay", lang, reqID, status, total, sent, failed)
		assertOrder(t, "broadcast_replay", lang, got, reqID, status, "97", "61", "25")

		// Terminal notifications: request_id, total, sent, failed.
		for _, key := range []string{
			"broadcast_terminal_done",
			"broadcast_terminal_failed",
			"broadcast_terminal_interrupted",
		} {
			got := Tf(key, lang, reqID, total, sent, failed)
			assertOrder(t, key, lang, got, reqID, "97", "61", "25")
		}
	}
}

// assertOrder checks that each substring appears in got, in the given order.
func assertOrder(t *testing.T, key, lang, got string, subs ...string) {
	t.Helper()
	prev := -1
	for _, sub := range subs {
		idx := strings.Index(got, sub)
		if idx < 0 {
			t.Errorf("Tf(%s, %s) = %q, missing %q", key, lang, got, sub)
			return
		}
		if idx <= prev {
			t.Errorf("Tf(%s, %s) = %q, %q appears out of order (expected order %v)", key, lang, got, sub, subs)
			return
		}
		prev = idx
	}
}

// equalStrings reports whether two string slices are element-wise equal.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
