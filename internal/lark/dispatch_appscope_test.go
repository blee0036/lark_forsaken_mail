package lark

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/testutil"
)

// This file owns Property 14 — "event attribution and dedup-key isolation".
//
// One property run asserts four claims on every sample:
//
//	(a) EXACTLY ONCE PER KEY. The same (App_ID, event_id) is business-processed at
//	    most once no matter how often it arrives, and every later arrival returns
//	    the SAME result — a card callback replays the identical response object
//	    (requirement 9.4, main spec requirement 16).
//	(b) APP ISOLATION. One event_id arriving on two different Apps' connections is
//	    processed once per App, and no App ever answers with another App's
//	    response (requirement 9.4).
//	(c) NO event_id ⇒ PASS-THROUGH. An empty event_id is not dedupable: every
//	    arrival is processed again (main spec requirement 16.8).
//	(d) FOREIGN PAYLOAD IDENTIFIER. When the payload's Lark app id is non-empty and
//	    differs from the receiving connection's Lark_App_ID, nothing is processed
//	    and nothing is sent, ONE warning names the App_ID, the payload identifier
//	    and the connection's Lark_App_ID, and the (App_ID, event_id) is finalized
//	    as DONE — so a replay of that key answers with the same refusal instead of
//	    a retryable error (requirement 9.3). Neither that warning nor anything else
//	    logged for the arrival carries an 8-byte window of any App's app_secret,
//	    verification_token, encrypt_key or upload_token (requirements 2.28, 14.4).
//
// TestDispatchRefusalLinesCarryNoCredentialWindow, at the end of this file,
// applies the same window judgement deterministically to every refusal the
// wrappers produce — the foreign payload above plus the two logReject reasons
// of the wrappers' gate checks — under a name the observation command of
// requirement 2.28 (`-run '^TestDispatch|^TestTrustedSource'`) selects.
//
// How the world is built: a sample is a two-to-four-App deployment wired the way
// the Bot_Manager wires it — ONE open Startup_Gate, ONE dedup cache and ONE
// pending-broadcast store shared by every Bot, everything else per App. Events
// travel through the production wrappers (wrapEvent / wrapCardEvent, i.e. the
// gates plus guardErr / guardCard plus payloadAppMatches) around a STUB business
// handler, so "was this event business-processed" is observed directly instead of
// inferred. The stub also sends through THIS App's Sender, which gives
// requirement 9.3's "no business processing, no message sent" a second,
// independent observation and keeps the Sender assertion non-vacuous: a processed
// arrival really does record a send.
//
// No database is needed: whether the business handler then writes the right rows
// is the subject of other properties, and leaving it out keeps the per-sample cost
// low enough to run the sequence, the cross-App sweep and a concurrent burst on
// every one of the 100 samples.
//
// Log judgements parse `key=value` fields and compare for EQUALITY
// (testutil.ParseLogFields), never with strings.Contains: a valid App_ID may be a
// single byte, so a substring judgement would match inside other identifiers
// (requirement 15.26).
//
// The event kinds, the distinct-App_ID draw and the failure formatter are reused
// from startup_gate_test.go (sgEventKind, sgDrawDistinct, sgDrawString, sgFailf):
// both properties dispatch the same three subscribed events over the same App
// shapes, so one definition stays authoritative.

// ---------------------------------------------------------------------------
// Bounds, pools and fixed identities
// ---------------------------------------------------------------------------

const (
	// daMinApps / daMaxApps are Property 14's App-count range. Two is the minimum
	// that can express "the same event_id on two connections".
	daMinApps = 2
	daMaxApps = 4

	// daMinEventIDs / daMaxEventIDs bound the event_id candidate pool a sample
	// draws its arrivals from. A small pool is the point: it forces repeats, which
	// is what makes claims (a) and (c) observable.
	daMinEventIDs = 1
	daMaxEventIDs = 5

	// daMinArrivals / daMaxArrivals bound the arrival sequence.
	daMinArrivals = 1
	daMaxArrivals = 30

	// daMinSuccessfulTests is the number of samples the property must survive.
	daMinSuccessfulTests = 100

	// daConcurrentArrivals is how many arrivals of ONE key race per App in the
	// concurrent burst, exercising the InFlight/Wait path of the dedup guard.
	daConcurrentArrivals = 4

	// daSharedEventID is the event_id used by the cross-App sweep: one id, every
	// App's connection.
	daSharedEventID = "da-shared"

	// daConcEventID is the event_id used by the concurrent burst.
	daConcEventID = "da-conc"

	// daOperator is the trusted event sender. The stub handler needs no identity
	// checks, so one open_id shared by every App is enough.
	daOperator = "ou_da_operator"

	// daRandomCharset / daMaxRandomLen shape the "random identifier" payload
	// variant.
	daRandomCharset = "abcdefghijklmnopqrstuvwxyz0123456789-_"
	daMaxRandomLen  = 12
)

// daLarkAppID is the Lark_App_ID of the App at index i. Deriving it from the
// index (not from the generated App_ID) keeps the two identifier spaces disjoint,
// so an assertion on `conn_lark_app_id=` can never be satisfied by an App_ID.
func daLarkAppID(i int) string { return fmt.Sprintf("cli_da_%d", i) }

// daApp builds the immutable App snapshot for index i, carrying creds in all
// four credential fields (rejCredentialFields order). creds come from
// rejDrawCredentials, whose consecutive draws are character-disjoint, so no two
// Apps share a credential (requirement 9.1) and every credential is a
// high-entropy sample the 8-byte window judgement can search for (requirements
// 2.28, 14.4). The upload pair is completed with a URL because requirement 2.5
// never lets upload_token stand alone. The platform alternates so a sample is a
// cross-platform deployment.
func daApp(i int, id string, creds [4]string) config.App {
	platform := config.PlatformFeishu
	if i%2 == 1 {
		platform = config.PlatformLark
	}
	return config.App{
		ID:                id,
		Name:              fmt.Sprintf("da-app-%d", i),
		Platform:          platform,
		MailDomain:        fmt.Sprintf("da%d.mx.test", i),
		DefaultMailDomain: fmt.Sprintf("da%d.alloc.test", i),
		LarkAppID:         daLarkAppID(i),
		AppSecret:         config.NewCredential(creds[0]),
		VerificationToken: config.NewCredential(creds[1]),
		EncryptKey:        config.NewCredential(creds[2]),
		AdminOpenID:       daOperator,
		UploadURL:         fmt.Sprintf("https://da%d.upload.test", i),
		UploadToken:       config.NewCredential(creds[3]),
	}
}

// ---------------------------------------------------------------------------
// Credential samples for the refusal-line window judgement (requirements 2.28,
// 3.22, 14.4). Shared with trusted_source_test.go, whose refusal scenario is
// judged the same way.
// ---------------------------------------------------------------------------

// rejCredentialSeed fixes the RNG of the deterministic refusal tests. GenSecret
// hands out its disjoint alphabets from a process-wide counter, so the exact
// bytes also depend on how many secrets were drawn before; no assertion depends
// on the bytes, only on the samples being high-entropy and pairwise disjoint.
const rejCredentialSeed = 0x2E1EC7

// rejCredentialFields names the four credential classes in the order every
// [4]string of credentials in this package's refusal tests holds them.
var rejCredentialFields = [4]string{"app_secret", "verification_token", "encrypt_key", "upload_token"}

// rejFixedParams returns generator parameters seeded with rejCredentialSeed.
func rejFixedParams() *gopter.GenParameters {
	params := gopter.DefaultGenParameters()
	params.Rng = rand.New(rand.NewSource(rejCredentialSeed))
	return params
}

// rejDrawCredentials draws one App's four credentials from testutil.GenSecret,
// consuming params' RNG so a property sample carries its own samples. Any run of
// at most 22 consecutive draws uses pairwise-disjoint alphabets — more than the
// 4 Apps x 4 fields any sample here needs — so no window of one credential can
// be mistaken for a window of another. A failed draw yields "", which
// rejCheckCarries rejects rather than letting the window search skip it.
func rejDrawCredentials(params *gopter.GenParameters) [4]string {
	g := testutil.GenSecret()
	var out [4]string
	for i := range out {
		out[i] = sgDrawString(params, g)
	}
	return out
}

// rejFlatten lists every credential of every App, for a window search that must
// find a leak of ANY App's value — a foreign payload names another App, so its
// credentials are exactly as forbidden on the refusal line as the receiving
// App's own.
func rejFlatten(creds [][4]string) []string {
	out := make([]string, 0, 4*len(creds))
	for _, c := range creds {
		out = append(out, c[:]...)
	}
	return out
}

// rejCheckCarries is the anti-vacuity guard of the window judgement: the Bot
// whose refusal line is scanned must hold every sample, byte for byte, in the
// App snapshot its log tag is rendered from, and every sample must be at least
// testutil.MinSecretLen bytes. Otherwise a clean scan could simply mean the
// credential never reached the path. The message names only lengths, never a
// credential value.
func rejCheckCarries(b *Bot, creds [4]string) string {
	got := [4]string{
		b.app.AppSecret.Reveal(), b.app.VerificationToken.Reveal(),
		b.app.EncryptKey.Reveal(), b.app.UploadToken.Reveal(),
	}
	for i, want := range creds {
		if len(want) < testutil.MinSecretLen {
			return sgFailf("app %q: the %s sample is %d bytes, want at least %d: the window search "+
				"would prove nothing about it", b.app.ID, rejCredentialFields[i], len(want), testutil.MinSecretLen)
		}
		if got[i] != want {
			return sgFailf("app %q: the Bot holds a %d-byte %s, want the %d-byte sample: the refusal path "+
				"never carried the credential being searched for", b.app.ID, len(got[i]), rejCredentialFields[i], len(want))
		}
	}
	return ""
}

// rejLeakRecorder is a testing.TB whose Errorf records instead of failing. It
// hands the verdict of the real, exported testutil.AssertNoSecretSubstring back
// to gopter as a counterexample string instead of failing the test outside the
// property's reporting. Everything else goes to the embedded TB.
type rejLeakRecorder struct {
	testing.TB
	reports []string
}

func (r *rejLeakRecorder) Errorf(format string, args ...any) {
	r.reports = append(r.reports, fmt.Sprintf(format, args...))
}

// rejScanRefusal applies requirement 14.4's 8-byte window judgement to one
// refusal: the refusal line itself, then everything captured while the event was
// handled (requirement 3.22: "any log line"). Each surface is searched by its own
// AssertNoSecretSubstring call so a report names which one leaked. It returns ""
// when neither surface carries a window of any secret.
//
// The caller has already proved the refusal line exists (exactly one line with a
// `reject` field), so the first surface is never empty.
func rejScanRefusal(t testing.TB, line string, captured []string, secrets []string) string {
	t.Helper()
	surfaces := []struct{ label, text string }{
		{"refusal line", line},
		{"captured log output", strings.Join(captured, "\n")},
	}
	var leaks []string
	for _, s := range surfaces {
		rec := &rejLeakRecorder{TB: t}
		testutil.AssertNoSecretSubstring(rec, s.text, secrets...)
		for _, report := range rec.reports {
			leaks = append(leaks, s.label+": "+report)
		}
	}
	if len(leaks) == 0 {
		return ""
	}
	return sgFailf("credential window(s) on the refusal path:\n%s", strings.Join(leaks, "\n"))
}

// ---------------------------------------------------------------------------
// Scenario
// ---------------------------------------------------------------------------

// daPayload names one of the four payload-identifier variants of the generator.
type daPayload int

const (
	daPayloadMatch  daPayload = iota // equals the receiving connection's Lark_App_ID
	daPayloadEmpty                   // absent identifier: NOT a mismatch (requirement 9.3)
	daPayloadOther                   // another App's Lark_App_ID: the dangerous case
	daPayloadRandom                  // an arbitrary identifier belonging to no App
)

func (p daPayload) String() string {
	switch p {
	case daPayloadMatch:
		return "match"
	case daPayloadEmpty:
		return "empty"
	case daPayloadOther:
		return "other-app"
	default:
		return "random"
	}
}

// daArrival is one inbound frame: the connection that received it, its event_id,
// and the Lark app id its payload claims.
type daArrival struct {
	Kind    sgEventKind
	App     int       // index into the fixture's Apps: the receiving connection
	EventID string    // drawn from the sample's pool, "" included
	Payload daPayload // which identifier variant the payload carries
	Other   int       // for daPayloadOther: the App whose Lark_App_ID is claimed
	Random  string    // for daPayloadRandom: the claimed identifier
}

// daScenario is one sample: the App set, the event_id pool and the arrival
// sequence drawn from it, plus each App's four credential samples
// (Credentials[i] belongs to AppIDs[i]).
type daScenario struct {
	AppIDs      []string
	EventIDs    []string
	Arrivals    []daArrival
	Credentials [][4]string
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// daHandlers holds one App's three wrapped entry points, built exactly as
// buildDispatcher builds them but around stub business handlers.
type daHandlers struct {
	msg  func(context.Context, *larkim.P2MessageReceiveV1) error
	menu func(context.Context, *larkapplication.P2BotMenuV6) error
	card func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error)
}

// daRuns counts business-handler invocations per (App index, event_id). It is
// mutex-guarded because the concurrent burst dispatches from several goroutines.
type daRuns struct {
	mu     sync.Mutex
	counts map[string]int
}

// add records one invocation and returns the new count for that key.
func (r *daRuns) add(appIdx int, eventID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := daKey(appIdx, eventID)
	r.counts[key]++
	return r.counts[key]
}

// count reads the invocation count for one key.
func (r *daRuns) count(appIdx int, eventID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[daKey(appIdx, eventID)]
}

// daKey is the (App index, event_id) pair used by both the observation counters
// and the expectation model. NUL separates the parts, so no App index / event_id
// combination can collide with another.
func daKey(appIdx int, eventID string) string { return fmt.Sprintf("%d\x00%s", appIdx, eventID) }

// daFixture is one sample's deployment: the Apps, one Bot each sharing the
// process-level collaborators, a recording Sender per App, and the wrapped
// handlers events are dispatched through.
type daFixture struct {
	apps    []config.App
	bots    []*Bot
	recs    []*recordedSends
	hs      []daHandlers
	cache   *dedup.Cache
	runs    *daRuns
	creds   [][4]string // creds[i] are App i's four credential samples
	secrets []string    // every App's credentials, for the window judgement
}

// newDaFixture builds one sample's world over gate, App i carrying creds[i]. The
// property passes an OPEN gate and closes no App's admission gate, so the only
// thing that can refuse an event is the dedup guard or the payload identity check
// — which is what this property is about; the deterministic refusal test also
// builds it over a closed gate.
func newDaFixture(t *testing.T, appIDs []string, creds [][4]string, gate *StartupGate) *daFixture {
	t.Helper()

	// The dedup cache is created here rather than through newSharedDeps(t) because
	// a property run builds one world per sample: its janitor must stop when the
	// sample ends, not at the end of the whole test.
	cache := dedup.New(dedupMaxEntries, dedupTTL)
	shared := sharedDeps{
		Dedup:     cache,
		PendingBc: newPendingBroadcastStore(maxPendingPerApp, pendingBroadcastTTL),
	}

	fx := &daFixture{
		cache: cache, runs: &daRuns{counts: make(map[string]int)},
		creds: creds, secrets: rejFlatten(creds),
	}
	for i, id := range appIDs {
		app := daApp(i, id, creds[i])
		b := newBotWith(t, app, gate, shared)
		rec := &recordedSends{}
		b.sender = recordingSender(rec)
		fx.apps = append(fx.apps, app)
		fx.bots = append(fx.bots, b)
		fx.recs = append(fx.recs, rec)
	}
	for i := range fx.bots {
		fx.hs = append(fx.hs, fx.newHandlers(i))
	}
	return fx
}

// close releases the sample's world.
func (fx *daFixture) close() {
	if fx.cache != nil {
		fx.cache.Close()
	}
}

// checkCredentials is rejCheckCarries over every Bot of the sample.
func (fx *daFixture) checkCredentials() string {
	for i, b := range fx.bots {
		if msg := rejCheckCarries(b, fx.creds[i]); msg != "" {
			return msg
		}
	}
	return ""
}

// newHandlers wraps the stub business handlers of one App in the production
// wrappers. The card stub returns a FRESH response carrying a unique toast, so
// "the replay returned the same response" is a real object-identity claim rather
// than a comparison of two indistinguishable zero values.
func (fx *daFixture) newHandlers(appIdx int) daHandlers {
	b := fx.bots[appIdx]
	return daHandlers{
		msg: wrapEvent(b, func(ctx context.Context, ev *larkim.P2MessageReceiveV1) (dedup.Outcome, error) {
			fx.business(ctx, appIdx, ev)
			return dedup.Committed, nil
		}),
		menu: wrapEvent(b, func(ctx context.Context, ev *larkapplication.P2BotMenuV6) (dedup.Outcome, error) {
			fx.business(ctx, appIdx, ev)
			return dedup.Committed, nil
		}),
		card: b.wrapCardEvent(func(ctx context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, dedup.Outcome, error) {
			n := fx.business(ctx, appIdx, ev)
			return &callback.CardActionTriggerResponse{
				Toast: &callback.Toast{
					Type:    "info",
					Content: fmt.Sprintf("da-card app=%d run=%d", appIdx, n),
				},
			}, dedup.Committed, nil
		}),
	}
}

// business stands in for real business processing: it records the invocation
// under this event's (App_ID, event_id) key and sends a message through THIS
// App's Sender.
func (fx *daFixture) business(ctx context.Context, appIdx int, ev any) int {
	n := fx.runs.add(appIdx, eventID(ev))
	_ = fx.bots[appIdx].sender.SendText(ctx, daOperator, "da business")
	return n
}

// payloadID resolves an arrival's payload identifier against the sample's Apps.
func (fx *daFixture) payloadID(a daArrival) string {
	switch a.Payload {
	case daPayloadMatch:
		return fx.apps[a.App].LarkAppID
	case daPayloadEmpty:
		return ""
	case daPayloadOther:
		return fx.apps[a.Other].LarkAppID
	default:
		return a.Random
	}
}

// dispatch sends one arrival through the receiving App's wrapper chain. Only the
// card kind can return a response.
func (fx *daFixture) dispatch(ctx context.Context, a daArrival) (*callback.CardActionTriggerResponse, error) {
	payload := fx.payloadID(a)
	switch a.Kind {
	case sgKindMessage:
		return nil, fx.hs[a.App].msg(ctx, lcMsgFrom(a.EventID, payload))
	case sgKindMenu:
		return nil, fx.hs[a.App].menu(ctx, daMenuFrom(a.EventID, payload))
	default:
		return fx.hs[a.App].card(ctx, lcCardFrom(a.EventID, payload))
	}
}

// daMenuFrom builds a bot-menu event whose payload header carries larkAppID. It
// is the menu counterpart of bot_test.go's lcMsgFrom / lcCardFrom, which the
// header-only builders there do not provide for menus.
func daMenuFrom(id, larkAppID string) *larkapplication.P2BotMenuV6 {
	return &larkapplication.P2BotMenuV6{
		EventV2Base: &larkevent.EventV2Base{
			Header: &larkevent.EventHeader{EventID: id, AppID: larkAppID},
		},
	}
}

// ---------------------------------------------------------------------------
// Expectation model
// ---------------------------------------------------------------------------

// daKeyState is what the model remembers about one (App_ID, event_id): which key
// it is, whether it has been finalized, whether the finalizing arrival was
// refused for a foreign payload identifier, and the response a replay must
// mirror.
type daKeyState struct {
	appIdx  int
	eventID string
	done    bool
	refused bool
	card    *callback.CardActionTriggerResponse
}

// ---------------------------------------------------------------------------
// Generator
// ---------------------------------------------------------------------------

// daGenScenario draws one daScenario from the gopter RNG, so a sample is
// reproducible from its seed. No shrinker is attached: a shrunk scenario whose
// App list or event_id pool no longer covers the arrivals' indices could not
// express the property at all.
func daGenScenario() gopter.Gen {
	appIDGen := testutil.GenAppID()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(daDrawScenario(params, appIDGen), gopter.NoShrinker)
	}
}

// daDrawScenario draws the App count and App_IDs, the event_id pool, and the
// arrival sequence over them.
func daDrawScenario(params *gopter.GenParameters, appIDGen gopter.Gen) daScenario {
	rng := params.Rng
	n := daMinApps + rng.Intn(daMaxApps-daMinApps+1)

	s := daScenario{
		// sgDrawDistinct guarantees distinct App_IDs: the configuration rejects a
		// duplicate `id` (requirement 2.2), and an assertion that parses
		// `app=<App_ID>` out of a log line can only attribute a refusal when they
		// differ.
		AppIDs:   sgDrawDistinct(params, appIDGen, n),
		EventIDs: daDrawEventIDs(params),
	}

	count := daMinArrivals + rng.Intn(daMaxArrivals-daMinArrivals+1)
	s.Arrivals = make([]daArrival, 0, count)
	for i := 0; i < count; i++ {
		a := daArrival{
			Kind:    sgEventKind(rng.Intn(len(sgEventKinds))),
			App:     rng.Intn(n),
			EventID: s.EventIDs[rng.Intn(len(s.EventIDs))],
			Payload: daPayload(rng.Intn(4)),
		}
		// The "other App" is any App but the receiving one, so this variant is
		// always a genuine mismatch.
		a.Other = (a.App + 1 + rng.Intn(n-1)) % n
		a.Random = daDrawRandomID(params, n)
		s.Arrivals = append(s.Arrivals, a)
	}
	// The credentials are drawn LAST so every other dimension consumes the RNG
	// exactly as before they existed: a given seed still yields the same Apps,
	// event_ids and arrivals.
	for i := 0; i < n; i++ {
		s.Credentials = append(s.Credentials, rejDrawCredentials(params))
	}
	return s
}

// daDrawEventIDs draws the candidate pool: one to five ids, with the empty id
// included about half the time so the non-dedupable pass-through path is
// exercised without crowding out the dedupable one.
func daDrawEventIDs(params *gopter.GenParameters) []string {
	rng := params.Rng
	n := daMinEventIDs + rng.Intn(daMaxEventIDs-daMinEventIDs+1)
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf("da-e%d", i))
	}
	if rng.Intn(2) == 0 {
		out[rng.Intn(len(out))] = ""
	}
	return out
}

// daDrawRandomID draws a non-empty identifier that belongs to no App in the
// sample, so the "random" variant is always a mismatch. A collision with a real
// Lark_App_ID is impossible after the prefix fallback.
func daDrawRandomID(params *gopter.GenParameters, apps int) string {
	rng := params.Rng
	length := 1 + rng.Intn(daMaxRandomLen)
	buf := make([]byte, length)
	for i := range buf {
		buf[i] = daRandomCharset[rng.Intn(len(daRandomCharset))]
	}
	id := string(buf)
	for i := 0; i < apps; i++ {
		if id == daLarkAppID(i) {
			return "x" + id
		}
	}
	return id
}

// ---------------------------------------------------------------------------
// Coverage
// ---------------------------------------------------------------------------

// daCoverage counts the paths a run actually reached, so the run reports whether
// it exercised the interesting shapes instead of passing on 100 samples of the
// same trivial one. gopter runs a property's samples sequentially in the calling
// goroutine, so plain counters are safe.
type daCoverage struct {
	samples   int
	apps      int
	arrivals  int
	payloads  [4]int
	processed int
	replayed  int
	refused   int
	emptyIDs  int
	crossApp  int
	races     int
	// leakScans counts the refusal lines the window judgement actually searched:
	// the anti-vacuity counter of requirement 2.28 on this property.
	leakScans int
}

func (c *daCoverage) log(t *testing.T) {
	t.Helper()
	t.Logf("COVERAGE samples=%d apps=%d arrivals=%d (match=%d empty=%d other-app=%d random=%d) "+
		"processed=%d replayed=%d foreign-refused=%d empty-event-id=%d cross-app-probes=%d concurrent-bursts=%d "+
		"refusal-lines-window-scanned=%d",
		c.samples, c.apps, c.arrivals,
		c.payloads[daPayloadMatch], c.payloads[daPayloadEmpty],
		c.payloads[daPayloadOther], c.payloads[daPayloadRandom],
		c.processed, c.replayed, c.refused, c.emptyIDs, c.crossApp, c.races, c.leakScans)
}

// daParams returns the gopter parameters for this file.
func daParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = daMinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestEventAttributionAndDedupKeyIsolationProperty is Property 14.
//
// Validates: Requirements 9.3, 9.4
//
// Feature: multi-app-support, Property 14: 对于任意 (App_ID, event_id) 序列，同一 (App_ID, event_id) 无论到达多少次只被业务处理一次（后续到达返回与首次相同的结果，卡片回调重放同一响应）；同一 event_id 经由两个不同 App_ID 的连接到达时各处理一次；event_id 为空时每次都作为不可去重直通处理。
func TestEventAttributionAndDedupKeyIsolationProperty(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	cov := &daCoverage{}

	properties := gopter.NewProperties(daParams())
	properties.Property("a (App_ID, event_id) is business-processed at most once and replays its own "+
		"result, an empty event_id always passes through, and a foreign payload identifier is refused "+
		"as done without any processing", prop.ForAll(
		func(s daScenario) string { return daRunScenario(t, logs, s, cov) },
		daGenScenario(),
	))
	properties.TestingRun(t)

	cov.log(t)
	// Every refusal is window-scanned inside daCheckForeignLog; a run that never
	// reached one proved nothing about the refusal line (requirement 2.28).
	if cov.leakScans == 0 || cov.leakScans != cov.refused {
		t.Errorf("window-scanned %d refusal line(s) out of %d foreign refusals, want every one of them and at least one",
			cov.leakScans, cov.refused)
	}
}

// daRunScenario replays one sample and returns "" when the property held, or the
// failure message gopter should report.
func daRunScenario(t *testing.T, logs *testutil.LogBuffer, s daScenario, cov *daCoverage) string {
	t.Helper()
	ctx := context.Background()

	fx := newDaFixture(t, s.AppIDs, s.Credentials, openGate())
	defer fx.close()
	if msg := fx.checkCredentials(); msg != "" {
		return msg
	}

	cov.samples++
	cov.apps += len(fx.apps)
	cov.arrivals += len(s.Arrivals)

	// --- ① the arrival sequence (requirements 9.3, 9.4) ----------------------
	model := make(map[string]*daKeyState, len(s.Arrivals))
	for i, a := range s.Arrivals {
		if msg := daCheckArrival(ctx, t, logs, fx, model, a, cov); msg != "" {
			return sgFailf("arrival %d/%d (%s on app %d, event_id=%q, payload=%s): %s",
				i+1, len(s.Arrivals), a.Kind, a.App, a.EventID, a.Payload, msg)
		}
	}

	// --- ② a refused key is DONE, not retryable (requirement 9.3) ------------
	if msg := daCheckRefusedReplays(ctx, logs, fx, model); msg != "" {
		return msg
	}

	// --- ③ one event_id, every App's connection (requirement 9.4) ------------
	if msg := daCheckCrossApp(ctx, logs, fx, cov); msg != "" {
		return msg
	}

	// --- ④ concurrent arrivals of one key (requirement 9.4) ------------------
	return daCheckConcurrent(ctx, fx, cov)
}

// daCheckArrival dispatches one arrival and asserts the outcome its history
// determines: a replay mirrors the finalized result without processing, a foreign
// identifier is refused with a warning and finalized, and anything else is
// processed exactly once.
func daCheckArrival(ctx context.Context, t testing.TB, logs *testutil.LogBuffer, fx *daFixture,
	model map[string]*daKeyState, a daArrival, cov *daCoverage) string {

	app := fx.apps[a.App]
	payload := fx.payloadID(a)
	foreign := payload != "" && payload != app.LarkAppID
	cov.payloads[a.Payload]++
	if a.EventID == "" {
		cov.emptyIDs++
	}

	key := daKey(a.App, a.EventID)
	st := model[key]
	if st == nil {
		st = &daKeyState{appIdx: a.App, eventID: a.EventID}
		model[key] = st
	}
	// An empty event_id is never finalized: it is a pass-through every time.
	replay := a.EventID != "" && st.done

	runsBefore := fx.runs.count(a.App, a.EventID)
	sendsBefore := fx.recs[a.App].count()
	logs.Reset()

	card, err := fx.dispatch(ctx, a)

	// Every path here is terminal: processed, replayed or refused. None may report
	// a retryable error, which is exactly what requirement 9.3 demands of the
	// refusal and requirement 9.4 of the replay.
	if err != nil {
		return sgFailf("returned %v, want nil", err)
	}
	runsAfter := fx.runs.count(a.App, a.EventID)
	sendsAfter := fx.recs[a.App].count()

	switch {
	case replay:
		cov.replayed++
		if runsAfter != runsBefore {
			return sgFailf("was business-processed again (runs %d -> %d) although (%q, %q) was already finalized",
				runsBefore, runsAfter, app.ID, a.EventID)
		}
		if sendsAfter != sendsBefore {
			return sgFailf("sent %d extra message(s) on a replay of (%q, %q)",
				sendsAfter-sendsBefore, app.ID, a.EventID)
		}
		if a.Kind == sgKindCard && card != st.card {
			return sgFailf("replayed card %p, want the finalized response %p", card, st.card)
		}
		return daCheckNoReject(logs, "a replay")

	case foreign:
		cov.refused++
		if runsAfter != runsBefore {
			return sgFailf("was business-processed (runs %d -> %d) although the payload claims lark app id %q "+
				"while the connection belongs to %q", runsBefore, runsAfter, payload, app.LarkAppID)
		}
		if sendsAfter != sendsBefore {
			return sgFailf("sent %d message(s) although the payload identifier is foreign", sendsAfter-sendsBefore)
		}
		if card != nil {
			return sgFailf("returned card %+v, want nil", card)
		}
		if msg := daCheckForeignLog(t, logs, app, a.Kind, payload, fx.secrets); msg != "" {
			return msg
		}
		cov.leakScans++
		if a.EventID != "" {
			st.done, st.refused, st.card = true, true, nil
		}
		return ""

	default:
		cov.processed++
		if runsAfter != runsBefore+1 {
			return sgFailf("was business-processed %d times, want exactly 1", runsAfter-runsBefore)
		}
		if sendsAfter != sendsBefore+1 {
			return sgFailf("sent %d message(s), want exactly 1", sendsAfter-sendsBefore)
		}
		if a.Kind == sgKindCard && card == nil {
			return sgFailf("returned a nil card although the handler produced one")
		}
		if msg := daCheckNoReject(logs, "a processed arrival"); msg != "" {
			return msg
		}
		if a.EventID != "" {
			st.done, st.card = true, card
		}
		return ""
	}
}

// daCheckForeignLog asserts the captured output carries exactly ONE line with a
// `reject` field and that its parsed fields equal the receiving App's identity,
// the identifier found in the payload and the connection's own Lark_App_ID
// (requirement 9.3). Once that line is proved to exist, neither it nor anything
// else captured for the arrival may carry an 8-byte window of any App's four
// credentials (requirements 2.28, 3.22, 14.4).
func daCheckForeignLog(t testing.TB, logs *testutil.LogBuffer, app config.App, kind sgEventKind, payload string,
	secrets []string) string {
	var hits []string
	lines := logs.Lines()
	for _, line := range lines {
		if _, ok := testutil.ParseLogFields(line)["reject"]; ok {
			hits = append(hits, line)
		}
	}
	if len(hits) != 1 {
		return sgFailf("produced %d log lines carrying a reject field, want exactly 1; captured %q", len(hits), lines)
	}
	fields := testutil.ParseLogFields(hits[0])
	if got := len(testutil.ParseLogFieldsMulti(hits[0])["app"]); got != 1 {
		return sgFailf("warning line %q parses out %d app fields, want exactly 1", hits[0], got)
	}
	for _, check := range []struct{ key, want string }{
		{"reject", rejectForeignApp},
		{"app", app.ID},
		{"app_name", app.Name},
		{"event_type", kind.eventType()},
		{"payload_lark_app_id", payload},
		{"conn_lark_app_id", app.LarkAppID},
	} {
		if got := fields[check.key]; got != check.want {
			return sgFailf("warning line %q has %s=%q, want %q", hits[0], check.key, got, check.want)
		}
	}
	return rejScanRefusal(t, hits[0], logs.Entries(), secrets)
}

// daCheckNoReject asserts nothing in the captured output claims a refusal.
func daCheckNoReject(logs *testutil.LogBuffer, what string) string {
	for _, line := range logs.Lines() {
		if reason := testutil.ParseLogFields(line)["reject"]; reason != "" {
			return sgFailf("%s logged a refusal (reject=%s): %q", what, reason, line)
		}
	}
	return ""
}

// daCheckRefusedReplays replays every key that a foreign payload identifier
// refused, this time with a MATCHING identifier. The refusal must have been
// finalized as done, so the replay answers with the same refusal (nil card, nil
// error) and still performs no business processing — never a retryable error that
// would make the platform redeliver the frame forever (requirement 9.3).
func daCheckRefusedReplays(ctx context.Context, logs *testutil.LogBuffer, fx *daFixture, model map[string]*daKeyState) string {
	for _, st := range model {
		if !st.refused {
			continue
		}
		appIdx, eventID := st.appIdx, st.eventID
		app := fx.apps[appIdx]
		runsBefore := fx.runs.count(appIdx, eventID)
		sendsBefore := fx.recs[appIdx].count()
		logs.Reset()

		card, err := fx.dispatch(ctx, daArrival{
			Kind: sgKindCard, App: appIdx, EventID: eventID, Payload: daPayloadMatch,
		})
		if err != nil {
			return sgFailf("replaying refused key (%q, %q) returned %v, want nil: the refusal must be "+
				"finalized as done, not as a retryable error", app.ID, eventID, err)
		}
		if card != nil {
			return sgFailf("replaying refused key (%q, %q) returned card %+v, want the same nil refusal",
				app.ID, eventID, card)
		}
		if got := fx.runs.count(appIdx, eventID); got != runsBefore {
			return sgFailf("replaying refused key (%q, %q) was business-processed (runs %d -> %d)",
				app.ID, eventID, runsBefore, got)
		}
		if got := fx.recs[appIdx].count(); got != sendsBefore {
			return sgFailf("replaying refused key (%q, %q) sent %d message(s), want 0",
				app.ID, eventID, got-sendsBefore)
		}
		if msg := daCheckNoReject(logs, "replaying a refused key"); msg != "" {
			return msg
		}
	}
	return ""
}

// daCheckCrossApp sends ONE event_id to every App's connection and asserts each
// App processes it exactly once and replays ITS OWN response — no App may answer
// with another App's result, which is the whole content of the (App_ID, event_id)
// dedup key (requirement 9.4).
func daCheckCrossApp(ctx context.Context, logs *testutil.LogBuffer, fx *daFixture, cov *daCoverage) string {
	cards := make([]*callback.CardActionTriggerResponse, len(fx.apps))
	for i := range fx.apps {
		logs.Reset()
		card, err := fx.dispatch(ctx, daArrival{
			Kind: sgKindCard, App: i, EventID: daSharedEventID, Payload: daPayloadMatch,
		})
		if err != nil {
			return sgFailf("app %q receiving the shared event_id returned %v, want nil", fx.apps[i].ID, err)
		}
		if card == nil {
			return sgFailf("app %q receiving the shared event_id returned a nil card: another App's "+
				"outcome must not satisfy this App's key", fx.apps[i].ID)
		}
		if got := fx.runs.count(i, daSharedEventID); got != 1 {
			return sgFailf("app %q business-processed the shared event_id %d times, want exactly 1",
				fx.apps[i].ID, got)
		}
		if msg := daCheckNoReject(logs, "the shared event_id"); msg != "" {
			return msg
		}
		cards[i] = card
		cov.crossApp++
	}
	for i := range cards {
		for j := i + 1; j < len(cards); j++ {
			if cards[i] == cards[j] {
				return sgFailf("apps %q and %q answered the shared event_id with the SAME response %p: "+
					"one App read the other's dedup outcome", fx.apps[i].ID, fx.apps[j].ID, cards[i])
			}
		}
	}
	// A second round must replay each App's own response without processing again.
	for i := range fx.apps {
		card, err := fx.dispatch(ctx, daArrival{
			Kind: sgKindCard, App: i, EventID: daSharedEventID, Payload: daPayloadMatch,
		})
		if err != nil {
			return sgFailf("app %q replaying the shared event_id returned %v, want nil", fx.apps[i].ID, err)
		}
		if card != cards[i] {
			return sgFailf("app %q replayed card %p, want its own first response %p", fx.apps[i].ID, card, cards[i])
		}
		if got := fx.runs.count(i, daSharedEventID); got != 1 {
			return sgFailf("app %q business-processed the shared event_id %d times after a replay, want 1",
				fx.apps[i].ID, got)
		}
	}
	return ""
}

// daCheckConcurrent races daConcurrentArrivals arrivals of ONE key per App, which
// drives the dedup guard's InFlight/Wait path: exactly one arrival may reach the
// business handler, and every arrival — winner and waiters alike — must come back
// with the identical response (requirement 9.4). Running it under -race also
// checks the guard itself for data races.
func daCheckConcurrent(ctx context.Context, fx *daFixture, cov *daCoverage) string {
	for i := range fx.apps {
		cards := make([]*callback.CardActionTriggerResponse, daConcurrentArrivals)
		errs := make([]error, daConcurrentArrivals)
		var wg sync.WaitGroup
		for r := 0; r < daConcurrentArrivals; r++ {
			wg.Add(1)
			go func(r int) {
				defer wg.Done()
				cards[r], errs[r] = fx.dispatch(ctx, daArrival{
					Kind: sgKindCard, App: i, EventID: daConcEventID, Payload: daPayloadMatch,
				})
			}(r)
		}
		wg.Wait()
		cov.races++

		for r, err := range errs {
			if err != nil {
				return sgFailf("app %q concurrent arrival %d returned %v, want nil", fx.apps[i].ID, r, err)
			}
			if cards[r] == nil {
				return sgFailf("app %q concurrent arrival %d returned a nil card, want the processed response",
					fx.apps[i].ID, r)
			}
			if cards[r] != cards[0] {
				return sgFailf("app %q concurrent arrivals answered with different responses (%p vs %p): "+
					"a concurrent duplicate must mirror the in-flight outcome", fx.apps[i].ID, cards[r], cards[0])
			}
		}
		if got := fx.runs.count(i, daConcEventID); got != 1 {
			return sgFailf("app %q business-processed %d of %d concurrent arrivals of one event_id, want exactly 1",
				fx.apps[i].ID, got, daConcurrentArrivals)
		}
		if got := fx.recs[i].count(); got == 0 {
			return sgFailf("app %q sent nothing at all, so the Sender assertions above would be vacuous",
				fx.apps[i].ID)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Refusal lines carry no credential window (requirements 2.28, 3.22, 14.4)
// ---------------------------------------------------------------------------

// daRefusalRoute is one way the production wrapper chain refuses an event
// before any business processing: the foreign payload identifier of
// requirement 9.3 (logForeignPayload) and the two gate checks of requirement
// 9.16 (logReject).
type daRefusalRoute struct {
	name    string
	reason  string              // the reject= value the refusal line must carry
	gate    func() *StartupGate // the Startup_Gate the Bots run over
	close   bool                // close the receiving App's admission gate first
	payload daPayload
	wantErr error // what the wrapper returns: nil only for the finalized refusal
}

var daRefusalRoutes = []daRefusalRoute{
	{name: "foreign_payload", reason: rejectForeignApp, gate: openGate, payload: daPayloadOther},
	{name: "startup_gate_closed", reason: rejectStartupGate, gate: NewStartupGate,
		payload: daPayloadMatch, wantErr: errStartupGateClosed},
	{name: "shutting_down", reason: rejectShuttingDown, gate: openGate, close: true,
		payload: daPayloadMatch, wantErr: errShuttingDown},
}

// TestDispatchRefusalLinesCarryNoCredentialWindow drives every refusal the
// wrapper chain produces, for each of the three subscribed event kinds, on a
// two-App deployment whose Apps carry high-entropy samples in ALL FOUR
// credential fields, and asserts that neither the refusal line nor anything
// else logged while the event was handled carries an 8-byte window of any
// App's credentials (requirements 2.28, 3.22, 14.4).
//
// Property 14 applies the same judgement to its foreign-payload refusals on
// generated samples; this test is its deterministic counterpart, extended to the
// two logReject reasons of the gate checks, and is named so the observation
// command of requirement 2.28 (`-run '^TestDispatch|^TestTrustedSource'`)
// selects it — the property's own name is not selected by that pattern.
//
// Anti-vacuity: each Bot is shown to hold the samples (rejCheckCarries), and the
// refusal line is shown to exist (exactly one line with the expected `reject`
// value and receiving App) before any window search runs.
//
// Validates: Requirements 2.28, 3.22
func TestDispatchRefusalLinesCarryNoCredentialWindow(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	ctx := context.Background()

	params := rejFixedParams()
	// "a" and "ab" are prefixes of one another, the pair on which a substring
	// judgement of `app=` would attribute a line to the wrong App; the check
	// below compares parsed field values instead.
	appIDs := []string{"a", "ab"}
	creds := [][4]string{rejDrawCredentials(params), rejDrawCredentials(params)}
	t.Logf("credential seed %#x, sample lengths %v", rejCredentialSeed, [][4]int{rejLens(creds[0]), rejLens(creds[1])})

	scanned := 0
	for _, route := range daRefusalRoutes {
		for _, kind := range sgEventKinds {
			t.Run(route.name+"/"+kind.String(), func(t *testing.T) {
				fx := newDaFixture(t, appIDs, creds, route.gate())
				defer fx.close()
				if msg := fx.checkCredentials(); msg != "" {
					t.Fatal(msg)
				}
				if route.close {
					fx.bots[0].CloseEventAdmission()
				}

				a := daArrival{Kind: kind, App: 0, EventID: "da-refused", Payload: route.payload, Other: 1}
				logs.Reset()
				card, err := fx.dispatch(ctx, a)
				if !errors.Is(err, route.wantErr) { // errors.Is(err, nil) is err == nil
					t.Fatalf("dispatch returned %v, want %v", err, route.wantErr)
				}
				if card != nil {
					t.Errorf("returned card %+v on a refusal, want nil", card)
				}
				if got := fx.runs.count(0, a.EventID); got != 0 {
					t.Errorf("the refused event was business-processed %d time(s), want 0", got)
				}

				var msg string
				if route.reason == rejectForeignApp {
					msg = daCheckForeignLog(t, logs, fx.apps[0], kind, fx.payloadID(a), fx.secrets)
				} else {
					msg = daCheckGateRefusalLog(t, logs, fx.apps[0], kind, route.reason, fx.secrets)
				}
				if msg != "" {
					t.Fatal(msg)
				}
				scanned++
			})
		}
	}
	if want := len(daRefusalRoutes) * len(sgEventKinds); scanned != want {
		t.Errorf("window-scanned %d refusal line(s), want %d", scanned, want)
	}
}

// daCheckGateRefusalLog is daCheckForeignLog for the two gate refusals, whose
// line comes from logReject: exactly one line with a `reject` field, naming the
// reason, the receiving App (by field equality, exactly one `app` key) and the
// event type, and then the window judgement over that line and the whole
// capture.
func daCheckGateRefusalLog(t testing.TB, logs *testutil.LogBuffer, app config.App, kind sgEventKind,
	reason string, secrets []string) string {

	var hits []string
	lines := logs.Lines()
	for _, line := range lines {
		if _, ok := testutil.ParseLogFields(line)["reject"]; ok {
			hits = append(hits, line)
		}
	}
	if len(hits) != 1 {
		return sgFailf("produced %d log lines carrying a reject field, want exactly 1; captured %q", len(hits), lines)
	}
	if got := len(testutil.ParseLogFieldsMulti(hits[0])["app"]); got != 1 {
		return sgFailf("refusal line %q parses out %d app fields, want exactly 1", hits[0], got)
	}
	fields := testutil.ParseLogFields(hits[0])
	for _, check := range []struct{ key, want string }{
		{"reject", reason},
		{"app", app.ID},
		{"app_name", app.Name},
		{"event_type", kind.eventType()},
	} {
		if got := fields[check.key]; got != check.want {
			return sgFailf("refusal line %q has %s=%q, want %q", hits[0], check.key, got, check.want)
		}
	}
	return rejScanRefusal(t, hits[0], logs.Entries(), secrets)
}

// rejLens reports sample lengths for a log line that must never print the
// samples themselves.
func rejLens(c [4]string) [4]int {
	return [4]int{len(c[0]), len(c[1]), len(c[2]), len(c[3])}
}
