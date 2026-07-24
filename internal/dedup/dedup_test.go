package dedup

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// fakeClock is a thread-safe, manually advanced clock so TTL/capacity tests are
// deterministic instead of sleep-based and flaky.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

// --- three states: Acquired / InFlight / Done (requirement 16.1) ---

func TestBeginThreeStates(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)

	if got := c.Begin("evt"); got != Acquired {
		t.Fatalf("first Begin = %v, want Acquired", got)
	}
	if got := c.Begin("evt"); got != InFlight {
		t.Fatalf("second Begin (before commit) = %v, want InFlight", got)
	}
	c.Commit("evt", nil)
	if got := c.Begin("evt"); got != Done {
		t.Fatalf("Begin after Commit = %v, want Done", got)
	}
}

// --- Wait outcomes: Committed / Aborted / TimedOut (requirement 16.2, 16.3) ---

func TestWaitCommittedMirrorsCard(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)
	card := &callback.CardActionTriggerResponse{}

	if got := c.Begin("evt"); got != Acquired {
		t.Fatalf("Begin = %v, want Acquired", got)
	}

	res := make(chan WaitResult, 1)
	go func() { res <- c.Wait("evt", 2*time.Second) }()

	// Give the waiter a moment to block on the done channel, then commit.
	time.Sleep(20 * time.Millisecond)
	c.Commit("evt", card)

	r := <-res
	if r.Outcome != Committed {
		t.Fatalf("Wait outcome = %v, want Committed", r.Outcome)
	}
	if r.Card != card {
		t.Errorf("Wait did not mirror the committed card pointer: got %p want %p", r.Card, card)
	}
}

func TestWaitCommittedFastPath(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)
	card := &callback.CardActionTriggerResponse{}
	c.Begin("evt")
	c.Commit("evt", card)

	// Commit already happened before Wait; it must resolve immediately.
	r := c.Wait("evt", time.Second)
	if r.Outcome != Committed || r.Card != card {
		t.Fatalf("Wait after commit = {%v, %p}, want {Committed, %p}", r.Outcome, r.Card, card)
	}
}

func TestWaitAborted(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)
	if got := c.Begin("evt"); got != Acquired {
		t.Fatalf("Begin = %v, want Acquired", got)
	}

	res := make(chan WaitResult, 1)
	go func() { res <- c.Wait("evt", 2*time.Second) }()

	time.Sleep(20 * time.Millisecond)
	c.Abort("evt")

	r := <-res
	if r.Outcome != Aborted {
		t.Fatalf("Wait outcome = %v, want Aborted", r.Outcome)
	}
	if r.Outcome == Committed {
		t.Fatal("Wait must never report Committed after Abort")
	}
}

func TestWaitTimedOut(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)
	c.Begin("evt") // Acquired; original never commits or aborts.

	r := c.Wait("evt", 20*time.Millisecond)
	if r.Outcome != TimedOut {
		t.Fatalf("Wait outcome = %v, want TimedOut", r.Outcome)
	}
}

func TestWaitMissingEntryIsAborted(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)
	c.Begin("evt")
	c.Abort("evt") // entry removed

	// Waiting on a vanished entry must resolve to a non-committed outcome so the
	// caller retries rather than reporting success.
	r := c.Wait("evt", 20*time.Millisecond)
	if r.Outcome == Committed {
		t.Fatalf("Wait on missing entry = %v, must not be Committed", r.Outcome)
	}
	if r.Outcome != Aborted {
		t.Fatalf("Wait on missing entry = %v, want Aborted", r.Outcome)
	}
}

// --- Done cache and card replay (requirement 16.4) ---

func TestDoneCacheAndCardResponse(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)
	card := &callback.CardActionTriggerResponse{}

	c.Begin("evt")
	c.Commit("evt", card)

	if got := c.Begin("evt"); got != Done {
		t.Fatalf("Begin after Commit = %v, want Done", got)
	}
	if got := c.CardResponse("evt"); got != card {
		t.Fatalf("CardResponse = %p, want %p", got, card)
	}
	// Unknown / not-yet-done ids have no cached response.
	if got := c.CardResponse("missing"); got != nil {
		t.Errorf("CardResponse(missing) = %p, want nil", got)
	}
	c.Begin("inflight")
	if got := c.CardResponse("inflight"); got != nil {
		t.Errorf("CardResponse(in-flight) = %p, want nil", got)
	}
}

// --- empty id pass-through (requirement 16.8) ---

func TestEmptyIDPassthrough(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)

	if got := c.Begin(""); got != Acquired {
		t.Fatalf("Begin(empty) = %v, want Acquired", got)
	}
	if n := c.size(); n != 0 {
		t.Fatalf("empty id must not be recorded, size = %d, want 0", n)
	}
	// Commit/Abort/CardResponse on empty id are safe no-ops.
	c.Commit("", &callback.CardActionTriggerResponse{})
	c.Abort("")
	if got := c.CardResponse(""); got != nil {
		t.Errorf("CardResponse(empty) = %p, want nil", got)
	}
	if n := c.size(); n != 0 {
		t.Fatalf("empty id operations must not record anything, size = %d, want 0", n)
	}
}

// --- Commit/Abort idempotency: never double-close the wake channel ---

func TestCommitAbortIdempotent(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)

	c.Begin("committed")
	c.Commit("committed", nil)
	c.Commit("committed", nil) // idempotent, must not double-close
	c.Abort("committed")       // must not undo a success
	if got := c.Begin("committed"); got != Done {
		t.Fatalf("Begin = %v, want Done (commit not undone by abort)", got)
	}

	c.Begin("aborted")
	c.Abort("aborted")
	c.Abort("aborted") // idempotent no-op
	if got := c.Begin("aborted"); got != Acquired {
		t.Fatalf("Begin after Abort = %v, want Acquired (re-acquirable)", got)
	}
}

// --- capacity / cleanup (requirement 16.9 / P2-1) ---

func TestTTLExpirySweepRemovesDone(t *testing.T) {
	clk := newFakeClock()
	c := newCache(10, time.Minute, clk.Now)

	c.Begin("evt")
	c.Commit("evt", nil) // Done at t0
	if n := c.size(); n != 1 {
		t.Fatalf("size = %d, want 1", n)
	}

	// Before TTL: sweep is a no-op and the entry is still cached as Done.
	clk.Advance(30 * time.Second)
	c.sweep()
	if n := c.size(); n != 1 {
		t.Fatalf("size before TTL = %d, want 1", n)
	}
	if got := c.Begin("evt"); got != Done {
		t.Fatalf("Begin before TTL = %v, want Done", got)
	}

	// After TTL: the janitor sweep reclaims the Done entry.
	clk.Advance(time.Minute) // total 90s > 60s TTL
	c.sweep()
	if n := c.size(); n != 0 {
		t.Fatalf("size after TTL sweep = %d, want 0", n)
	}
	if got := c.Begin("evt"); got != Acquired {
		t.Fatalf("Begin after expiry = %v, want Acquired (treated as new)", got)
	}
}

func TestLazyReclaimExpiredDoneOnBegin(t *testing.T) {
	clk := newFakeClock()
	c := newCache(10, time.Minute, clk.Now)

	c.Begin("evt")
	c.Commit("evt", nil)
	clk.Advance(2 * time.Minute) // past TTL, but no sweep yet

	// Begin must lazily reclaim the expired Done entry and treat it as new.
	if got := c.Begin("evt"); got != Acquired {
		t.Fatalf("Begin on expired Done = %v, want Acquired", got)
	}
	if got := c.Begin("evt"); got != InFlight {
		t.Fatalf("second Begin = %v, want InFlight (new entry)", got)
	}
}

func TestCapacityEvictsDoneToAdmit(t *testing.T) {
	c := newCache(2, time.Hour, time.Now)
	card := &callback.CardActionTriggerResponse{}

	c.Begin("done")
	c.Commit("done", card) // "done": Done with a cached card
	c.Begin("busy")        // "busy": InFlight
	if n := c.size(); n != 2 {
		t.Fatalf("size = %d, want 2 (at capacity)", n)
	}
	if got := c.CardResponse("done"); got != card {
		t.Fatalf("precondition: CardResponse(done) = %p, want %p", got, card)
	}

	// Admitting a third id must evict the Done entry, not the InFlight one.
	if got := c.Begin("fresh"); got != Acquired {
		t.Fatalf("Begin(fresh) at capacity = %v, want Acquired (evict Done)", got)
	}
	if n := c.size(); n != 2 {
		t.Fatalf("size after eviction = %d, want 2", n)
	}
	if got := c.CardResponse("done"); got != nil {
		t.Errorf("Done entry should have been evicted, CardResponse = %p, want nil", got)
	}
	if got := c.Begin("busy"); got != InFlight {
		t.Errorf("InFlight entry must survive eviction, Begin(busy) = %v, want InFlight", got)
	}
}

func TestOverloadedWhenFullAndAllInFlight(t *testing.T) {
	c := newCache(2, time.Hour, time.Now)

	if got := c.Begin("a"); got != Acquired {
		t.Fatalf("Begin(a) = %v, want Acquired", got)
	}
	if got := c.Begin("b"); got != Acquired {
		t.Fatalf("Begin(b) = %v, want Acquired", got)
	}
	// Full and every entry is InFlight: no safe eviction target.
	if got := c.Begin("c"); got != Overloaded {
		t.Fatalf("Begin(c) at capacity with all in-flight = %v, want Overloaded", got)
	}
	if n := c.size(); n != 2 {
		t.Fatalf("size = %d, want 2 (nothing evicted)", n)
	}
	// The in-flight entries are untouched.
	if got := c.Begin("a"); got != InFlight {
		t.Errorf("Begin(a) = %v, want InFlight (not evicted)", got)
	}
	if got := c.Begin("b"); got != InFlight {
		t.Errorf("Begin(b) = %v, want InFlight (not evicted)", got)
	}
}

func TestInFlightNeverSwept(t *testing.T) {
	clk := newFakeClock()
	c := newCache(10, time.Minute, clk.Now)

	c.Begin("evt") // InFlight, no doneAt
	clk.Advance(time.Hour)
	c.sweep()

	if n := c.size(); n != 1 {
		t.Fatalf("in-flight entry was swept, size = %d, want 1", n)
	}
	if got := c.Begin("evt"); got != InFlight {
		t.Fatalf("Begin = %v, want InFlight (survives sweep)", got)
	}
}

// --- Close: idempotent, stops the janitor ---

func TestCloseIdempotent(t *testing.T) {
	c := New(10, 10*time.Millisecond)
	c.Begin("evt")
	c.Commit("evt", nil)

	c.Close()
	c.Close() // must be idempotent and must not panic or hang
}

// --- concurrency (run under -race in CI) ---

func TestConcurrentDuplicateAbortNeverReportsCommitted(t *testing.T) {
	c := New(10_000, time.Hour)
	defer c.Close()

	const id = "evt"
	if got := c.Begin(id); got != Acquired {
		t.Fatalf("first Begin = %v, want Acquired", got)
	}

	const waiters = 50
	var (
		wg           sync.WaitGroup
		falseSuccess int32
	)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c.Begin(id) == InFlight {
				if c.Wait(id, 2*time.Second).Outcome == Committed {
					atomic.AddInt32(&falseSuccess, 1)
				}
			}
		}()
	}

	time.Sleep(30 * time.Millisecond) // let duplicates reach Wait
	c.Abort(id)
	wg.Wait()

	if falseSuccess != 0 {
		t.Fatalf("%d duplicate waiter(s) falsely reported Committed after Abort", falseSuccess)
	}
}

func TestConcurrentDuplicateCommitMirrorsCard(t *testing.T) {
	c := New(10_000, time.Hour)
	defer c.Close()

	const id = "evt"
	card := &callback.CardActionTriggerResponse{}
	if got := c.Begin(id); got != Acquired {
		t.Fatalf("first Begin = %v, want Acquired", got)
	}

	const waiters = 50
	var (
		wg       sync.WaitGroup
		mismatch int32
	)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c.Begin(id) == InFlight {
				r := c.Wait(id, 2*time.Second)
				if r.Outcome == Committed && r.Card != card {
					atomic.AddInt32(&mismatch, 1)
				}
			}
		}()
	}

	time.Sleep(30 * time.Millisecond)
	c.Commit(id, card)
	wg.Wait()

	if mismatch != 0 {
		t.Fatalf("%d committed waiter(s) mirrored the wrong card", mismatch)
	}
}

// waitForSize polls the cache size until it reaches want or the deadline
// elapses. It is used to observe the *background* janitor without relying on a
// single fixed sleep (which would be flaky), while still failing fast on a
// regression instead of hanging.
func waitForSize(t *testing.T, c *Cache, want int, deadline time.Duration) {
	t.Helper()
	dl := time.Now().Add(deadline)
	for time.Now().Before(dl) {
		if c.size() == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("size did not reach %d within %v (still %d)", want, deadline, c.size())
}

// --- Done cache for message/menu: cached-equivalent nil, no empty success (requirement 16.4) ---

func TestDoneCacheMessageMenuNilResponse(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)
	const id = "msg-evt"

	// Message and menu handlers have no card payload: they Commit(id, nil).
	if got := c.Begin(id); got != Acquired {
		t.Fatalf("Begin = %v, want Acquired", got)
	}
	c.Commit(id, nil)

	// A duplicate must be reported distinctly as Done so the caller replays the
	// prior ack rather than re-running side effects; there is no cached card.
	if got := c.Begin(id); got != Done {
		t.Fatalf("duplicate Begin = %v, want Done", got)
	}
	if got := c.CardResponse(id); got != nil {
		t.Errorf("message/menu Done has no card, CardResponse = %p, want nil", got)
	}

	// A waiter on the Done message entry mirrors Committed with a nil card — a
	// definite outcome, never an empty-success guess.
	r := c.Wait(id, 20*time.Millisecond)
	if r.Outcome != Committed {
		t.Fatalf("Wait on Done message entry = %v, want Committed", r.Outcome)
	}
	if r.Card != nil {
		t.Errorf("message/menu Committed must mirror a nil card, got %p", r.Card)
	}
}

// --- empty id logs a warning (requirement 16.8) ---

func TestEmptyIDLogsWarning(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags)
	})

	c := newCache(10, time.Hour, time.Now)
	if got := c.Begin(""); got != Acquired {
		t.Fatalf("Begin(empty) = %v, want Acquired", got)
	}
	if out := buf.String(); !strings.Contains(out, "empty event id") {
		t.Fatalf("empty id Begin must log a warning about the empty event id, got %q", out)
	}
}

// --- panic → Abort → same id re-Acquired and succeeds (requirement 16.7) ---

// TestPanicRecoveryReacquireAndCommit models the guard's panic-recovery
// contract at the dedup layer: on panic the wrapper calls Abort(id), which must
// leave the id retryable — not stuck InFlight and not falsely Done — so a
// redelivery of the SAME event id can be freshly Acquired and this time succeed.
func TestPanicRecoveryReacquireAndCommit(t *testing.T) {
	c := newCache(10, time.Hour, time.Now)
	const id = "evt"

	if got := c.Begin(id); got != Acquired {
		t.Fatalf("first Begin = %v, want Acquired", got)
	}
	c.Abort(id) // panic → guard recovers → Abort; entry removed

	if got := c.Begin(id); got != Acquired {
		t.Fatalf("Begin after panic/Abort = %v, want Acquired (retryable, not stuck InFlight)", got)
	}
	c.Commit(id, nil) // the retry succeeds
	if got := c.Begin(id); got != Done {
		t.Fatalf("Begin after successful retry = %v, want Done (not falsely Done before the retry)", got)
	}
	if r := c.Wait(id, 20*time.Millisecond); r.Outcome != Committed {
		t.Fatalf("Wait after successful commit = %v, want Committed", r.Outcome)
	}
}

// --- background janitor sweeps expired Done (requirement 16.9 / P2-1) ---

// TestBackgroundJanitorSweepsExpiredDone exercises the real janitor goroutine
// (not a direct sweep() call). New() clamps the tick to >=1s, so the test drives
// c.janitor directly with a fast interval plus a fake clock: deterministic
// expiry, fast tick, and a polled (not fixed-sleep) observation of the sweep.
func TestBackgroundJanitorSweepsExpiredDone(t *testing.T) {
	clk := newFakeClock()
	c := newCache(10, 50*time.Millisecond, clk.Now)
	c.janitorWG.Add(1)
	go c.janitor(5 * time.Millisecond)
	defer c.Close()

	c.Begin("evt")
	c.Commit("evt", nil) // Done at t0
	if n := c.size(); n != 1 {
		t.Fatalf("size = %d, want 1", n)
	}

	clk.Advance(time.Minute) // push well past the 50ms TTL

	// The background janitor (not a manual sweep) must reclaim the expired entry.
	waitForSize(t, c, 0, 2*time.Second)

	if got := c.Begin("evt"); got != Acquired {
		t.Fatalf("Begin after background sweep = %v, want Acquired (treated as new)", got)
	}
}

// --- Close stops the janitor, fail-fast (requirement 16.9) ---

// TestCloseStopsJanitorWithoutHanging proves Close() actually stops the
// background janitor goroutine: Close blocks on janitorWG.Wait(), so if the
// janitor never exited, Close would hang. The deadline turns that regression
// into a fast failure instead of a hung test.
func TestCloseStopsJanitorWithoutHanging(t *testing.T) {
	c := New(10, time.Minute) // starts a real background janitor
	c.Begin("evt")
	c.Commit("evt", nil)

	done := make(chan struct{})
	go func() {
		c.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return; the janitor goroutine did not stop")
	}
}

// TestConcurrentClose calls Close from many goroutines at once; closeOnce and
// janitorWG.Wait must make this safe and non-deadlocking.
func TestConcurrentClose(t *testing.T) {
	c := New(10, time.Minute)
	c.Begin("evt")
	c.Commit("evt", nil)

	const callers = 16
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			c.Close()
		}()
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent Close deadlocked")
	}
}

// --- capacity eviction favors expired Done, spares fresh Done (requirement 16.9) ---

func TestCapacityEvictionPrefersExpiredDone(t *testing.T) {
	clk := newFakeClock()
	c := newCache(2, time.Minute, clk.Now)
	cardOld := &callback.CardActionTriggerResponse{}
	cardFresh := &callback.CardActionTriggerResponse{}

	c.Begin("old")
	c.Commit("old", cardOld)     // Done at t0
	clk.Advance(2 * time.Minute) // "old" is now past its TTL

	c.Begin("fresh")
	c.Commit("fresh", cardFresh) // Done at t0+2m (still fresh)
	if n := c.size(); n != 2 {
		t.Fatalf("size = %d, want 2 (at capacity)", n)
	}

	// Admitting a third id at capacity must evict the EXPIRED Done and spare the
	// fresh one (eviction targets Done/expired entries, favoring expired).
	if got := c.Begin("new"); got != Acquired {
		t.Fatalf("Begin(new) at capacity = %v, want Acquired", got)
	}
	if got := c.CardResponse("old"); got != nil {
		t.Errorf("expired Done should be evicted first, CardResponse(old) = %p, want nil", got)
	}
	if got := c.CardResponse("fresh"); got != cardFresh {
		t.Errorf("fresh Done must survive eviction, CardResponse(fresh) = %p, want %p", got, cardFresh)
	}
}

// --- InFlight survives capacity pressure and its owner can still Commit (requirement 16.9) ---

func TestInFlightSurvivesCapacityPressureAndCommits(t *testing.T) {
	c := newCache(3, time.Hour, time.Now)
	card := &callback.CardActionTriggerResponse{}

	// One in-flight entry whose original handler is still running.
	if got := c.Begin("inflight"); got != Acquired {
		t.Fatalf("Begin(inflight) = %v, want Acquired", got)
	}
	// Fill the remaining capacity with Done entries.
	c.Begin("d1")
	c.Commit("d1", &callback.CardActionTriggerResponse{})
	c.Begin("d2")
	c.Commit("d2", &callback.CardActionTriggerResponse{})
	if n := c.size(); n != 3 {
		t.Fatalf("size = %d, want 3 (at capacity)", n)
	}

	// Pressure the cache with new admissions; each must evict a Done entry,
	// never the in-flight one.
	for _, id := range []string{"new1", "new2"} {
		if got := c.Begin(id); got != Acquired {
			t.Fatalf("Begin(%s) under pressure = %v, want Acquired (evict Done, not InFlight)", id, got)
		}
	}

	// The in-flight entry survived, and its owner can still Commit its result.
	if got := c.Begin("inflight"); got != InFlight {
		t.Fatalf("in-flight entry was evicted, Begin(inflight) = %v, want InFlight", got)
	}
	c.Commit("inflight", card)
	if got := c.Begin("inflight"); got != Done {
		t.Fatalf("owner Commit after capacity pressure failed, Begin(inflight) = %v, want Done", got)
	}
	if got := c.CardResponse("inflight"); got != card {
		t.Fatalf("CardResponse(inflight) = %p, want %p", got, card)
	}
}

// --- broad concurrency stress: Begin/Wait/Commit/Abort + janitor + Close (requirement 16.9, -race) ---

// TestConcurrentMixedOperationsRaceClean is the primary target for `go test
// -race` in CI. A small capacity plus many ids forces admission, eviction,
// commit, abort, wait and background sweeping to interleave, and Close() races
// against in-flight work. All shared state lives behind the cache mutex; the
// test coordinates goroutines only with a WaitGroup and bounds every Wait so a
// regression fails fast instead of hanging.
func TestConcurrentMixedOperationsRaceClean(t *testing.T) {
	c := New(64, 25*time.Millisecond)
	defer c.Close()

	const workers = 64
	const perWorker = 40
	const idSpace = 128

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				id := fmt.Sprintf("evt-%d", (w*perWorker+j)%idSpace)
				switch c.Begin(id) {
				case Acquired:
					// Owner: finish deterministically so no InFlight leaks.
					if (w+j)%2 == 0 {
						c.Commit(id, &callback.CardActionTriggerResponse{})
					} else {
						c.Abort(id)
					}
				case InFlight:
					// Duplicate: mirror the original, bounded so we never hang.
					_ = c.Wait(id, 50*time.Millisecond)
				case Done:
					_ = c.CardResponse(id)
				case Overloaded:
					// Full and all in-flight: guard would return a retryable error.
				}
			}
		}(w)
	}

	// Race Close() against in-flight operations and the janitor; Close is
	// idempotent, and Begin/Wait/Commit/Abort keep working after it.
	go func() {
		time.Sleep(5 * time.Millisecond)
		c.Close()
	}()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("concurrent operations deadlocked or an unbounded wait occurred")
	}
}
