package lark

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	larksdk "github.com/larksuite/oapi-sdk-go/v3"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"lark-forsaken-mail/internal/config"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/testutil"
)

// This file covers the Bot_Manager's CROSS-PLATFORM mixed deployment contract
// (task 15.16): one process serving a `feishu` App and a `lark` App at the same
// time, where
//
//   - every App's API client and WebSocket endpoint come from THAT App's own
//     `platform` (requirements 1.13, 9.1),
//   - no credential-bearing component instance is ever reused between two
//     App_IDs — the sharing surface is EXACTLY the dedup cache and the
//     pending-broadcast store, both keyed by App_ID internally (requirements
//     9.1, 9.4, 10.7),
//   - the same Lark_App_ID under two different `platform` values is NOT a
//     duplicate: the (platform, Lark_App_ID) pair is what must be unique
//     (requirement 13.8).
//
// Everything here goes through NewManager over a real config.Load, because the
// per-App endpoint is decided at construction time and the point of the test is
// that the Manager hands each newBot its own App snapshot. No WebSocket is ever
// dialed (NewManager does not start one), so the tests need no network.
//
// The endpoint actually baked into an SDK client is not exported by the SDK, so
// the two mgrAPIBaseURL / mgrWSDomain helpers read it reflectively. Asserting the
// App snapshot's APIBaseURL() instead would only re-test internal/config
// (platform_test.go already does) and would still pass if newBot handed the
// wrong App's URL to the wrong client — which is the defect this test exists to
// catch.

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// The two Apps of the mixed-platform deployment. Distinct App_IDs, distinct
// credentials, and deliberately DIFFERENT platforms, which is what makes the
// endpoint assertions meaningful. The identifiers are mgr-prefixed so this file
// adds no package-level name that could collide with the other test files'
// fixtures.
const (
	mgrAppAID     = "mgr-app-a" // platform feishu
	mgrAppBID     = "mgr-app-b" // platform lark
	mgrLarkAppIDA = "cli_mgr_a"
	mgrLarkAppIDB = "cli_mgr_b"

	// mgrSharedLarkAppID is used as BOTH Apps' Lark_App_ID in the requirement
	// 13.8 test: one identifier, two platforms, two different applications.
	mgrSharedLarkAppID = "cli_mgr_shared"

	// mgrUploadTimeout is the per-attempt upload bound main passes to Runtimes.
	// Its value is irrelevant here — only that each App gets its OWN Uploader.
	mgrUploadTimeout = 5 * time.Second
)

// mgrConfigJSON is the two-App, two-platform configuration. Every per-App value
// is derived from that App's id / Lark_App_ID, so two Apps can never
// accidentally share a credential, an endpoint or an upload target; both declare
// an upload endpoint so Runtimes builds a real Uploader for each (requirements
// 11.1, 11.2). Nothing is left to the deprecated Global_Config fallback, so
// loading this file emits no deprecation warning.
func mgrConfigJSON(dataDir, larkAppIDA, larkAppIDB string) string {
	return `{
	  "default_lang": "en",
	  "data_dir": "` + dataDir + `",
	  "mail_domain": "mx.mailhost.test",
	  "apps": [
	    {
	      "id": "` + mgrAppAID + `",
	      "name": "Manager App A",
	      "platform": "` + config.PlatformFeishu + `",
	      "mail_domain": "a.mgr.test",
	      "default_mail_domain": "a.alloc.mgr.test",
	      "app_id": "` + larkAppIDA + `",
	      "app_secret": "secret-mgr-a",
	      "verification_token": "token-mgr-a",
	      "encrypt_key": "encrypt-mgr-a",
	      "admin_open_id": "ou_admin_mgr_a",
	      "upload_url": "https://upload-a.mgr.test",
	      "upload_token": "upload-token-mgr-a"
	    },
	    {
	      "id": "` + mgrAppBID + `",
	      "name": "Manager App B",
	      "platform": "` + config.PlatformLark + `",
	      "mail_domain": "b.mgr.test",
	      "default_mail_domain": "b.alloc.mgr.test",
	      "app_id": "` + larkAppIDB + `",
	      "app_secret": "secret-mgr-b",
	      "verification_token": "token-mgr-b",
	      "encrypt_key": "encrypt-mgr-b",
	      "admin_open_id": "ou_admin_mgr_b",
	      "upload_url": "https://upload-b.mgr.test",
	      "upload_token": "upload-token-mgr-b"
	    }
	  ]
	}`
}

// mgrConfigPath writes the two-App configuration to a temp file and returns its
// path. The two Lark_App_IDs are parameters because requirement 13.8's case
// needs them EQUAL while every other test needs them distinct.
func mgrConfigPath(t *testing.T, larkAppIDA, larkAppIDB string) string {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(mgrConfigJSON(dir, larkAppIDA, larkAppIDB)), 0o644); err != nil {
		t.Fatalf("mgr: write config: %v", err)
	}
	return p
}

// mgrLoadConfig loads the two-App configuration, failing the test if it is
// rejected.
func mgrLoadConfig(t *testing.T, larkAppIDA, larkAppIDB string) *config.Config {
	t.Helper()
	cfg, err := config.Load(mgrConfigPath(t, larkAppIDA, larkAppIDB))
	if err != nil {
		t.Fatalf("mgr: config.Load: %v", err)
	}
	return cfg
}

// mgrNewManager builds the Manager for cfg the way main does, minus the
// registration loop and StartAll: no WebSocket is dialed, so every assertion is
// about what CONSTRUCTION produced. The database is nil because nothing here
// reaches the db layer.
//
// Teardown follows the production ordering (stop receiving on every App -> wait
// for every App's events -> close shared collaborators), so the dedup janitor
// and the fatal-error forwarder goroutines are gone before the test ends — which
// is what keeps the -race run clean.
func mgrNewManager(t *testing.T, cfg *config.Config) *Manager {
	t.Helper()
	core := appio.NewWithRegistry(cfg, nil, appio.NewAppRegistry())
	m, err := NewManager(context.Background(), cfg, core, openGate())
	if err != nil {
		t.Fatalf("mgr: NewManager: %v", err)
	}
	t.Cleanup(func() {
		m.StopReceivingAll()
		m.WaitEventsZeroAll()
		m.Close()
	})
	return m
}

// mgrBot returns the Manager's Bot for appID.
func mgrBot(t *testing.T, m *Manager, appID string) *Bot {
	t.Helper()
	b, ok := m.Bot(appID)
	if !ok {
		t.Fatalf("mgr: manager has no bot for app %q", appID)
	}
	return b
}

// ---------------------------------------------------------------------------
// SDK introspection helpers
//
// The endpoint and the dispatcher a constructed SDK client holds are unexported,
// so these read them through reflection. Each helper fails with an explicit "SDK
// drift" message when the field it expects is gone, so an SDK upgrade surfaces
// as a clear signal here rather than as a silently weakened assertion.
// ---------------------------------------------------------------------------

// mgrField returns the named field of the struct pointed to by ptr. The returned
// value is read-only: it may be inspected with String() / Pointer(), never with
// Interface().
func mgrField(t *testing.T, ptr any, name string) reflect.Value {
	t.Helper()
	v := reflect.ValueOf(ptr)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		t.Fatalf("mgr: expected a non-nil struct pointer, got %T", ptr)
	}
	f := v.Elem().FieldByName(name)
	if !f.IsValid() {
		t.Fatalf("mgr: SDK drift: %T has no field %q; update this test to read the "+
			"field that now carries the value", ptr, name)
	}
	return f
}

// mgrAPIBaseURL returns the open-platform base URL baked into an API client,
// i.e. the value newBot passed as larksdk.WithOpenBaseUrl.
func mgrAPIBaseURL(t *testing.T, c *larksdk.Client) string {
	t.Helper()
	cfgField := mgrField(t, c, "config")
	if cfgField.Kind() != reflect.Pointer || cfgField.IsNil() {
		t.Fatalf("mgr: SDK drift: api client config field is %v, want a non-nil pointer", cfgField.Kind())
	}
	base := cfgField.Elem().FieldByName("BaseUrl")
	if !base.IsValid() || base.Kind() != reflect.String {
		t.Fatal("mgr: SDK drift: api client config has no string BaseUrl field")
	}
	return base.String()
}

// mgrWSDomain returns the domain a WebSocket client will connect to, i.e. the
// value newBot passed as larkws.WithDomain.
func mgrWSDomain(t *testing.T, c *larkws.Client) string {
	t.Helper()
	d := mgrField(t, c, "domain")
	if d.Kind() != reflect.String {
		t.Fatalf("mgr: SDK drift: ws client domain field is %v, want string", d.Kind())
	}
	return d.String()
}

// mgrDispatcher returns the identity of, and the verification token held by, the
// EventDispatcher inside a WebSocket client. The token is read as well because
// "each App has its own dispatcher instance" is only half of requirement 9.1 —
// the instance must also carry that App's own credentials.
func mgrDispatcher(t *testing.T, c *larkws.Client) (uintptr, string) {
	t.Helper()
	d := mgrField(t, c, "eventHandler")
	if d.Kind() != reflect.Pointer {
		t.Fatalf("mgr: SDK drift: ws client eventHandler field is %v, want a pointer", d.Kind())
	}
	if d.IsNil() {
		t.Fatal("mgr: ws client was built without an EventDispatcher")
	}
	tok := d.Elem().FieldByName("verificationToken")
	if !tok.IsValid() || tok.Kind() != reflect.String {
		t.Fatal("mgr: SDK drift: EventDispatcher has no string verificationToken field")
	}
	return d.Pointer(), tok.String()
}

// ---------------------------------------------------------------------------
// Per-App endpoints (requirements 1.13, 9.1)
// ---------------------------------------------------------------------------

// TestManagerMixedPlatformsUseEachAppsOwnEndpoint locks the cross-platform
// mixed-deployment case of requirement 15.16: with one App on `feishu` and one
// on `lark`, each App's API client AND WebSocket client address the open
// platform named by THAT App's own `platform`, and the two clients are separate
// instances.
func TestManagerMixedPlatformsUseEachAppsOwnEndpoint(t *testing.T) {
	// Without two distinct endpoints the whole test would pass even if platform
	// were ignored, so state that assumption first.
	if larksdk.FeishuBaseUrl == larksdk.LarkBaseUrl {
		t.Fatalf("the SDK reports one endpoint for both platforms (%q): this test cannot "+
			"distinguish them", larksdk.FeishuBaseUrl)
	}

	m := mgrNewManager(t, mgrLoadConfig(t, mgrLarkAppIDA, mgrLarkAppIDB))

	want := map[string]struct {
		platform string
		endpoint string
	}{
		mgrAppAID: {config.PlatformFeishu, larksdk.FeishuBaseUrl},
		mgrAppBID: {config.PlatformLark, larksdk.LarkBaseUrl},
	}
	for _, id := range []string{mgrAppAID, mgrAppBID} {
		b := mgrBot(t, m, id)
		exp := want[id]

		// The Bot must be driving the App it was asked to drive: a swapped
		// snapshot would make the endpoint assertions below vacuously true.
		if b.app.Platform != exp.platform {
			t.Fatalf("app %s: platform = %q, want %q", id, b.app.Platform, exp.platform)
		}
		if got := mgrAPIBaseURL(t, b.apiClient); got != exp.endpoint {
			t.Errorf("app %s (platform %s): API client base URL = %q, want %q (req 1.13)",
				id, exp.platform, got, exp.endpoint)
		}
		if got := mgrWSDomain(t, b.wsCli); got != exp.endpoint {
			t.Errorf("app %s (platform %s): WebSocket domain = %q, want %q (req 1.13)",
				id, exp.platform, got, exp.endpoint)
		}
	}

	a, b := mgrBot(t, m, mgrAppAID), mgrBot(t, m, mgrAppBID)
	if mgrAPIBaseURL(t, a.apiClient) == mgrAPIBaseURL(t, b.apiClient) {
		t.Error("both Apps' API clients address the same endpoint; each must follow its own platform (req 1.13)")
	}
	if mgrWSDomain(t, a.wsCli) == mgrWSDomain(t, b.wsCli) {
		t.Error("both Apps' WebSocket clients address the same endpoint; each must follow its own platform (req 1.13)")
	}
	if a.apiClient == b.apiClient {
		t.Error("the two Apps share one API client instance (req 9.1)")
	}
	if a.wsCli == b.wsCli {
		t.Error("the two Apps share one WebSocket client instance (req 9.1)")
	}
}

// ---------------------------------------------------------------------------
// No instance reuse across App_IDs (requirements 9.1, 9.4, 10.7)
// ---------------------------------------------------------------------------

// TestManagerPerAppInstancesAreNeverReusedAcrossApps locks the second half of
// requirement 15.16: across a cross-platform pair built by ONE Manager, the
// credential-bearing components — API client, EventDispatcher, WebSocket client,
// Sender, Uploader — are pairwise distinct instances, and each dispatcher holds
// its own App's verification token.
func TestManagerPerAppInstancesAreNeverReusedAcrossApps(t *testing.T) {
	cfg := mgrLoadConfig(t, mgrLarkAppIDA, mgrLarkAppIDB)
	m := mgrNewManager(t, cfg)
	a, b := mgrBot(t, m, mgrAppAID), mgrBot(t, m, mgrAppBID)

	if a.apiClient == b.apiClient {
		t.Error("the two Apps share one API client; each App must have its own (req 9.1)")
	}
	if a.wsCli == b.wsCli {
		t.Error("the two Apps share one WebSocket client; each App must have its own (req 9.1)")
	}
	if a.sender == b.sender {
		t.Error("the two Apps share one Sender; each App must have its own (req 9.1)")
	}

	// EventDispatcher: a separate instance per App, each carrying that App's own
	// verification_token, so a frame signed for one App cannot be accepted on the
	// other App's connection.
	dispA, tokA := mgrDispatcher(t, a.wsCli)
	dispB, tokB := mgrDispatcher(t, b.wsCli)
	if dispA == dispB {
		t.Error("the two Apps share one EventDispatcher; each App must have its own (req 9.1)")
	}
	for _, c := range []struct {
		id    string
		got   string
		snap  string
		other string
	}{
		{mgrAppAID, tokA, a.app.VerificationToken.Reveal(), tokB},
		{mgrAppBID, tokB, b.app.VerificationToken.Reveal(), tokA},
	} {
		if c.got != c.snap {
			t.Errorf("app %s: dispatcher verification token does not come from this App's snapshot (req 9.1)", c.id)
		}
		if c.got == c.other {
			t.Errorf("app %s: dispatcher carries the other App's verification token (req 9.1)", c.id)
		}
	}

	// Sender and Uploader as the io layer will see them: one runtime per App, each
	// carrying that App's own instances (requirements 11.1, 11.2).
	runtimes := make(map[string]*appio.AppRuntime)
	for _, rt := range m.Runtimes(mgrUploadTimeout) {
		runtimes[rt.App.ID] = rt
	}
	rtA, rtB := runtimes[mgrAppAID], runtimes[mgrAppBID]
	if rtA == nil || rtB == nil {
		t.Fatalf("Runtimes() returned %d runtimes (%v), want one per configured App", len(runtimes), cfg.AppIDs())
	}
	if rtA.Sender == rtB.Sender {
		t.Error("the two runtimes share one Sender; each App must have its own (req 11.1)")
	}
	if rtA.Sender != a.Sender() || rtB.Sender != b.Sender() {
		t.Error("a runtime's Sender is not the Sender of its own Bot (req 9.5)")
	}
	if rtA.Uploader == nil || rtB.Uploader == nil {
		t.Fatal("both Apps configure an upload endpoint, so both runtimes must carry an Uploader (req 11.3)")
	}
	if rtA.Uploader == rtB.Uploader {
		t.Error("the two runtimes share one Uploader; each App must have its own (reqs 11.1, 11.2)")
	}
}

// TestManagerSharedSurfaceIsOnlyTheTwoAppKeyedStores locks the sharing surface
// itself: enumerating every reference-typed field of the two Bots, the ONLY
// components the two App_IDs have in common are the dedup cache and the
// pending-broadcast store — both keyed by App_ID internally (requirements 9.4,
// 10.7) — plus the three process-level values the Manager is handed rather than
// builds (the immutable Config, the Startup_Gate and the io core).
//
// The check is written as an enumeration rather than a list of hand-picked
// comparisons so that a NEW shared component cannot be introduced without this
// test failing. Value-typed fields are out of scope by construction: a copy
// cannot be a shared instance. Function-typed fields are skipped because a Go
// func value's code pointer does not identify a closure, so two distinct
// cancellers would compare equal; the skipped set is pinned below so a newly
// added unskippable field cannot slip past the check unnoticed.
func TestManagerSharedSurfaceIsOnlyTheTwoAppKeyedStores(t *testing.T) {
	m := mgrNewManager(t, mgrLoadConfig(t, mgrLarkAppIDA, mgrLarkAppIDB))
	a, b := mgrBot(t, m, mgrAppAID), mgrBot(t, m, mgrAppBID)

	shared, skipped := mgrSharedFields(t, a, b)

	// cfg / gate / io are process-level collaborators the Manager receives from
	// main; dedupCache / pendingBc are the two App-keyed stores it creates once.
	// Nothing else may appear here.
	wantShared := []string{"cfg", "dedupCache", "gate", "io", "pendingBc"}
	if strings.Join(shared, ",") != strings.Join(wantShared, ",") {
		t.Errorf("Bot fields shared between two App_IDs = [%s], want exactly [%s]:\n"+
			"  a component present on both sides that is not one of the two App-keyed stores\n"+
			"  (dedupCache, pendingBc) or an injected process-level value (cfg, gate, io)\n"+
			"  means an App_ID is reusing another App's instance (reqs 9.1, 9.4, 10.7)",
			strings.Join(shared, ","), strings.Join(wantShared, ","))
	}
	if want := []string{"wsCancel"}; strings.Join(skipped, ",") != strings.Join(want, ",") {
		t.Errorf("reference-typed Bot fields excluded from the sharing check = [%s], want exactly [%s]:"+
			" a field this check cannot compare is a field that could silently be shared",
			strings.Join(skipped, ","), strings.Join(want, ","))
	}
}

// mgrSharedFields compares the two Bots field by field and returns, in name
// order, the reference-typed fields whose value is the SAME instance in both
// (shared) and those whose identity cannot be compared (skipped).
func mgrSharedFields(t *testing.T, a, b *Bot) (shared, skipped []string) {
	t.Helper()
	av, bv := reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()
	typ := av.Type()
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		af, bf := av.Field(i), bv.Field(i)
		ap, aok := mgrIdentity(af)
		bp, bok := mgrIdentity(bf)
		if !aok || !bok {
			if mgrIsRefKind(af.Kind()) {
				skipped = append(skipped, name)
			}
			continue
		}
		if ap == bp {
			shared = append(shared, name)
		}
	}
	sort.Strings(shared)
	sort.Strings(skipped)
	return shared, skipped
}

// mgrIdentity returns the pointer identity of a reference-typed value, and
// whether that identity is meaningful. A nil value has no identity: reporting it
// as "shared" would hide, rather than reveal, a missing component.
func mgrIdentity(v reflect.Value) (uintptr, bool) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Chan, reflect.Map:
		if v.IsNil() {
			return 0, false
		}
		return v.Pointer(), true
	case reflect.Interface:
		if v.IsNil() {
			return 0, false
		}
		return mgrIdentity(v.Elem())
	}
	return 0, false
}

// mgrIsRefKind reports whether a field could hold a shared instance at all. It
// is what turns "not comparable" into a reportable gap for reference types while
// leaving value-typed fields (App snapshot, timeouts, atomics, sync.Once) out of
// the enumeration entirely.
func mgrIsRefKind(k reflect.Kind) bool {
	switch k {
	case reflect.Pointer, reflect.Chan, reflect.Map, reflect.Interface, reflect.Func:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// One Lark_App_ID under two platforms (requirement 13.8)
// ---------------------------------------------------------------------------

// TestManagerSameLarkAppIDUnderTwoPlatformsIsNotDuplicate locks the last part of
// requirement 15.16: the uniqueness rule of requirement 13.8 is about the
// (platform, Lark_App_ID) PAIR, so one identifier configured once under `feishu`
// and once under `lark` describes two different applications on two different
// open platforms. Such a configuration must load, must start both Apps, and the
// two Apps must still get their own clients pointed at their own endpoints —
// there is no single connection to deduplicate here.
func TestManagerSameLarkAppIDUnderTwoPlatformsIsNotDuplicate(t *testing.T) {
	cfg, err := config.Load(mgrConfigPath(t, mgrSharedLarkAppID, mgrSharedLarkAppID))
	if err != nil {
		t.Fatalf("config.Load rejected one Lark_App_ID %q used under both platforms: %v;"+
			" requirement 13.8 makes (platform, Lark_App_ID) the unique pair, so this is"+
			" a legitimate cross-platform deployment", mgrSharedLarkAppID, err)
	}
	if got := len(cfg.Apps()); got != 2 {
		t.Fatalf("cfg.Apps() has %d entries, want 2", got)
	}

	m := mgrNewManager(t, cfg)
	a, b := mgrBot(t, m, mgrAppAID), mgrBot(t, m, mgrAppBID)

	// The premise: one Lark_App_ID, two platforms.
	if a.app.LarkAppID != mgrSharedLarkAppID || b.app.LarkAppID != mgrSharedLarkAppID {
		t.Fatalf("fixture drift: Lark_App_IDs are %q / %q, want both %q",
			a.app.LarkAppID, b.app.LarkAppID, mgrSharedLarkAppID)
	}
	if a.app.Platform == b.app.Platform {
		t.Fatalf("fixture drift: both Apps are on platform %q, want feishu and lark", a.app.Platform)
	}

	// Both Apps exist as independent runtimes, each addressing its own platform.
	if a.apiClient == b.apiClient || a.wsCli == b.wsCli || a.sender == b.sender {
		t.Error("two Apps sharing one Lark_App_ID across platforms reused a component instance (req 9.1)")
	}
	if got, want := mgrAPIBaseURL(t, a.apiClient), a.app.APIBaseURL(); got != want {
		t.Errorf("app %s: API client base URL = %q, want %q", a.AppID(), got, want)
	}
	if got, want := mgrAPIBaseURL(t, b.apiClient), b.app.APIBaseURL(); got != want {
		t.Errorf("app %s: API client base URL = %q, want %q", b.AppID(), got, want)
	}
	if mgrWSDomain(t, a.wsCli) == mgrWSDomain(t, b.wsCli) {
		t.Error("both Apps connect to the same WebSocket endpoint; the platform decides it, not the Lark_App_ID (req 1.13)")
	}
}

// ---------------------------------------------------------------------------
// Startup rollback: StopReceiving per App (bug condition: root cause A-R2)
// ---------------------------------------------------------------------------

// mgrStopSeam observes whether StopReceiving reaches ONE Bot after the seam was
// installed.
//
// StopReceiving's only per-CALL effect is evLC.closeAdmission(): the WebSocket
// teardown sits behind stopOnce, so a second call is invisible in the WebSocket
// state. Swapping in a fresh, OPEN admission gate therefore is the one seam that
// tells "stopped once more" apart from "not stopped again" without changing what
// production code does — the gate is the Bot's own field and the swap happens
// while nothing is dispatching.
type mgrStopSeam struct {
	bot   *Bot
	probe *lifecycle
}

// mgrWatchStop installs the seam on b. Every StopReceiving call from here on
// closes the fresh gate instead of the one the Bot has been using.
func mgrWatchStop(b *Bot) *mgrStopSeam {
	s := &mgrStopSeam{bot: b, probe: newLifecycle()}
	b.evLC = s.probe
	return s
}

// stopped reports whether StopReceiving reached the Bot since the seam was
// installed. It must be called exactly once, and leaves the gate CLOSED so the
// Bot ends up in the state a stopped Bot is in either way.
func (s *mgrStopSeam) stopped() bool {
	open := s.probe.enter()
	if open {
		s.probe.leave() // release the slot the probe just reserved
	}
	s.probe.closeAdmission()
	return !open
}

// TestManagerStartupRollbackStopsEachAppExactlyOnce pins requirement 2.2's
// counting claim: after a startup rollback, EVERY started App — including the one
// that failed — has been stopped exactly once.
//
// The sequence is the production one: the failing App's own failure path runs
// first (Bot.Start -> failStartup, which stops that App itself), then the Manager
// rolls the whole Bot layer back (rollback -> StopReceivingAll). The two causes
// are the two branches of Start's select — this App's startup timeout and its
// first fatal *ClientError — and failStartup is what both hand the cause to, so
// calling it directly is the same path without dialing a WebSocket.
//
// Validates: Requirements 1.2, 2.2
func TestManagerStartupRollbackStopsEachAppExactlyOnce(t *testing.T) {
	causes := []struct {
		name  string
		cause error
	}{
		{"ready timeout", ErrWSNotReady},
		{"initial fatal websocket error", larkws.NewClientError(1, "invalid app credentials")},
	}
	for _, c := range causes {
		t.Run(c.name, func(t *testing.T) {
			m := mgrNewManager(t, mgrLoadConfig(t, mgrLarkAppIDA, mgrLarkAppIDB))
			failing, healthy := mgrBot(t, m, mgrAppAID), mgrBot(t, m, mgrAppBID)

			// App B got ready, App A did not: the rollback therefore covers one
			// started-and-ready App and one started-and-failed App.
			healthy.signalReady()
			if err := failing.failStartup(c.cause); err == nil {
				t.Fatalf("failStartup(%v) returned nil, so this sample is not a startup failure", c.cause)
			}
			if readyState(failing.state.Load()) != stFailed {
				t.Fatalf("app %s state = %d, want stFailed", failing.AppID(), failing.state.Load())
			}

			// failStartup stopped the failing App once. Count what the Manager's
			// rollback adds on top of that.
			stops := map[string]int{failing.AppID(): 1, healthy.AppID(): 0}
			seams := map[string]*mgrStopSeam{
				failing.AppID(): mgrWatchStop(failing),
				healthy.AppID(): mgrWatchStop(healthy),
			}

			m.StopReceivingAll()

			for id, seam := range seams {
				if seam.stopped() {
					stops[id]++
				}
			}
			for _, id := range []string{failing.AppID(), healthy.AppID()} {
				if stops[id] != 1 {
					t.Errorf("app %s: StopReceiving call count = %d, want exactly 1 (requirement 2.2):"+
						" the failure path and StopReceivingAll are two responsible parties and"+
						" neither asks whether the other already stopped this App", id, stops[id])
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Startup rollback: the StopReceiving count under all four failure modes
// (remediation requirements 2.2, 2.33, 3.12; invariant RI9)
// ---------------------------------------------------------------------------

// mgrRollbackMode is one of the four ways startup can fail.
//
// The first two are Bot.Start's own failure branches — this App's startup timer
// firing before readiness, and its first fatal *ClientError — and roll back
// through StartAll's rollback. The last two are failures main detects AROUND the
// Manager: App_Registry registration (step ⑨, before any WebSocket starts) and
// the SMTP bind (step ⑪, after every App is ready); main rolls both back through
// stopBotLayer. cmd/bot's Property 16 drives those two through main's real
// sequence; here they are driven the way main calls the Manager, so all four
// modes read the same counter from the same package.
type mgrRollbackMode string

const (
	mgrModeReadyTimeout mgrRollbackMode = "ready timeout"
	mgrModeInitialFatal mgrRollbackMode = "initial fatal websocket error"
	mgrModeRegister     mgrRollbackMode = "registration failure"
	mgrModeSMTPBind     mgrRollbackMode = "smtp bind failure"

	// mgrReadyTimeout replaces a failing App's 30 second startup budget in the
	// ready-timeout mode, through the startupTimeout field that exists for tests.
	mgrReadyTimeout = 20 * time.Millisecond
	// mgrRollbackDeadline bounds every wait on the rollback (generous: -race).
	mgrRollbackDeadline = 10 * time.Second
)

// mgrRollbackCase is one failure mode plus the Apps it fails at. For the two
// Bot-level modes these are the Apps whose startup fails (one, the other, or
// both); for the registration mode it is the App whose App_ID is already
// claimed; the SMTP bind mode fails no App.
//
// late is the per-App READY DELAY dimension of Property 16 (remediation
// requirement 2.33; landed here rather than in cmd/bot's p16Sample, Finding
// F-116): the Apps that do become ready, but only once every other App has
// settled. In a Bot-level mode that means the healthy App turns ready AFTER the
// failing App has already failed; in the SMTP bind mode it fixes the order in
// which the Apps turn ready. An App not in late is ready at once. The
// registration mode starts no App, so it has no ready delay.
type mgrRollbackCase struct {
	mode    mgrRollbackMode
	failing []string
	late    []string
}

func (c mgrRollbackCase) name() string {
	name := string(c.mode)
	if len(c.failing) > 0 {
		name += " at " + strings.Join(c.failing, "+")
	}
	if len(c.late) > 0 {
		name += " with late ready at " + strings.Join(c.late, "+")
	}
	return name
}

func (c mgrRollbackCase) botLevel() bool {
	return c.mode == mgrModeReadyTimeout || c.mode == mgrModeInitialFatal
}

func (c mgrRollbackCase) fails(id string) bool {
	return mgrContains(c.failing, id)
}

func (c mgrRollbackCase) readyLate(id string) bool {
	return mgrContains(c.late, id)
}

func mgrContains(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func mgrRollbackCases() []mgrRollbackCase {
	var cases []mgrRollbackCase
	for _, mode := range []mgrRollbackMode{mgrModeReadyTimeout, mgrModeInitialFatal} {
		for _, failing := range [][]string{{mgrAppAID}, {mgrAppBID}, {mgrAppAID, mgrAppBID}} {
			cases = append(cases, mgrRollbackCase{mode: mode, failing: failing})
			// The healthy App, when there is one, again — but turning ready only
			// after the failing App has already failed.
			var healthy []string
			for _, id := range []string{mgrAppAID, mgrAppBID} {
				if !mgrContains(failing, id) {
					healthy = append(healthy, id)
				}
			}
			if len(healthy) > 0 {
				cases = append(cases, mgrRollbackCase{mode: mode, failing: failing, late: healthy})
			}
		}
	}
	for _, id := range []string{mgrAppAID, mgrAppBID} {
		cases = append(cases, mgrRollbackCase{mode: mgrModeRegister, failing: []string{id}})
	}
	// Both Apps ready at once, then each of the two readiness orders.
	for _, late := range [][]string{nil, {mgrAppAID}, {mgrAppBID}} {
		cases = append(cases, mgrRollbackCase{mode: mgrModeSMTPBind, late: late})
	}
	return cases
}

// mgrNewManagerWithRegistry is mgrNewManager plus the App_Registry the io core
// was built with, which the registration mode needs in order to register the
// Manager's runtimes the way main does.
func mgrNewManagerWithRegistry(t *testing.T, cfg *config.Config) (*Manager, *appio.AppRegistry) {
	t.Helper()
	reg := appio.NewAppRegistry()
	m, err := NewManager(context.Background(), cfg, appio.NewWithRegistry(cfg, nil, reg), openGate())
	if err != nil {
		t.Fatalf("mgr: NewManager: %v", err)
	}
	t.Cleanup(func() {
		m.StopReceivingAll()
		m.WaitEventsZeroAll()
		m.Close()
	})
	return m, reg
}

// mgrAwaitStartup is Bot.Start without the dial: the same three-way select over
// this App's readiness signal, its first fatal error and its own startup timer,
// handing a failure to the real failStartup. Only the SDK receive loop is left
// out — it would dial the open platform — and the signals that loop would raise
// are raised by the test through signalReady / onWSError, the very callbacks
// newBot registers with the SDK.
func mgrAwaitStartup(b *Bot) error {
	timer := time.NewTimer(b.startupTimeout)
	defer timer.Stop()
	select {
	case <-b.readyCh:
		return nil
	case err := <-b.initErr:
		return b.failStartup(err)
	case <-timer.C:
		return b.failStartup(ErrWSNotReady)
	}
}

// mgrDeliverLateReadiness is the ready-delay dimension's timeline. It waits
// until every App that is NOT late has settled — a failing App has failed, a
// prompt one is ready — then checks that each late App is still starting and
// untouched by the others (still in stStarting, never stopped: requirement
// 9.10), and only then delivers its readiness through signalReady, the
// callback newBot hands the SDK for OnReady / OnReconnected. Ordering the
// readiness by channel rather than by sleeps makes "ready after the other App
// failed" a certainty rather than a likelihood.
//
// Readiness is delivered on every exit path, so a failed check never leaves an
// await running on its 30 second budget past the test.
func mgrDeliverLateReadiness(t *testing.T, m *Manager, c mgrRollbackCase, settled []chan struct{}) {
	t.Helper()
	defer func() {
		for _, id := range c.late {
			m.bots[id].signalReady()
		}
	}()

	for i, id := range m.ids {
		if c.readyLate(id) {
			continue
		}
		select {
		case <-settled[i]:
		case <-time.After(mgrRollbackDeadline):
			t.Errorf("app %s did not settle within %v", id, mgrRollbackDeadline)
			return
		}
	}
	for i, id := range m.ids {
		if !c.readyLate(id) {
			continue
		}
		b := m.bots[id]
		select {
		case <-settled[i]:
			t.Errorf("app %s finished starting before its readiness arrived", id)
			continue
		default:
		}
		if st := readyState(b.state.Load()); st != stStarting {
			t.Errorf("app %s is in state %d before its readiness arrived, want stStarting: another App's startup must not touch it (requirement 9.10)", id, st)
		}
		if n := b.StopReceivingCalls(); n != 0 {
			t.Errorf("app %s was stopped %d time(s) before its readiness arrived; another App's failure path stops only its own App (requirements 9.7, 9.10)", id, n)
		}
	}
}

// mgrStartUntilFailure drives startup to the point where c's failure is
// detected and returns the rollback the production caller runs at that point:
// StartAll's own rollback for the two Bot-level modes, main's stopBotLayer
// sequence for the other two.
func mgrStartUntilFailure(t *testing.T, m *Manager, reg *appio.AppRegistry, c mgrRollbackCase) func() {
	t.Helper()
	stopBotLayer := func() {
		m.StopReceivingAll()
		m.WaitEventsZeroAll()
		m.Close()
	}

	if c.mode == mgrModeRegister {
		// Step ⑨ with the failing App's App_ID already claimed, as in cmd/bot's
		// p16FailRegister: registration refuses the duplicate and main rolls back
		// before any WebSocket exists.
		runtimes := m.Runtimes(mgrUploadTimeout)
		for _, rt := range runtimes {
			if c.fails(rt.App.ID) {
				if err := reg.Register(&appio.AppRuntime{App: rt.App, Sender: rt.Sender}); err != nil {
					t.Fatalf("claiming app_id %q: %v", rt.App.ID, err)
				}
			}
		}
		for _, rt := range runtimes {
			if err := reg.Register(rt); err != nil {
				if !c.fails(rt.App.ID) {
					t.Fatalf("registering app %q failed unexpectedly: %v", rt.App.ID, err)
				}
				return stopBotLayer
			}
		}
		t.Fatalf("every App registered although %v was already claimed", c.failing)
	}

	// Step ⑩: every App starts concurrently, as in StartAll.
	for _, id := range m.ids {
		b := m.bots[id]
		switch {
		case !c.fails(id) && c.readyLate(id):
			// Ready only once every other App has settled (below).
		case !c.fails(id):
			b.signalReady()
		case c.mode == mgrModeReadyTimeout:
			b.startupTimeout = mgrReadyTimeout
		case c.mode == mgrModeInitialFatal:
			b.onWSError(larkws.NewClientError(1, "mgr rollback fixture: credentials rejected"))
		}
	}
	errs := make([]error, len(m.ids))
	settled := make([]chan struct{}, len(m.ids))
	var wg sync.WaitGroup
	for i, id := range m.ids {
		idx, b := i, m.bots[id]
		settled[idx] = make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(settled[idx])
			errs[idx] = mgrAwaitStartup(b)
		}()
	}
	if len(c.late) > 0 {
		mgrDeliverLateReadiness(t, m, c, settled)
	}
	wg.Wait()

	for i, id := range m.ids {
		err := errs[i]
		if !c.fails(id) {
			if err != nil {
				t.Fatalf("app %s: startup = %v, want nil (it signalled ready)", id, err)
			}
			continue
		}
		switch {
		case err == nil:
			t.Fatalf("app %s: startup succeeded, so %q is not a startup failure here", id, c.mode)
		case !strings.Contains(err.Error(), id):
			t.Errorf("app %s: startup error %q does not name the failing App (req 9.7)", id, err)
		case c.mode == mgrModeReadyTimeout && !errors.Is(err, ErrWSNotReady):
			t.Errorf("app %s: startup error = %v, want ErrWSNotReady", id, err)
		case c.mode == mgrModeInitialFatal && !errors.As(err, new(*larkws.ClientError)):
			t.Errorf("app %s: startup error = %v, want the fatal *ClientError", id, err)
		}
		if !m.bots[id].startupFailed() {
			t.Fatalf("app %s: startupFailed() = false after a failed startup", id)
		}
	}
	if c.botLevel() {
		return m.rollback
	}

	// Step ⑪: every App is ready and the SMTP port is taken.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy a port: %v", err)
	}
	defer occupied.Close()
	if l, err := net.Listen("tcp", occupied.Addr().String()); err == nil {
		l.Close()
		t.Fatalf("binding the occupied %s succeeded; the smtp bind failure cannot be reproduced", occupied.Addr())
	}
	return stopBotLayer
}

// TestManagerRollbackStopsEachAppExactlyOnceUnderEveryFailureMode is the
// counting assertion of remediation requirement 2.33 under the four failure
// modes, read through the Manager's StopReceivingCalls seam: after the rollback
// the production caller runs, EVERY App — including every App whose startup
// failed — has had StopReceiving invoked exactly once (requirement 2.2).
//
// It also holds the rollback to requirement 3.12. The release ORDER is
// unchanged: with one event in flight on EVERY App — admitted before startup
// fails, so even an App whose own failure path already closed admission still
// has one (F-115) — all Apps are stopped while the drain is still blocked, and
// the rollback returns only once those events leave. The stop EFFECT is
// unchanged: afterwards no App admits events and every App's wsCtx is
// cancelled, and a failed App stays failed and stopped even when a late
// readiness signal arrives.
//
// The cases also carry Property 16's per-App ready delay (mgrRollbackCase.late,
// F-116): a healthy App that turns ready only after the other App has already
// failed, and both readiness orders before an SMTP bind failure. The count is
// the same 1 per App whatever the order.
//
// Validates: Requirements 2.2, 2.33, 3.12
func TestManagerRollbackStopsEachAppExactlyOnceUnderEveryFailureMode(t *testing.T) {
	for _, c := range mgrRollbackCases() {
		t.Run(c.name(), func(t *testing.T) {
			m, reg := mgrNewManagerWithRegistry(t, mgrLoadConfig(t, mgrLarkAppIDA, mgrLarkAppIDB))
			want := map[string]int{mgrAppAID: 1, mgrAppBID: 1}
			if got := m.StopReceivingCalls(); !reflect.DeepEqual(got, map[string]int{mgrAppAID: 0, mgrAppBID: 0}) {
				t.Fatalf("StopReceivingCalls() = %v before startup, want every configured App at 0", got)
			}

			// One event in flight on EVERY App, admitted before startup is driven
			// to its failure, so the drain has something to wait on in every case
			// — including the two where both Apps fail at the Bot level, whose
			// failure paths close admission before the rollback begins (Finding
			// F-115: with nothing held there, the rollback could legitimately
			// return before the check below looked). A failure path only closes
			// admission; it never waits for, or releases, the events already
			// admitted, so they stay in flight until released below.
			var held []*lifecycle
			var releaseOnce sync.Once
			release := func() {
				releaseOnce.Do(func() {
					for _, lc := range held {
						lc.leave()
					}
				})
			}
			// Registered after mgrNewManagerWithRegistry's cleanup, so it runs
			// first: a failed check must not leave that teardown's drain waiting
			// on these events.
			t.Cleanup(release)
			for _, id := range m.ids {
				lc := m.bots[id].evLC
				if !lc.enter() {
					t.Fatalf("app %s refuses events before startup, but nothing can have stopped it yet", id)
				}
				held = append(held, lc)
			}

			rollback := mgrStartUntilFailure(t, m, reg, c)

			// Admission once the failure is detected: a failed App's own failure
			// path closed it, every other App still admits (nothing stopped it
			// yet). Probed with enter/leave, which leaves the held events as they
			// are.
			for _, id := range m.ids {
				lc := m.bots[id].evLC
				admits := lc.enter()
				if admits {
					lc.leave()
				}
				failedHere := c.botLevel() && c.fails(id)
				switch {
				case failedHere && admits:
					t.Errorf("app %s still admits events after its startup failed; its failure path must close admission (requirement 9.7)", id)
				case !failedHere && !admits:
					t.Fatalf("app %s refuses events before the rollback, but nothing stopped it yet", id)
				}
			}

			done := make(chan struct{})
			go func() { rollback(); close(done) }()

			// Stop first: every App is stopped while the drain still waits.
			deadline := time.Now().Add(mgrRollbackDeadline)
			for {
				stopped := true
				for _, n := range m.StopReceivingCalls() {
					stopped = stopped && n >= 1
				}
				if stopped {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("not every App was stopped within %v: StopReceivingCalls() = %v",
						mgrRollbackDeadline, m.StopReceivingCalls())
				}
				time.Sleep(time.Millisecond)
			}
			select {
			case <-done:
				t.Fatal("the rollback returned while events were still in flight: the drain did not" +
					" wait for them (requirement 3.12 / Source_Spec 9.9)")
			default:
			}
			release()
			select {
			case <-done:
			case <-time.After(mgrRollbackDeadline):
				t.Fatalf("the rollback did not return within %v after every event left", mgrRollbackDeadline)
			}

			if got := m.StopReceivingCalls(); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: StopReceivingCalls() = %v after the rollback, want %v: every App — the"+
					" failed ones included — is stopped exactly once (requirement 2.2)", c.mode, got, want)
			}

			// The stop effect is unchanged (requirement 3.12).
			for _, id := range m.ids {
				b := m.bots[id]
				if b.evLC.enter() {
					b.evLC.leave()
					t.Errorf("app %s admits events after the rollback, want admission closed", id)
				}
				if b.wsCtx.Err() == nil {
					t.Errorf("app %s: wsCtx is still live after the rollback, want its WebSocket torn down", id)
				}
				if !c.botLevel() || !c.fails(id) {
					continue
				}
				b.signalReady() // a late OnReady / OnReconnected
				if !b.startupFailed() {
					t.Errorf("app %s left stFailed after a late readiness signal", id)
				}
				select {
				case <-b.readyCh:
					t.Errorf("app %s: a late readiness signal closed readyCh on a failed App", id)
				default:
				}
				if b.evLC.enter() {
					b.evLC.leave()
					t.Errorf("app %s admits events after a late readiness signal, want it to stay stopped", id)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Concurrent fatal WebSocket errors: one graceful exit, every other App logged
// (remediation requirement 2.18; Source_Spec requirements 2.7, 2.13, 9.8)
// ---------------------------------------------------------------------------

// mgrFatalApp is one App of the concurrent-fatal fixture.
type mgrFatalApp struct {
	id   string
	name string
}

// mgrFatalApps are the Apps whose fatal errors race, in App_ID byte order (the
// order cfg.Apps() returns). The App_IDs defeat any substring-based attribution:
// "a" is a proper prefix of "ab" and "abc", "ab" of "abc", "b" of "ba", and every
// one-byte id also occurs inside a longer one. The names carry the two shapes
// that would corrupt a bare `app_name=` value — whitespace, and an
// `app=<neighbour>` naming ANOTHER App of the same race, which unquoted would give
// the line a second `app` key. Two Apps have no name, so their lines carry no
// app_name key at all (requirement 3.17).
var mgrFatalApps = []mgrFatalApp{
	{"a", "ops app=ab x"},
	{"ab", ""},
	{"abc", "Manager Fatal ABC"},
	{"b", "团队 app=ba"},
	{"ba", ""},
}

const (
	// mgrFatalRounds is how many independent races the test runs. Every round
	// uses a fresh Manager (the latch belongs to one Manager and never re-arms),
	// so each round is another chance for a different forwarder to win it.
	mgrFatalRounds = 32

	// mgrFatalWinMarker / mgrFatalLoseMarker are the fixed message fragments of
	// deliverFatal's two log lines. They decide only a line's KIND; which App a
	// line belongs to is decided by parsing its `app` key, never by a substring.
	mgrFatalWinMarker  = " fatal websocket error, triggering graceful shutdown: "
	mgrFatalLoseMarker = " fatal websocket error (shutdown already triggered, ignored): "

	// mgrFatalMsg is the message of every injected *ClientError. It carries no
	// '=' so it cannot contribute a field to the line; the per-App CODE is what
	// makes each App's error text unique.
	mgrFatalMsg = "mgr fatal fixture credentials rejected"

	// mgrFatalDeadline bounds every wait for the fan-in (generous: -race slows
	// scheduling down); mgrFatalQuiet is how long the channel must then stay
	// empty before teardown makes its emptiness final.
	mgrFatalDeadline = 10 * time.Second
	mgrFatalQuiet    = 20 * time.Millisecond
)

// The two kinds of fatal line deliverFatal writes.
const (
	mgrFatalTrigger = "triggering graceful shutdown"
	mgrFatalIgnored = "shutdown already triggered, ignored"
)

// mgrFatalConfigJSON renders the fixture as an N-App configuration. Every App has
// its own credentials, domains and (alternating) platform; every value is written
// with %q, so no fixture entry can produce malformed JSON.
func mgrFatalConfigJSON(dataDir string, apps []mgrFatalApp) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"default_lang":%q,"data_dir":%q,"mail_domain":%q,"apps":[`,
		config.LangEN, dataDir, "mx.mgr-fatal.test")
	for i, app := range apps {
		if i > 0 {
			b.WriteString(",")
		}
		platform := config.PlatformFeishu
		if i%2 == 1 {
			platform = config.PlatformLark
		}
		fmt.Fprintf(&b, `{"id":%q,"name":%q,"platform":%q,"mail_domain":%q,"default_mail_domain":%q,`+
			`"app_id":%q,"app_secret":%q,"verification_token":%q}`,
			app.id, app.name, platform,
			fmt.Sprintf("f%d.mgr.test", i), fmt.Sprintf("f%d.alloc.mgr.test", i),
			fmt.Sprintf("cli_mgr_fatal_%d", i), fmt.Sprintf("secret-mgr-fatal-%d", i),
			fmt.Sprintf("token-mgr-fatal-%d", i))
	}
	b.WriteString(`]}`)
	return b.String()
}

// mgrFatalLoadConfig loads the fixture through the real config.Load and checks
// the properties the assertions depend on, so a later edit of mgrFatalApps
// cannot quietly turn the attribution checks into ones a substring match would
// also pass.
func mgrFatalLoadConfig(t *testing.T) *config.Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	body := mgrFatalConfigJSON(filepath.ToSlash(t.TempDir()), mgrFatalApps)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("mgr fatal: write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("mgr fatal: config.Load: %v", err)
	}

	ids := cfg.AppIDs()
	want := make([]string, 0, len(mgrFatalApps))
	for _, app := range mgrFatalApps {
		want = append(want, app.id)
	}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("fixture drift: cfg.AppIDs() = %q, want %q", ids, want)
	}
	if len(ids) < 3 {
		t.Fatalf("fixture drift: %d Apps, want at least 3 so the race has several losers", len(ids))
	}
	prefixPair, forgedName := false, false
	for _, x := range mgrFatalApps {
		for _, y := range mgrFatalApps {
			if x.id != y.id && strings.HasPrefix(y.id, x.id) {
				prefixPair = true
			}
			if x.id != y.id && strings.Contains(x.name, " ") && strings.Contains(x.name, "app="+y.id) {
				forgedName = true
			}
		}
	}
	if !prefixPair {
		t.Fatal("fixture drift: no App_ID is a proper prefix of another, so substring attribution would not be caught")
	}
	if !forgedName {
		t.Fatal("fixture drift: no App name contains whitespace and another App's app=<id>," +
			" so a bare app_name value would not be caught")
	}
	return cfg
}

// mgrFatalAwaitEntries polls the capture until it holds at least n entries or
// the deadline passes, and returns what it holds at that moment.
func mgrFatalAwaitEntries(logs *testutil.LogBuffer, n int) []string {
	deadline := time.Now().Add(mgrFatalDeadline)
	for {
		entries := logs.Entries()
		if len(entries) >= n || time.Now().After(deadline) {
			return entries
		}
		time.Sleep(time.Millisecond)
	}
}

// mgrFatalKind classifies a line by deliverFatal's message text. A line carrying
// neither marker, or both, is unclassified.
func mgrFatalKind(entry string) string {
	win := strings.Contains(entry, mgrFatalWinMarker)
	lose := strings.Contains(entry, mgrFatalLoseMarker)
	switch {
	case win && !lose:
		return mgrFatalTrigger
	case lose && !win:
		return mgrFatalIgnored
	}
	return "unclassified"
}

// mgrFatalCountLines counts the entries that are fatal lines of either kind.
func mgrFatalCountLines(entries []string) int {
	n := 0
	for _, entry := range entries {
		if mgrFatalKind(entry) != "unclassified" {
			n++
		}
	}
	return n
}

// mgrFatalRound runs ONE race on a fresh Manager and returns the App_ID whose
// error won the latch ("" when the round failed before identifying one).
//
// Every App's fatal *ClientError enters through Bot.onWSError — the callback the
// SDK invokes — released for all Apps at once by a barrier. From there each
// App's own forwarder goroutine (NewManager starts one per Bot) carries it to
// deliverFatal, so the N forwarders genuinely contend on the one fatalOne latch.
func mgrFatalRound(t *testing.T, cfg *config.Config) string {
	// Not a t.Helper: this IS the round's body, so a failure should name the
	// assertion's own line rather than the t.Run call.
	//
	// Captured BEFORE the Manager exists, so the capture's cleanup (registered
	// first) runs after the Manager's teardown and no forwarder can still be
	// logging when the standard logger is restored.
	logs := testutil.CaptureLogs(t)
	m := mgrNewManager(t, cfg)

	ids := cfg.AppIDs()
	injected := make(map[string]*larkws.ClientError, len(ids))
	bots := make(map[string]*Bot, len(ids))
	for i, id := range ids {
		injected[id] = larkws.NewClientError(1001+i, mgrFatalMsg)
		bots[id] = mgrBot(t, m, id)
	}

	logs.Reset() // only the race window is under test
	start := make(chan struct{})
	var armed, fired sync.WaitGroup
	for _, id := range ids {
		b, cause := bots[id], injected[id]
		armed.Add(1)
		fired.Add(1)
		go func() {
			defer fired.Done()
			armed.Done()
			<-start
			b.onWSError(cause)
		}()
	}
	armed.Wait()
	close(start)
	fired.Wait()

	// (1) Errors() delivers a value, and that value is ONE App's own error, named
	// by that App_ID. Identity (errors.Is on the injected pointer) decides which
	// App won; the text is then compared whole, not searched.
	var got error
	select {
	case got = <-m.Errors():
	case <-time.After(mgrFatalDeadline):
		t.Fatalf("%d Apps reported a fatal WebSocket error, but Errors() delivered nothing within %v"+
			" (requirement 9.8: the first one must trigger the graceful exit)", len(ids), mgrFatalDeadline)
	}
	winner := ""
	for _, id := range ids {
		if !errors.Is(got, injected[id]) {
			continue
		}
		if winner != "" {
			t.Errorf("the delivered error %q wraps the errors of both %q and %q", got, winner, id)
		}
		winner = id
	}
	if winner == "" {
		t.Fatalf("Errors() delivered %q, which wraps none of the %d injected errors", got, len(ids))
	}
	if want := fmt.Sprintf("lark: app %s fatal websocket error: %v", winner, injected[winner]); got.Error() != want {
		t.Errorf("delivered error text = %q, want %q (the App_ID travels with the error, requirement 9.8)",
			got.Error(), want)
	}

	// (2) Every App's report is logged exactly once. Once all N lines are there,
	// all N deliverFatal calls have returned, so nothing can reach Errors() any
	// more: a second value arriving now is a second graceful-exit trigger.
	entries := mgrFatalAwaitEntries(logs, len(ids))
	select {
	case extra := <-m.Errors():
		t.Errorf("Errors() delivered a second value %q after %q: the graceful exit would be triggered"+
			" twice (requirement 9.8)", extra, got)
	case <-time.After(mgrFatalQuiet):
	}

	// Production teardown order. Close waits for every forwarder, so after it the
	// channel's content is final and must still be empty.
	m.StopReceivingAll()
	m.WaitEventsZeroAll()
	m.Close()
	select {
	case extra := <-m.Errors():
		t.Errorf("after teardown Errors() still held %q: a second graceful-exit trigger (requirement 9.8)", extra)
	default:
	}
	if n := mgrFatalCountLines(logs.Entries()); n != len(ids) {
		t.Errorf("after teardown the capture holds %d fatal lines, want exactly %d (one per report)", n, len(ids))
	}

	// (3) The race window logged exactly one line per App and nothing else.
	if len(entries) != len(ids) {
		t.Errorf("the race window logged %d entries, want exactly %d (one per App's report):\n%s",
			len(entries), len(ids), strings.Join(entries, "\n"))
	}
	kinds := make(map[string][]string, len(ids))
	triggers := 0
	for _, entry := range entries {
		if strings.ContainsAny(entry, "\r\n") {
			t.Errorf("fatal entry spans more than one line: %q", entry)
			continue
		}
		fields := testutil.ParseLogFieldsMulti(entry)
		apps := fields["app"]
		if len(apps) != 1 {
			t.Errorf("line %q parses %d app values %q, want exactly 1 (requirement 14.1)", entry, len(apps), apps)
			continue
		}
		id := apps[0]
		app, ok := cfg.App(id)
		if !ok {
			t.Errorf("line %q is attributed to app=%q, which is not an App of this race", entry, id)
			continue
		}
		if _, anomalies := testutil.ParseLogFieldsStrict(entry); len(anomalies) != 0 {
			t.Errorf("line %q has %d parse anomalies, want 0: %v", entry, len(anomalies), anomalies)
		}
		if prefix := "lark: " + app.LogTag() + " "; !strings.HasPrefix(entry, prefix) {
			t.Errorf("line %q does not start with %q (requirement 3.15)", entry, prefix)
		}
		names := fields["app_name"]
		switch {
		case app.Name == "" && len(names) != 0:
			t.Errorf("line %q of unnamed app %s carries app_name %q, want no app_name key (requirement 3.17)",
				entry, id, names)
		case app.Name != "" && (len(names) != 1 || names[0] != app.Name):
			t.Errorf("line %q of app %s parses app_name %q, want exactly [%q]", entry, id, names, app.Name)
		}
		// The line reports THIS App's own error, not a neighbour's.
		if suffix := ": " + injected[id].Error(); !strings.HasSuffix(entry, suffix) {
			t.Errorf("line %q of app %s does not end with its own error %q", entry, id, suffix)
		}
		kind := mgrFatalKind(entry)
		if kind == mgrFatalTrigger {
			triggers++
		}
		kinds[id] = append(kinds[id], kind)
	}

	// (4) The graceful exit was triggered exactly once, by the App whose error
	// Errors() delivered; every other App got exactly one "ignored" line.
	if triggers != 1 {
		t.Errorf("%d lines report %q, want exactly 1 (requirement 9.8)", triggers, mgrFatalTrigger)
	}
	for _, id := range ids {
		want := mgrFatalIgnored
		if id == winner {
			want = mgrFatalTrigger
		}
		if lines := kinds[id]; len(lines) != 1 || lines[0] != want {
			t.Errorf("app %s (winner %s): fatal lines attributed by app= are %q, want exactly [%q]"+
				" (requirement 9.8: one exit, every other App logged with its App_ID)", id, winner, lines, want)
		}
	}
	return winner
}

// TestManagerConcurrentFatalWebSocketErrorsTriggerOneGracefulExit pins the
// single-exit latch under a genuine race (remediation requirement 2.18): when
// several Apps report a fatal WebSocket error at the same moment,
//
//   - Manager.Errors() delivers EXACTLY ONE value — the error of one of those
//     Apps, named by its App_ID — and no second value ever follows;
//   - that App's line is the only "triggering graceful shutdown" line;
//   - every OTHER App produces exactly one "ignored" line attributed to it by its
//     parsed `app` key (ParseLogFieldsMulti: exactly one value, equal to the
//     App_ID), and every such line parses with zero anomalies.
//
// "The graceful exit is triggered" is observed where main observes it: main's
// select takes ONE value from Errors() and runs gracefulShutdown, and the
// Manager's only way to put a value there is the send inside fatalOne. One value
// over the Manager's whole lifetime (checked again after Close has joined every
// forwarder) is therefore one exit.
//
// Which App wins is up to the scheduler, so it is never predicted: the test
// identifies the winner from the delivered error and checks that the logs agree.
// The race is repeated on fresh Managers to exercise different interleavings;
// run it under -race, which is the command requirement 2.18 names.
//
// Validates: Requirements 2.18, 3.4
func TestManagerConcurrentFatalWebSocketErrorsTriggerOneGracefulExit(t *testing.T) {
	cfg := mgrFatalLoadConfig(t)
	wins := make(map[string]int)
	for round := 0; round < mgrFatalRounds; round++ {
		t.Run(fmt.Sprintf("round_%02d", round), func(t *testing.T) {
			if w := mgrFatalRound(t, cfg); w != "" {
				wins[w]++
			}
		})
	}
	t.Logf("latch winners over %d rounds: %v", mgrFatalRounds, wins)
}
