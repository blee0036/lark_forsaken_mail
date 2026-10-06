package smtp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"

	gosmtp "github.com/emersion/go-smtp"

	"lark-forsaken-mail/internal/config"
)

// defaultGreetDomain is used for the SMTP greeting when no greeting domain is
// configured (e.g. in tests that build a minimal config).
const defaultGreetDomain = "localhost"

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

	handler MailHandler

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
		reg:                newConnRegistry(),
		dataLC:             &dataLifecycle{},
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
// exit rather than silently stop accepting mail (requirement 2.5).
func (s *Server) Serve(h MailHandler) {
	s.handler = h
	err := s.inner.Serve(s.tl)
	if err != nil && !s.shuttingDown.Load() {
		select {
		case s.errCh <- err:
		default:
		}
	}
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

// WaitZero blocks until every in-flight Session.Data call has completed.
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
// reads the full body, parses it, and hands the result to the mail handler.
type session struct {
	srv  *Server
	from string
	to   []string
}

func (s *session) Mail(from string, _ *gosmtp.MailOptions) error {
	s.from = from
	return nil
}

func (s *session) Rcpt(to string, _ *gosmtp.RcptOptions) error {
	s.to = append(s.to, to)
	return nil
}

// Data reads and processes one message. It is gated by the DATA lifecycle: if
// admission is closed it returns a retryable 451 so the client re-queues rather
// than losing the message during shutdown. The reader is limited by go-smtp's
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

	if s.srv.handler != nil {
		s.srv.handler(parsed)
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
