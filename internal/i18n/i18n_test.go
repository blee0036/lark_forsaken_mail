package i18n

import (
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
