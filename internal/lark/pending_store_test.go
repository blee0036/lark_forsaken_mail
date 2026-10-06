package lark

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	"lark-forsaken-mail/internal/testutil"
)

// pending_store_test.go is Property 18: the pending-broadcast staging store's
// capacity liveness, per-App accounting and "exactly one removal" (requirements
// 10.7, 10.10, 10.13, 10.14, 10.15, 10.18).
//
// The sample is a testutil.PendingOpSeq: an interleaving of the store's entry
// points (put / get / claim / cancel) plus the two non-entry transitions
// (markRunning / consume) and the four worker exit paths, over 2..3 App_IDs, with
// a clock advance from {0, 1ms, 1min, 11min} on every step and an optional
// capacity preload. The clock is the injected `now` stub, so expiry is
// deterministic rather than wall-clock dependent.
//
// The driver keeps a SHADOW MODEL of the store (psModel) that re-derives every
// outcome from the phase machine and the lazy purge, and after every step it
// walks the real store under its lock and asserts:
//
//	state equality  — the store holds exactly the model's entries, so every
//	                  operation's result AND side effect is pinned, not just its
//	                  return value;
//	(a) accounting  — perApp[appID] equals the number of that App's entries and
//	                  the App's valid-entry count never exceeds maxPendingPerApp;
//	(b) running     — a phaseRunning entry survives every purge, at any clock
//	                  advance, and goes on being counted;
//	(c) exactly one — each acceptance (a successful markRunning) is removed
//	                  exactly once, on whichever worker exit path arrives, and a
//	                  redundant removal does not decrement the App's count again;
//	(e) per-App     — an operation on one App_ID changes no other App_ID's
//	                  valid-entry count;
//	(g) markRunning — acceptance keeps the entry and its capacity slot.
//
// (d) is checked at the sequence boundary, where the App's valid count decides:
// full => put is rejected and removes nothing; not full => put succeeds (the
// all-expired case, which the aged preload produces, is counted separately).
//
// (f) needs a real Bot, IO and database, so it runs on the first psDBSamples
// samples only: it drives the confirm-card callback onto an expired entry and
// onto a phaseRunning entry and asserts the store, the database and the Sender
// call count together.
//
// (b), (c) and (g) say something only about ACCEPTED entries, so after the run the
// coverage they depend on is asserted, not merely logged: the number of
// acceptances, of steps an aged running entry survived, and of claims and cancels
// that hit a running entry must each reach its psMin* lower bound (design.md §5
// F-143; before GenPendingOps emitted the lifecycle directly, 30% of all runs
// accepted nothing and these three claims held vacuously).
//
// Validates: Requirements 10.7, 10.10, 10.13, 10.14, 10.15, 10.18

const (
	// psMinSuccessfulTests is the number of samples the property must survive.
	psMinSuccessfulTests = 100

	// psDBSamples is how many samples additionally run the DB-backed claim
	// checks (f). Each one builds a real fixture (temp database + migration + IO),
	// so a handful is enough to cover the two branches while keeping the property
	// fast.
	psDBSamples = 3
)

// The lower bounds a run's COVERAGE must reach (psCoverage.assertReached, design.md
// §5 F-143). A seed census replayed the property the way TestingRun runs it
// (GenPendingOps, MinSuccessfulTests = 100) for seeds 1..20000: each bound is at
// most about a quarter of the smallest value any of those runs produced and at
// least 6 standard deviations below the mean, so a correct run does not miss it;
// and each is above the largest value the generator produced for seeds 1..5000
// before it emitted the accepted-entry lifecycle directly, so a regression to that
// reach rate fails every run instead of slipping through.
const (
	// psMinAccepted bounds the successful markRunning calls: census minimum 409,
	// mean 546 (sd 36.7); before: maximum 7, none at all in 30.0% of the runs.
	psMinAccepted = 100
	// psMinAgedRunning bounds the steps after which a running entry older than
	// the TTL was still present (claim (b)): census minimum 24053, mean 36464
	// (sd 3569); before: maximum 676.
	psMinAgedRunning = 5000
	// psMinClaimsRunning bounds the claims that hit a running entry
	// (claimRunning): census minimum 116, mean 204.5 (sd 24.1); before:
	// maximum 7.
	psMinClaimsRunning = 30
	// psMinCancelsRunning bounds the cancels that hit a running entry
	// (cancelRunning): census minimum 33, mean 76.9 (sd 11.4); before:
	// maximum 4.
	psMinCancelsRunning = 8
)

// psBase is the fake clock's origin. Every advance is a multiple of the drawn
// {0, 1ms, 1min, 11min} steps, so "expired" is an exact arithmetic fact.
var psBase = time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)

// psApps maps an App slot index to an App_ID. The generator draws 2..3 slots.
var psApps = []string{"app-a", "app-b", "app-c"}

// ---------------------------------------------------------------------------
// The shadow model
// ---------------------------------------------------------------------------

// psEntry is the model's copy of one staging entry.
type psEntry struct {
	message   string
	createdAt time.Time
	phase     pendingPhase
}

// psModel re-derives the store's behaviour from the phase machine and the lazy
// purge. It is deliberately written from the requirements rather than by calling
// the store, so a divergence between the two is a real defect in one of them.
type psModel struct {
	ttl time.Duration
	max int
	m   map[pendingKey]psEntry
}

func newPsModel(ttl time.Duration, max int) *psModel {
	return &psModel{ttl: ttl, max: max, m: make(map[pendingKey]psEntry)}
}

// purge removes appID's expired open/confirming entries and returns their
// request_ids (requirement 10.13). A phaseRunning entry is never purged, however
// old it is (requirement 10.18).
func (mo *psModel) purge(appID string, now time.Time) map[string]struct{} {
	var purged map[string]struct{}
	for k, e := range mo.m {
		if k.appID != appID || e.phase == phaseRunning || now.Sub(e.createdAt) < mo.ttl {
			continue
		}
		delete(mo.m, k)
		if purged == nil {
			purged = make(map[string]struct{})
		}
		purged[k.requestID] = struct{}{}
	}
	return purged
}

// entries counts appID's present entries, which is what the capacity test
// compares against right after a purge (all survivors are then valid).
func (mo *psModel) entries(appID string) int {
	n := 0
	for k := range mo.m {
		if k.appID == appID {
			n++
		}
	}
	return n
}

func (mo *psModel) put(appID, requestID, message string, now time.Time) error {
	mo.purge(appID, now)
	key := pendingKey{appID: appID, requestID: requestID}
	if cur, ok := mo.m[key]; ok {
		// A running key is left strictly alone: its worker owes it one removal.
		if cur.phase == phaseRunning {
			return ErrTooManyPending
		}
	} else if mo.entries(appID) >= mo.max {
		return ErrTooManyPending // requirement 10.7: reject, evict nothing
	}
	mo.m[key] = psEntry{message: message, createdAt: now, phase: phaseOpen}
	return nil
}

func (mo *psModel) get(appID, requestID string, now time.Time) (psEntry, bool) {
	mo.purge(appID, now)
	e, ok := mo.m[pendingKey{appID: appID, requestID: requestID}]
	return e, ok
}

func (mo *psModel) claim(appID, requestID string, now time.Time) (string, claimResult) {
	purged := mo.purge(appID, now)
	key := pendingKey{appID: appID, requestID: requestID}
	e, ok := mo.m[key]
	if !ok {
		if _, expired := purged[requestID]; expired {
			return "", claimExpired
		}
		return "", claimMissing
	}
	switch e.phase {
	case phaseConfirming:
		return "", claimInFlight
	case phaseRunning:
		return "", claimRunning
	}
	e.phase = phaseConfirming
	mo.m[key] = e
	return e.message, claimOK
}

func (mo *psModel) cancel(appID, requestID string, now time.Time) cancelResult {
	mo.purge(appID, now)
	key := pendingKey{appID: appID, requestID: requestID}
	e, ok := mo.m[key]
	if !ok {
		return cancelMissing
	}
	switch e.phase {
	case phaseConfirming:
		return cancelInFlight
	case phaseRunning:
		return cancelRunning
	}
	delete(mo.m, key)
	return cancelDone
}

// markRunning is the only transition with no purge of its own: it is not an entry
// point. acceptedAt takes part in no decision, so the model does not track it.
func (mo *psModel) markRunning(appID, requestID string) bool {
	key := pendingKey{appID: appID, requestID: requestID}
	e, ok := mo.m[key]
	if !ok || e.phase != phaseConfirming {
		return false
	}
	e.phase = phaseRunning
	mo.m[key] = e
	return true
}

func (mo *psModel) remove(key pendingKey) { delete(mo.m, key) }

// psState is the per-App accounting one pass over a store (or model) yields.
type psState struct {
	// valid[appID] is the App's valid-entry count under requirement 10.7 /
	// 10.18: running entries plus open/confirming entries younger than the TTL.
	valid map[string]int
	// entries[appID] is the App's present-entry count, expired ones included.
	entries map[string]int
	// running lists the keys in phaseRunning.
	running []pendingKey
	// agedRunning counts running entries whose age has passed the TTL, i.e. the
	// ones claim (b) is actually about.
	agedRunning int
}

// state is the model's own accounting pass, used as the "before" side of a step.
// The model and the store are proven equal at every step boundary, so reading the
// model here costs one pass instead of copying the store's map.
func (mo *psModel) state(now time.Time) psState {
	st := psState{valid: make(map[string]int, 3), entries: make(map[string]int, 3)}
	for k, e := range mo.m {
		st.entries[k.appID]++
		if e.phase == phaseRunning {
			st.valid[k.appID]++
			st.running = append(st.running, k)
			if now.Sub(e.createdAt) >= mo.ttl {
				st.agedRunning++
			}
			continue
		}
		if now.Sub(e.createdAt) < mo.ttl {
			st.valid[k.appID]++
		}
	}
	return st
}

// ---------------------------------------------------------------------------
// Store inspection
// ---------------------------------------------------------------------------

// psCheckStore walks the store under its lock and validates it against the model
// in a single pass: entry-for-entry equality, the perApp accounting invariant and
// the capacity bound. It returns the store's own accounting so the caller can
// compare it across a step.
func psCheckStore(s *pendingBroadcastStore, mo *psModel, now time.Time) (psState, string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	st := psState{valid: make(map[string]int, 3), entries: make(map[string]int, 3)}
	for k, pb := range s.m {
		want, ok := mo.m[k]
		if !ok {
			return st, sgFailf("store holds entry %+v that the model does not", k)
		}
		if pb.message != want.message || !pb.createdAt.Equal(want.createdAt) || pb.phase != want.phase {
			return st, sgFailf("entry %+v = (msg=%q,created=%v,phase=%d), want (msg=%q,created=%v,phase=%d)",
				k, pb.message, pb.createdAt, pb.phase, want.message, want.createdAt, want.phase)
		}
		st.entries[k.appID]++
		switch {
		case pb.phase == phaseRunning:
			st.valid[k.appID]++
			st.running = append(st.running, k)
			if now.Sub(pb.createdAt) >= s.ttl {
				st.agedRunning++
			}
		case now.Sub(pb.createdAt) < s.ttl:
			st.valid[k.appID]++
		}
	}
	if len(s.m) != len(mo.m) {
		return st, sgFailf("store holds %d entries, want %d (the model's): an entry the model expects is missing",
			len(s.m), len(mo.m))
	}
	// (a) the O(1) capacity counter must not diverge from the map it summarizes:
	// a double removal shows up here as an under-count, a missed one as a leak.
	for appID, n := range st.entries {
		if got := s.perApp[appID]; got != n {
			return st, sgFailf("perApp[%s] = %d, want %d (accounting diverged from the map)", appID, got, n)
		}
	}
	for appID, got := range s.perApp {
		if got != st.entries[appID] {
			return st, sgFailf("perApp[%s] = %d but the map holds %d entries for it", appID, got, st.entries[appID])
		}
		if got > s.maxPerApp {
			return st, sgFailf("perApp[%s] = %d, want <= %d (requirement 10.7)", appID, got, s.maxPerApp)
		}
	}
	for appID, n := range st.valid {
		if n > s.maxPerApp {
			return st, sgFailf("valid entries of %s = %d, want <= %d (requirements 10.7, 10.18)", appID, n, s.maxPerApp)
		}
	}
	return st, ""
}

// ---------------------------------------------------------------------------
// The driver
// ---------------------------------------------------------------------------

// psAcceptance is one accepted broadcast: a markRunning that returned true. Its
// worker owes the staging exactly one removal (requirement 10.18).
type psAcceptance struct {
	key      pendingKey
	step     int
	removals int
}

// psDriver replays one sample against the store and the model together.
type psDriver struct {
	store *pendingBroadcastStore
	model *psModel
	apps  []string
	clock time.Time
	// live maps a key to its still-unremoved acceptance.
	live map[pendingKey]*psAcceptance
	all  []*psAcceptance
	cov  *psCoverage
}

// runOp advances the clock, performs one operation on both the store and the
// model, compares their results and then re-checks every invariant.
func (d *psDriver) runOp(op testutil.PendingOp) string {
	d.clock = d.clock.Add(op.Advance)
	appID := d.apps[op.AppIdx]
	key := pendingKey{appID: appID, requestID: op.RequestID}
	before := d.model.state(d.clock)
	d.cov.kinds[op.Kind]++

	// removalTarget is true when this operation is allowed to remove `key`; every
	// other disappearance of a running entry falsifies claim (b).
	removalTarget := false

	switch op.Kind {
	case testutil.PendingPut:
		wantErr := d.model.put(appID, op.RequestID, op.Message, d.clock)
		gotErr := d.store.put(appID, op.RequestID, op.Message)
		full := errors.Is(gotErr, ErrTooManyPending)
		if gotErr != nil && !full {
			return sgFailf("put = %v, want nil or ErrTooManyPending", gotErr)
		}
		if full != (wantErr != nil) {
			return sgFailf("put = %v, want %v", gotErr, wantErr)
		}
		if full {
			d.cov.putRejected++
		}

	case testutil.PendingGet:
		wantEntry, wantOK := d.model.get(appID, op.RequestID, d.clock)
		got, gotOK := d.store.get(appID, op.RequestID)
		if gotOK != wantOK {
			return sgFailf("get present = %v, want %v", gotOK, wantOK)
		}
		if gotOK && (got.message != wantEntry.message || got.phase != wantEntry.phase) {
			return sgFailf("get = (msg=%q,phase=%d), want (msg=%q,phase=%d)",
				got.message, got.phase, wantEntry.message, wantEntry.phase)
		}

	case testutil.PendingClaim:
		wantMsg, wantRes := d.model.claim(appID, op.RequestID, d.clock)
		gotMsg, gotRes := d.store.claim(appID, op.RequestID)
		if gotRes != wantRes || gotMsg != wantMsg {
			return sgFailf("claim = (%q,%d), want (%q,%d)", gotMsg, gotRes, wantMsg, wantRes)
		}
		d.cov.claims[gotRes]++

	case testutil.PendingCancel:
		wantRes := d.model.cancel(appID, op.RequestID, d.clock)
		gotRes := d.store.cancel(appID, op.RequestID)
		if gotRes != wantRes {
			return sgFailf("cancel = %d, want %d", gotRes, wantRes)
		}
		d.cov.cancels[gotRes]++

	case testutil.PendingMarkRunning:
		want := d.model.markRunning(appID, op.RequestID)
		got := d.store.markRunning(appID, op.RequestID)
		if got != want {
			return sgFailf("markRunning = %v, want %v", got, want)
		}
		if got {
			// (g) acceptance keeps the entry AND its capacity slot.
			if _, phase, ok := peekPending(d.store, appID, op.RequestID); !ok || phase != phaseRunning {
				return sgFailf("after markRunning the entry = (phase=%d,present=%v), want present & running (requirement 10.18)", phase, ok)
			}
			if d.live[key] != nil {
				return sgFailf("markRunning accepted %+v while its previous acceptance (step %d) is still unremoved", key, d.live[key].step)
			}
			acc := &psAcceptance{key: key, step: d.cov.ops}
			d.live[key] = acc
			d.all = append(d.all, acc)
			d.cov.accepted++
		}

	case testutil.PendingConsume:
		d.model.remove(key)
		d.store.consume(appID, op.RequestID)
		removalTarget = true

	case testutil.PendingWorkerExit:
		// Every one of the four exit paths funnels into the SAME unconditional
		// staging release (io.emitBroadcastTerminal step ③ -> BroadcastFinalized
		// -> consume), which is exactly what makes the removal path-independent.
		d.cov.exits[op.Exit]++
		d.model.remove(key)
		d.store.consume(appID, op.RequestID)
		removalTarget = true
		if _, _, ok := peekPending(d.store, appID, op.RequestID); ok {
			return sgFailf("entry still present after a %s worker exit, want removed (requirements 10.14, 10.18)", op.Exit)
		}
		// (c) the removal must not happen twice: a redundant release of the same
		// key is a no-op, so the App's accounting is unchanged. psCheckStore below
		// would catch a second decrement as a divergence.
		d.store.consume(appID, op.RequestID)

	default:
		return sgFailf("unhandled operation kind %q", op.Kind)
	}

	after, msg := psCheckStore(d.store, d.model, d.clock)
	if msg != "" {
		return msg
	}
	d.cov.agedRunning += after.agedRunning

	// (b) + (c): a running entry may only disappear when this very operation
	// removed that key; every other disappearance is a purge touching a
	// phaseRunning entry, which requirement 10.18 forbids.
	for _, k := range before.running {
		if _, ok := d.model.m[k]; ok {
			continue
		}
		if !removalTarget || k != key {
			return sgFailf("running entry %+v disappeared on a %s of %+v (requirement 10.18: the purge must not touch it)", k, op.Kind, key)
		}
		if msg := d.recordRemoval(k); msg != "" {
			return msg
		}
	}

	// (e) per-App accounting: this operation touched one App_ID only.
	for _, other := range d.apps {
		if other == appID {
			continue
		}
		if after.valid[other] != before.valid[other] {
			return sgFailf("valid entries of %s changed from %d to %d during a %s on %s (requirement 10.7: per-App accounting)",
				other, before.valid[other], after.valid[other], op.Kind, appID)
		}
	}
	return ""
}

// recordRemoval books the one removal an acceptance is owed.
func (d *psDriver) recordRemoval(k pendingKey) string {
	acc := d.live[k]
	if acc == nil {
		return sgFailf("running entry %+v was removed but no acceptance is on record for it", k)
	}
	acc.removals++
	delete(d.live, k)
	d.cov.removals++
	if acc.removals != 1 {
		return sgFailf("acceptance of %+v (step %d) was removed %d times, want exactly 1 (requirement 10.18)", k, acc.step, acc.removals)
	}
	return ""
}

// finish drains the still-running entries the way production does — one worker
// exit each — and then asserts claim (c) over the whole sample: every acceptance
// removed exactly once, nothing accepted left behind.
func (d *psDriver) finish() string {
	keys := make([]pendingKey, 0, len(d.live))
	for k := range d.live {
		keys = append(keys, k)
	}
	for _, k := range keys {
		d.model.remove(k)
		d.store.consume(k.appID, k.requestID)
		if _, _, ok := peekPending(d.store, k.appID, k.requestID); ok {
			return sgFailf("entry %+v still present after its worker exit", k)
		}
		if msg := d.recordRemoval(k); msg != "" {
			return msg
		}
		if _, msg := psCheckStore(d.store, d.model, d.clock); msg != "" {
			return msg
		}
	}
	st, msg := psCheckStore(d.store, d.model, d.clock)
	if msg != "" {
		return msg
	}
	if len(st.running) != 0 {
		return sgFailf("%d accepted entries remain after every worker exited, want 0 (no entry may be retained forever)", len(st.running))
	}
	for _, acc := range d.all {
		if acc.removals != 1 {
			return sgFailf("acceptance of %+v (step %d) was removed %d times, want exactly 1 (requirement 10.18)", acc.key, acc.step, acc.removals)
		}
	}
	return ""
}

// checkLiveness is claim (d) at the sequence boundary: for every App_ID the next
// put either succeeds (the App is not full after the purge — in particular when
// all of its entries are expired open/confirming ones) or is rejected with
// ErrTooManyPending WITHOUT removing anything.
func (d *psDriver) checkLiveness() string {
	for _, appID := range d.apps {
		before := d.model.state(d.clock)
		full := before.valid[appID] >= maxPendingPerApp
		requestID := "liveness-probe"

		wantErr := d.model.put(appID, requestID, "probe", d.clock)
		gotErr := d.store.put(appID, requestID, "probe")
		if (gotErr != nil) != (wantErr != nil) {
			return sgFailf("liveness put on %s = %v, want %v", appID, gotErr, wantErr)
		}
		after, msg := psCheckStore(d.store, d.model, d.clock)
		if msg != "" {
			return msg
		}

		if full {
			if !errors.Is(gotErr, ErrTooManyPending) {
				return sgFailf("put on a full app (%d valid entries) = %v, want ErrTooManyPending (requirement 10.7)",
					before.valid[appID], gotErr)
			}
			// Rejected: not one valid entry was dropped to make room.
			if after.valid[appID] != before.valid[appID] {
				return sgFailf("a rejected put changed %s's valid entries from %d to %d, want unchanged (requirement 10.7)",
					appID, before.valid[appID], after.valid[appID])
			}
			d.cov.livenessRejected++
			continue
		}
		if gotErr != nil {
			return sgFailf("put on an app with %d valid entries = %v, want nil (requirement 10.13: liveness)",
				before.valid[appID], gotErr)
		}
		if before.valid[appID] == 0 && before.entries[appID] > 0 {
			// The case requirement 10.13 is written for: every entry of the App is
			// an expired open/confirming one, and the next put still gets in.
			d.cov.livenessAllExpired++
		}
		if got := d.store.countValid(appID); got != before.valid[appID]+1 {
			return sgFailf("countValid(%s) after an accepted put = %d, want %d", appID, got, before.valid[appID]+1)
		}
		d.model.purge(appID, d.clock) // countValid purged the store; keep the model level
		d.cov.livenessAccepted++

		d.model.remove(pendingKey{appID: appID, requestID: requestID})
		d.store.consume(appID, requestID)
		if _, msg := psCheckStore(d.store, d.model, d.clock); msg != "" {
			return msg
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// (f) the confirm-card callback over a real Bot, IO and database
// ---------------------------------------------------------------------------

// psCheckConfirmClaims is claim (f). Both halves run against the real
// onCardAction path, so the store, the database and the Sender call count are
// asserted together:
//
//	expired  — the confirm arrives after the TTL: the entry is removed, no job is
//	           created, the Sender is not called and the admin is told to start a
//	           new broadcast (requirements 10.10, 10.15);
//	running  — the confirm hits an accepted entry: the persisted status is
//	           replayed, no broadcast is sent and the entry is left exactly as it
//	           was, for its own worker to remove (requirements 10.4, 10.18).
func psCheckConfirmClaims(t *testing.T, expiredID, runningID string) string {
	t.Helper()
	b, rec := newCommandBot(t)
	// The clock stub is installed before any worker exists, and only this
	// goroutine advances it; the worker's staging release (consume) never reads it.
	clock := psBase
	b.pendingBc.now = func() time.Time { return clock }
	ctx := context.Background()

	// --- expired -------------------------------------------------------------
	putPending(t, b, expiredID, "expired broadcast")
	clock = clock.Add(pendingBroadcastTTL) // exactly at the TTL: expired
	sends := rec.count()
	resp, oc, err := b.onCardAction(ctx, cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": expiredID}))
	if err != nil || oc != dedup.Committed {
		return sgFailf("expired confirm: outcome=%v err=%v, want Committed/nil", oc, err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != i18n.T("broadcast_expired", "en") {
		return sgFailf("expired confirm toast = %v, want broadcast_expired (requirements 10.10, 10.15)", resp)
	}
	if _, _, ok := peekPending(b.pendingBc, b.AppID(), expiredID); ok {
		return sgFailf("the expired entry survived the confirm, want removed (requirement 10.15)")
	}
	if got := rec.count(); got != sends {
		return sgFailf("Sender calls during an expired confirm = %d, want %d (requirement 10.15: zero)", got-sends, 0)
	}
	if _, gerr := b.io.GetBroadcast(b.AppID(), expiredID); !errors.Is(gerr, db.ErrBroadcastNotFound) {
		return sgFailf("GetBroadcast after an expired confirm = %v, want ErrBroadcastNotFound (no job created)", gerr)
	}

	// --- running -------------------------------------------------------------
	// First a real accepted broadcast, so a persisted terminal state exists to
	// replay. newCommandBot binds no recipients, so its worker finalizes to done.
	putPending(t, b, runningID, "hello everyone")
	if _, oc, err := b.onCardAction(ctx, cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": runningID})); err != nil || oc != dedup.Committed {
		return sgFailf("accepting confirm: outcome=%v err=%v, want Committed/nil", oc, err)
	}
	done := waitForBroadcastStatus(t, b, runningID, db.BroadcastStatusDone)
	waitForPendingGone(t, b, runningID) // the release is the worker's LAST step
	sends = rec.count()

	// Re-stage the same key as an accepted entry, the state a confirm racing a
	// still-sending worker sees.
	putPending(t, b, runningID, "second body")
	if _, res := b.pendingBc.claim(b.AppID(), runningID); res != claimOK {
		return sgFailf("claim setup = %d, want claimOK", res)
	}
	if !b.pendingBc.markRunning(b.AppID(), runningID) {
		return sgFailf("markRunning setup = false, want true")
	}
	resp, oc, err = b.onCardAction(ctx, cardAction(testAdminOpenID,
		map[string]interface{}{"action": actionBroadcastConfirm, "request_id": runningID}))
	if err != nil || oc != dedup.Committed {
		return sgFailf("running confirm: outcome=%v err=%v, want Committed/nil", oc, err)
	}
	want := broadcastReceipt(runningID, done, nil, "en")
	if resp == nil || resp.Toast == nil || resp.Toast.Content != want {
		return sgFailf("running confirm toast = %v, want the persisted receipt %q (requirements 10.4, 10.18)", resp, want)
	}
	if got := rec.count(); got != sends {
		return sgFailf("broadcast sends during a running confirm = %d, want 0 (requirement 10.18)", got-sends)
	}
	if msg, phase, ok := peekPending(b.pendingBc, b.AppID(), runningID); !ok || phase != phaseRunning || msg != "second body" {
		return sgFailf("entry after a running confirm = (msg=%q,phase=%d,present=%v), want (second body,running,true): the staging must be untouched",
			msg, phase, ok)
	}
	return ""
}

// ---------------------------------------------------------------------------
// Coverage
// ---------------------------------------------------------------------------

// psCoverage counts the paths a run actually reached, so the run reports whether
// it exercised the interesting shapes instead of passing on 100 samples of the
// same trivial one, and assertReached fails the run when the counts claims (b),
// (c) and (g) depend on stay below their bounds. gopter runs a property's samples
// sequentially in the calling goroutine, so plain counters are safe.
type psCoverage struct {
	samples            int
	ops                int
	kinds              map[testutil.PendingOpKind]int
	exits              map[testutil.WorkerExitPath]int
	claims             map[claimResult]int
	cancels            map[cancelResult]int
	accepted           int
	removals           int
	putRejected        int
	agedRunning        int
	preloads           int
	agedPreloads       int
	livenessAccepted   int
	livenessRejected   int
	livenessAllExpired int
	dbSamples          int
}

func newPsCoverage() *psCoverage {
	return &psCoverage{
		kinds:   make(map[testutil.PendingOpKind]int),
		exits:   make(map[testutil.WorkerExitPath]int),
		claims:  make(map[claimResult]int),
		cancels: make(map[cancelResult]int),
	}
}

func (c *psCoverage) log(t *testing.T) {
	t.Helper()
	t.Logf("COVERAGE samples=%d ops=%d (put=%d get=%d claim=%d cancel=%d markRunning=%d consume=%d workerExit=%d) "+
		"exits(terminal=%d fallback=%d not-transitioned=%d interrupted=%d) "+
		"claims(ok=%d missing=%d in-flight=%d expired=%d running=%d) cancels(done=%d in-flight=%d missing=%d running=%d) "+
		"accepted=%d removals=%d put-rejected=%d aged-running-survivals=%d preloads=%d(aged=%d) "+
		"liveness(accepted=%d rejected=%d all-expired=%d) db-samples=%d",
		c.samples, c.ops,
		c.kinds[testutil.PendingPut], c.kinds[testutil.PendingGet], c.kinds[testutil.PendingClaim],
		c.kinds[testutil.PendingCancel], c.kinds[testutil.PendingMarkRunning], c.kinds[testutil.PendingConsume],
		c.kinds[testutil.PendingWorkerExit],
		c.exits[testutil.WorkerExitTerminal], c.exits[testutil.WorkerExitFallbackFailed],
		c.exits[testutil.WorkerExitNotTransitioned], c.exits[testutil.WorkerExitInterrupted],
		c.claims[claimOK], c.claims[claimMissing], c.claims[claimInFlight], c.claims[claimExpired], c.claims[claimRunning],
		c.cancels[cancelDone], c.cancels[cancelInFlight], c.cancels[cancelMissing], c.cancels[cancelRunning],
		c.accepted, c.removals, c.putRejected, c.agedRunning, c.preloads, c.agedPreloads,
		c.livenessAccepted, c.livenessRejected, c.livenessAllExpired, c.dbSamples)
}

// assertReached turns the coverage that claims (b), (c) and (g) depend on into
// lower-bound assertions (design.md §5 F-143). It runs after the property, over
// the counts of every sample the run judged.
func (c *psCoverage) assertReached(t *testing.T) {
	t.Helper()
	for _, b := range []struct {
		name     string
		got, min int
	}{
		{"accepted entries (successful markRunning calls), the entries claims (b), (c) and (g) are about", c.accepted, psMinAccepted},
		{"steps an aged running entry survived (claim (b))", c.agedRunning, psMinAgedRunning},
		{"claims that hit a running entry (claimRunning)", c.claims[claimRunning], psMinClaimsRunning},
		{"cancels that hit a running entry (cancelRunning)", c.cancels[cancelRunning], psMinCancelsRunning},
	} {
		if b.got < b.min {
			t.Errorf("COVERAGE: %s = %d over %d samples, want >= %d; below that the property holds (nearly) vacuously (Finding F-143)",
				b.name, b.got, c.samples, b.min)
		}
	}
}

// psParams returns the gopter parameters for this file.
func psParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = psMinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestPendingStoreCapacityAccountingAndExactlyOnceRemovalProperty is Property 18.
//
// Validates: Requirements 10.7, 10.10, 10.13, 10.14, 10.15, 10.18
//
// Feature: multi-app-support, Property 18: 对于任意由 put / get / claim / cancel / markRunning / consume（终态）组成的操作交错序列与任意时钟推进序列：（a）容量含 running：每个 App_ID 的有效条目数恒 ≤ 100，其中「有效条目」= phase == phaseRunning 的条目，加上 phase ∈ {phaseOpen, phaseConfirming} 且 age < 10min 的条目；因此单个 App 的「并发进行中广播数 + 待确认卡片数」合计 ≤ 100，且 perApp[appID] 在序列的每一步之后都等于这个数（记账不发散）。
func TestPendingStoreCapacityAccountingAndExactlyOnceRemovalProperty(t *testing.T) {
	testutil.CaptureLogs(t) // the DB-backed samples log; keep the property's output clean
	cov := newPsCoverage()

	properties := gopter.NewProperties(psParams())
	properties.Property("every App_ID's valid entries stay bounded and correctly accounted, an accepted entry "+
		"survives every purge and is removed exactly once on any worker exit path, expired entries can never "+
		"block a put, and one App's operations never move another App's count", prop.ForAll(
		func(seq testutil.PendingOpSeq) string { return psRunScenario(t, seq, cov) },
		testutil.GenPendingOps(),
	))
	properties.TestingRun(t)

	cov.log(t)
	cov.assertReached(t)
}

// psRunScenario replays one sample and returns "" when the property held, or the
// failure message gopter should report.
func psRunScenario(t *testing.T, seq testutil.PendingOpSeq, cov *psCoverage) string {
	t.Helper()
	if seq.AppCount < 1 || seq.AppCount > len(psApps) {
		return sgFailf("generator produced AppCount=%d, want 1..%d", seq.AppCount, len(psApps))
	}
	cov.samples++

	// The production constants, so the property is about the shipped ceiling and
	// the shipped TTL rather than a convenient stand-in.
	store := newPendingBroadcastStore(maxPendingPerApp, pendingBroadcastTTL)
	d := &psDriver{
		store: store,
		model: newPsModel(pendingBroadcastTTL, maxPendingPerApp),
		apps:  psApps[:seq.AppCount],
		clock: psBase,
		live:  make(map[pendingKey]*psAcceptance),
		cov:   cov,
	}
	store.now = func() time.Time { return d.clock }

	// Preload App slot 0 up to (or exactly at) capacity: the boundary a 300-step
	// sequence cannot reach on its own, because its request_id pool is small.
	for i := 0; i < seq.Preload.Count; i++ {
		requestID := seq.Preload.RequestID(i)
		wantErr := d.model.put(d.apps[0], requestID, "preload", d.clock)
		gotErr := store.put(d.apps[0], requestID, "preload")
		if gotErr != nil || wantErr != nil {
			return sgFailf("preload put %d/%d = %v (model %v), want nil", i+1, seq.Preload.Count, gotErr, wantErr)
		}
	}
	if seq.Preload.Count > 0 {
		cov.preloads++
	}
	if seq.Preload.Aged {
		// Age the whole preload past the TTL before the sequence starts.
		d.clock = d.clock.Add(pendingBroadcastTTL + time.Minute)
		cov.agedPreloads++
	}
	if _, msg := psCheckStore(store, d.model, d.clock); msg != "" {
		return sgFailf("after preload: %s", msg)
	}

	for i, op := range seq.Ops {
		cov.ops++
		if msg := d.runOp(op); msg != "" {
			return sgFailf("step %d/%d (%s app=%s req=%s advance=%v): %s",
				i+1, len(seq.Ops), op.Kind, d.apps[op.AppIdx], op.RequestID, op.Advance, msg)
		}
	}
	if msg := d.finish(); msg != "" {
		return sgFailf("after the sequence: %s", msg)
	}
	if msg := d.checkLiveness(); msg != "" {
		return sgFailf("liveness: %s", msg)
	}

	// (f) on a bounded number of samples: the confirm-card callback over a real
	// Bot, IO and database.
	if cov.samples <= psDBSamples && len(seq.Ops) > 0 {
		cov.dbSamples++
		if msg := psCheckConfirmClaims(t, seq.Ops[0].RequestID+"-exp", seq.Ops[0].RequestID+"-run"); msg != "" {
			return sgFailf("confirm claims: %s", msg)
		}
	}
	return ""
}
