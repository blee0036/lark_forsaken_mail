package io

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"

	"lark-forsaken-mail/internal/config"
)

// This file owns the App_Registry: the single place from which mail delivery and
// broadcasting obtain a per-App Sender / Uploader (requirements 8.3, 8.6, 11.1,
// 11.2). It deliberately lives in internal/io rather than internal/lark
// (decision D3): internal/lark already depends on internal/io, so putting the
// registry on the lark side would force io to import lark and create an
// io <-> lark import cycle. Everything the registry needs — config.App, Sender,
// Uploader — is visible from here.

// Uploader abstracts HTML upload (previously the IO.UploadHTMLFunc field). It is
// an interface so the registry can hold one independent instance per App
// (requirements 11.1, 11.2); an App without an upload endpoint configured simply
// has a nil Uploader (requirements 8.6, 11.3).
type Uploader interface {
	// UploadHTML uploads html and returns the stored uuid. The context carries
	// the caller's deadline / cancellation.
	UploadHTML(ctx context.Context, html string) (uuid string, err error)
}

// AppRuntime is one App's complete set of io-layer dependencies.
type AppRuntime struct {
	// App is the immutable per-App configuration snapshot (mail_domain /
	// default_mail_domain / upload_url / platform endpoints ...). It is a value,
	// so sharing it across goroutines needs no locking (decision D2).
	App config.App

	// Sender is this App's own outbound sender (requirements 8.3, 10.5). It is
	// never nil in a registered runtime — Register rejects a nil Sender so that
	// "registered" structurally implies "deliverable".
	Sender Sender

	// Uploader is nil when this App has no upload endpoint configured; callers
	// then omit the "view in browser" affordance (requirements 8.6, 11.3).
	Uploader Uploader
}

// AppRegistry indexes runtimes by App_ID. Writes happen only during startup
// (strictly before the SMTP listener accepts anything, requirements 9.5, 11.1);
// afterwards it is read-only. The RWMutex exists solely so the startup-time
// writes and the post-readiness reads are race-free under -race as well.
//
// Get returning found == false is the requirement 8.8 / 10.11 case ("no Sender
// registered for this App_ID"): callers must skip that group and log an error,
// never fall back to another App's Sender.
type AppRegistry struct {
	mu   sync.RWMutex
	byID map[string]*AppRuntime
	ids  []string // ascending byte order
}

// NewAppRegistry returns an empty registry ready for startup-time registration.
func NewAppRegistry() *AppRegistry {
	return &AppRegistry{byID: make(map[string]*AppRuntime)}
}

// Register adds one App's runtime. It fails — and therefore aborts startup — on a
// duplicate App_ID or a nil Sender. The App_ID shape is re-checked through
// config.ValidAppID, the single shape judge (requirement 2.1), for the same
// defensive reason db.requireAppID does it: the configuration pipeline is the
// primary gate, and this second check makes it impossible for a malformed (or
// empty) App_ID to ever become a routing key.
//
// Every refusal writes exactly one ERROR line, `io: ERROR <tag> register app
// failed reason=<reason>`, immediately before it returns, so the App_Registry
// is no longer a component whose failures leave no attributable log line
// (requirements 2.11, 14.1). The returned errors are unchanged, and a
// successful registration writes nothing (requirement 3.21). Get logs nothing
// either: its only failure, a miss, is reported by the caller, which knows what
// the miss costs (internal/io/handle.go reason=no_sender_registered).
func (r *AppRegistry) Register(rt *AppRuntime) error {
	if rt == nil {
		// No App_ID exists on this path, so requirement 14.1 ("every log line in
		// a context with a determined App_ID") does not apply: there is nothing
		// to attribute the line to, and it carries no app key at all.
		log.Print("io: ERROR register app failed reason=nil_runtime")
		return errors.New("io: register app: nil runtime")
	}
	if !config.ValidAppID(rt.App.ID) {
		// Not rt.App.LogTag(): LogTag() writes app=<ID> bare — its delimiter
		// covers the app_name value only (requirement 3.15) — which is sound for
		// an ID that passed ValidAppID and unsound for this one. "" and blank IDs
		// would parse back as app="", a space would truncate the value, and "\n"
		// or "\r\n" would split the entry into two lines, the second without any
		// app key. invalidAppLogTag quotes the rejected ID on this line only.
		log.Printf("io: ERROR %s register app failed reason=invalid_app_id", invalidAppLogTag(rt.App))
		return fmt.Errorf("io: register app: invalid app_id: %q", rt.App.ID)
	}
	if rt.Sender == nil {
		log.Printf("io: ERROR %s register app failed reason=nil_sender", rt.App.LogTag())
		return fmt.Errorf("io: register app %q: nil sender", rt.App.ID)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.byID[rt.App.ID]; dup {
		log.Printf("io: ERROR %s register app failed reason=duplicate_app_id", rt.App.LogTag())
		return fmt.Errorf("io: register app %q: duplicate app_id", rt.App.ID)
	}
	r.byID[rt.App.ID] = rt
	r.ids = append(r.ids, rt.App.ID)
	// Registration count equals the App count (small, and startup-only), so a
	// re-sort per insert keeps ids ascending at negligible cost.
	sort.Strings(r.ids)
	return nil
}

// invalidAppLogTag is the log identity of a runtime whose App_ID failed
// config.ValidAppID, and only Register's invalid_app_id line uses it. Nothing is
// known about the bytes of a rejected ID — it may be empty, blank, contain a
// newline, a '"' or non-ASCII — so its app value is always rendered with
// strconv.Quote: the entry stays one line and ParseLogFields reads the ID back
// byte for byte (the precedent is appDraft.logTag in internal/config, which
// quotes a draft's missing id the same way).
//
// Everything after the app value is LogTag()'s own output, so app_name keeps
// the one rendering LogTag() gives it. LogTag() itself is not changed: every
// valid App_ID is still written as app=<ID> bare (requirement 3.15).
func invalidAppLogTag(app config.App) string {
	return "app=" + strconv.Quote(app.ID) + strings.TrimPrefix(app.LogTag(), "app="+app.ID)
}

// Get returns the runtime for appID and whether it was found. Comparison is plain
// byte equality — no case folding, no trimming (requirement 4.14, invariant I8).
func (r *AppRegistry) Get(appID string) (*AppRuntime, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rt, ok := r.byID[appID]
	return rt, ok
}

// IDs returns the registered App_IDs in ascending byte order. The result is a
// copy, so a caller sorting or appending to it cannot disturb the registry.
func (r *AppRegistry) IDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.ids) == 0 {
		return nil
	}
	out := make([]string, len(r.ids))
	copy(out, r.ids)
	return out
}
