package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrDomainBoundToOther is returned by InsertDomain when the requested domain is
// already bound to a *different* User_Key. domain is the PRIMARY KEY of
// domain_user, so a domain is globally unique across the whole database: it can
// belong to exactly one (App_ID, open_id) pair. Binding a domain that is already
// bound to the same User_Key is treated as an idempotent success (nil error);
// every other collision — same open_id under a different App, or a different
// open_id entirely — is a conflict (requirements 3.3, 4.16). Callers can test for
// it with errors.Is to translate it into a user-facing "domain unavailable"
// message while still distinguishing it from an infrastructure error.
var ErrDomainBoundToOther = errors.New("db: domain already bound to another user")

// InsertDomain binds domain to the User_Key (appID, larkID) (requirements 3.1,
// 3.3, 4.1). requireAppID runs first, so an invalid App_ID is rejected before any
// SQL is executed and the database is left untouched (requirement 4.11).
//
// The domain column is the PRIMARY KEY of domain_user, so
// INSERT ... ON CONFLICT(domain) DO NOTHING guarantees a re-insert never creates
// a duplicate row, and no two Apps can ever hold the same domain
// (requirement 4.16).
//
// Binding semantics for an already-bound domain:
//   - already bound to the same (appID, larkID) -> idempotent success (nil)
//   - bound to any other User_Key, including the same open_id under a different
//     App_ID -> ErrDomainBoundToOther
//
// The approach is: attempt the idempotent insert, inspect RowsAffected, and only
// when nothing was inserted (a conflict) read the current owner back to decide
// between idempotent success and a cross-user conflict. The read-back observes
// the committed winner because the conflicting insert ran in autocommit mode.
func (d *DB) InsertDomain(ctx context.Context, domain, appID, larkID string) error {
	if err := requireAppID(appID); err != nil {
		return err
	}

	res, err := d.db.ExecContext(ctx,
		`INSERT INTO domain_user (domain, app_id, lark_id) VALUES (?, ?, ?)
		 ON CONFLICT(domain) DO NOTHING`,
		domain, appID, larkID,
	)
	if err != nil {
		return fmt.Errorf("insert domain: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("insert domain rows affected: %w", err)
	}
	if n == 1 {
		return nil // freshly inserted
	}

	// n == 0: the domain already existed. Read back the full owning User_Key to
	// distinguish an idempotent re-bind by the same user of the same App from a
	// cross-user (or cross-App) conflict.
	ownerAppID, ownerLarkID, found, err := d.SelectByDomain(ctx, domain)
	if err != nil {
		return fmt.Errorf("insert domain read-back owner: %w", err)
	}
	if !found || ownerAppID != appID || ownerLarkID != larkID {
		return ErrDomainBoundToOther
	}
	return nil // same User_Key: idempotent success
}

// DeleteDomainOwned removes the (domain, appID, larkID) binding, scoped by the
// full User_Key so a user can only ever delete their own binding and never one
// belonging to the same open_id under a different App (requirements 3.4, 4.8,
// 4.10, 17.3). requireAppID runs first, so an invalid App_ID deletes nothing
// (requirement 4.11). It reports whether a row was actually deleted, letting
// callers tell "unbound your domain" from "nothing to unbind / not yours"
// without a separate query.
//
// Because default_domain has a composite FOREIGN KEY (domain, app_id, lark_id)
// ... ON DELETE CASCADE onto domain_user, deleting a domain that is also the
// user's default clears the matching default_domain row automatically
// (requirements 3.4, 4.3) — provided foreign_keys is enforced on the connection,
// which the DSN pragma guarantees for every pooled connection (requirement 11.2).
func (d *DB) DeleteDomainOwned(ctx context.Context, domain, appID, larkID string) (bool, error) {
	if err := requireAppID(appID); err != nil {
		return false, err
	}

	res, err := d.db.ExecContext(ctx,
		`DELETE FROM domain_user WHERE domain = ? AND app_id = ? AND lark_id = ?`,
		domain, appID, larkID,
	)
	if err != nil {
		return false, fmt.Errorf("delete domain owned: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete domain owned rows affected: %w", err)
	}
	return n > 0, nil
}

// SelectByDomain returns the complete User_Key that owns domain. found is false
// (with a nil error) when no binding exists, so a missing domain is an ordinary,
// non-error outcome (requirement 4.1).
//
// It takes no appID: domain is globally unique, so the row itself carries the
// owning App_ID (requirement 4.16). Per-message routing goes through the
// in-memory map; this is mainly the read-back path of InsertDomain's conflict
// branch, so it is not on the hot path.
func (d *DB) SelectByDomain(ctx context.Context, domain string) (appID, larkID string, found bool, err error) {
	err = d.db.QueryRowContext(ctx,
		`SELECT app_id, lark_id FROM domain_user WHERE domain = ?`, domain,
	).Scan(&appID, &larkID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("select by domain: %w", err)
	}
	return appID, larkID, true, nil
}

// SelectUserDomains returns all domains bound to the User_Key (appID, larkID) in
// a stable, ascending order (requirement 18.3), so list rendering and pagination
// are deterministic. The (app_id, lark_id) equality pair is the whole WHERE
// clause, so the same open_id under a different App is a different, invisible
// data set (requirements 4.2, 4.8, 4.10); the domain_user_app_lark_idx index
// serves it without scanning the table.
func (d *DB) SelectUserDomains(ctx context.Context, appID, larkID string) ([]string, error) {
	if err := requireAppID(appID); err != nil {
		return nil, err
	}

	rows, err := d.db.QueryContext(ctx,
		`SELECT domain FROM domain_user
		  WHERE app_id = ? AND lark_id = ?
		  ORDER BY domain`,
		appID, larkID,
	)
	if err != nil {
		return nil, fmt.Errorf("select user domains: %w", err)
	}
	defer rows.Close()

	var domains []string
	for rows.Next() {
		var domain string
		if err := rows.Scan(&domain); err != nil {
			return nil, fmt.Errorf("scan user domain: %w", err)
		}
		domains = append(domains, domain)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user domains: %w", err)
	}
	return domains, nil
}

// CountAllDomains returns the total number of domain bindings across every
// App_ID (whole-database stats).
func (d *DB) CountAllDomains(ctx context.Context) (int, error) {
	var n int
	if err := d.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM domain_user`,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("count all domains: %w", err)
	}
	return n, nil
}

// CountDomainsByApp returns the number of domain bindings owned by appID. It is
// what the startup Orphan_App_ID warning reports so the operator can see how much
// data an unconfigured App_ID still holds (requirement 5.10). It deliberately
// does NOT require appID to be a valid configured App_ID beyond shape validation:
// Orphan_App_IDs come from the database, and their rows are kept, never touched.
func (d *DB) CountDomainsByApp(ctx context.Context, appID string) (int, error) {
	if err := requireAppID(appID); err != nil {
		return 0, err
	}

	var n int
	if err := d.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM domain_user WHERE app_id = ?`, appID,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("count domains by app: %w", err)
	}
	return n, nil
}

// SelectAllUniqueLarkIDs returns every distinct open_id that owns at least one
// domain *under appID*, in a stable ascending order (requirements 10.3, 18.3).
// It is the recipient set for an administrator broadcast, which is always scoped
// to one App: DISTINCT collapses users who own multiple domains to a single entry
// so each user is messaged once, and the app_id equality condition guarantees no
// recipient of another App can ever enter the set.
func (d *DB) SelectAllUniqueLarkIDs(ctx context.Context, appID string) ([]string, error) {
	if err := requireAppID(appID); err != nil {
		return nil, err
	}

	rows, err := d.db.QueryContext(ctx,
		`SELECT DISTINCT lark_id FROM domain_user WHERE app_id = ? ORDER BY lark_id`,
		appID,
	)
	if err != nil {
		return nil, fmt.Errorf("select all unique lark ids: %w", err)
	}
	defer rows.Close()

	var larkIDs []string
	for rows.Next() {
		var larkID string
		if err := rows.Scan(&larkID); err != nil {
			return nil, fmt.Errorf("scan unique lark id: %w", err)
		}
		larkIDs = append(larkIDs, larkID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unique lark ids: %w", err)
	}
	return larkIDs, nil
}

// DomainUser is a single domain -> User_Key binding row. It is the element type
// returned by SelectAllDomainUser for the one-shot startup load of the in-memory
// domain -> (App_ID, open_id) routing map (requirements 4.9, 11.8).
type DomainUser struct {
	Domain string
	AppID  string
	LarkID string
}

// SelectAllDomainUser returns every (domain, app_id, lark_id) binding in a stable
// ascending order by domain (requirement 18.3). It returns ALL rows, including
// those owned by an Orphan_App_ID: the routing map is loaded whole so an inbound
// mail for an orphaned domain resolves to a known owner and is reported as such,
// rather than looking like an unbound domain (requirements 4.9, 5.10).
//
// It exists to populate the in-memory routing map once at startup (via io.Init);
// per-message routing then hits that map, and single-domain reads use
// SelectByDomain, so this bulk scan is not on the hot path.
func (d *DB) SelectAllDomainUser(ctx context.Context) ([]DomainUser, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT domain, app_id, lark_id FROM domain_user ORDER BY domain`,
	)
	if err != nil {
		return nil, fmt.Errorf("select all domain_user: %w", err)
	}
	defer rows.Close()

	var out []DomainUser
	for rows.Next() {
		var du DomainUser
		if err := rows.Scan(&du.Domain, &du.AppID, &du.LarkID); err != nil {
			return nil, fmt.Errorf("scan domain_user: %w", err)
		}
		out = append(out, du)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate domain_user: %w", err)
	}
	return out, nil
}
