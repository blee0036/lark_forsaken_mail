// Command bot is the lark_forsaken_mail entry point: it loads configuration,
// migrates and wires the database, core IO, the multi-App Lark channel layer,
// and the SMTP server together in dependency order, then blocks until a
// shutdown trigger and tears everything down through a strict four-layer
// sequence.
//
// Startup order (requirements 9.5, 9.6, 9.14) — the numbering matches the
// design's startup table and the comments in run():
//
//	① config.Load                      ⑧ lark.NewManager + SetBroadcastFinalizer
//	② db.New (pool + WAL only)         ⑨ register EVERY App runtime
//	③ Migrate + report                 ⑩ mgr.StartAll (all WebSockets ready)
//	④ warn about Orphan_App_IDs        ⑪ smtp.New + Listen (bind)
//	⑤ recover interrupted broadcasts   ⑫ gate.Open (exactly once)
//	⑥ App_Registry + IO + Init         ⑬ per-App + global summary logs
//	⑦ lark.NewStartupGate (CLOSED)     ⑭ go smtpSrv.Serve
//
// Two orderings inside that list are load-bearing. Step ⑨ completes before step
// ⑩ opens the first WebSocket, so an inbound event can never find a missing
// Sender for a configured App (requirement 9.5). Step ⑫ happens only after ALL
// Apps are ready AND the SMTP port is bound, so until then every handler refuses
// work with a retryable error and a rollback can never have to undo an
// event-driven database write, a sent Lark message or a finished upload
// (requirements 9.14, 9.15).
//
// Every startup failure rolls back through the SAME graceful ordering and
// returns a non-zero exit code; it never calls log.Fatal (requirements 2.12,
// 2.14, 13.1, 13.11).
//
// Shutdown order (requirements 2.13, 9.9): (1) stop receiving on ALL Apps, then
// wait for ALL Apps' event counters, then close the Bot layer, (2) drain SMTP
// DATA + connection lifecycles (hard-close + cancel mail on timeout), then the
// queue of accepted mails still being delivered (cancel + drop on timeout), (3)
// drain broadcast workers, (4) close the database LAST. The DB is never closed
// until the event, DATA, connection, delivery and broadcast counts have all
// reached zero.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/lark"
	"lark-forsaken-mail/internal/smtp"
)

const (
	// smtpShutdownTimeout (T1) bounds how long graceful SMTP shutdown waits for
	// in-flight sessions to finish before the raw sockets are force-closed and
	// in-flight mail delivery is cancelled (design step ②). It is generous
	// enough for a normal DATA phase to complete yet short enough that a stuck
	// client cannot stall process exit.
	smtpShutdownTimeout = 30 * time.Second

	// uploadHTTPTimeout bounds a single HTML upload to an App's optional
	// Cloudflare Worker (requirement 11.4). Upload is best-effort, so a slow
	// endpoint must never pin a mail-delivery goroutine. It is main's policy, not
	// the Manager's, which is why Runtimes takes it as an argument.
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

	// ① Configuration. A parse error, any requirement 2 validation failure, a
	// duplicate (Lark_App_ID, platform) pair or an empty apps list all abort here
	// with no side effects to undo (requirements 2.12, 13.1, 13.11).
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// ② Database: open the connection pool and set WAL. This no longer migrates —
	// schema evolution is step ③'s explicit, reportable phase.
	database, err := db.New(cfg)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}

	// ③ Migration. Migrate returns its fatal error through a named return, so a
	// failure of the post-commit pragma restore also lands here and still aborts
	// startup (requirement 5.18); the next start then skips the migration because
	// user_version already meets the target.
	report, err := db.NewMigrator(database).Migrate(appCtx)
	if err != nil {
		_ = database.Close()
		return fmt.Errorf("migrate database: %w", err)
	}
	logMigrationReport(report)

	// ④ Orphan_App_IDs: App_IDs that own rows but are no longer configured. Their
	// data is kept and never reassigned — this only warns (requirement 5.15).
	if err := warnOrphanAppIDs(appCtx, cfg, database); err != nil {
		_ = database.Close()
		return fmt.Errorf("scan orphan app_ids: %w", err)
	}

	// ⑤ Move any broadcast job left pending/running by a previous crash to
	// interrupted, per App (requirement 10.8).
	recovery, err := database.RecoverInterruptedBroadcasts(appCtx)
	if err != nil {
		_ = database.Close()
		return fmt.Errorf("recover interrupted broadcasts: %w", err)
	}
	logBroadcastRecovery(cfg, recovery)

	// ⑥ Core IO: the App_Registry is created here and handed to the IO so main and
	// the core share ONE instance (the same one step ⑨ fills). SetContexts
	// establishes the context tree; Init loads the domain->owner routing map into
	// memory. An Init failure aborts startup WITHOUT ever listening on SMTP
	// (requirement 4.12).
	reg := appio.NewAppRegistry()
	core := appio.NewWithRegistry(cfg, database, reg)
	core.SetContexts(appCtx)
	if err := core.Init(appCtx); err != nil {
		_ = database.Close()
		return fmt.Errorf("initialize io: %w", err)
	}

	// ⑦ The process-level Startup_Gate, CLOSED. Every App's handlers observe it
	// from the moment their WebSocket opens, and it is opened exactly once in step
	// ⑫ (requirements 9.13, 9.14).
	gate := lark.NewStartupGate()

	// ⑧ Bot_Manager: builds one Bot per configured App in App_ID ascending order
	// with no component instance shared between two Apps, and dials NOTHING yet
	// (requirement 9.1). A construction failure means no App's WebSocket was
	// started at all (requirement 9.12).
	mgr, err := lark.NewManager(appCtx, cfg, core, gate)
	if err != nil {
		_ = core.StopBroadcasts()
		_ = database.Close()
		return fmt.Errorf("build lark manager: %w", err)
	}
	// The Manager owns the per-App pending-broadcast staging entries, so it is the
	// component that retires one when a broadcast worker finishes.
	core.SetBroadcastFinalizer(mgr)

	// ⑨ Register EVERY App's Sender (and its own Uploader, when that App
	// configured an upload endpoint) BEFORE any WebSocket opens. This loop is at
	// the call site rather than inside the Manager precisely so the "registry
	// complete first" ordering of requirement 9.5 is visible here.
	for _, rt := range mgr.Runtimes(uploadHTTPTimeout) {
		if err := reg.Register(rt); err != nil {
			// Nothing is receiving yet (no WebSocket exists), so the rollback only
			// has to release what construction allocated: the Manager's shared dedup
			// janitor and its error forwarders, then broadcasts, then the DB.
			stopBotLayer(mgr)
			_ = core.StopBroadcasts()
			_ = database.Close()
			return fmt.Errorf("register app runtime: %w", err)
		}
	}

	// ⑩ Start every App's WebSocket concurrently and wait for all of them to be
	// ready, each with its own 30s budget (requirements 2.8, 9.7). On failure the
	// Manager has ALREADY rolled the whole Bot layer back — including Apps that did
	// become ready — so repeating that here would be a double teardown; main only
	// finishes the rollback in graceful order and returns a non-zero exit
	// (requirements 9.7, 13.10).
	if err := mgr.StartAll(); err != nil {
		_ = core.StopBroadcasts()
		_ = database.Close()
		return fmt.Errorf("start lark manager: %w", err)
	}

	// ⑪ Only bind SMTP intake AFTER every App is ready (requirement 9.6).
	//
	// The SMTP server is intentionally network-exposed on port 25 without SMTP
	// AUTH: it accepts inbound mail routed to us by MX, so authentication does
	// not apply to this role. Abuse is bounded by the read/write timeouts,
	// MaxRecipients, MaxMessageBytes and the connection caps configured in
	// smtp.New, and by the recipient filter: a recipient whose domain nobody has
	// bound is refused with 550 at RCPT time, before any message data is read.
	smtpSrv := smtp.New(cfg)
	smtpSrv.SetRecipientFilter(core.AcceptsRecipient)
	if err := smtpSrv.Listen(); err != nil {
		// A bind failure (e.g. :25 in use / unprivileged) rolls back through the
		// SAME graceful ordering as a normal shutdown (requirements 9.6, 13.10).
		// The Startup_Gate never opened, so there is no event-driven work to undo.
		stopBotLayer(mgr)
		_ = core.StopBroadcasts()
		_ = database.Close()
		return fmt.Errorf("smtp listen: %w", err)
	}

	// ⑫ Both conditions are now true — all Apps ready AND the SMTP port bound — so
	// open the Startup_Gate. This is the ONLY call to Open in the process, and the
	// gate is one-way: refusing events during shutdown is each App's own admission
	// gate's job (requirements 9.14, 9.16).
	gate.Open()

	// ⑬ Startup summary: one line per App, then one global line.
	logAppSummaries(cfg)
	logGlobalSummary(cfg, smtpSrv.Addr())

	// ⑭ Delivery runs in a goroutine because Serve blocks until shutdown.
	go smtpSrv.Serve(core.HandleMail)

	// Wait for a shutdown trigger: an OS signal (SIGINT/SIGTERM), the FIRST fatal
	// WebSocket error from any App (the Manager fans all Apps into this one
	// channel and delivers only the first, requirement 9.8), or a fatal SMTP Serve
	// exit. Any of the three drives the same four-layer graceful shutdown.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	var runErr error
	select {
	case sig := <-sigCh:
		log.Printf("received signal %v; shutting down", sig)
	case err := <-mgr.Errors():
		runErr = fmt.Errorf("lark websocket fatal error: %w", err)
		log.Printf("%v; shutting down", runErr)
	case err := <-smtpSrv.Errors():
		runErr = fmt.Errorf("smtp server fatal error: %w", err)
		log.Printf("%v; shutting down", runErr)
	}

	gracefulShutdown(mgr, smtpSrv, core, database)
	log.Printf("shutdown complete")
	return runErr
}

// ---------------------------------------------------------------------------
// Startup logging helpers
// ---------------------------------------------------------------------------
//
// Every line these five functions emit is a sequence of whitespace-separated
// `key=value` fields, optionally preceded by prose. That shape is load-bearing:
// the tests judge these lines by parsing the fields and comparing VALUES for
// equality (testutil.ParseLogFields), never by substring search, because a valid
// App_ID may be a single byte and would therefore match inside domains, prose
// and other App_IDs (requirement 15.26). Two rules follow from it:
//
//   - a bare value never contains whitespace — a value that may (the App
//     `name` behind `app_name=`) is %q-delimited instead, and
//   - nothing is glued after the last value — punctuation that follows a bare
//     value becomes part of that value ("reason=x:" parses as "x:").
//
// The `app=` / `app_name=` prefix always comes from config.App.LogTag or
// config.Config.LogTag, so `grep 'app=team-a'` selects exactly that App's lines
// (requirements 14.1, 14.7, 14.8, 14.9), and credentials never appear in any
// form: the per-App summary states admin/upload configuration as a boolean flag
// only (requirement 14.4).

// logMigrationReport reports a SKIPPED schema migration (the database already
// meets or exceeds the target version): the Schema_Version it found and the
// target, and the duration in milliseconds, under the same key names as the
// Migrator's success line. No per-table counts, because no table was touched.
//
// A successful migration is reported by the Migrator itself (M19 in
// internal/db/migrate.go): one line carrying schema_version_from/_to, the
// rows_<table> count of each of the seven tables of requirement 5.4, the
// dropped_default_domain orphan count when non-zero, and duration_ms
// (requirements 5.8, 5.17, 14.6). Logging it here as well would report the same
// fact twice.
func logMigrationReport(report db.MigrationReport) {
	if report.Applied {
		// The applied line is M19's, emitted by the Migrator itself
		// (requirements 5.8, 14.6): exactly one success line, no duplicate here.
		return
	}
	log.Printf("migration skipped schema_version_from=%d schema_version_to=%d duration_ms=%d",
		report.FromVersion, report.ToVersion, report.Duration.Milliseconds())
}

// warnOrphanAppIDs warns about App_IDs that own rows in the database but are no
// longer present in the configuration. Their data is kept, never deleted and
// never reassigned; the returned error is only for a failed lookup.
//
// The Orphan set is the set difference database.AppIDsInUse(ctx) \ cfg.AppIDs(),
// compared by byte equality with no case folding and no Unicode normalization —
// the same rule App_IDs obey everywhere else (requirement 4.14), so "Team-A" and
// "team-a" are two different owners here as well. AppIDsInUse already returns
// ascending byte order, so one pass over it emits the warnings in App_ID order
// with no sorting of its own.
//
// A configuration without an App whose id is "default" makes Default_App_ID fall
// into this difference by construction, which is all requirement 5.15 asks for —
// no special case is needed for it.
//
// Nothing is written: this reads two counts and logs. An empty difference emits
// no line at all (requirement 5.10).
func warnOrphanAppIDs(ctx context.Context, cfg *config.Config, database *db.DB) error {
	inUse, err := database.AppIDsInUse(ctx)
	if err != nil {
		return err
	}

	configured := make(map[string]struct{}, len(cfg.Apps()))
	for _, appID := range cfg.AppIDs() {
		configured[appID] = struct{}{}
	}

	for _, appID := range inUse {
		if _, ok := configured[appID]; ok {
			continue
		}
		// domain_user is the row count requirement 5.10 asks for: it is what a
		// manual cleanup would have to release for the global domain uniqueness of
		// requirement 4.15.
		rows, err := database.CountDomainsByApp(ctx, appID)
		if err != nil {
			return fmt.Errorf("count domain rows of orphan app_id %q: %w", appID, err)
		}
		log.Printf("startup: WARNING: orphan app_id owns data but is not configured; "+
			"its data is kept, never deleted and never reassigned: %s domain_rows=%d reason=app_not_configured",
			cfg.LogTag(appID), rows)
	}
	return nil
}

// logBroadcastRecovery reports how many interrupted broadcast jobs each App had.
//
// One line per App that had any, in ascending App_ID byte order (requirement
// 10.8). RecoverInterruptedBroadcasts already sorts its result and omits Apps
// with a zero count, including Orphan_App_IDs whose jobs were recovered too, so
// this is a straight walk over it — a local copy is sorted only so the ordering
// of the log does not silently depend on the query's ORDER BY surviving.
func logBroadcastRecovery(cfg *config.Config, recovery []db.BroadcastRecovery) {
	ordered := make([]db.BroadcastRecovery, len(recovery))
	copy(ordered, recovery)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].AppID < ordered[j].AppID })

	for _, r := range ordered {
		log.Printf("%s recovered_interrupted=%d", cfg.LogTag(r.AppID), r.Count)
	}
}

// logAppSummaries emits the per-App startup summary.
//
// Exactly one line per App, in ascending App_ID byte order — the order
// cfg.Apps() already guarantees — carrying the App's identity plus its platform,
// Lark_App_ID, normalized mail_domain and post-fallback default_mail_domain
// (requirement 14.2).
//
// lark_app_id is printed because it is a public application identifier, not a
// credential. app_secret, verification_token, encrypt_key and upload_token never
// appear in any form, not even truncated: whether an admin and an upload endpoint
// are configured is stated as a boolean flag derived from HasAdmin/HasUpload
// (requirement 14.4).
func logAppSummaries(cfg *config.Config) {
	for _, app := range cfg.Apps() {
		log.Printf("app ready: %s platform=%s lark_app_id=%s mail_domain=%s default_mail_domain=%s admin_configured=%t upload_configured=%t",
			app.LogTag(), app.Platform, app.LarkAppID, app.MailDomain, app.DefaultMailDomain,
			app.HasAdmin(), app.HasUpload())
	}
}

// logGlobalSummary emits the single process-level startup summary line.
//
// Exactly one line carrying the App total, one `platform_<value>=<count>` field
// per platform value that actually occurs (in ascending platform order so two
// starts of the same configuration produce the same line), the SMTP listen
// address, the SMTP greeting host and where that host came from (requirement
// 14.3).
//
// greet_source is `global` when Global_Config supplied mail_domain and
// `app=<App_ID>` when it was omitted and the App with the smallest App_ID
// supplied it instead, which is the difference between requirements 1.4 and 1.10.
//
// The address is read back from the bound listener rather than reassembled from
// the configuration, so the line reports the port actually in use (it differs
// from the configured value only when port 0 asked the OS to pick one); the
// configured host:port is the fallback when there is no listener to ask.
func logGlobalSummary(cfg *config.Config, addr net.Addr) {
	platforms := make(map[string]int, 2)
	for _, app := range cfg.Apps() {
		platforms[app.Platform]++
	}
	names := make([]string, 0, len(platforms))
	for platform := range platforms {
		names = append(names, platform)
	}
	sort.Strings(names)

	listen := net.JoinHostPort(cfg.Mailin.Host, strconv.Itoa(cfg.Mailin.Port))
	if addr != nil {
		listen = addr.String()
	}

	greetSource := "global"
	if cfg.GreetDomainSource != "" {
		greetSource = "app=" + cfg.GreetDomainSource
	}

	var b strings.Builder
	fmt.Fprintf(&b, "startup complete: apps=%d", len(cfg.Apps()))
	for _, platform := range names {
		fmt.Fprintf(&b, " platform_%s=%d", platform, platforms[platform])
	}
	fmt.Fprintf(&b, " smtp=%s greet=%s greet_source=%s", listen, cfg.GreetDomain, greetSource)
	log.Print(b.String())
}

// gracefulShutdown runs the four-layer teardown in strict order so the database
// is closed only after every App's Lark event handler, every SMTP
// session/connection, and every broadcast worker has finished (requirements
// 2.13, 9.9). Teardown-step errors are logged, not fatal — the process exit code
// reflects the shutdown trigger.
//
// The ordering is multi-App in the strong sense: step ① stops receiving on ALL
// Apps before ANY App's event counter is awaited, and no later step begins until
// EVERY App's counter has reached zero (requirement 9.9). Every startup-failure
// rollback in run() walks this same sequence — through stopBotLayer and the same
// StopBroadcasts-then-Close tail — so a rollback can never close the database
// while a broadcast worker is still running, and none of those paths calls
// log.Fatal (requirement 13.10).
func gracefulShutdown(mgr *lark.Manager, smtpSrv *smtp.Server, core *appio.IO, database *db.DB) {
	// ① ALL Apps stop receiving, THEN all their event counters are awaited, THEN
	//    the shared Bot-layer resources are closed.
	stopBotLayer(mgr)

	// ② SMTP DATA + connection lifecycles drained (hard-close + CancelMail on
	//    timeout), then the delivery queue (CancelMail + drop on timeout).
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

// stopBotLayer performs shutdown step ①: close event admission and tear down the
// WebSocket for EVERY App first (never waiting for any single App's counter, so
// one slow handler cannot delay another App's stop), then wait until ALL Apps'
// event counters are zero, then release the Manager-owned shared resources — the
// dedup cache's janitor and the fatal-error forwarders (requirement 9.9).
//
// All three calls are idempotent, which is what lets the SMTP-bind-failure
// rollback and the graceful shutdown share this one sequence. It is NOT used on
// the StartAll-failure path: the Manager already ran exactly this rollback
// internally, and repeating it would double-tear-down.
func stopBotLayer(mgr *lark.Manager) {
	mgr.StopReceivingAll()
	mgr.WaitEventsZeroAll()
	mgr.Close()
}

// drainSMTP performs shutdown step ②: stop admitting new connections and DATA
// (CloseAdmission, which also flips shuttingDown so a resulting Serve exit is
// treated as expected), wait up to timeout for in-flight sessions to finish
// gracefully, and on timeout force-close the raw sockets (HardClose) and cancel
// in-flight mail delivery (CancelMail).
//
// Delivery runs after the 250, on the server's delivery workers, so the mails
// already accepted are drained next, within what is left of the same timeout:
// the queue is closed and the workers deliver what it holds. If the budget runs
// out (or the session phase already cancelled mail delivery), the rest of the
// queue is dropped, the deliveries in progress are cancelled, and one warning
// names how many accepted mails were dropped.
//
// It returns only once the DATA lifecycle, the connection lifecycle AND the
// delivery workers have all drained to zero, so no SMTP goroutine can touch the
// database after it returns.
func drainSMTP(smtpSrv *smtp.Server, core *appio.IO, timeout time.Duration) {
	smtpSrv.CloseAdmission()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cancelled := false
	if err := smtpSrv.Shutdown(ctx); err != nil {
		log.Printf("shutdown: smtp graceful shutdown did not finish within %s (%v); hard-closing connections", timeout, err)
		smtpSrv.HardClose()
		core.CancelMail()
		cancelled = true
	}

	smtpSrv.WaitZero()
	smtpSrv.WaitConnectionsZero()

	// No DATA can enqueue any more: close the queue and let the workers finish.
	smtpSrv.CloseDeliveries()
	if cancelled || !smtpSrv.WaitDeliveries(ctx) {
		smtpSrv.AbortDeliveries()
		core.CancelMail()
		smtpSrv.WaitDeliveries(context.Background())
		log.Printf("shutdown: WARNING: smtp delivery queue did not drain within %s; cancelled in-flight delivery and dropped %d accepted mail(s)",
			timeout, smtpSrv.DroppedDeliveries())
	}
}
