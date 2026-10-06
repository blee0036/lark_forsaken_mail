package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

// --- CreateBroadcastJob ---------------------------------------------------

func TestCreateBroadcastJobFirstCallCreatesPending(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	created, cur, err := d.CreateBroadcastJob(ctx, appA, "req-1", "hello")
	if err != nil {
		t.Fatalf("CreateBroadcastJob: %v", err)
	}
	if !created {
		t.Fatalf("created = false, want true on first insert")
	}
	want := BroadcastResult{AppID: appA, RequestID: "req-1", Status: BroadcastStatusPending}
	if cur != want {
		t.Errorf("cur = %+v, want %+v", cur, want)
	}
	if got := jobStatus(t, d, appA, "req-1"); got != BroadcastStatusPending {
		t.Errorf("stored status = %q, want %q", got, BroadcastStatusPending)
	}
}

// TestCreateBroadcastJobSameRequestIDDifferentApp: the idempotency key is the
// composite (app_id, request_id), so two Apps that happen to mint the same
// request_id each get their OWN job (requirements 4.6, 10.4). Neither is a
// replay of the other.
func TestCreateBroadcastJobSameRequestIDDifferentApp(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	for _, appID := range []string{appA, appB} {
		created, cur, err := d.CreateBroadcastJob(ctx, appID, "req-shared", "hello")
		if err != nil {
			t.Fatalf("CreateBroadcastJob(%s): %v", appID, err)
		}
		if !created {
			t.Errorf("created = false for %s, want true: a request_id is only unique per App", appID)
		}
		want := BroadcastResult{AppID: appID, RequestID: "req-shared", Status: BroadcastStatusPending}
		if cur != want {
			t.Errorf("cur(%s) = %+v, want %+v", appID, cur, want)
		}
	}
	if got := countRows(t, d, "broadcast_job"); got != 2 {
		t.Errorf("broadcast_job count = %d, want 2 (one job per App)", got)
	}

	// Advancing appA's job must leave appB's untouched: every conditional update
	// carries "AND app_id = ?" (requirement 4.8).
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "req-shared"); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning(appA) ok=%v err=%v", ok, err)
	}
	if got := jobStatus(t, d, appB, "req-shared"); got != BroadcastStatusPending {
		t.Errorf("appB status = %q after appA transition, want %q", got, BroadcastStatusPending)
	}
	if ok, err := d.FinishBroadcast(ctx, appA, "req-shared", BroadcastStatusDone, 3, 3, 0, ""); err != nil || !ok {
		t.Fatalf("FinishBroadcast(appA) ok=%v err=%v", ok, err)
	}
	if got := jobStatus(t, d, appB, "req-shared"); got != BroadcastStatusPending {
		t.Errorf("appB status = %q after appA finalize, want %q", got, BroadcastStatusPending)
	}
	// And each App reads back its own result.
	if r := mustGet(t, d, appB, "req-shared"); r.AppID != appB || r.Status != BroadcastStatusPending {
		t.Errorf("GetBroadcast(appB) = %+v, want appB/pending", r)
	}
}

func TestCreateBroadcastJobStampsTimestamps(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	if _, _, err := d.CreateBroadcastJob(ctx, appA, "req-ts", "hello"); err != nil {
		t.Fatalf("CreateBroadcastJob: %v", err)
	}
	createdAt, updatedAt := jobTimestamps(t, d, appA, "req-ts")
	if createdAt <= 0 {
		t.Errorf("created_at = %d, want > 0", createdAt)
	}
	if updatedAt <= 0 {
		t.Errorf("updated_at = %d, want > 0", updatedAt)
	}
}

// TestCreateBroadcastJobSecondCallReturnsExisting is the idempotency/replay
// path: a second create for the same (app_id, request_id) must not insert or
// resend, and must return the FULL current result including terminal counts and
// summary set in between (requirements 13.3, 13.13, 16.10).
func TestCreateBroadcastJobSecondCallReturnsExisting(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	if _, _, err := d.CreateBroadcastJob(ctx, appA, "req-1", "hello"); err != nil {
		t.Fatalf("first create: %v", err)
	}
	// Advance the job to a terminal state with counts + summary "meanwhile".
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "req-1"); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v", ok, err)
	}
	if ok, err := d.FinishBroadcast(ctx, appA, "req-1", BroadcastStatusDone, 7, 5, 2, "2 封发送失败"); err != nil || !ok {
		t.Fatalf("FinishBroadcast ok=%v err=%v", ok, err)
	}

	created, cur, err := d.CreateBroadcastJob(ctx, appA, "req-1", "a different message")
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if created {
		t.Errorf("created = true, want false on replay")
	}
	// The replay read-back must carry the persisted Total (P1-1), not 0, and the
	// owning App_ID so the receipt is unambiguous (requirement 10.9).
	want := BroadcastResult{
		AppID: appA, RequestID: "req-1", Status: BroadcastStatusDone,
		Total: 7, Sent: 5, Failed: 2, ErrorSummary: "2 封发送失败",
	}
	if cur != want {
		t.Errorf("cur = %+v, want %+v", cur, want)
	}
	// ON CONFLICT DO NOTHING must not overwrite the original message.
	if got := jobMessage(t, d, appA, "req-1"); got != "hello" {
		t.Errorf("message = %q, want %q (must not be overwritten on replay)", got, "hello")
	}
}

// --- MarkBroadcastRunning -------------------------------------------------

func TestMarkBroadcastRunningPendingToRunning(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")

	ok, err := d.MarkBroadcastRunning(ctx, appA, "req-1")
	if err != nil {
		t.Fatalf("MarkBroadcastRunning: %v", err)
	}
	if !ok {
		t.Errorf("ok = false, want true (pending -> running)")
	}
	if got := jobStatus(t, d, appA, "req-1"); got != BroadcastStatusRunning {
		t.Errorf("status = %q, want %q", got, BroadcastStatusRunning)
	}

	// Second call, now running: ownership already taken -> ok=false, unchanged.
	ok, err = d.MarkBroadcastRunning(ctx, appA, "req-1")
	if err != nil {
		t.Fatalf("second MarkBroadcastRunning: %v", err)
	}
	if ok {
		t.Errorf("ok = true on already-running job, want false")
	}
	if got := jobStatus(t, d, appA, "req-1"); got != BroadcastStatusRunning {
		t.Errorf("status = %q after second call, want %q", got, BroadcastStatusRunning)
	}
}

func TestMarkBroadcastRunningOnTerminalJobs(t *testing.T) {
	ctx := context.Background()
	for _, term := range []string{BroadcastStatusDone, BroadcastStatusFailed, BroadcastStatusInterrupted} {
		t.Run(term, func(t *testing.T) {
			d := newTestDB(t)
			insertJob(t, d, appA, "req-term", term)

			ok, err := d.MarkBroadcastRunning(ctx, appA, "req-term")
			if err != nil {
				t.Fatalf("MarkBroadcastRunning: %v", err)
			}
			if ok {
				t.Errorf("ok = true on %s job, want false", term)
			}
			if got := jobStatus(t, d, appA, "req-term"); got != term {
				t.Errorf("status = %q, want %q (unchanged)", got, term)
			}
		})
	}
}

// --- MarkBroadcastFailed --------------------------------------------------

func TestMarkBroadcastFailedPendingToFailed(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")

	ok, err := d.MarkBroadcastFailed(ctx, appA, "req-1", "获取收件人失败")
	if err != nil {
		t.Fatalf("MarkBroadcastFailed: %v", err)
	}
	if !ok {
		t.Errorf("ok = false, want true (pending -> failed)")
	}
	r := mustGet(t, d, appA, "req-1")
	if r.Status != BroadcastStatusFailed {
		t.Errorf("status = %q, want %q", r.Status, BroadcastStatusFailed)
	}
	if r.ErrorSummary != "获取收件人失败" {
		t.Errorf("error_summary = %q, want %q", r.ErrorSummary, "获取收件人失败")
	}
}

func TestMarkBroadcastFailedOnRunningJob(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "req-1"); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v", ok, err)
	}

	// MarkBroadcastFailed is pending->failed only; a running job is untouched.
	ok, err := d.MarkBroadcastFailed(ctx, appA, "req-1", "should not apply")
	if err != nil {
		t.Fatalf("MarkBroadcastFailed: %v", err)
	}
	if ok {
		t.Errorf("ok = true on running job, want false (only pending->failed)")
	}
	if got := jobStatus(t, d, appA, "req-1"); got != BroadcastStatusRunning {
		t.Errorf("status = %q, want %q (unchanged)", got, BroadcastStatusRunning)
	}
}

// --- FinishBroadcast ------------------------------------------------------

func TestFinishBroadcastRunningToDone(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "req-1"); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v", ok, err)
	}

	ok, err := d.FinishBroadcast(ctx, appA, "req-1", BroadcastStatusDone, 13, 10, 3, "3 封发送失败")
	if err != nil {
		t.Fatalf("FinishBroadcast: %v", err)
	}
	if !ok {
		t.Errorf("ok = false, want true (running -> done)")
	}
	r := mustGet(t, d, appA, "req-1")
	want := BroadcastResult{
		AppID: appA, RequestID: "req-1", Status: BroadcastStatusDone,
		Total: 13, Sent: 10, Failed: 3, ErrorSummary: "3 封发送失败",
	}
	if r != want {
		t.Errorf("result = %+v, want %+v", r, want)
	}
}

// TestFinishBroadcastRejectsIllegalPendingJump is the KEY P1-1 safeguard: a
// pending job may never be finalized directly (pending -> done is not a legal
// transition). The conditional WHERE status='running' matches 0 rows, so ok is
// false and the job stays pending with untouched counts (requirements 13.11,
// 13.12).
func TestFinishBroadcastRejectsIllegalPendingJump(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1") // pending; never marked running

	ok, err := d.FinishBroadcast(ctx, appA, "req-1", BroadcastStatusDone, 42, 99, 99, "should not apply")
	if err != nil {
		t.Fatalf("FinishBroadcast: %v", err)
	}
	if ok {
		t.Errorf("ok = true on pending job, want false (illegal pending -> done jump)")
	}
	r := mustGet(t, d, appA, "req-1")
	if r.Status != BroadcastStatusPending {
		t.Errorf("status = %q, want %q (must stay pending)", r.Status, BroadcastStatusPending)
	}
	if r.Total != 0 || r.Sent != 0 || r.Failed != 0 || r.ErrorSummary != "" {
		t.Errorf("total/counts/summary mutated on rejected finalize: %+v", r)
	}
}

func TestFinishBroadcastDoesNotOverwriteTerminal(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "req-1"); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v", ok, err)
	}
	if ok, err := d.FinishBroadcast(ctx, appA, "req-1", BroadcastStatusDone, 5, 5, 0, ""); err != nil || !ok {
		t.Fatalf("first FinishBroadcast ok=%v err=%v", ok, err)
	}

	// A late/duplicate finalize on a terminal job must not overwrite it.
	ok, err := d.FinishBroadcast(ctx, appA, "req-1", BroadcastStatusFailed, 1, 0, 99, "overwrite attempt")
	if err != nil {
		t.Fatalf("second FinishBroadcast: %v", err)
	}
	if ok {
		t.Errorf("ok = true overwriting terminal job, want false")
	}
	r := mustGet(t, d, appA, "req-1")
	want := BroadcastResult{AppID: appA, RequestID: "req-1", Status: BroadcastStatusDone, Total: 5, Sent: 5, Failed: 0, ErrorSummary: ""}
	if r != want {
		t.Errorf("result = %+v, want %+v (terminal state must be preserved)", r, want)
	}
}

func TestFinishBroadcastRejectsNonTerminalStatusArg(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "req-1"); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v", ok, err)
	}

	for _, bad := range []string{BroadcastStatusPending, BroadcastStatusRunning, "", "bogus"} {
		ok, err := d.FinishBroadcast(ctx, appA, "req-1", bad, 2, 1, 1, "x")
		if err == nil {
			t.Errorf("FinishBroadcast(%q): err = nil, want non-terminal-status error", bad)
		}
		if ok {
			t.Errorf("FinishBroadcast(%q): ok = true, want false", bad)
		}
		if got := jobStatus(t, d, appA, "req-1"); got != BroadcastStatusRunning {
			t.Errorf("FinishBroadcast(%q): status = %q, want %q (unchanged)", bad, got, BroadcastStatusRunning)
		}
	}
}

// --- error_summary length cap ---------------------------------------------

func TestErrorSummaryLengthCapASCII(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "req-1"); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v", ok, err)
	}

	long := strings.Repeat("x", maxErrorSummaryLen+100)
	if ok, err := d.FinishBroadcast(ctx, appA, "req-1", BroadcastStatusFailed, 0, 0, 0, long); err != nil || !ok {
		t.Fatalf("FinishBroadcast ok=%v err=%v", ok, err)
	}
	r := mustGet(t, d, appA, "req-1")
	if n := utf8.RuneCountInString(r.ErrorSummary); n != maxErrorSummaryLen {
		t.Errorf("stored summary length = %d runes, want %d", n, maxErrorSummaryLen)
	}
	if r.ErrorSummary != long[:maxErrorSummaryLen] {
		t.Errorf("stored summary is not the truncated prefix")
	}
}

// TestErrorSummaryLengthCapMultibyte proves the cap is applied on rune
// boundaries so a multibyte (Chinese) summary is never cut mid-character and the
// stored value stays valid UTF-8.
func TestErrorSummaryLengthCapMultibyte(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")

	long := strings.Repeat("语", maxErrorSummaryLen+100) // 3 bytes/rune
	ok, err := d.MarkBroadcastFailed(ctx, appA, "req-1", long)
	if err != nil || !ok {
		t.Fatalf("MarkBroadcastFailed ok=%v err=%v", ok, err)
	}
	r := mustGet(t, d, appA, "req-1")
	if !utf8.ValidString(r.ErrorSummary) {
		t.Errorf("stored summary is not valid UTF-8 (rune split mid-character)")
	}
	if n := utf8.RuneCountInString(r.ErrorSummary); n != maxErrorSummaryLen {
		t.Errorf("stored summary length = %d runes, want %d", n, maxErrorSummaryLen)
	}
}

func TestErrorSummaryShortNotTruncated(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")

	ok, err := d.MarkBroadcastFailed(ctx, appA, "req-1", "获取收件人失败")
	if err != nil || !ok {
		t.Fatalf("MarkBroadcastFailed ok=%v err=%v", ok, err)
	}
	if got := mustGet(t, d, appA, "req-1").ErrorSummary; got != "获取收件人失败" {
		t.Errorf("summary = %q, want %q (short summary must be stored verbatim)", got, "获取收件人失败")
	}
}

// --- GetBroadcast ---------------------------------------------------------

func TestGetBroadcastNotFound(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	_, err := d.GetBroadcast(ctx, appA, "does-not-exist")
	if !errors.Is(err, ErrBroadcastNotFound) {
		t.Errorf("err = %v, want ErrBroadcastNotFound", err)
	}
	// It wraps sql.ErrNoRows so existing not-found handling also matches.
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("err = %v, want it to wrap sql.ErrNoRows", err)
	}

	// A job that exists under another App is invisible here, not found.
	mustCreate(t, d, appB, "req-elsewhere")
	if _, err := d.GetBroadcast(ctx, appA, "req-elsewhere"); !errors.Is(err, ErrBroadcastNotFound) {
		t.Errorf("cross-App GetBroadcast err = %v, want ErrBroadcastNotFound", err)
	}
}

func TestGetBroadcastReturnsFullStruct(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	mustCreate(t, d, appA, "req-1")
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "req-1"); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning ok=%v err=%v", ok, err)
	}
	if ok, err := d.FinishBroadcast(ctx, appA, "req-1", BroadcastStatusDone, 8, 7, 1, "1 封发送失败"); err != nil || !ok {
		t.Fatalf("FinishBroadcast ok=%v err=%v", ok, err)
	}

	r, err := d.GetBroadcast(ctx, appA, "req-1")
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	want := BroadcastResult{
		AppID: appA, RequestID: "req-1", Status: BroadcastStatusDone,
		Total: 8, Sent: 7, Failed: 1, ErrorSummary: "1 封发送失败",
	}
	if r != want {
		t.Errorf("result = %+v, want %+v", r, want)
	}
}

// --- full state machine ---------------------------------------------------

// TestBroadcastStateMachinePaths walks the two legal terminal paths and asserts
// the illegal transitions the state machine must forbid (requirements 13.11,
// 13.12): no direct pending -> done, and no terminal -> anything overwrite.
func TestBroadcastStateMachinePaths(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	// Legal path A: pending -> running -> done.
	mustCreate(t, d, appA, "path-done")
	if ok, err := d.MarkBroadcastRunning(ctx, appA, "path-done"); err != nil || !ok {
		t.Fatalf("A running ok=%v err=%v", ok, err)
	}
	if ok, err := d.FinishBroadcast(ctx, appA, "path-done", BroadcastStatusDone, 1, 1, 0, ""); err != nil || !ok {
		t.Fatalf("A done ok=%v err=%v", ok, err)
	}

	// Legal path B: pending -> failed (startup fallback).
	mustCreate(t, d, appA, "path-failed")
	if ok, err := d.MarkBroadcastFailed(ctx, appA, "path-failed", "获取收件人失败"); err != nil || !ok {
		t.Fatalf("B failed ok=%v err=%v", ok, err)
	}
	if got := jobStatus(t, d, appA, "path-failed"); got != BroadcastStatusFailed {
		t.Errorf("path B status = %q, want %q", got, BroadcastStatusFailed)
	}

	// Illegal: no direct pending -> done.
	mustCreate(t, d, appA, "path-illegal")
	if ok, _ := d.FinishBroadcast(ctx, appA, "path-illegal", BroadcastStatusDone, 1, 1, 0, ""); ok {
		t.Errorf("pending -> done was allowed, want forbidden")
	}
	if got := jobStatus(t, d, appA, "path-illegal"); got != BroadcastStatusPending {
		t.Errorf("illegal-jump job status = %q, want %q", got, BroadcastStatusPending)
	}

	// Illegal: no terminal (done) -> anything overwrite.
	if ok, _ := d.MarkBroadcastRunning(ctx, appA, "path-done"); ok {
		t.Errorf("done -> running was allowed, want forbidden")
	}
	if ok, _ := d.MarkBroadcastFailed(ctx, appA, "path-done", "x"); ok {
		t.Errorf("done -> failed was allowed, want forbidden")
	}
	if ok, _ := d.FinishBroadcast(ctx, appA, "path-done", BroadcastStatusInterrupted, 0, 0, 0, "x"); ok {
		t.Errorf("done -> interrupted was allowed, want forbidden")
	}
	if got := jobStatus(t, d, appA, "path-done"); got != BroadcastStatusDone {
		t.Errorf("terminal job status = %q, want %q (frozen)", got, BroadcastStatusDone)
	}

	// A transition attempted with the wrong App_ID never matches: appB has no
	// job named "path-illegal", so the pending appA job stays pending.
	if ok, _ := d.MarkBroadcastRunning(ctx, appB, "path-illegal"); ok {
		t.Errorf("MarkBroadcastRunning under the wrong App was allowed, want forbidden")
	}
	if got := jobStatus(t, d, appA, "path-illegal"); got != BroadcastStatusPending {
		t.Errorf("status after cross-App transition = %q, want %q", got, BroadcastStatusPending)
	}
}

// TestBroadcastStateMachineProperty randomly exercises transition sequences and
// checks the conditional-transition invariants against an in-Go model of the
// state machine: MarkBroadcastRunning succeeds iff currently pending,
// MarkBroadcastFailed succeeds iff currently pending, FinishBroadcast succeeds
// iff currently running, and once terminal the status never changes.
//
// Each iteration creates the SAME request_id under both Apps and drives the two
// jobs with independent random sequences, so every conditional update must match
// on (app_id, request_id): a transition that leaked across Apps would desync one
// of the two models (requirements 4.8, 10.4).
//
// Validates: Requirements 13.11, 13.12
func TestBroadcastStateMachineProperty(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(42))
	terminal := []string{BroadcastStatusDone, BroadcastStatusFailed, BroadcastStatusInterrupted}
	apps := []string{appA, appB}

	for iter := 0; iter < 300; iter++ {
		reqID := fmt.Sprintf("req-%d", iter)
		state := make(map[string]string, len(apps))
		for _, appID := range apps {
			created, cur, err := d.CreateBroadcastJob(ctx, appID, reqID, "msg")
			if err != nil {
				t.Fatalf("iter %d %s: create: %v", iter, appID, err)
			}
			if !created || cur.Status != BroadcastStatusPending || cur.AppID != appID {
				t.Fatalf("iter %d %s: created=%v result=%+v, want true/pending/%s", iter, appID, created, cur, appID)
			}
			state[appID] = BroadcastStatusPending
		}

		for step := 0; step < rng.Intn(8); step++ {
			appID := apps[rng.Intn(len(apps))]
			switch rng.Intn(3) {
			case 0:
				ok, err := d.MarkBroadcastRunning(ctx, appID, reqID)
				if err != nil {
					t.Fatalf("iter %d %s: mark running: %v", iter, appID, err)
				}
				want := state[appID] == BroadcastStatusPending
				if ok != want {
					t.Fatalf("iter %d %s: mark running ok=%v want=%v (state=%q)", iter, appID, ok, want, state[appID])
				}
				if ok {
					state[appID] = BroadcastStatusRunning
				}
			case 1:
				ok, err := d.MarkBroadcastFailed(ctx, appID, reqID, "x")
				if err != nil {
					t.Fatalf("iter %d %s: mark failed: %v", iter, appID, err)
				}
				want := state[appID] == BroadcastStatusPending
				if ok != want {
					t.Fatalf("iter %d %s: mark failed ok=%v want=%v (state=%q)", iter, appID, ok, want, state[appID])
				}
				if ok {
					state[appID] = BroadcastStatusFailed
				}
			case 2:
				st := terminal[rng.Intn(len(terminal))]
				ok, err := d.FinishBroadcast(ctx, appID, reqID, st, 1, 1, 0, "x")
				if err != nil {
					t.Fatalf("iter %d %s: finish(%s): %v", iter, appID, st, err)
				}
				want := state[appID] == BroadcastStatusRunning
				if ok != want {
					t.Fatalf("iter %d %s: finish(%s) ok=%v want=%v (state=%q)", iter, appID, st, ok, want, state[appID])
				}
				if ok {
					state[appID] = st
				}
			}
			// BOTH Apps are re-checked after every step: the untouched App must
			// still hold its own status.
			for _, a := range apps {
				if got := jobStatus(t, d, a, reqID); got != state[a] {
					t.Fatalf("iter %d: db status[%s]=%q, model=%q", iter, a, got, state[a])
				}
			}
		}
	}
}

// --- helpers --------------------------------------------------------------

func mustCreate(t *testing.T, d *DB, appID, reqID string) {
	t.Helper()
	created, _, err := d.CreateBroadcastJob(context.Background(), appID, reqID, "hello")
	if err != nil {
		t.Fatalf("CreateBroadcastJob %s/%s: %v", appID, reqID, err)
	}
	if !created {
		t.Fatalf("CreateBroadcastJob %s/%s: created = false, want true", appID, reqID)
	}
}

func mustGet(t *testing.T, d *DB, appID, reqID string) BroadcastResult {
	t.Helper()
	r, err := d.GetBroadcast(context.Background(), appID, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast %s/%s: %v", appID, reqID, err)
	}
	return r
}

func jobMessage(t *testing.T, d *DB, appID, reqID string) string {
	t.Helper()
	var msg string
	if err := d.db.QueryRow(
		`SELECT message FROM broadcast_job WHERE app_id = ? AND request_id = ?`, appID, reqID,
	).Scan(&msg); err != nil {
		t.Fatalf("query message %s/%s: %v", appID, reqID, err)
	}
	return msg
}

func jobTimestamps(t *testing.T, d *DB, appID, reqID string) (createdAt, updatedAt int64) {
	t.Helper()
	if err := d.db.QueryRow(
		`SELECT created_at, updated_at FROM broadcast_job WHERE app_id = ? AND request_id = ?`, appID, reqID,
	).Scan(&createdAt, &updatedAt); err != nil {
		t.Fatalf("query timestamps %s/%s: %v", appID, reqID, err)
	}
	return createdAt, updatedAt
}
