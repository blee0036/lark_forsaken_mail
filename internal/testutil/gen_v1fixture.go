package testutil

// gen_v1fixture.go owns everything the migration properties need to build and
// inspect a *legacy (v1)* database — the shape the schema had before the
// multi-App migration added the `app_id` column:
//
//   - V1Fixture / GenV1Fixture — a randomly populated legacy database described
//     as data, including the TABLE-EXISTENCE MASK that requirement 5.12 needs
//     (a table missing from the old database must be created empty rather than
//     abort the migration).
//   - ApplyV1Fixture — creates the v1 schema and inserts the fixture rows into a
//     freshly opened *sql.DB.
//   - SnapshotAllTables — a comparable image of structure (`pragma table_info` /
//     `index_list` / `foreign_key_list`), `user_version` and every row of the
//     seven tables, which is what the atomicity (requirements 15.14, 15.18) and
//     idempotence (requirement 15.13) assertions compare.
//
// The v1 DDL is carried HERE, verbatim from the pre-migration
// `db.(*DB).initSchema`, on purpose: the migration hands schema creation over to
// the Migrator and `initSchema` disappears, yet the migration tests still have
// to be able to produce a v1 database to migrate FROM.
//
// The file depends on gopter and the standard library only — never on
// internal/db or internal/config, whose own tests import this package (the
// dependency would be an import cycle). That is why the broadcast status
// vocabulary and the seven table names are restated as literals here.
//
// `testing.TB` (not `*testing.T`) is used throughout so benchmarks can build
// fixtures too.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/leanovate/gopter"
)

// ---------------------------------------------------------------------------
// The legacy (v1) schema
// ---------------------------------------------------------------------------

// V1Tables lists the seven tables of requirement 5.4 in MIGRATION order:
// domain_user comes before default_domain because the migration filters
// default_domain against the already-copied domain_user (requirement 5.17); the
// remaining order is fixed so reports, logs and snapshots are reproducible.
// Treat it as read-only.
var V1Tables = []string{
	"domain_user", "default_domain",
	"block_sender", "block_domain", "block_receiver",
	"user_settings", "broadcast_job",
}

// V1BroadcastStatuses is the broadcast_job.status vocabulary (the five states of
// the pending -> running -> done|failed|interrupted machine). It is restated as
// literals rather than imported from internal/db, because internal/db's tests
// import this package. Treat it as read-only.
var V1BroadcastStatuses = []string{"pending", "running", "done", "failed", "interrupted"}

// v1TableDDL holds the legacy DDL of each table, copied VERBATIM from the
// pre-migration db.(*DB).initSchema. Statements are per-table so the existence
// mask can leave a table out entirely; domain_user carries its lookup index as a
// second statement.
var v1TableDDL = map[string][]string{
	"domain_user": {
		`CREATE TABLE IF NOT EXISTS domain_user (
    domain  TEXT PRIMARY KEY,
    lark_id TEXT NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS domain_user_lark_id_idx ON domain_user (lark_id)`,
	},
	"default_domain": {
		`CREATE TABLE IF NOT EXISTS default_domain (
    lark_id TEXT PRIMARY KEY,
    domain  TEXT NOT NULL UNIQUE,
    FOREIGN KEY (domain) REFERENCES domain_user (domain) ON DELETE CASCADE
)`,
	},
	"block_sender": {
		`CREATE TABLE IF NOT EXISTS block_sender (
    lark_id TEXT NOT NULL,
    target  TEXT NOT NULL,
    PRIMARY KEY (lark_id, target)
)`,
	},
	"block_domain": {
		`CREATE TABLE IF NOT EXISTS block_domain (
    lark_id TEXT NOT NULL,
    target  TEXT NOT NULL,
    PRIMARY KEY (lark_id, target)
)`,
	},
	"block_receiver": {
		`CREATE TABLE IF NOT EXISTS block_receiver (
    lark_id TEXT NOT NULL,
    target  TEXT NOT NULL,
    PRIMARY KEY (lark_id, target)
)`,
	},
	"user_settings": {
		`CREATE TABLE IF NOT EXISTS user_settings (
    lark_id     TEXT PRIMARY KEY,
    lang        TEXT NOT NULL DEFAULT '',
    lang_source TEXT NOT NULL DEFAULT ''
)`,
	},
	"broadcast_job": {
		`CREATE TABLE IF NOT EXISTS broadcast_job (
    request_id    TEXT PRIMARY KEY,
    message       TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'pending',
    total         INTEGER NOT NULL DEFAULT 0,
    sent          INTEGER NOT NULL DEFAULT 0,
    failed        INTEGER NOT NULL DEFAULT 0,
    error_summary TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL DEFAULT 0,
    updated_at    INTEGER NOT NULL DEFAULT 0
)`,
	},
}

// ---------------------------------------------------------------------------
// Fixture shape
// ---------------------------------------------------------------------------

// V1DomainUser is one legacy domain_user row: `domain` is the primary key, so
// domains are unique; `lark_id` repeats freely (one user, many domains).
type V1DomainUser struct {
	Domain string
	LarkID string
}

// V1DefaultDomain is one legacy default_domain row. v1 made `lark_id` the
// primary key and `domain` UNIQUE, and its foreign key only checked that the
// domain EXISTS in domain_user — never that it belonged to the same lark_id.
type V1DefaultDomain struct {
	LarkID string
	Domain string
	// Orphan marks a row whose (Domain, LarkID) has no matching
	// V1Fixture.DomainUser row (the domain is absent, or owned by another
	// lark_id), i.e. exactly the rows requirement 5.17 tells the migration to
	// drop.
	Orphan bool
}

// V1Block is one row of any of the three legacy block tables, whose primary key
// is the pair (lark_id, target).
type V1Block struct {
	LarkID string
	Target string
}

// V1UserSetting is one legacy user_settings row; `lark_id` is the primary key.
type V1UserSetting struct {
	LarkID     string
	Lang       string
	LangSource string
}

// V1BroadcastJob is one legacy broadcast_job row; `request_id` is the primary
// key (the multi-App schema widens that to (app_id, request_id)).
type V1BroadcastJob struct {
	RequestID    string
	Message      string
	Status       string
	Total        int
	Sent         int
	Failed       int
	ErrorSummary string
	CreatedAt    int64
	UpdatedAt    int64
}

// V1Fixture describes a complete legacy database: which of the seven tables
// exist, and the rows each existing table holds.
//
// A table named in Absent is NOT created at all and its row slice is empty, so
// "absent" and "present but empty" — the two cases requirements 5.12 and 5.9
// distinguish — never blur together. Every row slice already satisfies the v1
// key constraints, so ApplyV1Fixture never hits a uniqueness error.
type V1Fixture struct {
	// Absent lists the tables removed by the existence mask, in V1Tables order.
	Absent []string

	DomainUser    []V1DomainUser
	DefaultDomain []V1DefaultDomain
	BlockSender   []V1Block
	BlockDomain   []V1Block
	BlockReceiver []V1Block
	UserSettings  []V1UserSetting
	BroadcastJob  []V1BroadcastJob
}

// Has reports whether table exists in this legacy database.
func (f V1Fixture) Has(table string) bool {
	for _, name := range f.Absent {
		if name == table {
			return false
		}
	}
	return true
}

// RowCount returns how many rows the fixture puts into table — the `before`
// count the migration is expected to report. An absent table has 0 rows.
func (f V1Fixture) RowCount(table string) int {
	switch table {
	case "domain_user":
		return len(f.DomainUser)
	case "default_domain":
		return len(f.DefaultDomain)
	case "block_sender":
		return len(f.BlockSender)
	case "block_domain":
		return len(f.BlockDomain)
	case "block_receiver":
		return len(f.BlockReceiver)
	case "user_settings":
		return len(f.UserSettings)
	case "broadcast_job":
		return len(f.BroadcastJob)
	default:
		return 0
	}
}

// DroppedDefaultDomains returns the number of default_domain rows the migration
// must drop: those whose domain is absent from the new domain_user
// (requirement 5.17). When domain_user itself is missing from the old database
// every default_domain row qualifies, which falls out of the Orphan flags.
func (f V1Fixture) DroppedDefaultDomains() int {
	n := 0
	for _, row := range f.DefaultDomain {
		if row.Orphan {
			n++
		}
	}
	return n
}

// ExpectedAfter returns the row count table must have once the migration
// commits: equal to RowCount everywhere except default_domain, where the orphan
// rows are dropped (requirement 5.17).
func (f V1Fixture) ExpectedAfter(table string) int {
	if table == "default_domain" {
		return len(f.DefaultDomain) - f.DroppedDefaultDomains()
	}
	return f.RowCount(table)
}

// ---------------------------------------------------------------------------
// GenV1Fixture
// ---------------------------------------------------------------------------

const (
	// V1MaxRowsPerTable is the inclusive upper bound on the rows generated per
	// table; the lower bound is 0.
	V1MaxRowsPerTable = 20
	// V1MaxOrphanDefaultDomains is the inclusive upper bound on the generated
	// default_domain rows whose domain is missing from domain_user.
	V1MaxOrphanDefaultDomains = 10
	// v1MaxUsers is the inclusive upper bound on the number of distinct
	// open_ids one fixture draws from. Keeping it in the same order of
	// magnitude as V1MaxRowsPerTable makes both shapes frequent: a user owning
	// several domains (small pool) and a database of mostly single-domain users
	// (large pool).
	v1MaxUsers = 20
)

// GenV1Fixture generates a legacy (v1) database: each of the seven tables of
// requirement 5.4 holds 0..20 rows, 0..10 of the default_domain rows are
// orphans relative to domain_user (requirement 5.17), broadcast_job.status is
// drawn from the five state values, and an existence mask removes 0..7 tables
// so the "table missing from the old database" path (requirement 5.12) and the
// empty-database path (requirement 5.9) are both reachable.
//
// The mask is empty about half the time, so most samples still exercise a full
// seven-table copy; the other half spreads over 1..7 missing tables, which
// includes the all-seven-missing case a first start on an empty data directory
// produces.
//
// Values are deliberately awkward in places — empty strings, quotes, newlines,
// non-ASCII, long runs — because the migration copies them verbatim and a
// snapshot comparison must prove they came through unchanged.
//
// The one value the generator does NOT produce is an empty
// domain_user.lark_id: the target schema requires a non-empty lark_id there, so
// a legacy database holding one cannot be migrated at all (see v1DrawUsers).
// Every fixture this generator yields is one the migration is expected to carry
// over successfully; unmigratable legacy input belongs to the atomicity property
// (Property 8, task 6.8), which injects its failures explicitly.
//
// The generated value is a V1Fixture. Everything is drawn from the gopter RNG,
// so a fixture is reproducible from its seed. No shrinker is attached: shrinking
// a fixture would break the key and orphan invariants ApplyV1Fixture relies on.
func GenV1Fixture() gopter.Gen {
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(v1DrawFixture(params.Rng), gopter.NoShrinker)
	}
}

// v1DrawFixture builds one fixture. Tables are filled in V1Tables order so
// default_domain can reference the domain_user rows already drawn.
func v1DrawFixture(rng *rand.Rand) V1Fixture {
	f := V1Fixture{Absent: v1DrawAbsent(rng)}
	users := v1DrawUsers(rng)
	// domain_user and default_domain draw from `users`; the tables the target
	// schema puts no non-empty constraint on draw from `looseUsers`, which
	// sometimes also offers the degenerate empty identity.
	looseUsers := v1DrawLooseUsers(rng, users)

	if f.Has("domain_user") {
		for i := 0; i < v1DrawRowCount(rng); i++ {
			f.DomainUser = append(f.DomainUser, V1DomainUser{
				Domain: v1DomainAt(rng, i),
				LarkID: users[rng.Intn(len(users))],
			})
		}
	}
	if f.Has("default_domain") {
		f.DefaultDomain = v1DrawDefaultDomains(rng, f.DomainUser, users)
	}
	if f.Has("block_sender") {
		f.BlockSender = v1DrawBlocks(rng, looseUsers, v1BlockAddrTargets)
	}
	if f.Has("block_domain") {
		f.BlockDomain = v1DrawBlocks(rng, looseUsers, v1BlockDomainTargets)
	}
	if f.Has("block_receiver") {
		f.BlockReceiver = v1DrawBlocks(rng, looseUsers, v1BlockAddrTargets)
	}
	if f.Has("user_settings") {
		f.UserSettings = v1DrawUserSettings(rng, looseUsers)
	}
	if f.Has("broadcast_job") {
		f.BroadcastJob = v1DrawBroadcastJobs(rng)
	}
	return f
}

// v1DrawRowCount draws one table's row count, 0..V1MaxRowsPerTable.
func v1DrawRowCount(rng *rand.Rand) int {
	return rng.Intn(V1MaxRowsPerTable + 1)
}

// v1DrawAbsent draws the table-existence mask: the empty mask half the time,
// otherwise 1..7 tables removed. The result keeps V1Tables order.
func v1DrawAbsent(rng *rand.Rand) []string {
	if rng.Intn(2) == 0 {
		return nil
	}
	k := 1 + rng.Intn(len(V1Tables))
	// Choose k of the seven positions, then emit them in V1Tables order.
	perm := rng.Perm(len(V1Tables))[:k]
	sort.Ints(perm)
	absent := make([]string, 0, k)
	for _, idx := range perm {
		absent = append(absent, V1Tables[idx])
	}
	return absent
}

// v1DrawUsers builds the fixture's pool of DISTINCT, NON-EMPTY open_ids,
// 1..v1MaxUsers of them. domain_user and default_domain draw their lark_id from
// this pool, so the same user shows up across tables the way a real database has
// it.
//
// The pool holds no empty identity on purpose. v1 declared domain_user.lark_id
// merely NOT NULL, so a legacy database COULD store "" there, but the target
// schema adds `CHECK (length(lark_id) >= 1)` (requirement 4.1, internal/db's
// schema.go): such a legacy row is unmigratable BY DESIGN — the copy step aborts
// and the migration rolls back with the Schema_Version untouched, which is
// exactly the behaviour requirement 5.6 asks for. That makes an empty
// domain_user.lark_id an input for the ATOMICITY property (Property 8, task
// 6.8), which injects failures deliberately, not for the properties fed by this
// generator, which all assume a legacy database the migration can carry over.
func v1DrawUsers(rng *rand.Rand) []string {
	n := 1 + rng.Intn(v1MaxUsers)
	users := make([]string, 0, n)
	for i := 0; i < n; i++ {
		users = append(users, v1LarkIDAt(i))
	}
	return users
}

// v1DrawLooseUsers returns the identity pool for the tables whose lark_id the
// target schema leaves unconstrained: user_settings and the three block tables
// carry no length CHECK, so the degenerate empty identity is still storable
// there and must survive the copy byte for byte.
//
// One fixture in eight adds "" to the pool; the rest reuse `users` as-is.
// Appending cannot create a duplicate because "" is not of the v1LarkIDAt shape,
// and the shared `users` slice is never modified, so domain_user and
// default_domain keep drawing from non-empty identities only.
func v1DrawLooseUsers(rng *rand.Rand, users []string) []string {
	if rng.Intn(8) != 0 {
		return users
	}
	loose := make([]string, 0, len(users)+1)
	loose = append(loose, users...)
	return append(loose, "")
}

// v1LarkIDAt returns the i-th pooled open_id: the Lark shape ("ou_" plus 32 hex
// bytes), unique per i.
func v1LarkIDAt(i int) string {
	return fmt.Sprintf("ou_%032x", i)
}

// v1ExtraLarkIDAt returns an open_id for a user who owns no domain — needed by
// user_settings and by orphan default_domain rows once the pool's identities are
// used up. The '_' at index 6 never occurs in a v1LarkIDAt value (those are hex
// only after "ou_"), so the two namespaces cannot collide.
func v1ExtraLarkIDAt(i int) string {
	return fmt.Sprintf("ou_ext_%026x", i)
}

var (
	// v1DomainLabels / v1DomainTLDs build the domains of domain_user. None of
	// them starts with "gone", the prefix v1MissingDomainAt reserves for
	// domains that are deliberately absent from domain_user.
	v1DomainLabels = []string{"alpha", "bravo", "team", "mail", "n0de", "my-team"}
	v1DomainTLDs   = []string{"example", "example.com", "test", "invalid"}

	// v1BlockAddrTargets / v1BlockDomainTargets are the target pools of the
	// three block tables: full addresses for block_sender / block_receiver, bare
	// domains for block_domain.
	v1BlockAddrTargets   = []string{"spam@bad.example", "no-reply@mail.example", "carol@corp.example", "bulk@news.test"}
	v1BlockDomainTargets = []string{"bad.example", "news.test", "spam.invalid", "corp.example"}

	// v1Langs / v1LangSources mirror the values the language layer stores: the
	// zh family (zh, zh-Hans, zh_CN, ...), plain English variants, and the empty
	// string for "never set".
	v1Langs       = []string{"", "zh", "zh-Hans", "zh_CN", "en", "en-US", "ja"}
	v1LangSources = []string{"", "auto", "manual"}

	// v1AwkwardTexts are values that a naive copy or a naive snapshot encoding
	// would mangle: empty, quotes of both kinds, a semicolon, LIKE wildcards, a
	// newline, a tab, non-ASCII, a long run, and strings that look like SQL.
	v1AwkwardTexts = []string{
		"",
		"o'brien",
		`he said "hi"`,
		"semi;colon",
		"per%cent_and_",
		"多字节-UTF8-⚑",
		"line1\nline2",
		"tab\there",
		strings.Repeat("long-", 40),
		"NULL",
		"0",
		"?",
		"-- not a comment",
	}
)

// v1DomainAt returns the i-th domain_user domain. The index keeps it unique
// within the fixture; one domain in eight carries an awkward spelling so the
// verbatim copy is exercised on values SQL would otherwise choke on.
func v1DomainAt(rng *rand.Rand, i int) string {
	if rng.Intn(8) == 0 {
		return "d" + strconv.Itoa(i) + "." + v1AwkwardTexts[rng.Intn(len(v1AwkwardTexts))] + ".example"
	}
	return v1DomainLabels[rng.Intn(len(v1DomainLabels))] + strconv.Itoa(i) +
		"." + v1DomainTLDs[rng.Intn(len(v1DomainTLDs))]
}

// v1MissingDomainAt returns a domain that is guaranteed NOT to appear in
// domain_user: the "gone" prefix is outside both v1DomainLabels and the "d"
// prefix v1DomainAt uses for its awkward variant.
func v1MissingDomainAt(rng *rand.Rand, i int) string {
	return "gone" + strconv.Itoa(i) + "." + v1DomainTLDs[rng.Intn(len(v1DomainTLDs))]
}

// v1DrawDefaultDomains draws the default_domain rows: 0..20 in total, of which
// 0..10 are orphans (their domain is absent from domain_user).
//
// Non-orphan rows are copied out of domain_user rather than assembled from
// separate draws, so a row's (lark_id, domain) pair always AGREES with the
// domain's owner. That is the state requirement 5.17 assumes when it concludes
// the copied rows all satisfy the composite foreign key of requirement 4.3: the
// migration filters on domain existence only, so a fixture with a disagreeing
// pair would describe a database whose migration must fail the foreign-key
// check, which is a different property from the ones this generator feeds.
//
// lark_id is the v1 primary key, so it is unique across the returned rows; the
// unique domain follows from domain_user's own uniqueness for non-orphans and
// from the index for orphans. When domain_user has fewer distinct owners than
// the drawn count, the result is simply shorter.
//
// users is the non-empty pool of v1DrawUsers, not the loose one: a surviving
// default_domain row has to satisfy the composite foreign key into the migrated
// domain_user, whose lark_id the target schema requires to be non-empty.
func v1DrawDefaultDomains(rng *rand.Rand, owners []V1DomainUser, users []string) []V1DefaultDomain {
	total := v1DrawRowCount(rng)
	orphans := rng.Intn(V1MaxOrphanDefaultDomains + 1)
	if orphans > total {
		orphans = total
	}

	rows := make([]V1DefaultDomain, 0, total)
	usedLarkIDs := make(map[string]bool, total)

	// Non-orphans: walk domain_user in random order, taking the first row of
	// each distinct owner.
	for _, idx := range rng.Perm(len(owners)) {
		if len(rows) >= total-orphans {
			break
		}
		row := owners[idx]
		if usedLarkIDs[row.LarkID] {
			continue
		}
		usedLarkIDs[row.LarkID] = true
		rows = append(rows, V1DefaultDomain{LarkID: row.LarkID, Domain: row.Domain})
	}

	// Orphans: a domain that domain_user does not contain, held by a user who
	// has no default_domain row yet.
	for i := 0; i < orphans; i++ {
		larkID := v1ExtraLarkIDAt(i)
		if pooled := users[rng.Intn(len(users))]; !usedLarkIDs[pooled] {
			// Prefer an identity that also appears elsewhere in the fixture:
			// a user whose default domain was unbound but who still owns other
			// domains is the realistic way an orphan row arises.
			larkID = pooled
		}
		usedLarkIDs[larkID] = true
		rows = append(rows, V1DefaultDomain{
			LarkID: larkID,
			Domain: v1MissingDomainAt(rng, i),
			Orphan: true,
		})
	}
	return rows
}

// v1DrawBlocks draws 0..20 rows for one block table. Targets are reused across
// users about a third of the time (several users blocking the same sender) and
// index-suffixed otherwise; duplicate (lark_id, target) pairs are skipped
// because the pair is the v1 primary key, so the result may be shorter than the
// drawn count.
//
// users is the loose pool of v1DrawLooseUsers, so the lark_id may be the empty
// identity: the target block tables constrain only app_id, so an empty lark_id
// has to be copied over unchanged.
func v1DrawBlocks(rng *rand.Rand, users, targets []string) []V1Block {
	n := v1DrawRowCount(rng)
	rows := make([]V1Block, 0, n)
	seen := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		target := targets[rng.Intn(len(targets))]
		switch rng.Intn(3) {
		case 0:
			// Shared target: keep it as-is.
		case 1:
			target += "-" + strconv.Itoa(i)
		default:
			target = v1AwkwardTexts[rng.Intn(len(v1AwkwardTexts))] + strconv.Itoa(i)
		}
		row := V1Block{LarkID: users[rng.Intn(len(users))], Target: target}
		key := row.LarkID + "\x00" + row.Target
		if seen[key] {
			continue
		}
		seen[key] = true
		rows = append(rows, row)
	}
	return rows
}

// v1DrawUserSettings draws 0..20 user_settings rows. lark_id is the v1 primary
// key, so each row takes a distinct identity: a pooled user while unused ones
// remain (a user who also owns domains), then a domain-less extra identity.
//
// users is the loose pool of v1DrawLooseUsers, so the identity may be the empty
// one: target user_settings constrains only app_id, so an empty lark_id has to
// be copied over unchanged.
func v1DrawUserSettings(rng *rand.Rand, users []string) []V1UserSetting {
	n := v1DrawRowCount(rng)
	rows := make([]V1UserSetting, 0, n)
	used := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		larkID := v1ExtraLarkIDAt(i)
		if pooled := users[rng.Intn(len(users))]; !used[pooled] {
			larkID = pooled
		}
		used[larkID] = true
		rows = append(rows, V1UserSetting{
			LarkID:     larkID,
			Lang:       v1Langs[rng.Intn(len(v1Langs))],
			LangSource: v1LangSources[rng.Intn(len(v1LangSources))],
		})
	}
	return rows
}

// v1DrawBroadcastJobs draws 0..20 broadcast_job rows. request_id is unique by
// index, status comes from the five state values, and the counters satisfy
// sent + failed <= total the way the broadcast worker maintains them.
func v1DrawBroadcastJobs(rng *rand.Rand) []V1BroadcastJob {
	const maxRecipients = 1000
	n := v1DrawRowCount(rng)
	rows := make([]V1BroadcastJob, 0, n)
	for i := 0; i < n; i++ {
		total := rng.Intn(maxRecipients + 1)
		sent := rng.Intn(total + 1)
		failed := rng.Intn(total - sent + 1)
		created := int64(1700000000) + rng.Int63n(10_000_000)
		rows = append(rows, V1BroadcastJob{
			RequestID:    fmt.Sprintf("req-%04d-%08x", i, rng.Uint32()),
			Message:      v1AwkwardTexts[rng.Intn(len(v1AwkwardTexts))],
			Status:       V1BroadcastStatuses[rng.Intn(len(V1BroadcastStatuses))],
			Total:        total,
			Sent:         sent,
			Failed:       failed,
			ErrorSummary: v1AwkwardTexts[rng.Intn(len(v1AwkwardTexts))],
			CreatedAt:    created,
			UpdatedAt:    created + rng.Int63n(1000),
		})
	}
	return rows
}

// ---------------------------------------------------------------------------
// ApplyV1Fixture
// ---------------------------------------------------------------------------

// v1PragmaRestoreTimeout bounds the foreign_keys restore and read-back. Three
// local pragma statements, no network: 5s is generous.
const v1PragmaRestoreTimeout = 5 * time.Second

// ApplyV1Fixture creates the legacy (v1) schema for every table the fixture
// declares present and inserts the fixture rows, leaving `user_version` alone —
// a v1 database never set it, so the Migrator reads it as 0 (requirement 5.1).
//
// All work happens on ONE connection taken out of the pool with foreign_keys
// turned OFF, for the same reason the Migrator uses a dedicated connection: the
// pragma is per-connection and cannot be changed inside a transaction, and the
// fixture has to be able to insert default_domain rows whose domain is absent
// from domain_user (requirement 5.17) — or to create default_domain at all when
// the mask removed domain_user. Before the connection goes back to the pool the
// pragma is restored and read back; if that fails the connection is DISCARDED
// rather than pooled, so no later query can inherit foreign_keys=OFF.
//
// Failures are reported with t.Fatalf: a fixture that will not load is a defect
// in the test setup, not a property counterexample.
func ApplyV1Fixture(t testing.TB, db *sql.DB, f V1Fixture) {
	t.Helper()
	ctx := context.Background()

	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("testutil: acquire fixture connection: %v", err)
	}
	defer v1ReleaseConn(t, c)

	if _, err := c.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatalf("testutil: disable foreign_keys on fixture connection: %v", err)
	}
	var fk int
	if err := c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("testutil: read back foreign_keys on fixture connection: %v", err)
	}
	if fk != 0 {
		t.Fatalf("testutil: foreign_keys read back as %d on fixture connection, want 0", fk)
	}

	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("testutil: begin fixture transaction: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for _, table := range V1Tables {
		if !f.Has(table) {
			continue
		}
		for _, stmt := range v1TableDDL[table] {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("testutil: create v1 table %q: %v", table, err)
			}
		}
	}

	v1InsertRows(ctx, t, tx, f)

	if err := tx.Commit(); err != nil {
		t.Fatalf("testutil: commit fixture transaction: %v", err)
	}
	committed = true
}

// v1InsertRows inserts every fixture row, tables in V1Tables order so
// domain_user exists before default_domain references it.
func v1InsertRows(ctx context.Context, t testing.TB, tx *sql.Tx, f V1Fixture) {
	t.Helper()

	exec := func(table, q string, args ...any) {
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("testutil: insert into v1 %s: %v", table, err)
		}
	}

	for _, row := range f.DomainUser {
		exec("domain_user",
			`INSERT INTO domain_user (domain, lark_id) VALUES (?, ?)`,
			row.Domain, row.LarkID)
	}
	for _, row := range f.DefaultDomain {
		exec("default_domain",
			`INSERT INTO default_domain (lark_id, domain) VALUES (?, ?)`,
			row.LarkID, row.Domain)
	}
	for _, tbl := range []struct {
		name string
		rows []V1Block
	}{
		{"block_sender", f.BlockSender},
		{"block_domain", f.BlockDomain},
		{"block_receiver", f.BlockReceiver},
	} {
		// The table name comes from this literal list, never from input, so
		// interpolating it carries no injection risk (SQLite does not bind
		// identifiers).
		q := `INSERT INTO ` + tbl.name + ` (lark_id, target) VALUES (?, ?)`
		for _, row := range tbl.rows {
			exec(tbl.name, q, row.LarkID, row.Target)
		}
	}
	for _, row := range f.UserSettings {
		exec("user_settings",
			`INSERT INTO user_settings (lark_id, lang, lang_source) VALUES (?, ?, ?)`,
			row.LarkID, row.Lang, row.LangSource)
	}
	for _, row := range f.BroadcastJob {
		exec("broadcast_job",
			`INSERT INTO broadcast_job
			   (request_id, message, status, total, sent, failed,
			    error_summary, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			row.RequestID, row.Message, row.Status, row.Total, row.Sent, row.Failed,
			row.ErrorSummary, row.CreatedAt, row.UpdatedAt)
	}
}

// v1ReleaseConn restores foreign_keys on the fixture connection, reads the
// setting back, and only then hands the connection back to the pool. On failure
// the physical connection is discarded: sql.Conn.Close() merely RETURNS a
// connection to the pool, so pooling one with foreign_keys still OFF would leave
// later queries silently unprotected (the cascade of requirement 4.3 would stop
// firing). Returning driver.ErrBadConn from Conn.Raw is the standard library's
// only way to force a connection out of the pool.
func v1ReleaseConn(t testing.TB, c *sql.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), v1PragmaRestoreTimeout)
	defer cancel()

	if err := v1RestoreForeignKeys(ctx, c); err != nil {
		_ = c.Raw(func(any) error { return driver.ErrBadConn })
		_ = c.Close()
		t.Fatalf("testutil: restore foreign_keys on fixture connection: %v", err)
		return
	}
	if err := c.Close(); err != nil {
		t.Fatalf("testutil: release fixture connection: %v", err)
	}
}

// v1RestoreForeignKeys turns foreign-key enforcement back on and confirms it by
// reading the pragma back — the statement succeeding is not proof on its own.
func v1RestoreForeignKeys(ctx context.Context, c *sql.Conn) error {
	if _, err := c.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("set foreign_keys=ON: %w", err)
	}
	var fk int
	if err := c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		return fmt.Errorf("read back foreign_keys: %w", err)
	}
	if fk != 1 {
		return fmt.Errorf("foreign_keys read back as %d, want 1", fk)
	}
	return nil
}

// ---------------------------------------------------------------------------
// SnapshotAllTables
// ---------------------------------------------------------------------------

// TableSnapshot is the comparable image of one table: its structure as reported
// by `pragma table_info`, `pragma index_list` (plus `index_info` for the indexed
// columns) and `pragma foreign_key_list`, and its complete contents.
//
// Every field is a slice of strings so that two snapshots compare with
// reflect.DeepEqual and any difference is printable. Index, foreign-key and row
// entries are sorted, making the comparison independent of the order SQLite
// happens to report them in; Columns keeps `cid` order because column order is
// itself part of the structure.
type TableSnapshot struct {
	Name        string
	Exists      bool
	Columns     []string
	Indexes     []string
	ForeignKeys []string
	Rows        []string
}

// Snapshot is a comparable image of the whole database: `PRAGMA user_version`
// plus one TableSnapshot per table of requirement 5.4, in V1Tables order.
//
// It is what the atomicity and idempotence assertions compare: after a rolled
// back or crashed migration the snapshot must equal the pre-migration one
// exactly (requirements 15.14, 15.18), and a second Migrate on an
// already-migrated database must leave it untouched (requirement 15.13).
type Snapshot struct {
	UserVersion int
	Tables      []TableSnapshot
}

// SnapshotAllTables captures structure, `user_version` and every row of the
// seven tables of requirement 5.4. It works on a legacy and on a migrated
// database alike: column lists are read from the database rather than assumed,
// and a table that does not exist is recorded with Exists false instead of
// failing.
func SnapshotAllTables(t testing.TB, db *sql.DB) Snapshot {
	t.Helper()
	ctx := context.Background()

	snap := Snapshot{Tables: make([]TableSnapshot, 0, len(V1Tables))}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&snap.UserVersion); err != nil {
		t.Fatalf("testutil: read user_version: %v", err)
	}
	for _, table := range V1Tables {
		snap.Tables = append(snap.Tables, v1SnapshotTable(ctx, t, db, table))
	}
	return snap
}

// Table returns the snapshot of one table.
func (s Snapshot) Table(name string) (TableSnapshot, bool) {
	for _, tbl := range s.Tables {
		if tbl.Name == name {
			return tbl, true
		}
	}
	return TableSnapshot{}, false
}

// Equal reports whether two snapshots are identical in structure, version and
// contents.
func (s Snapshot) Equal(other Snapshot) bool {
	return reflect.DeepEqual(s, other)
}

// Diff returns a human-readable description of how other differs from s, or the
// empty string when they are equal. It is meant for the failure message of an
// equality assertion, so it reports at most v1MaxDiffLines differences.
func (s Snapshot) Diff(other Snapshot) string {
	var lines []string
	if s.UserVersion != other.UserVersion {
		lines = append(lines, fmt.Sprintf("user_version: %d != %d", s.UserVersion, other.UserVersion))
	}
	for _, tbl := range s.Tables {
		got, ok := other.Table(tbl.Name)
		if !ok {
			lines = append(lines, fmt.Sprintf("%s: missing from the other snapshot", tbl.Name))
			continue
		}
		if tbl.Exists != got.Exists {
			lines = append(lines, fmt.Sprintf("%s: exists %t != %t", tbl.Name, tbl.Exists, got.Exists))
			continue
		}
		lines = append(lines, v1DiffLists(tbl.Name+" columns", tbl.Columns, got.Columns)...)
		lines = append(lines, v1DiffLists(tbl.Name+" indexes", tbl.Indexes, got.Indexes)...)
		lines = append(lines, v1DiffLists(tbl.Name+" foreign keys", tbl.ForeignKeys, got.ForeignKeys)...)
		lines = append(lines, v1DiffLists(tbl.Name+" rows", tbl.Rows, got.Rows)...)
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > v1MaxDiffLines {
		extra := len(lines) - v1MaxDiffLines
		lines = append(lines[:v1MaxDiffLines:v1MaxDiffLines], fmt.Sprintf("... and %d more difference(s)", extra))
	}
	return strings.Join(lines, "\n")
}

// v1MaxDiffLines caps how many differences Diff spells out, so a failure on a
// 20-row table stays readable.
const v1MaxDiffLines = 12

// v1DiffLists describes the differences between two sorted string lists: the
// entries only in want, the entries only in got, and — for the ordered Columns
// list — a positional mismatch.
func v1DiffLists(label string, want, got []string) []string {
	if reflect.DeepEqual(want, got) {
		return nil
	}
	inGot := make(map[string]int, len(got))
	for _, v := range got {
		inGot[v]++
	}
	var lines []string
	for _, v := range want {
		if inGot[v] > 0 {
			inGot[v]--
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: only in first: %s", label, v))
	}
	for _, v := range got {
		if inGot[v] > 0 {
			inGot[v]--
			lines = append(lines, fmt.Sprintf("%s: only in second: %s", label, v))
		}
	}
	if len(lines) == 0 {
		// Same multiset, different order: only Columns is order-sensitive.
		lines = append(lines, fmt.Sprintf("%s: same entries in a different order: %v vs %v", label, want, got))
	}
	return lines
}

// String renders the snapshot as stable, diffable text.
func (s Snapshot) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "user_version=%d\n", s.UserVersion)
	for _, tbl := range s.Tables {
		if !tbl.Exists {
			fmt.Fprintf(&b, "%s: <absent>\n", tbl.Name)
			continue
		}
		fmt.Fprintf(&b, "%s: %d row(s)\n", tbl.Name, len(tbl.Rows))
		for _, section := range []struct {
			label string
			items []string
		}{
			{"column", tbl.Columns},
			{"index", tbl.Indexes},
			{"fk", tbl.ForeignKeys},
			{"row", tbl.Rows},
		} {
			for _, item := range section.items {
				fmt.Fprintf(&b, "  %s %s\n", section.label, item)
			}
		}
	}
	return b.String()
}

// v1SnapshotTable captures one table. Table names come from V1Tables, never
// from input, so interpolating them into the pragma and SELECT statements is
// safe (SQLite binds values, not identifiers).
func v1SnapshotTable(ctx context.Context, t testing.TB, db *sql.DB, table string) TableSnapshot {
	t.Helper()
	snap := TableSnapshot{Name: table}

	var exists int
	err := db.QueryRowContext(ctx,
		`SELECT 1 FROM sqlite_master WHERE type='table' AND name=?`, table,
	).Scan(&exists)
	switch {
	case err == sql.ErrNoRows:
		return snap
	case err != nil:
		t.Fatalf("testutil: probe table %q: %v", table, err)
	}
	snap.Exists = true

	columns, names := v1TableInfo(ctx, t, db, table)
	snap.Columns = columns
	snap.Indexes = v1IndexList(ctx, t, db, table)
	snap.ForeignKeys = v1ForeignKeyList(ctx, t, db, table)
	snap.Rows = v1TableRows(ctx, t, db, table, names)
	return snap
}

// v1TableInfo returns the encoded `pragma table_info` rows in cid order, plus
// the bare column names for the row query.
func v1TableInfo(ctx context.Context, t testing.TB, db *sql.DB, table string) (encoded, names []string) {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT cid, name, type, "notnull", dflt_value, pk `+
		`FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatalf("testutil: table_info(%q): %v", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid, notNull, pk int
			name, colType    string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("testutil: scan table_info(%q): %v", table, err)
		}
		encoded = append(encoded, fmt.Sprintf("cid=%d name=%s type=%s notnull=%d default=%s pk=%d",
			cid, name, colType, notNull, v1NullText(dflt), pk))
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("testutil: iterate table_info(%q): %v", table, err)
	}
	return encoded, names
}

// v1IndexList returns the encoded `pragma index_list` rows, each carrying the
// indexed columns from `pragma index_info`, sorted for comparability.
func v1IndexList(ctx context.Context, t testing.TB, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx,
		`SELECT name, "unique", origin, partial FROM pragma_index_list(?)`, table)
	if err != nil {
		t.Fatalf("testutil: index_list(%q): %v", table, err)
	}
	defer rows.Close()

	type index struct {
		name            string
		unique, partial int
		origin          string
	}
	var indexes []index
	for rows.Next() {
		var idx index
		if err := rows.Scan(&idx.name, &idx.unique, &idx.origin, &idx.partial); err != nil {
			t.Fatalf("testutil: scan index_list(%q): %v", table, err)
		}
		indexes = append(indexes, idx)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("testutil: iterate index_list(%q): %v", table, err)
	}

	encoded := make([]string, 0, len(indexes))
	for _, idx := range indexes {
		encoded = append(encoded, fmt.Sprintf("name=%s unique=%d origin=%s partial=%d cols=[%s]",
			idx.name, idx.unique, idx.origin, idx.partial,
			strings.Join(v1IndexColumns(ctx, t, db, idx.name), ",")))
	}
	sort.Strings(encoded)
	return encoded
}

// v1IndexColumns returns the columns of one index in index order. An expression
// index reports a NULL column name, which is encoded as <null>.
func v1IndexColumns(ctx context.Context, t testing.TB, db *sql.DB, index string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx,
		`SELECT name FROM pragma_index_info(?) ORDER BY seqno`, index)
	if err != nil {
		t.Fatalf("testutil: index_info(%q): %v", index, err)
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var name sql.NullString
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("testutil: scan index_info(%q): %v", index, err)
		}
		cols = append(cols, v1NullText(name))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("testutil: iterate index_info(%q): %v", index, err)
	}
	return cols
}

// v1ForeignKeyList returns the encoded `pragma foreign_key_list` rows, sorted
// for comparability. The parent column is NULL when the clause references the
// parent's primary key implicitly.
func v1ForeignKeyList(ctx context.Context, t testing.TB, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx,
		`SELECT id, seq, "table", "from", "to", on_update, on_delete, "match" `+
			`FROM pragma_foreign_key_list(?)`, table)
	if err != nil {
		t.Fatalf("testutil: foreign_key_list(%q): %v", table, err)
	}
	defer rows.Close()

	var encoded []string
	for rows.Next() {
		var (
			id, seq                         int
			parent, from                    string
			to                              sql.NullString
			onUpdate, onDelete, matchClause string
		)
		if err := rows.Scan(&id, &seq, &parent, &from, &to, &onUpdate, &onDelete, &matchClause); err != nil {
			t.Fatalf("testutil: scan foreign_key_list(%q): %v", table, err)
		}
		encoded = append(encoded, fmt.Sprintf(
			"id=%02d seq=%02d parent=%s from=%s to=%s on_update=%s on_delete=%s match=%s",
			id, seq, parent, from, v1NullText(to), onUpdate, onDelete, matchClause))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("testutil: iterate foreign_key_list(%q): %v", table, err)
	}
	sort.Strings(encoded)
	return encoded
}

// v1TableRows returns every row of table encoded as `col=value` pairs in column
// order, sorted so the comparison does not depend on storage order.
func v1TableRows(ctx context.Context, t testing.TB, db *sql.DB, table string, columns []string) []string {
	t.Helper()
	if len(columns) == 0 {
		return nil
	}

	quoted := make([]string, len(columns))
	for i, name := range columns {
		quoted[i] = `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
	rows, err := db.QueryContext(ctx, `SELECT `+strings.Join(quoted, ", ")+` FROM "`+table+`"`)
	if err != nil {
		t.Fatalf("testutil: select from %q: %v", table, err)
	}
	defer rows.Close()

	var encoded []string
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatalf("testutil: scan row of %q: %v", table, err)
		}
		fields := make([]string, len(columns))
		for i, name := range columns {
			fields[i] = name + "=" + v1EncodeValue(values[i])
		}
		encoded = append(encoded, strings.Join(fields, " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("testutil: iterate rows of %q: %v", table, err)
	}
	sort.Strings(encoded)
	return encoded
}

// v1EncodeValue renders one column value so that values of different types
// never encode alike and so that quotes, newlines and non-ASCII survive the
// round trip. TEXT arrives as string or []byte depending on the driver, so both
// map to the same "txt" tag; the seven tables declare no BLOB column, so
// nothing is lost by that.
func v1EncodeValue(v any) string {
	switch value := v.(type) {
	case nil:
		return "<null>"
	case string:
		return "txt:" + strconv.Quote(value)
	case []byte:
		return "txt:" + strconv.Quote(string(value))
	case int64:
		return "int:" + strconv.FormatInt(value, 10)
	case float64:
		return "flt:" + strconv.FormatFloat(value, 'g', -1, 64)
	case bool:
		return "bool:" + strconv.FormatBool(value)
	case time.Time:
		return "time:" + value.UTC().Format(time.RFC3339Nano)
	default:
		return fmt.Sprintf("%T:%v", v, v)
	}
}

// v1NullText renders a nullable pragma column.
func v1NullText(s sql.NullString) string {
	if !s.Valid {
		return "<null>"
	}
	return s.String
}
