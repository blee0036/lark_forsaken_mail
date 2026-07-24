package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrDomainBoundToOther is returned by InsertDomain when the requested domain is
// already bound to a *different* user. Binding a domain that is already bound to
// the same user is treated as an idempotent success (nil error); only a
// cross-user collision is a conflict (requirement 3.3). Callers can test for it
// with errors.Is to translate it into a user-facing "domain unavailable" message
// while still distinguishing it from an infrastructure error.
var ErrDomainBoundToOther = errors.New("db: domain already bound to another user")

// InsertDomain binds domain to larkID (requirements 3.1, 3.3). The domain column
// is the PRIMARY KEY of domain_user, so INSERT ... ON CONFLICT(domain) DO NOTHING
// guarantees a re-insert never creates a duplicate row.
//
// Binding semantics for an already-bound domain:
//   - already bound to the same larkID -> idempotent success (returns nil)
//   - already bound to a different user -> ErrDomainBoundToOther
//
// The approach is: attempt the idempotent insert, inspect RowsAffected, and only
// when nothing was inserted (a conflict) read the current owner back to decide
// between idempotent success and a cross-user conflict. The read-back observes
// the committed winner because the conflicting insert ran in autocommit mode.
func (d *DB) InsertDomain(ctx context.Context, domain, larkID string) error {
	res, err := d.db.ExecContext(ctx,
		`INSERT INTO domain_user (domain, lark_id) VALUES (?, ?)
		 ON CONFLICT(domain) DO NOTHING`,
		domain, larkID,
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

	// n == 0: the domain already existed. Read back the owner to distinguish an
	// idempotent re-bind by the same user from a cross-user conflict.
	owner, found, err := d.SelectByDomain(ctx, domain)
	if err != nil {
		return fmt.Errorf("insert domain read-back owner: %w", err)
	}
	if !found || owner != larkID {
		return ErrDomainBoundToOther
	}
	return nil // same owner: idempotent success
}

// DeleteDomainOwned removes the (domain, larkID) binding, scoped by ownership so
// a user can only ever delete their own binding (requirements 3.4, 17.3). It
// reports whether a row was actually deleted, letting callers tell "unbound your
// domain" from "nothing to unbind / not yours" without a separate query.
//
// Because default_domain.domain has a FOREIGN KEY ... ON DELETE CASCADE onto
// domain_user(domain), deleting a domain that is also the user's default clears
// the matching default_domain row automatically (requirement 3.4) — provided
// foreign_keys is enforced on the connection, which the DSN pragma guarantees
// for every pooled connection (requirement 11.2).
func (d *DB) DeleteDomainOwned(ctx context.Context, domain, larkID string) (bool, error) {
	res, err := d.db.ExecContext(ctx,
		`DELETE FROM domain_user WHERE domain = ? AND lark_id = ?`,
		domain, larkID,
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

// SelectByDomain returns the owner of domain for routing lookups. found is false
// (with a nil error) when no binding exists, so a missing domain is an ordinary,
// non-error outcome the caller handles by skipping delivery (requirement 4.1).
func (d *DB) SelectByDomain(ctx context.Context, domain string) (larkID string, found bool, err error) {
	err = d.db.QueryRowContext(ctx,
		`SELECT lark_id FROM domain_user WHERE domain = ?`, domain,
	).Scan(&larkID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("select by domain: %w", err)
	}
	return larkID, true, nil
}

// SelectUserDomains returns all domains bound to larkID in a stable, ascending
// order (requirement 18.3), so list rendering and pagination are deterministic.
func (d *DB) SelectUserDomains(ctx context.Context, larkID string) ([]string, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT domain FROM domain_user WHERE lark_id = ? ORDER BY domain`, larkID,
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

// CountAllDomains returns the total number of domain bindings (for stats).
func (d *DB) CountAllDomains(ctx context.Context) (int, error) {
	var n int
	if err := d.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM domain_user`,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("count all domains: %w", err)
	}
	return n, nil
}

// SelectAllUniqueLarkIDs returns every distinct open_id that owns at least one
// domain, in a stable ascending order (requirement 18.3). It is the recipient
// set for administrator broadcasts (requirement 13): DISTINCT collapses users
// who own multiple domains to a single entry so each user is messaged once.
func (d *DB) SelectAllUniqueLarkIDs(ctx context.Context) ([]string, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT DISTINCT lark_id FROM domain_user ORDER BY lark_id`,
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

// DomainUser is a single domain -> owner binding row. It is the element type
// returned by SelectAllDomainUser for the one-shot startup load of the in-memory
// domain->user routing map (requirement 11.8).
type DomainUser struct {
	Domain string
	LarkID string
}

// SelectAllDomainUser returns every (domain, lark_id) binding in a stable
// ascending order by domain (requirement 18.3). It exists to populate the
// in-memory domain->user routing map once at startup (requirement 11.8, via
// io.Init); per-message routing then hits that in-memory map, and single-domain
// reads use SelectByDomain, so this bulk scan is not on the hot path.
func (d *DB) SelectAllDomainUser(ctx context.Context) ([]DomainUser, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT domain, lark_id FROM domain_user ORDER BY domain`,
	)
	if err != nil {
		return nil, fmt.Errorf("select all domain_user: %w", err)
	}
	defer rows.Close()

	var out []DomainUser
	for rows.Next() {
		var du DomainUser
		if err := rows.Scan(&du.Domain, &du.LarkID); err != nil {
			return nil, fmt.Errorf("scan domain_user: %w", err)
		}
		out = append(out, du)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate domain_user: %w", err)
	}
	return out, nil
}
