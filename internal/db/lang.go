package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Language preference sources stored in user_settings.lang_source. The source
// records *how* a preference was chosen, which governs whether a later write is
// allowed to overwrite it:
//   - LangSourceManual: the user picked the language explicitly. It is
//     authoritative and only another manual choice may replace it (requirement
//     9.4).
//   - LangSourceAuto: the language was inferred from an event locale. It is a
//     best-effort default that a manual choice overrides and that must never
//     clobber an existing manual choice (requirements 9.3, 9.4).
const (
	LangSourceManual = "manual"
	LangSourceAuto   = "auto"
)

// GetUserLang returns the stored language preference for the User_Key
// (appID, larkID) together with its source. found is false (with a nil error)
// when that User_Key has no stored preference at all, which is an ordinary
// outcome the caller handles by falling back to an inferred locale or the
// configured default (requirements 9.2, 9.3, 12.5).
//
// The lookup is keyed on the full primary key (app_id, lark_id) — never on
// lark_id alone (requirements 4.8, 12.4) — so the same open_id present under two
// App_IDs reads two independent preferences and neither App can observe the
// other's value (requirement 4.7).
//
// Returning both the source and the found flag lets callers implement the
// language-resolution policy: a DB-stored preference is authoritative
// (requirement 9.2), and distinguishing "has a stored preference" from "none"
// is what the auto-detection path needs to decide whether to persist an
// inferred locale.
func (d *DB) GetUserLang(ctx context.Context, appID, larkID string) (lang string, source string, found bool, err error) {
	if err := requireAppID(appID); err != nil {
		return "", "", false, err
	}
	err = d.db.QueryRowContext(ctx,
		`SELECT lang, lang_source FROM user_settings WHERE app_id = ? AND lark_id = ?`,
		appID, larkID,
	).Scan(&lang, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("get user lang: %w", err)
	}
	return lang, source, true, nil
}

// SetUserLang upserts the language preference of the User_Key (appID, larkID)
// with the given source (requirements 9.3, 9.4). Both the inserted columns and
// the ON CONFLICT target carry app_id, so a write only ever touches the one row
// belonging to this App; the same open_id under another App_ID keeps its value
// and its source unchanged (requirements 4.10, 12.4).
//
// The override semantics are unchanged from the single-App version and remain
// enforced entirely in SQL:
//
//   - source == LangSourceManual: an unconditional upsert. A manual selection is
//     the user's explicit choice and always wins, overwriting any prior auto or
//     manual value (requirement 9.4).
//   - source == LangSourceAuto: a conditional upsert. It inserts when the
//     User_Key has no row yet, but on conflict it updates only when the stored
//     preference is NOT manual, so an auto-detected locale never clobbers a
//     manual choice (requirements 9.3, 9.4). When a manual preference is present
//     the ON CONFLICT ... WHERE guard makes the update a silent no-op rather
//     than an error.
//
// Any other source value is rejected with an error as defense-in-depth: only
// the two known vocabularies may ever reach the lang_source column. Both that
// check and the App_ID check run before any SQL, so a rejected call leaves the
// database untouched (requirement 4.11).
func (d *DB) SetUserLang(ctx context.Context, appID, larkID, lang, source string) error {
	if err := requireAppID(appID); err != nil {
		return err
	}
	switch source {
	case LangSourceManual:
		// Unconditional upsert: manual overrides anything already stored for
		// this User_Key.
		if _, err := d.db.ExecContext(ctx,
			`INSERT INTO user_settings (app_id, lark_id, lang, lang_source) VALUES (?, ?, ?, ?)
			 ON CONFLICT(app_id, lark_id) DO UPDATE SET lang = excluded.lang, lang_source = excluded.lang_source`,
			appID, larkID, lang, source,
		); err != nil {
			return fmt.Errorf("set user lang (manual): %w", err)
		}
		return nil

	case LangSourceAuto:
		// Conditional upsert: insert when absent, but only overwrite an existing
		// row when its source is not manual. The WHERE clause references the
		// current row (user_settings.*); when it is false the conflict is still
		// resolved (no error) but no columns change, preserving the manual
		// preference.
		if _, err := d.db.ExecContext(ctx,
			`INSERT INTO user_settings (app_id, lark_id, lang, lang_source) VALUES (?, ?, ?, ?)
			 ON CONFLICT(app_id, lark_id) DO UPDATE SET lang = excluded.lang, lang_source = excluded.lang_source
			 WHERE user_settings.lang_source <> ?`,
			appID, larkID, lang, source, LangSourceManual,
		); err != nil {
			return fmt.Errorf("set user lang (auto): %w", err)
		}
		return nil

	default:
		return fmt.Errorf("db: invalid lang source %q", source)
	}
}
