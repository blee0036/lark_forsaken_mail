package db

import (
	"context"
	"math/rand"
	"testing"
)

// getLang is a small assertion helper that fetches a user's stored language and
// checks the (lang, source, found) triple against expectations.
func getLang(t *testing.T, d *DB, larkID, wantLang, wantSource string, wantFound bool) {
	t.Helper()
	lang, source, found, err := d.GetUserLang(context.Background(), larkID)
	if err != nil {
		t.Fatalf("GetUserLang(%q): %v", larkID, err)
	}
	if found != wantFound {
		t.Fatalf("GetUserLang(%q) found = %v, want %v", larkID, found, wantFound)
	}
	if lang != wantLang || source != wantSource {
		t.Fatalf("GetUserLang(%q) = (%q,%q), want (%q,%q)", larkID, lang, source, wantLang, wantSource)
	}
}

// TestSetUserLangAutoThenGet: an auto preference is stored and read back.
func TestSetUserLangAutoThenGet(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_auto"

	if err := d.SetUserLang(ctx, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto: %v", err)
	}
	getLang(t, d, larkID, "en", LangSourceAuto, true)
}

// TestSetUserLangManualThenGet: a manual preference is stored and read back.
func TestSetUserLangManualThenGet(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_manual"

	if err := d.SetUserLang(ctx, larkID, "zh", LangSourceManual); err != nil {
		t.Fatalf("SetUserLang manual: %v", err)
	}
	getLang(t, d, larkID, "zh", LangSourceManual, true)
}

// TestSetUserLangAutoThenManual: manual overrides a prior auto preference
// (requirement 9.4).
func TestSetUserLangAutoThenManual(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_auto_then_manual"

	if err := d.SetUserLang(ctx, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto: %v", err)
	}
	if err := d.SetUserLang(ctx, larkID, "zh", LangSourceManual); err != nil {
		t.Fatalf("SetUserLang manual: %v", err)
	}
	getLang(t, d, larkID, "zh", LangSourceManual, true)
}

// TestSetUserLangManualThenAuto is the key requirement 9.4 test: once a manual
// preference exists, a later auto write must NOT clobber it.
func TestSetUserLangManualThenAuto(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_manual_then_auto"

	if err := d.SetUserLang(ctx, larkID, "zh", LangSourceManual); err != nil {
		t.Fatalf("SetUserLang manual: %v", err)
	}
	// Auto attempts to switch to English; it must be a silent no-op.
	if err := d.SetUserLang(ctx, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto (must not error): %v", err)
	}
	getLang(t, d, larkID, "zh", LangSourceManual, true)
}

// TestSetUserLangAutoThenAuto: auto may update a prior auto preference; the
// latest auto write wins.
func TestSetUserLangAutoThenAuto(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_auto_then_auto"

	if err := d.SetUserLang(ctx, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto #1: %v", err)
	}
	if err := d.SetUserLang(ctx, larkID, "zh", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto #2: %v", err)
	}
	getLang(t, d, larkID, "zh", LangSourceAuto, true)
}

// TestGetUserLangUnknownUser: an unknown user reports found=false, no error, and
// empty values.
func TestGetUserLangUnknownUser(t *testing.T) {
	d := newTestDB(t)
	getLang(t, d, "ou_missing", "", "", false)
}

// TestSetUserLangUnknownSource: an unrecognized source is rejected and nothing
// is written.
func TestSetUserLangUnknownSource(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_bad_source"

	if err := d.SetUserLang(ctx, larkID, "en", "guess"); err == nil {
		t.Fatal("SetUserLang with unknown source: want error, got nil")
	}
	if err := d.SetUserLang(ctx, larkID, "en", ""); err == nil {
		t.Fatal("SetUserLang with empty source: want error, got nil")
	}
	// The rejected writes must not have created a row.
	getLang(t, d, larkID, "", "", false)
	if n := countRows(t, d, "user_settings"); n != 0 {
		t.Errorf("user_settings rows = %d after rejected writes, want 0", n)
	}
}

// TestSetUserLangManualOverridesAutoProperty is a randomized property check of
// the core override invariant (requirements 9.3, 9.4): across an arbitrary
// sequence of auto/manual writes, the stored preference equals the value of the
// most recent manual write if one ever occurred, and otherwise equals the most
// recent auto write. In particular, no auto write ever displaces a manual one.
func TestSetUserLangManualOverridesAutoProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	langs := []string{"en", "zh"}

	for iter := 0; iter < 200; iter++ {
		d := newTestDB(t)
		ctx := context.Background()
		const larkID = "ou_prop"

		// Model the expected winner as we apply a random write sequence.
		var wantLang, wantSource string
		haveManual := false

		steps := 1 + rng.Intn(8)
		for s := 0; s < steps; s++ {
			lang := langs[rng.Intn(len(langs))]
			manual := rng.Intn(2) == 0
			source := LangSourceAuto
			if manual {
				source = LangSourceManual
			}

			if err := d.SetUserLang(ctx, larkID, lang, source); err != nil {
				t.Fatalf("iter %d step %d: SetUserLang(%q,%q): %v", iter, s, lang, source, err)
			}

			// Update the reference model: manual always wins; auto only wins
			// when no manual preference has been set yet.
			if manual {
				wantLang, wantSource = lang, LangSourceManual
				haveManual = true
			} else if !haveManual {
				wantLang, wantSource = lang, LangSourceAuto
			}
		}

		getLang(t, d, larkID, wantLang, wantSource, true)
		_ = d.Close()
	}
}
