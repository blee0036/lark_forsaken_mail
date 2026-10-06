package io

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"
)

// --- fixture identities ------------------------------------------------------
//
// The fixture configuration declares TWO Apps, which is what lets every helper in
// this package hand out one INDEPENDENT Sender / Uploader per App (requirements
// 11.1, 11.2) instead of a single process-wide instance. The two are deliberately
// asymmetric so both shapes of the per-App runtime are covered:
//
//   - appA has an upload endpoint (so its runtime carries a non-nil Uploader and
//     a usable upload_url base) and a broadcast administrator, which makes the
//     terminal-notification path reachable;
//   - appB has neither, so it exercises "no upload endpoint -> nil Uploader"
//     (requirements 8.6, 11.3) and "no administrator" (requirements 2.7, 10.6).
//
// appA sorts before appB in byte order — the ordering rule App_IDs use everywhere
// (requirement 4.14) — so the two constants double as the expected group order of
// a multi-App delivery.
const (
	appA = "app-a"
	appB = "app-b"
)

// adminA is appA's configured broadcast administrator open_id, i.e. the target of
// the ONE terminal notification a broadcast worker emits (requirement 10.16). It
// is deliberately distinct from every seeded recipient so a test can count
// broadcast fan-out sends and that notification separately (see ctrlSender).
const adminA = "ou_admin_a"

// uploadBaseA is appA's configured upload_url: the base of the browser-view link
// composed as "<upload_url>/mail/<uuid>" (requirements 11.5, 11.7).
const uploadBaseA = "https://view.example.com"

// userKey is a terse constructor for the (App_ID, open_id) pair every io-layer
// user-scoped path takes. A user is identified by the PAIR, never by open_id
// alone (requirement 4.9), so the same open_id under appA and appB is two
// unrelated users.
func userKey(appID, larkID string) Owner { return Owner{AppID: appID, LarkID: larkID} }

// newTestDB loads the two-App fixture config pointing at a fresh temp data dir,
// opens a DB against it and brings the schema up through the Migrator, mirroring
// the internal/db test setup. The explicit migration is not optional: db.New
// creates NO tables, because all DDL belongs to the Migrator. It registers the DB
// for cleanup and returns both the DB and the config so an IO can be built.
func newTestDB(t *testing.T) (*db.DB, *config.Config) {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	body := `{
	  "default_lang": "zh",
	  "data_dir": "` + dir + `",
	  "mail_domain": "example.com",
	  "apps": [
	    {
	      "id": "` + appA + `",
	      "name": "App A",
	      "platform": "feishu",
	      "mail_domain": "a.example.com",
	      "default_mail_domain": "example.com",
	      "app_id": "cli_a",
	      "app_secret": "secret-a",
	      "admin_open_id": "` + adminA + `",
	      "upload_url": "` + uploadBaseA + `",
	      "upload_token": "token-a"
	    },
	    {
	      "id": "` + appB + `",
	      "platform": "lark",
	      "mail_domain": "b.example.com",
	      "default_mail_domain": "b.example.com",
	      "app_id": "cli_b",
	      "app_secret": "secret-b"
	    }
	  ]
	}`
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := db.NewMigrator(database).Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return database, cfg
}

// newIOOn builds an IO on an ALREADY OPEN (cfg, db) pair with an EMPTY App
// registry and contexts established. The registry starts empty on purpose: that
// is the real startup order (NewWithRegistry -> SetContexts -> Init ->
// SetBroadcastFinalizer -> Register every App), and it lets each test register
// exactly the fakes it wants to assert on. It is also what the restart-replay
// tests use to put a second, independent IO on the same database file.
func newIOOn(t *testing.T, cfg *config.Config, database *db.DB) *IO {
	t.Helper()
	o := NewWithRegistry(cfg, database, NewAppRegistry())
	o.SetContexts(context.Background())
	return o
}

// newTestIO builds an IO wired to a fresh migrated DB, with contexts established
// and an empty registry. Callers that deliver or broadcast register their own
// per-App runtimes with registerApp.
func newTestIO(t *testing.T) *IO {
	t.Helper()
	database, cfg := newTestDB(t)
	return newIOOn(t, cfg, database)
}

// registerApp registers ONE App's runtime: that App's immutable configuration
// snapshot plus its OWN Sender and its OWN Uploader (pass a nil Uploader for an
// App with no upload endpoint — requirements 8.6, 11.3). Every test that delivers
// or broadcasts calls it once per App, so no two Apps can ever share an outbound
// instance (requirements 11.1, 11.2) and a lookup miss stays observable as the
// requirement 8.8 / 10.11 "no Sender registered" path. It returns the App
// snapshot so a test can read that App's own admin_open_id / upload_url.
func registerApp(t *testing.T, o *IO, appID string, s Sender, up Uploader) config.App {
	t.Helper()
	app, ok := o.cfg.App(appID)
	if !ok {
		t.Fatalf("registerApp: app %q is absent from the fixture configuration", appID)
	}
	if err := o.Registry().Register(&AppRuntime{App: app, Sender: s, Uploader: up}); err != nil {
		t.Fatalf("registerApp %q: %v", appID, err)
	}
	return app
}

// runtimeOf returns the registered runtime of appID. The tests that call
// finalize / runBroadcast directly need it explicitly, because production hands
// the worker the runtime resolved at acceptance time rather than re-looking it up
// (requirement 10.5).
func runtimeOf(t *testing.T, o *IO, appID string) *AppRuntime {
	t.Helper()
	rt, ok := o.Registry().Get(appID)
	if !ok {
		t.Fatalf("runtimeOf: app %q is not registered", appID)
	}
	return rt
}

// fakeSender is a no-op Sender used where only the wiring matters. It is always
// used through a pointer and carries an id, so two instances are distinguishable:
// "one Sender per App" is only a meaningful assertion if the two values cannot
// compare equal (an empty struct would).
type fakeSender struct{ id string }

func (*fakeSender) SendText(context.Context, string, string) error         { return nil }
func (*fakeSender) SendCard(context.Context, string, string) error         { return nil }
func (*fakeSender) SendFile(context.Context, string, string, []byte) error { return nil }

// fakeUploader is one App's own HTML uploader (requirements 11.1, 11.2). uuid and
// err script the outcome: a zero-value fakeUploader returns an empty uuid, which
// the delivery path treats as "no browser-view link" without it being a failure.
type fakeUploader struct {
	mu    sync.Mutex
	calls int
	htmls []string

	uuid string
	err  error
}

func (u *fakeUploader) UploadHTML(_ context.Context, html string) (string, error) {
	u.mu.Lock()
	u.calls++
	u.htmls = append(u.htmls, html)
	u.mu.Unlock()
	if u.err != nil {
		return "", u.err
	}
	return u.uuid, nil
}

// count returns how many times this App's uploader was invoked, which is how a
// test proves another App's uploader was never used for its mail.
func (u *fakeUploader) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

// TestStopBroadcastsNoBroadcastsReturnsNil covers the common shutdown case where
// no broadcast ever ran: the WaitGroup is zero and there are no aggregated
// errors, so StopBroadcasts returns nil (requirement 13.6/13.10).
func TestStopBroadcastsNoBroadcastsReturnsNil(t *testing.T) {
	o := newTestIO(t)
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts with no broadcasts = %v, want nil", err)
	}
}

// TestStopBroadcastsSafeWithoutSetContexts proves the nil-guard: StopBroadcasts
// must not panic when SetContexts was never called (bcCancel is nil).
func TestStopBroadcastsSafeWithoutSetContexts(t *testing.T) {
	database, cfg := newTestDB(t)
	o := NewWithRegistry(cfg, database, NewAppRegistry()) // SetContexts intentionally NOT called.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts without SetContexts = %v, want nil", err)
	}
}

// TestNewWithRegistryNilRegistryDegrades covers the nil-registry guard: a nil reg
// is replaced by an empty registry, so lookups degrade to the "no Sender for this
// App_ID" path (requirements 8.8, 10.11) instead of panicking.
func TestNewWithRegistryNilRegistryDegrades(t *testing.T) {
	database, cfg := newTestDB(t)
	o := NewWithRegistry(cfg, database, nil)
	if o.Registry() == nil {
		t.Fatal("Registry() = nil; a nil reg must be replaced by an empty registry")
	}
	if _, ok := o.Registry().Get(appA); ok {
		t.Fatalf("Get(%q) found a runtime in a registry that was never populated", appA)
	}
}

// TestCancelMailCancelsMailCtx verifies CancelMail cancels mailCtx (and only
// mailCtx, not its bcCtx sibling).
func TestCancelMailCancelsMailCtx(t *testing.T) {
	o := newTestIO(t)

	select {
	case <-o.mailCtx.Done():
		t.Fatal("mailCtx already cancelled before CancelMail")
	default:
	}

	o.CancelMail()

	select {
	case <-o.mailCtx.Done():
	default:
		t.Fatal("mailCtx not cancelled after CancelMail")
	}
	if !errors.Is(o.mailCtx.Err(), context.Canceled) {
		t.Fatalf("mailCtx.Err() = %v, want context.Canceled", o.mailCtx.Err())
	}

	// Cancelling mail must not cancel the broadcast context.
	select {
	case <-o.bcCtx.Done():
		t.Fatal("bcCtx cancelled by CancelMail; contexts must be independent siblings")
	default:
	}
}

// TestCancelMailSafeWithoutSetContexts proves CancelMail's nil-guard.
func TestCancelMailSafeWithoutSetContexts(t *testing.T) {
	database, cfg := newTestDB(t)
	o := NewWithRegistry(cfg, database, NewAppRegistry())
	o.CancelMail() // must not panic
}

// TestRecordBcErrAggregatedByStopBroadcasts verifies recorded errors are joined
// and returned by StopBroadcasts via errors.Join, and that a nil error is
// ignored (requirement 13.10).
func TestRecordBcErrAggregatedByStopBroadcasts(t *testing.T) {
	o := newTestIO(t)

	err1 := errors.New("boom-1")
	err2 := errors.New("boom-2")
	o.recordBcErr(err1)
	o.recordBcErr(nil) // ignored
	o.recordBcErr(err2)

	joined := o.StopBroadcasts()
	if joined == nil {
		t.Fatal("StopBroadcasts = nil, want aggregated error")
	}
	if !errors.Is(joined, err1) || !errors.Is(joined, err2) {
		t.Fatalf("joined error %q does not wrap both err1 and err2", joined)
	}
}

// TestRecordBcErrConcurrentRaceFree exercises recordBcErr from many goroutines
// so the -race detector (CI) can confirm bcErrMu makes the aggregation
// race-free, and checks every error was captured (requirement 13.10).
func TestRecordBcErrConcurrentRaceFree(t *testing.T) {
	o := newTestIO(t)

	const workers = 64
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(n int) {
			defer wg.Done()
			o.recordBcErr(fmt.Errorf("worker %d failed", n))
		}(i)
	}
	wg.Wait()

	joined := o.StopBroadcasts()
	if joined == nil {
		t.Fatal("StopBroadcasts = nil, want aggregated errors")
	}
	// All workers joined before StopBroadcasts, so reading bcErrs here is safe.
	if got := len(o.bcErrs); got != workers {
		t.Fatalf("recorded %d errors, want %d", got, workers)
	}
}

// TestInitLoadsDomainMap verifies Init loads every domain->Owner binding into the
// in-memory map (requirements 4.9, 11.8), including two bindings that share an
// open_id across Apps: those are two DISTINCT owners, so both survive.
func TestInitLoadsDomainMap(t *testing.T) {
	database, cfg := newTestDB(t)
	ctx := context.Background()

	seed := map[string]Owner{
		"a.example.com": userKey(appA, "ou_1"),
		"b.example.com": userKey(appB, "ou_2"),
		"c.example.com": userKey(appA, "ou_1"),
		"d.example.com": userKey(appB, "ou_1"), // same open_id as appA's, other App
	}
	for dom, own := range seed {
		if err := database.InsertDomain(ctx, dom, own.AppID, own.LarkID); err != nil {
			t.Fatalf("InsertDomain %s: %v", dom, err)
		}
	}

	o := newIOOn(t, cfg, database)
	if err := o.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	if len(o.domainUser) != len(seed) {
		t.Fatalf("domainUser has %d entries, want %d", len(o.domainUser), len(seed))
	}
	for dom, want := range seed {
		if got := o.domainUser[dom]; got != want {
			t.Errorf("domainUser[%s] = %+v, want %+v", dom, got, want)
		}
	}
}

// TestInitEmptyNoError verifies Init on an empty DB yields an empty map and no
// error.
func TestInitEmptyNoError(t *testing.T) {
	database, cfg := newTestDB(t)
	o := newIOOn(t, cfg, database)
	if err := o.Init(context.Background()); err != nil {
		t.Fatalf("Init on empty db: %v", err)
	}
	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	if len(o.domainUser) != 0 {
		t.Fatalf("domainUser has %d entries, want 0", len(o.domainUser))
	}
}

// TestRegistryResolvesPerAppSender replaces the former "SetSender stores the
// sender" test: there is no global sender any more, so the wiring assertion is
// that each App resolves its OWN Sender / Uploader through the registry and that
// an unregistered App_ID is a miss rather than a fallback (requirements 8.3,
// 8.8, 11.1, 11.2, 15.1).
//
// It also owns the two registry log assertions that need real registrations:
// the successful wiring path writes nothing (requirement 3.21), and Register's
// fourth guard — a second runtime for a registered App_ID — refuses without
// displacing the first and writes one ERROR line attributed to that App
// (requirement 2.11). The other three guards are TestRegistryRejectsInvalidRegistrations.
func TestRegistryResolvesPerAppSender(t *testing.T) {
	o := newTestIO(t)
	// Installed after the fixture is built, so the capture holds what the
	// registrations below write and nothing of the fixture's own migration.
	logs := testutil.CaptureLogs(t)

	senderA, senderB := &fakeSender{id: appA}, &fakeSender{id: appB}
	upA := &fakeUploader{}
	appCfgA := registerApp(t, o, appA, senderA, upA)
	registerApp(t, o, appB, senderB, nil)
	if entries := logs.Entries(); len(entries) != 0 {
		t.Errorf("two successful registrations logged %q; Register must log only when it refuses (requirement 3.21)", entries)
	}

	rtA, ok := o.Registry().Get(appA)
	if !ok {
		t.Fatalf("Get(%q) = not found after registration", appA)
	}
	if rtA.Sender != Sender(senderA) {
		t.Errorf("appA resolved a Sender that is not its own")
	}
	if rtA.Uploader != Uploader(upA) {
		t.Errorf("appA resolved an Uploader that is not its own")
	}
	if rtA.App.AdminOpenID != adminA || rtA.App.UploadURL != uploadBaseA {
		t.Errorf("appA runtime carries %+v, want the fixture snapshot %+v", rtA.App, appCfgA)
	}

	rtB, ok := o.Registry().Get(appB)
	if !ok {
		t.Fatalf("Get(%q) = not found after registration", appB)
	}
	if rtB.Sender == rtA.Sender {
		t.Errorf("appA and appB share one Sender instance; each App must have its own")
	}
	if rtB.Uploader != nil {
		t.Errorf("appB Uploader = %v, want nil (no upload endpoint configured)", rtB.Uploader)
	}

	// An App_ID that was never registered must MISS, never fall back.
	if rt, ok := o.Registry().Get("app-unregistered"); ok {
		t.Fatalf("Get(unregistered) = %+v, true; want a miss with no fallback", rt)
	}
	// A lookup miss logs nothing in the registry: the caller reports it
	// (handle.go reason=no_sender_registered), and a second line here would
	// break Property 12's "exactly one ERROR line for that App".
	if entries := logs.Entries(); len(entries) != 0 {
		t.Errorf("Get logged %q; a lookup, hit or miss, must write nothing (requirement 3.21)", entries)
	}

	// The fourth guard. The duplicate is refused, appA keeps the runtime it
	// registered first, and the registry still holds exactly the two Apps.
	err := o.Registry().Register(&AppRuntime{App: appCfgA, Sender: &fakeSender{id: appA + "-second"}})
	if want := "io: register app " + strconv.Quote(appA) + ": duplicate app_id"; err == nil || err.Error() != want {
		t.Fatalf("registering %q twice = %v, want the error %q", appA, err, want)
	}
	if rt, ok := o.Registry().Get(appA); !ok || rt.Sender != Sender(senderA) {
		t.Errorf("after the refused duplicate, Get(%q) no longer resolves the first runtime's Sender", appA)
	}
	if ids := o.Registry().IDs(); len(ids) != 2 || ids[0] != appA || ids[1] != appB {
		t.Errorf("IDs() = %q after the refused duplicate, want [%q %q]", ids, appA, appB)
	}
	entry, msg := regRefusalEntry(logs, "duplicate_app_id")
	if msg != "" {
		t.Fatal(msg)
	}
	if msg := regCheckAttribution(entry, appCfgA); msg != "" {
		t.Error(msg)
	}
}

// regMinSuccessfulTests is the number of generated invalid App_IDs the
// invalid_app_id case must survive: the design's floor of 100.
const regMinSuccessfulTests = 100

// regIntruderName is the App name the refusal cases log with. It carries both
// whitespace and a forged `app=` key, so a line that rendered app_name bare
// would parse out a truncated name and a second `app` key; through LogTag()'s
// delimiter it must read back as exactly this name beside exactly one `app`.
const regIntruderName = "ops app=reg-intruder x"

// regLandmarkInvalidIDs are the invalid App_IDs a bare `app=<ID>` cannot carry
// (F-090): the empty and blank IDs parse back as app="", and "\n" / "\r\n" split
// the entry into two lines, the second without any `app` key. GenInvalidAppID
// draws each of them, but with a per-draw probability between 1/6 and 1/36, so
// a 100-draw run would miss "\n" about one time in sixteen. They are checked on
// every run in addition to the generated draws.
var regLandmarkInvalidIDs = []string{"", " ", "\n", "\r\n"}

// TestRegistryRejectsInvalidRegistrations gives each of Register's three
// admission guards its negative case (requirement 2.39): a nil runtime, an
// App_ID config.ValidAppID rejects, and a nil Sender. Each case asserts ① the
// guard's own error, byte for byte (requirement 3.21: the returns are
// unchanged), ② that nothing became resolvable afterwards, and ③ the one ERROR
// line the refusal writes (requirement 2.11). That line is attributed through an
// `app` key equal to the App_ID — except for the nil runtime, which has no
// App_ID and therefore carries no `app` key at all.
//
// The fourth guard (duplicate_app_id) needs a registered runtime and is asserted
// by TestRegistryResolvesPerAppSender.
func TestRegistryRejectsInvalidRegistrations(t *testing.T) {
	t.Run("nil runtime", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)
		reg := NewAppRegistry()

		err := reg.Register(nil)
		if want := "io: register app: nil runtime"; err == nil || err.Error() != want {
			t.Fatalf("Register(nil) = %v, want the error %q", err, want)
		}
		if ids := reg.IDs(); len(ids) != 0 {
			t.Errorf("IDs() = %q after Register(nil), want none", ids)
		}
		// A nil runtime has no App_ID; the zero App_ID is the only one it could
		// be mistaken for.
		if rt, ok := reg.Get(""); ok {
			t.Errorf("Get(\"\") = %+v, true after Register(nil), want a miss", rt)
		}

		entry, msg := regRefusalEntry(logs, "nil_runtime")
		if msg != "" {
			t.Fatal(msg)
		}
		fields := testutil.ParseLogFieldsMulti(entry)
		for _, key := range []string{"app", "app_name"} {
			if got, has := fields[key]; has {
				t.Errorf("the nil_runtime line %q carries %s=%q; no App_ID exists on this path, so the line must carry no App attribution", entry, key, got)
			}
		}
	})

	t.Run("invalid app_id", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)

		check := func(bad, name string) string {
			if config.ValidAppID(bad) {
				return fmt.Sprintf("the sample %q is a VALID App_ID, so it cannot exercise the invalid_app_id guard", bad)
			}
			logs.Reset()
			reg := NewAppRegistry()
			// The Sender is real, so the App_ID is the only thing wrong here.
			app := config.App{ID: bad, Name: name}
			err := reg.Register(&AppRuntime{App: app, Sender: &fakeSender{id: "reg"}})
			if want := "io: register app: invalid app_id: " + strconv.Quote(bad); err == nil || err.Error() != want {
				return fmt.Sprintf("Register with App_ID %q = %v, want the error %q", bad, err, want)
			}
			if rt, ok := reg.Get(bad); ok {
				return fmt.Sprintf("Get(%q) = %+v, true after the refusal, want a miss", bad, rt)
			}
			if ids := reg.IDs(); len(ids) != 0 {
				return fmt.Sprintf("IDs() = %q after refusing App_ID %q, want none", ids, bad)
			}
			entry, msg := regRefusalEntry(logs, "invalid_app_id")
			if msg != "" {
				return fmt.Sprintf("App_ID %q: %s", bad, msg)
			}
			return regCheckAttribution(entry, app)
		}

		for _, bad := range regLandmarkInvalidIDs {
			for _, name := range []string{"", regIntruderName} {
				if msg := check(bad, name); msg != "" {
					t.Error(msg)
				}
			}
		}

		params := gopter.DefaultTestParameters()
		params.MinSuccessfulTests = regMinSuccessfulTests
		properties := gopter.NewProperties(params)
		properties.Property("a rejected App_ID is refused, stays unresolvable and is logged as itself",
			prop.ForAll(check, testutil.GenInvalidAppID(), gen.OneConstOf("", regIntruderName)))
		properties.TestingRun(t)
	})

	t.Run("nil sender", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)
		reg := NewAppRegistry()

		// An Uploader alone does not make a runtime deliverable.
		app := config.App{ID: appA, Name: regIntruderName}
		err := reg.Register(&AppRuntime{App: app, Uploader: &fakeUploader{}})
		if want := "io: register app " + strconv.Quote(appA) + ": nil sender"; err == nil || err.Error() != want {
			t.Fatalf("Register without a Sender = %v, want the error %q", err, want)
		}
		if rt, ok := reg.Get(appA); ok {
			t.Errorf("Get(%q) = %+v, true after the refusal, want a miss", appA, rt)
		}
		if ids := reg.IDs(); len(ids) != 0 {
			t.Errorf("IDs() = %q after the refusal, want none", ids)
		}

		entry, msg := regRefusalEntry(logs, "nil_sender")
		if msg != "" {
			t.Fatal(msg)
		}
		if msg := regCheckAttribution(entry, app); msg != "" {
			t.Error(msg)
		}
	})
}

// regRefusalEntry returns the one entry a refused Register call logged, after
// judging its shape: exactly one entry, on one line, at ERROR level, with no
// anomaly under ParseLogFieldsStrict (no glued punctuation, no dropped field, no
// repeated key) and reason=<reason>. The message is empty when all of that holds.
func regRefusalEntry(logs *testutil.LogBuffer, reason string) (string, string) {
	entries := logs.Entries()
	if len(entries) != 1 {
		return "", fmt.Sprintf("the refusal logged %d entries %q, want exactly one", len(entries), entries)
	}
	entry := entries[0]
	if strings.ContainsAny(entry, "\r\n") {
		return "", fmt.Sprintf("the refusal entry %q spans more than one line; every field of it must be on the one line ParseLogFields reads", entry)
	}
	if level := testutil.LogLineLevel(entry); level != testutil.LogLevelError {
		return "", fmt.Sprintf("the refusal entry %q is at %s level, want error", entry, level)
	}
	fields, anomalies := testutil.ParseLogFieldsStrict(entry)
	if len(anomalies) != 0 {
		return "", fmt.Sprintf("the refusal entry %q has parse anomalies %v", entry, anomalies)
	}
	if got := fields["reason"]; got != reason {
		return "", fmt.Sprintf("the refusal entry %q states reason=%q, want %q", entry, got, reason)
	}
	return entry, ""
}

// regCheckAttribution judges the App attribution of a refusal line: ParseLogFields
// reads back an `app` equal to app.ID byte for byte, and it is the only `app` key
// on the line; app_name equals app.Name, or is absent when the name is empty
// (requirement 14.9). A valid App_ID must additionally be rendered by LogTag()
// itself, i.e. the line starts with its unchanged bare `app=<ID>` prefix
// (requirement 3.15); a rejected one is written with %q instead (F-090), which is
// what lets an empty, blank or newline-carrying ID read back at all.
func regCheckAttribution(entry string, app config.App) string {
	if got := testutil.ParseLogFields(entry)["app"]; got != app.ID {
		return fmt.Sprintf("the line %q parses out app=%q, want %q", entry, got, app.ID)
	}
	if got := testutil.ParseLogFieldsMulti(entry)["app"]; len(got) != 1 {
		return fmt.Sprintf("the line %q carries %d app keys %q, want exactly one", entry, len(got), got)
	}
	got, has := testutil.ParseLogFieldsMulti(entry)["app_name"]
	switch {
	case app.Name == "" && has:
		return fmt.Sprintf("the line %q carries app_name=%q for an unnamed App, want the key omitted", entry, got)
	case app.Name != "" && (len(got) != 1 || got[0] != app.Name):
		return fmt.Sprintf("the line %q parses out app_name=%q, want exactly %q", entry, got, app.Name)
	}
	if config.ValidAppID(app.ID) {
		if prefix := "io: ERROR " + app.LogTag() + " "; !strings.HasPrefix(entry, prefix) {
			return fmt.Sprintf("the line %q does not start with %q; a valid App_ID is rendered through LogTag() unchanged", entry, prefix)
		}
	}
	return ""
}
