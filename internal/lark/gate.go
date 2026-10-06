package lark

import (
	"errors"
	"sync/atomic"
)

// StartupGate is the PROCESS-level startup admission switch (requirements 9.13,
// 9.14, 9.16). Exactly one instance exists per process and it is shared by every
// App's Bot.
//
// It is deliberately ONE-WAY: it starts CLOSED, transitions closed->open exactly
// once (when every App's WebSocket is ready AND the SMTP listener is bound) and
// never closes again. There is no Close method on purpose — refusing events
// during shutdown is the job of each App's own per-App event admission gate
// (lifecycle / evLC), which is a separate switch moving in the opposite
// direction (open->closed). Keeping the two switches independent is what makes a
// startup-phase rejection distinguishable from a shutdown-phase rejection in the
// logs (requirement 14.5).
//
// While the gate is closed, an event handler must do NO business processing: no
// database write, no Sender call on any App, no upload — it returns a retryable
// error instead (a card callback returns (nil, retryable error)), so the
// platform re-delivers rather than seeing a successful no-op (requirements 9.13,
// 13.13). Because the gate is never open during startup rollback, a rollback can
// never have to undo event-driven writes, sent messages or finished uploads
// (requirement 9.15).
//
// The check order is fixed: Startup_Gate first, then the App's admission gate
// (requirement 9.16). A StartupGate is safe for concurrent use: IsOpen is called
// on every inbound event from the WebSocket goroutines of all Apps while Open is
// called once from the startup goroutine.
type StartupGate struct {
	open atomic.Bool
}

// NewStartupGate returns a gate in the CLOSED state, which is also the zero
// value, so a gate is never accidentally usable-but-open.
func NewStartupGate() *StartupGate { return &StartupGate{} }

// Open opens the gate. It is idempotent (calling it again is a no-op) and
// one-way: no method ever stores false, so once IsOpen reports true it reports
// true for the rest of the process lifetime (requirement 9.14).
func (g *StartupGate) Open() { g.open.Store(true) }

// IsOpen reports whether startup completed. It is monotonically non-decreasing
// over time: false ... false, then true forever (requirement 9.14).
func (g *StartupGate) IsOpen() bool { return g.open.Load() }

// errStartupGateClosed is returned by an event wrapper when the Startup_Gate has
// not been opened yet, so the platform retries the frame rather than seeing a
// success no-op (requirements 9.13, 13.13).
//
// It is a DIFFERENT sentinel from errShuttingDown (per-App admission closed
// during shutdown) and from io.ErrShuttingDown (broadcast admission closed):
// three distinct concerns, three distinct sentinels, so a caller — and the log —
// can tell which gate refused the event (requirements 9.16, 14.5).
var errStartupGateClosed = errors.New("lark: startup not complete, retry later")

// Rejection reason identifiers logged alongside the App_ID and the event type
// when an event is refused (requirement 14.5). The five values are mutually
// exclusive, so filtering the logs on a reason uniquely selects one cause.
const (
	// rejectStartupGate: the Startup_Gate was still closed, i.e. the process had
	// not finished starting up (requirements 9.13, 13.13).
	rejectStartupGate = "startup_gate_closed"

	// rejectShuttingDown: this App's event admission gate was closed, i.e. the
	// process is shutting down (requirement 13.9).
	rejectShuttingDown = "shutting_down"

	// rejectForeignApp: the Lark app identifier carried by the event payload does
	// not match the Lark_App_ID of the App that owns the receiving connection
	// (requirement 9.3).
	rejectForeignApp = "lark_app_id_mismatch"

	// rejectUnauthorized: the trusted event sender is not this App's
	// administrator, i.e. an identity mismatch on an admin-only operation
	// (requirement 10.2).
	rejectUnauthorized = "unauthorized"

	// rejectNoAdmin: this App has no administrator configured at all, which is
	// kept separate from rejectUnauthorized so "nobody can do this here" is
	// distinguishable from "you specifically may not" (requirements 10.6,
	// 10.17).
	rejectNoAdmin = "no_admin"
)
