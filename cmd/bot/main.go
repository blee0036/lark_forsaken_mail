// Command bot is the lark_forsaken_mail entry point: it loads configuration,
// wires the database, core IO, Lark channel layer, and SMTP server together in
// dependency order, then blocks until a shutdown trigger and tears everything
// down through a strict four-layer sequence.
//
// Startup order (requirement 2.2/2.4): config -> DB (+ interrupted-broadcast
// recovery) -> IO (contexts + domain map) -> Bot -> inject Sender/uploader
// BEFORE bot.Start -> bot.Start (wait for WebSocket ready) -> only then SMTP
// Listen + Serve. Every startup failure rolls back through the SAME graceful
// ordering and returns a non-zero exit code; it never calls log.Fatal
// (requirement 2.14).
//
// Shutdown order (requirement 2.13): (1) drain Lark events + stop the dedup
// janitor, (2) drain SMTP DATA + connection lifecycles (hard-close + cancel mail
// on timeout), (3) drain broadcast workers, (4) close the database LAST. The DB
// is never closed until the event, DATA, connection, and broadcast counts have
// all reached zero.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/lark"
	"lark-forsaken-mail/internal/smtp"
	"lark-forsaken-mail/internal/upload"
)

const (
	// smtpShutdownTimeout (T1) bounds how long graceful SMTP shutdown waits for
	// in-flight sessions to finish before the raw sockets are force-closed and
	// in-flight mail delivery is cancelled (design step ②). It is generous
	// enough for a normal DATA phase to complete yet short enough that a stuck
	// client cannot stall process exit.
	smtpShutdownTimeout = 30 * time.Second

	// uploadHTTPTimeout bounds a single HTML upload to the optional Cloudflare
	// Worker (requirement 12.1). Upload is best-effort, so a slow endpoint must
	// never pin a mail-delivery goroutine.
	uploadHTTPTimeout = 30 * time.Second
)

// main keeps deferred cleanup and the process exit code from mixing: os.Exit
// skips deferred calls, so all real work happens in run(), which returns an
// error, and only main translates that into an exit code.
func main() {
	if err := run(); err != nil {
		log.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

// run performs the full startup, blocks on a shutdown trigger, and runs the
// four-layer graceful shutdown. It returns nil when shutdown was requested by an
// OS signal (exit 0) and a non-nil error when startup failed or a fatal runtime
// error triggered shutdown (exit 1).
func run() error {
	configPath := flag.String("config", "config.json", "path to the JSON configuration file")
	flag.Parse()

	// appCtx is the root of the lifecycle context tree (design: appCtx ⊃ {wsCtx,
	// mailCtx, bcCtx}). Subsystems derive their contexts from it and are
	// cancelled in order during shutdown; appCancel is a final backstop so no
	// context is leaked on any return path.
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// Database: open with the per-connection-PRAGMA DSN, then move any broadcast
	// job left pending/running by a previous crash to interrupted (requirement
	// 11.10). A recovery failure aborts startup, closing the DB first.
	database, err := db.New(cfg)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	if err := database.RecoverInterruptedBroadcasts(appCtx); err != nil {
		_ = database.Close()
		return fmt.Errorf("recover interrupted broadcasts: %w", err)
	}

	// Core IO: establish the context tree, then load the domain->owner routing
	// map into memory (requirement 11.8). An Init failure aborts startup.
	core := appio.New(cfg, database)
	core.SetContexts(appCtx)
	if err := core.Init(appCtx); err != nil {
		_ = database.Close()
		return fmt.Errorf("initialize io: %w", err)
	}

	// Bot: constructs the HTTP API client + Sender and the WebSocket client, but
	// does NOT connect yet (Start does).
	bot := lark.New(appCtx, cfg, core)

	// Dependency-first injection (requirement 2.2): the Sender and the optional
	// HTML uploader MUST be injected BEFORE bot.Start opens event dispatch, so a
	// handler that fires the instant the WebSocket becomes ready never observes a
	// nil or half-initialized IO.
	core.SetSender(bot.Sender())
	if cfg.UploadURL != "" {
		uploader := upload.New(cfg, uploadHTTPTimeout)
		core.UploadHTMLFunc = uploader.UploadHTML
	}

	// bot.Start blocks until the WebSocket is ready, a fatal error occurs, or the
	// startup timeout elapses. On failure, failStartup has ALREADY run the bot
	// teardown (StopReceiving + WaitEventsZero + stop dedup janitor), so we must
	// NOT repeat it here (that would be the "Stop has two meanings" bug). We only
	// finish the rollback in graceful order — broadcasts, then DB — and return a
	// non-zero exit (never log.Fatal, requirement 2.14).
	if err := bot.Start(); err != nil {
		_ = core.StopBroadcasts()
		_ = database.Close()
		return fmt.Errorf("start lark bot: %w", err)
	}

	// Only start SMTP intake AFTER the WebSocket is ready (requirement 2.4).
	smtpSrv := smtp.New(cfg)
	if err := smtpSrv.Listen(); err != nil {
		// A bind failure (e.g. :25 in use / unprivileged) rolls back through the
		// SAME graceful ordering as a normal shutdown (requirement 2.14): full
		// bot teardown, then broadcasts, then DB.
		stopBot(bot)
		_ = core.StopBroadcasts()
		_ = database.Close()
		return fmt.Errorf("smtp listen: %w", err)
	}

	// The SMTP server is intentionally network-exposed on port 25 without SMTP
	// AUTH: it accepts inbound mail routed to us by MX, so authentication does
	// not apply to this role. Abuse is bounded by the read/write timeouts,
	// MaxRecipients, and MaxMessageBytes configured in smtp.New. Delivery runs in
	// a goroutine because Serve blocks until shutdown.
	go smtpSrv.Serve(core.HandleMail)

	log.Printf("started: platform=%s mail_domain=%s default_mail_domain=%s smtp=%v upload=%t",
		cfg.Platform, cfg.MailDomain, cfg.DefaultMailDomain, smtpSrv.Addr(), cfg.UploadURL != "")

	// Wait for a shutdown trigger: an OS signal (SIGINT/SIGTERM), a fatal Lark
	// WebSocket error, or a fatal SMTP Serve exit. Any of the three drives the
	// same four-layer graceful shutdown.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	var runErr error
	select {
	case sig := <-sigCh:
		log.Printf("received signal %v; shutting down", sig)
	case err := <-bot.Errors():
		runErr = fmt.Errorf("lark websocket fatal error: %w", err)
		log.Printf("%v; shutting down", runErr)
	case err := <-smtpSrv.Errors():
		runErr = fmt.Errorf("smtp server fatal error: %w", err)
		log.Printf("%v; shutting down", runErr)
	}

	gracefulShutdown(bot, smtpSrv, core, database)
	log.Printf("shutdown complete")
	return runErr
}

// gracefulShutdown runs the four-layer teardown in strict order so the database
// is closed only after every Lark event handler, SMTP session/connection, and
// broadcast worker has finished (requirement 2.13). Teardown-step errors are
// logged, not fatal — the process exit code reflects the shutdown trigger.
func gracefulShutdown(bot *lark.Bot, smtpSrv *smtp.Server, core *appio.IO, database *db.DB) {
	// ① Lark event lifecycle drained; then stop the dedup janitor.
	stopBot(bot)

	// ② SMTP DATA + connection lifecycles drained (hard-close + CancelMail on
	//    timeout).
	drainSMTP(smtpSrv, core, smtpShutdownTimeout)

	// ③ Broadcast workers drained; aggregated finalize errors are logged.
	if err := core.StopBroadcasts(); err != nil {
		log.Printf("shutdown: broadcast workers reported errors: %v", err)
	}

	// ④ Database closed LAST (WAL checkpoint + connection-pool close).
	if err := database.Close(); err != nil {
		log.Printf("shutdown: closing database: %v", err)
	}
}

// stopBot performs shutdown step ①: close event admission and tear down the
// WebSocket (StopReceiving), drain in-flight event handlers (WaitEventsZero),
// then stop the dedup janitor (Close). It is reused verbatim by the
// SMTP-bind-failure rollback so both paths use the one StopReceiving contract.
//
// It is NOT used on the bot.Start-failure path: failStartup already runs this
// exact sequence internally, and repeating it would double-tear-down.
func stopBot(bot *lark.Bot) {
	bot.StopReceiving()
	bot.WaitEventsZero()
	bot.Close()
}

// drainSMTP performs shutdown step ②: stop admitting new connections and DATA
// (CloseAdmission, which also flips shuttingDown so a resulting Serve exit is
// treated as expected), wait up to timeout for in-flight sessions to finish
// gracefully, and on timeout force-close the raw sockets (HardClose) and cancel
// in-flight mail delivery (CancelMail). It returns only once BOTH the DATA
// lifecycle and the connection lifecycle have drained to zero, so no SMTP
// goroutine can touch the database after it returns.
func drainSMTP(smtpSrv *smtp.Server, core *appio.IO, timeout time.Duration) {
	smtpSrv.CloseAdmission()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := smtpSrv.Shutdown(ctx); err != nil {
		log.Printf("shutdown: smtp graceful shutdown did not finish within %s (%v); hard-closing connections", timeout, err)
		smtpSrv.HardClose()
		core.CancelMail()
	}

	smtpSrv.WaitZero()
	smtpSrv.WaitConnectionsZero()
}
