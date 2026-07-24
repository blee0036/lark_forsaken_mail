package io

import "context"

// SetUserLang persists a user's language preference through the domain layer
// (requirements 9.3, 9.4). It is the channel layer's entry point for the
// "switch language" command (internal/lark commands.go) and the language-select
// card callback: the caller supplies the source vocabulary (db.LangSourceManual
// for an explicit user choice, db.LangSourceAuto for an inferred locale), and
// the override semantics — manual overrides anything, auto never clobbers a
// stored manual choice — are enforced in db.SetUserLang.
//
// It is a thin pass-through so the lark package never talks to the DB directly,
// keeping the UI decoupled from persistence (the same layering the domain / block
// operations follow). DB errors propagate unchanged so the channel layer can
// avoid showing a false success.
func (o *IO) SetUserLang(ctx context.Context, larkID, lang, source string) error {
	return o.db.SetUserLang(ctx, larkID, lang, source)
}

// GetUserLang returns a user's stored language preference together with its
// source and a found flag (requirements 9.2, 9.3). It is the channel layer's
// authoritative read for language resolution: a DB-stored preference wins, and
// distinguishing "has a stored preference" from "none" is what the event-locale
// auto-detection path needs to decide whether to persist an inferred locale
// without clobbering a manual choice. DB errors propagate.
func (o *IO) GetUserLang(ctx context.Context, larkID string) (lang string, source string, found bool, err error) {
	return o.db.GetUserLang(ctx, larkID)
}
