package testutil

import (
	"strings"
)

// gen_v1secrets.go is the shared credential-injection seam of the migration
// rollback scenario: the ONE place that decides where a legacy (v1) database
// carries credential material, plus the one hand-built legacy database the
// migration must refuse for a real reason.
//
// # Why this lives here and not in internal/db's test files
//
// Two scenarios land on it, which is what "the same landing point" of
// requirements 2.27 / 2.36 (multi-app-support-remediation) means:
//
//   - internal/db's migrate_rollback_test.go. Its rollback property fails the
//     migration through a wrapping database/sql driver (rollbackModeError /
//     rollbackModeInterrupt), and TestMigrateRollbackUnmigratableLegacyRow fails
//     it for real on V1UnmigratableFixture. Both plant credentials with
//     V1PlantSecrets.
//   - cmd/bot's property 20, whose migration-rollback branch forces the same
//     failure path. That package can NOT reach the wrapping driver: the driver
//     is test-only code of package db, and a *db.DB can only be built through
//     db.New, which hard-codes the "sqlite" driver name (re-registering "sqlite"
//     panics). Making it reachable would need a new exported constructor in
//     production code. The branch therefore takes the non-injected route, with
//     no production change:
//
//     f, planted := testutil.V1PlantSecrets(testutil.V1UnmigratableFixture(), secrets...)
//     raw, _ := sql.Open("sqlite", cfg.DSN()) // cfg: a config with a FRESH data_dir
//     testutil.ApplyV1Fixture(t, raw, f)      // then close raw
//     d, _ := db.New(cfg)
//     _, err := db.NewMigrator(d).Migrate(ctx)
//     // err is a *db.MigrationError, Stage "copy", Table "domain_user"; the
//     // rollback log line ("migration rolled back") is in the captured log.
//
// Both routes end in the same production function. internal/db's
// migrationFailure is the only producer of the rollback log line and of the
// *MigrationError, whatever made the statement fail. So the texts both scenarios
// scan with AssertNoSecretSubstring come from one producer.
//
// No production code imports this package, and nothing here issues SQL (the
// rows reach the database through ApplyV1Fixture).

// V1UnmigratableOwner is the owner of the migratable rows of
// V1UnmigratableFixture. It has the Lark open_id shape, like everything the
// generators of this package produce.
const V1UnmigratableOwner = "ou_00000000000000000000000000000001"

// V1UnmigratableFixture returns a legacy database the migration must refuse for
// a real reason: its second domain_user row carries the empty lark_id.
//
// v1 declared domain_user.lark_id merely NOT NULL, so a legacy database may hold
// an empty one. The target schema adds CHECK (length(lark_id) >= 1) (requirement
// 4.1), which makes the row impossible to copy. On the production driver, with
// no injection anywhere, the migration fails at stage "copy" on table
// "domain_user" and must leave the database exactly as it was (requirements 5.6,
// 5.16). GenV1Fixture never produces this row (every fixture it yields is one
// the migration is expected to carry over), which is why it is built by hand.
//
// The other six tables hold rows too, so a partial rollback would have something
// to lose beyond the failing table. Every call returns fresh slices.
func V1UnmigratableFixture() V1Fixture {
	return V1Fixture{
		DomainUser: []V1DomainUser{
			{Domain: "alpha0.example", LarkID: V1UnmigratableOwner},
			{Domain: "bravo1.example", LarkID: ""}, // unmigratable by design
		},
		DefaultDomain: []V1DefaultDomain{
			{LarkID: V1UnmigratableOwner, Domain: "alpha0.example"},
		},
		BlockSender:   []V1Block{{LarkID: V1UnmigratableOwner, Target: "spam@bad.example"}},
		BlockDomain:   []V1Block{{LarkID: V1UnmigratableOwner, Target: "bad.example"}},
		BlockReceiver: []V1Block{{LarkID: V1UnmigratableOwner, Target: "carol@corp.example"}},
		UserSettings:  []V1UserSetting{{LarkID: V1UnmigratableOwner, Lang: "zh", LangSource: "manual"}},
		BroadcastJob: []V1BroadcastJob{{
			RequestID: "req-0000-deadbeef",
			Message:   "hello",
			Status:    "done",
			Total:     3,
			Sent:      3,
			CreatedAt: 1_700_000_000,
			UpdatedAt: 1_700_000_001,
		}},
	}
}

// V1SecretCarrierColumns names, as "table.column", the legacy columns
// V1PlantSecrets writes credential material into. They are the free-text
// columns whose content an operator or a user authors, which is how a
// credential realistically ends up inside the database:
//
//   - broadcast_job.message: the admin-written broadcast body (a pasted token);
//   - broadcast_job.error_summary: failure text recorded from the delivery path
//     (an upstream error that echoes a token);
//   - block_sender / block_domain / block_receiver .target: command arguments
//     stored verbatim.
//
// The remaining text columns are left alone on purpose. domain_user and
// default_domain hold identities (domain, lark_id) that the target schema
// constrains (length CHECKs, the composite foreign key), so changing them would
// change what the migration does, not only what it carries. user_settings.lang /
// lang_source and broadcast_job.status are enumerations, broadcast_job.request_id
// is a key. Treat the slice as read-only.
var V1SecretCarrierColumns = []string{
	"block_sender.target",
	"block_domain.target",
	"block_receiver.target",
	"broadcast_job.message",
	"broadcast_job.error_summary",
}

// V1PlantSecrets returns a copy of f in which every carrier cell (see
// V1SecretCarrierColumns) of every row carries every secret, and the number of
// rows that now do. A broadcast_job row carries them twice (message and
// error_summary), a block row once.
//
// Planting only appends: each cell keeps its value as a prefix and gains
// " " + the secrets joined by " ". Therefore:
//
//   - the generator's awkward values (quotes, newlines, non-ASCII) still
//     exercise the verbatim copy;
//   - (lark_id, target), the v1 key of the block tables, stays unique, because
//     one suffix appended to distinct targets keeps them distinct;
//   - the target schema constrains none of the carrier columns, so a fixture the
//     migration can carry over stays one it can carry over. The rollback
//     property's interrupt mode depends on this: it retries the migration on the
//     planted database.
//
// Empty or whitespace-only secrets are skipped (an unconfigured credential is
// "", which every text contains, and AssertNoSecretSubstring skips it too). If
// none remains, or no carrier table holds a row, f comes back unchanged with a
// count of 0. Callers use that count as their anti-vacuity guard.
//
// f itself is never modified: the row slices are copied. gopter calls a property
// body again with the same fixture while it shrinks the other arguments, so
// planting in place would plant twice.
func V1PlantSecrets(f V1Fixture, secrets ...string) (V1Fixture, int) {
	suffix := v1SecretSuffix(secrets)
	if suffix == "" {
		return f, 0
	}

	out := f
	rows := 0
	plantBlocks := func(in []V1Block) []V1Block {
		if len(in) == 0 {
			return in
		}
		planted := make([]V1Block, len(in))
		for i, row := range in {
			row.Target += suffix
			planted[i] = row
		}
		rows += len(planted)
		return planted
	}
	out.BlockSender = plantBlocks(f.BlockSender)
	out.BlockDomain = plantBlocks(f.BlockDomain)
	out.BlockReceiver = plantBlocks(f.BlockReceiver)

	if len(f.BroadcastJob) > 0 {
		jobs := make([]V1BroadcastJob, len(f.BroadcastJob))
		for i, job := range f.BroadcastJob {
			job.Message += suffix
			job.ErrorSummary += suffix
			jobs[i] = job
		}
		rows += len(jobs)
		out.BroadcastJob = jobs
	}
	return out, rows
}

// v1SecretSuffix renders the text V1PlantSecrets appends to a carrier cell:
// " " followed by the non-blank secrets joined by " ", or "" when there are
// none.
// Blank means what it means to AssertNoSecretSubstring: empty after
// strings.TrimSpace.
func v1SecretSuffix(secrets []string) string {
	var b strings.Builder
	for _, secret := range secrets {
		if strings.TrimSpace(secret) == "" {
			continue
		}
		b.WriteString(" ")
		b.WriteString(secret)
	}
	return b.String()
}
