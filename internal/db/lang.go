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

// GetUserLang returns the stored language preference for larkID together with
// its source. found is false (with a nil error) when the user has no stored
// preference at all, which is an ordinary outcome the caller handles by falling
// back to an inferred locale or the configured default (requirements 9.2, 9.3).
//
// Returning both the source and the found flag lets callers implement the
// language-resolution policy: a DB-stored preference is authoritative
// (requirement 9.2), and distinguishing "has a stored preference" from "none"
// is what the auto-detection path (task 14) needs to decide whether to persist
// an inferred locale.
func (d *DB) GetUserLang(ctx context.Context, larkID string) (lang string, source string, found bool, err error) {
	err = d.db.QueryRowContext(ctx,
		`SELECT lang, lang_source FROM user_settings WHERE lark_id = ?`, larkID,
	).Scan(&lang, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("get user lang: %w", err)
	}
	return lang, source, true, nil
}

// SetUserLang upserts larkID's language preference with the given source
// (requirements 9.3, 9.4). The override semantics are enforced entirely in SQL:
//
//   - source == LangSourceManual: an unconditional upsert. A manual selection is
//     the user's explicit choice and always wins, overwriting any prior auto or
//     manual value (requirement 9.4).
//   - source == LangSourceAuto: a conditional upsert. It inserts when the user
//     has no row yet, but on conflict it updates only when the stored preference
//     is NOT manual, so an auto-detected locale never clobbers a manual choice
//     (requirements 9.3, 9.4). When a manual preference is present the ON
//     CONFLICT ... WHERE guard makes the update a silent no-op rather than an
//     error.
//
// Any other source value is rejected with an error as defense-in-depth: only
// the two known vocabularies may ever reach the lang_source column.
func (d *DB) SetUserLang(ctx context.Context, larkID, lang, source string) error {
	switch source {
	case LangSourceManual:
		// Unconditional upsert: manual overrides anything already stored.
		if _, err := d.db.ExecContext(ctx,
			`INSERT INTO user_settings (lark_id, lang, lang_source) VALUES (?, ?, ?)
			 ON CONFLICT(lark_id) DO UPDATE SET lang = excluded.lang, lang_source = excluded.lang_source`,
			larkID, lang, source,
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
			`INSERT INTO user_settings (lark_id, lang, lang_source) VALUES (?, ?, ?)
			 ON CONFLICT(lark_id) DO UPDATE SET lang = excluded.lang, lang_source = excluded.lang_source
			 WHERE user_settings.lang_source <> ?`,
			larkID, lang, source, LangSourceManual,
		); err != nil {
			return fmt.Errorf("set user lang (auto): %w", err)
		}
		return nil

	default:
		return fmt.Errorf("db: invalid lang source %q", source)
	}
}
