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

// This file is the orchestration slice of task 18.7: it exercises main's OWN
// teardown helpers (stopBot, drainSMTP, gracefulShutdown) with the real db / io
// / lark / smtp wiring — the parts that live above any single package and that
// the in-package lark suite (bot_lifecycle_test.go) cannot reach. It covers the
// two orchestration boundaries the task calls out:
//
//   - the SMTP-bind-failure rollback walks the SAME StopReceiving contract as a
//     normal shutdown, returns without log.Fatal, and closes the DB (req 2.5 /
//     2.14 / 15.5);
//   - gracefulShutdown closes the DB LAST — only after the broadcast task group
//     has drained — proven with a controllable blocking send (req 2.13 / 15.5).
//
// No live WebSocket is involved: lark.New builds the WS client but never dials,
// and these tests never call bot.Start.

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

// writeTestConfig writes a minimal valid config.json (with an optional extra
// JSON fragment appended after the required fields, e.g. a "mailin" block) and
// loads it. The data dir is a writable temp dir so db.New succeeds.
func writeTestConfig(t *testing.T, extra string) *config.Config {
	t.Helper()
	dataDir := filepath.ToSlash(t.TempDir())
	body := `{
	  "platform": "feishu",
	  "default_lang": "en",
	  "data_dir": "` + dataDir + `",
	  "mail_domain": "example.com",
	  "app_id": "a",
	  "app_secret": "b"` + extra + `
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

// buildStack wires the real db / io / bot exactly as main's startup does, up to
// (but not including) bot.Start. It registers cleanups that stop the bot's dedup
// janitor and close the DB (both idempotent) so a test that fails early does not
// leak resources.
func buildStack(t *testing.T, cfg *config.Config) (*db.DB, *appio.IO, *lark.Bot) {
	t.Helper()
	ctx := context.Background()

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	core := appio.New(cfg, database)
	core.SetContexts(ctx)
	if err := core.Init(ctx); err != nil {
		t.Fatalf("io.Init: %v", err)
	}
	bot := lark.New(ctx, cfg, core)
	core.SetSender(bot.Sender())

	t.Cleanup(func() {
		bot.Close()
		_ = database.Close()
	})
	return database, core, bot
}

// TestSMTPBindFailureRollbackContract mirrors main.run()'s SMTP-bind-failure
// branch: when smtp.Listen fails after the bot is already running, the process
// rolls back through the SAME graceful ordering — the shared stopBot contract
// (StopReceiving + WaitEventsZero + Close), then StopBroadcasts, then db.Close —
// and returns a non-zero exit WITHOUT log.Fatal (requirements 2.5, 2.14, 15.5).
// It occupies a port so the bind genuinely fails, then runs that exact rollback
// and asserts every step completes promptly and the DB ends closed.
func TestSMTPBindFailureRollbackContract(t *testing.T) {
	// Occupy a port so a subsequent bind to it fails.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	defer occupied.Close()
	port := occupied.Addr().(*net.TCPAddr).Port

	cfg := writeTestConfig(t, fmt.Sprintf(`, "mailin": {"host": "127.0.0.1", "port": %d}`, port))
	database, core, bot := buildStack(t, cfg)

	smtpSrv := smtp.New(cfg)
	if lerr := smtpSrv.Listen(); lerr == nil {
		t.Fatal("smtp.Listen on an occupied port returned nil, want a bind error")
	}

	// Exactly main's bind-failure rollback (never log.Fatal): the shared stopBot
	// contract, then broadcasts, then the DB. Run it under a timeout so a hang
	// (e.g. a missing/incorrect StopReceiving contract) fails loudly.
	done := make(chan struct{})
	go func() {
		stopBot(bot)
		_ = core.StopBroadcasts()
		_ = database.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("bind-failure rollback did not complete within timeout")
	}

	// The DB must be closed after the rollback.
	if _, err := database.SelectAllUniqueLarkIDs(context.Background()); err == nil {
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
	database, core, bot := buildStack(t, cfg)

	sender := &blockingSender{entered: make(chan struct{}), release: make(chan struct{})}
	core.SetSender(sender)

	// Seed one recipient so the worker reaches SendText and parks there.
	if err := database.InsertDomain(context.Background(), "d0.example.com", "ou_0"); err != nil {
		t.Fatalf("seed recipient: %v", err)
	}

	// The SMTP server is built but never Listen/Serve'd; gracefulShutdown's
	// drainSMTP still runs cleanly (Shutdown on an unserved server returns at
	// once), keeping the test focused on the broadcast-drain -> DB-close ordering.
	smtpSrv := smtp.New(cfg)

	if _, err := core.StartBroadcast("req-shutdown", "hello"); err != nil {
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
		gracefulShutdown(bot, smtpSrv, core, database)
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
	if _, err := database.SelectAllUniqueLarkIDs(context.Background()); err == nil {
		t.Fatal("database is still open after gracefulShutdown; want closed last")
	}
}
