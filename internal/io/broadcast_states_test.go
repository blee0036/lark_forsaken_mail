package io

// This file adds the broadcast coverage that broadcast_test.go does NOT already
// exercise, focusing on the terminal-state contract of the broadcast state
// machine (requirements 10.9, 10.16, 10.18, 13.8, 13.9, 13.12, 13.13):
//
//   - SelectAllUniqueLarkIDs failure -> finalize FAILED (never done), with a
//     safe, sanitized error_summary persisted and the raw cause only aggregated
//     (never persisted / never on a card);
//   - a FAILED outcome is preserved even when the gate is closed (the
//     done->interrupted downgrade is scoped to desired=="done");
//   - an illegal pending->done finalize is refused by the running-only
//     conditional write and leaves the job pending, claiming no terminal
//     transition;
//   - an empty recipient list combined with a closed gate finalizes interrupted
//     (the "whoever wins bcMu" rule, Stop-first side);
//   - failed and done replays are idempotent both in-process AND after a
//     simulated restart (the persisted error_summary makes the receipt
//     reproducible), and neither resends.
//
// It reuses the helpers already defined in the package's other test files
// (newTestIO, newTestDB, newIOOn, newBroadcastIO, wireBroadcast,
// newCountingSender, seedUsers, waitForBroadcastStatus, runtimeOf) and the
// unexported broadcast constants, so it only adds the genuinely missing scenarios
// rather than duplicating existing ones.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"
)

// openIOOn opens a fresh DB against cfg and wires an IO with contexts
// established, one ctrlSender registered PER App and a fake BroadcastFinalizer
// injected. Reusing the SAME cfg (whose DSN points at a fixed file) is how the
// restart-replay tests simulate a process restart: a brand-new IO with fresh
// in-memory broadcast state (bcClosed=false, empty bcErrs) and a brand-new
// registry reads the previously persisted broadcast_job rows back. The cleanup
// drains broadcast workers BEFORE closing the DB, matching the shutdown ordering
// so no worker ever touches a closed DB. The returned sender is appA's.
func openIOOn(t *testing.T, cfg *config.Config) (*IO, *ctrlSender, *fakeFinalizer) {
	t.Helper()
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New (reopen): %v", err)
	}
	o := NewWithRegistry(cfg, database, NewAppRegistry())
	o.SetContexts(context.Background())
	sender := newCountingSender()
	fin := wireBroadcast(t, o, sender)
	t.Cleanup(func() {
		_ = o.StopBroadcasts()
		_ = database.Close()
	})
	return o, sender, fin
}

// dropDomainUserTable drops the domain_user table through a SECOND connection
// pool to the same SQLite file. After this, an IO's own pool observes the schema
// change, so SelectAllUniqueLarkIDs (which reads domain_user) starts failing,
// while every broadcast_job operation (create / mark-running / finish) keeps
// working. That is exactly the "recipient query failed but the job store is
// healthy" condition needed to prove a failed status is actually PERSISTED
// (requirement 13.9) — closing the whole DB instead would also break the
// terminal write and leave the job pending.
func dropDomainUserTable(t *testing.T, cfg *config.Config) {
	t.Helper()
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		t.Fatalf("open raw pool: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(context.Background(), `DROP TABLE domain_user`); err != nil {
		t.Fatalf("drop domain_user: %v", err)
	}
}

// assertBroadcastResult compares a BroadcastResult against the expected value.
// BroadcastResult is a plain comparable struct, so == is exact across all fields
// (app_id, status, counts, summary), which is what "identical receipt content"
// means.
func assertBroadcastResult(t *testing.T, ctxName string, got, want db.BroadcastResult) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: BroadcastResult = %+v, want %+v", ctxName, got, want)
	}
}

// bstPairBroadcastIO is newBroadcastIO for a two-App configuration whose App_IDs
// are own and sibling instead of appA and appB: own plays appA's part (adminA is
// its administrator, so ctrlSender counts its terminal notification) and sibling
// plays appB's (no administrator, its own untouched Sender). It is how the
// aggregated-error attribution below meets App_IDs that prefix each other
// (multi-app-support-remediation 2.14) without changing the package-wide
// two-App fixture every other test is written against.
func bstPairBroadcastIO(t *testing.T, own, sibling string, sender *ctrlSender) (*IO, *fakeFinalizer) {
	t.Helper()
	body := fmt.Sprintf(`{
	  "default_lang": "zh",
	  "data_dir": %q,
	  "mail_domain": "example.com",
	  "apps": [
	    {
	      "id": %q,
	      "name": %q,
	      "platform": "feishu",
	      "mail_domain": "own.example.com",
	      "default_mail_domain": "example.com",
	      "app_id": "cli_bst_own",
	      "app_secret": "secret-bst-own",
	      "admin_open_id": %q
	    },
	    {
	      "id": %q,
	      "platform": "lark",
	      "mail_domain": "sibling.example.com",
	      "default_mail_domain": "sibling.example.com",
	      "app_id": "cli_bst_sibling",
	      "app_secret": "secret-bst-sibling"
	    }
	  ]
	}`, filepath.ToSlash(t.TempDir()), own, "Pair "+own, adminA, sibling)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(path)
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
	o := newIOOn(t, cfg, database)
	registerApp(t, o, own, sender, nil)
	registerApp(t, o, sibling, newCountingSender(), nil)
	fin := &fakeFinalizer{}
	o.SetBroadcastFinalizer(fin)
	return o, fin
}

// bstCheckAggregatedAttribution is requirement 14.11's App tag on the
// aggregated broadcast error text of a worker that recorded exactly one raw
// cause: the text must carry exactly one `app` field, and its value must EQUAL
// appID. It returns "" when that holds.
//
// The value is PARSED (testutil.ParseLogFieldsMulti, line by line, since the
// parser reads only the first line of its input and errors.Join puts each
// recorded cause on a line of its own), never substring-matched
// (multi-app-support-remediation 2.14, F-037): a search for "app="+appID has no
// right delimiter, so for appID "a" it is satisfied by a text tagged app=ab —
// another App's cause would pass as this App's.
func bstCheckAggregatedAttribution(text, appID string) string {
	var apps []string
	for _, line := range strings.Split(text, "\n") {
		apps = append(apps, testutil.ParseLogFieldsMulti(line)["app"]...)
	}
	if len(apps) != 1 {
		return fmt.Sprintf("aggregated error %q parses out %d app field(s) %q, want exactly 1 equal to %q",
			text, len(apps), apps, appID)
	}
	if apps[0] != appID {
		return fmt.Sprintf("aggregated error %q is attributed to app=%q, want app=%q", text, apps[0], appID)
	}
	return ""
}

// TestRunBroadcastRecipientQueryFailureFinalizesFailed covers requirements
// 13.9/13.13: when SelectAllUniqueLarkIDs fails, the worker finalizes the job as
// FAILED (never done), persists only the safe summary "获取收件人失败", sends to
// no one, and records the raw cause solely in the aggregation (never in the
// persisted summary). The failure is injected by dropping domain_user through a
// second pool so broadcast_job stays healthy and the failed status can persist.
//
// It runs on three App_ID fixtures: the package's appA beside appB, and the
// prefix pair "a" / "ab" with the broadcasting App on either side of it, so the
// aggregated error's App tag is judged where a substring search would accept
// the wrong App (multi-app-support-remediation 2.14).
func TestRunBroadcastRecipientQueryFailureFinalizesFailed(t *testing.T) {
	for _, c := range []struct {
		name, own, sibling string
	}{
		{name: "app-a beside app-b", own: appA, sibling: appB},
		{name: "a beside its extension ab", own: "a", sibling: "ab"},
		{name: "ab beside its one-byte prefix a", own: "ab", sibling: "a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sender := newCountingSender()
			var o *IO
			var fin *fakeFinalizer
			if c.own == appA && c.sibling == appB {
				o, fin = newBroadcastIO(t, sender)
			} else {
				o, fin = bstPairBroadcastIO(t, c.own, c.sibling, sender)
			}
			bstRecipientQueryFailureFinalizesFailed(t, o, sender, fin, c.own)
		})
	}
}

// bstRecipientQueryFailureFinalizesFailed is the body of
// TestRunBroadcastRecipientQueryFailureFinalizesFailed for one fixture, own
// being the broadcasting App.
func bstRecipientQueryFailureFinalizesFailed(t *testing.T, o *IO, sender *ctrlSender, fin *fakeFinalizer, own string) {
	t.Helper()
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-selfail"
	if created, _, err := o.db.CreateBroadcastJob(ctx, own, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob created=%v err=%v, want created=true nil", created, err)
	}

	dropDomainUserTable(t, o.cfg)

	// Precondition: the recipient query now errors on io's OWN pool. If this ever
	// returns nil the schema change was not visible and the assertions below
	// would be meaningless, so fail loudly right here.
	if _, err := o.db.SelectAllUniqueLarkIDs(ctx, own); err == nil {
		t.Fatalf("precondition: SelectAllUniqueLarkIDs must error after DROP TABLE domain_user")
	}

	// Run the worker synchronously: pending->running succeeds, the recipient
	// query errors, so finalize must land failed — never done.
	o.runBroadcast(runtimeOf(t, o, own), own, reqID, "msg")

	got, err := o.db.GetBroadcast(ctx, own, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusFailed {
		t.Fatalf("status = %q, want failed (a recipient-query failure must NEVER be done)", got.Status)
	}
	if got.AppID != own {
		t.Fatalf("result AppID = %q, want %q", got.AppID, own)
	}
	if got.Total != 0 {
		t.Fatalf("total = %d, want 0 (recipient count is unknown when the recipient query fails, P1-1)", got.Total)
	}
	if got.ErrorSummary != broadcastRecipientsFailedSummary {
		t.Fatalf("error_summary = %q, want the safe summary %q", got.ErrorSummary, broadcastRecipientsFailedSummary)
	}
	// The raw driver cause must never reach the persisted summary (nor a card).
	for _, leak := range []string{"no such table", "select users", "domain_user"} {
		if strings.Contains(got.ErrorSummary, leak) {
			t.Fatalf("error_summary leaked raw cause %q: %q", leak, got.ErrorSummary)
		}
	}
	if c := sender.count(); c != 0 {
		t.Fatalf("fan-out SendText calls = %d, want 0 (no send when the recipient query fails)", c)
	}
	// This worker DID win the terminal transition, so it owes exactly one terminal
	// notification and exactly one staging release (requirements 10.16, 10.18).
	if c := sender.adminCount(); c != 1 {
		t.Fatalf("terminal notifications = %d, want exactly 1", c)
	}
	assertOneRelease(t, fin, own, reqID, db.BroadcastStatusFailed)

	// The raw cause is aggregated (logs / aggregation) and surfaced by
	// StopBroadcasts via errors.Join — it carries both the request id and the
	// wrapped cause, exactly what must be kept OUT of the persisted summary.
	joined := o.StopBroadcasts()
	if joined == nil {
		t.Fatal("StopBroadcasts = nil, want the aggregated recipient-query cause")
	}
	if !strings.Contains(joined.Error(), "select users") || !strings.Contains(joined.Error(), reqID) {
		t.Fatalf("aggregated error %q, want it to include the raw cause and request id", joined.Error())
	}
	// The aggregated line is App-tagged, so an operator can tell whose broadcast
	// failed (requirement 14.11) — judged on the parsed `app` value.
	if msg := bstCheckAggregatedAttribution(joined.Error(), own); msg != "" {
		t.Fatal(msg)
	}
}

// TestBroadcastAggregatedErrorAttributionRuleSelfCheck is invariant RI7's
// self-check for F-037: constructed aggregated-error texts are fed to
// bstCheckAggregatedAttribution ITSELF, never to a copy of its rule.
//
// The decisive sample is the one the old judgement got wrong: a text tagged
// app=ab while the expected App is "a". strings.Contains(text, "app="+"a")
// holds for it — the old needle had no right delimiter — so the old judgement
// accepted another App's cause; the parsed judgement must reject it. Every
// rejected sample is paired with a defect-free twin that must be accepted, and
// the reverse direction, a second recorded cause on its own line, and a text
// with no tag at all complete the picture.
//
// The last two subtests are the other direction on REAL output: the worker's
// own aggregated error on the prefix pair, either way round, must be accepted.
// They repeat the two prefix-pair fixtures of
// TestRunBroadcastRecipientQueryFailureFinalizesFailed because 2.14's
// observation command, -run '^TestBroadcast', does not select that test
// (F-125).
//
// Validates: Requirements 2.14, 3.29
func TestBroadcastAggregatedErrorAttributionRuleSelfCheck(t *testing.T) {
	const cause = " req-selfail: select users: no such table: domain_user"
	tagged := func(id string) string { return config.App{ID: id, Name: "Pair " + id}.LogTag() + cause }

	for _, c := range []struct {
		name, text, want, twin string
		// oldAccepts is whether the pre-2.14 judgement,
		// strings.Contains(text, "app="+want), accepts the text.
		oldAccepts bool
	}{
		{
			name: "tagged app=ab while a is expected",
			text: tagged("ab"), want: "a", twin: tagged("a"), oldAccepts: true,
		},
		{
			name: "tagged app=a while ab is expected",
			text: tagged("a"), want: "ab", twin: tagged("ab"), oldAccepts: false,
		},
		{
			name: "a second cause tagged app=ab on its own line",
			text: tagged("a") + "\n" + tagged("ab"), want: "a", twin: tagged("a"), oldAccepts: true,
		},
		{
			name: "no app tag at all",
			text: strings.TrimPrefix(cause, " "), want: "a", twin: tagged("a"), oldAccepts: false,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := strings.Contains(c.text, "app="+c.want); got != c.oldAccepts {
				t.Fatalf("the pre-2.14 judgement accepts %q for %q: %v, want %v; the sample no longer "+
					"shows what it is listed for", c.text, c.want, got, c.oldAccepts)
			}
			if msg := bstCheckAggregatedAttribution(c.text, c.want); msg == "" {
				t.Errorf("bstCheckAggregatedAttribution accepted %q as App %q's cause", c.text, c.want)
			}
			if msg := bstCheckAggregatedAttribution(c.twin, c.want); msg != "" {
				t.Errorf("bstCheckAggregatedAttribution rejects the defect-free twin, so the sample does "+
					"not isolate its defect: %s", msg)
			}
		})
	}

	for _, c := range []struct{ own, sibling string }{{"a", "ab"}, {"ab", "a"}} {
		t.Run(fmt.Sprintf("the worker's aggregated error for %s beside %s is accepted", c.own, c.sibling),
			func(t *testing.T) {
				sender := newCountingSender()
				o, fin := bstPairBroadcastIO(t, c.own, c.sibling, sender)
				bstRecipientQueryFailureFinalizesFailed(t, o, sender, fin, c.own)
			})
	}
}

// TestFinalizeFailedNotDowngradedWhenGateClosed covers requirement 13.8: the
// done->interrupted downgrade is gated on desired=="done", so a FAILED outcome
// must remain failed even when the gate is already closed. If the condition were
// mistakenly widened to "gate closed alone", a recipient-query failure that
// happened to coincide with shutdown would be mislabeled interrupted and its
// safe summary lost.
func TestFinalizeFailedNotDowngradedWhenGateClosed(t *testing.T) {
	sender := newCountingSender()
	o, _ := newBroadcastIO(t, sender)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-failclosed"
	if created, _, err := o.db.CreateBroadcastJob(ctx, appA, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob: created=%v err=%v", created, err)
	}
	if ok, err := o.db.MarkBroadcastRunning(ctx, appA, reqID); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning: ok=%v err=%v", ok, err)
	}

	// Close the gate first, then finalize with a failed intent.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts: %v", err)
	}
	var term bcTerminal
	o.finalize(runtimeOf(t, o, appA), appA, reqID, db.BroadcastStatusFailed,
		0, 0, 0, broadcastRecipientsFailedSummary, nil, &term)

	got, err := o.db.GetBroadcast(ctx, appA, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusFailed {
		t.Fatalf("status = %q, want failed (failed must NOT be downgraded to interrupted)", got.Status)
	}
	if got.ErrorSummary != broadcastRecipientsFailedSummary {
		t.Fatalf("error_summary = %q, want %q", got.ErrorSummary, broadcastRecipientsFailedSummary)
	}
	// The conditional running->failed write matched exactly one row, so THIS
	// caller owns the terminal state (requirement 10.16's criterion).
	if term.status != db.BroadcastStatusFailed || !term.transitioned {
		t.Fatalf("term = %+v, want {status:failed, transitioned:true}", term)
	}
}

// TestFinalizeIllegalPendingToDoneLeavesPending covers requirement 13.12: even
// though finalize decides "done" under bcMu, the terminal write is conditional
// (FinishBroadcast ... WHERE status='running'), so an illegal pending->done jump
// (the job never acquired running ownership) matches zero rows and leaves the
// job pending. That 0-row outcome is also what makes the terminal notification
// "at most once per key": no transition, no notification.
func TestFinalizeIllegalPendingToDoneLeavesPending(t *testing.T) {
	sender := newCountingSender()
	o, _ := newBroadcastIO(t, sender)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-illegaljump"
	if created, _, err := o.db.CreateBroadcastJob(ctx, appA, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob: created=%v err=%v", created, err)
	}

	// Job is still pending (never marked running). finalize -> FinishBroadcast
	// must refuse the pending->done jump.
	var term bcTerminal
	o.finalize(runtimeOf(t, o, appA), appA, reqID, db.BroadcastStatusDone, 7, 7, 0, "", nil, &term)

	got, err := o.db.GetBroadcast(ctx, appA, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusPending {
		t.Fatalf("status = %q, want pending (illegal pending->done must not change state)", got.Status)
	}
	if got.Sent != 0 {
		t.Fatalf("sent = %d, want 0 (no terminal counts written on a refused transition)", got.Sent)
	}
	if term.transitioned {
		t.Fatalf("term.transitioned = true for a refused 0-row transition; it must claim no terminal state")
	}
	// A refused 0-row transition (ok=false, err=nil) records no aggregated error.
	if joined := o.StopBroadcasts(); joined != nil {
		t.Fatalf("StopBroadcasts = %v, want nil (a refused 0-row transition is not an error)", joined)
	}
}

// TestFinalizeIsAppScoped covers requirement 4.8 at the io layer: FinishBroadcast
// carries "AND app_id = ?", so finalizing (appB, reqID) can never land on appA's
// running job that happens to share the same request_id.
func TestFinalizeIsAppScoped(t *testing.T) {
	sender := newCountingSender()
	o, _ := newBroadcastIO(t, sender)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-shared-id"
	if created, _, err := o.db.CreateBroadcastJob(ctx, appA, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob(appA): created=%v err=%v", created, err)
	}
	if ok, err := o.db.MarkBroadcastRunning(ctx, appA, reqID); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning(appA): ok=%v err=%v", ok, err)
	}
	if created, _, err := o.db.CreateBroadcastJob(ctx, appB, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob(appB): created=%v err=%v", created, err)
	}

	// appB finalizes ITS job (still pending, so the write matches nothing). appA's
	// running job must be untouched either way.
	var term bcTerminal
	o.finalize(runtimeOf(t, o, appB), appB, reqID, db.BroadcastStatusDone, 1, 1, 0, "", nil, &term)

	gotA, err := o.db.GetBroadcast(ctx, appA, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast(appA): %v", err)
	}
	if gotA.Status != db.BroadcastStatusRunning {
		t.Fatalf("appA status = %q, want running (appB's finalize must not reach it)", gotA.Status)
	}
	if term.transitioned {
		t.Fatalf("appB's finalize claimed a transition on a pending job")
	}
}

// TestRunBroadcastEmptyUsersGateClosedInterrupted covers requirement 13.8's
// "empty user list + cancel -> decided by whoever gets bcMu first", Stop-first
// side. broadcast_test.go's TestRunBroadcastEmptyUsersDoneZero covers the
// finalize-first (done) side; this covers the complement. With an empty list
// there is no send to park on, so ordering is made deterministic by closing the
// gate BEFORE finalize runs: finalize reads bcClosed==true and downgrades the
// would-be "done" to interrupted.
func TestRunBroadcastEmptyUsersGateClosedInterrupted(t *testing.T) {
	sender := newCountingSender()
	o, fin := newBroadcastIO(t, sender)
	t.Cleanup(func() { _ = o.StopBroadcasts() })

	ctx := context.Background()
	const reqID = "req-emptyint"
	// No users seeded: SelectAllUniqueLarkIDs returns empty, not an error.
	if created, _, err := o.db.CreateBroadcastJob(ctx, appA, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob: created=%v err=%v", created, err)
	}

	// Close the gate first (models Stop winning the race to bcMu). StopBroadcasts
	// only sets bcClosed + cancels bcCtx here (bcWG is zero), so it returns at
	// once; runBroadcast below still runs to completion because it does not
	// consult the gate (only StartBroadcast does).
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts: %v", err)
	}
	o.runBroadcast(runtimeOf(t, o, appA), appA, reqID, "msg")

	got, err := o.db.GetBroadcast(ctx, appA, reqID)
	if err != nil {
		t.Fatalf("GetBroadcast: %v", err)
	}
	if got.Status != db.BroadcastStatusInterrupted {
		t.Fatalf("status = %q, want interrupted (empty list, gate closed before finalize)", got.Status)
	}
	if c := sender.count(); c != 0 {
		t.Fatalf("fan-out SendText calls = %d, want 0 for an empty user set", c)
	}
	// The interrupted notification is still attempted exactly once, and the
	// staging entry released exactly once.
	if c := sender.adminCount(); c != 1 {
		t.Fatalf("terminal notifications = %d, want exactly 1", c)
	}
	assertOneRelease(t, fin, appA, reqID, db.BroadcastStatusInterrupted)
}

// TestFailedReplayInProcessAndAfterRestartNoResend covers requirements
// 10.4/13.13: a persisted FAILED job replays to the SAME BroadcastResult
// (app_id + status + safe summary) both in-process and after a simulated restart,
// and neither replay resends. broadcast_test.go only covers the done in-process
// replay, so both the failed status and the after-restart path are new here.
//
// Every "the replay had no side effect" counter is read only AFTER the replaying
// IO's StopBroadcasts has drained bcWG (design.md §5 F-140, the same order F-138
// gave TestStartBroadcastIdempotentReplayNoResend). A worker wrongly launched by
// a replay of a terminal job sends nothing — its MarkBroadcastRunning matches no
// row — but it still releases the staging entry, in its deferred
// emitBroadcastTerminal, at an arbitrary moment after StartBroadcast returned:
// read before the drain, "zero releases" held for such a worker as well. Once
// bcWG.Wait() has returned, every worker the replay could have launched has
// exited, so the counters are final. The in-process half therefore also keeps
// io1's finalizer and requires its release count to be unchanged by the replay
// (the failed job is produced by a direct finalize call, which releases nothing).
func TestFailedReplayInProcessAndAfterRestartNoResend(t *testing.T) {
	db1, cfg := newTestDB(t)
	ctx := context.Background()

	io1 := newIOOn(t, cfg, db1)
	sender1 := newCountingSender()
	fin1 := wireBroadcast(t, io1, sender1)
	t.Cleanup(func() { _ = io1.StopBroadcasts() })

	const reqID = "req-failreplay"
	// Produce a persisted failed job through the real finalize path (cause=nil so
	// nothing is aggregated and FinishBroadcast lands failed + the safe summary).
	if created, _, err := io1.db.CreateBroadcastJob(ctx, appA, reqID, "msg"); err != nil || !created {
		t.Fatalf("CreateBroadcastJob: created=%v err=%v", created, err)
	}
	if ok, err := io1.db.MarkBroadcastRunning(ctx, appA, reqID); err != nil || !ok {
		t.Fatalf("MarkBroadcastRunning: ok=%v err=%v", ok, err)
	}
	var term bcTerminal
	io1.finalize(runtimeOf(t, io1, appA), appA, reqID, db.BroadcastStatusFailed,
		0, 0, 0, broadcastRecipientsFailedSummary, nil, &term)

	want := db.BroadcastResult{
		AppID:        appA,
		RequestID:    reqID,
		Status:       db.BroadcastStatusFailed,
		ErrorSummary: broadcastRecipientsFailedSummary,
	}

	// In-process replay: StartBroadcast for the failed request_id returns the
	// persisted result and launches no worker (no resend).
	releasesBefore := fin1.count()
	notificationsBefore := sender1.adminCount()
	inProc, err := io1.StartBroadcast(appA, reqID, "msg")
	if err != nil {
		t.Fatalf("in-process replay StartBroadcast: %v", err)
	}
	assertBroadcastResult(t, "in-process failed replay", inProc, want)

	// Simulate a restart: drain + close db1, then reopen a fresh DB + IO on the
	// SAME file. The persisted error_summary must make the receipt reproducible.
	// The drain comes first because it is also what makes the in-process
	// replay's side-effect counters final (F-140).
	if err := io1.StopBroadcasts(); err != nil {
		t.Fatalf("io1 StopBroadcasts: %v", err)
	}
	if c := sender1.count(); c != 0 {
		t.Fatalf("in-process replay fan-out SendText = %d, want 0 (no resend)", c)
	}
	if c := sender1.adminCount(); c != notificationsBefore {
		t.Fatalf("in-process replay notifications = %d, want unchanged %d (a replay starts no worker)", c, notificationsBefore)
	}
	if c := fin1.count(); c != releasesBefore {
		t.Fatalf("in-process replay staging releases = %d, want unchanged %d (no worker was started)", c, releasesBefore)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close db1: %v", err)
	}

	io2, sender2, fin2 := openIOOn(t, cfg)

	afterRestart, err := io2.StartBroadcast(appA, reqID, "msg")
	if err != nil {
		t.Fatalf("after-restart replay StartBroadcast: %v", err)
	}
	assertBroadcastResult(t, "after-restart failed replay", afterRestart, want)
	// Drain io2 before reading its side-effect counters (F-140); openIOOn's
	// cleanup repeats the call, which is then a no-op.
	if err := io2.StopBroadcasts(); err != nil {
		t.Fatalf("io2 StopBroadcasts: %v", err)
	}
	if c := sender2.count(); c != 0 {
		t.Fatalf("after-restart replay fan-out SendText = %d, want 0 (no resend)", c)
	}
	if c := sender2.adminCount(); c != 0 {
		t.Fatalf("after-restart replay notifications = %d, want 0 (a replay starts no worker)", c)
	}
	if c := fin2.count(); c != 0 {
		t.Fatalf("after-restart replay staging releases = %d, want 0 (no worker was started)", c)
	}

	// In-process and after-restart receipts must be byte-for-byte identical.
	if inProc != afterRestart {
		t.Fatalf("replay receipts differ: in-process=%+v after-restart=%+v", inProc, afterRestart)
	}
}

// TestDoneReplayAfterRestartNoResend covers requirement 13.13's after-restart
// half for a done job: a real broadcast is run to done, the DB is closed and
// reopened (restart), and replaying the same request_id returns identical counts
// and resends nothing. broadcast_test.go covers the in-process done replay; this
// proves the persisted terminal counts survive a restart.
//
// As in TestFailedReplayInProcessAndAfterRestartNoResend, io2's side-effect
// counters are read only after io2.StopBroadcasts has drained bcWG (design.md §5
// F-140): a worker wrongly launched by the replay would release the staging
// entry after StartBroadcast returned, so only a drained IO makes "zero
// releases, zero sends, zero notifications" a statement about every worker.
func TestDoneReplayAfterRestartNoResend(t *testing.T) {
	db1, cfg := newTestDB(t)

	io1 := newIOOn(t, cfg, db1)
	sender1 := newCountingSender()
	fin1 := wireBroadcast(t, io1, sender1)
	t.Cleanup(func() { _ = io1.StopBroadcasts() })

	users := seedUsers(t, io1, appA, 3)
	const reqID = "req-donereplay"
	if _, err := io1.StartBroadcast(appA, reqID, "hello"); err != nil {
		t.Fatalf("StartBroadcast: %v", err)
	}
	done := waitForBroadcastStatus(t, io1, appA, reqID, db.BroadcastStatusDone)
	if done.Sent != len(users) || done.Failed != 0 {
		t.Fatalf("done sent=%d failed=%d, want sent=%d failed=0", done.Sent, done.Failed, len(users))
	}

	// Simulate a restart: drain + close db1, reopen on the same file.
	if err := io1.StopBroadcasts(); err != nil {
		t.Fatalf("io1 StopBroadcasts: %v", err)
	}
	assertOneRelease(t, fin1, appA, reqID, db.BroadcastStatusDone)
	if err := db1.Close(); err != nil {
		t.Fatalf("close db1: %v", err)
	}

	io2, sender2, fin2 := openIOOn(t, cfg)

	replay, err := io2.StartBroadcast(appA, reqID, "hello")
	if err != nil {
		t.Fatalf("after-restart replay StartBroadcast: %v", err)
	}
	want := db.BroadcastResult{
		AppID:     appA,
		RequestID: reqID,
		Status:    db.BroadcastStatusDone,
		Total:     len(users),
		Sent:      len(users),
	}
	assertBroadcastResult(t, "after-restart done replay", replay, want)
	// The after-restart receipt must equal the original terminal result.
	if replay != done {
		t.Fatalf("after-restart replay=%+v, want identical to original done=%+v", replay, done)
	}
	// Drain io2 before reading its side-effect counters (F-140); openIOOn's
	// cleanup repeats the call, which is then a no-op.
	if err := io2.StopBroadcasts(); err != nil {
		t.Fatalf("io2 StopBroadcasts: %v", err)
	}
	if c := sender2.count(); c != 0 {
		t.Fatalf("after-restart replay fan-out SendText = %d, want 0 (no resend)", c)
	}
	if c := sender2.adminCount(); c != 0 {
		t.Fatalf("after-restart replay notifications = %d, want 0 (a replay starts no worker)", c)
	}
	if c := fin2.count(); c != 0 {
		t.Fatalf("after-restart replay staging releases = %d, want 0 (no worker was started)", c)
	}
}
