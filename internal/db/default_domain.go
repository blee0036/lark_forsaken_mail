package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Tunables for the "quick start" default-domain binding. The values are small
// on purpose: the DSN already carries busy_timeout(5000), so the driver's own
// busy handler absorbs the vast majority of write-lock contention before ever
// surfacing SQLITE_BUSY; the retry loop here is a bounded belt-and-suspenders
// layer on top (requirement 3.5). domainLabelLen/alphabet size the random label
// so accidental collisions with an existing domain are astronomically unlikely,
// making the regenerate path effectively dead code outside tests.
const (
	bindMaxBusyRetries   = 5
	bindBaseBackoff      = 5 * time.Millisecond
	bindMaxNameAttempts  = 8
	defaultDomainLabelLn = 12
)

// domainLabelAlphabet is a 32-symbol, DNS-safe alphabet (lowercase letters plus
// digits 2-7, i.e. RFC 4648 base32 lowercased). Its length divides 256 evenly,
// so mapping a random byte with a modulo introduces no bias. The first label
// character is drawn from the 26 letters only, keeping the label a valid, lower
// cased hostname label under the normalization applied elsewhere (requirement
// 19), and avoiding any all-digit label.
const (
	domainLabelAlphabet = "abcdefghijklmnopqrstuvwxyz234567"
	domainLabelLetters  = "abcdefghijklmnopqrstuvwxyz"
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
		name := d.generateDomainLabel() + "." + defaultMailDomain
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

// generateDomainLabel returns the next random subdomain label, using the
// test-injected generator when present and the crypto/rand default otherwise.
func (d *DB) generateDomainLabel() string {
	if d.randName != nil {
		return d.randName()
	}
	return randomDomainLabel()
}

// randomDomainLabel produces a DNS-safe, lowercase random label. It is backed by
// crypto/rand so a user's default routing subdomain is not guessable; on the
// (documented-as-impossible on Go 1.24+) chance crypto/rand fails, it falls back
// to math/rand so it still returns a usable label rather than panicking.
func randomDomainLabel() string {
	b := make([]byte, defaultDomainLabelLn)
	if _, err := rand.Read(b); err != nil {
		for i := range b {
			b[i] = byte(mrand.UintN(256))
		}
	}
	out := make([]byte, defaultDomainLabelLn)
	// First character: a letter, so the label is never all-digits.
	out[0] = domainLabelLetters[int(b[0])%len(domainLabelLetters)]
	for i := 1; i < len(b); i++ {
		out[i] = domainLabelAlphabet[int(b[i])%len(domainLabelAlphabet)]
	}
	return string(out)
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
