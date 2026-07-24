package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

// maxErrorSummaryLen bounds the length (in runes, not bytes, so multibyte
// summaries such as the Chinese "获取收件人失败" are never split mid-character)
// of the error_summary column. The broadcast state machine only ever stores
// already-sanitized, human-facing summaries here (requirement 13.13): a short
// phrase or a count like "12 封发送失败". Raw DB/network errors, tokens, URLs and
// stack traces are the callers' responsibility to keep out — they belong in
// logs and the in-memory error aggregation, never in this column or on a card.
// The writers below nonetheless enforce this cap defensively so a caller that
// passes an unexpectedly long summary can never bloat the row or a rendered
// card.
const maxErrorSummaryLen = 500

// BroadcastResult is the full, persisted view of a broadcast job (requirement
// 13.13). It is returned by CreateBroadcastJob (for the idempotent replay path)
// and GetBroadcast so the channel layer can render an accurate receipt without a
// second query: the done "成功 X / 失败 Y" counts and the safe ErrorSummary for a
// failed/interrupted job. Because ErrorSummary is persisted, a receipt is
// reproducible even after a restart (replay still yields counts and summary).
type BroadcastResult struct {
	RequestID    string
	Status       string
	ErrorSummary string
	Total        int
	Sent         int
	Failed       int
}

// ErrBroadcastNotFound is returned by GetBroadcast when no broadcast_job row
// exists for the request_id. A missing broadcast is an ordinary "never created"
// outcome — not an infrastructure failure — so it is exposed as a distinguishable
// sentinel that callers match with errors.Is rather than folded into a generic
// error. It wraps sql.ErrNoRows so code that already tests for that also matches.
var ErrBroadcastNotFound = fmt.Errorf("db: broadcast job not found: %w", sql.ErrNoRows)

// CreateBroadcastJob inserts a fresh pending broadcast job, or reports that one
// already exists for request_id (requirements 13.3, 16.10). request_id is the
// PRIMARY KEY, so INSERT ... ON CONFLICT(request_id) DO NOTHING is the DB-level
// idempotency safeguard: a duplicate confirmation (double click, redelivered
// event, restart replay) can never create a second job or resend.
//
// Return contract:
//   - created == true  (RowsAffected == 1): a new pending row was inserted; cur
//     is that pending result (zero counts, empty summary).
//   - created == false (RowsAffected == 0): a job already existed; cur is the
//     FULL existing BroadcastResult read back, including any terminal counts and
//     error_summary set since. This is the replay path the io/lark layer uses to
//     render a receipt without resending.
//
// created_at and updated_at are both stamped with the current Unix time on
// insert.
func (d *DB) CreateBroadcastJob(ctx context.Context, reqID, msg string) (created bool, cur BroadcastResult, err error) {
	now := time.Now().Unix()
	res, err := d.db.ExecContext(ctx,
		`INSERT INTO broadcast_job
		     (request_id, message, status, total, sent, failed, error_summary, created_at, updated_at)
		 VALUES (?, ?, ?, 0, 0, 0, '', ?, ?)
		 ON CONFLICT(request_id) DO NOTHING`,
		reqID, msg, BroadcastStatusPending, now, now,
	)
	if err != nil {
		return false, BroadcastResult{}, fmt.Errorf("create broadcast job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, BroadcastResult{}, fmt.Errorf("create broadcast job rows affected: %w", err)
	}
	if n == 1 {
		// Freshly inserted: the pending result is exactly what we wrote, so
		// return it directly without a read-back round trip.
		return true, BroadcastResult{RequestID: reqID, Status: BroadcastStatusPending}, nil
	}

	// n == 0: a job for this request_id already exists (the idempotency/replay
	// path). Read the full current state back so the caller can render the
	// existing outcome — including terminal counts and the persisted summary.
	existing, err := d.GetBroadcast(ctx, reqID)
	if err != nil {
		return false, BroadcastResult{}, fmt.Errorf("create broadcast job read-back: %w", err)
	}
	return false, existing, nil
}

// MarkBroadcastRunning performs the pending -> running transition (requirements
// 13.11, 13.12). It is a CONDITIONAL update guarded by "AND status='pending'",
// which makes it the send-gate ownership acquisition: only the caller that
// observes ok == true (RowsAffected == 1) has taken exclusive ownership of the
// job and may begin sending. Any other caller — because the job is already
// running (concurrent owner) or already in a terminal state — gets ok == false
// and MUST NOT send. This forbids the illegal jumps a blind UPDATE would allow.
func (d *DB) MarkBroadcastRunning(ctx context.Context, reqID string) (ok bool, err error) {
	res, err := d.db.ExecContext(ctx,
		`UPDATE broadcast_job SET status = ?, updated_at = ?
		 WHERE request_id = ? AND status = ?`,
		BroadcastStatusRunning, time.Now().Unix(), reqID, BroadcastStatusPending,
	)
	if err != nil {
		return false, fmt.Errorf("mark broadcast running: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark broadcast running rows affected: %w", err)
	}
	return n == 1, nil
}

// MarkBroadcastFailed performs the pending -> failed transition (requirement
// 13.12). It is the startup-failure fallback the worker uses when it cannot even
// acquire the running ownership (e.g. MarkBroadcastRunning errored): a best-effort
// attempt to move the job out of pending into a terminal failed state so a
// restart does not resume it. It is CONDITIONAL on "AND status='pending'", so it
// only ever affects a job that never started; ok == false means the job was no
// longer pending (already running/terminal) and was left untouched. If this write
// itself fails, the job stays pending and startup recovery (RecoverInterrupted-
// Broadcasts) will later mark it interrupted. The summary is sanitized to the
// length cap before storage.
func (d *DB) MarkBroadcastFailed(ctx context.Context, reqID, summary string) (ok bool, err error) {
	res, err := d.db.ExecContext(ctx,
		`UPDATE broadcast_job SET status = ?, error_summary = ?, updated_at = ?
		 WHERE request_id = ? AND status = ?`,
		BroadcastStatusFailed, truncateSummary(summary), time.Now().Unix(), reqID, BroadcastStatusPending,
	)
	if err != nil {
		return false, fmt.Errorf("mark broadcast failed: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark broadcast failed rows affected: %w", err)
	}
	return n == 1, nil
}

// FinishBroadcast performs the running -> terminal transition (requirements
// 13.6, 13.8, 13.11), writing the final counts and sanitized summary. status
// MUST be one of done/failed/interrupted; any other value (including pending or
// running) is rejected with an error rather than written, so the column can
// never hold a non-terminal "final" state.
//
// total is the recipient count resolved for the job and is persisted here at
// finalize time (P1-1): CreateBroadcastJob inserts total = 0, so the terminal
// write is the single point that records the real recipient total alongside
// sent/failed. This keeps the BroadcastResult contract complete for GetBroadcast
// and the idempotent-replay read-back. When the recipient count is unknown (the
// recipient query itself failed), the caller passes total = 0.
//
// The update is CONDITIONAL on "AND status='running'". This is what forbids
// out-of-declaration jumps:
//   - a job still pending (an illegal pending -> done/failed/interrupted jump,
//     e.g. because the running ownership was never acquired) matches 0 rows,
//     so ok == false and the state stays pending (the key P1-1 safeguard);
//   - a job already terminal matches 0 rows too, so a terminal state is never
//     overwritten by a late or duplicate finalize.
//
// Only a job currently running is finalized (ok == true, RowsAffected == 1).
func (d *DB) FinishBroadcast(ctx context.Context, reqID, status string, total, sent, failed int, summary string) (ok bool, err error) {
	if !isTerminalStatus(status) {
		return false, fmt.Errorf("finish broadcast: %q is not a terminal status (want one of %s/%s/%s)",
			status, BroadcastStatusDone, BroadcastStatusFailed, BroadcastStatusInterrupted)
	}
	res, err := d.db.ExecContext(ctx,
		`UPDATE broadcast_job SET status = ?, total = ?, sent = ?, failed = ?, error_summary = ?, updated_at = ?
		 WHERE request_id = ? AND status = ?`,
		status, total, sent, failed, truncateSummary(summary), time.Now().Unix(), reqID, BroadcastStatusRunning,
	)
	if err != nil {
		return false, fmt.Errorf("finish broadcast: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("finish broadcast rows affected: %w", err)
	}
	return n == 1, nil
}

// GetBroadcast reads the full BroadcastResult for request_id (requirement
// 13.13). A row that does not exist yields ErrBroadcastNotFound (which wraps
// sql.ErrNoRows), a distinguishable outcome the caller treats as "never
// created" rather than an infrastructure error.
func (d *DB) GetBroadcast(ctx context.Context, reqID string) (BroadcastResult, error) {
	var r BroadcastResult
	err := d.db.QueryRowContext(ctx,
		`SELECT request_id, status, total, sent, failed, error_summary
		   FROM broadcast_job WHERE request_id = ?`, reqID,
	).Scan(&r.RequestID, &r.Status, &r.Total, &r.Sent, &r.Failed, &r.ErrorSummary)
	if errors.Is(err, sql.ErrNoRows) {
		return BroadcastResult{}, ErrBroadcastNotFound
	}
	if err != nil {
		return BroadcastResult{}, fmt.Errorf("get broadcast: %w", err)
	}
	return r, nil
}

// isTerminalStatus reports whether status is one of the three terminal states of
// the broadcast state machine (requirement 13.11). done/failed/interrupted are
// terminal; pending/running are not.
func isTerminalStatus(status string) bool {
	switch status {
	case BroadcastStatusDone, BroadcastStatusFailed, BroadcastStatusInterrupted:
		return true
	default:
		return false
	}
}

// truncateSummary caps an error summary to maxErrorSummaryLen runes. The
// byte-length fast path avoids a rune conversion for the common short summary;
// only a summary whose byte length exceeds the cap can possibly exceed it in
// runes, so it is measured and, if needed, cut on a rune boundary.
func truncateSummary(s string) string {
	if len(s) <= maxErrorSummaryLen {
		return s
	}
	if utf8.RuneCountInString(s) <= maxErrorSummaryLen {
		return s
	}
	return string([]rune(s)[:maxErrorSummaryLen])
}
