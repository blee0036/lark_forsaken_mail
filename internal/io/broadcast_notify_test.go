package io

// broadcast_notify_test.go owns Property 23 of the multi-app-support design:
// the BROADCAST TERMINAL NOTIFICATION.
//
// The claim under test, for one generated broadcast scenario:
//
//	every broadcast that REACHES a terminal state produces EXACTLY ONE terminal
//	notification, pushed through THAT App's Sender to THAT App's admin_open_id,
//	carrying the App_ID, the request_id, the terminal status value and the three
//	counts (total / sent / failed) with sent+failed <= total — and no other
//	App_ID, no other App's open_id and no other App's counts. However many
//	idempotent replays and worker re-entries follow, the count stays 1.
//
// The scenario is drawn by testutil.GenBroadcastOutcome, whose dimensions are
// the terminal class, the count distribution, the recipient-set size, the
// notification-failure injection, the number of idempotent replays, the worker
// exit path and the number of App slots (2..4), plus this file's own dimension:
// the App_IDs of the slots (p23GenScenario). Those include one-byte App_IDs and
// App_IDs that prefix each other, so "no other App appears" is judged on the
// inputs a substring search cannot survive (multi-app-support-remediation 2.30,
// requirement 15.26; see p23CheckNoOtherApp). All three exit paths the task
// names are realized against the REAL sqlite database rather than a mocked one:
//
//	正常                        — StartBroadcast, the send loop runs, finalize's
//	                              conditional running->terminal update wins.
//	MarkBroadcastRunning 出错   — a BEFORE UPDATE trigger on broadcast_job aborts
//	                              any UPDATE that sets status='running', so the
//	                              worker's send gate errors while its best-effort
//	                              pending->failed fallback still lands (this is
//	                              the only shape of that path that reaches a
//	                              terminal state, and therefore the only one that
//	                              owes a notification).
//	条件更新 affected == 0      — the job is driven to running out of band, so the
//	                              worker's own conditional update matches no row
//	                              and it owns no terminal state at all.
//
// Two realization notes, because both are load-bearing:
//
//   - The worker is always launched exactly the way StartBroadcast launches it
//     (bcWG.Add(1) + `defer bcWG.Done()` around runBroadcast), so bcWG.Wait() is
//     the real "graceful shutdown drained" edge and its elapsed time is the
//     shutdown-budget measurement. Waiting on bcWG rather than on the persisted
//     status matters: the notification runs AFTER the terminal write, inside the
//     worker, so polling the row would let the assertions race the send.
//   - The injected notification "timeout" does NOT burn broadcastNotifyTimeout of
//     wall clock 100 times over. It returns context.DeadlineExceeded after a
//     negligible stall, and the 5s bound is asserted STRUCTURALLY instead: the
//     sender records the deadline and the error state of the context it was
//     handed, so the test proves the context is bounded by broadcastNotifyTimeout
//     AND is not already cancelled even when the shutdown gate has closed. That
//     is the actual requirement — "independent of the shutdown cancel, bounded" —
//     and it is checked more precisely this way than by sleeping.
//
// Everything declared here is p23-prefixed. The package's other broadcast test
// files own the unprefixed names, and this file REUSES them wherever they fit:
// fakeFinalizer, registerApp, runtimeOf, newIOOn and dropDomainUserTable.
//
// Validates: Requirements 10.9, 10.12, 10.16, 14.11

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/i18n"
	"lark-forsaken-mail/internal/testutil"
)

// p23MinSuccessfulTests is the number of scenarios the property must survive.
const p23MinSuccessfulTests = 100

// p23ReqID is the one request_id every scenario uses. A single fixed value is
// enough because each scenario gets its own database, and it keeps the "same key
// replayed" assertions trivially expressible.
const p23ReqID = "p23-req-0001"

// p23Message is the broadcast body. It is deliberately free of any App_ID or
// open_id so a leak found in a notification or log line cannot have come from it.
const p23Message = "p23 broadcast body"

// p23ShutdownBudget is the ceiling the drained-shutdown assertion uses. It is
// well below broadcastNotifyTimeout on purpose: a notification that actually
// waited out its 5s bound inside the worker would blow this budget, which is
// exactly the regression requirement 10.16 forbids ("must not block graceful
// shutdown"). It doubles as the deadlock guard for the blocking sender.
const p23ShutdownBudget = 3 * time.Second

// p23NotifyStall is how long the injected "timeout" notification lingers before
// reporting context.DeadlineExceeded. It exists only so the failing send is not
// instantaneous; see the file header for why the 5s bound is asserted through
// the context rather than by sleeping.
const p23NotifyStall = 2 * time.Millisecond

// p23DefaultLang is the fixture's Global_Config default_lang. The terminal
// notification is rendered in it (never in the administrator's stored
// preference), so the expected body is composed with the same value.
const p23DefaultLang = "zh"

// Injected failures. errP23Fanout is a per-recipient send failure realizing the
// generated SendFails mask; the other two are the two shapes of a failing
// terminal notification — an outright error and a Sender that has already
// stopped accepting sends. Both must degrade identically.
var (
	errP23Fanout         = errors.New("p23: injected fan-out send failure")
	errP23NotifyRejected = errors.New("p23: injected terminal notification failure")
	errP23NotifyStopped  = errors.New("p23: sender no longer accepts sends")
)

// p23Params returns the gopter parameters for this file.
func p23Params() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p23MinSuccessfulTests
	return params
}

// p23Fail builds the non-empty string a gopter check function returns when the
// property does not hold; "" means it held for this scenario.
func p23Fail(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// ---------------------------------------------------------------------------
// Sender
// ---------------------------------------------------------------------------

// p23Sender is one App's OWN Sender. It separates the broadcast fan-out sends
// from the single terminal notification to that App's administrator exactly the
// way ctrlSender does — they are two different obligations, and a scenario has to
// be able to say "0 fan-out sends but 1 notification" — and additionally records
// what the notification's context looked like, which is how the bounded,
// shutdown-independent context of requirement 10.16 is asserted.
//
// Each App slot gets its own instance, so "this App's Sender was used and no
// other App's was" is a statement about which object recorded the call.
type p23Sender struct {
	// admin is this App's configured admin_open_id, the one open_id whose send
	// counts as the terminal notification rather than as fan-out.
	admin string

	mu sync.Mutex
	// fanout holds the recipient open_ids of the broadcast sends, in call order.
	fanout []string
	// notifyTexts holds the terminal-notification bodies, in call order. Its
	// length is THE notification count the property is about.
	notifyTexts []string
	// notifyBudget[i] is the time remaining on the context of notification i, and
	// notifyHadDeadline[i] whether it carried one at all.
	notifyBudget      []time.Duration
	notifyHadDeadline []bool
	// notifyCtxErr[i] is ctx.Err() as observed ON ENTRY of notification i. It
	// must be nil even when the shutdown gate has closed: the notification's
	// context is derived from context.Background(), never from bcCtx.
	notifyCtxErr []error

	// sendFails is the generated per-recipient failure mask, indexed by the
	// position of the send in the fan-out loop.
	sendFails []bool

	// notify selects the notification failure to inject, and notifyErr is the
	// error the two failing modes report.
	notify    testutil.NotifyFailure
	notifyErr error

	// blockAt is the 1-based fan-out send number to park on (0 = never park).
	// Parking is how the shutdown ordering of the `interrupted` scenarios is made
	// deterministic with channels instead of sleeps: the test learns the worker
	// is mid-send, closes the gate, waits for bcCtx to be cancelled, and only
	// then releases the send — so the loop's next gate check is guaranteed to
	// break and the attempted count is exactly blockAt.
	blockAt int
	entered chan struct{}
	release chan struct{}
}

// SendText implements Sender. The admin branch never parks: the notification
// runs inside the worker and therefore inside bcWG, so blocking it would
// deadlock every shutdown-ordering scenario.
func (s *p23Sender) SendText(ctx context.Context, openID, text string) error {
	if openID == s.admin {
		return s.recordNotify(ctx, text)
	}
	s.mu.Lock()
	index := len(s.fanout)
	s.fanout = append(s.fanout, openID)
	fail := index < len(s.sendFails) && s.sendFails[index]
	number := index + 1
	s.mu.Unlock()

	if s.release != nil && number == s.blockAt {
		s.entered <- struct{}{} // "I am mid-send" (blocks until the test reads)
		<-s.release             // parked until the test releases me
	}
	if fail {
		return errP23Fanout
	}
	return nil
}

// recordNotify captures one terminal notification and applies the injected
// failure. The context is inspected BEFORE the failure is applied, so what is
// recorded is the context production handed in, not a consequence of the
// injection.
func (s *p23Sender) recordNotify(ctx context.Context, text string) error {
	deadline, hasDeadline := ctx.Deadline()
	budget := time.Duration(0)
	if hasDeadline {
		budget = time.Until(deadline)
	}

	s.mu.Lock()
	s.notifyTexts = append(s.notifyTexts, text)
	s.notifyHadDeadline = append(s.notifyHadDeadline, hasDeadline)
	s.notifyBudget = append(s.notifyBudget, budget)
	s.notifyCtxErr = append(s.notifyCtxErr, ctx.Err())
	s.mu.Unlock()

	switch s.notify {
	case testutil.NotifyError:
		return s.notifyErr
	case testutil.NotifyTimeout:
		time.Sleep(p23NotifyStall)
		return fmt.Errorf("%w: %w", context.DeadlineExceeded, s.notifyErr)
	default:
		return nil
	}
}

func (s *p23Sender) SendCard(context.Context, string, string) error         { return nil }
func (s *p23Sender) SendFile(context.Context, string, string, []byte) error { return nil }

// fanoutSends returns the broadcast fan-out targets in call order.
func (s *p23Sender) fanoutSends() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.fanout...)
}

// notifications returns the terminal-notification bodies in call order.
func (s *p23Sender) notifications() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.notifyTexts...)
}

// notifyContexts returns, for notification i, whether its context carried a
// deadline, how much budget was left, and what its Err() was on entry.
func (s *p23Sender) notifyContexts() ([]bool, []time.Duration, []error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bool(nil), s.notifyHadDeadline...),
		append([]time.Duration(nil), s.notifyBudget...),
		append([]error(nil), s.notifyCtxErr...)
}

// ---------------------------------------------------------------------------
// Environment
// ---------------------------------------------------------------------------

// p23Env is one scenario's whole world: a fresh migrated database, an IO with
// contexts established, and one App slot per generated App — each with its OWN
// admin_open_id, its OWN Sender instance and its OWN recipients.
//
// The package's shared fixture (newTestDB) declares exactly two Apps and gives
// only one of them an administrator, which cannot express a 2..3 slot scenario in
// which the broadcasting App is any of them, so this builds its own configuration
// document. Everything downstream of the config — newIOOn, registerApp,
// runtimeOf, fakeFinalizer — is reused unchanged.
type p23Env struct {
	o        *IO
	cfg      *config.Config
	database *db.DB
	fin      *fakeFinalizer

	appIDs  []string
	admins  []string
	senders []*p23Sender
	// recipients[i] are the open_ids bound to App slot i, in the byte order
	// SelectAllUniqueLarkIDs returns them in.
	recipients [][]string

	closeOnce sync.Once
}

// p23AppID names App slot i in the p23IDsOriginal shape — the fixture this
// file used before multi-app-support-remediation 2.30. Those ids happen to be
// pairwise non-prefix, which is the only reason a substring search for another
// App_ID never misfired on them; the judgement no longer relies on that (see
// p23CheckNoOtherApp), and the shape is kept so it is still exercised on them
// (3.29).
func p23AppID(i int) string { return fmt.Sprintf("p23-app-%d", i) }

// p23IDShape is how one scenario names its App slots.
type p23IDShape int

const (
	// p23IDsOriginal names slot i p23AppID(i).
	p23IDsOriginal p23IDShape = iota
	// p23IDsChain names the slots with ONE prefix chain grown a byte at a time
	// from a one-byte root (say "q", "q7", "q7-", "q7-_"), dealt to the slots in
	// a drawn order. Every such scenario therefore has a length-1 App_ID, every
	// two of its App_IDs prefix one another, and the broadcasting slot is the
	// shortest, the longest or one in between.
	p23IDsChain
	// p23IDsDrawn names the slots with testutil.GenAppID draws — its landmarks
	// ("a", "b", "ab", "team", "team-a", …) as well as uniformly random valid
	// App_IDs of any length — made pairwise distinct by p23DistinctIDs.
	p23IDsDrawn
)

// p23IDShapeNames names the shapes for the COVERAGE line.
var p23IDShapeNames = [...]string{"original", "chain", "drawn"}

// p23Scenario is one draw of Property 23: the broadcast outcome plus the App_ID
// of every App slot, IDs[i] naming slot i.
type p23Scenario struct {
	Out   testutil.BroadcastOutcome
	Shape p23IDShape
	IDs   []string
}

// p23GenScenario draws a p23Scenario. The shape weights are 2 : 3 : 2
// (original : chain : drawn); see TestBroadcastTerminalNotificationProperty for
// the COVERAGE floors they make certain.
func p23GenScenario() gopter.Gen {
	return gopter.CombineGens(
		testutil.GenBroadcastOutcome(),
		gen.IntRange(0, 6),
		gen.IntRange(0, 1<<30),
		gen.SliceOfN(testutil.MaxBroadcastApps, testutil.GenAppID()),
	).Map(func(vals []interface{}) p23Scenario {
		out := vals[0].(testutil.BroadcastOutcome)
		shape := p23IDsOriginal
		switch sel := vals[1].(int); {
		case sel >= 5:
			shape = p23IDsDrawn
		case sel >= 2:
			shape = p23IDsChain
		}
		return p23Scenario{
			Out:   out,
			Shape: shape,
			IDs:   p23SlotIDs(shape, out.AppCount, vals[2].(int), vals[3].([]string)),
		}
	})
}

// p23SlotIDs names n App slots in the given shape. seed drives the chain's
// bytes and the order it is dealt in; drawn supplies the p23IDsDrawn ids.
func p23SlotIDs(shape p23IDShape, n, seed int, drawn []string) []string {
	ids := make([]string, n)
	switch shape {
	case p23IDsChain:
		rng := rand.New(rand.NewSource(int64(seed)))
		chain := make([]string, n)
		id := ""
		for k := range chain {
			id += string(testutil.AppIDCharset[rng.Intn(len(testutil.AppIDCharset))])
			chain[k] = id
		}
		for slot, k := range rng.Perm(n) {
			ids[slot] = chain[k]
		}
	case p23IDsDrawn:
		copy(ids, p23DistinctIDs(drawn[:n]))
	default:
		for slot := range ids {
			ids[slot] = p23AppID(slot)
		}
	}
	return ids
}

// p23DistinctIDs makes drawn App_IDs pairwise distinct without discarding the
// draw: a repeat becomes "<id>-<k>" (the id cut to 48 bytes first, so the
// suffix stays inside requirement 2.1's 64), which keeps the repeated id a
// PREFIX of its replacement — the very shape requirement 15.26 is about — and
// stays inside AppIDCharset.
func p23DistinctIDs(drawn []string) []string {
	out := make([]string, 0, len(drawn))
	seen := make(map[string]bool, len(drawn))
	for _, id := range drawn {
		if seen[id] {
			base := id
			if len(base) > 48 {
				base = base[:48]
			}
			for k := 1; seen[id]; k++ {
				id = fmt.Sprintf("%s-%d", base, k)
			}
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// p23IDRelations reports which of requirement 15.26's App_ID shapes a scenario
// puts next to its broadcasting slot: a one-byte App_ID anywhere, the
// broadcasting App_ID as a proper prefix of another slot's, and another slot's
// App_ID as a proper prefix of the broadcasting one.
func p23IDRelations(ids []string, slot int) (oneByte, ownPrefixesOther, otherPrefixesOwn bool) {
	own := ids[slot]
	for i, id := range ids {
		if len(id) == 1 {
			oneByte = true
		}
		if i == slot {
			continue
		}
		if len(own) < len(id) && strings.HasPrefix(id, own) {
			ownPrefixesOther = true
		}
		if len(id) < len(own) && strings.HasPrefix(own, id) {
			otherPrefixesOwn = true
		}
	}
	return oneByte, ownPrefixesOther, otherPrefixesOwn
}

// p23AppName names App slot i. It is non-empty for every slot, so every log line
// carries `app_name=` alongside `app=` (requirement 14.8) and the parser has two
// keys to attribute.
func p23AppName(i int) string { return fmt.Sprintf("p23app%d", i) }

// p23Admin names App slot i's administrator open_id.
func p23Admin(i int) string { return fmt.Sprintf("ou_p23admin%d", i) }

// p23Recipient names recipient j of App slot i. The App slot is part of the
// open_id so a recipient of another App is recognizable on sight — that is what
// makes "no other App's open_id leaked into this notification" checkable — and no
// recipient can collide with an administrator.
func p23Recipient(app, j int) string { return fmt.Sprintf("ou_p23a%dr%03d", app, j) }

// p23NewEnv builds the scenario world for one App slot per entry of ids, slot i
// carrying App_ID ids[i].
func p23NewEnv(t *testing.T, ids []string) *p23Env {
	t.Helper()

	appCount := len(ids)
	cfg := p23LoadConfig(t, ids)
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("p23: db.New: %v", err)
	}
	if _, err := db.NewMigrator(database).Migrate(context.Background()); err != nil {
		t.Fatalf("p23: Migrate: %v", err)
	}

	env := &p23Env{
		o:          newIOOn(t, cfg, database),
		cfg:        cfg,
		database:   database,
		fin:        &fakeFinalizer{},
		recipients: make([][]string, appCount),
	}
	env.o.SetBroadcastFinalizer(env.fin)
	for i := 0; i < appCount; i++ {
		appID, admin := ids[i], p23Admin(i)
		sender := &p23Sender{admin: admin}
		registerApp(t, env.o, appID, sender, nil)
		env.appIDs = append(env.appIDs, appID)
		env.admins = append(env.admins, admin)
		env.senders = append(env.senders, sender)
	}
	return env
}

// p23LoadConfig writes and loads a configuration document with one App per
// entry of ids, every one of them fully configured AND carrying an
// administrator so the terminal-notification path is reachable from whichever
// slot the scenario picks.
func p23LoadConfig(t *testing.T, ids []string) *config.Config {
	t.Helper()

	apps := make([]string, 0, len(ids))
	for i := range ids {
		apps = append(apps, fmt.Sprintf(`{
	      "id": %q,
	      "name": %q,
	      "platform": "feishu",
	      "mail_domain": "a%d.p23.example.com",
	      "default_mail_domain": "p23.example.com",
	      "app_id": "cli_p23%03d",
	      "app_secret": "p23-app-secret-%d",
	      "admin_open_id": %q
	    }`, ids[i], p23AppName(i), i, i, i, p23Admin(i)))
	}
	body := `{
	  "default_lang": "` + p23DefaultLang + `",
	  "data_dir": "` + filepath.ToSlash(t.TempDir()) + `",
	  "mail_domain": "p23.example.com",
	  "apps": [` + strings.Join(apps, ",") + `]
	}`

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("p23: write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("p23: config.Load: %v", err)
	}
	return cfg
}

// seed binds n domains to App slot i so SelectAllUniqueLarkIDs(appID) returns n
// unique recipients, and records them in call order.
func (e *p23Env) seed(t *testing.T, slot, n int) {
	t.Helper()
	ctx := context.Background()
	for j := 0; j < n; j++ {
		uid := p23Recipient(slot, j)
		domain := fmt.Sprintf("d%d-%03d.p23.example.com", slot, j)
		if err := e.database.InsertDomain(ctx, domain, e.appIDs[slot], uid); err != nil {
			t.Fatalf("p23: InsertDomain(%s): %v", domain, err)
		}
		e.recipients[slot] = append(e.recipients[slot], uid)
	}
}

// close tears the scenario down. Releasing every parked sender FIRST is what
// keeps a failed assertion from turning into a hung StopBroadcasts: a worker
// blocked in SendText would otherwise never reach bcWG.Done().
func (e *p23Env) close() {
	e.closeOnce.Do(func() {
		e.releaseAll()
		_ = e.o.StopBroadcasts()
		_ = e.database.Close()
	})
}

// releaseAll unparks every sender that a scenario armed with a blocking gate.
func (e *p23Env) releaseAll() {
	for _, s := range e.senders {
		if s.release != nil {
			select {
			case <-s.release: // already closed
			default:
				close(s.release)
			}
		}
	}
}

// p23InstallRunningTrigger makes MarkBroadcastRunning FAIL while leaving every
// other broadcast_job write intact, through a second connection pool to the same
// database file (the same technique dropDomainUserTable uses).
//
// A trigger is the only injection that produces the exit path faithfully. The
// alternative — closing the database, as the existing example-based test does —
// also breaks the best-effort pending->failed fallback, so the worker reaches NO
// terminal state and owes no notification. Aborting only the UPDATE that sets
// status='running' leaves MarkBroadcastFailed working, which is the case that
// DOES win a terminal transition and therefore must notify exactly once.
func p23InstallRunningTrigger(t *testing.T, cfg *config.Config) {
	t.Helper()
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		t.Fatalf("p23: open raw pool: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(context.Background(), `
		CREATE TRIGGER p23_block_running BEFORE UPDATE OF status ON broadcast_job
		WHEN NEW.status = 'running'
		BEGIN
		    SELECT RAISE(ABORT, 'p23: injected mark-running failure');
		END`); err != nil {
		t.Fatalf("p23: create trigger: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Expectations
// ---------------------------------------------------------------------------

// p23Expect is everything the scenario must observably produce. It is derived
// from the drawn BroadcastOutcome ALONE — never from what the code did — so the
// assertions are independent of the implementation they judge.
type p23Expect struct {
	// terminal is the terminal state this worker reaches, or "" when it reaches
	// none (the affected==0 exit). It is also the notification / log gate: a
	// worker that reaches no terminal state owes neither.
	terminal string
	// rowStatus is the status the broadcast_job row must hold afterwards. It
	// differs from terminal only on the affected==0 exit, where the row was
	// driven to running out of band and must stay there.
	rowStatus string
	// summary is the sanitized error_summary the terminal write persists.
	summary string
	// total / sent / failed are the counts the notification and the terminal log
	// must carry, and that the row must hold.
	total, sent, failed int
	// notifications is 1 exactly when a terminal state was reached and this App
	// has an administrator (every slot does), else 0. It is also the expected
	// terminal-log count: both are gated on the same conditional-update win.
	notifications int
	// fanout is the number of broadcast sends the worker must make.
	fanout int
	// recorded is the number of raw causes the worker must add to the broadcast
	// error aggregation. A FAILING NOTIFICATION IS NOT ONE OF THEM — it is
	// log-only — so this doubles as the "notification failures do not leak into
	// the aggregated shutdown error" assertion.
	recorded int
	// gateClosed reports whether the broadcast gate is closed by the time the
	// idempotent replays run, which decides whether a replay reads the persisted
	// job back or is refused with ErrShuttingDown.
	gateClosed bool
}

// p23Resolve maps a drawn scenario to its expectations.
//
// The generator draws the terminal class and the worker exit path
// INDEPENDENTLY, so the two can disagree; the exit path wins, because it is the
// more specific statement about what the worker actually managed to do:
//
//   - affected == 0: no terminal state is reached at all, whatever class was
//     drawn — so no notification, no terminal log, and the row stays running.
//   - MarkBroadcastRunning error: the terminal state is necessarily `failed` (the
//     pending->failed fallback), with all three counts 0, because the worker
//     never resolved a recipient set.
//   - normal exit: the drawn class decides, and `failed` there means the
//     recipient query failed — which also leaves the counts at 0, since the
//     recipient total is unknown when the query that resolves it failed.
func p23Resolve(out testutil.BroadcastOutcome) p23Expect {
	switch {
	case out.Exit == testutil.WorkerExitNotTransitioned:
		return p23Expect{rowStatus: db.BroadcastStatusRunning}

	case out.Exit == testutil.WorkerExitFallbackFailed:
		return p23Expect{
			terminal:      db.BroadcastStatusFailed,
			rowStatus:     db.BroadcastStatusFailed,
			summary:       broadcastStartupFailedSummary,
			notifications: 1,
			recorded:      1,
		}

	case out.Terminal == testutil.BroadcastTerminalFailed:
		return p23Expect{
			terminal:      db.BroadcastStatusFailed,
			rowStatus:     db.BroadcastStatusFailed,
			summary:       broadcastRecipientsFailedSummary,
			notifications: 1,
			recorded:      1,
		}

	case out.Terminal == testutil.BroadcastTerminalInterrupted:
		return p23Expect{
			terminal:      db.BroadcastStatusInterrupted,
			rowStatus:     db.BroadcastStatusInterrupted,
			summary:       p23Summary(out.Failed()),
			total:         out.Total(),
			sent:          out.Sent(),
			failed:        out.Failed(),
			notifications: 1,
			fanout:        out.Attempted(),
			gateClosed:    true,
		}

	default:
		return p23Expect{
			terminal:      db.BroadcastStatusDone,
			rowStatus:     db.BroadcastStatusDone,
			summary:       p23Summary(out.Failed()),
			total:         out.Total(),
			sent:          out.Sent(),
			failed:        out.Failed(),
			notifications: 1,
			fanout:        out.Attempted(),
		}
	}
}

// p23Summary is the sanitized error_summary a completed send loop persists: a
// bare failure count, never a raw cause (requirement 13.13).
func p23Summary(failed int) string {
	if failed == 0 {
		return ""
	}
	return fmt.Sprintf("%d 封发送失败", failed)
}

// p23TerminalKey is the i18n key the notification body must be rendered from for
// a given terminal status.
func p23TerminalKey(status string) string {
	switch status {
	case db.BroadcastStatusFailed:
		return "broadcast_terminal_failed"
	case db.BroadcastStatusInterrupted:
		return "broadcast_terminal_interrupted"
	default:
		return "broadcast_terminal_done"
	}
}

// p23NotifyErr is the error the injected notification failure reports. Both
// shapes — an outright rejection and a Sender that has already stopped accepting
// sends — occur, selected by a dimension of the draw, because requirement 10.16
// demands identical degradation from either.
func p23NotifyErr(out testutil.BroadcastOutcome) error {
	if out.AppIdx%2 == 0 {
		return errP23NotifyRejected
	}
	return errP23NotifyStopped
}

// ---------------------------------------------------------------------------
// Property
// ---------------------------------------------------------------------------

// TestBroadcastTerminalNotificationProperty is Property 23.
//
// Validates: Requirements 10.9, 10.12, 10.16, 14.11
//
// Feature: multi-app-support, Property 23: 对于任意 App 集合（各自配置 admin_open_id）、任意收件人集合（含空集）与任意发送失败分布，每个到达终态的广播任务恰好产生一条终态通知：它经该 App 的 Sender 发给该 App 的 admin_open_id，内容包含 App_ID、request_id、终态状态值（done / failed / interrupted 之一）与收件人总数 / 成功计数 / 失败计数，且 成功 + 失败 ≤ 总数、不含任何其它 App_ID 的 open_id 或计数，且不使用其它 App 的 Sender；对同一 (App_ID, request_id) 的任意次幂等重放与任意次 worker 重入，终态通知的总条数仍为 1。
func TestBroadcastTerminalNotificationProperty(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	properties := gopter.NewProperties(p23Params())

	coverage := map[string]int{}
	defer func() {
		t.Logf("COVERAGE done=%d failed=%d interrupted-mid-send=%d interrupted-immediate=%d "+
			"fallback-failed=%d not-transitioned=%d | empty-recipients=%d notify-failed=%d "+
			"replays=%d reentries=%d",
			coverage["terminal-done"], coverage["terminal-failed"],
			coverage["terminal-interrupted-mid-send"], coverage["terminal-interrupted-immediate"],
			coverage["fallback-failed"], coverage["not-transitioned"],
			coverage["empty"], coverage["notify-failed"], coverage["replays"], coverage["reentries"])
	}()

	properties.Property("a broadcast reaching a terminal state notifies its own administrator exactly once",
		prop.ForAll(
			func(s p23Scenario) string {
				logs.Reset()
				return p23Check(t, logs, s, coverage)
			},
			p23GenScenario(),
		))

	properties.TestingRun(t)

	// COVERAGE of the App_ID fixture (multi-app-support-remediation 2.30),
	// asserted: each count is of the scenarios that reached p23CheckNoOtherApp
	// — a terminal notification and a terminal log line were judged — with that
	// shape around the broadcasting slot. Each floor is 1. An exit path that
	// notifies is drawn with probability 8/11, independently of the App_IDs, so
	// one draw meets a floor with probability at least: 2/7 * 8/11 = 0.21 for
	// "original" and for "drawn"; 3/7 * 8/11 = 0.31 for "chain" and for a
	// one-byte App_ID; 1/3 * 8/11 = 0.24 for four Apps; and 3/7 * 0.64 * 8/11 =
	// 0.20 for either prefix direction, because a chain dealt over n slots
	// leaves the broadcasting App_ID short of the longest (or longer than the
	// shortest) with probability (n-1)/n, 0.64 on average over n = 2..4 — drawn
	// App_IDs only add to that. A passing run therefore misses some floor with
	// probability below 1e-9 (union bound; the two prefix directions dominate at
	// 0.80^100 = 2.3e-10 each).
	for _, c := range []struct {
		what string
		got  int
	}{
		{"scenarios judged on the original App_IDs", coverage["ids-judged-original"]},
		{"scenarios judged on a prefix chain", coverage["ids-judged-chain"]},
		{"scenarios judged on drawn App_IDs", coverage["ids-judged-drawn"]},
		{"scenarios judged with a one-byte App_ID among the Apps", coverage["ids-judged-one-byte"]},
		{"scenarios judged with the broadcasting App_ID a proper prefix of another App's",
			coverage["ids-judged-own-prefixes-other"]},
		{"scenarios judged with another App's App_ID a proper prefix of the broadcasting one",
			coverage["ids-judged-other-prefixes-own"]},
		{"scenarios judged with four Apps", coverage["ids-judged-four-apps"]},
	} {
		if c.got < 1 {
			t.Errorf("COVERAGE %s: %d, want at least 1", c.what, c.got)
		}
	}
	t.Logf("COVERAGE ids judged: original=%d chain=%d drawn=%d one-byte=%d own-prefixes-other=%d "+
		"other-prefixes-own=%d four-apps=%d",
		coverage["ids-judged-original"], coverage["ids-judged-chain"], coverage["ids-judged-drawn"],
		coverage["ids-judged-one-byte"], coverage["ids-judged-own-prefixes-other"],
		coverage["ids-judged-other-prefixes-own"], coverage["ids-judged-four-apps"])
}

// p23Check runs one scenario and judges it. It returns "" when the property held.
func p23Check(t *testing.T, logs *testutil.LogBuffer, s p23Scenario, coverage map[string]int) string {
	t.Helper()

	out := s.Out
	exp := p23Resolve(out)
	env := p23NewEnv(t, s.IDs)
	defer env.close()

	slot := out.AppIdx
	appID := env.appIDs[slot]
	sender := env.senders[slot]
	rt := runtimeOf(t, env.o, appID)

	sender.sendFails = out.SendFails
	sender.notify = out.Notify
	sender.notifyErr = p23NotifyErr(out)

	// Every App slot gets recipients: the scenario's own slot gets the drawn
	// count, the others a fixed couple. Their presence is what makes "the
	// recipient set is App-scoped" and "no other App's Sender is used" real
	// claims rather than vacuous ones.
	for i := range env.appIDs {
		if i == slot {
			env.seed(t, i, out.Recipients)
			continue
		}
		env.seed(t, i, 2)
	}

	if msg := p23Run(t, env, out, rt, slot); msg != "" {
		return msg
	}
	coverage[p23CoverageKey(out)]++
	if out.Recipients == 0 {
		coverage["empty"]++
	}
	if out.Notify != testutil.NotifyNone && exp.notifications == 1 {
		coverage["notify-failed"]++
	}

	// --- the worker has fully exited; judge what it produced ----------------
	if msg := p23CheckRow(env, appID, exp); msg != "" {
		return msg
	}
	if msg := p23CheckSends(env, exp, slot); msg != "" {
		return msg
	}
	if msg := p23CheckNotification(env, exp, slot); msg != "" {
		return msg
	}
	if msg := p23CheckTerminalLog(logs, env, exp, slot); msg != "" {
		return msg
	}
	if exp.notifications == 1 {
		// Both texts were just held to p23CheckNoOtherApp.
		p23CountIDCoverage(coverage, s)
	}
	if msg := p23CheckNotifyFailureLog(logs, out, exp, appID); msg != "" {
		return msg
	}
	if got := env.fin.statusesFor(appID, p23ReqID); len(got) != 1 || got[0] != exp.terminal {
		return p23Fail("staging releases for (%s,%s) = %q, want exactly one carrying %q",
			appID, p23ReqID, got, exp.terminal)
	}

	// --- idempotent replays and worker re-entry -----------------------------
	if msg := p23CheckReplays(env, out, exp, slot); msg != "" {
		return msg
	}
	reentries := out.Replays + 1
	if msg := p23CheckReentry(env, exp, rt, slot, reentries); msg != "" {
		return msg
	}
	coverage["replays"] += out.Replays
	coverage["reentries"] += reentries

	// --- the aggregation carries the raw causes, and NOT the notification ---
	joined := env.o.StopBroadcasts()
	if got := len(env.o.bcErrs); got != exp.recorded {
		return p23Fail("aggregated broadcast errors = %d (%v), want %d; a failing terminal "+
			"notification must be log-only", got, joined, exp.recorded)
	}
	return ""
}

// p23CountIDCoverage records the App_ID shapes of a scenario whose terminal
// notification and terminal log line were judged by p23CheckNoOtherApp.
func p23CountIDCoverage(coverage map[string]int, s p23Scenario) {
	coverage["ids-judged-"+p23IDShapeNames[s.Shape]]++
	oneByte, ownPrefixesOther, otherPrefixesOwn := p23IDRelations(s.IDs, s.Out.AppIdx)
	if oneByte {
		coverage["ids-judged-one-byte"]++
	}
	if ownPrefixesOther {
		coverage["ids-judged-own-prefixes-other"]++
	}
	if otherPrefixesOwn {
		coverage["ids-judged-other-prefixes-own"]++
	}
	if len(s.IDs) == testutil.MaxBroadcastApps { // four
		coverage["ids-judged-four-apps"]++
	}
}

// p23CoverageKey names the realized worker exit path, splitting the normal exit
// by terminal class (and the `interrupted` class by whether shutdown landed before
// the first send) so the reported coverage shows every branch of p23Run was taken.
func p23CoverageKey(out testutil.BroadcastOutcome) string {
	switch {
	case out.Exit == testutil.WorkerExitNotTransitioned:
		return "not-transitioned"
	case out.Exit == testutil.WorkerExitFallbackFailed:
		return "fallback-failed"
	case out.Terminal == testutil.BroadcastTerminalFailed:
		return "terminal-failed"
	case out.Terminal == testutil.BroadcastTerminalInterrupted && out.Attempted() == 0:
		return "terminal-interrupted-immediate"
	case out.Terminal == testutil.BroadcastTerminalInterrupted:
		return "terminal-interrupted-mid-send"
	default:
		return "terminal-done"
	}
}

// ---------------------------------------------------------------------------
// Realization
// ---------------------------------------------------------------------------

// p23Run realizes the scenario's worker exit path and does not return until the
// worker has fully left runBroadcast — including its terminal notification and
// its staging release, both of which happen after the terminal write. Waiting on
// bcWG (not on the persisted status) is what makes that guarantee, and its
// elapsed time is the shutdown-budget measurement of requirement 10.16.
func p23Run(t *testing.T, env *p23Env, out testutil.BroadcastOutcome,
	rt *AppRuntime, slot int) string {
	t.Helper()

	appID := env.appIDs[slot]
	var drained time.Duration

	switch {
	case out.Exit == testutil.WorkerExitNotTransitioned:
		// Drive the job to running out of band, so the worker's own conditional
		// pending->running update matches no row and it owns no terminal state.
		if msg := p23CreateJob(env, appID); msg != "" {
			return msg
		}
		if ok, err := env.database.MarkBroadcastRunning(context.Background(), appID, p23ReqID); err != nil || !ok {
			return p23Fail("setup MarkBroadcastRunning ok=%v err=%v, want ok=true nil", ok, err)
		}
		p23LaunchWorker(env.o, rt, appID)
		drained = p23Drain(env.o)

	case out.Exit == testutil.WorkerExitFallbackFailed:
		// The trigger aborts the send gate but not the pending->failed fallback.
		p23InstallRunningTrigger(t, env.cfg)
		if msg := p23Accept(env, appID); msg != "" {
			return msg
		}
		drained = p23Drain(env.o)

	case out.Terminal == testutil.BroadcastTerminalFailed:
		// Break the recipient query and nothing else, so the worker finalizes
		// failed rather than done.
		dropDomainUserTable(t, env.cfg)
		if msg := p23Accept(env, appID); msg != "" {
			return msg
		}
		drained = p23Drain(env.o)

	case out.Terminal == testutil.BroadcastTerminalInterrupted && out.Attempted() == 0:
		// Shutdown lands before the first send. There is no send to park on, so
		// the gate is closed BEFORE the worker starts; it then breaks on its very
		// first gate check and finalize downgrades the would-be done to
		// interrupted. StartBroadcast cannot be the entry point here — a closed
		// gate refuses it — so the job is created out of band and the worker is
		// launched exactly the way StartBroadcast launches it.
		if msg := p23CreateJob(env, appID); msg != "" {
			return msg
		}
		if err := env.o.StopBroadcasts(); err != nil {
			return p23Fail("setup StopBroadcasts = %v, want nil", err)
		}
		p23LaunchWorker(env.o, rt, appID)
		drained = p23Drain(env.o)

	case out.Terminal == testutil.BroadcastTerminalInterrupted:
		// Shutdown lands after exactly Attempted() sends. The sender parks on
		// that send; the test then closes the gate and WAITS for bcCtx to be
		// cancelled (which happens strictly after bcClosed was set under bcMu)
		// before releasing it, so finalize is guaranteed to read a closed gate and
		// the loop is guaranteed to break on its next check.
		s := env.senders[slot]
		s.blockAt = out.Attempted()
		s.entered = make(chan struct{})
		s.release = make(chan struct{})
		if msg := p23Accept(env, appID); msg != "" {
			return msg
		}
		select {
		case <-s.entered:
		case <-time.After(p23ShutdownBudget):
			return p23Fail("worker never reached fan-out send #%d of %d", s.blockAt, out.Recipients)
		}
		stopped := make(chan time.Duration, 1)
		go func() {
			start := time.Now()
			_ = env.o.StopBroadcasts()
			stopped <- time.Since(start)
		}()
		<-env.o.bcCtx.Done()
		close(s.release)
		drained = <-stopped

	default:
		if msg := p23Accept(env, appID); msg != "" {
			return msg
		}
		drained = p23Drain(env.o)
	}

	if drained >= p23ShutdownBudget {
		return p23Fail("draining broadcast workers took %v, over the %v budget; the terminal "+
			"notification must not hold up graceful shutdown", drained, p23ShutdownBudget)
	}
	return ""
}

// p23CreateJob inserts the pending broadcast_job row directly, for the two exit
// paths StartBroadcast cannot set up (an already-running job, and a job accepted
// while the gate is closed).
func p23CreateJob(env *p23Env, appID string) string {
	created, _, err := env.database.CreateBroadcastJob(context.Background(), appID, p23ReqID, p23Message)
	if err != nil || !created {
		return p23Fail("setup CreateBroadcastJob created=%v err=%v, want created=true nil", created, err)
	}
	return ""
}

// p23Accept goes through StartBroadcast, so the ACCEPTANCE RECEIPT is real: its
// content is asserted here (requirement 10.9's first receipt), and it is the ONE
// message the administrator gets besides the terminal notification — which is
// what "no extra standalone completion message" means for an empty recipient set
// (requirement 10.12).
func p23Accept(env *p23Env, appID string) string {
	res, err := env.o.StartBroadcast(appID, p23ReqID, p23Message)
	if err != nil {
		return p23Fail("StartBroadcast = %v, want nil", err)
	}
	want := db.BroadcastResult{AppID: appID, RequestID: p23ReqID, Status: BroadcastStatusAccepted}
	if res != want {
		return p23Fail("acceptance receipt = %+v, want %+v", res, want)
	}
	return ""
}

// p23LaunchWorker starts the worker the way StartBroadcast starts it, so the
// worker is accounted for in bcWG and its terminal defer runs identically.
func p23LaunchWorker(o *IO, rt *AppRuntime, appID string) {
	o.bcWG.Add(1)
	go func() {
		defer o.bcWG.Done()
		o.runBroadcast(rt, appID, p23ReqID, p23Message)
	}()
}

// p23Drain waits for every broadcast worker to leave runBroadcast WITHOUT
// closing the gate, and reports how long that took. Not closing the gate matters
// twice: a `done` scenario must not be downgraded to interrupted by the wait
// itself, and the idempotent replays that follow must still meet an open gate.
func p23Drain(o *IO) time.Duration {
	start := time.Now()
	o.bcWG.Wait()
	return time.Since(start)
}

// ---------------------------------------------------------------------------
// Assertions
// ---------------------------------------------------------------------------

// p23CheckRow asserts the persisted job. Because the notification runs AFTER the
// terminal write and executes no SQL, the row matching the expectation exactly —
// field for field, including the sanitized summary — is the observable form of
// "a failing notification changes no persisted state" (requirement 10.16).
func p23CheckRow(env *p23Env, appID string, exp p23Expect) string {
	got, err := env.database.GetBroadcast(context.Background(), appID, p23ReqID)
	if err != nil {
		return p23Fail("GetBroadcast(%s,%s) = %v", appID, p23ReqID, err)
	}
	want := db.BroadcastResult{
		AppID:        appID,
		RequestID:    p23ReqID,
		Status:       exp.rowStatus,
		ErrorSummary: exp.summary,
		Total:        exp.total,
		Sent:         exp.sent,
		Failed:       exp.failed,
	}
	if exp.terminal == "" {
		// No terminal write happened, so no counts and no summary were persisted.
		want.ErrorSummary = ""
	}
	if got != want {
		return p23Fail("persisted job = %+v, want %+v", got, want)
	}
	return ""
}

// p23CheckSends asserts the fan-out: this App's Sender was used for exactly the
// first exp.fanout recipients OF THIS APP, no administrator was messaged as part
// of the fan-out, and no other App's Sender was touched at all (requirement
// 10.5). An empty recipient set means zero sends, not a degenerate one
// (requirement 10.12).
func p23CheckSends(env *p23Env, exp p23Expect, slot int) string {
	sent := env.senders[slot].fanoutSends()
	if len(sent) != exp.fanout {
		return p23Fail("fan-out sends = %d %q, want %d", len(sent), sent, exp.fanout)
	}
	own := env.recipients[slot]
	for i, target := range sent {
		if i >= len(own) || target != own[i] {
			return p23Fail("fan-out send #%d went to %q, want this App's recipient %q",
				i+1, target, p23Recipient(slot, i))
		}
		for j, admin := range env.admins {
			if target == admin {
				return p23Fail("fan-out send #%d went to App slot %d's administrator %q",
					i+1, j, admin)
			}
		}
	}
	for i, other := range env.senders {
		if i == slot {
			continue
		}
		if got := other.fanoutSends(); len(got) != 0 {
			return p23Fail("App slot %d's Sender made %d fan-out sends %q, want 0; App %s's "+
				"broadcast must not reach another App's Sender", i, len(got), got, env.appIDs[slot])
		}
		if got := other.notifications(); len(got) != 0 {
			return p23Fail("App slot %d's Sender delivered %d terminal notifications, want 0",
				i, len(got))
		}
	}
	return ""
}

// p23CheckNotification asserts requirement 10.9 / 10.16 for the terminal
// notification: exactly one per terminal state, through this App's Sender to this
// App's administrator, carrying the App_ID, the request_id, the terminal status
// value and the three counts with sent+failed <= total, naming no other App and
// no other App's open_id, and delivered on a bounded context that the shutdown
// cancel did not reach.
func p23CheckNotification(env *p23Env, exp p23Expect, slot int) string {
	bodies := env.senders[slot].notifications()
	if len(bodies) != exp.notifications {
		return p23Fail("terminal notifications = %d %q, want %d for terminal %q",
			len(bodies), bodies, exp.notifications, exp.terminal)
	}
	if exp.notifications == 0 {
		return ""
	}
	body := bodies[0]
	appID := env.appIDs[slot]

	// The machine-readable trailer identifies the App, the request and the
	// terminal status. Fields are compared for EQUALITY after parsing, never by
	// substring: a valid App_ID can be a single byte, so a substring search over
	// a receipt is guaranteed to produce false positives (requirement 15.26).
	fields := testutil.ParseLogFields(p23LastLine(body))
	for key, want := range map[string]string{
		"app_id":           appID,
		"request_id":       p23ReqID,
		"broadcast_status": exp.terminal,
	} {
		if got := fields[key]; got != want {
			return p23Fail("terminal notification %s = %q, want %q; body:\n%s", key, got, want, body)
		}
	}

	// The localized sentence is the catalog's own rendering of the three counts,
	// in Global_Config's default_lang (not the administrator's stored preference,
	// which would require a DB read the notification path must not make).
	wantBody := i18n.Tf(p23TerminalKey(exp.terminal), p23DefaultLang,
		p23ReqID, exp.total, exp.sent, exp.failed)
	if !strings.HasPrefix(body, wantBody) {
		return p23Fail("terminal notification body:\n%s\nwant it to open with the %s rendering:\n%s",
			body, p23TerminalKey(exp.terminal), wantBody)
	}
	if exp.sent+exp.failed > exp.total {
		return p23Fail("expected counts are inconsistent: sent=%d + failed=%d > total=%d",
			exp.sent, exp.failed, exp.total)
	}

	// Nothing belonging to another App may appear: not its App_ID, not its
	// administrator, not any of its recipients.
	if msg := p23CheckNoOtherApp(env, slot, "terminal notification", body); msg != "" {
		return msg
	}

	// The send is bounded and INDEPENDENT of the shutdown cancel.
	hadDeadline, budget, ctxErr := env.senders[slot].notifyContexts()
	if !hadDeadline[0] {
		return p23Fail("terminal notification context carried no deadline, want one bounded by %v",
			broadcastNotifyTimeout)
	}
	if budget[0] <= 0 || budget[0] > broadcastNotifyTimeout {
		return p23Fail("terminal notification context had %v left, want a positive budget of at most %v",
			budget[0], broadcastNotifyTimeout)
	}
	if ctxErr[0] != nil {
		return p23Fail("terminal notification context was already %v on entry; it must be derived "+
			"from context.Background(), not from the cancelled shutdown context", ctxErr[0])
	}
	return ""
}

// p23CheckTerminalLog asserts requirement 14.11: one terminal log line per
// terminal state, carrying this App's App_ID and name, the request_id, the
// terminal status value and the three counts, and no other App_ID.
//
// A terminal line is recognized by carrying BOTH a broadcast_status and a total
// field, which separates it from the notification-failure warning (which carries
// broadcast_status but no counts) and from any unrelated line.
func p23CheckTerminalLog(logs *testutil.LogBuffer, env *p23Env, exp p23Expect, slot int) string {
	appID := env.appIDs[slot]
	var terminal []string
	for _, line := range logs.Lines() {
		f := testutil.ParseLogFields(line)
		if _, hasStatus := f["broadcast_status"]; !hasStatus {
			continue
		}
		if _, hasTotal := f["total"]; !hasTotal {
			continue
		}
		terminal = append(terminal, line)
	}
	if len(terminal) != exp.notifications {
		return p23Fail("terminal log lines = %d %q, want %d for terminal %q",
			len(terminal), terminal, exp.notifications, exp.terminal)
	}
	if exp.notifications == 0 {
		return ""
	}

	line := terminal[0]
	if apps := testutil.ParseLogFieldsMulti(line)["app"]; len(apps) != 1 {
		return p23Fail("terminal log line carries %d app keys %q, want exactly 1:\n%s",
			len(apps), apps, line)
	}
	fields := testutil.ParseLogFields(line)
	for key, want := range map[string]string{
		"app":              appID,
		"app_name":         p23AppName(slot),
		"request_id":       p23ReqID,
		"broadcast_status": exp.terminal,
		"total":            fmt.Sprint(exp.total),
		"sent":             fmt.Sprint(exp.sent),
		"failed":           fmt.Sprint(exp.failed),
	} {
		if got := fields[key]; got != want {
			return p23Fail("terminal log %s = %q, want %q:\n%s", key, got, want, line)
		}
	}
	return p23CheckNoOtherApp(env, slot, "terminal log line", line)
}

// p23CheckNotifyFailureLog asserts the best-effort contract of requirement
// 10.16: a failing notification produces EXACTLY ONE log line naming the App, the
// request_id and the reason — and no retry, which is why one failing scenario can
// never produce two of them.
func p23CheckNotifyFailureLog(logs *testutil.LogBuffer, out testutil.BroadcastOutcome,
	exp p23Expect, appID string) string {
	var failures []string
	for _, line := range logs.Lines() {
		if strings.Contains(line, "notify admin failed") {
			failures = append(failures, line)
		}
	}
	want := 0
	if exp.notifications == 1 && out.Notify != testutil.NotifyNone {
		want = 1
	}
	if len(failures) != want {
		return p23Fail("notification-failure log lines = %d %q, want %d for injection %q",
			len(failures), failures, want, out.Notify)
	}
	if want == 0 {
		return ""
	}
	line := failures[0]
	if testutil.LogLineLevel(line) == testutil.LogLevelInfo {
		return p23Fail("notification-failure line carries no severity marker:\n%s", line)
	}
	fields := testutil.ParseLogFields(line)
	if fields["app"] != appID || fields["request_id"] != p23ReqID ||
		fields["broadcast_status"] != exp.terminal {
		return p23Fail("notification-failure line must carry app=%s request_id=%s "+
			"broadcast_status=%s:\n%s", appID, p23ReqID, exp.terminal, line)
	}
	if !strings.Contains(line, p23NotifyErr(out).Error()) {
		return p23Fail("notification-failure line does not carry the reason %q:\n%s",
			p23NotifyErr(out), line)
	}
	return ""
}

// p23AppIDKeys are the keys under which the two texts p23CheckNoOtherApp judges
// carry an App_ID: `app`, rendered by every log tag (requirement 14.1), and
// `app_id`, the key of the terminal notification's machine-readable trailer
// (formatBroadcastTerminal).
var p23AppIDKeys = []string{"app", "app_id"}

// p23CheckNoOtherApp asserts that text names no App but the scenario's own: no
// other App_ID, no other App's administrator, no other App's recipient.
//
// The judgement is PARSED, never substring-matched (requirement 15.26 (c);
// multi-app-support-remediation 2.30, F-008). A valid App_ID may be a single
// byte, and two valid App_IDs may prefix each other, so searching text for
// another App's App_ID misfires on legal input: App "a" occurs inside `app=`,
// inside `app_id=` and inside App "ab". Instead every line of text is split
// into its fields by testutil.ParseLogFieldsMulti — one line at a time, since
// the parser reads only the first line of its input while the notification's
// fields sit on its last — and a field leaks another App only when its VALUE
// EQUALS one of that App's identifiers:
//
//   - its App_ID, under one of p23AppIDKeys. Under any other key a value that
//     merely spells another App's App_ID is not that App's identity: `total=3`
//     beside an App named "3" would be the substring search's false positive
//     one level up;
//   - its administrator's or a recipient's open_id, under ANY key — an open_id
//     cannot be mistaken for a count, a status or a name.
//
// Every occurrence of a key is judged, not just the first, so `app=a app=ab`
// leaks App "ab" although ParseLogFields would read app=a alone. As produced,
// the two texts hold nothing outside fields but the terminal log line's `io:`
// prefix and the notification's localized sentence, which p23CheckNotification
// pins byte for byte (its only placeholders are the request_id and the three
// counts).
//
// It reads nothing of env but appIDs / admins / recipients, so
// TestP23NoOtherAppRuleSelfCheck feeds it constructed texts directly.
func p23CheckNoOtherApp(env *p23Env, slot int, what, text string) string {
	for n, line := range strings.Split(text, "\n") {
		fields := testutil.ParseLogFieldsMulti(line)
		keys := slices.Sorted(maps.Keys(fields))
		for i := range env.appIDs {
			if i == slot {
				continue
			}
			for _, key := range p23AppIDKeys {
				for _, value := range fields[key] {
					if value == env.appIDs[i] {
						return p23Fail("%s leaked App slot %d's App_ID: line %d carries %s=%q:\n%s",
							what, i, n+1, key, value, text)
					}
				}
			}
			openIDs := append([]string{env.admins[i]}, env.recipients[i]...)
			for _, key := range keys {
				for _, value := range fields[key] {
					if slices.Contains(openIDs, value) {
						return p23Fail("%s leaked App slot %d's open_id: line %d carries %s=%q:\n%s",
							what, i, n+1, key, value, text)
					}
				}
			}
		}
	}
	return ""
}

// p23CheckReplays asserts requirement 10.4 / 10.16 under replay: however many
// times the same (App_ID, request_id) is re-submitted, no worker is started, so
// the notification count stays 1. A replay either reads the persisted job back
// (gate open) or is refused outright (gate closed by the shutdown the
// `interrupted` scenarios performed) — neither can resend.
func p23CheckReplays(env *p23Env, out testutil.BroadcastOutcome, exp p23Expect, slot int) string {
	appID := env.appIDs[slot]
	persisted, err := env.database.GetBroadcast(context.Background(), appID, p23ReqID)
	if err != nil {
		return p23Fail("GetBroadcast before replays = %v", err)
	}
	for i := 0; i < out.Replays; i++ {
		res, err := env.o.StartBroadcast(appID, p23ReqID, p23Message)
		switch {
		case exp.gateClosed:
			if !errors.Is(err, ErrShuttingDown) {
				return p23Fail("replay %d after shutdown: err = %v, want ErrShuttingDown", i+1, err)
			}
			if res != (db.BroadcastResult{}) {
				return p23Fail("replay %d after shutdown returned %+v, want zero", i+1, res)
			}
		default:
			if err != nil {
				return p23Fail("replay %d: StartBroadcast = %v, want nil", i+1, err)
			}
			if res != persisted {
				return p23Fail("replay %d receipt = %+v, want the persisted job %+v",
					i+1, res, persisted)
			}
		}
		if msg := p23CheckUnchanged(env, exp, slot, fmt.Sprintf("replay %d", i+1)); msg != "" {
			return msg
		}
	}
	return ""
}

// p23CheckReentry asserts the same invariant against a re-entering WORKER rather
// than a re-submitting caller: running runBroadcast again on the same key always
// takes the affected==0 defensive exit (the row is no longer pending), so it
// sends nothing and notifies nobody — yet still releases a staging entry, because
// that release is unconditional (requirement 10.18). The notification count
// therefore stays 1 while the release count grows by one per re-entry.
func p23CheckReentry(env *p23Env, exp p23Expect, rt *AppRuntime, slot, reentries int) string {
	appID := env.appIDs[slot]
	for i := 0; i < reentries; i++ {
		env.o.runBroadcast(rt, appID, p23ReqID, p23Message)
		if msg := p23CheckUnchanged(env, exp, slot, fmt.Sprintf("worker re-entry %d", i+1)); msg != "" {
			return msg
		}
		if msg := p23CheckRow(env, appID, exp); msg != "" {
			return p23Fail("after worker re-entry %d: %s", i+1, msg)
		}
	}
	wantReleases := 1 + reentries
	if got := env.fin.statusesFor(appID, p23ReqID); len(got) != wantReleases {
		return p23Fail("staging releases after %d re-entries = %d %q, want %d (one per worker exit)",
			reentries, len(got), got, wantReleases)
	}
	if got := env.fin.count(); got != wantReleases {
		return p23Fail("total staging releases = %d, want %d; no other key may be released",
			got, wantReleases)
	}
	return ""
}

// p23CheckUnchanged asserts that a replay or a worker re-entry produced neither a
// new broadcast send nor a new terminal notification, on any App's Sender.
func p23CheckUnchanged(env *p23Env, exp p23Expect, slot int, what string) string {
	for i, s := range env.senders {
		wantFanout, wantNotify := 0, 0
		if i == slot {
			wantFanout, wantNotify = exp.fanout, exp.notifications
		}
		if got := len(s.fanoutSends()); got != wantFanout {
			return p23Fail("after %s App slot %d made %d fan-out sends, want %d (no resend)",
				what, i, got, wantFanout)
		}
		if got := len(s.notifications()); got != wantNotify {
			return p23Fail("after %s App slot %d delivered %d terminal notifications, want %d "+
				"(at most one per (App_ID, request_id))", what, i, got, wantNotify)
		}
	}
	return ""
}

// p23LastLine returns the last non-blank line of s, which is where the
// notification's machine-readable trailer lives (the localized sentence above it
// is itself multi-line).
func p23LastLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return lines[i]
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Self-check of p23CheckNoOtherApp (invariant RI7, F-008)
// ---------------------------------------------------------------------------

// p23SelfCheckEnv is the identifier part of a scenario world — all that
// p23CheckNoOtherApp reads — for one App slot per id, with the administrators
// and recipients the property's own naming gives those slots.
func p23SelfCheckEnv(ids ...string) *p23Env {
	env := &p23Env{}
	for i, id := range ids {
		env.appIDs = append(env.appIDs, id)
		env.admins = append(env.admins, p23Admin(i))
		env.recipients = append(env.recipients, []string{p23Recipient(i, 0), p23Recipient(i, 1)})
	}
	return env
}

// p23SelfCheckLogLine renders the terminal log line of App id, named after
// slot, in the shape runBroadcast writes it (its `app=` / `app_name=` part
// comes from the production LogTag).
func p23SelfCheckLogLine(id string, slot int) string {
	tag := config.App{ID: id, Name: p23AppName(slot)}.LogTag()
	return fmt.Sprintf("io: %s request_id=%s broadcast_status=%s total=2 sent=2 failed=0",
		tag, p23ReqID, db.BroadcastStatusDone)
}

// p23SelfCheckNotification renders App id's terminal notification with the
// production formatter: the localized sentence, then the trailer line.
func p23SelfCheckNotification(id string) string {
	o := &IO{cfg: &config.Config{DefaultLang: p23DefaultLang}}
	return o.formatBroadcastTerminal(id, p23ReqID,
		&bcTerminal{status: db.BroadcastStatusDone, total: 2, sent: 2})
}

// p23SubstringLeak is the judgement p23CheckNoOtherApp had before
// multi-app-support-remediation 2.30 — "another App's App_ID occurs somewhere
// in text". It judges nothing here: the self-check only uses it to show that a
// false-leak sample really separates the old judgement from the new one.
func p23SubstringLeak(env *p23Env, slot int, text string) bool {
	for i, id := range env.appIDs {
		if i != slot && strings.Contains(text, id) {
			return true
		}
	}
	return false
}

// TestP23NoOtherAppRuleSelfCheck is invariant RI7's self-check for F-008: the
// judgement p23CheckNoOtherApp makes is exercised in BOTH directions on
// constructed texts fed to p23CheckNoOtherApp ITSELF, never to a copy of its
// rule.
//
//   - A real leak must be reported: a line tagged app=ab while the broadcast
//     is slot "a"'s (and the reverse), the leak sitting on the notification's
//     trailer below its localized sentence, a second `app` key, and another
//     App's administrator or recipient under any key. Each is paired with its
//     defect-free twin, which must be accepted, so the report is provably
//     caused by that one defect.
//   - A false leak must NOT be reported: a text that names only its own App
//     while another App's App_ID occurs in it as a substring — App "a" inside
//     `app=ab`, inside the key `app_id`, inside `broadcast_status`; App "team"
//     inside "team-a". For each, p23SubstringLeak confirms the pre-2.30
//     judgement WOULD have reported it, so the sample is one the two
//     judgements disagree on.
//
// The literal pairing of the task's second direction — a line carrying only
// app=a while another App is "ab" — is kept as a plain negative: "ab" occurs
// nowhere in that line, so the old judgement does not misfire on it either
// (F-124); the separating sample is the reversed prefix relation above.
//
// Validates: Requirements 2.30, 3.29
func TestP23NoOtherAppRuleSelfCheck(t *testing.T) {
	prefixPair := p23SelfCheckEnv("a", "ab")
	ownA := p23SelfCheckLogLine("a", 0)

	t.Run("a real leak is reported", func(t *testing.T) {
		for _, c := range []struct {
			name     string
			env      *p23Env
			slot     int
			text     string
			twin     string
			leakSlot int
		}{
			{
				name: "log line tagged app=ab for slot a",
				env:  prefixPair, slot: 0,
				text: p23SelfCheckLogLine("ab", 1), twin: ownA, leakSlot: 1,
			},
			{
				name: "log line tagged app=a for slot ab",
				env:  prefixPair, slot: 1,
				text: p23SelfCheckLogLine("a", 0), twin: p23SelfCheckLogLine("ab", 1), leakSlot: 0,
			},
			{
				name: "notification trailer app_id=ab below the sentence, for slot a",
				env:  prefixPair, slot: 0,
				text: p23SelfCheckNotification("ab"), twin: p23SelfCheckNotification("a"), leakSlot: 1,
			},
			{
				name: "second app key app=ab on slot a's line",
				env:  prefixPair, slot: 0,
				text: ownA + " app=ab", twin: ownA, leakSlot: 1,
			},
			{
				name: "another App's administrator under any key",
				env:  prefixPair, slot: 0,
				text: ownA + " admin_open_id=" + p23Admin(1), twin: ownA + " admin_open_id=" + p23Admin(0),
				leakSlot: 1,
			},
			{
				name: "another App's recipient under any key",
				env:  prefixPair, slot: 0,
				text: ownA + " open_id=" + p23Recipient(1, 1), twin: ownA + " open_id=" + p23Recipient(0, 1),
				leakSlot: 1,
			},
		} {
			t.Run(c.name, func(t *testing.T) {
				msg := p23CheckNoOtherApp(c.env, c.slot, "self-check text", c.text)
				if msg == "" {
					t.Fatalf("p23CheckNoOtherApp accepted a text naming App slot %d (%q) for slot %d (%q):\n%s",
						c.leakSlot, c.env.appIDs[c.leakSlot], c.slot, c.env.appIDs[c.slot], c.text)
				}
				if want := fmt.Sprintf("leaked App slot %d's", c.leakSlot); !strings.Contains(msg, want) {
					t.Errorf("p23CheckNoOtherApp reported %q, want it to blame App slot %d", msg, c.leakSlot)
				}
				if msg := p23CheckNoOtherApp(c.env, c.slot, "self-check twin", c.twin); msg != "" {
					t.Errorf("p23CheckNoOtherApp rejects the defect-free twin, so the sample does not "+
						"isolate its defect: %s", msg)
				}
			})
		}
	})

	t.Run("a false leak is not reported", func(t *testing.T) {
		for _, c := range []struct {
			name string
			env  *p23Env
			slot int
			text string
			// oldReports is whether the pre-2.30 substring judgement reports
			// the text — true for every sample that separates the two.
			oldReports bool
		}{
			{
				name: "slot ab's own log line beside App a",
				env:  prefixPair, slot: 1, text: p23SelfCheckLogLine("ab", 1), oldReports: true,
			},
			{
				name: "slot ab's own notification beside App a",
				env:  prefixPair, slot: 1, text: p23SelfCheckNotification("ab"), oldReports: true,
			},
			{
				name: "slot team-a's own notification beside Apps team and e",
				env:  p23SelfCheckEnv("team", "team-a", "e"), slot: 1,
				text: p23SelfCheckNotification("team-a"), oldReports: true,
			},
			{
				name: "slot a's own log line beside App ab (the literal pairing)",
				env:  prefixPair, slot: 0, text: ownA, oldReports: false,
			},
		} {
			t.Run(c.name, func(t *testing.T) {
				if got := p23SubstringLeak(c.env, c.slot, c.text); got != c.oldReports {
					t.Fatalf("the pre-2.30 substring judgement reports this text: %v, want %v; the "+
						"sample no longer shows what it is listed for:\n%s", got, c.oldReports, c.text)
				}
				if msg := p23CheckNoOtherApp(c.env, c.slot, "self-check text", c.text); msg != "" {
					t.Errorf("p23CheckNoOtherApp reported a text that names only its own App: %s", msg)
				}
			})
		}
	})
}
