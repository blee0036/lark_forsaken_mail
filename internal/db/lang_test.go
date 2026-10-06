package db

import (
	"context"
	"math/rand"
	"testing"
)

// getLang is a small assertion helper that fetches a User_Key's stored language
// and checks the (lang, source, found) triple against expectations. The lookup is
// keyed on (appID, larkID), never on larkID alone (requirements 4.8, 12.4).
func getLang(t *testing.T, d *DB, appID, larkID, wantLang, wantSource string, wantFound bool) {
	t.Helper()
	lang, source, found, err := d.GetUserLang(context.Background(), appID, larkID)
	if err != nil {
		t.Fatalf("GetUserLang(%q,%q): %v", appID, larkID, err)
	}
	if found != wantFound {
		t.Fatalf("GetUserLang(%q,%q) found = %v, want %v", appID, larkID, found, wantFound)
	}
	if lang != wantLang || source != wantSource {
		t.Fatalf("GetUserLang(%q,%q) = (%q,%q), want (%q,%q)", appID, larkID, lang, source, wantLang, wantSource)
	}
}

// TestSetUserLangAutoThenGet: an auto preference is stored and read back.
func TestSetUserLangAutoThenGet(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_auto"

	if err := d.SetUserLang(ctx, appA, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto: %v", err)
	}
	getLang(t, d, appA, larkID, "en", LangSourceAuto, true)
}

// TestSetUserLangManualThenGet: a manual preference is stored and read back.
func TestSetUserLangManualThenGet(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_manual"

	if err := d.SetUserLang(ctx, appA, larkID, "zh", LangSourceManual); err != nil {
		t.Fatalf("SetUserLang manual: %v", err)
	}
	getLang(t, d, appA, larkID, "zh", LangSourceManual, true)
}

// TestSetUserLangAutoThenManual: manual overrides a prior auto preference
// (requirement 9.4).
func TestSetUserLangAutoThenManual(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_auto_then_manual"

	if err := d.SetUserLang(ctx, appA, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto: %v", err)
	}
	if err := d.SetUserLang(ctx, appA, larkID, "zh", LangSourceManual); err != nil {
		t.Fatalf("SetUserLang manual: %v", err)
	}
	getLang(t, d, appA, larkID, "zh", LangSourceManual, true)
}

// TestSetUserLangManualThenAuto is the key requirement 9.4 test: once a manual
// preference exists, a later auto write must NOT clobber it.
func TestSetUserLangManualThenAuto(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_manual_then_auto"

	if err := d.SetUserLang(ctx, appA, larkID, "zh", LangSourceManual); err != nil {
		t.Fatalf("SetUserLang manual: %v", err)
	}
	// Auto attempts to switch to English; it must be a silent no-op.
	if err := d.SetUserLang(ctx, appA, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto (must not error): %v", err)
	}
	getLang(t, d, appA, larkID, "zh", LangSourceManual, true)
}

// TestSetUserLangAutoThenAuto: auto may update a prior auto preference; the
// latest auto write wins.
func TestSetUserLangAutoThenAuto(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_auto_then_auto"

	if err := d.SetUserLang(ctx, appA, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto #1: %v", err)
	}
	if err := d.SetUserLang(ctx, appA, larkID, "zh", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang auto #2: %v", err)
	}
	getLang(t, d, appA, larkID, "zh", LangSourceAuto, true)
}

// TestGetUserLangUnknownUser: an unknown user reports found=false, no error, and
// empty values.
func TestGetUserLangUnknownUser(t *testing.T) {
	d := newTestDB(t)
	getLang(t, d, appA, "ou_missing", "", "", false)
}

// TestUserLangIsPerAppIndependent is the cross-App isolation case for
// requirements 4.5, 4.7 and 4.10: the same open_id present under two App_IDs
// keeps two independent preferences with independent sources. Neither the value
// nor the override rule of one App may be observed or disturbed by the other.
func TestUserLangIsPerAppIndependent(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_shared_open_id"

	// appA: a manual choice. appB: nothing yet — the manual row of appA must not
	// make appB's user look configured.
	if err := d.SetUserLang(ctx, appA, larkID, "zh", LangSourceManual); err != nil {
		t.Fatalf("SetUserLang appA manual: %v", err)
	}
	getLang(t, d, appB, larkID, "", "", false)

	// An auto write under appB creates appB's own row and leaves appA's manual
	// preference alone.
	if err := d.SetUserLang(ctx, appB, larkID, "en", LangSourceAuto); err != nil {
		t.Fatalf("SetUserLang appB auto: %v", err)
	}
	getLang(t, d, appB, larkID, "en", LangSourceAuto, true)
	getLang(t, d, appA, larkID, "zh", LangSourceManual, true)

	// A manual write under appB overrides only appB's own auto value.
	if err := d.SetUserLang(ctx, appB, larkID, "en", LangSourceManual); err != nil {
		t.Fatalf("SetUserLang appB manual: %v", err)
	}
	getLang(t, d, appB, larkID, "en", LangSourceManual, true)
	getLang(t, d, appA, larkID, "zh", LangSourceManual, true)

	if n := countRows(t, d, "user_settings"); n != 2 {
		t.Errorf("user_settings rows = %d, want 2 (one per App for the same open_id)", n)
	}
}

// TestSetUserLangUnknownSource: an unrecognized source is rejected and nothing
// is written.
func TestSetUserLangUnknownSource(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	const larkID = "ou_bad_source"

	if err := d.SetUserLang(ctx, appA, larkID, "en", "guess"); err == nil {
		t.Fatal("SetUserLang with unknown source: want error, got nil")
	}
	if err := d.SetUserLang(ctx, appA, larkID, "en", ""); err == nil {
		t.Fatal("SetUserLang with empty source: want error, got nil")
	}
	// The rejected writes must not have created a row.
	getLang(t, d, appA, larkID, "", "", false)
	if n := countRows(t, d, "user_settings"); n != 0 {
		t.Errorf("user_settings rows = %d after rejected writes, want 0", n)
	}
}

// TestSetUserLangManualOverridesAutoProperty is a randomized property check of
// the core override invariant (requirements 9.3, 9.4): across an arbitrary
// sequence of auto/manual writes, the stored preference equals the value of the
// most recent manual write if one ever occurred, and otherwise equals the most
// recent auto write. In particular, no auto write ever displaces a manual one.
//
// The sequence is interleaved across two Apps for the SAME open_id, so the
// invariant is checked per (App_ID, open_id): a write under one App must never
// influence the other App's stored value or source (requirements 4.10, 12.4).
func TestSetUserLangManualOverridesAutoProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	langs := []string{"en", "zh"}
	apps := []string{appA, appB}

	for iter := 0; iter < 200; iter++ {
		d := newTestDB(t)
		ctx := context.Background()
		const larkID = "ou_prop"

		// Model the expected winner per App as we apply a random write sequence.
		type state struct {
			lang, source string
			haveManual   bool
			wrote        bool
		}
		model := map[string]*state{appA: {}, appB: {}}

		steps := 1 + rng.Intn(8)
		for s := 0; s < steps; s++ {
			appID := apps[rng.Intn(len(apps))]
			lang := langs[rng.Intn(len(langs))]
			manual := rng.Intn(2) == 0
			source := LangSourceAuto
			if manual {
				source = LangSourceManual
			}

			if err := d.SetUserLang(ctx, appID, larkID, lang, source); err != nil {
				t.Fatalf("iter %d step %d: SetUserLang(%q,%q,%q): %v", iter, s, appID, lang, source, err)
			}

			// Update the reference model of that App only: manual always wins;
			// auto only wins when no manual preference has been set yet.
			m := model[appID]
			m.wrote = true
			if manual {
				m.lang, m.source = lang, LangSourceManual
				m.haveManual = true
			} else if !m.haveManual {
				m.lang, m.source = lang, LangSourceAuto
			}
		}

		for _, appID := range apps {
			m := model[appID]
			getLang(t, d, appID, larkID, m.lang, m.source, m.wrote)
		}
		_ = d.Close()
	}
}
