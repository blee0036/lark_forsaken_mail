package db

import "fmt"

// SchemaVersionTarget is the target Schema_Version of the multi-App schema, a
// fixed integer constant (requirement 5.1). PRAGMA user_version is stored in the
// database header and defaults to 0, so a database that never had it set reads
// as version 0 — which is exactly the "needs migration" state the Migrator acts
// on.
const SchemaVersionTarget = 2

// migrationTableSuffix is appended to a logical table name to form the
// temporary table the Migrator builds the target structure in (M10) before
// dropping the old table (M13) and renaming the new one into place (M14).
const migrationTableSuffix = "__v2"

// appIDCheck is the reused CHECK fragment that pins the App_ID shape of
// requirement 2.1 (1..64 bytes, only [a-z0-9_-]) at the database layer. The
// application gate is config.ValidAppID; this defensive repetition agrees with
// it on every string without a NUL byte (requirements 4.1, 4.4, 4.5, 4.6):
// length() and GLOB stop at the first NUL, so "a\x00B" passes the CHECK (F-121).
// NOT GLOB '*[^a-z0-9_-]*' reads as "contains no character outside the allowed
// set". GLOB is case sensitive in SQLite, so uppercase letters are rejected too.
const appIDCheck = `CHECK (length(app_id) BETWEEN 1 AND 64 AND app_id NOT GLOB '*[^a-z0-9_-]*')`

// blockTableBody is the shared column-and-constraint block of the three block
// list tables. They are structurally identical (requirement 4.4): the same
// (lark_id, target) pair may exist once per App_ID because app_id is part of the
// primary key.
const blockTableBody = `(
    app_id  TEXT NOT NULL,
    lark_id TEXT NOT NULL,
    target  TEXT NOT NULL,
    PRIMARY KEY (app_id, lark_id, target),
    ` + appIDCheck + `
)`

// tableBody is the single definition of the target schema: it maps a logical
// table name to the parenthesized column-and-constraint block of its CREATE
// TABLE statement. The table name itself is supplied by the renderer, which is
// what makes the same definition usable under both the final table name and the
// "<table>__v2" migration name (see createTargetTableSQL /
// createMigrationTableSQL). There is deliberately no second copy of this DDL
// anywhere in the package.
//
// Note that default_domain's composite foreign key references the FINAL table
// name domain_user even when the table is created as default_domain__v2
// (decision D7): SQLite does not resolve foreign key targets at CREATE TABLE
// time, the migration connection runs with foreign_keys=OFF, and
// legacy_alter_table=ON keeps the later RENAME from rewriting the reference.
var tableBody = map[string]string{
	// Requirements 4.1, 4.2, 4.15. domain stays the primary key, which is what
	// makes a domain globally unique across the whole database — it can belong
	// to exactly one (App_ID, open_id).
	"domain_user": `(
    domain  TEXT NOT NULL PRIMARY KEY,
    app_id  TEXT NOT NULL,
    lark_id TEXT NOT NULL,
    CHECK (length(domain) BETWEEN 1 AND 253),
    ` + appIDCheck + `,
    CHECK (length(lark_id) >= 1)
)`,

	// Requirement 4.3. PRIMARY KEY (app_id, lark_id) gives each user of each App
	// at most one default domain; domain stays UNIQUE database-wide; the
	// three-column foreign key makes the database enforce "a default domain must
	// belong to the same User_Key", and ON DELETE CASCADE clears the row when the
	// domain binding is removed (requirement 7.5).
	"default_domain": `(
    app_id  TEXT NOT NULL,
    lark_id TEXT NOT NULL,
    domain  TEXT NOT NULL UNIQUE,
    PRIMARY KEY (app_id, lark_id),
    ` + appIDCheck + `,
    FOREIGN KEY (domain, app_id, lark_id)
        REFERENCES domain_user (domain, app_id, lark_id) ON DELETE CASCADE
)`,

	// Requirement 4.4.
	"block_sender":   blockTableBody,
	"block_domain":   blockTableBody,
	"block_receiver": blockTableBody,

	// Requirement 4.5. The same lark_id keeps an independent language preference
	// per App_ID.
	"user_settings": `(
    app_id      TEXT NOT NULL,
    lark_id     TEXT NOT NULL,
    lang        TEXT NOT NULL DEFAULT '',
    lang_source TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (app_id, lark_id),
    ` + appIDCheck + `
)`,

	// Requirement 4.6. The primary key is (app_id, request_id) and there is
	// deliberately NO single-column unique constraint on request_id, so the same
	// request_id may exist once per App_ID. Every v1 column is carried over
	// unchanged so no broadcast job data is lost by the migration.
	"broadcast_job": `(
    app_id        TEXT NOT NULL,
    request_id    TEXT NOT NULL,
    message       TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'pending',
    total         INTEGER NOT NULL DEFAULT 0,
    sent          INTEGER NOT NULL DEFAULT 0,
    failed        INTEGER NOT NULL DEFAULT 0,
    error_summary TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL DEFAULT 0,
    updated_at    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (app_id, request_id),
    ` + appIDCheck + `
)`,
}

// targetIndexes is the index set of the target schema. The statements name the
// FINAL tables because the Migrator creates indexes after the rename (M15), when
// the target structure already carries the final table names.
//
// domain_user_app_lark_idx has (app_id, lark_id) as its leading columns so that
// listing all domains of one user of one App uses the index instead of scanning
// domain_user (requirement 4.2). domain_user_domain_app_lark_uk is the parent key
// of default_domain's composite foreign key: domain being the primary key already
// implies it, but SQLite requires the parent key index to exist explicitly or the
// three-column foreign key cannot be declared (requirement 4.15).
var targetIndexes = []string{
	`CREATE INDEX "domain_user_app_lark_idx" ON "domain_user" (app_id, lark_id)`,
	`CREATE UNIQUE INDEX "domain_user_domain_app_lark_uk" ON "domain_user" (domain, app_id, lark_id)`,
	`CREATE INDEX "broadcast_job_status_idx" ON "broadcast_job" (status)`,
}

// migrationTableName returns the temporary table name the Migrator creates the
// target structure of table under.
func migrationTableName(table string) string {
	return table + migrationTableSuffix
}

// createTableSQL renders the CREATE TABLE statement of table's target schema
// definition under physicalName. It is the single rendering path: the two
// exported-to-the-package helpers below only differ in the physical name they
// pass, which is what keeps the target schema defined exactly once.
func createTableSQL(table, physicalName string) (string, error) {
	body, ok := tableBody[table]
	if !ok {
		return "", fmt.Errorf("db: no target schema definition for table %q", table)
	}
	return `CREATE TABLE "` + physicalName + `" ` + body, nil
}

// createTargetTableSQL renders table's CREATE TABLE statement under its final
// name.
func createTargetTableSQL(table string) (string, error) {
	return createTableSQL(table, table)
}

// createMigrationTableSQL renders table's CREATE TABLE statement under the
// "<table>__v2" migration name (M10). Only the name of the table being created
// changes; default_domain's foreign key keeps referencing the final domain_user
// (decision D7).
func createMigrationTableSQL(table string) (string, error) {
	return createTableSQL(table, migrationTableName(table))
}
