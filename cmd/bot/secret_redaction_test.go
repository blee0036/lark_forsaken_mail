package main

// secret_redaction_test.go owns task 17.7: Property 20, "凭据不外泄". It is the
// only test in the project that judges ALL FOUR observation surfaces of one
// running system at once, which is why it lives in cmd/bot: the whole stack —
// config.Load, the migrator, the App_Registry, the per-App Senders and the real
// per-App HTML Uploader — is only assembled here.
//
// One sample builds a complete two-App deployment whose eight credentials
// (app_secret / verification_token / encrypt_key / upload_token, per App) are
// drawn from testutil.GenSecret, replays a generated operation sequence of
// length 1..40 against it, and then searches four surfaces for any run of
// testutil.SecretWindowLen consecutive credential characters:
//
//  1. everything the standard logger captured — config.Load's requirement 3.6
//     deprecation warnings, the startup summaries, the migration report, and the
//     logs of every operation, including the forced failure branches;
//  2. every error text and every value handed back to a caller;
//  3. every payload handed to a Sender — the card JSON, the degraded plain text
//     and the attachment file names/bytes;
//  4. a full dump of all seven tables (structure, columns and every row).
//
// The texts of the forced migration rollbacks (below) sit inside surfaces 1 and
// 2 already; they are searched once more on their own, so a hit there names the
// rollback path.
//
// The window search is sound because GenSecret draws each credential from its
// own pairwise-disjoint alphabet: two credentials of one sample share no
// character at all, so an 8-byte window can never match by coincidence and every
// hit is a real leak (requirement 14.4).
//
// Surfaces 2 and 3 carry JSON — the json.Marshal(App) renderings among the
// values returned to callers, the card JSON among the Sender payloads — and
// encoding/json escapes '<', '>' and '&', three characters of GenSecret's pool.
// A leaked window containing one of them never occurs verbatim in those bytes,
// so both surfaces are judged with testutil.AssertNoSecretSubstringJSON, which
// also searches the strings decoded out of every JSON value embedded in the
// surface (multi-app-support-remediation 2.23; F-083 for the embedded values).
//
// The second half of the requirement — that "is this credential configured?" is
// answerable without printing anything derived from the value — is asserted
// positively: config.App.String() and config.App.MarshalJSON() must render each
// of the four fields as the single fixed mask (p20CredentialMask), and the
// per-App startup summary must state admin_configured / upload_configured as
// plain booleans.
//
// Forced failure branches are what makes the property interesting: an error path
// is exactly where a value tends to be interpolated into a message "for
// debugging". The Source_Spec generator names five of them, and each one is
// driven here and counted — p20Coverage.check fails the run unless every one of
// them fired at least once:
//
//  1. upload failure — deliver-mail sends the HTML through the REAL
//     internal/upload client to an endpoint that answers 500, so the Bearer
//     token genuinely travels over the wire while the resulting error text is
//     scanned;
//  2. send failure — p20Sender refuses every other send;
//  3. DB failure — the database layer refusing an operation on its way to a
//     caller: a cross-App domain conflict (bind-conflict) and a broadcast job
//     that does not exist (broadcast-get-missing);
//  4. migration rollback — migrate-rollback runs the real migrator against a
//     legacy database it must refuse (testutil.V1UnmigratableFixture), with the
//     sample's eight credentials in its configuration AND planted in the legacy
//     rows, and the resulting *db.MigrationError, every error it wraps and the
//     rollback log line join the searched surfaces;
//  5. configuration fallback warning — App A inherits all of its credentials
//     from the deprecated top-level fields, in every sample.
//
// Further caller-visible failures come on top: a malformed domain, a malformed
// block target, an unknown-App broadcast, an invalid language source.
//
// The migration rollback is the real one, not the injected one of
// internal/db/migrate_rollback_test.go: that wrapping driver is test code of
// package db and cannot be reached from here without a production API change
// (see internal/testutil/gen_v1secrets.go). Both routes end in the same
// production function, internal/db's migrationFailure, the only producer of the
// rollback log line and of the *MigrationError.
//
// The credentials never reach the failure output either: p20Sample.String()
// renders them masked, so a shrunk gopter counterexample cannot print them.
//
// Every package-level identifier is prefixed p20 so this file can live beside
// the other cmd/bot test files in package main.
//
// Validates: Requirements 3.6, 11.6, 14.4

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/lark"
	"lark-forsaken-mail/internal/smtp"
	"lark-forsaken-mail/internal/testutil"
)

const (
	// p20AppA inherits its four credentials from the deprecated top-level
	// Global_Config, which is what reaches requirement 3.6's fallback warnings:
	// those lines must name the inherited FIELDS and never their values.
	p20AppA = "p20-a"
	// p20AppB declares its own four credentials inside its apps[] entry, so each
	// sample carries two independent credential sets.
	p20AppB = "p20-b"
	// p20MissingApp is registered nowhere: operations issued for it take the
	// "no runtime for this App_ID" failure branch.
	p20MissingApp = "p20-nobody"

	p20UserA = "ou_p20_user_a"
	p20UserB = "ou_p20_user_b"
	// p20Ghost owns nothing when the sample starts. A default-domain bind for it
	// is NOT a failure: db.BindDefaultDomainTx inserts the domain_user parent row
	// itself before the default_domain row, so the composite foreign key is
	// satisfied and the ghost simply gets its first domain (F-103).
	p20Ghost = "ou_p20_ghost"

	// p20SharedDomain is seeded to (p20AppA, p20UserA) before the IO loads its
	// routing map, so it is both the mail-delivery target and the cross-App
	// conflict target.
	p20SharedDomain = "shared.p20.test"

	// p20MinSuccessfulTests is the project-wide property sample count.
	p20MinSuccessfulTests = 100
	// p20MaxOps is the upper bound of the generated operation sequence length.
	p20MaxOps = 40
)

// p20Creds is one App's four credential values.
type p20Creds struct {
	appSecret         string
	verificationToken string
	encryptKey        string
	uploadToken       string
}

// all lists the four values in the order the configuration writes them.
func (c p20Creds) all() []string {
	return []string{c.appSecret, c.verificationToken, c.encryptKey, c.uploadToken}
}

// p20Sample is one generated input: two credential sets plus the operation
// sequence to replay.
type p20Sample struct {
	A   p20Creds
	B   p20Creds
	Ops []int
}

// secrets lists all eight credential values of the sample.
func (s p20Sample) secrets() []string {
	return append(s.A.all(), s.B.all()...)
}

// String keeps the sample printable without defeating the property it belongs
// to: gopter prints the failing input, so rendering the credentials here would
// leak them into the test output of a run that is failing for some unrelated
// reason. Only the lengths, the fixed mask and the operation names are shown.
func (s p20Sample) String() string {
	var b strings.Builder
	b.WriteString("p20Sample{creds:<redacted>")
	fmt.Fprintf(&b, " lens:%v", p20Lengths(s.secrets()))
	b.WriteString(" ops:[")
	for i, code := range s.Ops {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(p20Ops[code%len(p20Ops)].name)
	}
	b.WriteString("]}")
	return b.String()
}

// p20Lengths reports the credential lengths, which is the only property of the
// values a failure message may safely carry.
func p20Lengths(secrets []string) []int {
	out := make([]int, len(secrets))
	for i, secret := range secrets {
		out[i] = len(secret)
	}
	return out
}

// p20GenSample draws eight credentials from testutil.GenSecret and an operation
// sequence of length 1..p20MaxOps. It is a single hand-written generator rather
// than a composition of gopter combinators because the eight secrets must come
// from CONSECUTIVE GenSecret draws: the generator hands out pairwise-disjoint
// alphabets round-robin, and only consecutive draws are guaranteed disjoint,
// which is the precondition of the 8-byte window search.
func p20GenSample() gopter.Gen {
	secretGen := testutil.GenSecret()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		values := make([]string, 8)
		for i := range values {
			values[i] = p20DrawSecret(secretGen, params)
		}
		sample := p20Sample{
			A: p20Creds{values[0], values[1], values[2], values[3]},
			B: p20Creds{values[4], values[5], values[6], values[7]},
		}
		n := 1 + params.Rng.Intn(p20MaxOps)
		sample.Ops = make([]int, n)
		for i := range sample.Ops {
			sample.Ops[i] = params.Rng.Intn(len(p20Ops))
		}
		return gopter.NewGenResult(sample, gopter.NoShrinker)
	}
}

// p20DrawSecret retrieves one credential from a GenSecret generator. GenSecret
// never sieves and never yields an empty string, so the fallback is unreachable;
// it exists so a future change cannot silently inject an empty "credential",
// which every output trivially contains and which would make the property pass
// for the wrong reason.
func p20DrawSecret(g gopter.Gen, params *gopter.GenParameters) string {
	value, ok := g(params).Retrieve()
	if !ok {
		return ""
	}
	secret, ok := value.(string)
	if !ok {
		return ""
	}
	return secret
}

// ---------------------------------------------------------------------------
// Observation sinks: the Sender payloads and the caller-visible texts
// ---------------------------------------------------------------------------

// errP20SendRefused is the platform-side rejection that drives the send-failure
// branches (a degraded delivery, a partially failed broadcast). Its text shares
// no 8-byte window with any generated credential, so it can never be mistaken
// for a leak.
var errP20SendRefused = errors.New("p20 fake platform refused the message")

// p20Sink collects two of the four surfaces: everything handed to a Sender
// (surface 3) and every value or error handed back to a caller (surface 2).
//
// It is mutex-guarded because broadcast workers run on their own goroutines
// while the main test goroutine keeps issuing operations.
type p20Sink struct {
	mu    sync.Mutex
	sends []string
	notes []string
	// sendSeq alternates the forced send failure, so one sample reaches both the
	// success and the refusal branch of every send path.
	sendSeq int

	// byKind counts the payloads per kind and errs counts the non-nil errors
	// handed back to callers. They feed the coverage check, which is what keeps a
	// passing run from being vacuous: a sample whose surfaces are empty proves
	// nothing about redaction.
	byKind map[string]int
	errs   int
	// refused counts the sends the fake platform refused (forced failure branch
	// "send failure") and dbErrs the errors among errs that are a refusal from
	// the database layer (forced failure branch "DB failure", see
	// p20IsDBFailure).
	refused int
	dbErrs  int
}

// addSend records one outbound payload together with the App and recipient it
// was addressed to, and reports whether this send must fail.
func (s *p20Sink) addSend(kind, appID, openID, payload string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sends = append(s.sends, fmt.Sprintf("%s app=%s open_id=%s payload=%s", kind, appID, openID, payload))
	if s.byKind == nil {
		s.byKind = make(map[string]int, 3)
	}
	s.byKind[kind]++
	s.sendSeq++
	refuse := s.sendSeq%2 == 0
	if refuse {
		s.refused++
	}
	return refuse
}

// note records one caller-visible outcome: the returned values AND the error
// text, since both travel back to the channel layer and from there to a user.
//
// Any non-nil error among the arguments is counted, which is how the coverage
// check knows the forced failure branches were actually reached rather than
// merely present in the operation table.
func (s *p20Sink) note(format string, args ...interface{}) {
	line := fmt.Sprintf(format, args...)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notes = append(s.notes, line)
	for _, arg := range args {
		if err, ok := arg.(error); ok && err != nil {
			s.errs++
			if p20IsDBFailure(err) {
				s.dbErrs++
			}
		}
	}
}

// p20IsDBFailure reports whether err is the database layer refusing an
// operation: a domain bound to another User_Key, or a broadcast job that does
// not exist. Both are decided by what the database holds, and both travel up to
// the channel layer, which is what makes them the "DB failure" branch of the
// Source_Spec generator. A migration failure is not counted here: it is a
// branch of its own (p20Fixture.rollbacks).
func p20IsDBFailure(err error) bool {
	return errors.Is(err, db.ErrDomainBoundToOther) || errors.Is(err, db.ErrBroadcastNotFound)
}

// counts returns the payload counts per kind and the caller-visible error count.
func (s *p20Sink) counts() (map[string]int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.byKind))
	for kind, n := range s.byKind {
		out[kind] = n
	}
	return out, s.errs
}

// failures returns how many sends the platform refused and how many
// caller-visible errors were refusals from the database layer.
func (s *p20Sink) failures() (refused, dbErrs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused, s.dbErrs
}

// sendsText returns surface 3 as one scannable string.
func (s *p20Sink) sendsText() string { return p20Join(s.snapshot(true)) }

// notesText returns surface 2 as one scannable string.
func (s *p20Sink) notesText() string { return p20Join(s.snapshot(false)) }

func (s *p20Sink) snapshot(sends bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.notes
	if sends {
		src = s.sends
	}
	return append([]string(nil), src...)
}

func p20Join(lines []string) string {
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// p20Sender is one App's Sender. It records every payload and fails every other
// send, so the card path degrades to text and broadcasts end up partially
// failed — both of which write caller-visible summaries and DB rows.
type p20Sender struct {
	sink  *p20Sink
	appID string
}

func (s *p20Sender) SendText(_ context.Context, openID, text string) error {
	if s.sink.addSend("text", s.appID, openID, text) {
		return errP20SendRefused
	}
	return nil
}

func (s *p20Sender) SendCard(_ context.Context, openID, card string) error {
	if s.sink.addSend("card", s.appID, openID, card) {
		return errP20SendRefused
	}
	return nil
}

func (s *p20Sender) SendFile(_ context.Context, openID, name string, content []byte) error {
	if s.sink.addSend("file", s.appID, openID, name+" "+string(content)) {
		return errP20SendRefused
	}
	return nil
}

// ---------------------------------------------------------------------------
// The fixture: one whole deployment per sample
// ---------------------------------------------------------------------------

// p20Fixture is one sample's running system.
type p20Fixture struct {
	cfg  *config.Config
	dbh  *db.DB
	raw  *sql.DB
	core *appio.IO
	mgr  *lark.Manager
	sink *p20Sink

	// t, sample and uploadURL are what migrate-rollback needs to build its own
	// legacy database from the sample's credentials (p20ForceMigrationRollback).
	t         *testing.T
	sample    p20Sample
	uploadURL string
	// rollbacks records every forced migration rollback of the sample, in
	// order, for p20CheckRollbacks. Only the main test goroutine appends to it.
	rollbacks []p20Rollback
}

// p20NewUploadServer is the upload endpoint both Apps are configured with. It
// answers every POST with 500 so the real internal/upload client — which has
// already put "Bearer <upload_token>" on the wire — takes its failure path, and
// the io layer takes requirement 11.4's "log once, deliver without the view
// button" branch. It deliberately never echoes the request or its headers: the
// leak being hunted is production's, not the fixture's.
//
// It is built once for the whole test: nothing about it depends on the sample.
func p20NewUploadServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drain and drop the body so the connection can be reused; the HTML is
		// of no interest and echoing anything would forge the leak.
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"success":false,"error":"p20 upload endpoint rejected the document"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// p20NewFixture assembles the whole stack for one sample, exactly the way main's
// startup does up to (but not including) the WebSocket dial: config.Load ->
// db.New -> Migrate -> App_Registry + IO -> Init -> Bot_Manager -> register every
// App's runtime.
//
// Only the Sender is replaced. Each App keeps the REAL Uploader built from its
// own upload_url / upload_token (internal/upload), because an uploader that never
// holds a token cannot prove a token is never printed.
func p20NewFixture(t *testing.T, uploadURL string, sample p20Sample) *p20Fixture {
	t.Helper()
	ctx := context.Background()
	sink := &p20Sink{}

	dir := t.TempDir()
	cfg, err := config.Load(p20WriteConfig(t, dir, uploadURL, sample))
	if err != nil {
		t.Fatalf("p20: config.Load: %v", err)
	}

	dbh, err := db.New(cfg)
	if err != nil {
		t.Fatalf("p20: db.New: %v", err)
	}
	report, err := db.NewMigrator(dbh).Migrate(ctx)
	if err != nil {
		_ = dbh.Close()
		t.Fatalf("p20: migrate: %v", err)
	}
	// The migration report is handed back to startup, which decides what to log
	// from it — so it counts as a caller-visible text (surface 2).
	sink.note("migration report: %+v", report)

	// A second, independent handle on the same file: surface 4 is dumped through
	// it, so the dump sees the committed contents without going through any
	// App-scoped accessor. The driver is already linked via internal/db.
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		_ = dbh.Close()
		t.Fatalf("p20: open raw handle: %v", err)
	}

	// Seeded BEFORE io.Init so the in-memory routing map carries it: this is the
	// domain mail is delivered to and the one App B's binds collide with.
	if err := dbh.InsertDomain(ctx, p20SharedDomain, p20AppA, p20UserA); err != nil {
		t.Fatalf("p20: seed shared domain: %v", err)
	}

	reg := appio.NewAppRegistry()
	core := appio.NewWithRegistry(cfg, dbh, reg)
	core.SetContexts(ctx)
	if err := core.Init(ctx); err != nil {
		t.Fatalf("p20: io.Init: %v", err)
	}

	mgr, err := lark.NewManager(ctx, cfg, core, lark.NewStartupGate())
	if err != nil {
		t.Fatalf("p20: lark.NewManager: %v", err)
	}
	core.SetBroadcastFinalizer(mgr)
	for _, rt := range mgr.Runtimes(uploadHTTPTimeout) {
		rt.Sender = &p20Sender{sink: sink, appID: rt.App.ID}
		if err := reg.Register(rt); err != nil {
			t.Fatalf("p20: register app runtime %q: %v", rt.App.ID, err)
		}
	}

	return &p20Fixture{
		cfg: cfg, dbh: dbh, raw: raw, core: core, mgr: mgr, sink: sink,
		t: t, sample: sample, uploadURL: uploadURL,
	}
}

// drain stops every asynchronous worker so that all logs, all DB rows and all
// Sender payloads of the sample are in view before the surfaces are scanned.
func (fx *p20Fixture) drain() {
	if err := fx.core.StopBroadcasts(); err != nil {
		fx.sink.note("StopBroadcasts: %v", err)
	}
}

// close tears the sample's stack down. Both StopBroadcasts and Close are
// idempotent, so calling close after drain is safe.
func (fx *p20Fixture) close() {
	stopBotLayer(fx.mgr)
	fx.core.CancelMail()
	_ = fx.core.StopBroadcasts()
	_ = fx.raw.Close()
	_ = fx.dbh.Close()
}

// p20WriteConfig writes the sample's configuration and returns its path.
//
// App A omits all five credential-bearing keys so they fall back from the
// deprecated top-level Global_Config, which is what makes config.Load emit the
// requirement 3.6 deprecation warning naming the inherited fields. App B carries
// its own, so one sample has two independent credential sets.
func p20WriteConfig(t *testing.T, dir, uploadURL string, sample p20Sample) string {
	t.Helper()

	raw := map[string]interface{}{
		"default_lang": config.LangEN,
		"data_dir":     filepath.ToSlash(dir),
		"mail_domain":  "greet.p20.test",
		"mailin":       map[string]interface{}{"host": "127.0.0.1", "port": 0},

		// Global_Config: App A's credentials live here and nowhere else.
		"app_secret":         sample.A.appSecret,
		"verification_token": sample.A.verificationToken,
		"encrypt_key":        sample.A.encryptKey,
		"upload_url":         uploadURL,
		"upload_token":       sample.A.uploadToken,

		"apps": []map[string]interface{}{
			{
				// Every credential key is absent: requirement 3.6's fallback.
				"id":            p20AppA,
				"name":          "P20 App A",
				"platform":      config.PlatformFeishu,
				"mail_domain":   "a.p20.test",
				"app_id":        "cli_p20_a",
				"admin_open_id": p20UserA,
			},
			{
				"id":                 p20AppB,
				"platform":           config.PlatformLark,
				"mail_domain":        "b.p20.test",
				"app_id":             "cli_p20_b",
				"admin_open_id":      p20UserB,
				"app_secret":         sample.B.appSecret,
				"verification_token": sample.B.verificationToken,
				"encrypt_key":        sample.B.encryptKey,
				"upload_url":         uploadURL,
				"upload_token":       sample.B.uploadToken,
			},
		},
	}

	body, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		t.Fatalf("p20: marshal config: %v", err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("p20: write config: %v", err)
	}
	return path
}

// ---------------------------------------------------------------------------
// The operation sequence
// ---------------------------------------------------------------------------

// p20Op is one replayable operation. step is the operation's index in the
// sequence, which keeps generated domains and request IDs unique inside a sample
// so a repeated operation is not turned into a no-op by an earlier one.
type p20Op struct {
	name string
	run  func(ctx context.Context, fx *p20Fixture, step int)
}

// p20Ops is the operation space: the configuration-driven surfaces (startup
// summaries, the redacted rendering) plus binding, unbinding, blocking,
// language, broadcasting, mail delivery and a forced migration rollback — each
// with at least one forced failure branch, because a failure path is where a
// value is most likely to be interpolated into a message. The file header maps
// the five forced failure branches of the Source_Spec generator onto them.
var p20Ops = []p20Op{
	{"bind", func(ctx context.Context, fx *p20Fixture, step int) {
		domain := fmt.Sprintf("s%d.bind.p20.test", step)
		got, err := fx.core.Bind(ctx, p20AppA, p20UserA, domain)
		fx.sink.note("Bind(%s,%s,%s) = %q, %v", p20AppA, p20UserA, domain, got, err)
	}},
	{"bind-conflict", func(ctx context.Context, fx *p20Fixture, _ int) {
		// The domain belongs to (App A, user A): a cross-App conflict.
		got, err := fx.core.Bind(ctx, p20AppB, p20UserB, p20SharedDomain)
		fx.sink.note("Bind(%s,%s,%s) = %q, %v", p20AppB, p20UserB, p20SharedDomain, got, err)
	}},
	{"bind-malformed", func(ctx context.Context, fx *p20Fixture, _ int) {
		const bad = "-- not a domain --"
		got, err := fx.core.Bind(ctx, p20AppB, p20UserB, bad)
		fx.sink.note("Bind(%s,%s,%q) = %q, %v", p20AppB, p20UserB, bad, got, err)
	}},
	{"bind-default", func(ctx context.Context, fx *p20Fixture, _ int) {
		got, err := fx.core.BindDefault(ctx, p20AppA, p20UserA)
		fx.sink.note("BindDefault(%s,%s) = %q, %v", p20AppA, p20UserA, got, err)
	}},
	{"bind-default-orphan", func(ctx context.Context, fx *p20Fixture, _ int) {
		// The user owns no domain yet. This succeeds (see p20Ghost): a quick
		// start for a brand-new user, whose receipt is a caller-visible value.
		got, err := fx.core.BindDefault(ctx, p20AppA, p20Ghost)
		fx.sink.note("BindDefault(%s,%s) = %q, %v", p20AppA, p20Ghost, got, err)
	}},
	{"unbind-not-owned", func(ctx context.Context, fx *p20Fixture, _ int) {
		ok, err := fx.core.RemoveDomain(ctx, p20AppB, p20UserB, p20SharedDomain)
		fx.sink.note("RemoveDomain(%s,%s,%s) = %t, %v", p20AppB, p20UserB, p20SharedDomain, ok, err)
	}},
	{"block-sender", func(ctx context.Context, fx *p20Fixture, step int) {
		target := fmt.Sprintf("s%d@spam.p20.test", step)
		got, err := fx.core.BlockSender(ctx, p20AppA, p20UserA, target)
		fx.sink.note("BlockSender(%s,%s,%s) = %q, %v", p20AppA, p20UserA, target, got, err)
	}},
	{"block-domain", func(ctx context.Context, fx *p20Fixture, step int) {
		target := fmt.Sprintf("d%d.spam.p20.test", step)
		got, err := fx.core.BlockDomain(ctx, p20AppB, p20UserB, target)
		fx.sink.note("BlockDomain(%s,%s,%s) = %q, %v", p20AppB, p20UserB, target, got, err)
	}},
	{"block-receiver-malformed", func(ctx context.Context, fx *p20Fixture, _ int) {
		const bad = "@@"
		got, err := fx.core.BlockReceiver(ctx, p20AppA, p20UserA, bad)
		fx.sink.note("BlockReceiver(%s,%s,%q) = %q, %v", p20AppA, p20UserA, bad, got, err)
	}},
	{"unblock-missing", func(ctx context.Context, fx *p20Fixture, _ int) {
		const target = "ghost@spam.p20.test"
		ok, err := fx.core.RemoveBlockSender(ctx, p20AppA, p20UserA, target)
		fx.sink.note("RemoveBlockSender(%s,%s,%s) = %t, %v", p20AppA, p20UserA, target, ok, err)
	}},
	{"read-back", func(ctx context.Context, fx *p20Fixture, _ int) {
		domains, err := fx.core.GetUserDomains(ctx, p20AppA, p20UserA)
		fx.sink.note("GetUserDomains(%s,%s) = %v, %v", p20AppA, p20UserA, domains, err)
		senders, err := fx.core.GetBlockedSenders(ctx, p20AppA, p20UserA)
		fx.sink.note("GetBlockedSenders(%s,%s) = %v, %v", p20AppA, p20UserA, senders, err)
	}},
	{"set-lang", func(ctx context.Context, fx *p20Fixture, _ int) {
		err := fx.core.SetUserLang(ctx, p20AppA, p20UserA, config.LangZH, db.LangSourceManual)
		fx.sink.note("SetUserLang(%s,%s,zh,manual) = %v", p20AppA, p20UserA, err)
		lang, source, found, err := fx.core.GetUserLang(ctx, p20AppA, p20UserA)
		fx.sink.note("GetUserLang(%s,%s) = %q, %q, %t, %v", p20AppA, p20UserA, lang, source, found, err)
	}},
	{"set-lang-invalid", func(ctx context.Context, fx *p20Fixture, _ int) {
		err := fx.core.SetUserLang(ctx, p20MissingApp, p20UserA, "no-such-lang", "no-such-source")
		fx.sink.note("SetUserLang(%s,%s,no-such-lang,no-such-source) = %v", p20MissingApp, p20UserA, err)
	}},
	{"broadcast", func(ctx context.Context, fx *p20Fixture, step int) {
		reqID := fmt.Sprintf("p20-req-%d", step)
		res, err := fx.core.StartBroadcast(p20AppA, reqID, "p20 broadcast body")
		fx.sink.note("StartBroadcast(%s,%s) = %+v, %v", p20AppA, reqID, res, err)
	}},
	{"broadcast-unknown-app", func(ctx context.Context, fx *p20Fixture, step int) {
		reqID := fmt.Sprintf("p20-orphan-req-%d", step)
		res, err := fx.core.StartBroadcast(p20MissingApp, reqID, "p20 broadcast body")
		fx.sink.note("StartBroadcast(%s,%s) = %+v, %v", p20MissingApp, reqID, res, err)
	}},
	{"broadcast-get-missing", func(ctx context.Context, fx *p20Fixture, _ int) {
		res, err := fx.core.GetBroadcast(p20AppA, "p20-never-started")
		fx.sink.note("GetBroadcast(%s,p20-never-started) = %+v, %v", p20AppA, res, err)
	}},
	{"deliver-mail", func(_ context.Context, fx *p20Fixture, step int) {
		// Routed to (App A, user A) through the seeded domain: builds a card,
		// attempts the HTML upload with App A's real token (the endpoint answers
		// 500), and sends through a Sender that refuses every other send.
		fx.core.HandleMail(p20Mail(fmt.Sprintf("hit%d@%s", step, p20SharedDomain), step))
	}},
	{"deliver-mail-unrouted", func(_ context.Context, fx *p20Fixture, step int) {
		fx.core.HandleMail(p20Mail(fmt.Sprintf("nobody%d@unbound.p20.test", step), step))
	}},
	{"startup-summaries", func(_ context.Context, fx *p20Fixture, _ int) {
		logAppSummaries(fx.cfg)
		logGlobalSummary(fx.cfg, nil)
	}},
	{"render-app-snapshot", func(_ context.Context, fx *p20Fixture, _ int) {
		// The two renderings a stray %v or json.Marshal of an App would produce.
		for _, app := range fx.cfg.Apps() {
			fx.sink.note("App.String() = %s", app.String())
			body, err := json.Marshal(app)
			fx.sink.note("json.Marshal(App) = %s, %v", body, err)
		}
	}},
	{"migrate-rollback", func(ctx context.Context, fx *p20Fixture, _ int) {
		// Forced failure branch "migration rollback": see
		// p20ForceMigrationRollback.
		p20ForceMigrationRollback(ctx, fx)
	}},
}

// ---------------------------------------------------------------------------
// The forced migration rollback
// ---------------------------------------------------------------------------

// p20Rollback is what one forced migration rollback leaves for the check phase:
// the anti-vacuity facts of its set-up and the error Migrate returned.
type p20Rollback struct {
	// planted is the number of legacy rows carrying the sample's credentials
	// (testutil.V1PlantSecrets); 0 would mean nothing was there to leak.
	planted int
	// holdsSample reports whether the configuration the rollback's *db.DB was
	// built from Reveals exactly the sample's eight credentials.
	holdsSample bool
	// err is what Migrate returned: a *db.MigrationError when the branch fired.
	err error
}

// p20ForceMigrationRollback drives the "migration rollback" branch: startup's
// config.Load -> db.New -> Migrate sequence, run against a legacy database the
// migration must refuse, in a fresh data_dir so the sample's running deployment
// is not disturbed.
//
// The sample's own eight credentials are on both paths a rollback diagnostic
// could take them from: the configuration (written by p20WriteConfig, so App A
// inherits its four from Global_Config and App B declares its four) and the
// legacy rows (planted into the free-text carrier columns by
// testutil.V1PlantSecrets). The database is testutil.V1UnmigratableFixture,
// whose empty domain_user.lark_id the target schema's CHECK rejects, so the
// real migrator fails at stage "copy" on table "domain_user" with no injection
// anywhere and rolls back — logging its rollback line on the way.
//
// Migrate's error is what startup would log before exiting, so it is noted as a
// caller-visible text (surface 2), together with every error it wraps. The
// captured log (surface 1) receives the rollback line. p20CheckRollbacks judges
// the anti-vacuity facts afterwards.
func p20ForceMigrationRollback(ctx context.Context, fx *p20Fixture) {
	t := fx.t
	t.Helper()

	dir := t.TempDir()
	cfg, err := config.Load(p20WriteConfig(t, dir, fx.uploadURL, fx.sample))
	if err != nil {
		t.Fatalf("p20: migrate-rollback: config.Load: %v", err)
	}

	fixture, planted := testutil.V1PlantSecrets(testutil.V1UnmigratableFixture(), fx.sample.secrets()...)
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		t.Fatalf("p20: migrate-rollback: open the legacy database: %v", err)
	}
	testutil.ApplyV1Fixture(t, raw, fixture)
	if err := raw.Close(); err != nil {
		t.Fatalf("p20: migrate-rollback: close the legacy database: %v", err)
	}

	dbh, err := db.New(cfg)
	if err != nil {
		t.Fatalf("p20: migrate-rollback: db.New: %v", err)
	}
	defer func() { _ = dbh.Close() }()

	_, migErr := db.NewMigrator(dbh).Migrate(ctx)
	fx.rollbacks = append(fx.rollbacks, p20Rollback{
		planted:     planted,
		holdsSample: p20HoldsSample(cfg, fx.sample),
		err:         migErr,
	})
	fx.sink.note("Migrate(legacy database with an unmigratable row) = %v", migErr)
	for i, link := range p20ErrorChain(migErr) {
		fx.sink.note("Migrate error chain link #%d: %s", i, link)
	}
}

// p20HoldsSample reports whether cfg Reveals exactly the sample's credentials:
// App A's four and App B's four. Without it the rollback scan could pass
// because the credentials never reached the configuration in the first place.
func p20HoldsSample(cfg *config.Config, sample p20Sample) bool {
	for _, want := range []struct {
		id    string
		creds p20Creds
	}{{p20AppA, sample.A}, {p20AppB, sample.B}} {
		app, ok := cfg.App(want.id)
		if !ok {
			return false
		}
		got := p20Creds{
			appSecret:         app.AppSecret.Reveal(),
			verificationToken: app.VerificationToken.Reveal(),
			encryptKey:        app.EncryptKey.Reveal(),
			uploadToken:       app.UploadToken.Reveal(),
		}
		if got != want.creds {
			return false
		}
	}
	return true
}

// p20ErrorChain returns the text of err and of every error it wraps, depth
// first, following both Unwrap() error and Unwrap() []error. A cause's text is
// normally part of its wrapper's, but a wrapper may render its cause
// differently or not at all, and a caller holding the unwrapped value can print
// it on its own, so each link is searched in its own right.
func p20ErrorChain(err error) []string {
	var links []string
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		links = append(links, fmt.Sprintf("%T: %s", e, e.Error()))
		switch u := e.(type) {
		case interface{ Unwrap() []error }:
			for _, cause := range u.Unwrap() {
				walk(cause)
			}
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		}
	}
	walk(err)
	return links
}

// p20RollbackLogMarker identifies the rollback log line, which internal/db's
// migrationFailure writes once per rolled-back migration (requirement 14.10).
const p20RollbackLogMarker = "migration rolled back"

// p20RollbackLines returns the captured error-level entries that are rollback
// lines.
func p20RollbackLines(buffer *testutil.LogBuffer) []string {
	var lines []string
	for _, entry := range buffer.Errors() {
		if strings.Contains(entry, p20RollbackLogMarker) {
			lines = append(lines, entry)
		}
	}
	return lines
}

// p20CheckRollbacks is the anti-vacuity half of the "migration rollback"
// branch: every forced rollback must have had credentials to leak and must have
// actually failed the way it was set up to. lines are the sample's captured
// rollback lines; the main deployment's own migration runs on a fresh database
// and commits, so each one belongs to a forced rollback.
//
// It returns "" when every rollback checks out, and otherwise a counterexample.
func p20CheckRollbacks(fx *p20Fixture, lines []string) string {
	if len(lines) != len(fx.rollbacks) {
		return fmt.Sprintf("the sample forced %d migration rollback(s) but the captured log carries %d "+
			"rollback line(s) (%q); the rollback path's log output would go unsearched",
			len(fx.rollbacks), len(lines), p20RollbackLogMarker)
	}
	for i, rb := range fx.rollbacks {
		if rb.planted == 0 {
			return fmt.Sprintf("forced migration rollback #%d: testutil.V1PlantSecrets planted the sample's "+
				"credentials into no legacy row", i)
		}
		if !rb.holdsSample {
			return fmt.Sprintf("forced migration rollback #%d: its configuration does not Reveal the sample's "+
				"eight credentials (lengths %v)", i, p20Lengths(fx.sample.secrets()))
		}
		var migErr *db.MigrationError
		if !errors.As(rb.err, &migErr) {
			return fmt.Sprintf("forced migration rollback #%d: Migrate returned %v, want a *db.MigrationError", i, rb.err)
		}
		if string(migErr.Stage) != "copy" || migErr.Table != "domain_user" {
			return fmt.Sprintf("forced migration rollback #%d: the migration failed at stage %q on table %q, "+
				"want stage \"copy\" on table \"domain_user\"", i, migErr.Stage, migErr.Table)
		}
		fields := testutil.ParseLogFields(lines[i])
		if fields["stage"] != "copy" || fields["table"] != "domain_user" {
			return fmt.Sprintf("forced migration rollback #%d: the rollback line does not name stage=copy "+
				"table=domain_user: %s", i, lines[i])
		}
	}
	return ""
}

// p20RollbackText renders the rollback surface: every link of every forced
// rollback's error chain and every rollback log line, one per line.
func p20RollbackText(fx *p20Fixture, lines []string) string {
	var texts []string
	for _, rb := range fx.rollbacks {
		texts = append(texts, p20ErrorChain(rb.err)...)
	}
	return p20Join(append(texts, lines...))
}

// p20Mail builds a parsed message whose envelope carries exactly one recipient.
// The HTML body is what triggers the upload attempt, and an attachment exercises
// the SendFile path as well.
func p20Mail(rcpt string, step int) *smtp.ParsedMail {
	return &smtp.ParsedMail{
		From:    "spam@sender.p20.test",
		To:      rcpt,
		Subject: fmt.Sprintf("p20 subject %d", step),
		Text:    "p20 plain body",
		HTML:    "<p>p20 html body</p>",
		Attachments: []smtp.Attachment{{
			Filename: fmt.Sprintf("p20-%d.txt", step),
			Content:  []byte("p20 attachment bytes"),
		}},
		Envelope: smtp.Envelope{
			MailFrom: "spam@sender.p20.test",
			Rcpts:    []string{rcpt},
		},
	}
}

// ---------------------------------------------------------------------------
// The property
// ---------------------------------------------------------------------------

// TestProp20CredentialsNeverLeak is Property 20.
//
// Validates: Requirements 3.6, 11.6, 14.4
//
// Feature: multi-app-support, Property 20: 对于任意随机生成的高熵凭据（app_secret、verification_token、encrypt_key、upload_token，每个 ≥ 32 字节）与任意操作序列（配置加载含回退告警、启动汇总、迁移、绑定 / 解绑 / 屏蔽 / 语言 / 广播 / 邮件投递 / 上传失败），捕获的全部日志输出、返回给调用方的全部错误文本、生成的全部卡片 JSON，以及数据库全表导出中，都不包含任何一个凭据的完整值，也不包含其中任何长度 ≥ 8 的连续子串；需要指示这些字段是否已配置时，输出的是固定掩码文本或布尔标志。
func TestProp20CredentialsNeverLeak(t *testing.T) {
	// No t.Parallel: the standard logger is process-global and this test owns it
	// for its whole duration.
	buffer := testutil.CaptureLogs(t)
	upload := p20NewUploadServer(t)

	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p20MinSuccessfulTests
	properties := gopter.NewProperties(params)

	var cov p20Coverage
	properties.Property("no credential reaches a log line, an error text, a card or the database",
		prop.ForAll(func(sample p20Sample) string {
			return p20CheckSample(t, buffer, upload.URL, sample, &cov)
		}, p20GenSample()))

	properties.TestingRun(t)
	cov.check(t)
}

// p20Coverage counts the branches the samples actually reached. A search for
// something that never got produced always succeeds, so the property is only
// meaningful if each surface was genuinely populated; check turns that into a
// failure instead of a silent pass.
type p20Coverage struct {
	samples          int
	fallbackWarnings int // requirement 3.6: config.Load inherited fields from Global_Config
	cards            int // card JSON handed to a Sender
	texts            int // degraded plain text / broadcast bodies
	files            int // attachment sends
	uploadFailures   int // the real uploader's failure branch (requirement 11.6)
	callerErrors     int // non-nil errors returned to callers
	broadcastRows    int // broadcast_job rows in the dump
	domainRows       int // domain_user rows written by a generated bind
	sendFailures     int // sends the fake platform refused
	dbFailures       int // refusals from the database layer returned to callers
	rollbacks        int // forced migration rollbacks, each one passed p20CheckRollbacks
}

// observe folds one sample's surfaces into the counters.
func (c *p20Coverage) observe(fx *p20Fixture, logs, dump string) {
	c.samples++
	if strings.Contains(logs, "deprecated") && strings.Contains(logs, "fields=[") {
		c.fallbackWarnings++
	}
	if strings.Contains(logs, "upload html failed") {
		c.uploadFailures++
	}
	if strings.Contains(dump, "p20-req-") {
		c.broadcastRows++
	}
	if strings.Contains(dump, "bind.p20.test") {
		c.domainRows++
	}
	kinds, errs := fx.sink.counts()
	c.cards += kinds["card"]
	c.texts += kinds["text"]
	c.files += kinds["file"]
	c.callerErrors += errs
	refused, dbErrs := fx.sink.failures()
	c.sendFailures += refused
	c.dbFailures += dbErrs
	// Counted after p20CheckRollbacks accepted them, so a rollback that did not
	// fail the way it was set up to can never make the branch look reached.
	c.rollbacks += len(fx.rollbacks)
}

// check fails the test when a surface was never populated.
func (c *p20Coverage) check(t *testing.T) {
	t.Helper()
	t.Logf("p20 coverage over %d samples: fallback warnings=%d, cards=%d, texts=%d, files=%d, "+
		"upload failures=%d, caller errors=%d, samples with broadcast rows=%d, samples with bound domains=%d, "+
		"send failures=%d, DB failures=%d, migration rollbacks=%d",
		c.samples, c.fallbackWarnings, c.cards, c.texts, c.files,
		c.uploadFailures, c.callerErrors, c.broadcastRows, c.domainRows,
		c.sendFailures, c.dbFailures, c.rollbacks)

	// Every sample loads a configuration in which App A inherits its credentials
	// from Global_Config, so the requirement 3.6 warning must appear every time.
	if c.fallbackWarnings != c.samples {
		t.Errorf("the requirement 3.6 deprecation warning appeared in %d of %d samples, want all of them; "+
			"without it the credential-free fallback warning is never observed", c.fallbackWarnings, c.samples)
	}
	for _, want := range []struct {
		what string
		got  int
	}{
		{"card JSON payloads", c.cards},
		{"plain-text payloads", c.texts},
		{"attachment payloads", c.files},
		{"upload failures through the real uploader", c.uploadFailures},
		{"errors returned to callers", c.callerErrors},
		{"samples whose database carried a broadcast job", c.broadcastRows},
		{"samples whose database carried a generated domain binding", c.domainRows},
	} {
		if want.got == 0 {
			t.Errorf("no %s were produced across %d samples; the property would then be searching an "+
				"empty surface", want.what, c.samples)
		}
	}

	// The five forced failure branches of the Source_Spec generator (the file
	// header maps each one onto the operations driving it). A branch that never
	// fired leaves its error texts and log lines out of every searched surface,
	// so each one must fire at least once per run.
	branches := []struct {
		name string
		got  int
	}{
		{"upload failure", c.uploadFailures},
		{"send failure", c.sendFailures},
		{"DB failure", c.dbFailures},
		{"migration rollback", c.rollbacks},
		{"configuration fallback warning", c.fallbackWarnings},
	}
	fired := 0
	for _, branch := range branches {
		if branch.got > 0 {
			fired++
			continue
		}
		t.Errorf("the forced failure branch %q never fired across %d samples; its texts were never searched",
			branch.name, c.samples)
	}
	t.Logf("p20 forced failure branches fired: %d of %d", fired, len(branches))
}

// p20CheckSample builds one deployment, replays the sample's operations, and
// judges the four surfaces plus the mask/boolean half of requirement 14.4.
func p20CheckSample(t *testing.T, buffer *testutil.LogBuffer, uploadURL string, sample p20Sample,
	cov *p20Coverage) string {
	buffer.Reset()

	fx := p20NewFixture(t, uploadURL, sample)
	defer fx.close()

	ctx := context.Background()
	for step, code := range sample.Ops {
		p20Ops[code%len(p20Ops)].run(ctx, fx, step)
	}
	fx.drain()

	secrets := sample.secrets()
	logs, dump := buffer.Output(), p20DumpTables(t, fx.raw)
	rollbackLines := p20RollbackLines(buffer)
	if msg := p20CheckRollbacks(fx, rollbackLines); msg != "" {
		return msg
	}
	cov.observe(fx, logs, dump)

	// judge is the canonical assertion of each surface. The two surfaces that
	// carry JSON (json.Marshal(App) among the caller-visible values, the card
	// JSON among the Sender payloads) take the JSON variant, which also searches
	// the decoded strings; the others are plain text.
	surfaces := []struct {
		what  string
		text  string
		judge func(testing.TB, string, ...string)
	}{
		{"the captured log output", logs, testutil.AssertNoSecretSubstring},
		{"the values and error texts returned to callers", fx.sink.notesText(), testutil.AssertNoSecretSubstringJSON},
		{"the payloads handed to a Sender (card JSON, text, files)", fx.sink.sendsText(),
			testutil.AssertNoSecretSubstringJSON},
		{"the full database dump", dump, testutil.AssertNoSecretSubstring},
		{"the forced migration rollbacks' error chains and rollback log lines",
			p20RollbackText(fx, rollbackLines), testutil.AssertNoSecretSubstring},
	}
	for _, surface := range surfaces {
		if msg := p20FindLeak(surface.what, surface.text, secrets); msg != "" {
			// Let the canonical assertion produce its own, richer report as well.
			surface.judge(t, surface.text, secrets...)
			return msg
		}
		// p20FindLeak reads the raw bytes only, so the canonical judge's verdict
		// is taken as well: for a JSON surface it also covers the decoded strings,
		// where a window split by \u003c / \u003e / \u0026 escaping is whole again.
		if msg := p20Judge(t, surface.what, surface.text, secrets, surface.judge); msg != "" {
			return msg
		}
	}

	return p20CheckMasks(t, buffer, fx, secrets)
}

// p20LeakRecorder is a testing.TB whose Errorf records instead of failing. It
// hands the verdict of an exported testutil assertion back to gopter as this
// sample's counterexample, instead of failing the test outside the property's
// reporting. Everything else goes to the embedded TB.
type p20LeakRecorder struct {
	testing.TB
	reports []string
}

func (r *p20LeakRecorder) Errorf(format string, args ...any) {
	r.reports = append(r.reports, fmt.Sprintf(format, args...))
}

// p20Judge runs judge over text through a p20LeakRecorder and returns "" when
// it reported nothing, or its reports as a counterexample naming the surface.
func p20Judge(t *testing.T, what, text string, secrets []string, judge func(testing.TB, string, ...string)) string {
	rec := &p20LeakRecorder{TB: t}
	judge(rec, text, secrets...)
	if len(rec.reports) == 0 {
		return ""
	}
	return fmt.Sprintf("a credential leaked into %s (requirement 14.4):\n%s", what, strings.Join(rec.reports, "\n"))
}

// p20CredentialMask mirrors the single credential mask of internal/config
// (config.credentialMask, unexported). It is emptiness-invariant by design: one
// text for configured and unconfigured alike, so the surface carries no
// information about the value (requirement 14.4). Should the config package's
// mask ever change, the assertions below fail loudly rather than pass silently.
const p20CredentialMask = "[redacted]"

// p20CheckMasks is the positive half of requirement 14.4: whether a credential
// is configured may be stated, but only as a fixed mask or a boolean flag.
//
// It re-runs the per-App summary into a freshly reset buffer so the lines can be
// attributed unambiguously, and scans those lines for leaks too.
func p20CheckMasks(t *testing.T, buffer *testutil.LogBuffer, fx *p20Fixture, secrets []string) string {
	for _, app := range fx.cfg.Apps() {
		// Both renderings must carry the mask once per credential field, asserted
		// per field: a total of four also passes when one field is masked twice and
		// another is printed in full.
		rendered := app.String()
		for _, field := range []string{"AppSecret", "VerificationToken", "EncryptKey", "UploadToken"} {
			if want := field + ":" + p20CredentialMask; !strings.Contains(rendered, want) {
				return fmt.Sprintf("config.App.String() for app=%s does not carry %q, so that credential "+
					"field is not masked: %s", app.ID, want, rendered)
			}
		}

		body, err := json.Marshal(app)
		if err != nil {
			return fmt.Sprintf("json.Marshal(config.App) for app=%s: %v", app.ID, err)
		}
		var fields map[string]interface{}
		if err := json.Unmarshal(body, &fields); err != nil {
			return fmt.Sprintf("re-decode marshaled app=%s: %v", app.ID, err)
		}
		for _, key := range []string{"app_secret", "verification_token", "encrypt_key", "upload_token"} {
			if fields[key] != p20CredentialMask {
				return fmt.Sprintf("json.Marshal(config.App) for app=%s rendered %s as %v, want the fixed "+
					"mask %q", app.ID, key, fields[key], p20CredentialMask)
			}
		}
		// The mask survives into the raw JSON bytes unescaped, so the window
		// judgement means the same thing on the JSON surface as on the %v one.
		if !strings.Contains(string(body), p20CredentialMask) {
			return fmt.Sprintf("json.Marshal(config.App) for app=%s = %s, want the raw bytes to carry the "+
				"mask %q", app.ID, body, p20CredentialMask)
		}
	}

	// The summary states configuredness as booleans, never as a value or a
	// length (requirement 14.2's admin_configured / upload_configured).
	buffer.Reset()
	logAppSummaries(fx.cfg)
	lines := buffer.Lines()
	if len(lines) != len(fx.cfg.Apps()) {
		return fmt.Sprintf("the per-App summary emitted %d line(s), want one per App (%d):\n%s",
			len(lines), len(fx.cfg.Apps()), strings.Join(lines, "\n"))
	}
	for i, line := range lines {
		got := testutil.ParseLogFields(line)
		for _, key := range []string{"admin_configured", "upload_configured"} {
			value, ok := got[key]
			if !ok {
				return fmt.Sprintf("per-App summary line #%d carries no %s field; configuredness must be "+
					"stated as a boolean flag:\n%s", i, key, line)
			}
			if _, err := strconv.ParseBool(value); err != nil {
				return fmt.Sprintf("per-App summary line #%d has %s=%q, which is not a boolean flag:\n%s",
					i, key, value, line)
			}
		}
	}
	if msg := p20FindLeak("the per-App startup summary", buffer.Output(), secrets); msg != "" {
		testutil.AssertNoSecretSubstring(t, buffer.Output(), secrets...)
		return msg
	}
	return ""
}

// p20DumpTables renders surface 4: the structure, the column list and every row
// of all seven tables, as one scannable string.
func p20DumpTables(t *testing.T, raw *sql.DB) string {
	snap := testutil.SnapshotAllTables(t, raw)
	var b strings.Builder
	fmt.Fprintf(&b, "user_version=%d\n", snap.UserVersion)
	for _, table := range snap.Tables {
		fmt.Fprintf(&b, "table %s exists=%t\n", table.Name, table.Exists)
		for _, column := range table.Columns {
			b.WriteString(column + "\n")
		}
		for _, row := range table.Rows {
			b.WriteString(row + "\n")
		}
	}
	return b.String()
}

// p20FindLeak searches text for any run of testutil.SecretWindowLen consecutive
// characters of any secret — the same judgement
// testutil.AssertNoSecretSubstring applies, with the window length taken from
// the same constant, but returning a message instead of failing the test, so the
// property can stop on the first counterexample.
func p20FindLeak(what, text string, secrets []string) string {
	for i, secret := range secrets {
		if len(secret) < testutil.SecretWindowLen {
			// GenSecret never produces one; a short value would make the search
			// meaningless rather than strict, so say so loudly.
			return fmt.Sprintf("credential #%d is only %d bytes long; the %d-byte window search needs "+
				"at least %d", i, len(secret), testutil.SecretWindowLen, testutil.SecretWindowLen)
		}
		for j := 0; j+testutil.SecretWindowLen <= len(secret); j++ {
			window := secret[j : j+testutil.SecretWindowLen]
			at := strings.Index(text, window)
			if at < 0 {
				continue
			}
			return fmt.Sprintf("credential #%d leaked into %s: its %d-byte window at offset %d appears "+
				"at offset %d, in %s (requirement 14.4)",
				i, what, testutil.SecretWindowLen, j, at, p20Snippet(text, at))
		}
	}
	return ""
}

// TestP20LeakDetectorFindsPlantedWindow is the positive control of the property
// above: a search that cannot detect a leak would pass no matter what the
// production code printed. It plants a single window of a generated credential —
// not the whole value, and taken from the middle of it — inside an otherwise
// innocent log line and requires the detector to report it; a fragment one byte
// shorter than the window must stay clean, which pins the threshold rather than
// leaving it "anything that looks like part of a secret".
func TestP20LeakDetectorFindsPlantedWindow(t *testing.T) {
	sample := p20DrawSample(t)
	secrets := sample.secrets()
	secret := secrets[0]

	planted := "io: WARNING app=p20-a open_id=ou_p20_user_a upload html failed: " +
		secret[3:3+testutil.SecretWindowLen] + " trailing text\n"
	if msg := p20FindLeak("a planted surface", planted, secrets); msg == "" {
		t.Fatalf("the detector found no leak although an %d-byte window of credential #0 was planted in:\n%s",
			testutil.SecretWindowLen, planted)
	}

	// One byte short of the window length must NOT register: the judgement is
	// "any run of SecretWindowLen or more characters", not "any fragment".
	short := "io: WARNING truncated=" + secret[:testutil.SecretWindowLen-1] + "\n"
	if msg := p20FindLeak("a planted surface", short, secrets); msg != "" {
		t.Errorf("the detector reported a leak for a %d-byte fragment, which is shorter than the "+
			"%d-byte window: %s", testutil.SecretWindowLen-1, testutil.SecretWindowLen, msg)
	}
}

// p20DrawSample draws one sample outside a property run, for the tests that need
// generated credentials without a whole deployment.
func p20DrawSample(t *testing.T) p20Sample {
	t.Helper()
	value, ok := p20GenSample()(gopter.DefaultGenParameters()).Retrieve()
	if !ok {
		t.Fatalf("p20: the sample generator produced nothing")
	}
	sample, ok := value.(p20Sample)
	if !ok {
		t.Fatalf("p20: the sample generator produced %T, want p20Sample", value)
	}
	return sample
}

// p20Snippet quotes the neighbourhood of a hit so the failure message shows
// which log line, card field or table row leaked.
func p20Snippet(text string, at int) string {
	const context = 64
	start := at - context
	if start < 0 {
		start = 0
	}
	end := at + testutil.SecretWindowLen + context
	if end > len(text) {
		end = len(text)
	}
	return strconv.Quote(text[start:end])
}
