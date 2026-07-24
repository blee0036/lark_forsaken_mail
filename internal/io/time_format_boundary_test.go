package io

import (
	"testing"
	"time"
)

// TestFormatMailTime_OtherLanguagesUseUTC covers requirement 4.8's "others ->
// UTC+0" branch for languages beyond "en" (the existing tests only exercise
// "en"). Any non-zh language must render in UTC+0.
func TestFormatMailTime_OtherLanguagesUseUTC(t *testing.T) {
	dt := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	const want = "2024-06-15 12:00:00 +00:00"
	for _, lang := range []string{"en", "en-US", "ja", "ko", "fr", "de", "ru", "", "  ", "zho", "zha"} {
		if got := FormatMailTime(&dt, "", lang, time.Now()); got != want {
			t.Errorf("FormatMailTime(lang=%q) = %q, want %q (non-zh must be UTC+0)", lang, got, want)
		}
	}
}

// TestFormatMailTime_ConvertsFromNonUTCInputZone verifies the display is
// computed from the underlying instant (not the input's wall clock): a time
// carried in a +05:30 zone is converted to the user's timezone. The existing
// tests all feed UTC-based inputs, so this pins the "convert to user timezone"
// semantics (requirement 4.8).
func TestFormatMailTime_ConvertsFromNonUTCInputZone(t *testing.T) {
	// 12:00 at +05:30 is the same instant as 06:30 UTC / 14:30 at +08:00.
	ist := time.FixedZone("IST", 5*3600+30*60)
	dt := time.Date(2024, 6, 15, 12, 0, 0, 0, ist)

	if got, want := FormatMailTime(&dt, "", "zh", time.Now()), "2024-06-15 14:30:00 +08:00"; got != want {
		t.Errorf("FormatMailTime(zh, +05:30 input) = %q, want %q", got, want)
	}
	if got, want := FormatMailTime(&dt, "", "en", time.Now()), "2024-06-15 06:30:00 +00:00"; got != want {
		t.Errorf("FormatMailTime(en, +05:30 input) = %q, want %q", got, want)
	}
}

// TestFormatMailTime_UnparseableRawDatePreservedForAllLangs confirms requirement
// 4.8's fallback: when there is no parsed time, a non-empty raw date string is
// shown verbatim (no timezone math), regardless of user language.
func TestFormatMailTime_UnparseableRawDatePreservedForAllLangs(t *testing.T) {
	raw := "sometime last tuesday-ish"
	for _, lang := range []string{"zh", "zh-Hant", "en", "ja", ""} {
		if got := FormatMailTime(nil, raw, lang, time.Now()); got != raw {
			t.Errorf("FormatMailTime(nil, %q, lang=%q) = %q, want raw unchanged", raw, lang, got)
		}
	}
}
