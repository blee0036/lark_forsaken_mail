package io

// isolation_test.go owns Property 1 of the multi-app-support design: CROSS-APP
// USER DATA ISOLATION.
//
// The claim under test is the one every other multi-App guarantee rests on:
// after an ARBITRARY sequence of user write operations is applied to the
// User_Key (a, u), the six user-scoped tables under (b, u) are unchanged row by
// row and column by column, and any read issued as (b, u) returns exactly (b,
// u)'s own rows — never a row of a (requirements 4.7, 4.10, 12.1, 12.4).
//
// Everything is driven through the REAL stack: a generated two-App
// configuration, a real migrated SQLite database, and the io-layer entry points
// the channel layer actually calls (Bind / RemoveDomain / BindDefault /
// Block* / RemoveBlock* / SetUserLang). Nothing is mocked, so a property proven
// here holds for the running bot.
//
// Property 1 is implemented by EXACTLY ONE gopter test, as the design demands:
// TestIsoCrossAppUserDataIsolationProperty registers two properties on a single
// gopter.Properties, one per input space the claim and its derived components
// need:
//
//	the core claim + (a) + (c)  a generated write sequence under (a, u)
//	(b)                         a generated INVALID App_ID
//
// with (a) / (b) / (c) being task 9.5's derived components:
//
//	(a) (a, u)'s domain list is exactly a's domains, in strictly ascending
//	    `domain` order (requirements 6.10, 4.8);
//	(b) an invalid App_ID reaching any App-scoped db method — every exported
//	    *db.DB method with an App_ID parameter, enumerated from source —
//	    returns db.ErrInvalidAppID, executes no SQL and changes neither the
//	    database nor the in-memory routing map (requirements 4.11, 4.14);
//	(c) re-configuring a's App_ID to a value absent from the database makes that
//	    App read an EMPTY data set while a's own rows stay untouched
//	    (requirement 4.13).
//
// A generated write sequence may legitimately FAIL midway — the bind pool is
// shared with rows seeded under b, so a's bind of a b-owned domain must be
// refused (requirement 6.5) and a's unbind of one must delete nothing
// (requirements 7.2, 7.3). Those samples are not discarded: the refusal itself
// is asserted, and a failed write must leave b's side just as untouched as a
// successful one does.
//
// Everything declared here is iso-prefixed; the package's other test files own
// the unprefixed helper names (newTestDB / newIOOn / registerApp / fakeSender
// live in io_test.go and are reused as-is).
//
// Validates: Requirements 4.7, 4.8, 4.10, 4.11, 4.13, 4.14, 6.10, 7.2, 7.3,
// 12.1, 12.2, 12.3, 12.4, 12.8

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"
)

// isoMinSuccessfulTests is the number of samples each property must survive.
const isoMinSuccessfulTests = 100

// isoUserTables are the SIX user-scoped tables of requirement 4.7 — every table
// whose rows belong to a User_Key. broadcast_job is deliberately absent: it is
// keyed by (app_id, request_id) rather than by a user, so it is covered by the
// whole-database half of the snapshot assertion instead.
var isoUserTables = []string{
	"domain_user", "default_domain",
	"block_sender", "block_domain", "block_receiver",
	"user_settings",
}

// Per-App fixture domains. mail_domain is only the MX target / SMTP greeting
// host, while default_mail_domain is the allocation parent "quick start" hangs
// its "<label>.<parent>" default under, so the two Apps get DIFFERENT parents:
// a collision between the two Apps' generated defaults would be a legitimate
// retry, not an isolation failure, and keeping the parents disjoint removes that
// noise from the sample space.
const (
	isoMailDomainA    = "mx-a.example.com"
	isoMailDomainB    = "mx-b.example.com"
	isoDefaultParentA = "qa.example.com"
	isoDefaultParentB = "qb.example.com"
)

// Seed values. The "shared" ones are drawn from the SAME pools
// testutil.GenUserOpSequence draws from (opsBindDomains / opsSenderTargets /
// opsDomainTargets / opsReceiverTargets), which is the point: seeding them under
// (b, u) guarantees a's generated writes keep colliding with b's rows, so the
// property tests the collision paths rather than two disjoint data sets. The
// "own" ones are exclusive to one side, so each side stays non-trivially
// populated even for the empty operation sequence.
const (
	isoSharedDomain   = "one.example"
	isoSharedSender   = "spam@ext.example"
	isoSharedDomainT  = "ext.example"
	isoSharedReceiver = "alice@one.example"

	isoOwnDomainA   = "a-only.example"
	isoOwnDomainB   = "b-only.example"
	isoOwnSender    = "seed@ext.example"
	isoOwnDomainT   = "seed.example"
	isoOwnReceiver  = "seed@one.example"
	isoUnusedDomain = "iso-unused.example"
)

// The broadcast job derived component (b) seeds under BOTH App_IDs with one
// shared request_id (isoSeedBroadcastJobs), and the request_id / message the
// invalid-App_ID broadcast calls name. Sharing the request_id is the point, as
// with the shared domain above: the calls target a job that really exists under
// a valid App_ID.
const (
	isoBroadcastReqID = "iso-req"
	isoBroadcastMsg   = "iso message"
)

// isoFailf builds the non-empty string a gopter check function returns when the
// property does not hold; "" means it held for this sample.
func isoFailf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// isoCoverage counts the interesting paths one property run reached, so the run
// reports whether it actually exercised the cross-App collisions instead of
// passing on 100 samples of two disjoint data sets. gopter runs a property's
// samples sequentially in the calling goroutine, so plain counters are safe.
type isoCoverage struct {
	samples       int
	ops           int
	refusedBinds  int
	blockedUnbind int
}

// log reports the counters at the end of a property run.
func (c *isoCoverage) log(t *testing.T) {
	t.Helper()
	t.Logf("COVERAGE samples=%d ops=%d refused-binds=%d unbinds-of-another-Apps-domain=%d",
		c.samples, c.ops, c.refusedBinds, c.blockedUnbind)
}

// isoParams returns the shared gopter parameters for this file.
func isoParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = isoMinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// isoFixture is one sample's world: a two-App configuration whose App_IDs are
// the GENERATED pair, the migrated database behind it, an IO wired to both, and
// a second, independent connection pool used only for observation.
//
// The raw pool exists because testutil.SnapshotAllTables takes a *sql.DB while
// db.DB keeps its own unexported, and because an assertion should read the
// database through a path the code under test cannot influence. It points at the
// very same file (cfg.DSN()), so WAL makes every committed write visible to it.
type isoFixture struct {
	cfg *config.Config
	d   *db.DB
	raw *sql.DB
	o   *IO
	dir string
}

// isoNewFixture builds the fixture for one sample: it writes a two-App
// configuration for the generated App_IDs, loads it, opens and MIGRATES the
// database (db.New creates no tables — all DDL belongs to the Migrator), opens
// the observation pool and assembles an IO with one own Sender per App through
// io_test.go's newIOOn / registerApp.
//
// Uploaders are nil: no path exercised here delivers mail, and requirements 8.6
// / 11.3 already cover the nil-Uploader shape elsewhere.
func isoNewFixture(t *testing.T, appIDA, appIDB string) *isoFixture {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())

	cfg := isoLoadConfig(t, dir, appIDA, appIDB)
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("iso: db.New: %v", err)
	}
	if _, err := db.NewMigrator(database).Migrate(context.Background()); err != nil {
		_ = database.Close()
		t.Fatalf("iso: Migrate: %v", err)
	}
	// The "sqlite" driver is registered by internal/db's blank import of
	// modernc.org/sqlite; this file does not import the driver itself, keeping
	// the io package (and its tests) free of a direct driver dependency.
	raw, err := sql.Open("sqlite", cfg.DSN())
	if err != nil {
		_ = database.Close()
		t.Fatalf("iso: open observation pool: %v", err)
	}

	o := newIOOn(t, cfg, database)
	registerApp(t, o, appIDA, &fakeSender{id: appIDA}, nil)
	registerApp(t, o, appIDB, &fakeSender{id: appIDB}, nil)

	return &isoFixture{cfg: cfg, d: database, raw: raw, o: o, dir: dir}
}

// close releases both pools. Each sample closes its own world rather than
// deferring to the end of the test, so a 100-sample run does not accumulate a
// hundred open SQLite pools and their checkpoint goroutines.
func (fx *isoFixture) close() {
	_ = fx.raw.Close()
	_ = fx.d.Close()
}

// isoLoadConfig writes a two-App configuration whose data_dir is dir and whose
// App_IDs are the two given values, then loads it through the public
// config.Load — the same entry point the process uses.
//
// The two Apps carry distinct Lark_App_IDs so a sample never trips requirement
// 13.8's duplicate (platform, Lark_App_ID) check for a reason unrelated to this
// property. Every App_ID the generators produce is valid per requirement 2.1 and
// contains only [a-z0-9_-], so embedding it in JSON needs no escaping.
func isoLoadConfig(t *testing.T, dir, appIDA, appIDB string) *config.Config {
	t.Helper()
	body := `{
	  "default_lang": "zh",
	  "data_dir": "` + dir + `",
	  "mail_domain": "example.com",
	  "apps": [
	    {
	      "id": "` + appIDA + `",
	      "name": "Iso App A",
	      "platform": "feishu",
	      "mail_domain": "` + isoMailDomainA + `",
	      "default_mail_domain": "` + isoDefaultParentA + `",
	      "app_id": "cli_iso_a",
	      "app_secret": "iso-secret-a"
	    },
	    {
	      "id": "` + appIDB + `",
	      "name": "Iso App B",
	      "platform": "lark",
	      "mail_domain": "` + isoMailDomainB + `",
	      "default_mail_domain": "` + isoDefaultParentB + `",
	      "app_id": "cli_iso_b",
	      "app_secret": "iso-secret-b"
	    }
	  ]
	}`
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("iso: write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("iso: config.Load: %v", err)
	}
	return cfg
}

// isoSeedOwner populates all six user-scoped tables for one User_Key straight
// through the db layer (not through IO), so the pre-state exists before the IO's
// routing map is loaded and is not itself a product of the code under test.
//
// ownDomain is that side's exclusive domain, parent its default-domain
// allocation parent, and (lang, source) its language preference. The shared
// block targets are seeded on BOTH sides on purpose: the same (lark_id, target)
// pair may exist once per App_ID (requirement 4.4), so a's later add / remove of
// the identical target must touch a's row only.
func isoSeedOwner(ctx context.Context, t *testing.T, d *db.DB, appID, larkID, ownDomain, parent, lang, source string) {
	t.Helper()
	if err := d.InsertDomain(ctx, ownDomain, appID, larkID); err != nil {
		t.Fatalf("iso: seed domain %s for %s: %v", ownDomain, appID, err)
	}
	if _, err := d.BindDefaultDomainTx(ctx, appID, larkID, parent); err != nil {
		t.Fatalf("iso: seed default domain for %s: %v", appID, err)
	}
	for _, seed := range []struct {
		insert func(context.Context, string, string, string) error
		target string
		own    string
	}{
		{d.InsertBlockSender, isoSharedSender, isoOwnSender},
		{d.InsertBlockDomain, isoSharedDomainT, isoOwnDomainT},
		{d.InsertBlockReceiver, isoSharedReceiver, isoOwnReceiver},
	} {
		if err := seed.insert(ctx, appID, larkID, seed.target); err != nil {
			t.Fatalf("iso: seed block %s for %s: %v", seed.target, appID, err)
		}
		if err := seed.insert(ctx, appID, larkID, seed.own); err != nil {
			t.Fatalf("iso: seed block %s for %s: %v", seed.own, appID, err)
		}
	}
	if err := d.SetUserLang(ctx, appID, larkID, lang, source); err != nil {
		t.Fatalf("iso: seed lang for %s: %v", appID, err)
	}
}

// isoSeedBroadcastJobs gives both Apps a broadcast job under the SAME
// request_id, each in a state one of the three App-scoped broadcast writes acts
// on: a's job is pending (what MarkBroadcastRunning and MarkBroadcastFailed
// move out of pending) and b's is running (what FinishBroadcast moves to a
// terminal state). An invalid-App_ID call that issued its conditional UPDATE
// anyway — with the App_ID dropped from the guard, say — would therefore find a
// row to move, and the whole-database snapshot comparison would show it.
func isoSeedBroadcastJobs(ctx context.Context, t *testing.T, d *db.DB, appIDA, appIDB string) {
	t.Helper()
	for _, appID := range []string{appIDA, appIDB} {
		created, _, err := d.CreateBroadcastJob(ctx, appID, isoBroadcastReqID, isoBroadcastMsg)
		if err != nil || !created {
			t.Fatalf("iso: seed broadcast job %s for %s: created=%v err=%v", isoBroadcastReqID, appID, created, err)
		}
	}
	if ok, err := d.MarkBroadcastRunning(ctx, appIDB, isoBroadcastReqID); err != nil || !ok {
		t.Fatalf("iso: seed running broadcast job %s for %s: ok=%v err=%v", isoBroadcastReqID, appIDB, ok, err)
	}
}

// ---------------------------------------------------------------------------
// Observation helpers
// ---------------------------------------------------------------------------

// isoToken renders one field of a testutil snapshot row: rows are encoded as
// `<col>=<tagged value>` pairs joined by single spaces, and every column of the
// six user tables is TEXT, hence tagged `txt:` and quoted with strconv.Quote.
//
// The CLOSING quote is part of the token, which is what makes matching exact:
// Quote escapes any embedded quote, so a bare '"' can only ever terminate a
// value. The token of App_ID "a" therefore cannot match a row whose app_id is
// "ab" — the prefix case testutil.GenAppIDPair deliberately generates.
func isoToken(col, value string) string {
	return col + "=txt:" + strconv.Quote(value)
}

// isoOwnedRows returns the rows of table that belong to the User_Key
// (appID, larkID), in the snapshot's own sorted order.
func isoOwnedRows(snap testutil.Snapshot, table, appID, larkID string) []string {
	tbl, ok := snap.Table(table)
	if !ok {
		return nil
	}
	appTok, larkTok := isoToken("app_id", appID), isoToken("lark_id", larkID)
	var out []string
	for _, row := range tbl.Rows {
		if strings.Contains(row, appTok) && strings.Contains(row, larkTok) {
			out = append(out, row)
		}
	}
	return out
}

// isoRowsExcludingApp returns the rows that do NOT carry appID — the whole rest
// of the database as seen from one App's perspective. Comparing this set before
// and after a's writes is the strongest form of the isolation claim: a's writes
// may only ever touch rows stamped with a's own App_ID.
func isoRowsExcludingApp(rows []string, appID string) []string {
	appTok := isoToken("app_id", appID)
	var out []string
	for _, row := range rows {
		if !strings.Contains(row, appTok) {
			out = append(out, row)
		}
	}
	return out
}

// isoSelectStrings runs a single-column query on the observation pool and
// returns the values. It returns nil (not an empty slice) for an empty result so
// the expectation compares equal to the db layer's own nil-for-empty reads.
func isoSelectStrings(t *testing.T, raw *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := raw.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("iso: query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("iso: scan %q: %v", query, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iso: iterate %q: %v", query, err)
	}
	return out
}

// isoUserView is everything a User_Key can read about ITSELF through the io
// layer: its domains, its three block lists and its language preference. It is
// the observable side of requirement 4.7 — the result set of any read issued as
// one User_Key.
type isoUserView struct {
	Domains          []string
	BlockedSenders   []string
	BlockedDomains   []string
	BlockedReceivers []string
	Lang             string
	LangSource       string
	LangFound        bool
}

// isoReadUser issues every user-scoped read of the io layer as (appID, larkID).
// The block lists go through IO's LRU cache, so calling this BEFORE a's writes
// populates b's cache entries and calling it AFTER proves that invalidating a's
// keys left b's cached content alone (requirements 12.2, 12.3).
func isoReadUser(ctx context.Context, o *IO, appID, larkID string) (isoUserView, error) {
	var view isoUserView
	var err error
	if view.Domains, err = o.GetUserDomains(ctx, appID, larkID); err != nil {
		return view, fmt.Errorf("GetUserDomains: %w", err)
	}
	if view.BlockedSenders, err = o.GetBlockedSenders(ctx, appID, larkID); err != nil {
		return view, fmt.Errorf("GetBlockedSenders: %w", err)
	}
	if view.BlockedDomains, err = o.GetBlockedDomains(ctx, appID, larkID); err != nil {
		return view, fmt.Errorf("GetBlockedDomains: %w", err)
	}
	if view.BlockedReceivers, err = o.GetBlockedReceivers(ctx, appID, larkID); err != nil {
		return view, fmt.Errorf("GetBlockedReceivers: %w", err)
	}
	view.Lang, view.LangSource, view.LangFound, err = o.GetUserLang(ctx, appID, larkID)
	if err != nil {
		return view, fmt.Errorf("GetUserLang: %w", err)
	}
	return view, nil
}

// isoExpectedView derives, from the database itself and without going through
// the code under test, the result set a read issued as (appID, larkID) MUST
// return: exactly that User_Key's rows, ordered the way the db layer orders them
// (ORDER BY domain / ORDER BY target).
func isoExpectedView(t *testing.T, raw *sql.DB, appID, larkID string) isoUserView {
	t.Helper()
	view := isoUserView{
		Domains: isoSelectStrings(t, raw,
			`SELECT domain FROM domain_user WHERE app_id = ? AND lark_id = ? ORDER BY domain`, appID, larkID),
		BlockedSenders: isoSelectStrings(t, raw,
			`SELECT target FROM block_sender WHERE app_id = ? AND lark_id = ? ORDER BY target`, appID, larkID),
		BlockedDomains: isoSelectStrings(t, raw,
			`SELECT target FROM block_domain WHERE app_id = ? AND lark_id = ? ORDER BY target`, appID, larkID),
		BlockedReceivers: isoSelectStrings(t, raw,
			`SELECT target FROM block_receiver WHERE app_id = ? AND lark_id = ? ORDER BY target`, appID, larkID),
	}
	err := raw.QueryRowContext(context.Background(),
		`SELECT lang, lang_source FROM user_settings WHERE app_id = ? AND lark_id = ?`, appID, larkID,
	).Scan(&view.Lang, &view.LangSource)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		view.Lang, view.LangSource, view.LangFound = "", "", false
	case err != nil:
		t.Fatalf("iso: read expected lang: %v", err)
	default:
		view.LangFound = true
	}
	return view
}

// isoCheckView compares what the io layer returned for one User_Key against
// what that User_Key's own rows say it must return, and additionally checks the
// domain list is STRICTLY ascending (requirement 6.10).
//
// Equality here is the value-level form of requirement 4.7: the read result is
// exactly this User_Key's row set, so no row of any other App_ID — including the
// same open_id under another App — can be part of it.
func isoCheckView(t *testing.T, raw *sql.DB, appID, larkID, label string, got isoUserView) string {
	t.Helper()
	want := isoExpectedView(t, raw, appID, larkID)
	if !reflect.DeepEqual(want, got) {
		return isoFailf("%s: reads as (%q, %q) returned %+v, want exactly that User_Key's own rows %+v"+
			" (requirements 4.7, 12.1, 12.4, 12.8)", label, appID, larkID, got, want)
	}
	for i := 1; i < len(got.Domains); i++ {
		if got.Domains[i-1] >= got.Domains[i] {
			return isoFailf("%s: domain list of (%q, %q) is not strictly ascending at %d: %v"+
				" (requirement 6.10)", label, appID, larkID, i, got.Domains)
		}
	}
	return ""
}

// isoRoutingMap returns a copy of the in-memory domain -> Owner routing map.
func isoRoutingMap(o *IO) map[string]Owner {
	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	out := make(map[string]Owner, len(o.domainUser))
	for domain, owner := range o.domainUser {
		out[domain] = owner
	}
	return out
}

// isoCheckRoutingMap asserts the in-memory routing map still mirrors
// domain_user EXACTLY: every domain maps to the (App_ID, open_id) pair the
// database says owns it, with no ghost route left behind and none lost
// (requirement 4.9). Since the map was loaded by Init and every later domain
// write went through this IO, an exact mirror is the invariant — and it is where
// a cross-App leak would show up as an owner with the wrong App_ID.
func isoCheckRoutingMap(t *testing.T, fx *isoFixture) string {
	t.Helper()
	rows, err := fx.raw.QueryContext(context.Background(),
		`SELECT domain, app_id, lark_id FROM domain_user`)
	if err != nil {
		t.Fatalf("iso: read domain_user: %v", err)
	}
	defer func() { _ = rows.Close() }()

	want := map[string]Owner{}
	for rows.Next() {
		var domain, appID, larkID string
		if err := rows.Scan(&domain, &appID, &larkID); err != nil {
			t.Fatalf("iso: scan domain_user: %v", err)
		}
		want[domain] = Owner{AppID: appID, LarkID: larkID}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iso: iterate domain_user: %v", err)
	}
	if got := isoRoutingMap(fx.o); !reflect.DeepEqual(want, got) {
		return isoFailf("routing map = %v, want an exact mirror of domain_user %v (requirement 4.9)", got, want)
	}
	return ""
}

// isoCheckSnapshots compares two whole-database snapshots taken around a's
// write sequence and reports the first violation of the two-sided claim:
//
//   - structure and Schema_Version are untouched (no write may alter either);
//   - (b, u)'s rows in all SIX user tables are identical row by row and column
//     by column (requirements 4.10, 12.4) — the core claim;
//   - EVERY row not stamped with a's App_ID is identical, in all seven tables,
//     which is the whole-table form of the same claim (requirement 4.8).
func isoCheckSnapshots(before, after testutil.Snapshot, appIDA, appIDB, larkID string) string {
	if before.UserVersion != after.UserVersion {
		return isoFailf("user_version changed from %d to %d across writes under %q",
			before.UserVersion, after.UserVersion, appIDA)
	}
	for _, table := range isoUserTables {
		want := isoOwnedRows(before, table, appIDB, larkID)
		got := isoOwnedRows(after, table, appIDB, larkID)
		if !reflect.DeepEqual(want, got) {
			return isoFailf("%s: rows of (%q, %q) changed while writing under %q:\n before %v\n after  %v"+
				" (requirements 4.10, 12.4)", table, appIDB, larkID, appIDA, want, got)
		}
	}
	for _, tbl := range before.Tables {
		got, ok := after.Table(tbl.Name)
		if !ok {
			return isoFailf("%s: missing from the post-write snapshot", tbl.Name)
		}
		if tbl.Exists != got.Exists {
			return isoFailf("%s: exists %t before, %t after", tbl.Name, tbl.Exists, got.Exists)
		}
		if !reflect.DeepEqual(tbl.Columns, got.Columns) ||
			!reflect.DeepEqual(tbl.Indexes, got.Indexes) ||
			!reflect.DeepEqual(tbl.ForeignKeys, got.ForeignKeys) {
			return isoFailf("%s: structure changed across writes under %q", tbl.Name, appIDA)
		}
		wantRest := isoRowsExcludingApp(tbl.Rows, appIDA)
		gotRest := isoRowsExcludingApp(got.Rows, appIDA)
		if !reflect.DeepEqual(wantRest, gotRest) {
			return isoFailf("%s: rows NOT owned by %q changed:\n before %v\n after  %v (requirement 4.8)",
				tbl.Name, appIDA, wantRest, gotRest)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// The write sequence
// ---------------------------------------------------------------------------

// isoApplyOps replays a generated write sequence against ONE User_Key through
// the io layer, and asserts the ownership rules that make each step's outcome
// legitimate rather than merely tolerated:
//
//   - Bind of a domain owned by another User_Key must be refused with
//     db.ErrDomainBoundToOther (requirement 6.5); every other bind must succeed
//     (re-binding one's own domain is an idempotent success).
//   - RemoveDomain may report a deletion ONLY when this very User_Key owned the
//     domain: a domain of the same open_id under another App_ID must be
//     untouched and reported as "nothing deleted" (requirements 7.2, 7.3).
//   - block and language writes must simply succeed; they are idempotent and
//     scoped to the User_Key by construction.
//
// Any other error is a property violation, not an expected outcome, so it is
// reported instead of swallowed.
func isoApplyOps(ctx context.Context, fx *isoFixture, appID, larkID string, ops []testutil.UserOp, cov *isoCoverage) string {
	cov.ops += len(ops)
	for i, op := range ops {
		switch op.Kind {
		case testutil.UserOpBind:
			ownerApp, ownerLark, found, err := fx.d.SelectByDomain(ctx, op.Domain)
			if err != nil {
				return isoFailf("op %d: read current owner of %q: %v", i, op.Domain, err)
			}
			_, bindErr := fx.o.Bind(ctx, appID, larkID, op.Domain)
			otherOwner := found && (ownerApp != appID || ownerLark != larkID)
			if otherOwner {
				cov.refusedBinds++
			}
			switch {
			case otherOwner && !errors.Is(bindErr, db.ErrDomainBoundToOther):
				return isoFailf("op %d: Bind(%q) as (%q, %q) returned %v, want db.ErrDomainBoundToOther"+
					" — the domain belongs to (%q, %q) (requirement 6.5)",
					i, op.Domain, appID, larkID, bindErr, ownerApp, ownerLark)
			case !otherOwner && bindErr != nil:
				return isoFailf("op %d: Bind(%q) as (%q, %q): %v", i, op.Domain, appID, larkID, bindErr)
			}

		case testutil.UserOpUnbind:
			ownerApp, ownerLark, found, err := fx.d.SelectByDomain(ctx, op.Domain)
			if err != nil {
				return isoFailf("op %d: read current owner of %q: %v", i, op.Domain, err)
			}
			if found && (ownerApp != appID || ownerLark != larkID) {
				cov.blockedUnbind++
			}
			removed, err := fx.o.RemoveDomain(ctx, appID, larkID, op.Domain)
			if err != nil {
				return isoFailf("op %d: RemoveDomain(%q) as (%q, %q): %v", i, op.Domain, appID, larkID, err)
			}
			if removed && !(found && ownerApp == appID && ownerLark == larkID) {
				return isoFailf("op %d: RemoveDomain(%q) as (%q, %q) deleted a row owned by (%q, %q, found=%t)"+
					" (requirements 7.2, 7.3)", i, op.Domain, appID, larkID, ownerApp, ownerLark, found)
			}

		case testutil.UserOpQuickStart:
			if _, err := fx.o.BindDefault(ctx, appID, larkID); err != nil &&
				!errors.Is(err, ErrDefaultDomainUnavailable) {
				return isoFailf("op %d: BindDefault as (%q, %q): %v", i, appID, larkID, err)
			}

		case testutil.UserOpBlockAdd:
			if err := isoBlockAdd(ctx, fx.o, appID, larkID, op); err != nil {
				return isoFailf("op %d: block add %s %q as (%q, %q): %v",
					i, op.Block, op.Target, appID, larkID, err)
			}

		case testutil.UserOpBlockRemove:
			if err := isoBlockRemove(ctx, fx.o, appID, larkID, op); err != nil {
				return isoFailf("op %d: block remove %s %q as (%q, %q): %v",
					i, op.Block, op.Target, appID, larkID, err)
			}

		case testutil.UserOpSetLang:
			if err := fx.o.SetUserLang(ctx, appID, larkID, op.Lang, op.LangSource); err != nil {
				return isoFailf("op %d: SetUserLang(%q, %q) as (%q, %q): %v",
					i, op.Lang, op.LangSource, appID, larkID, err)
			}

		default:
			return isoFailf("op %d: unknown operation kind %q", i, op.Kind)
		}
	}
	return ""
}

// isoBlockAdd dispatches one generated block-add to the io entry point of its
// category.
func isoBlockAdd(ctx context.Context, o *IO, appID, larkID string, op testutil.UserOp) error {
	var err error
	switch op.Block {
	case testutil.UserBlockSender:
		_, err = o.BlockSender(ctx, appID, larkID, op.Target)
	case testutil.UserBlockDomain:
		_, err = o.BlockDomain(ctx, appID, larkID, op.Target)
	case testutil.UserBlockReceiver:
		_, err = o.BlockReceiver(ctx, appID, larkID, op.Target)
	default:
		err = fmt.Errorf("unknown block kind %q", op.Block)
	}
	return err
}

// isoBlockRemove dispatches one generated block-remove to the io entry point of
// its category. The removed flag is deliberately ignored: whether a row existed
// is not what this property is about — that a's removal cannot reach b's
// identically-named row is, and that is asserted on the snapshots.
func isoBlockRemove(ctx context.Context, o *IO, appID, larkID string, op testutil.UserOp) error {
	var err error
	switch op.Block {
	case testutil.UserBlockSender:
		_, err = o.RemoveBlockSender(ctx, appID, larkID, op.Target)
	case testutil.UserBlockDomain:
		_, err = o.RemoveBlockDomain(ctx, appID, larkID, op.Target)
	case testutil.UserBlockReceiver:
		_, err = o.RemoveBlockReceiver(ctx, appID, larkID, op.Target)
	default:
		err = fmt.Errorf("unknown block kind %q", op.Block)
	}
	return err
}

// ---------------------------------------------------------------------------
// Derived component (c): an App_ID absent from the database
// ---------------------------------------------------------------------------

// isoAbsentAppID returns a valid App_ID that occurs neither in the
// configuration nor anywhere in the database, so an App configured with it must
// start from an empty data set (requirement 4.13). It is derived from
// db.AppIDsInUse — the same union the startup Orphan_App_ID check uses — so it
// cannot accidentally collide with a generated landmark App_ID.
func isoAbsentAppID(ctx context.Context, t *testing.T, fx *isoFixture, appIDA, appIDB string) string {
	t.Helper()
	inUse, err := fx.d.AppIDsInUse(ctx)
	if err != nil {
		t.Fatalf("iso: AppIDsInUse: %v", err)
	}
	taken := map[string]bool{appIDA: true, appIDB: true}
	for _, id := range inUse {
		taken[id] = true
	}
	for i := 0; ; i++ {
		candidate := fmt.Sprintf("absent-%d", i)
		if !taken[candidate] {
			return candidate
		}
	}
}

// isoCheckRenamedApp is derived component (c): the App that used to be appIDA
// is reconfigured under an App_ID absent from the database, on the SAME
// database. It must then read an entirely EMPTY data set, and appIDA's rows must
// survive untouched (requirement 4.13) — data follows the App_ID, and an App_ID
// that matches nothing inherits nothing.
func isoCheckRenamedApp(ctx context.Context, t *testing.T, fx *isoFixture, appIDA, appIDB, larkID string, after testutil.Snapshot) string {
	t.Helper()
	absent := isoAbsentAppID(ctx, t, fx, appIDA, appIDB)

	cfg := isoLoadConfig(t, fx.dir, absent, appIDB)
	renamed := newIOOn(t, cfg, fx.d)
	if err := renamed.Init(ctx); err != nil {
		t.Fatalf("iso: Init of the renamed App: %v", err)
	}

	view, err := isoReadUser(ctx, renamed, absent, larkID)
	if err != nil {
		return isoFailf("renamed App %q: reads failed: %v", absent, err)
	}
	if !reflect.DeepEqual(view, isoUserView{}) {
		return isoFailf("renamed App %q read %+v for open_id %q, want an empty data set"+
			" (requirement 4.13)", absent, view, larkID)
	}

	final := testutil.SnapshotAllTables(t, fx.raw)
	if !after.Equal(final) {
		return isoFailf("reading as the renamed App %q changed the database:\n%s", absent, after.Diff(final))
	}
	for _, table := range isoUserTables {
		want := isoOwnedRows(after, table, appIDA, larkID)
		got := isoOwnedRows(final, table, appIDA, larkID)
		if !reflect.DeepEqual(want, got) {
			return isoFailf("%s: rows of (%q, %q) changed after renaming its App_ID to %q:\n before %v\n after %v"+
				" (requirement 4.13)", table, appIDA, larkID, absent, want, got)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Property 1: the core claim plus derived components (a), (b) and (c)
// ---------------------------------------------------------------------------

// TestIsoCrossAppUserDataIsolationProperty is Property 1, the whole of it: an
// arbitrary write sequence applied to (a, u) leaves (b, u)'s six tables
// byte-identical and leaves every read issued as (b, u) returning exactly (b,
// u)'s own rows. Derived component (b) needs a different input space — a
// generated invalid App_ID instead of a write sequence — so it is a second
// property registered on the same gopter.Properties, below.
//
// One sample: build a two-App world for the generated App_ID pair, seed BOTH
// User_Keys of the generated open_id, read b's side once (which also populates
// b's block-cache entries), snapshot the whole database, replay the generated
// sequence as (a, u), snapshot again, then check
//
//	the two snapshots      — b's rows and every non-a row are unchanged;
//	b's reads              — unchanged, and exactly b's own rows;
//	a's reads              — exactly a's own rows, strictly ascending (a);
//	the routing map        — still an exact mirror of domain_user;
//	the renamed App        — empty data set, a's rows intact (c).
//
// Validates: Requirements 4.7, 4.8, 4.10, 4.11, 4.13, 4.14, 6.10, 7.2, 7.3,
// 12.1, 12.2, 12.3, 12.4, 12.8
//
// Feature: multi-app-support, Property 1: 对于任意两个不同的 App_ID a ≠ b、任意 open_id u、以及任意一串通过公开 API 施加于 (a, u) 的写操作序列（绑定 / 解绑 / 快速开始 / 增删三类屏蔽项 / 设置语言偏好），(b, u) 名下 domain_user、default_domain、block_sender、block_domain、block_receiver、user_settings 六张表的行数与每一列的取值都与序列执行之前逐行相等；且以 (b, u) 发起的任何读取（域名列表、默认域名、三类屏蔽名单、语言偏好、广播权限判定）返回的结果集不含任何 a 名下的行。
func TestIsoCrossAppUserDataIsolationProperty(t *testing.T) {
	// Derived component (b) is only as strong as its list of operations. The list
	// is therefore checked against the source before any sample runs: every
	// exported *db.DB method is either on it (it takes an App_ID) or classified,
	// with a reason, as not App-scoped; every exported *io.IO method that takes an
	// App_ID is on one of the two io lists (requirements 2.31 / 3.32 of
	// multi-app-support-remediation).
	t.Run("invalid-App_ID list covers every App-scoped method", func(t *testing.T) {
		dbSurface := isoScanSurface("db", "DB", isoParsePackage(t, "internal/db"))
		ioSurface := isoScanSurface("io", "IO", isoParsePackage(t, "internal/io"))
		if n := len(dbSurface.appScoped); n < isoMinDBGatedOps {
			t.Fatalf("the scan of internal/db found %d exported *DB method(s) with an App_ID parameter,"+
				" want at least %d: the scanner no longer sees the data layer", n, isoMinDBGatedOps)
		}
		for _, gap := range isoGateListGaps(dbSurface, isoOpNames(isoDBGatedOps), isoDBNotAppScoped, true) {
			t.Error(gap)
		}
		for _, gap := range isoGateListGaps(ioSurface, isoOpNames(isoIOGatedOps, isoIORefusedEarlyOps), isoIONotAppScoped, false) {
			t.Error(gap)
		}
		for _, gap := range isoOwnCtxGaps([]isoSurface{dbSurface, ioSurface},
			isoDBGatedOps, isoIOGatedOps, isoIORefusedEarlyOps) {
			t.Error(gap)
		}
		t.Logf("invalid-App_ID list: %d db operations (source: %d exported *db.DB methods with an"+
			" App_ID parameter, %d without one, all classified); %d io pass-throughs + %d io methods"+
			" refused before the db layer (source: %d exported *io.IO methods with an App_ID parameter)",
			len(isoDBGatedOps), len(dbSurface.appScoped), len(dbSurface.unscoped),
			len(isoIOGatedOps), len(isoIORefusedEarlyOps), len(ioSurface.appScoped))
	})

	properties := gopter.NewProperties(isoParams())
	var cov isoCoverage
	defer cov.log(t)

	properties.Property("writes under one App leave the other App's rows and reads untouched", prop.ForAll(
		func(pair testutil.AppIDPair, openID string, ops []testutil.UserOp) string {
			appIDA, appIDB := pair.A, pair.B
			ctx := context.Background()
			cov.samples++

			fx := isoNewFixture(t, appIDA, appIDB)
			defer fx.close()

			isoSeedOwner(ctx, t, fx.d, appIDA, openID, isoOwnDomainA, isoDefaultParentA, "zh", db.LangSourceAuto)
			isoSeedOwner(ctx, t, fx.d, appIDB, openID, isoOwnDomainB, isoDefaultParentB, "en", db.LangSourceManual)
			// The shared domain belongs to B, so A's generated binds and unbinds
			// of it are the cross-App collision cases (requirements 6.5, 7.2, 7.3).
			if err := fx.d.InsertDomain(ctx, isoSharedDomain, appIDB, openID); err != nil {
				t.Fatalf("iso: seed shared domain: %v", err)
			}
			if err := fx.o.Init(ctx); err != nil {
				t.Fatalf("iso: Init: %v", err)
			}

			// Read B's side first: it is the pre-state of the read assertions and
			// it fills B's block-cache entries, so A's later invalidations have
			// something to (not) disturb (requirements 12.2, 12.3).
			beforeView, err := isoReadUser(ctx, fx.o, appIDB, openID)
			if err != nil {
				return isoFailf("pre-read as (%q, %q): %v", appIDB, openID, err)
			}
			if msg := isoCheckView(t, fx.raw, appIDB, openID, "pre-read", beforeView); msg != "" {
				return msg
			}

			before := testutil.SnapshotAllTables(t, fx.raw)
			if msg := isoApplyOps(ctx, fx, appIDA, openID, ops, &cov); msg != "" {
				return msg
			}
			after := testutil.SnapshotAllTables(t, fx.raw)

			if msg := isoCheckSnapshots(before, after, appIDA, appIDB, openID); msg != "" {
				return msg
			}

			afterView, err := isoReadUser(ctx, fx.o, appIDB, openID)
			if err != nil {
				return isoFailf("post-read as (%q, %q): %v", appIDB, openID, err)
			}
			if !reflect.DeepEqual(beforeView, afterView) {
				return isoFailf("reads as (%q, %q) changed across writes under %q: %+v -> %+v"+
					" (requirements 4.7, 12.3, 12.4)", appIDB, openID, appIDA, beforeView, afterView)
			}
			if msg := isoCheckView(t, fx.raw, appIDB, openID, "post-read", afterView); msg != "" {
				return msg
			}

			// Derived (a): A's own reads see exactly A's rows, ascending.
			ownView, err := isoReadUser(ctx, fx.o, appIDA, openID)
			if err != nil {
				return isoFailf("read as (%q, %q): %v", appIDA, openID, err)
			}
			if msg := isoCheckView(t, fx.raw, appIDA, openID, "writer read", ownView); msg != "" {
				return msg
			}

			if msg := isoCheckRoutingMap(t, fx); msg != "" {
				return msg
			}

			// Derived (c): the same database read by an App whose App_ID matches
			// nothing in it.
			return isoCheckRenamedApp(ctx, t, fx, appIDA, appIDB, openID, after)
		},
		testutil.GenAppIDPair(),
		testutil.GenOpenID(),
		testutil.GenUserOpSequence(),
	))

	// -----------------------------------------------------------------------
	// Derived component (b): an invalid App_ID reaches nothing.
	//
	// An App_ID that is empty, blank, uppercase, dotted, over-long or non-ASCII
	// is rejected with db.ErrInvalidAppID by every App-scoped db operation —
	// every exported *db.DB method that takes an App_ID (isoDBGatedOps, 22 of
	// them; the subtest at the top of this test enumerates them from
	// internal/db's source and fails if the list misses one) — and by every io
	// method that hands the App_ID straight through to one of them
	// (isoIOGatedOps). The rejection costs nothing: the operation returns
	// without ever consulting its context, so no statement was issued
	// (isoCtxProbe), the database is byte-identical afterwards and the
	// in-memory routing map is unchanged (requirements 4.11, 4.14).
	//
	// The only App_ID-taking io methods not on that list, BindDefault and
	// StartBroadcast, resolve the App in the configuration / registry first; an
	// invalid App_ID is never configured, so they refuse it one step earlier with
	// ErrAppNotConfigured (isoIORefusedEarlyOps) — and change nothing either.
	//
	// The two seeded User_Keys and the two seeded broadcast jobs are what makes
	// "unchanged" meaningful: the invalid calls target real domains, real block
	// targets and a real request_id that DO exist under valid App_IDs, so a gate
	// that ran the SQL anyway would find something to delete, insert or move and
	// the snapshot comparison would catch it.
	// -----------------------------------------------------------------------

	properties.Property("an invalid App_ID is rejected and changes nothing", prop.ForAll(
		func(pair testutil.AppIDPair, openID, bad string) string {
			appIDA, appIDB := pair.A, pair.B
			ctx := context.Background()

			fx := isoNewFixture(t, appIDA, appIDB)
			defer fx.close()

			isoSeedOwner(ctx, t, fx.d, appIDA, openID, isoOwnDomainA, isoDefaultParentA, "zh", db.LangSourceAuto)
			isoSeedOwner(ctx, t, fx.d, appIDB, openID, isoOwnDomainB, isoDefaultParentB, "en", db.LangSourceManual)
			if err := fx.d.InsertDomain(ctx, isoSharedDomain, appIDB, openID); err != nil {
				t.Fatalf("iso: seed shared domain: %v", err)
			}
			isoSeedBroadcastJobs(ctx, t, fx.d, appIDA, appIDB)
			if err := fx.o.Init(ctx); err != nil {
				t.Fatalf("iso: Init: %v", err)
			}

			before := testutil.SnapshotAllTables(t, fx.raw)
			mapBefore := isoRoutingMap(fx.o)

			for _, call := range isoInvalidCalls(ctx, fx, bad, openID) {
				if msg := isoCheckRefusal(call, bad, db.ErrInvalidAppID, "db.ErrInvalidAppID"); msg != "" {
					return msg
				}
			}
			for _, call := range isoRefusedEarlyCalls(ctx, fx, bad, openID) {
				if msg := isoCheckRefusal(call, bad, ErrAppNotConfigured, "io.ErrAppNotConfigured"); msg != "" {
					return msg
				}
			}

			if after := testutil.SnapshotAllTables(t, fx.raw); !before.Equal(after) {
				return isoFailf("rejected calls with App_ID %q changed the database:\n%s",
					bad, before.Diff(after))
			}
			if mapAfter := isoRoutingMap(fx.o); !reflect.DeepEqual(mapBefore, mapAfter) {
				return isoFailf("rejected calls with App_ID %q changed the routing map: %v -> %v"+
					" (requirement 4.11)", bad, mapBefore, mapAfter)
			}
			return ""
		},
		testutil.GenAppIDPair(),
		testutil.GenOpenID(),
		testutil.GenInvalidAppID(),
	))

	properties.TestingRun(t)
}

// ---------------------------------------------------------------------------
// Derived component (b): the helpers
// ---------------------------------------------------------------------------

// isoMinDBGatedOps is the floor on the number of exported *db.DB methods with an
// App_ID parameter the source scan must find: the 22 of requirement 2.31 of
// multi-app-support-remediation. Without it a scanner that silently parsed
// nothing and a list that silently shrank to nothing would agree with each
// other.
const isoMinDBGatedOps = 22

// isoCall is one attempted operation carried out with an invalid App_ID, paired
// with the error it produced and with how many times it consulted the context
// it was handed. probed is false for an operation that takes no context of its
// own, for which that count carries no information.
type isoCall struct {
	name    string
	err     error
	ctxUses int64
	probed  bool
}

// isoGatedOp is one entry of an invalid-App_ID list: the name a failure reports
// ("db.<Method>" / "io.<Method>", matched by the source scan) and a closure that
// performs the operation with the App_ID bad under ctx.
//
// Every value a closure passes alongside bad is VALID — a real domain, a real
// address, a known language source, a terminal broadcast status — so the only
// possible reason for a rejection is the App_ID itself. The probe self-check
// (TestIsoInvalidAppIDListSelfCheck) proves it: handed a VALID App_ID instead,
// every probed closure gets past the gate and issues its SQL.
//
// ownCtx marks an operation that takes no context parameter: it runs its db
// call under an independent bounded context, which the probe cannot see. Its
// "no SQL" evidence is the entry of the db method it passes through to, plus the
// whole-database snapshot.
type isoGatedOp struct {
	name   string
	ownCtx bool
	run    func(ctx context.Context, fx *isoFixture, bad, larkID string) error
}

// isoDBGatedOps is every App-scoped db operation: one entry per exported *db.DB
// method that takes an App_ID parameter, which is exactly the set requireAppID
// gates. Requirement 4.11 is a statement about the data layer's own gate, so the
// db layer is called directly. Completeness is not a matter of care: the
// "covers every App-scoped method" subtest of
// TestIsoCrossAppUserDataIsolationProperty enumerates the methods from
// internal/db's source and fails on any method missing here, any entry that
// names no such method, and any exported method that is neither here nor in
// isoDBNotAppScoped.
//
// The first 19 entries are the list requirement 3.32 freezes
// (preservation_test.go pins their names); the three broadcast transitions
// MarkBroadcastRunning / MarkBroadcastFailed / FinishBroadcast were added by
// requirement 2.31, which is what first executes their requireAppID early
// returns.
var isoDBGatedOps = []isoGatedOp{
	{name: "db.InsertDomain", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		return fx.d.InsertDomain(ctx, isoUnusedDomain, bad, larkID)
	}},
	{name: "db.SetUserLang", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		return fx.d.SetUserLang(ctx, bad, larkID, "zh", db.LangSourceManual)
	}},
	{name: "db.InsertBlockSender", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		return fx.d.InsertBlockSender(ctx, bad, larkID, isoSharedSender)
	}},
	{name: "db.InsertBlockDomain", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		return fx.d.InsertBlockDomain(ctx, bad, larkID, isoSharedDomainT)
	}},
	{name: "db.InsertBlockReceiver", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		return fx.d.InsertBlockReceiver(ctx, bad, larkID, isoSharedReceiver)
	}},
	{name: "db.DeleteDomainOwned", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.DeleteDomainOwned(ctx, isoSharedDomain, bad, larkID)
		return err
	}},
	{name: "db.SelectUserDomains", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.SelectUserDomains(ctx, bad, larkID)
		return err
	}},
	{name: "db.CountDomainsByApp", run: func(ctx context.Context, fx *isoFixture, bad, _ string) error {
		_, err := fx.d.CountDomainsByApp(ctx, bad)
		return err
	}},
	{name: "db.SelectAllUniqueLarkIDs", run: func(ctx context.Context, fx *isoFixture, bad, _ string) error {
		_, err := fx.d.SelectAllUniqueLarkIDs(ctx, bad)
		return err
	}},
	{name: "db.BindDefaultDomainTx", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.BindDefaultDomainTx(ctx, bad, larkID, isoDefaultParentA)
		return err
	}},
	{name: "db.DeleteBlockSenderOwned", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.DeleteBlockSenderOwned(ctx, bad, larkID, isoSharedSender)
		return err
	}},
	{name: "db.DeleteBlockDomainOwned", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.DeleteBlockDomainOwned(ctx, bad, larkID, isoSharedDomainT)
		return err
	}},
	{name: "db.DeleteBlockReceiverOwned", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.DeleteBlockReceiverOwned(ctx, bad, larkID, isoSharedReceiver)
		return err
	}},
	{name: "db.SelectUserBlockSender", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.SelectUserBlockSender(ctx, bad, larkID)
		return err
	}},
	{name: "db.SelectUserBlockDomain", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.SelectUserBlockDomain(ctx, bad, larkID)
		return err
	}},
	{name: "db.SelectUserBlockReceiver", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.d.SelectUserBlockReceiver(ctx, bad, larkID)
		return err
	}},
	{name: "db.GetUserLang", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, _, _, err := fx.d.GetUserLang(ctx, bad, larkID)
		return err
	}},
	{name: "db.CreateBroadcastJob", run: func(ctx context.Context, fx *isoFixture, bad, _ string) error {
		_, _, err := fx.d.CreateBroadcastJob(ctx, bad, isoBroadcastReqID, isoBroadcastMsg)
		return err
	}},
	{name: "db.GetBroadcast", run: func(ctx context.Context, fx *isoFixture, bad, _ string) error {
		_, err := fx.d.GetBroadcast(ctx, bad, isoBroadcastReqID)
		return err
	}},
	// Requirement 2.31: the three broadcast transitions. Each targets the
	// request_id isoSeedBroadcastJobs left in the very state the transition acts
	// on (pending for the first two, running for the third), and FinishBroadcast
	// is handed a TERMINAL status, so its own status check cannot be what
	// refuses it.
	{name: "db.MarkBroadcastRunning", run: func(ctx context.Context, fx *isoFixture, bad, _ string) error {
		_, err := fx.d.MarkBroadcastRunning(ctx, bad, isoBroadcastReqID)
		return err
	}},
	{name: "db.MarkBroadcastFailed", run: func(ctx context.Context, fx *isoFixture, bad, _ string) error {
		_, err := fx.d.MarkBroadcastFailed(ctx, bad, isoBroadcastReqID, "iso summary")
		return err
	}},
	{name: "db.FinishBroadcast", run: func(ctx context.Context, fx *isoFixture, bad, _ string) error {
		_, err := fx.d.FinishBroadcast(ctx, bad, isoBroadcastReqID, db.BroadcastStatusDone, 1, 1, 0, "iso summary")
		return err
	}},
}

// isoDBNotAppScoped classifies every exported *db.DB method that takes NO App_ID,
// each with the reason it is legitimately outside requireAppID's reach. The
// completeness subtest requires every such method to be named here, so a new
// whole-database operation cannot appear without someone writing down why it
// needs no App_ID. The source-level SQL guard (internal/db/sql_source_test.go,
// sqlsrcExempt) grants the same four cross-App reads their exemption for the
// same requirements.
var isoDBNotAppScoped = map[string]string{
	"db.AppIDsInUse": "the Orphan_App_ID check needs the union of app_id over every" +
		" table in the database, so it cannot be narrowed to one App (requirement 5.10)",
	"db.SelectAllDomainUser": "loads the whole domain -> Owner routing map; app_id is a" +
		" result column, not a filter (requirement 4.9)",
	"db.RecoverInterruptedBroadcasts": "startup recovery must scan the jobs of every App_ID," +
		" Orphans included (requirement 10.8)",
	"db.SelectByDomain": "domain is the whole-database primary key, and the InsertDomain" +
		" read-back must see another App's owner to report the conflict (main spec 6.4 / 6.5, 4.1)",
	"db.CountAllDomains": "whole-database domain count behind io.GetAllDomainCount;" +
		" it reads no row of any one App",
	"db.Checkpoint": "WAL checkpoint (requirement 11.7); reads and writes no row",
	"db.Close":      "closes the connection pool (requirement 11.7); reads and writes no row",
}

// isoIONotAppScoped classifies the App_ID-taking io functions outside *IO's
// method set. The io side is checked one way only — every App_ID-taking *IO
// method must be on isoIOGatedOps or isoIORefusedEarlyOps, while *IO's other
// methods (lifecycle, wiring, whole-database stats) need no entry — because the
// data-layer gate requirement 4.11 speaks of is db's, which is classified in
// full above.
var isoIONotAppScoped = map[string]string{
	"io.(AppRegistry).Get": "in-memory registry lookup by byte-equal App_ID (requirement 4.14);" +
		" issues no SQL, and an App_ID that fails requirement 2.1 can never have been registered," +
		" so it resolves to nothing",
}

// isoIOGatedOps are the io pass-throughs: the io methods that hand the App_ID
// to one of the isoDBGatedOps methods. They are what the channel layer actually
// calls, and they must propagate the same rejection rather than swallow it.
// io.GetBroadcast takes no context (it runs db.GetBroadcast under its own
// bounded context), hence ownCtx.
var isoIOGatedOps = []isoGatedOp{
	{name: "io.Bind", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.Bind(ctx, bad, larkID, isoUnusedDomain)
		return err
	}},
	{name: "io.RemoveDomain", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.RemoveDomain(ctx, bad, larkID, isoSharedDomain)
		return err
	}},
	{name: "io.GetUserDomains", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.GetUserDomains(ctx, bad, larkID)
		return err
	}},
	{name: "io.BlockSender", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.BlockSender(ctx, bad, larkID, isoSharedSender)
		return err
	}},
	{name: "io.BlockDomain", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.BlockDomain(ctx, bad, larkID, isoSharedDomainT)
		return err
	}},
	{name: "io.BlockReceiver", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.BlockReceiver(ctx, bad, larkID, isoSharedReceiver)
		return err
	}},
	{name: "io.RemoveBlockSender", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.RemoveBlockSender(ctx, bad, larkID, isoSharedSender)
		return err
	}},
	{name: "io.RemoveBlockDomain", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.RemoveBlockDomain(ctx, bad, larkID, isoSharedDomainT)
		return err
	}},
	{name: "io.RemoveBlockReceiver", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.RemoveBlockReceiver(ctx, bad, larkID, isoSharedReceiver)
		return err
	}},
	{name: "io.GetBlockedSenders", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.GetBlockedSenders(ctx, bad, larkID)
		return err
	}},
	{name: "io.GetBlockedDomains", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.GetBlockedDomains(ctx, bad, larkID)
		return err
	}},
	{name: "io.GetBlockedReceivers", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.GetBlockedReceivers(ctx, bad, larkID)
		return err
	}},
	{name: "io.SetUserLang", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		return fx.o.SetUserLang(ctx, bad, larkID, "zh", db.LangSourceManual)
	}},
	{name: "io.GetUserLang", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, _, _, err := fx.o.GetUserLang(ctx, bad, larkID)
		return err
	}},
	{name: "io.GetBroadcast", ownCtx: true, run: func(_ context.Context, fx *isoFixture, bad, _ string) error {
		_, err := fx.o.GetBroadcast(bad, isoBroadcastReqID)
		return err
	}},
}

// isoIORefusedEarlyOps are the App_ID-taking io methods that are NOT
// pass-throughs: they resolve the App first — BindDefault its allocation parent
// in the configuration, StartBroadcast its runtime in the registry (requirement
// 10.11) — and an App_ID that fails requirement 2.1 can never be configured or
// registered, so they refuse it with ErrAppNotConfigured before any db call.
// Component (b) asserts exactly that, which is what keeps this classification
// from being an unchecked excuse for leaving them off isoIOGatedOps.
var isoIORefusedEarlyOps = []isoGatedOp{
	{name: "io.BindDefault", run: func(ctx context.Context, fx *isoFixture, bad, larkID string) error {
		_, err := fx.o.BindDefault(ctx, bad, larkID)
		return err
	}},
	{name: "io.StartBroadcast", ownCtx: true, run: func(_ context.Context, fx *isoFixture, bad, _ string) error {
		_, err := fx.o.StartBroadcast(bad, isoBroadcastReqID, isoBroadcastMsg)
		return err
	}},
}

// isoCtxProbe is the context every operation of an invalid-App_ID list runs
// under. It counts every consultation — Deadline, Done, Err, Value — and passes
// each through to its parent unchanged.
//
// It is what turns "no SQL runs" from a claim into an observation. database/sql
// consults the caller's context before every statement it issues:
// (*sql.DB).conn — behind ExecContext, QueryContext, QueryRowContext, BeginTx,
// Conn and prepared statements — and (*sql.Tx).grabConn — behind every
// statement inside a transaction — both select on ctx.Done() before touching a
// connection. requireAppID never looks at the context. So an operation that
// returns having consulted its context zero times issued no statement with it;
// a write issued any other way would still show up in the whole-database
// snapshot comparison. TestIsoInvalidAppIDListSelfCheck proves the probe is
// live: with a VALID App_ID every probed operation consults it.
//
// The counter is atomic because a driver may watch ctx.Done() from a goroutine
// of its own while a statement runs.
type isoCtxProbe struct {
	context.Context
	uses atomic.Int64
}

func (p *isoCtxProbe) Deadline() (time.Time, bool) { p.uses.Add(1); return p.Context.Deadline() }
func (p *isoCtxProbe) Done() <-chan struct{}       { p.uses.Add(1); return p.Context.Done() }
func (p *isoCtxProbe) Err() error                  { p.uses.Add(1); return p.Context.Err() }
func (p *isoCtxProbe) Value(key any) any           { p.uses.Add(1); return p.Context.Value(key) }

// isoRunOps performs every op of every list with the App_ID bad, each under a
// fresh isoCtxProbe derived from ctx, and collects the outcomes in list order.
func isoRunOps(ctx context.Context, fx *isoFixture, bad, larkID string, lists ...[]isoGatedOp) []isoCall {
	var calls []isoCall
	for _, ops := range lists {
		for _, op := range ops {
			probe := &isoCtxProbe{Context: ctx}
			err := op.run(probe, fx, bad, larkID)
			calls = append(calls, isoCall{name: op.name, err: err, ctxUses: probe.uses.Load(), probed: !op.ownCtx})
		}
	}
	return calls
}

// isoInvalidCalls performs every App-scoped db operation (isoDBGatedOps) and
// every io pass-through of one (isoIOGatedOps) with the invalid App_ID bad, and
// collects the outcomes. Every call it returns must fail with
// db.ErrInvalidAppID; preservation_test.go relies on that.
func isoInvalidCalls(ctx context.Context, fx *isoFixture, bad, larkID string) []isoCall {
	return isoRunOps(ctx, fx, bad, larkID, isoDBGatedOps, isoIOGatedOps)
}

// isoRefusedEarlyCalls performs the io methods of isoIORefusedEarlyOps with the
// invalid App_ID bad. Every call it returns must fail with ErrAppNotConfigured.
func isoRefusedEarlyCalls(ctx context.Context, fx *isoFixture, bad, larkID string) []isoCall {
	return isoRunOps(ctx, fx, bad, larkID, isoIORefusedEarlyOps)
}

// isoCheckRefusal is component (b)'s judgement of one call: it must have failed
// with want (named wantName in the report) AND, when probed, must have returned
// without consulting its context — i.e. before issuing any statement
// (requirement 4.11). Both halves are reported together, so a gate that was
// removed shows up as "returned <nil> after consulting its context N times".
func isoCheckRefusal(call isoCall, bad string, want error, wantName string) string {
	refused := errors.Is(call.err, want)
	silent := !call.probed || call.ctxUses == 0
	if refused && silent {
		return ""
	}
	return isoFailf("%s with App_ID %q returned %v after consulting its context %d time(s);"+
		" want %s with the context never consulted, i.e. rejected before any SQL (requirement 4.11)",
		call.name, bad, call.err, call.ctxUses, wantName)
}

// isoOpNames returns the names of every op of every list, in list order.
func isoOpNames(lists ...[]isoGatedOp) []string {
	var names []string
	for _, ops := range lists {
		for _, op := range ops {
			names = append(names, op.name)
		}
	}
	return names
}

// ---------------------------------------------------------------------------
// Derived component (b): the list's completeness, read from the source
// ---------------------------------------------------------------------------

// isoSurface is the exported surface of one package as isoScanSurface sees it.
// Every name is "<pkg>.<Func>" or "<pkg>.<Method>" (methods of the scanned
// receiver type) or "<pkg>.(<Recv>).<Method>" (methods of any other type), and
// every slice is sorted.
type isoSurface struct {
	// appScoped are the exported methods of the receiver type with an App_ID
	// parameter.
	appScoped []string
	// unscoped are the receiver type's other exported methods.
	unscoped []string
	// strays are exported package functions and exported methods of OTHER types
	// with an App_ID parameter: operations the lists could not name at all.
	strays []string
	// ctxless are the appScoped methods without a context.Context parameter:
	// the only ones an isoGatedOp may mark ownCtx (isoOwnCtxGaps).
	ctxless []string
}

// isoParsePackage parses the non-test .go files of the module directory dir
// (slash-separated, relative to the module root, e.g. "internal/db"), not
// descending into subdirectories. It fails the test if the directory holds no
// such file, so a mistyped directory cannot make the scan pass on nothing.
func isoParsePackage(t *testing.T, dir string) []*ast.File {
	t.Helper()
	root, files := testutil.ModuleSourceFiles(t)
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, file := range files {
		if path.Dir(file) != dir {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(file)), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("iso: parse %s: %v", file, err)
		}
		parsed = append(parsed, f)
	}
	if len(parsed) == 0 {
		t.Fatalf("iso: no non-test .go file under %s", dir)
	}
	return parsed
}

// isoIsAppIDParam reports whether a parameter name denotes an App_ID: appID,
// AppID, app_id and the like. Only parameters count — a method that RETURNS an
// app_id (SelectByDomain) is not thereby scoped to one.
func isoIsAppIDParam(name string) bool {
	return strings.EqualFold(strings.ReplaceAll(name, "_", ""), "appid")
}

// isoScanSurface classifies the exported functions and methods declared in
// files (one package, pkg) against the receiver type recv (pointer or value
// receiver alike).
func isoScanSurface(pkg, recv string, files []*ast.File) isoSurface {
	var s isoSurface
	for _, f := range files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || !fd.Name.IsExported() {
				continue
			}
			scoped, takesCtx := false, false
			for _, field := range fd.Type.Params.List {
				for _, n := range field.Names {
					if isoIsAppIDParam(n.Name) {
						scoped = true
					}
				}
				if sel, ok := field.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Context" {
					if x, ok := sel.X.(*ast.Ident); ok && x.Name == "context" {
						takesCtx = true
					}
				}
			}
			recvName := ""
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				expr := fd.Recv.List[0].Type
				if star, ok := expr.(*ast.StarExpr); ok {
					expr = star.X
				}
				if id, ok := expr.(*ast.Ident); ok {
					recvName = id.Name
				} else {
					recvName = "?"
				}
			}
			switch {
			case recvName == recv && scoped:
				s.appScoped = append(s.appScoped, pkg+"."+fd.Name.Name)
				if !takesCtx {
					s.ctxless = append(s.ctxless, pkg+"."+fd.Name.Name)
				}
			case recvName == recv:
				s.unscoped = append(s.unscoped, pkg+"."+fd.Name.Name)
			case scoped && recvName == "":
				s.strays = append(s.strays, pkg+"."+fd.Name.Name)
			case scoped:
				s.strays = append(s.strays, pkg+".("+recvName+")."+fd.Name.Name)
			}
		}
	}
	sort.Strings(s.appScoped)
	sort.Strings(s.unscoped)
	sort.Strings(s.strays)
	sort.Strings(s.ctxless)
	return s
}

// isoOwnCtxGaps returns one sentence per op whose ownCtx flag disagrees with
// the source, sorted; nil means they all agree. ownCtx exempts an op from the
// "no SQL" probe, so it is granted exactly to the App-scoped methods whose
// signature has no context.Context parameter — the probe could not see them —
// and to nothing that takes one.
func isoOwnCtxGaps(surfaces []isoSurface, lists ...[]isoGatedOp) []string {
	ctxless := make(map[string]bool)
	for _, s := range surfaces {
		for _, name := range s.ctxless {
			ctxless[name] = true
		}
	}
	var gaps []string
	for _, ops := range lists {
		for _, op := range ops {
			switch {
			case op.ownCtx && !ctxless[op.name]:
				gaps = append(gaps, fmt.Sprintf("%s is exempt from the context probe (ownCtx) but its"+
					" method takes a context.Context: probe it", op.name))
			case !op.ownCtx && ctxless[op.name]:
				gaps = append(gaps, fmt.Sprintf("%s takes no context.Context, so the probe cannot see it:"+
					" mark it ownCtx", op.name))
			}
		}
	}
	sort.Strings(gaps)
	return gaps
}

// isoGateListGaps compares a list of operation names with the scanned surface
// and returns one sentence per disagreement, sorted; nil means the list is
// complete and exact.
//
//   - every App-scoped method must be listed, and must not also be classified
//     as not App-scoped;
//   - every listed name must be an App-scoped method: not a method that takes
//     no App_ID, not a name that does not exist, and not listed twice;
//   - an App_ID-taking function outside the receiver's method set (a stray)
//     must be classified in notScoped with its reason;
//   - with classifyAll, every other exported method of the receiver must be
//     classified in notScoped too;
//   - every notScoped entry must name an exported method or stray that exists
//     (no stale reasons).
func isoGateListGaps(s isoSurface, listed []string, notScoped map[string]string, classifyAll bool) []string {
	scoped := make(map[string]bool, len(s.appScoped))
	for _, name := range s.appScoped {
		scoped[name] = true
	}
	unscoped := make(map[string]bool, len(s.unscoped))
	for _, name := range s.unscoped {
		unscoped[name] = true
	}
	onList := make(map[string]int, len(listed))
	for _, name := range listed {
		onList[name]++
	}

	var gaps []string
	for _, name := range s.appScoped {
		if onList[name] == 0 {
			gaps = append(gaps, fmt.Sprintf("%s takes an App_ID but is not on the invalid-App_ID list:"+
				" its requireAppID gate is never executed with an invalid App_ID", name))
		}
		if _, ok := notScoped[name]; ok {
			gaps = append(gaps, fmt.Sprintf("%s takes an App_ID but is classified as not App-scoped", name))
		}
	}
	for name, n := range onList {
		switch {
		case n > 1:
			gaps = append(gaps, fmt.Sprintf("%s is on the invalid-App_ID list %d times", name, n))
		case scoped[name]:
		case unscoped[name]:
			gaps = append(gaps, fmt.Sprintf("%s is on the invalid-App_ID list but takes no App_ID", name))
		default:
			gaps = append(gaps, fmt.Sprintf("%s is on the invalid-App_ID list but no such exported"+
				" method exists", name))
		}
	}
	strays := make(map[string]bool, len(s.strays))
	for _, name := range s.strays {
		strays[name] = true
		if _, ok := notScoped[name]; !ok {
			gaps = append(gaps, fmt.Sprintf("%s takes an App_ID outside the scanned receiver's method set:"+
				" no invalid-App_ID list can name it, so it needs a classification with its reason", name))
		}
	}
	if classifyAll {
		for _, name := range s.unscoped {
			if _, ok := notScoped[name]; !ok && onList[name] == 0 {
				gaps = append(gaps, fmt.Sprintf("%s takes no App_ID and is not classified: add it to the"+
					" not-App-scoped classification with the reason it needs none", name))
			}
		}
	}
	for name := range notScoped {
		if !unscoped[name] && !scoped[name] && !strays[name] {
			gaps = append(gaps, fmt.Sprintf("%s is classified as not App-scoped but no such exported"+
				" function or method exists", name))
		}
	}
	sort.Strings(gaps)
	return gaps
}

// ---------------------------------------------------------------------------
// Derived component (b): self-check (invariant RI7)
// ---------------------------------------------------------------------------

// TestIsoInvalidAppIDListSelfCheck proves the two judgements component (b) now
// rests on can FAIL, by calling them — not copies of them — on constructed
// violations:
//
//   - the completeness judgement (isoScanSurface + isoGateListGaps) reports an
//     entry removed from either list, a stale or misfiled entry and an
//     unclassified method, and its classifier sorts a synthetic package the
//     way its documentation says;
//   - the "no SQL" judgement (isoCtxProbe) is live: every probed operation of
//     both lists, handed a VALID App_ID, gets past the gate and consults its
//     context, so zero consultations under an invalid one is evidence, not a
//     probe that never counts anything.
//
// Validates: Requirements 2.31, 3.32 (multi-app-support-remediation)
func TestIsoInvalidAppIDListSelfCheck(t *testing.T) {
	dbSurface := isoScanSurface("db", "DB", isoParsePackage(t, "internal/db"))
	ioSurface := isoScanSurface("io", "IO", isoParsePackage(t, "internal/io"))
	dbListed := isoOpNames(isoDBGatedOps)
	ioListed := isoOpNames(isoIOGatedOps, isoIORefusedEarlyOps)

	without := func(names []string, drop int) []string {
		out := append([]string(nil), names[:drop]...)
		return append(out, names[drop+1:]...)
	}
	wantOneGap := func(t *testing.T, gaps []string, name string) {
		t.Helper()
		if len(gaps) != 1 || !strings.HasPrefix(gaps[0], name+" ") {
			t.Errorf("gaps = %q, want exactly one gap, naming %s", gaps, name)
		}
	}

	t.Run("the real lists are complete", func(t *testing.T) {
		// The baseline every mutation below departs from: if the real lists had
		// a gap, "exactly one gap" would be the wrong expectation.
		if gaps := isoGateListGaps(dbSurface, dbListed, isoDBNotAppScoped, true); gaps != nil {
			t.Fatalf("db gaps = %q, want none", gaps)
		}
		if gaps := isoGateListGaps(ioSurface, ioListed, isoIONotAppScoped, false); gaps != nil {
			t.Fatalf("io gaps = %q, want none", gaps)
		}
	})

	t.Run("every removed entry is reported", func(t *testing.T) {
		for i, name := range dbListed {
			wantOneGap(t, isoGateListGaps(dbSurface, without(dbListed, i), isoDBNotAppScoped, true), name)
		}
		for i, name := range ioListed {
			wantOneGap(t, isoGateListGaps(ioSurface, without(ioListed, i), isoIONotAppScoped, false), name)
		}
	})

	t.Run("stale, misfiled and duplicate entries are reported", func(t *testing.T) {
		wantOneGap(t, isoGateListGaps(dbSurface, append(dbListed[:len(dbListed):len(dbListed)],
			"db.NoSuchMethod"), isoDBNotAppScoped, true), "db.NoSuchMethod")
		wantOneGap(t, isoGateListGaps(dbSurface, append(dbListed[:len(dbListed):len(dbListed)],
			"db.AppIDsInUse"), isoDBNotAppScoped, true), "db.AppIDsInUse")
		wantOneGap(t, isoGateListGaps(dbSurface, append(dbListed[:len(dbListed):len(dbListed)],
			"db.MarkBroadcastRunning"), isoDBNotAppScoped, true), "db.MarkBroadcastRunning")
		wantOneGap(t, isoGateListGaps(ioSurface, append(ioListed[:len(ioListed):len(ioListed)],
			"io.GetAllDomainCount"), isoIONotAppScoped, false), "io.GetAllDomainCount")
	})

	t.Run("every unclassified or stale classification is reported", func(t *testing.T) {
		for name := range isoDBNotAppScoped {
			reduced := make(map[string]string, len(isoDBNotAppScoped))
			for k, v := range isoDBNotAppScoped {
				if k != name {
					reduced[k] = v
				}
			}
			wantOneGap(t, isoGateListGaps(dbSurface, dbListed, reduced, true), name)
		}
		stale := map[string]string{"db.NoSuchMethod": "stale"}
		for k, v := range isoDBNotAppScoped {
			stale[k] = v
		}
		wantOneGap(t, isoGateListGaps(dbSurface, dbListed, stale, true), "db.NoSuchMethod")

		// The io side: an unclassified stray and a stale io classification.
		wantOneGap(t, isoGateListGaps(ioSurface, ioListed, map[string]string{}, false), "io.(AppRegistry).Get")
		ioStale := map[string]string{"io.(AppRegistry).Gone": "stale"}
		for k, v := range isoIONotAppScoped {
			ioStale[k] = v
		}
		wantOneGap(t, isoGateListGaps(ioSurface, ioListed, ioStale, false), "io.(AppRegistry).Gone")
	})

	t.Run("a wrongly granted or missing probe exemption is reported", func(t *testing.T) {
		surfaces := []isoSurface{dbSurface, ioSurface}
		if gaps := isoOwnCtxGaps(surfaces, isoDBGatedOps, isoIOGatedOps, isoIORefusedEarlyOps); gaps != nil {
			t.Fatalf("gaps = %q, want none", gaps)
		}
		// Every op, flipped on its own, must be caught: granting the exemption
		// to a context-taking op would silence its probe, withdrawing it from a
		// context-less one would make its zero count look like evidence.
		for _, list := range [][]isoGatedOp{isoDBGatedOps, isoIOGatedOps, isoIORefusedEarlyOps} {
			for i := range list {
				mutated := append([]isoGatedOp(nil), list...)
				mutated[i].ownCtx = !mutated[i].ownCtx
				wantOneGap(t, isoOwnCtxGaps(surfaces, mutated), mutated[i].name)
			}
		}
	})

	t.Run("the classifier sorts a synthetic package as documented", func(t *testing.T) {
		const src = `package db

type DB struct{}
type Other struct{}

func (d *DB) Scoped(ctx context.Context, appID, larkID string) error { return nil }
func (d DB) ValueReceiver(app_id string)                             {}
func (d *DB) Unscoped(ctx context.Context) error                     { return nil }
func (d *DB) ReturnsAppID(domain string) (appID string, err error)   { return }
func (d *DB) unexported(appID string)                                {}
func (o *Other) Leak(AppID string)                                   {}
func (o *Other) Fine(x int)                                          {}
func Free(appId string)                                              {}
func FreeUnscoped(appIDs []string)                                   {}
func lower(appID string)                                             {}
`
		f, err := parser.ParseFile(token.NewFileSet(), "synthetic.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse synthetic source: %v", err)
		}
		got := isoScanSurface("db", "DB", []*ast.File{f})
		want := isoSurface{
			appScoped: []string{"db.Scoped", "db.ValueReceiver"},
			unscoped:  []string{"db.ReturnsAppID", "db.Unscoped"},
			strays:    []string{"db.(Other).Leak", "db.Free"},
			ctxless:   []string{"db.ValueReceiver"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("isoScanSurface = %+v, want %+v", got, want)
		}
		// A stray is a gap even when the lists are otherwise exact.
		gaps := isoGateListGaps(got, want.appScoped, map[string]string{
			"db.ReturnsAppID": "r", "db.Unscoped": "u",
		}, true)
		if len(gaps) != 2 || !strings.HasPrefix(gaps[0], "db.(Other).Leak ") || !strings.HasPrefix(gaps[1], "db.Free ") {
			t.Errorf("gaps = %q, want exactly the two strays", gaps)
		}
		// ... and is accepted once it is classified with a reason.
		if gaps := isoGateListGaps(got, want.appScoped, map[string]string{
			"db.ReturnsAppID": "r", "db.Unscoped": "u", "db.(Other).Leak": "l", "db.Free": "f",
		}, true); gaps != nil {
			t.Errorf("gaps = %q, want none once both strays are classified", gaps)
		}
	})

	t.Run("the probe sees every probed operation's SQL under a valid App_ID", func(t *testing.T) {
		ctx := context.Background()
		const appIDA, appIDB, openID = "iso-self-a", "iso-self-b", "ou_iso_self"
		fx := isoNewFixture(t, appIDA, appIDB)
		defer fx.close()

		isoSeedOwner(ctx, t, fx.d, appIDA, openID, isoOwnDomainA, isoDefaultParentA, "zh", db.LangSourceAuto)
		isoSeedOwner(ctx, t, fx.d, appIDB, openID, isoOwnDomainB, isoDefaultParentB, "en", db.LangSourceManual)
		if err := fx.d.InsertDomain(ctx, isoSharedDomain, appIDB, openID); err != nil {
			t.Fatalf("seed shared domain: %v", err)
		}
		isoSeedBroadcastJobs(ctx, t, fx.d, appIDA, appIDB)
		if err := fx.o.Init(ctx); err != nil {
			t.Fatalf("Init: %v", err)
		}

		probed := 0
		for _, call := range isoRunOps(ctx, fx, appIDA, openID, isoDBGatedOps, isoIOGatedOps, isoIORefusedEarlyOps) {
			if errors.Is(call.err, db.ErrInvalidAppID) || errors.Is(call.err, ErrAppNotConfigured) {
				t.Errorf("%s with the VALID App_ID %q was refused as an App_ID failure: %v", call.name, appIDA, call.err)
			}
			if !call.probed {
				continue
			}
			probed++
			if call.ctxUses == 0 {
				t.Errorf("%s with the VALID App_ID %q returned %v without consulting its context:"+
					" the probe would not have seen its SQL either", call.name, appIDA, call.err)
			}
		}
		if probed < len(isoDBGatedOps) {
			t.Errorf("probed %d operation(s), want at least the %d db operations", probed, len(isoDBGatedOps))
		}
	})
}
