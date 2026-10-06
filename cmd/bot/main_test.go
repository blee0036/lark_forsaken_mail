package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/lark"
	"lark-forsaken-mail/internal/smtp"
)

// This file is the orchestration slice of task 18.7 / 17.4: it exercises main's
// OWN teardown helpers (stopBotLayer, drainSMTP, gracefulShutdown) with the real
// db / io / lark / smtp wiring — the parts that live above any single package and
// that the in-package lark suite (bot_lifecycle_test.go, manager_test.go) cannot
// reach. It covers the two orchestration boundaries the task calls out:
//
//   - the SMTP-bind-failure rollback walks the SAME StopReceiving contract as a
//     normal shutdown — now the MULTI-APP contract of stopBotLayer
//     (StopReceivingAll -> WaitEventsZeroAll -> Close) — returns without
//     log.Fatal, and closes the DB (requirements 2.5 / 2.14 / 15.5);
//   - gracefulShutdown closes the DB LAST — only after the broadcast task group
//     has drained — proven with a controllable blocking send (requirements 2.13 /
//     15.5).
//
// No live WebSocket is involved: lark.NewManager builds one WS client per App but
// never dials (newBot connects nothing), and these tests never call
// mgr.StartAll.

// blockingSender is a Sender whose SendText signals it has been entered (once)
// and then blocks until released, letting a test park the broadcast worker
// mid-send and drive the StopBroadcasts-vs-finalize ordering deterministically
// with channels rather than sleeps.
type blockingSender struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *blockingSender) SendText(_ context.Context, _, _ string) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return nil
}
func (s *blockingSender) SendCard(context.Context, string, string) error         { return nil }
func (s *blockingSender) SendFile(context.Context, string, string, []byte) error { return nil }

// The two App_IDs of the test configuration. Two Apps rather than one is what
// makes stopBotLayer's "ALL Apps stop receiving, THEN all counters are awaited"
// contract (requirement 9.9) actually exercised by these orchestration tests.
const (
	testAppA = "app-a"
	testAppB = "app-b"
)

// writeTestConfig writes a minimal valid multi-App config.json (with an optional
// extra top-level JSON fragment appended after the apps array, e.g. a "mailin"
// block) and loads it. The data dir is a writable temp dir so db.New succeeds.
func writeTestConfig(t *testing.T, extra string) *config.Config {
	t.Helper()
	dataDir := filepath.ToSlash(t.TempDir())
	body := `{
	  "default_lang": "en",
	  "data_dir": "` + dataDir + `",
	  "mail_domain": "greet.example.com",
	  "apps": [
	    {
	      "id": "` + testAppA + `",
	      "platform": "` + config.PlatformFeishu + `",
	      "mail_domain": "a.example.com",
	      "app_id": "lark-app-a",
	      "app_secret": "secret-a"
	    },
	    {
	      "id": "` + testAppB + `",
	      "platform": "` + config.PlatformLark + `",
	      "mail_domain": "b.example.com",
	      "app_id": "lark-app-b",
	      "app_secret": "secret-b"
	    }
	  ]` + extra + `
	}`
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

// buildStack wires the real db / io / lark layers exactly as main's startup steps
// ②, ③ and ⑥–⑨ do, and stops right before mgr.StartAll — so no WebSocket is ever
// dialed: db.New -> Migrate -> ONE App_Registry shared with the IO ->
// SetContexts -> Init -> StartupGate (CLOSED) -> NewManager ->
// SetBroadcastFinalizer -> register EVERY App's runtime.
//
// sender, when non-nil, replaces every App's own Sender in the runtimes BEFORE
// they are registered. That is the multi-App successor of the old
// core.SetSender: the registry stays the single Sender resolution point, so a
// broadcast worker still resolves its Sender exactly the way it does in
// production (requirements 8.3, 10.5).
//
// It registers cleanups that tear the Bot layer down and close the DB (both
// idempotent) so a test that fails early does not leak the Manager's dedup
// janitor, its error forwarders, or the DB pool.
func buildStack(t *testing.T, cfg *config.Config, sender appio.Sender) (*db.DB, *appio.IO, *lark.Manager) {
	t.Helper()
	ctx := context.Background()

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	// db.New only opens the pool and sets WAL; the schema is the migrator's job
	// (startup step ③), and io.Init below reads domain_user, so it must run here.
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("migrate: %v", err)
	}

	// ⑥ The App_Registry is created here and handed to the IO, so main's side and
	// the core share ONE instance — the same one the registration loop fills.
	reg := appio.NewAppRegistry()
	core := appio.NewWithRegistry(cfg, database, reg)
	core.SetContexts(ctx)
	if err := core.Init(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("io.Init: %v", err)
	}

	// ⑦ + ⑧ process-level Startup_Gate (closed) and the Bot_Manager, which dials
	// nothing.
	gate := lark.NewStartupGate()
	mgr, err := lark.NewManager(ctx, cfg, core, gate)
	if err != nil {
		_ = database.Close()
		t.Fatalf("lark.NewManager: %v", err)
	}
	core.SetBroadcastFinalizer(mgr)

	// ⑨ Register EVERY App's runtime before anything could receive.
	for _, rt := range mgr.Runtimes(uploadHTTPTimeout) {
		if sender != nil {
			rt.Sender = sender
		}
		if err := reg.Register(rt); err != nil {
			t.Fatalf("register app runtime %q: %v", rt.App.ID, err)
		}
	}

	t.Cleanup(func() {
		stopBotLayer(mgr)
		_ = database.Close()
	})
	return database, core, mgr
}

// TestSMTPBindFailureRollbackContract mirrors main.run()'s SMTP-bind-failure
// branch: when smtp.Listen fails after every App's Bot already exists, the
// process rolls back through the SAME graceful ordering — the shared
// stopBotLayer contract (StopReceivingAll + WaitEventsZeroAll + Close), then
// StopBroadcasts, then db.Close — and returns a non-zero exit WITHOUT log.Fatal
// (requirements 2.5, 2.14, 15.5). It occupies a port so the bind genuinely
// fails, then runs that exact rollback and asserts every step completes promptly
// and the DB ends closed.
func TestSMTPBindFailureRollbackContract(t *testing.T) {
	// Occupy a port so a subsequent bind to it fails.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	defer occupied.Close()
	port := occupied.Addr().(*net.TCPAddr).Port

	cfg := writeTestConfig(t, fmt.Sprintf(`,
	  "mailin": {"host": "127.0.0.1", "port": %d}`, port))
	database, core, mgr := buildStack(t, cfg, nil)

	smtpSrv := smtp.New(cfg)
	if lerr := smtpSrv.Listen(); lerr == nil {
		t.Fatal("smtp.Listen on an occupied port returned nil, want a bind error")
	}

	// Exactly main's bind-failure rollback (never log.Fatal): the shared
	// stopBotLayer contract over ALL Apps, then broadcasts, then the DB. Run it
	// under a timeout so a hang (e.g. a missing/incorrect StopReceivingAll
	// contract, or a counter awaited before every App stopped) fails loudly.
	done := make(chan struct{})
	go func() {
		stopBotLayer(mgr)
		_ = core.StopBroadcasts()
		_ = database.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("bind-failure rollback did not complete within timeout")
	}

	// The DB must be closed after the rollback — checked through an App-scoped
	// query, since every read is keyed by App_ID now.
	if _, err := database.SelectAllUniqueLarkIDs(context.Background(), testAppA); err == nil {
		t.Fatal("database is still open after the bind-failure rollback; want closed")
	}
}

// TestGracefulShutdownClosesDBLastAfterBroadcastDrain drives main.gracefulShutdown
// with a controllable blocking broadcast worker to prove the four-layer ordering:
// the DB is closed only AFTER the broadcast task group has drained (design steps
// ③ -> ④, requirement 2.13 / 15.5). The worker is parked mid-send, so
// gracefulShutdown must block rather than close the DB until the send is
// released, after which it completes and leaves the DB closed.
func TestGracefulShutdownClosesDBLastAfterBroadcastDrain(t *testing.T) {
	cfg := writeTestConfig(t, "")
	sender := &blockingSender{entered: make(chan struct{}), release: make(chan struct{})}
	// Every App's registered Sender is the blocking one, so the broadcast below
	// resolves it out of the registry the same way production does.
	database, core, mgr := buildStack(t, cfg, sender)

	// Seed one recipient OF app-a so its worker reaches SendText and parks there.
	if err := database.InsertDomain(context.Background(), "d0.example.com", testAppA, "ou_0"); err != nil {
		t.Fatalf("seed recipient: %v", err)
	}

	// The SMTP server is built but never Listen/Serve'd; gracefulShutdown's
	// drainSMTP still runs cleanly (Shutdown on an unserved server returns at
	// once), keeping the test focused on the broadcast-drain -> DB-close ordering.
	smtpSrv := smtp.New(cfg)

	if _, err := core.StartBroadcast(testAppA, "req-shutdown", "hello"); err != nil {
		t.Fatalf("StartBroadcast: %v", err)
	}
	// Wait until the worker is parked inside SendText (deterministic barrier).
	select {
	case <-sender.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("broadcast worker never reached SendText")
	}

	shutdownDone := make(chan struct{})
	go func() {
		gracefulShutdown(mgr, smtpSrv, core, database)
		close(shutdownDone)
	}()

	// While the broadcast worker is parked, gracefulShutdown must NOT return: the
	// DB is closed last, so it cannot have been closed yet.
	select {
	case <-shutdownDone:
		t.Fatal("gracefulShutdown returned before the broadcast worker drained")
	case <-time.After(100 * time.Millisecond):
	}

	// Release the send; the worker finalizes, StopBroadcasts returns, and only
	// then does gracefulShutdown close the DB.
	close(sender.release)
	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("gracefulShutdown did not complete after the broadcast drained")
	}

	// The DB must be closed after gracefulShutdown returns.
	if _, err := database.SelectAllUniqueLarkIDs(context.Background(), testAppA); err == nil {
		t.Fatal("database is still open after gracefulShutdown; want closed last")
	}
}
