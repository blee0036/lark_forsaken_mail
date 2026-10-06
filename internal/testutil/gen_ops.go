package testutil

// gen_ops.go holds the shared gopter generators for the four *operation
// sequence* input spaces of this feature's property suite:
//
//   - GenPendingOps         — interleavings of the pending-broadcast store's
//     entry points plus the four worker exit paths, with a clock advance on
//     every step (Property 18, requirement 15.20).
//   - GenBroadcastOutcome   — one broadcast's terminal class, count
//     distribution, recipient-set size and terminal-notification failure
//     injection (Property 23, requirement 15.23).
//   - GenDeadlineExhaustion — "let the first j delivery groups burn their own
//     deadline" injections plus a shutdown injection point (Property 24,
//     requirement 15.22).
//   - GenUserOpSequence     — the user-visible write operations a cross-App
//     isolation test replays against one (App_ID, open_id) (Property 1,
//     requirement 15.5).
//
// Everything here is PLAIN DATA: a generated value describes *what* to do, never
// *how*. No production symbol is referenced, so this file imports neither
// internal/lark, internal/io, internal/db nor internal/config — the consuming
// property test is the interpreter and owns the mapping from these descriptions
// to real calls. Two consequences worth stating:
//
//   - Apps are identified by an INDEX (an "App slot"), exactly as GenEnvelope
//     does with owner slots. The caller maps slot i to whatever App_ID its
//     scenario needs (typically drawn from GenAppID), which keeps the sequence
//     generators independent of the identity generators.
//   - Expected outcomes that are pure arithmetic on the drawn values (the
//     total / sent / failed triple, which groups must see a clean context) are
//     offered as methods, so every consuming test derives them the same way
//     instead of re-deriving them slightly differently.
//
// All draws come from the gopter RNG, so every generator is reproducible for a
// given seed.

import (
	"fmt"
	"reflect"
	"time"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
)

// ---------------------------------------------------------------------------
// Shared vocabulary: worker exit paths
// ---------------------------------------------------------------------------

// WorkerExitPath names one of the four ways a broadcast worker can leave
// runBroadcast. The distinction matters twice over: the pending entry must be
// removed exactly once on EVERY path (Property 18 (c), requirement 10.18), and
// the terminal notification must be sent at most once across all of them
// (Property 23, requirement 10.16).
//
// The first three are the design's "worker 的三条退出路径"; the fourth is the
// shutdown path, which still lands a terminal state (`interrupted`) rather than
// landing nothing.
type WorkerExitPath string

const (
	// WorkerExitTerminal is the ordinary exit: the send loop finished (possibly
	// with partial failures, possibly after a failed recipient query) and
	// FinishBroadcast ran as a conditional update.
	WorkerExitTerminal WorkerExitPath = "terminal"
	// WorkerExitFallbackFailed is the defensive exit taken when
	// MarkBroadcastRunning errors: the worker falls back to MarkBroadcastFailed.
	WorkerExitFallbackFailed WorkerExitPath = "fallback-failed"
	// WorkerExitNotTransitioned is the defensive exit taken when
	// MarkBroadcastRunning reports ok == false (the job is no longer pending):
	// no terminal write happens at all, so this worker owns no terminal state.
	WorkerExitNotTransitioned WorkerExitPath = "not-transitioned"
	// WorkerExitInterrupted is the shutdown exit: finalize degrades `done` to
	// `interrupted` and persists it through a cleanup context.
	WorkerExitInterrupted WorkerExitPath = "interrupted"
)

// opsWorkerExitPaths is the full set, in a fixed order so a selector index maps
// to a path deterministically.
var opsWorkerExitPaths = []WorkerExitPath{
	WorkerExitTerminal,
	WorkerExitFallbackFailed,
	WorkerExitNotTransitioned,
	WorkerExitInterrupted,
}

// ReachesTerminal reports whether the path is expected to land a terminal state,
// and hence — for the FIRST worker on a given (App_ID, request_id) — to produce
// one terminal log line and one terminal notification.
//
// WorkerExitNotTransitioned is the only path that lands nothing: its conditional
// update affects zero rows, so the terminal belongs to whoever did affect a row.
// A LATER worker on the same key transitions nothing either, which is why this
// is a statement about the first worker only; the pending entry, by contrast, is
// removed on every path without exception.
func (p WorkerExitPath) ReachesTerminal() bool {
	return p != WorkerExitNotTransitioned
}

// ---------------------------------------------------------------------------
// GenPendingOps
// ---------------------------------------------------------------------------

// PendingOpKind names one step of a pending-broadcast store interleaving. The
// six store operations are the design's four entry points (put / claim / cancel
// / get) plus the two non-entry transitions a channel-layer or worker step
// performs (markRunning / consume); PendingWorkerExit stands for a worker
// leaving runBroadcast, which is what the removal is actually hung on.
type PendingOpKind string

const (
	// PendingPut creates an entry. It fails with ErrTooManyPending when the App
	// slot is at capacity, and must then remove nothing.
	PendingPut PendingOpKind = "put"
	// PendingGet is the read-only lookup: it must not change any phase.
	PendingGet PendingOpKind = "get"
	// PendingClaim is confirm taking ownership: open -> confirming only.
	PendingClaim PendingOpKind = "claim"
	// PendingCancel is the user cancelling: it removes an open entry and leaves
	// confirming / running entries untouched.
	PendingCancel PendingOpKind = "cancel"
	// PendingMarkRunning is acceptance: confirming -> running WITHOUT removal,
	// so the entry keeps occupying capacity until its terminal.
	PendingMarkRunning PendingOpKind = "markRunning"
	// PendingConsume is the unconditional removal used by the StartBroadcast
	// branches that did NOT launch a worker (idempotent replay, ErrShuttingDown,
	// ErrAppNotConfigured, CreateBroadcastJob failure).
	PendingConsume PendingOpKind = "consume"
	// PendingWorkerExit is a worker leaving runBroadcast along PendingOp.Exit.
	// Its defer must remove the entry exactly once on every path, including the
	// two that reach no terminal state.
	PendingWorkerExit PendingOpKind = "workerExit"
)

// PendingOp is one step of a generated interleaving.
type PendingOp struct {
	// Kind is the operation to perform.
	Kind PendingOpKind
	// AppIdx is the App slot the operation targets, in 0..PendingOpSeq.AppCount-1.
	AppIdx int
	// RequestID is the request_id the operation targets. It is drawn from a pool
	// of PendingRequestIDs values, so keys collide often — which is what makes
	// "the same key claimed twice", "cancel after markRunning" and "two workers
	// on one key" occur rather than merely being possible.
	RequestID string
	// Message is the broadcast body, set for PendingPut only. It embeds the step
	// index, so a test can assert that claim returns the message stored by the
	// put that actually created the entry.
	Message string
	// Exit is the worker exit path, set for PendingWorkerExit only.
	Exit WorkerExitPath
	// Advance is the clock advance to apply through the injected `now` stub
	// BEFORE this operation runs. It is one of 0, 1ms, 1min or 11min: zero pins
	// several operations to one instant, 1ms only orders them, 1min stays inside
	// the 10min TTL, and 11min moves a single step past it — so expiry is
	// deterministic instead of wall-clock dependent.
	Advance time.Duration
}

// PendingPreload describes entries to create BEFORE the operation sequence runs,
// all in App slot 0. It exists because capacity is the one boundary a 300-step
// sequence cannot reach on its own: the request_id pool is deliberately small to
// force key collisions, so puts saturate at PendingRequestIDs entries per slot,
// well below the 100-entry cap. The preload uses its own key namespace and so
// never collides with the sequence's pool.
type PendingPreload struct {
	// Count is the number of entries to put into App slot 0 first: 0 (the common
	// case), just under capacity, one short of it, or exactly at it.
	Count int
	// Aged asks the test to advance the clock past the TTL immediately after the
	// preload, before the sequence starts. Aged preloads drive the liveness
	// claim — a slot full of expired open entries must still accept the next put
	// — while non-aged ones drive the rejection claim: put fails and removes
	// nothing.
	Aged bool
}

// RequestID returns the request_id of the i-th preloaded entry. Preload keys
// live in their own namespace so they can never collide with the sequence's
// request_id pool, which keeps "capacity is full" and "this key already exists"
// independent causes.
func (p PendingPreload) RequestID(i int) string {
	return fmt.Sprintf("preload-%03d", i)
}

// PendingOpSeq is a complete generated scenario for the pending store.
type PendingOpSeq struct {
	// AppCount is the number of App slots the sequence spreads over, 2..3. Two
	// slots is the minimum that can show cross-App accounting; a third catches
	// an implementation that special-cases "the other App".
	AppCount int
	// Preload is the pre-sequence fill of App slot 0.
	Preload PendingPreload
	// Ops is the interleaving, 1..MaxPendingOps steps long.
	Ops []PendingOp
}

const (
	// MinPendingApps / MaxPendingApps bound the number of App slots one pending
	// sequence spreads over.
	MinPendingApps = 2
	MaxPendingApps = 3
	// MaxPendingOps is the upper bound on the interleaving length; the lower
	// bound is 1.
	MaxPendingOps = 300
	// PendingRequestIDs is the size of the request_id pool each App slot draws
	// from. Small on purpose: collisions are what bring the other operations onto
	// an entry's lifecycle (put -> claim -> markRunning -> workerExit) — a claim,
	// cancel, consume or worker exit on an accepted key — and produce the illegal
	// orderings around it.
	PendingRequestIDs = 16
	// PendingCapacity mirrors the design's maxPendingPerApp (100) and is used
	// only to size PendingPreload.Count. A test asserting the capacity bound
	// should compare against the production constant, not against this one.
	PendingCapacity = 100
)

// opsPendingClockAdvances are the four per-step clock advances the design
// prescribes, in a fixed order so a selector index maps deterministically.
var opsPendingClockAdvances = []time.Duration{
	0,
	time.Millisecond,
	time.Minute,
	11 * time.Minute,
}

// opsPendingLifecycle is a GENERATOR-INTERNAL spec kind that never reaches a
// PendingOp: opsBuildPendingSeq expands it into the accepted-entry lifecycle on
// one key at one instant — put, then claim, then (for three in four of them)
// markRunning, every step after the put with a zero clock advance (see
// GenPendingOps).
const opsPendingLifecycle PendingOpKind = "put+claim+markRunning"

// opsPendingSpec is the raw, pool-independent draw for one step. Selectors are
// plain integers reduced modulo the pool sizes at assembly time, so pools can
// grow without changing the generator.
type opsPendingSpec struct {
	kind     PendingOpKind
	appI     int
	keyI     int
	exitI    int
	advanceI int
}

// GenPendingOps generates an interleaving of 1..300 pending-store operations
// over 2..3 App slots, each step carrying a clock advance from
// {0, 1ms, 1min, 11min}, plus an optional capacity preload (design Property 18
// generator, requirement 15.20).
//
// Operation kinds are drawn by weight rather than uniformly. put / claim /
// markRunning / workerExit form the accepted-entry lifecycle, and the property's
// central claim — every accepted entry is removed exactly once — only gets
// tested when that lifecycle completes often, so those four carry the higher
// weights. cancel / consume / get stay frequent enough to interleave into the
// middle of a lifecycle, which is where the interesting orderings live: cancel
// on a running entry, consume on a key a worker will also exit on, get after a
// purge.
//
// The weights alone do NOT make the lifecycle complete often (design.md §5
// F-143): a claimed entry is accepted only if a markRunning on the same App slot
// and key arrives before the next 11min advance lets an entry point purge it,
// and with PendingRequestIDs keys per slot that almost never happens — a seed
// census of the property's own 100-sample runs found no acceptance at all in
// 30% of them. So one more weighted spec, opsPendingLifecycle, emits the
// lifecycle's first steps on one key back to back: put (with the drawn advance),
// claim and markRunning (with a zero advance, so no purge can fall between
// them). One in four of these stops after the claim instead, leaving a
// confirming entry behind — the window in which a second claim or a cancel
// reports claimInFlight / cancelInFlight, which the single-step draws reached in
// only about half / a quarter of the runs. The expansion only adds weight to
// interleavings the single-step draws already produce; every other operation
// still lands on that key at random, so what follows an acceptance — an
// aged-out purge, a claim or cancel of the running entry, a consume, any of the
// four worker exits — stays random. The interleaving still has exactly the
// drawn length: an expansion that would run past it is cut short.
//
// The generated value is a PendingOpSeq.
func GenPendingOps() gopter.Gen {
	return gen.IntRange(1, MaxPendingOps).FlatMap(func(v interface{}) gopter.Gen {
		return gopter.CombineGens(
			gen.IntRange(MinPendingApps, MaxPendingApps),
			opsGenPendingPreload(),
			gen.SliceOfN(v.(int), opsGenPendingSpec()),
		).Map(func(vals []interface{}) PendingOpSeq {
			return opsBuildPendingSeq(
				vals[0].(int),
				vals[1].(PendingPreload),
				vals[2].([]opsPendingSpec),
			)
		})
	}, reflect.TypeOf(PendingOpSeq{}))
}

// opsGenPendingPreload draws the pre-sequence fill of App slot 0. Weight 6 on
// "no preload" keeps most samples focused on the lifecycle interleavings; the
// three loaded values sit at and just below capacity, where put's accept /
// reject decision flips.
func opsGenPendingPreload() gopter.Gen {
	return gopter.CombineGens(
		gen.Weighted([]gen.WeightedGen{
			{Weight: 6, Gen: gen.Const(0)},
			{Weight: 2, Gen: gen.Const(PendingCapacity - 10)},
			{Weight: 2, Gen: gen.Const(PendingCapacity - 1)},
			{Weight: 2, Gen: gen.Const(PendingCapacity)},
		}),
		gen.Bool(),
	).Map(func(vals []interface{}) PendingPreload {
		return PendingPreload{Count: vals[0].(int), Aged: vals[1].(bool)}
	})
}

// opsGenPendingSpec draws one operation kind plus the selectors used to build it.
func opsGenPendingSpec() gopter.Gen {
	return gopter.CombineGens(
		opsGenPendingKind(),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) opsPendingSpec {
		return opsPendingSpec{
			kind:     vals[0].(PendingOpKind),
			appI:     vals[1].(int),
			keyI:     vals[2].(int),
			exitI:    vals[3].(int),
			advanceI: vals[4].(int),
		}
	})
}

// opsGenPendingKind draws one spec kind by weight: one of the seven operation
// kinds, or the opsPendingLifecycle expansion.
func opsGenPendingKind() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 8, Gen: gen.Const(PendingPut)},
		{Weight: 6, Gen: gen.Const(PendingClaim)},
		{Weight: 5, Gen: gen.Const(PendingMarkRunning)},
		{Weight: 5, Gen: gen.Const(PendingWorkerExit)},
		{Weight: 3, Gen: gen.Const(PendingCancel)},
		{Weight: 3, Gen: gen.Const(PendingConsume)},
		{Weight: 3, Gen: gen.Const(PendingGet)},
		{Weight: 2, Gen: gen.Const(opsPendingLifecycle)},
	})
}

// opsBuildPendingSeq turns the drawn specs into a PendingOpSeq of exactly
// len(specs) operations, reducing every selector into its pool and filling only
// the fields its kind uses. An opsPendingLifecycle spec becomes put, claim and
// markRunning on its App slot and key — put and claim only when its exit
// selector is a multiple of four — and only the put carries the drawn advance.
// Specs left over once the length is reached are not used.
func opsBuildPendingSeq(appCount int, preload PendingPreload, specs []opsPendingSpec) PendingOpSeq {
	seq := PendingOpSeq{
		AppCount: appCount,
		Preload:  preload,
		Ops:      make([]PendingOp, 0, len(specs)),
	}
	kinds := make([]PendingOpKind, 0, 3)
	for _, sp := range specs {
		kinds = append(kinds[:0], sp.kind)
		if sp.kind == opsPendingLifecycle {
			kinds = append(kinds[:0], PendingPut, PendingClaim, PendingMarkRunning)
			if sp.exitI%4 == 0 {
				// One in four stops after the claim and leaves the entry
				// confirming: the window a second claim or a cancel reports
				// claimInFlight / cancelInFlight in.
				kinds = kinds[:2]
			}
		}
		requestID := opsRequestID(sp.keyI % PendingRequestIDs)
		for j, kind := range kinds {
			if len(seq.Ops) == len(specs) {
				return seq
			}
			op := PendingOp{
				Kind:      kind,
				AppIdx:    sp.appI % appCount,
				RequestID: requestID,
			}
			if j == 0 {
				op.Advance = opsPendingClockAdvances[sp.advanceI%len(opsPendingClockAdvances)]
			}
			switch op.Kind {
			case PendingPut:
				// The step index keeps every put's message unique.
				op.Message = fmt.Sprintf("msg-%s-%d", requestID, len(seq.Ops))
			case PendingWorkerExit:
				op.Exit = opsWorkerExitPaths[sp.exitI%len(opsWorkerExitPaths)]
			}
			seq.Ops = append(seq.Ops, op)
		}
	}
	return seq
}

// opsRequestID names the i-th request_id of the sequence pool.
func opsRequestID(i int) string {
	return fmt.Sprintf("req-%02d", i)
}

// ---------------------------------------------------------------------------
// GenBroadcastOutcome
// ---------------------------------------------------------------------------

// BroadcastTerminal is the terminal state a broadcast job reaches. These are the
// three values that may be persisted; `accepted` is deliberately absent because
// it is a return value only and never reaches the database.
type BroadcastTerminal string

const (
	// BroadcastTerminalDone is a run that completed on its own.
	BroadcastTerminalDone BroadcastTerminal = "done"
	// BroadcastTerminalFailed is a run that ended in failure.
	BroadcastTerminalFailed BroadcastTerminal = "failed"
	// BroadcastTerminalInterrupted is a run cut short by shutdown: the terminal
	// is still persisted, through a cleanup context independent of the shutdown
	// cancellation.
	BroadcastTerminalInterrupted BroadcastTerminal = "interrupted"
)

// SendDistribution is the shape of the per-recipient send outcomes.
type SendDistribution string

const (
	// SendAllOK has every send succeed.
	SendAllOK SendDistribution = "all-ok"
	// SendPartialFail has at least one success and at least one failure, so the
	// terminal counts must satisfy 0 < sent, 0 < failed, sent+failed <= total.
	SendPartialFail SendDistribution = "partial-fail"
	// SendAllFail has every send fail.
	SendAllFail SendDistribution = "all-fail"
)

// NotifyFailure is the terminal-notification failure to inject. The notification
// is best-effort: whichever of these lands, the persisted state must be
// unchanged, graceful shutdown must not be blocked, and exactly one log line
// carrying the App_ID, the request_id and the reason must be emitted.
type NotifyFailure string

const (
	// NotifyNone lets the notification succeed.
	NotifyNone NotifyFailure = "none"
	// NotifyError makes the Sender return an error.
	NotifyError NotifyFailure = "error"
	// NotifyTimeout makes the Sender block until its bounded context expires.
	NotifyTimeout NotifyFailure = "timeout"
)

const (
	// MinBroadcastApps / MaxBroadcastApps bound the App slots one broadcast
	// scenario spans. Two is the minimum that can show "no other App's Sender is
	// used"; three catches an implementation that special-cases "the other App";
	// four lets the broadcasting App sit between a shorter and a longer App_ID
	// of one prefix chain ("a" < "ab" < "abc") with a fourth App beside them,
	// which is the fixture requirement 15.26 asks for (multi-app-support-
	// remediation 2.30: App_IDs of length 1 and pairs that prefix each other).
	MinBroadcastApps = 2
	MaxBroadcastApps = 4
	// MaxBroadcastRecipients is the upper bound of the recipient set size.
	MaxBroadcastRecipients = 20
)

// BroadcastOutcome is one generated broadcast scenario: which App slot it
// belongs to, how it ends, how many recipients it has, which of their sends
// fail, and what goes wrong with the terminal notification.
type BroadcastOutcome struct {
	// AppCount is the number of App slots in the scenario, 2..4. Every slot has
	// its own admin_open_id and its own Sender.
	AppCount int
	// AppIdx is the slot the broadcast belongs to, in 0..AppCount-1. No other
	// slot's Sender may be used and no other slot's open_id or counts may appear
	// in the notification.
	AppIdx int
	// Terminal is the terminal state the job reaches.
	Terminal BroadcastTerminal
	// Dist is the send-outcome distribution the SendFails mask realizes.
	Dist SendDistribution
	// Recipients is the recipient-set size: 0, 1, or 2..20. Zero is a distinct
	// case, not a degenerate one — it must send no broadcast message at all,
	// report all three counts as 0, and still produce exactly one terminal
	// notification (no extra standalone completion message).
	Recipients int
	// SendFails has one entry per recipient: true means that send fails. It is
	// consistent with Dist by construction.
	SendFails []bool
	// InterruptAfter is how many recipients the send loop reaches before
	// StopBroadcasts lands, in 0..Recipients. It is -1 unless Terminal is
	// BroadcastTerminalInterrupted.
	InterruptAfter int
	// Notify is the terminal-notification failure injection.
	Notify NotifyFailure
	// Exit is the worker exit path. BroadcastTerminalInterrupted already models
	// the shutdown path, so this draws from the other three only.
	Exit WorkerExitPath
	// Replays is how many extra idempotent replays of the same
	// (App_ID, request_id) to perform, 0..3. However many there are, the total
	// number of terminal notifications for the key must stay 1.
	Replays int
}

// Total is the recipient count reported in the terminal notification.
func (o BroadcastOutcome) Total() int { return o.Recipients }

// Attempted is the number of recipients the send loop actually reaches: all of
// them, unless shutdown cut the loop short. It is the reason sent+failed can be
// strictly below total.
func (o BroadcastOutcome) Attempted() int {
	if o.Terminal == BroadcastTerminalInterrupted && o.InterruptAfter >= 0 {
		return o.InterruptAfter
	}
	return o.Recipients
}

// Sent is the expected success count.
func (o BroadcastOutcome) Sent() int {
	n := 0
	for _, failed := range o.SendFails[:o.Attempted()] {
		if !failed {
			n++
		}
	}
	return n
}

// Failed is the expected failure count.
func (o BroadcastOutcome) Failed() int {
	n := 0
	for _, failed := range o.SendFails[:o.Attempted()] {
		if failed {
			n++
		}
	}
	return n
}

// GenBroadcastOutcome generates one broadcast scenario as the cross product of
// terminal class, count distribution, recipient-set size and
// terminal-notification failure injection, over 2..4 App slots and the three
// non-shutdown worker exit paths (design Property 23 generator, requirement
// 15.23).
//
// The dimensions are drawn independently — that is what "cross product" means
// here — with two normalizations applied afterwards, because a distribution is
// not expressible at every recipient count: an empty set admits no failures at
// all, and a single recipient admits no partial failure. Both collapse to a
// neighbouring case rather than being discarded, so no draw is wasted.
//
// The generated value is a BroadcastOutcome.
func GenBroadcastOutcome() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(MinBroadcastApps, MaxBroadcastApps),
		gen.IntRange(0, 255),
		opsGenBroadcastTerminal(),
		opsGenSendDistribution(),
		opsGenRecipientCount(),
		opsGenNotifyFailure(),
		opsGenBroadcastExit(),
		gen.IntRange(0, 3),
		gen.IntRange(0, 255),
		gen.SliceOfN(MaxBroadcastRecipients, gen.Bool()),
	).Map(func(vals []interface{}) BroadcastOutcome {
		appCount := vals[0].(int)
		recipients := vals[4].(int)
		out := BroadcastOutcome{
			AppCount:       appCount,
			AppIdx:         vals[1].(int) % appCount,
			Terminal:       vals[2].(BroadcastTerminal),
			Dist:           vals[3].(SendDistribution),
			Recipients:     recipients,
			Notify:         vals[5].(NotifyFailure),
			Exit:           vals[6].(WorkerExitPath),
			Replays:        vals[7].(int),
			InterruptAfter: -1,
		}
		out.Dist = opsNormalizeDist(out.Dist, recipients)
		out.SendFails = opsSendFails(out.Dist, recipients, vals[9].([]bool))
		if out.Terminal == BroadcastTerminalInterrupted {
			out.InterruptAfter = vals[8].(int) % (recipients + 1)
		}
		return out
	})
}

// opsGenBroadcastTerminal draws a terminal class uniformly: each of the three is
// required to produce exactly one notification, so none is a corner case.
func opsGenBroadcastTerminal() gopter.Gen {
	return gen.OneConstOf(
		BroadcastTerminalDone,
		BroadcastTerminalFailed,
		BroadcastTerminalInterrupted,
	)
}

// opsGenSendDistribution draws a count distribution uniformly.
func opsGenSendDistribution() gopter.Gen {
	return gen.OneConstOf(SendAllOK, SendPartialFail, SendAllFail)
}

// opsGenNotifyFailure draws a notification failure injection. "No failure" is
// weighted highest because it is the only branch on which a notification is
// actually observable end to end; the two failure branches carry equal weight
// since both must degrade identically (state unchanged, shutdown unblocked, one
// log line).
func opsGenNotifyFailure() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 4, Gen: gen.Const(NotifyNone)},
		{Weight: 3, Gen: gen.Const(NotifyError)},
		{Weight: 3, Gen: gen.Const(NotifyTimeout)},
	})
}

// opsGenBroadcastExit draws a worker exit path excluding
// WorkerExitInterrupted — the shutdown path is expressed through
// BroadcastTerminalInterrupted instead, so drawing it here as well would make
// the two dimensions contradict each other.
func opsGenBroadcastExit() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 5, Gen: gen.Const(WorkerExitTerminal)},
		{Weight: 3, Gen: gen.Const(WorkerExitFallbackFailed)},
		{Weight: 3, Gen: gen.Const(WorkerExitNotTransitioned)},
	})
}

// opsGenRecipientCount draws the recipient-set size from the three bands the
// design names: the empty set, exactly one, and 2..20. The empty set carries a
// full share of the weight because it has its own required behaviour (no send
// call, all counts zero, still exactly one notification).
func opsGenRecipientCount() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 3, Gen: gen.Const(0)},
		{Weight: 3, Gen: gen.Const(1)},
		{Weight: 4, Gen: gen.IntRange(2, MaxBroadcastRecipients)},
	})
}

// opsNormalizeDist collapses a distribution that the drawn recipient count
// cannot express:
//
//   - 0 recipients: no send happens, so only SendAllOK is meaningful;
//   - 1 recipient: "partial" would need both a success and a failure, so it
//     becomes SendAllFail — the failing side, which is the one that changes the
//     terminal counts.
func opsNormalizeDist(dist SendDistribution, recipients int) SendDistribution {
	switch {
	case recipients == 0:
		return SendAllOK
	case recipients == 1 && dist == SendPartialFail:
		return SendAllFail
	default:
		return dist
	}
}

// opsSendFails builds the per-recipient failure mask realizing dist. For
// SendPartialFail the drawn seed decides WHICH sends fail, and the mask is
// nudged so at least one of each outcome occurs; recipients >= 2 is guaranteed
// there by opsNormalizeDist, so both nudges are always possible.
func opsSendFails(dist SendDistribution, recipients int, seed []bool) []bool {
	if recipients == 0 {
		return nil
	}
	mask := make([]bool, recipients)
	switch dist {
	case SendAllOK:
		return mask
	case SendAllFail:
		for i := range mask {
			mask[i] = true
		}
		return mask
	}
	copy(mask, seed)
	failures := 0
	for _, failed := range mask {
		if failed {
			failures++
		}
	}
	if failures == 0 {
		mask[0] = true
	} else if failures == recipients {
		mask[0] = false
	}
	return mask
}

// ---------------------------------------------------------------------------
// GenDeadlineExhaustion
// ---------------------------------------------------------------------------

// ExhaustMode is how a delivery group burns its own delivery deadline. All three
// block until the group's bounded context expires; they differ in WHERE they
// block, which is what makes the injection cover every call the per-group
// context reaches.
type ExhaustMode string

const (
	// ExhaustUpload blocks in the attachment upload.
	ExhaustUpload ExhaustMode = "upload"
	// ExhaustCardSend blocks in the mail card send.
	ExhaustCardSend ExhaustMode = "card-send"
	// ExhaustAttachmentSend blocks in the attachment send.
	ExhaustAttachmentSend ExhaustMode = "attachment-send"
)

// opsExhaustModes is the full set, in a fixed order so a selector index maps to
// a mode deterministically.
var opsExhaustModes = []ExhaustMode{
	ExhaustUpload,
	ExhaustCardSend,
	ExhaustAttachmentSend,
}

// NoShutdown is the DeadlineExhaustion.ShutdownAt value meaning "no shutdown
// signal is injected".
const NoShutdown = -1

const (
	// MinDeadlineApps / MaxDeadlineApps bound the number of App slots the
	// recipients of one mail are spread over. Two is the minimum needed to show
	// that one App's exhausted deadline does not shrink another's.
	MinDeadlineApps = 2
	MaxDeadlineApps = 4
	// MaxGroupsPerApp is the upper bound on delivery groups per App slot; the
	// lower bound is 1. More than one group per App proves the per-group budget
	// is not merely per-App.
	MaxGroupsPerApp = 2
)

// DeliveryGroup is one per-recipient delivery group of a generated mail, in the
// order the deliverer processes them.
type DeliveryGroup struct {
	// AppIdx is the App slot owning the group, in 0..DeadlineExhaustion.AppCount-1.
	AppIdx int
	// GroupIdx is the group's index within its App slot.
	GroupIdx int
	// Exhaust asks the injection to make this group burn its own deadline.
	Exhaust bool
	// Mode is how it burns it; empty unless Exhaust is true.
	Mode ExhaustMode
}

// DeadlineExhaustion is one generated mail-delivery scenario: how many App slots
// the recipients belong to, how the groups are ordered, which of them burn their
// own deadline and how, and when a shutdown signal arrives.
type DeadlineExhaustion struct {
	// AppCount is the number of App slots the recipients belong to, 2..4.
	AppCount int
	// PerAppGroups[i] is the number of delivery groups of App slot i, 1..2.
	PerAppGroups []int
	// Groups is the full group list in processing order: App slot major, group
	// index minor. A test whose delivery order is by App_ID keeps this order by
	// mapping slot i to the i-th App_ID in ascending byte order.
	Groups []DeliveryGroup
	// ExhaustCount is j: the first j groups burn their own deadline. It is drawn
	// from 0..len(Groups)-1, so at least one group always remains that must be
	// reached with a full budget — without that, the property would have nothing
	// left to assert on.
	ExhaustCount int
	// ShutdownAt is the 0-based index of the group during which the shutdown
	// signal lands, or NoShutdown when none is injected.
	ShutdownAt int
}

// ShutdownInjected reports whether a shutdown signal is part of the scenario.
func (d DeadlineExhaustion) ShutdownInjected() bool { return d.ShutdownAt != NoShutdown }

// ExhaustedGroups returns the indexes of the groups that burn their own
// deadline. Each must produce one error-level log line carrying the App_ID, the
// target open_id and the reason.
func (d DeadlineExhaustion) ExhaustedGroups() []int {
	var out []int
	for i, g := range d.Groups {
		if g.Exhaust {
			out = append(out, i)
		}
	}
	return out
}

// CleanGroups returns the indexes of the groups whose Sender must be called with
// a context reporting no error at all: they neither burn their own deadline nor
// fall at or after the shutdown injection. This is the core claim — time spent
// by earlier groups does not shrink a later group's budget.
func (d DeadlineExhaustion) CleanGroups() []int {
	var out []int
	for i, g := range d.Groups {
		if g.Exhaust {
			continue
		}
		if d.ShutdownInjected() && i >= d.ShutdownAt {
			continue
		}
		out = append(out, i)
	}
	return out
}

// CanceledGroups returns the indexes of the groups whose context must report
// cancellation: the group the shutdown lands in and every group after it. It is
// empty when no shutdown is injected.
//
// A canceled group may also be an exhausted one (the shutdown can land inside a
// group that is blocking on its own deadline). Cancellation wins in that case,
// so a test asserting on the context error should consult this list first.
func (d DeadlineExhaustion) CanceledGroups() []int {
	if !d.ShutdownInjected() {
		return nil
	}
	var out []int
	for i := d.ShutdownAt; i < len(d.Groups); i++ {
		out = append(out, i)
	}
	return out
}

// GenDeadlineExhaustion generates a mail whose recipients span 2..4 App slots
// with 1..2 delivery groups each, an injection making the first j groups burn
// their own deadline (j in 0..k-1 over the k generated groups) by one of three
// means, and a shutdown injection point that is either absent or inside one of
// the first AppCount groups (design Property 24 generator, requirement 15.22).
//
// j stays strictly below k, so every sample keeps at least one group that must
// still see a full budget — without that, the property would have nothing left
// to assert on. Because k ranges over AppCount..2*AppCount, j reaches past
// AppCount as well: an implementation that leaks a budget only from the SECOND
// group of an App onwards is then still caught.
//
// The generated value is a DeadlineExhaustion.
func GenDeadlineExhaustion() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(MinDeadlineApps, MaxDeadlineApps),
		gen.SliceOfN(MaxDeadlineApps, gen.IntRange(1, MaxGroupsPerApp)),
		gen.IntRange(0, 255),
		gen.SliceOfN(MaxDeadlineApps*MaxGroupsPerApp, gen.IntRange(0, 255)),
		gen.IntRange(0, 255),
		gen.Bool(),
	).Map(func(vals []interface{}) DeadlineExhaustion {
		return opsBuildDeadlineExhaustion(
			vals[0].(int),
			vals[1].([]int),
			vals[2].(int),
			vals[3].([]int),
			vals[4].(int),
			vals[5].(bool),
		)
	})
}

// opsBuildDeadlineExhaustion assembles the scenario, reducing the selectors into
// their ranges: j into 0..k-1 over the k groups the drawn per-App counts add up
// to, and the shutdown point into a group index below appCount (the design
// injects shutdown inside one of the first appCount groups, which is where
// cancellation still has later groups to propagate to).
func opsBuildDeadlineExhaustion(appCount int, groupCounts []int, exhaustI int,
	modeI []int, shutdownI int, shutdown bool) DeadlineExhaustion {

	d := DeadlineExhaustion{
		AppCount:     appCount,
		PerAppGroups: make([]int, appCount),
		ShutdownAt:   NoShutdown,
	}
	totalGroups := 0
	for i := 0; i < appCount; i++ {
		d.PerAppGroups[i] = groupCounts[i]
		totalGroups += groupCounts[i]
	}
	// j must be known before the groups are marked, and it is bounded by the
	// group count rather than by appCount so that every "the first j groups"
	// prefix short of the whole list is reachable.
	d.ExhaustCount = exhaustI % totalGroups

	for app := 0; app < appCount; app++ {
		for g := 0; g < d.PerAppGroups[app]; g++ {
			idx := len(d.Groups)
			group := DeliveryGroup{AppIdx: app, GroupIdx: g}
			if idx < d.ExhaustCount {
				group.Exhaust = true
				group.Mode = opsExhaustModes[modeI[idx]%len(opsExhaustModes)]
			}
			d.Groups = append(d.Groups, group)
		}
	}
	if shutdown {
		d.ShutdownAt = shutdownI % appCount
	}
	return d
}

// ---------------------------------------------------------------------------
// GenUserOpSequence
// ---------------------------------------------------------------------------

// UserOpKind names one user-visible write operation. These are exactly the
// operations the cross-App isolation property replays against one
// (App_ID, open_id): whatever they do, the other App's six tables must be
// byte-identical afterwards.
type UserOpKind string

const (
	// UserOpBind binds a domain manually.
	UserOpBind UserOpKind = "bind"
	// UserOpUnbind unbinds a domain.
	UserOpUnbind UserOpKind = "unbind"
	// UserOpQuickStart allocates a default domain.
	UserOpQuickStart UserOpKind = "quickStart"
	// UserOpBlockAdd adds a block entry of UserOp.Block's kind.
	UserOpBlockAdd UserOpKind = "blockAdd"
	// UserOpBlockRemove removes a block entry of UserOp.Block's kind.
	UserOpBlockRemove UserOpKind = "blockRemove"
	// UserOpSetLang sets the language preference.
	UserOpSetLang UserOpKind = "setLang"
)

// UserBlockKind is which of the three block lists an op touches.
type UserBlockKind string

const (
	// UserBlockSender is the blocked-sender-address list.
	UserBlockSender UserBlockKind = "sender"
	// UserBlockDomain is the blocked-sender-domain list.
	UserBlockDomain UserBlockKind = "domain"
	// UserBlockReceiver is the blocked-receiver-address list.
	UserBlockReceiver UserBlockKind = "receiver"
)

// MaxUserOps is the upper bound on a generated user write sequence; the lower
// bound is 0, because "no operation at all" must still leave both Apps' tables
// equal — the trivial case a buggy snapshot comparison would also fail.
const MaxUserOps = 30

// UserOp is one user write operation. Only the fields its Kind uses are set.
type UserOp struct {
	// Kind is the operation.
	Kind UserOpKind
	// Domain is the domain to bind or unbind.
	Domain string
	// Block is the block list an add/remove touches.
	Block UserBlockKind
	// Target is the address or domain to block or unblock.
	Target string
	// Lang is the language preference to store.
	Lang string
	// LangSource records how the preference was chosen ("manual" or "auto"),
	// which decides whether it may overwrite a stored one.
	LangSource string
}

// The pools below are deliberately tiny so that a 30-step sequence keeps hitting
// the same domain and the same block target: repeats are what exercise
// idempotent inserts, deletes of rows that do not exist, and re-binding a domain
// the same user already owns. A wide pool would make almost every operation a
// fresh row and leave those paths untested.
var (
	opsBindDomains     = []string{"one.example", "two.example", "three.example"}
	opsSenderTargets   = []string{"spam@ext.example", "news@ext.example"}
	opsDomainTargets   = []string{"ext.example", "bulk.example"}
	opsReceiverTargets = []string{"alice@one.example", "bob@two.example"}
	opsLangs           = []string{"zh", "en", "zh-CN", "en-US"}
	opsLangSources     = []string{"manual", "auto"}
	opsBlockKinds      = []UserBlockKind{UserBlockSender, UserBlockDomain, UserBlockReceiver}
)

// opsUserSpec is the raw draw for one user operation.
type opsUserSpec struct {
	kind    UserOpKind
	blockI  int
	targetI int
	domainI int
	langI   int
	sourceI int
}

// GenUserOpSequence generates a sequence of 0..30 user write operations —
// bind / unbind / quickStart / add or remove one of the three block kinds /
// set the language preference — with operation kinds drawn uniformly and
// domains and targets drawn from small pools to keep the collision rate high
// (design Property 1 generator, requirement 15.5).
//
// The sequence carries no App_ID and no open_id: it is applied to whichever
// (App_ID, open_id) the consuming test picks, which is what lets one sequence
// drive both "apply to (a, u)" and "assert nothing changed under (b, u)".
//
// The generated value is a []UserOp.
func GenUserOpSequence() gopter.Gen {
	return gen.IntRange(0, MaxUserOps).FlatMap(func(v interface{}) gopter.Gen {
		return gen.SliceOfN(v.(int), opsGenUserOp())
	}, reflect.TypeOf([]UserOp{}))
}

// opsGenUserOp draws one operation kind plus the selectors used to build it.
func opsGenUserOp() gopter.Gen {
	return gopter.CombineGens(
		gen.OneConstOf(
			UserOpBind,
			UserOpUnbind,
			UserOpQuickStart,
			UserOpBlockAdd,
			UserOpBlockRemove,
			UserOpSetLang,
		),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) UserOp {
		return opsBuildUserOp(opsUserSpec{
			kind:    vals[0].(UserOpKind),
			blockI:  vals[1].(int),
			targetI: vals[2].(int),
			domainI: vals[3].(int),
			langI:   vals[4].(int),
			sourceI: vals[5].(int),
		})
	})
}

// opsBuildUserOp fills only the fields the drawn kind uses, so an unused field
// can never be mistaken for meaningful input.
func opsBuildUserOp(sp opsUserSpec) UserOp {
	op := UserOp{Kind: sp.kind}
	switch sp.kind {
	case UserOpBind, UserOpUnbind:
		op.Domain = opsBindDomains[sp.domainI%len(opsBindDomains)]
	case UserOpBlockAdd, UserOpBlockRemove:
		op.Block = opsBlockKinds[sp.blockI%len(opsBlockKinds)]
		op.Target = opsBlockTarget(op.Block, sp.targetI)
	case UserOpSetLang:
		op.Lang = opsLangs[sp.langI%len(opsLangs)]
		op.LangSource = opsLangSources[sp.sourceI%len(opsLangSources)]
	}
	return op
}

// opsBlockTarget picks a target of the shape the block kind stores: an address
// for the sender and receiver lists, a bare domain for the domain list.
func opsBlockTarget(kind UserBlockKind, i int) string {
	switch kind {
	case UserBlockDomain:
		return opsDomainTargets[i%len(opsDomainTargets)]
	case UserBlockReceiver:
		return opsReceiverTargets[i%len(opsReceiverTargets)]
	default:
		return opsSenderTargets[i%len(opsSenderTargets)]
	}
}
