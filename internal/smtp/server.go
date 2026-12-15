package smtp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	gosmtp "github.com/emersion/go-smtp"

	"lark-forsaken-mail/internal/config"
)

// defaultGreetDomain is used for the SMTP greeting when no greeting domain is
// configured (e.g. in tests that build a minimal config).
const defaultGreetDomain = "localhost"

// Asynchronous delivery (Data answers 250 once the message is parsed and
// queued; workers run the handler). deliveryQueueSize bounds the mails that are
// accepted but not yet being delivered, deliveryWorkers the mails delivered at
// once, so at most (deliveryQueueSize + deliveryWorkers) parsed mails are held
// in memory. A full queue answers DATA with a retryable 451, so the sending MTA
// keeps the message and retries; nothing is accepted that cannot be queued.
const (
	deliveryQueueSize = 16
	deliveryWorkers   = 4
)

// RecipientFilter reports whether the server accepts mail for one RCPT TO
// address. A recipient it rejects gets a permanent 550 at RCPT time, before any
// message data is read.
type RecipientFilter func(rcpt string) bool

// errRecipientRejected is the RCPT reply for a recipient the filter rejects.
var errRecipientRejected = &gosmtp.SMTPError{
	Code:         550,
	EnhancedCode: gosmtp.EnhancedCode{5, 1, 1},
	Message:      "Recipient address rejected: domain not served here",
}

// errQueueFull is the DATA reply when the delivery queue has no room.
var errQueueFull = &gosmtp.SMTPError{
	Code:         451,
	EnhancedCode: gosmtp.EnhancedCode{4, 3, 2},
	Message:      "Server busy, try again later",
}

// Server wraps a go-smtp server with an explicit connection registry, a DATA
// lifecycle gate, read/write timeouts, and a self-implemented hard-close. It
// reports runtime failures on Errors() based on the shuttingDown state rather
// than the error type, so an unexpected listener close never silently stops
// mail intake (requirement 2.5).
type Server struct {
	inner  *gosmtp.Server
	tl     *trackingListener
	reg    *connRegistry
	dataLC *dataLifecycle

	// shuttingDown is the single source of truth for "are we shutting down".
	// It is set by CloseAdmission before inner.Shutdown, and read by Serve to
	// decide whether a Serve exit is expected (silent) or a runtime failure
	// (reported on errCh).
	shuttingDown atomic.Bool
	errCh        chan error

	// rcptFilter, when set, decides at RCPT time which recipients are accepted.
	// It is written once by SetRecipientFilter before Serve and only read after.
	rcptFilter RecipientFilter

	// Delivery queue. queueMu guards queueClosed, workersStarted and every send
	// on queue, so a send can never race the close. aborted makes the workers
	// drop what is still queued instead of delivering it; dropped counts those.
	queue          chan *ParsedMail
	queueMu        sync.Mutex
	queueClosed    bool
	workersStarted bool
	workers        sync.WaitGroup
	aborted        atomic.Bool
	dropped        atomic.Int64

	network string
	addr    string

	// Attachment limits are captured at construction and passed into ParseMail
	// per message (ParseMail stays a standalone, testable function).
	maxAttachmentBytes int64
	maxAttachments     int
}

// New builds a Server from configuration. Read/write timeouts are set from the
// resolved config values, which are guaranteed positive (config maps 0/omitted
// to the 60s default), so go-smtp never runs with its "0 == no timeout"
// behavior (requirement 1.10). MaxRecipients and MaxMessageBytes are likewise
// taken from config; MaxMessageBytes drives go-smtp's size limit that yields
// the 552 rejection (requirement 1.8).
func New(cfg *config.Config) *Server {
	// The EHLO/greeting name is the service's own mail host, i.e. cfg.GreetDomain
	// (e.g. "mx.example.com") — the same name every MX record targets. Config
	// already resolved it from Global_Config's mail_domain, falling back to the
	// mail_domain of the App with the smallest App_ID (requirements 1.4, 1.10),
	// and normalized it. It never takes part in domain allocation, so it is
	// deliberately NOT any App's default_mail_domain.
	greet := cfg.GreetDomain
	if greet == "" {
		greet = defaultGreetDomain
	}

	s := &Server{
		reg:                newLimitedConnRegistry(cfg.Limits.MaxConnections, cfg.Limits.MaxConnectionsPerIP),
		dataLC:             &dataLifecycle{},
		queue:              make(chan *ParsedMail, deliveryQueueSize),
		errCh:              make(chan error, 1),
		network:            "tcp",
		addr:               fmt.Sprintf("%s:%d", cfg.Mailin.Host, cfg.Mailin.Port),
		maxAttachmentBytes: cfg.Limits.MaxAttachmentBytes,
		maxAttachments:     cfg.Limits.MaxAttachments,
	}

	inner := gosmtp.NewServer(&backend{srv: s})
	inner.Addr = s.addr
	inner.Domain = greet
	inner.AllowInsecureAuth = true
	inner.ReadTimeout = time.Duration(cfg.Limits.SMTPReadTimeoutSeconds) * time.Second
	inner.WriteTimeout = time.Duration(cfg.Limits.SMTPWriteTimeoutSeconds) * time.Second
	inner.MaxRecipients = cfg.Limits.MaxRecipients
	inner.MaxMessageBytes = cfg.Limits.MaxMessageBytes
	s.inner = inner

	return s
}

// Listen binds the configured address up front so a bind failure (e.g. port in
// use, or :25 without privileges) is returned synchronously and terminates
// startup (requirement 1.1 / 2.5). The listener is wrapped in a trackingListener
// so every accepted connection is registered.
func (s *Server) Listen() error {
	l, err := net.Listen(s.network, s.addr)
	if err != nil {
		return fmt.Errorf("smtp listen on %s: %w", s.addr, err)
	}
	s.tl = &trackingListener{Listener: l, reg: s.reg}
	return nil
}

// Serve runs the accept loop until the server is shut down. It blocks, so
// callers run it in a goroutine. Whether a Serve exit is reported is decided by
// the shuttingDown state, not the error type: during shutdown any exit
// (including net.ErrClosed / ErrServerClosed) is expected and silent; at runtime
// any non-nil exit is a genuine failure and is delivered to Errors() so main can
// exit rather than silently stop accepting mail (requirement 2.5). It first
// starts the delivery workers that run h for every accepted mail.
func (s *Server) Serve(h MailHandler) {
	s.startWorkers(h)
	err := s.inner.Serve(s.tl)
	if err != nil && !s.shuttingDown.Load() {
		select {
		case s.errCh <- err:
		default:
		}
	}
}

// SetRecipientFilter installs the RCPT-time recipient filter. It must be called
// before Serve. Without a filter every recipient is accepted.
func (s *Server) SetRecipientFilter(f RecipientFilter) {
	s.rcptFilter = f
}

// startWorkers starts the delivery workers, once. It does nothing if the queue
// was already closed (shutdown ran before Serve), so a worker is never added to
// the wait group after WaitDeliveries may have started waiting on it.
func (s *Server) startWorkers(h MailHandler) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.queueClosed || s.workersStarted {
		return
	}
	s.workersStarted = true
	for i := 0; i < deliveryWorkers; i++ {
		s.workers.Add(1)
		go s.deliveryWorker(h)
	}
}

// deliveryWorker runs the handler for every queued mail until the queue is
// closed and drained. After AbortDeliveries it drops the rest instead. A panic
// in the handler is logged and the worker goes on with the next mail, as
// go-smtp's per-connection recovery did while delivery ran inside DATA.
func (s *Server) deliveryWorker(h MailHandler) {
	defer s.workers.Done()
	for mail := range s.queue {
		if s.aborted.Load() {
			s.dropped.Add(1)
			continue
		}
		if h != nil {
			deliverRecovered(h, mail)
		}
	}
}

// deliverRecovered runs h for one mail, logging (not propagating) a panic.
func deliverRecovered(h MailHandler, mail *ParsedMail) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("smtp: ERROR mail delivery panicked: %v", r)
		}
	}()
	h(mail)
}

// enqueue hands mail to the delivery workers without blocking. It returns false
// when the queue is full or already closed.
func (s *Server) enqueue(mail *ParsedMail) bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.queueClosed {
		return false
	}
	select {
	case s.queue <- mail:
		return true
	default:
		return false
	}
}

// CloseDeliveries closes the delivery queue: the workers deliver what is still
// queued and then exit. Call it after WaitZero, when no DATA can enqueue any
// more. It is idempotent.
func (s *Server) CloseDeliveries() {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if !s.queueClosed {
		s.queueClosed = true
		close(s.queue)
	}
}

// WaitDeliveries blocks until every delivery worker has exited (the queue is
// closed and drained) or ctx is done. It reports whether the workers finished.
func (s *Server) WaitDeliveries(ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		s.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// AbortDeliveries makes the workers drop every mail still queued instead of
// delivering it. Mails already being delivered are not interrupted here; the
// caller cancels their context (IO.CancelMail).
func (s *Server) AbortDeliveries() {
	s.aborted.Store(true)
}

// DroppedDeliveries returns how many accepted mails AbortDeliveries dropped.
func (s *Server) DroppedDeliveries() int64 {
	return s.dropped.Load()
}

// Errors returns the channel on which a runtime Serve failure is reported. It
// is buffered so the send in Serve never blocks.
func (s *Server) Errors() <-chan error {
	return s.errCh
}

// CloseAdmission flips the server into shutting-down state and closes both the
// DATA admission gate and the connection registry admission gate. It MUST run
// before Shutdown so that a connection accepted but not yet registered is
// rejected (requirement 2.12) and so Serve treats the resulting exit as
// expected (requirement 2.5).
func (s *Server) CloseAdmission() {
	s.shuttingDown.Store(true)
	s.dataLC.closeAdmission()
	s.reg.closeAdmission()
}

// Shutdown gracefully shuts down the underlying server, waiting for active
// connections to finish or the context to expire.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.inner.Shutdown(ctx)
}

// HardClose force-closes all tracked raw sockets. go-smtp's own Close is a no-op
// after Shutdown, so this is the only way to break connections stuck in DATA
// after a graceful-shutdown timeout. Closing a socket unblocks its connection
// goroutine, which then deregisters via trackedConn.Close.
func (s *Server) HardClose() {
	s.reg.hardClose()
}

// WaitZero blocks until every in-flight Session.Data call has completed. A
// completed Data call has queued its mail; the delivery itself is awaited by
// WaitDeliveries.
func (s *Server) WaitZero() {
	s.dataLC.waitZero()
}

// WaitConnectionsZero blocks until every accepted connection has been closed and
// deregistered. Together with WaitZero this guarantees no SMTP goroutine can
// touch shared resources (e.g. the DB) after shutdown completes.
func (s *Server) WaitConnectionsZero() {
	s.reg.waitZero()
}

// Addr returns the bound listener address, or nil if Listen has not run. It is
// primarily useful for logging the effective address (e.g. when the port was
// chosen by the OS via :0) and for tests.
func (s *Server) Addr() net.Addr {
	if s.tl == nil {
		return nil
	}
	return s.tl.Addr()
}

// backend creates a session per connection.
type backend struct {
	srv *Server
}

func (b *backend) NewSession(_ *gosmtp.Conn) (gosmtp.Session, error) {
	return &session{srv: b.srv}, nil
}

// session accumulates the envelope (MAIL FROM + all RCPT TO) and, on DATA,
// reads the full body, parses it, and queues the result for the delivery
// workers.
type session struct {
	srv  *Server
	from string
	to   []string
}

func (s *session) Mail(from string, _ *gosmtp.MailOptions) error {
	s.from = from
	return nil
}

// Rcpt accepts a recipient only if the recipient filter does. A rejected
// recipient gets a permanent 550 and is not recorded, so if every recipient is
// rejected the client never reaches DATA and no message data is read. The
// rejection is not logged: unbound recipients stay silent (requirement 8.4).
func (s *session) Rcpt(to string, _ *gosmtp.RcptOptions) error {
	if f := s.srv.rcptFilter; f != nil && !f(to) {
		return errRecipientRejected
	}
	s.to = append(s.to, to)
	return nil
}

// Data reads, parses and queues one message for delivery. It is gated by the
// DATA lifecycle: if admission is closed it returns a retryable 451 so the
// client re-queues rather than losing the message during shutdown. The 250 is
// sent once the mail is queued, without waiting for the delivery, so a slow
// Lark API can never make the sending MTA time out and send the mail again; a
// full queue returns a retryable 451 instead. The reader is limited by go-smtp's
// MaxMessageBytes; io.ReadAll consumes it to EOF or error and any error is
// propagated verbatim (never wrapped) so go-smtp's dataErrorToStatus can map
// ErrDataTooLarge to a 552 response (requirement 1.8). Reading fully before
// parsing ensures the message is not accepted (250) when it is oversized, and
// that the total-size limit is enforced independently of the per-attachment /
// count caps (requirement 1.8/1.9).
func (s *session) Data(r io.Reader) error {
	if !s.srv.dataLC.enter() {
		return &gosmtp.SMTPError{
			Code:         451,
			EnhancedCode: gosmtp.EnhancedCode{4, 3, 2},
			Message:      "Server shutting down, try again later",
		}
	}
	defer s.srv.dataLC.leave()

	data, err := io.ReadAll(r)
	if err != nil {
		// Return unwrapped: ErrDataTooLarge is a *gosmtp.SMTPError{Code:552}
		// and go-smtp maps it by type assertion. Wrapping would degrade it to
		// a generic 554.
		return err
	}

	parsed, perr := ParseMail(bytes.NewReader(data), s.srv.maxAttachmentBytes, s.srv.maxAttachments)
	if perr != nil {
		return perr
	}

	// Envelope is authoritative for routing (requirement 1.2/1.3); copy the
	// recipients so later Reset cannot mutate the handed-off slice.
	parsed.Envelope = Envelope{
		MailFrom: s.from,
		Rcpts:    append([]string(nil), s.to...),
	}

	// Display fallbacks when the MIME headers omit From/To.
	if parsed.From == "" {
		parsed.From = s.from
	}
	if parsed.To == "" && len(s.to) > 0 {
		parsed.To = s.to[0]
	}

	if !s.srv.enqueue(parsed) {
		return errQueueFull
	}
	return nil
}

// Reset clears the accumulated envelope between messages on the same connection.
func (s *session) Reset() {
	s.from = ""
	s.to = nil
}

// Logout releases per-session resources (none held).
func (s *session) Logout() error {
	return nil
}
