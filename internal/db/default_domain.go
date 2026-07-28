package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"time"

	petname "github.com/dustinkirkland/golang-petname"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Tunables for the "quick start" default-domain binding. The busy values are
// small on purpose: the DSN already carries busy_timeout(5000), so the driver's
// own busy handler absorbs the vast majority of write-lock contention before
// ever surfacing SQLITE_BUSY; the retry loop here is a bounded
// belt-and-suspenders layer on top (requirement 3.5).
//
// Name collisions are handled by a bounded, tiered regenerate path that gives up
// readability for collision-resistance only as far as each attempt forces it
// (requirement 3.5), trading length, readability, and duplicate rate against one
// another:
//   - tier 1 — a bare common Name ("fox"): shortest and most readable, but drawn
//     from a small word list, so only a few tries before escalating;
//   - tier 2 — an adjective-Name ("brave-fox"): a much larger space at a modest
//     length cost, so it gets the most tries;
//   - tier 3 — an opaque random label: an effectively collision-free last resort
//     that guarantees the loop terminates even under pathological contention.
//
// Each candidate is probed against domain_user's UNIQUE(domain); a collision
// (RowsAffected==0) advances to the next attempt, escalating tier once a tier's
// attempt budget is spent.
const (
	bindMaxBusyRetries = 5
	bindBaseBackoff    = 5 * time.Millisecond

	bindNameAttempts    = 3  // tier 1: bare common Name
	bindAdjNameAttempts = 10 // tier 2: adjective-Name
	bindRandomAttempts  = 3  // tier 3: opaque random label
	bindMaxNameAttempts = bindNameAttempts + bindAdjNameAttempts + bindRandomAttempts
)

// BindDefaultDomainTx implements the "quick start" flow: it guarantees the user
// identified by larkID ends up with exactly one default domain of the form
// "<random>.<defaultMailDomain>", and that any number of concurrent callers for
// the same user all return the identical domain (requirements 3.5, 16.10).
//
// defaultMailDomain is the caller's config.DefaultMailDomain (the allocation
// parent, e.g. "example.com") — deliberately NOT config.MailDomain, which is
// only the MX target / SMTP greeting host (e.g. "mx.example.com").
//
// Guarantees:
//   - At most one row in default_domain per user (enforced by its lark_id
//     PRIMARY KEY; this method never uses INSERT OR REPLACE, which would churn
//     the row and its FK children).
//   - All concurrent callers return the same domain: exactly one writer wins the
//     ON CONFLICT(lark_id) race and commits its random domain; every loser rolls
//     back the random domain_user row it speculatively inserted (leaving no
//     orphan) and reads the winner's domain back.
//   - Idempotent: a caller that already has a default domain returns it without
//     contending for the write lock (fast path).
//   - Self-healing after unbind: because default_domain.domain has an FK
//     ON DELETE CASCADE onto domain_user(domain) (requirement 3.4), unbinding the
//     default domain removes the default_domain row, so the next call observes no
//     default and generates a fresh routable domain.
//
// Concurrency model: the DSN sets _txlock=immediate, so BeginTx issues
// BEGIN IMMEDIATE and acquires the write lock up front. SQLite permits a single
// writer at a time, so the bind transactions are fully serialized; a loser's
// transaction therefore begins only after the winner has committed and can read
// the winner's row back within its own transaction. Write-lock contention that
// outlives busy_timeout surfaces as SQLITE_BUSY and is retried with bounded
// backoff.
func (d *DB) BindDefaultDomainTx(ctx context.Context, larkID, defaultMailDomain string) (domain string, err error) {
	var lastErr error
	for attempt := 0; attempt <= bindMaxBusyRetries; attempt++ {
		domain, err = d.bindDefaultDomainAttempt(ctx, larkID, defaultMailDomain)
		if err == nil {
			return domain, nil
		}
		if !isBusyErr(err) {
			return "", err
		}
		lastErr = err
		if attempt == bindMaxBusyRetries {
			break
		}
		// Bounded, cancellable backoff before retrying the whole attempt.
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(busyBackoff(attempt)):
		}
	}
	return "", fmt.Errorf("bind default domain: database busy after %d attempts: %w", bindMaxBusyRetries+1, lastErr)
}

// bindDefaultDomainAttempt performs one full attempt: the idempotent fast path
// followed, when needed, by the conflict-winner transaction. It is retried by
// BindDefaultDomainTx only on SQLITE_BUSY.
func (d *DB) bindDefaultDomainAttempt(ctx context.Context, larkID, defaultMailDomain string) (string, error) {
	// 1. Idempotent fast path: if the user already has a default domain, return
	// it without taking the write lock. The FK integrity constraint guarantees
	// the referenced domain_user row still exists, so no extra existence check
	// is needed. This also covers the common repeat-call case cheaply.
	if dom, ok, err := d.selectDefaultDomain(ctx, d.db, larkID); err != nil {
		return "", err
	} else if ok {
		return dom, nil
	}

	// 2. Conflict-winner transaction. _txlock=immediate => BEGIN IMMEDIATE.
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// 2b. Establish a savepoint so a race loser can undo just the speculative
	// domain_user insert (below) without discarding the transaction.
	if _, err := tx.ExecContext(ctx, "SAVEPOINT bind_default"); err != nil {
		return "", fmt.Errorf("savepoint: %w", err)
	}

	// 2c. Insert a fresh random domain owned by larkID, regenerating the label
	// on the (extremely rare) chance it is already taken by anyone. ON CONFLICT
	// DO NOTHING lets a collision report RowsAffected==0 without erroring or
	// dirtying the savepoint, so we can simply try another label.
	candidate := ""
	for i := 0; i < bindMaxNameAttempts; i++ {
		name := d.generateDomainLabel(i) + "." + defaultMailDomain
		res, err := tx.ExecContext(ctx,
			`INSERT INTO domain_user (domain, lark_id) VALUES (?, ?)
			 ON CONFLICT(domain) DO NOTHING`,
			name, larkID,
		)
		if err != nil {
			return "", fmt.Errorf("insert random domain_user: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return "", fmt.Errorf("insert random domain_user rows affected: %w", err)
		}
		if n == 1 {
			candidate = name
			break
		}
		// n == 0: the generated domain already exists; regenerate and retry.
	}
	if candidate == "" {
		return "", fmt.Errorf("bind default domain: could not generate a unique domain after %d attempts", bindMaxNameAttempts)
	}

	// 2d. Attempt to claim the user's single default_domain slot. ON
	// CONFLICT(lark_id) DO NOTHING is the linearization point of the race: at
	// most one concurrent caller inserts the row.
	res, err := tx.ExecContext(ctx,
		`INSERT INTO default_domain (lark_id, domain) VALUES (?, ?)
		 ON CONFLICT(lark_id) DO NOTHING`,
		larkID, candidate,
	)
	if err != nil {
		return "", fmt.Errorf("insert default_domain: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("insert default_domain rows affected: %w", err)
	}

	if n == 1 {
		// Winner: our random domain is now this user's default. COMMIT (which
		// also releases the savepoint) and return it.
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit winner: %w", err)
		}
		committed = true
		return candidate, nil
	}

	// Loser: a concurrent caller already set this user's default_domain. Undo
	// our speculative domain_user insert so no orphan random domain lingers,
	// then read the winner's domain back within this same transaction (the
	// winner committed before this transaction acquired the write lock, so its
	// row is visible here).
	if _, err := tx.ExecContext(ctx, "ROLLBACK TO bind_default"); err != nil {
		return "", fmt.Errorf("rollback to savepoint: %w", err)
	}
	winner, ok, err := d.selectDefaultDomain(ctx, tx, larkID)
	if err != nil {
		return "", err
	}
	if !ok {
		// Should be unreachable: DO NOTHING affected 0 rows only because a row
		// for this lark_id already exists. Treat a missing read-back as a real
		// error rather than returning an empty domain.
		return "", errors.New("bind default domain: lost the race but no winner row found")
	}
	if _, err := tx.ExecContext(ctx, "RELEASE bind_default"); err != nil {
		return "", fmt.Errorf("release savepoint: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit loser: %w", err)
	}
	committed = true
	return winner, nil
}

// rowQuerier is the read surface shared by *sql.DB and *sql.Tx, letting
// selectDefaultDomain run either against the pool (autocommit fast path) or
// inside the conflict-winner transaction (loser read-back).
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// selectDefaultDomain returns the user's current default domain. ok is false
// (nil error) when the user has no default, which is an ordinary outcome the
// caller handles by generating one.
func (d *DB) selectDefaultDomain(ctx context.Context, q rowQuerier, larkID string) (domain string, ok bool, err error) {
	err = q.QueryRowContext(ctx,
		`SELECT domain FROM default_domain WHERE lark_id = ?`, larkID,
	).Scan(&domain)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("select default domain: %w", err)
	}
	return domain, true, nil
}

// generateDomainLabel returns the subdomain label to try on the given 0-based
// attempt. Tests inject d.randName to force deterministic labels/collisions,
// bypassing the tiering; in normal operation the attempt index selects the tier
// (see the bind*Attempts constants), escalating from a short, readable Name
// toward an opaque random label as earlier candidates collide. The petname
// package maintains substantially larger word lists than would be practical to
// duplicate here; the domain_user unique constraint and the caller's regenerate
// loop remain the source of truth for collisions.
func (d *DB) generateDomainLabel(attempt int) string {
	if d.randName != nil {
		return d.randName()
	}
	switch {
	case attempt < bindNameAttempts:
		return petname.Name() // tier 1: "fox"
	case attempt < bindNameAttempts+bindAdjNameAttempts:
		return petname.Generate(2, "-") // tier 2: "brave-fox"
	default:
		return randomLabel() // tier 3: opaque
	}
}

// randomLabel produces an opaque, DNS-safe label for the final generation tier:
// a leading letter followed by lowercase alphanumerics. Its ~26*36^11 space
// makes a collision astronomically unlikely, so it is the guaranteed
// terminating fallback once the readable tiers are exhausted.
func randomLabel() string {
	const (
		letters = "abcdefghijklmnopqrstuvwxyz"
		alnum   = "abcdefghijklmnopqrstuvwxyz0123456789"
		length  = 12
	)
	b := make([]byte, length)
	b[0] = letters[mrand.IntN(len(letters))]
	for i := 1; i < length; i++ {
		b[i] = alnum[mrand.IntN(len(alnum))]
	}
	return string(b)
}

// isBusyErr reports whether err is a SQLite busy/locked condition worth retrying.
// modernc.org/sqlite surfaces these as *sqlite.Error; masking to the primary
// result code catches the extended variants (BUSY_SNAPSHOT, LOCKED_SHAREDCACHE,
// ...) as well.
func isBusyErr(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	primary := se.Code() & 0xff
	return primary == sqlite3.SQLITE_BUSY || primary == sqlite3.SQLITE_LOCKED
}

// busyBackoff returns the sleep before the next retry: a short exponential ramp
// (5ms, 10ms, 20ms, ...) with additive jitter to desynchronize competing
// callers that all backed off together.
func busyBackoff(attempt int) time.Duration {
	base := bindBaseBackoff << attempt
	jitter := time.Duration(mrand.Int64N(int64(bindBaseBackoff)))
	return base + jitter
}
