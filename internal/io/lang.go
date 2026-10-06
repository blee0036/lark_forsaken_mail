package io

import "context"

// SetUserLang persists the language preference of the User_Key (appID, larkID)
// through the domain layer (requirements 9.3, 9.4, 12.4). It is the channel
// layer's entry point for the "switch language" command (internal/lark
// commands.go) and the language-select card callback: the caller supplies the
// source vocabulary (db.LangSourceManual for an explicit user choice,
// db.LangSourceAuto for an inferred locale), and the override semantics — manual
// overrides anything, auto never clobbers a stored manual choice — are enforced
// in db.SetUserLang.
//
// appID must be the App_ID of the connection that received the event, never a
// value read from a card value, form_value or menu event_key (requirement 12.7).
// Because the write is keyed on the full User_Key, setting a language in one App
// leaves the language and the source marker of the same open_id under any other
// App_ID untouched (requirement 12.4).
//
// It is a thin pass-through so the lark package never talks to the DB directly,
// keeping the UI decoupled from persistence (the same layering the domain /
// block operations follow). Language preferences deliberately skip the cache
// layer used by the block lists: they are read at most once per interaction and
// a stale value would be user-visible, so correctness beats saving a query. DB
// errors propagate unchanged so the channel layer can avoid showing a false
// success.
func (o *IO) SetUserLang(ctx context.Context, appID, larkID, lang, source string) error {
	return o.db.SetUserLang(ctx, appID, larkID, lang, source)
}

// GetUserLang returns the stored language preference of the User_Key
// (appID, larkID) together with its source and a found flag (requirements 9.2,
// 9.3, 12.4). It is the channel layer's authoritative read for language
// resolution: a DB-stored preference wins, and distinguishing "has a stored
// preference" from "none" is what the event-locale auto-detection path needs to
// decide whether to persist an inferred locale without clobbering a manual
// choice.
//
// The read only ever sees the rows of this User_Key, so the same open_id present
// under two App_IDs resolves two independent languages and neither App can
// observe the other's value (requirements 4.7, 12.4). found == false with a nil
// error is the ordinary "no preference stored" outcome: callers fall back to the
// event locale or to Global_Config's default_lang and must not write a row for
// it (requirement 12.5). Like the write path this is an uncached pass-through;
// DB errors propagate.
func (o *IO) GetUserLang(ctx context.Context, appID, larkID string) (lang string, source string, found bool, err error) {
	return o.db.GetUserLang(ctx, appID, larkID)
}
