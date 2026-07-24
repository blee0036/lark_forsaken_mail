package dedup

import (
	"log"
	"sync"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// State is the result of Begin for a given event id. It is intentionally a
// three-state value (Acquired/InFlight/Done) plus an Overloaded back-pressure
// signal — InFlight and Done must never be collapsed into a single bool
// (requirement 16.1).
type State int

const (
	// Acquired means the caller now owns processing of this event id: either it
	// is the first Begin for the id, or the id is empty (non-dedupable
	// pass-through). The caller must eventually Commit or Abort a recorded id.
	Acquired State = iota
	// InFlight means another caller is currently processing this event id. The
	// caller should Wait for the original outcome and mirror it.
	InFlight
	// Done means this event id already completed successfully; its cached
	// response (for card callbacks) can be replayed via CardResponse.
	Done
	// Overloaded means the cache is at capacity and every entry is InFlight, so
	// no entry can be safely evicted (InFlight is never evicted). The caller
	// should return a retryable error rather than break deduplication
	// (requirement 16.9).
	Overloaded
)

// Outcome distinguishes how an in-flight wait resolved. It must not be a single
// bool (requirement 16.2).
type Outcome int

const (
	// Committed means the original handler succeeded and recorded a result.
	Committed Outcome = iota
	// Aborted means the original handler failed (or its entry vanished); the
	// caller must treat this as retryable and never report success.
	Aborted
	// TimedOut means the original handler did not finish within the wait budget.
	TimedOut
)

// WaitResult carries the outcome of waiting on an in-flight event plus, for a
// Committed card callback, the cached response to mirror.
type WaitResult struct {
	Outcome Outcome
	Card    *callback.CardActionTriggerResponse
}

// entry is the per-event-id record. state is the *stored* state (InFlight while
// the original handler runs, Done once committed); the Acquired value is only
// ever returned to a caller, never stored.
type entry struct {
	state   State
	done    chan struct{} // closed by Commit (Committed) or Abort (Aborted)
	outcome Outcome       // set before done is closed
	card    *callback.CardActionTriggerResponse
	doneAt  time.Time // when the entry became Done (drives TTL expiry)
}

// Cache is a concurrency-safe, memory-bounded event-deduplication cache.
//
// It bounds memory two ways so that a stream of unique event ids cannot grow
// without limit (requirement 16.9 / P2-1): a hard capacity ceiling enforced at
// admission time, and a background janitor that periodically sweeps expired
// Done entries. Eviction and sweeping only ever target Done/expired entries —
// an InFlight entry is never removed, because dropping it would let a duplicate
// event re-Acquire and run side effects concurrently.
type Cache struct {
	mu  sync.Mutex
	m   map[string]*entry
	max int           // capacity ceiling (>= 1)
	ttl time.Duration // how long a Done entry lives before it is reclaimable
	now func() time.Time

	stop      chan struct{} // closed by Close to stop the janitor
	closeOnce sync.Once
	janitorWG sync.WaitGroup
}

// New creates a Cache and starts its background janitor goroutine.
//
// max is the upper bound on the number of tracked entries; ttl is how long a
// Done entry lives before it becomes reclaimable (by the janitor or by lazy
// reclaim on Begin). Call Close during shutdown (after the event WaitGroup hits
// zero) to stop the janitor without leaking the goroutine.
func New(max int, ttl time.Duration) *Cache {
	c := newCache(max, ttl, time.Now)
	c.janitorWG.Add(1)
	go c.janitor(sweepIntervalFor(ttl))
	return c
}

// newCache builds a Cache without starting the janitor. It is used by New and
// by tests that drive expiry deterministically via an injected clock and manual
// sweep calls.
func newCache(max int, ttl time.Duration, now func() time.Time) *Cache {
	if max < 1 {
		max = 1
	}
	if now == nil {
		now = time.Now
	}
	return &Cache{
		m:    make(map[string]*entry),
		max:  max,
		ttl:  ttl,
		now:  now,
		stop: make(chan struct{}),
	}
}

// sweepIntervalFor derives a sensible janitor cadence from the entry TTL,
// clamped to a [1s, 1m] range so the ticker is neither a busy loop nor so slow
// that expired entries linger far past their TTL. The returned duration is
// always positive (time.NewTicker panics on non-positive intervals).
func sweepIntervalFor(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return time.Minute
	}
	iv := ttl / 2
	if iv < time.Second {
		iv = time.Second
	}
	if iv > time.Minute {
		iv = time.Minute
	}
	return iv
}

// Begin registers the caller's intent to process event id and reports the
// three-state result (plus Overloaded).
//
//   - empty id: returns Acquired without recording anything (non-dedupable
//     pass-through) and logs a warning (requirement 16.8).
//   - existing entry: an expired Done entry is lazily reclaimed and treated as a
//     new request; otherwise the current stored state (InFlight or Done) is
//     returned.
//   - at capacity with no evictable Done/expired entry (all InFlight): returns
//     Overloaded — InFlight is never evicted.
//   - otherwise: creates an InFlight entry and returns Acquired.
func (c *Cache) Begin(id string) State {
	if id == "" {
		log.Printf("dedup: empty event id; processing without deduplication")
		return Acquired
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if e, ok := c.m[id]; ok {
		if e.state == Done && c.expiredLocked(e) {
			delete(c.m, id) // lazily reclaim expired Done, fall through as new
		} else {
			return e.state // InFlight or (still-fresh) Done
		}
	}

	if len(c.m) >= c.max && !c.evictOneDoneOrExpiredLocked() {
		return Overloaded // full and every entry is InFlight
	}

	c.m[id] = &entry{state: InFlight, done: make(chan struct{})}
	return Acquired
}

// Wait blocks up to d for an in-flight entry to be Committed or Aborted, and
// reports which happened. It never blocks forever.
//
// The done channel is captured under the lock and then waited on without the
// lock, so waiters do not stall Begin/Commit/Abort or the janitor. A missing
// entry (already aborted, or committed-then-evicted) resolves to Aborted so the
// caller retries rather than falsely reporting success.
func (c *Cache) Wait(id string, d time.Duration) WaitResult {
	c.mu.Lock()
	e, ok := c.m[id]
	if !ok {
		c.mu.Unlock()
		return WaitResult{Outcome: Aborted}
	}
	if e.state == Done {
		card := e.card
		c.mu.Unlock()
		return WaitResult{Outcome: Committed, Card: card}
	}
	done := e.done
	c.mu.Unlock()

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-done:
		return c.resolve(e)
	case <-timer.C:
		// A commit/abort may have landed exactly at the deadline; prefer the
		// real outcome over reporting a timeout.
		select {
		case <-done:
			return c.resolve(e)
		default:
			return WaitResult{Outcome: TimedOut}
		}
	}
}

// resolve reads the final outcome and cached card of a woken entry under the
// lock. Reading the captured pointer (not a fresh map lookup) is deliberate: a
// later Begin may have created a new entry under the same id, but this waiter
// must report the outcome of the entry it was waiting on.
func (c *Cache) resolve(e *entry) WaitResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return WaitResult{Outcome: e.outcome, Card: e.card}
}

// Commit marks an in-flight entry Done, records the completion time, stores the
// response for later replay, and wakes any waiters with Committed. It is a
// no-op for an empty id, an unknown id, or an already-Done entry (idempotent),
// so it can never double-close the wake channel.
func (c *Cache) Commit(id string, resp *callback.CardActionTriggerResponse) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[id]
	if !ok || e.state == Done {
		return
	}
	e.state = Done
	e.outcome = Committed
	e.card = resp
	e.doneAt = c.now()
	close(e.done)
}

// Abort removes an in-flight entry so the same event id can be re-Acquired and
// retried, and wakes any waiters with Aborted. It is a no-op for an empty id,
// an unknown id, or an already-Done entry (a committed success is never undone),
// so it can never double-close the wake channel.
func (c *Cache) Abort(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[id]
	if !ok || e.state == Done {
		return
	}
	e.outcome = Aborted
	delete(c.m, id)
	close(e.done)
}

// CardResponse returns the cached card response for a Done entry, or nil if the
// id is unknown or not yet Done.
func (c *Cache) CardResponse(id string) *callback.CardActionTriggerResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[id]; ok && e.state == Done {
		return e.card
	}
	return nil
}

// Close stops the janitor goroutine and waits for it to exit. It is idempotent
// and safe to call even when no janitor was started.
func (c *Cache) Close() {
	c.closeOnce.Do(func() {
		close(c.stop)
	})
	c.janitorWG.Wait()
}

// expiredLocked reports whether a Done entry has outlived the TTL. Callers must
// hold c.mu.
func (c *Cache) expiredLocked(e *entry) bool {
	return e.state == Done && c.now().Sub(e.doneAt) >= c.ttl
}

// evictOneDoneOrExpiredLocked removes a single Done entry to make room, favoring
// an expired one, and reports whether it evicted anything. It never evicts an
// InFlight entry. Callers must hold c.mu.
func (c *Cache) evictOneDoneOrExpiredLocked() bool {
	victim := ""
	found := false
	for id, e := range c.m {
		if e.state != Done {
			continue // never evict in-flight work
		}
		if c.expiredLocked(e) {
			delete(c.m, id) // expired Done is the best victim
			return true
		}
		if !found {
			victim, found = id, true // remember a fresh Done as fallback
		}
	}
	if found {
		delete(c.m, victim)
		return true
	}
	return false // everything is InFlight
}

// sweep removes all expired Done entries. It is invoked periodically by the
// janitor and directly by tests for deterministic expiry.
func (c *Cache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, e := range c.m {
		if e.state == Done && c.expiredLocked(e) {
			delete(c.m, id)
		}
	}
}

// janitor periodically sweeps expired Done entries until Close is called.
func (c *Cache) janitor(interval time.Duration) {
	defer c.janitorWG.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.sweep()
		case <-c.stop:
			return
		}
	}
}

// size returns the current number of tracked entries. It exists for tests.
func (c *Cache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}
