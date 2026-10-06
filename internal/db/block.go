package db

import (
	"context"
	"fmt"
)

// Block table names. These are compile-time constants controlled entirely by
// this package — they never come from user input — but the shared helpers still
// validate any table name against blockTables before interpolating it into a
// query, as defense-in-depth against a future caller wiring in an attacker
// controlled value (requirement 6.3/11.6).
const (
	tableBlockSender   = "block_sender"
	tableBlockDomain   = "block_domain"
	tableBlockReceiver = "block_receiver"
)

// blockTables is the fixed allowlist of tables the block helpers may touch. A
// table name absent from this set is rejected before any SQL is built, so the
// string concatenation used to parameterize the table (SQL placeholders cannot
// stand in for identifiers) can never be an injection vector.
var blockTables = map[string]struct{}{
	tableBlockSender:   {},
	tableBlockDomain:   {},
	tableBlockReceiver: {},
}

// insertBlock adds an (appID, larkID, target) row to one of the block tables.
// The composite PRIMARY KEY(app_id, lark_id, target) plus ON CONFLICT DO NOTHING
// makes the write idempotent: repeating a block never creates a duplicate row
// and never errors (requirements 6.3, 11.6, 12.1). The same Lark user reached
// through two different Apps keeps two independent block lists (requirement
// 4.4). Note the deliberate absence of the reference project's "tg IS NULL"
// read-back defect (requirement 11.9).
func (d *DB) insertBlock(ctx context.Context, table, appID, larkID, target string) error {
	if _, ok := blockTables[table]; !ok {
		return fmt.Errorf("db: invalid block table %q", table)
	}
	// table is allowlisted above; appID/larkID/target are bound as parameters.
	q := "INSERT INTO " + table + " (app_id, lark_id, target) VALUES (?, ?, ?) ON CONFLICT(app_id, lark_id, target) DO NOTHING"
	if _, err := d.db.ExecContext(ctx, q, appID, larkID, target); err != nil {
		return fmt.Errorf("insert %s: %w", table, err)
	}
	return nil
}

// deleteBlockOwned removes an (appID, larkID, target) row scoped by ownership so
// a user can only unblock their own entries, and only within the App that owns
// them (requirements 6.4, 12.6, 17.3). It reports whether a row was deleted.
func (d *DB) deleteBlockOwned(ctx context.Context, table, appID, larkID, target string) (bool, error) {
	if _, ok := blockTables[table]; !ok {
		return false, fmt.Errorf("db: invalid block table %q", table)
	}
	q := "DELETE FROM " + table + " WHERE app_id = ? AND lark_id = ? AND target = ?"
	res, err := d.db.ExecContext(ctx, q, appID, larkID, target)
	if err != nil {
		return false, fmt.Errorf("delete %s: %w", table, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete %s rows affected: %w", table, err)
	}
	return n > 0, nil
}

// selectUserBlock returns all blocked targets for (appID, larkID) in one block
// table, in stable ascending order (requirements 6.6, 12.8, 18.3). Rows owned by
// another App are never visible.
func (d *DB) selectUserBlock(ctx context.Context, table, appID, larkID string) ([]string, error) {
	if _, ok := blockTables[table]; !ok {
		return nil, fmt.Errorf("db: invalid block table %q", table)
	}
	q := "SELECT target FROM " + table + " WHERE app_id = ? AND lark_id = ? ORDER BY target"
	rows, err := d.db.QueryContext(ctx, q, appID, larkID)
	if err != nil {
		return nil, fmt.Errorf("select %s: %w", table, err)
	}
	defer rows.Close()

	var targets []string
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			return nil, fmt.Errorf("scan %s target: %w", table, err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s: %w", table, err)
	}
	return targets, nil
}

// --- block_sender ---

// InsertBlockSender idempotently blocks a sender address for (appID, larkID).
func (d *DB) InsertBlockSender(ctx context.Context, appID, larkID, target string) error {
	if err := requireAppID(appID); err != nil {
		return err
	}
	return d.insertBlock(ctx, tableBlockSender, appID, larkID, target)
}

// DeleteBlockSenderOwned unblocks a sender address, scoped to (appID, larkID).
func (d *DB) DeleteBlockSenderOwned(ctx context.Context, appID, larkID, target string) (bool, error) {
	if err := requireAppID(appID); err != nil {
		return false, err
	}
	return d.deleteBlockOwned(ctx, tableBlockSender, appID, larkID, target)
}

// SelectUserBlockSender lists the blocked sender addresses of (appID, larkID) in
// stable order.
func (d *DB) SelectUserBlockSender(ctx context.Context, appID, larkID string) ([]string, error) {
	if err := requireAppID(appID); err != nil {
		return nil, err
	}
	return d.selectUserBlock(ctx, tableBlockSender, appID, larkID)
}

// --- block_domain ---

// InsertBlockDomain idempotently blocks a sender domain for (appID, larkID).
func (d *DB) InsertBlockDomain(ctx context.Context, appID, larkID, target string) error {
	if err := requireAppID(appID); err != nil {
		return err
	}
	return d.insertBlock(ctx, tableBlockDomain, appID, larkID, target)
}

// DeleteBlockDomainOwned unblocks a sender domain, scoped to (appID, larkID).
func (d *DB) DeleteBlockDomainOwned(ctx context.Context, appID, larkID, target string) (bool, error) {
	if err := requireAppID(appID); err != nil {
		return false, err
	}
	return d.deleteBlockOwned(ctx, tableBlockDomain, appID, larkID, target)
}

// SelectUserBlockDomain lists the blocked sender domains of (appID, larkID) in
// stable order.
func (d *DB) SelectUserBlockDomain(ctx context.Context, appID, larkID string) ([]string, error) {
	if err := requireAppID(appID); err != nil {
		return nil, err
	}
	return d.selectUserBlock(ctx, tableBlockDomain, appID, larkID)
}

// --- block_receiver ---

// InsertBlockReceiver idempotently blocks a receiver address for (appID, larkID).
func (d *DB) InsertBlockReceiver(ctx context.Context, appID, larkID, target string) error {
	if err := requireAppID(appID); err != nil {
		return err
	}
	return d.insertBlock(ctx, tableBlockReceiver, appID, larkID, target)
}

// DeleteBlockReceiverOwned unblocks a receiver address, scoped to (appID, larkID).
func (d *DB) DeleteBlockReceiverOwned(ctx context.Context, appID, larkID, target string) (bool, error) {
	if err := requireAppID(appID); err != nil {
		return false, err
	}
	return d.deleteBlockOwned(ctx, tableBlockReceiver, appID, larkID, target)
}

// SelectUserBlockReceiver lists the blocked receiver addresses of (appID,
// larkID) in stable order.
func (d *DB) SelectUserBlockReceiver(ctx context.Context, appID, larkID string) ([]string, error) {
	if err := requireAppID(appID); err != nil {
		return nil, err
	}
	return d.selectUserBlock(ctx, tableBlockReceiver, appID, larkID)
}
