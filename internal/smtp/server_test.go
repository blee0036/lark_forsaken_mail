package smtp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	netsmtp "net/smtp"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gosmtp "github.com/emersion/go-smtp"

	"lark-forsaken-mail/internal/config"
)

// testCfg builds a minimal, valid configuration for the SMTP server. Callers may
// tweak individual fields (e.g. MaxMessageBytes) before calling New. Port 0 asks
// the OS for a free port so tests never collide.
//
// The greeting host comes from GreetDomain — the service's own mail host that
// config resolves from Global_Config's mail_domain (requirement 1.4) — and not
// from the transitional Config.MailDomain mirror, which no longer feeds the
// greeting and disappears entirely once every caller takes a config.App.
func testCfg() *config.Config {
	return &config.Config{
		GreetDomain: "mx.example.com",
		Mailin:      config.MailinConfig{Host: "127.0.0.1", Port: 0},
		Limits: config.LimitsConfig{
			MaxMessageBytes:         1 << 20,
			MaxAttachmentBytes:      20 << 20,
			MaxAttachments:          20,
			MaxCardBytes:            30000,
			SMTPReadTimeoutSeconds:  60,
			SMTPWriteTimeoutSeconds: 60,
			MaxRecipients:           100,
		},
	}
}

func TestNewSetsPositiveTimeoutsAndLimits(t *testing.T) {
	cfg := testCfg()
	cfg.Limits.SMTPReadTimeoutSeconds = 45
	cfg.Limits.SMTPWriteTimeoutSeconds = 30
	cfg.Limits.MaxRecipients = 7
	cfg.Limits.MaxMessageBytes = 4242

	s := New(cfg)

	// Requirement 1.10: timeouts must be positive so go-smtp never runs with its
	// "0 == no timeout" behavior.
	if s.inner.ReadTimeout != 45*time.Second {
		t.Errorf("ReadTimeout = %v, want 45s", s.inner.ReadTimeout)
	}
	if s.inner.WriteTimeout != 30*time.Second {
		t.Errorf("WriteTimeout = %v, want 30s", s.inner.WriteTimeout)
	}
	if s.inner.ReadTimeout <= 0 || s.inner.WriteTimeout <= 0 {
		t.Fatal("timeouts must be strictly positive")
	}
	if s.inner.MaxRecipients != 7 {
		t.Errorf("MaxRecipients = %d, want 7", s.inner.MaxRecipients)
	}
	if s.inner.MaxMessageBytes != 4242 {
		t.Errorf("MaxMessageBytes = %d, want 4242", s.inner.MaxMessageBytes)
	}
}

// assertGreetingHost starts a server built from cfg and checks the EHLO/greeting
// host name twice: on the go-smtp server that New configured, and on the 220 line
// a real client reads off the wire — the wire form being what an MX peer actually
// sees. It shuts the server down before returning.
func assertGreetingHost(t *testing.T, cfg *config.Config) {
	t.Helper()

	s := New(cfg)
	if s.inner.Domain != cfg.GreetDomain {
		t.Errorf("configured greeting host = %q, want cfg.GreetDomain %q", s.inner.Domain, cfg.GreetDomain)
	}
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) {})
		close(serveDone)
	}()
	defer func() {
		s.CloseAdmission()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		s.HardClose()
		<-serveDone
	}()

	conn, err := net.Dial("tcp", s.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read greeting: %v", err)
	}
	if !strings.HasPrefix(line, "220 ") {
		t.Fatalf("greeting = %q, want a 220 line", line)
	}
	// go-smtp writes "220 <domain> ESMTP Service Ready", so the host is token 2.
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[1] != cfg.GreetDomain {
		t.Errorf("greeting host = %q, want %q (greeting line %q)", strings.Join(fields[1:], " "), cfg.GreetDomain, line)
	}
}

// TestNewGreetHostIsGreetDomain pins the greeting host to cfg.GreetDomain
// (requirement 1.4): the service's own mail host, the name every MX record
// targets. It is deliberately not any App's default_mail_domain and takes no part
// in domain allocation.
func TestNewGreetHostIsGreetDomain(t *testing.T) {
	cfg := testCfg()
	cfg.GreetDomain = "mx.greeting.example"

	assertGreetingHost(t, cfg)
}

// TestNewGreetHostFallsBackToSmallestAppIDMailDomain covers requirement 1.10:
// when Global_Config has no mail_domain, the greeting host is the mail_domain of
// the App with the smallest App_ID. The config is loaded from a real file rather
// than hand-built, so this exercises the resolution rule end to end — config
// picks the value and the SMTP server greets with exactly it.
func TestNewGreetHostFallsBackToSmallestAppIDMailDomain(t *testing.T) {
	dir := t.TempDir()
	// No top-level mail_domain. The apps are written in reverse App_ID order so a
	// "first element wins" implementation would pick the wrong one.
	body := `{
	  "default_lang": "zh",
	  "data_dir": "` + filepath.ToSlash(dir) + `",
	  "mailin": {"host": "127.0.0.1", "port": 2525},
	  "apps": [
	    {"id": "zulu", "platform": "feishu", "mail_domain": "mx.zulu.example",
	     "app_id": "cli_zulu", "app_secret": "s"},
	    {"id": "alpha", "platform": "feishu", "mail_domain": "MX.Alpha.Example.",
	     "app_id": "cli_alpha", "app_secret": "s"}
	  ]
	}`
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	// The fallback must name "alpha" (smallest App_ID) and hand over its
	// normalized mail_domain, not the raw text.
	if cfg.GreetDomain != "mx.alpha.example" || cfg.GreetDomainSource != "alpha" {
		t.Fatalf("GreetDomain/GreetDomainSource = %q/%q, want mx.alpha.example/alpha",
			cfg.GreetDomain, cfg.GreetDomainSource)
	}
	// Ask the OS for a free port so the test never collides with a real service.
	cfg.Mailin.Port = 0

	assertGreetingHost(t, cfg)
}

// --- Session.Data unit tests (no TCP) ---

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestDataPropagates552Unwrapped(t *testing.T) {
	s := &session{srv: New(testCfg())}

	// Simulate go-smtp's limited reader hitting the size cap. The error must be
	// returned unwrapped so go-smtp's type assertion (err.(*SMTPError)) still
	// maps it to 552 rather than a generic 554 (requirement 1.8).
	err := s.Data(errReader{err: gosmtp.ErrDataTooLarge})
	if err == nil {
		t.Fatal("Data returned nil, want the propagated size error")
	}
	se, ok := err.(*gosmtp.SMTPError)
	if !ok {
		t.Fatalf("Data error type = %T, want *gosmtp.SMTPError (unwrapped)", err)
	}
	if se.Code != 552 {
		t.Errorf("Data error code = %d, want 552", se.Code)
	}
}

func TestDataGateReturns451WhenShuttingDown(t *testing.T) {
	s := &session{srv: New(testCfg())}
	s.srv.dataLC.closeAdmission()

	err := s.Data(strings.NewReader("From: a@b.com\r\n\r\nbody\r\n"))
	se, ok := err.(*gosmtp.SMTPError)
	if !ok {
		t.Fatalf("Data error type = %T, want *gosmtp.SMTPError", err)
	}
	if se.Code != 451 {
		t.Errorf("Data error code = %d, want 451 (retryable, shutting down)", se.Code)
	}
}

func TestDataCapturesEnvelopeAndFromFallback(t *testing.T) {
	got := make(chan *ParsedMail, 1)
	s := &session{
		srv:  New(testCfg()),
		from: "envelope-from@x.com",
		to:   []string{"a@example.com", "b@example.com"},
	}
	s.srv.startWorkers(func(m *ParsedMail) { got <- m })

	// Message with no MIME From/To headers: envelope must be captured verbatim
	// and the display From must fall back to the envelope sender.
	if err := s.Data(strings.NewReader("Subject: hi\r\n\r\nbody\r\n")); err != nil {
		t.Fatalf("Data: %v", err)
	}

	m := <-got
	if m.Envelope.MailFrom != "envelope-from@x.com" {
		t.Errorf("Envelope.MailFrom = %q, want envelope-from@x.com", m.Envelope.MailFrom)
	}
	if len(m.Envelope.Rcpts) != 2 || m.Envelope.Rcpts[0] != "a@example.com" || m.Envelope.Rcpts[1] != "b@example.com" {
		t.Errorf("Envelope.Rcpts = %v, want [a@example.com b@example.com]", m.Envelope.Rcpts)
	}
	if m.From != "envelope-from@x.com" {
		t.Errorf("From = %q, want envelope fallback envelope-from@x.com", m.From)
	}
}

func TestDataEnvelopeRcptsIsolatedFromReset(t *testing.T) {
	got := make(chan *ParsedMail, 1)
	s := &session{srv: New(testCfg()), from: "f@x.com", to: []string{"a@example.com"}}
	s.srv.startWorkers(func(m *ParsedMail) { got <- m })

	if err := s.Data(strings.NewReader("Subject: hi\r\n\r\nbody\r\n")); err != nil {
		t.Fatalf("Data: %v", err)
	}
	m := <-got
	// Reset clears the session; the handed-off envelope slice must be unaffected.
	s.Reset()
	if len(m.Envelope.Rcpts) != 1 || m.Envelope.Rcpts[0] != "a@example.com" {
		t.Errorf("Envelope.Rcpts after Reset = %v, want [a@example.com]", m.Envelope.Rcpts)
	}
	if s.from != "" || s.to != nil {
		t.Errorf("Reset did not clear session: from=%q to=%v", s.from, s.to)
	}
}

// --- Listen ---

func TestListenBindFailFast(t *testing.T) {
	// Occupy a port, then ask the server to bind the same one: Listen must return
	// a bind error synchronously (requirement 1.1 / 2.5).
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pre-listen: %v", err)
	}
	defer occupied.Close()

	host, portStr, _ := net.SplitHostPort(occupied.Addr().String())
	cfg := testCfg()
	cfg.Mailin.Host = host
	fmt.Sscanf(portStr, "%d", &cfg.Mailin.Port)

	s := New(cfg)
	if err := s.Listen(); err == nil {
		t.Fatal("Listen on an occupied port returned nil, want a bind error")
	}
}

func TestListenSuccessSetsAddr(t *testing.T) {
	s := New(testCfg())
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer s.tl.Close()
	if s.Addr() == nil {
		t.Fatal("Addr() = nil after successful Listen")
	}
}

// --- closed-error reporting by shuttingDown state (requirement 2.5) ---

func TestServeRuntimeListenerCloseReportsError(t *testing.T) {
	s := New(testCfg())
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) {})
		close(serveDone)
	}()

	// Let Serve reach Accept, then close the underlying listener at runtime
	// (shuttingDown stays false). This must be reported on Errors().
	time.Sleep(50 * time.Millisecond)
	s.tl.Listener.Close()

	select {
	case err := <-s.Errors():
		if err == nil {
			t.Fatal("Errors() delivered nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runtime listener close was not reported on Errors()")
	}
	<-serveDone
}

func TestServeShutdownExitIsSilent(t *testing.T) {
	s := New(testCfg())
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) {})
		close(serveDone)
	}()
	time.Sleep(50 * time.Millisecond)

	// Simulate shutdown state, then close the underlying listener directly
	// (done is NOT closed, so go-smtp's Serve returns the net.ErrClosed error).
	// Because shuttingDown is true, the wrapper must filter it.
	s.shuttingDown.Store(true)
	s.tl.Listener.Close()

	<-serveDone
	select {
	case err := <-s.Errors():
		t.Fatalf("expected silent exit while shutting down, got error: %v", err)
	case <-time.After(200 * time.Millisecond):
		// no error reported: correct.
	}
}

// --- real TCP integration ---

// dialAndSend runs a full SMTP transaction against addr and returns the error
// from finishing DATA (nil on 250). It uses the standard net/smtp client.
func dialAndSend(t *testing.T, addr, from string, rcpts []string, body string) error {
	t.Helper()
	c, err := netsmtp.Dial(addr)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer c.Close()
	if err := c.Hello("localhost"); err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	for _, r := range rcpts {
		if err := c.Rcpt(r); err != nil {
			return fmt.Errorf("rcpt %s: %w", r, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("data: %w", err)
	}
	if _, err := io.WriteString(w, body); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err := w.Close(); err != nil {
		return err // server's final DATA response (e.g. 552) surfaces here.
	}
	_ = c.Quit()
	return nil
}

func TestRealTCPEnvelopeAndCleanShutdown(t *testing.T) {
	got := make(chan *ParsedMail, 1)
	s := New(testCfg())
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(m *ParsedMail) { got <- m })
		close(serveDone)
	}()
	addr := s.Addr().String()

	// MIME To is Carol, but the envelope recipients are Alice and Bob.
	msg := "From: Sender <sender@external.com>\r\n" +
		"To: Carol <carol@example.com>\r\n" +
		"Subject: Hi\r\n" +
		"Date: Mon, 01 Jan 2024 10:00:00 +0000\r\n" +
		"\r\n" +
		"hello body\r\n"

	if err := dialAndSend(t, addr, "sender@external.com", []string{"alice@example.com", "bob@example.com"}, msg); err != nil {
		t.Fatalf("send: %v", err)
	}

	select {
	case m := <-got:
		if m.Envelope.MailFrom != "sender@external.com" {
			t.Errorf("Envelope.MailFrom = %q, want sender@external.com", m.Envelope.MailFrom)
		}
		want := []string{"alice@example.com", "bob@example.com"}
		if len(m.Envelope.Rcpts) != 2 || m.Envelope.Rcpts[0] != want[0] || m.Envelope.Rcpts[1] != want[1] {
			t.Errorf("Envelope.Rcpts = %v, want %v", m.Envelope.Rcpts, want)
		}
		// The MIME To must not drive routing (requirement 1.3).
		for _, r := range m.Envelope.Rcpts {
			if strings.Contains(r, "carol") {
				t.Errorf("MIME To leaked into envelope recipients: %v", m.Envelope.Rcpts)
			}
		}
		// But it is still available for display.
		if !strings.Contains(m.To, "carol@example.com") {
			t.Errorf("display To = %q, want it to contain carol@example.com", m.To)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler was not invoked")
	}

	// Clean shutdown: no runtime error must be reported.
	s.CloseAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	waitOrTimeout(t, 2*time.Second, func() {
		s.WaitZero()
		s.WaitConnectionsZero()
	})
	<-serveDone
	select {
	case err := <-s.Errors():
		t.Fatalf("clean shutdown reported an error: %v", err)
	default:
	}
}

func TestRealTCPOversizeRejectedWith552(t *testing.T) {
	var calls int32
	cfg := testCfg()
	cfg.Limits.MaxMessageBytes = 512
	s := New(cfg)
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) { atomic.AddInt32(&calls, 1) })
		close(serveDone)
	}()
	addr := s.Addr().String()

	// Many short lines (each well under go-smtp's line-length limit) whose total
	// exceeds MaxMessageBytes, so the size limit trips rather than the
	// line-length limit.
	var sb strings.Builder
	sb.WriteString("From: a@b.com\r\nTo: r@example.com\r\nSubject: big\r\n\r\n")
	for i := 0; i < 100; i++ {
		sb.WriteString(strings.Repeat("A", 60))
		sb.WriteString("\r\n")
	}
	body := sb.String()

	err := dialAndSend(t, addr, "a@b.com", []string{"r@example.com"}, body)
	if err == nil {
		t.Fatal("oversized message was accepted (250), want a 552 rejection")
	}
	if !strings.Contains(err.Error(), "552") {
		t.Errorf("rejection error = %v, want it to contain 552", err)
	}
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Errorf("handler was called %d times for an oversized message, want 0", n)
	}

	s.CloseAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
	waitOrTimeout(t, 2*time.Second, func() {
		s.WaitZero()
		s.WaitConnectionsZero()
	})
	<-serveDone
}

func TestRealTCPIdleReadTimeoutClosesConnection(t *testing.T) {
	cfg := testCfg()
	cfg.Limits.SMTPReadTimeoutSeconds = 1 // shortest positive timeout.
	s := New(cfg)
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) {})
		close(serveDone)
	}()
	addr := s.Addr().String()

	// Connect and read the greeting, then go idle. The read timeout must close
	// the connection so the registry drains without any shutdown call
	// (requirement 1.10).
	c, err := netsmtp.Dial(addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	waitOrTimeout(t, 5*time.Second, s.WaitConnectionsZero)

	s.CloseAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
	<-serveDone
}

// TestRealTCPConnParkedBeforeDataDrainedByConnLifecycle verifies that a
// connection stopped at MAIL/RCPT (never entering DATA) is covered by the
// connection lifecycle: the DATA lifecycle has nothing in flight (WaitZero
// returns at once), while the parked socket is only released by HardClose and
// then observed by WaitConnectionsZero (requirement 2.12).
func TestRealTCPConnParkedBeforeDataDrainedByConnLifecycle(t *testing.T) {
	s := New(testCfg())
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) {})
		close(serveDone)
	}()
	addr := s.Addr().String()

	c, err := netsmtp.Dial(addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if err := c.Hello("localhost"); err != nil {
		t.Fatalf("hello: %v", err)
	}
	if err := c.Mail("a@b.com"); err != nil {
		t.Fatalf("mail: %v", err)
	}
	if err := c.Rcpt("r@example.com"); err != nil {
		t.Fatalf("rcpt: %v", err)
	}
	// Parked after RCPT: no DATA sent.

	s.CloseAdmission()
	// No DATA is in flight, so the DATA lifecycle is already at zero.
	waitOrTimeout(t, time.Second, s.WaitZero)

	// Graceful shutdown times out on the idle-but-open connection; hard-close
	// then releases it and the connection lifecycle drains.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = s.Shutdown(ctx)
	s.HardClose()
	waitOrTimeout(t, 3*time.Second, s.WaitConnectionsZero)
	<-serveDone
}

// TestRealTCPSlowHandlerDoesNotHoldData pins asynchronous delivery: a handler
// stuck on a slow Lark API no longer holds the DATA phase. The client gets its
// 250 while the handler is still running, graceful Shutdown finishes because no
// session is open any more, and only the delivery wait reflects the stuck
// handler until it is released.
func TestRealTCPSlowHandlerDoesNotHoldData(t *testing.T) {
	handled := make(chan struct{})
	release := make(chan struct{})
	s := New(testCfg())
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) {
			close(handled)
			<-release // simulate a slow HandleMail.
		})
		close(serveDone)
	}()
	addr := s.Addr().String()

	sent := make(chan error, 1)
	go func() {
		sent <- dialAndSend(t, addr, "a@b.com", []string{"r@example.com"},
			"From: a@b.com\r\nTo: r@example.com\r\nSubject: s\r\n\r\nbody\r\n")
	}()

	select {
	case <-handled:
	case <-time.After(3 * time.Second):
		t.Fatal("handler never reached")
	}
	select {
	case err := <-sent:
		if err != nil {
			t.Fatalf("send while the handler is still running: %v, want 250", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the client did not get its 250 while the handler was running: delivery still holds DATA")
	}

	s.CloseAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown err = %v, want nil: no session is open any more", err)
	}
	waitOrTimeout(t, 2*time.Second, func() {
		s.WaitZero()
		s.WaitConnectionsZero()
	})
	<-serveDone

	s.CloseDeliveries()
	short, cancelShort := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelShort()
	if s.WaitDeliveries(short) {
		t.Fatal("WaitDeliveries reported the workers finished while the handler is still stuck")
	}

	close(release)
	long, cancelLong := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelLong()
	if !s.WaitDeliveries(long) {
		t.Fatal("WaitDeliveries did not finish after the handler was released")
	}
}

// TestDataEnvelopePreservesDuplicateRecipients verifies the SMTP layer captures
// the COMPLETE RCPT TO list verbatim, including duplicates, and never dedups at
// this layer. Routing is by envelope RCPT only (requirement 1.3); dedup "at most
// once per user" happens downstream in the io layer, which groups by open_id
// (requirement 1.4) and therefore needs the full, lossless recipient list
// (requirement 1.2). If the SMTP layer silently deduped here, the downstream
// router would lose recipients it must see, so this test guards the layering.
func TestDataEnvelopePreservesDuplicateRecipients(t *testing.T) {
	got := make(chan *ParsedMail, 1)
	s := &session{srv: New(testCfg())}
	s.srv.startWorkers(func(m *ParsedMail) { got <- m })

	// Two identical recipients plus a distinct one, in RCPT-command order.
	for _, r := range []string{"dup@example.com", "dup@example.com", "other@example.com"} {
		if err := s.Rcpt(r, nil); err != nil {
			t.Fatalf("Rcpt(%s): %v", r, err)
		}
	}
	if err := s.Mail("sender@x.com", nil); err != nil {
		t.Fatalf("Mail: %v", err)
	}

	if err := s.Data(strings.NewReader("Subject: hi\r\n\r\nbody\r\n")); err != nil {
		t.Fatalf("Data: %v", err)
	}

	m := <-got
	want := []string{"dup@example.com", "dup@example.com", "other@example.com"}
	if len(m.Envelope.Rcpts) != len(want) {
		t.Fatalf("Envelope.Rcpts = %v, want %v (duplicates preserved, no SMTP-layer dedup)", m.Envelope.Rcpts, want)
	}
	for i := range want {
		if m.Envelope.Rcpts[i] != want[i] {
			t.Errorf("Envelope.Rcpts[%d] = %q, want %q", i, m.Envelope.Rcpts[i], want[i])
		}
	}
}

// dataThenErrReader yields the full body on the first read and reports err on the
// same read (mirroring go-smtp's limited DATA reader that only trips
// ErrDataTooLarge once the message TAIL pushes the total past MaxMessageBytes).
// The body it returns is a perfectly valid, parseable message, so the test proves
// the 552 comes from reading to the error at EOF, not from a parse failure.
type dataThenErrReader struct {
	data []byte
	err  error
	done bool
}

func (r *dataThenErrReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		r.done = true
		return n, r.err // final chunk delivered together with the tail error.
	}
	return n, nil
}

// TestDataTailOverLimitReturns552NotDelivered covers the requirement 1.8 tail
// case: a message that is fully valid but whose TAIL trips MaxMessageBytes must
// be rejected 552 (not 250), and the partial content must NOT be handed to the
// delivery pipeline. Session.Data reads the limited body to its error at EOF and
// propagates ErrDataTooLarge UNWRAPPED so go-smtp maps it to 552 (a wrap would
// degrade it to a generic 554); it must not swallow the error nor stop early and
// deliver. Here delivery would be observable via the handler, so its absence
// confirms the message was never parsed/delivered.
func TestDataTailOverLimitReturns552NotDelivered(t *testing.T) {
	var delivered int32
	s := &session{srv: New(testCfg())}
	s.srv.startWorkers(func(*ParsedMail) { atomic.AddInt32(&delivered, 1) })

	// A complete, parseable message; only the reader's tail error should matter.
	body := []byte("From: a@b.com\r\nTo: r@example.com\r\nSubject: valid\r\n\r\nfully valid body content\r\n")

	err := s.Data(&dataThenErrReader{data: body, err: gosmtp.ErrDataTooLarge})
	if err == nil {
		t.Fatal("Data returned nil for a tail-over-limit message, want the propagated size error")
	}
	se, ok := err.(*gosmtp.SMTPError)
	if !ok {
		t.Fatalf("Data error type = %T, want *gosmtp.SMTPError (unwrapped so go-smtp maps to 552)", err)
	}
	if se.Code != 552 {
		t.Errorf("Data error code = %d, want 552 (not 250, not a wrapped 554)", se.Code)
	}
	if n := len(s.srv.queue); n != 0 {
		t.Errorf("%d message(s) queued for delivery for an oversized message, want 0 (not delivered)", n)
	}
	if n := atomic.LoadInt32(&delivered); n != 0 {
		t.Errorf("handler delivered %d messages for an oversized message, want 0 (not delivered)", n)
	}
}

// TestRealTCPClientStallsMidDataHardCloseThenSafeToCloseDB is the end-to-end
// shutdown-escalation test for a client that stops mid-DATA (requirements 1.8,
// 2.11, 2.12, 15.5). A real client opens DATA, sends a partial body, and stalls
// without the terminating "\r\n.\r\n". The server's Session.Data is then blocked
// in io.ReadAll, having entered the DATA lifecycle. Graceful Shutdown must TIME
// OUT (the connection is active), HardClose then breaks the socket so io.ReadAll
// returns an error and Session.Data leaves the DATA lifecycle without ever
// parsing/delivering the partial message, and the connection goroutine exits and
// deregisters. Only after BOTH WaitZero and WaitConnectionsZero return is it safe
// to close the DB. The server keeps its default 60s read timeout so HardClose,
// not the idle timeout, is what unblocks the stall.
func TestRealTCPClientStallsMidDataHardCloseThenSafeToCloseDB(t *testing.T) {
	var delivered int32
	s := New(testCfg())
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) { atomic.AddInt32(&delivered, 1) })
		close(serveDone)
	}()
	addr := s.Addr().String()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)

	expectCode := func(want string) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			t.Fatalf("reading SMTP reply (want %s): %v", want, rerr)
		}
		if !strings.HasPrefix(line, want) {
			t.Fatalf("SMTP reply = %q, want prefix %q", line, want)
		}
	}
	send := func(cmd string) {
		t.Helper()
		if _, werr := io.WriteString(conn, cmd+"\r\n"); werr != nil {
			t.Fatalf("write %q: %v", cmd, werr)
		}
	}

	expectCode("220") // greeting
	send("HELO localhost")
	expectCode("250")
	send("MAIL FROM:<a@b.com>")
	expectCode("250")
	send("RCPT TO:<r@example.com>")
	expectCode("250")
	send("DATA")
	expectCode("354")

	// Partial body, then STALL: never send the terminating "\r\n.\r\n".
	if _, werr := io.WriteString(conn, "From: a@b.com\r\nSubject: s\r\n\r\npartial body, never terminated"); werr != nil {
		t.Fatalf("write partial body: %v", werr)
	}
	// Give the server a moment to enter Session.Data / io.ReadAll (it has already
	// replied 354, so it is about to call Data and register in the DATA lifecycle).
	time.Sleep(150 * time.Millisecond)

	// Begin shutdown: mark shutting-down (so the eventual Serve exit is silent)
	// and close both admission gates before Shutdown.
	s.CloseAdmission()

	// Graceful shutdown must time out: the connection is stuck mid-DATA.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown err = %v, want context.DeadlineExceeded (stuck mid-DATA)", err)
	}

	// Escalate: HardClose unblocks the stalled io.ReadAll. Session.Data returns an
	// error (never delivering the partial message), leaves the DATA lifecycle, and
	// the connection goroutine exits and deregisters.
	s.HardClose()

	waitOrTimeout(t, 3*time.Second, func() {
		s.WaitZero()            // DATA lifecycle drained.
		s.WaitConnectionsZero() // connection goroutine exited and deregistered.
	})
	// A simulated db.Close() would run here; the two waits above are the guarantee
	// that no SMTP goroutine can still touch shared resources.

	if n := atomic.LoadInt32(&delivered); n != 0 {
		t.Errorf("handler delivered %d messages for a stalled mid-DATA client, want 0", n)
	}

	<-serveDone
	// The shutdown-time Serve exit must be silent because shuttingDown was set.
	select {
	case err := <-s.Errors():
		t.Fatalf("shutdown Serve exit was reported as a runtime error: %v", err)
	default:
	}
}

// --- RCPT filter (unbound recipients rejected at RCPT time) ---

func TestRcptFilterRejectsWith550AndKeepsAccepted(t *testing.T) {
	srv := New(testCfg())
	srv.SetRecipientFilter(func(rcpt string) bool { return strings.HasSuffix(rcpt, "@bound.example") })
	s := &session{srv: srv}

	if err := s.Rcpt("a@bound.example", nil); err != nil {
		t.Fatalf("Rcpt(bound): %v, want accepted", err)
	}
	err := s.Rcpt("x@unbound.example", nil)
	var se *gosmtp.SMTPError
	if !errors.As(err, &se) {
		t.Fatalf("Rcpt(unbound) error = %v (%T), want *gosmtp.SMTPError", err, err)
	}
	if se.Code != 550 || se.EnhancedCode != (gosmtp.EnhancedCode{5, 1, 1}) {
		t.Errorf("Rcpt(unbound) = %d %v, want 550 5.1.1", se.Code, se.EnhancedCode)
	}
	if err := s.Rcpt("b@bound.example", nil); err != nil {
		t.Fatalf("Rcpt(second bound): %v", err)
	}
	if len(s.to) != 2 || s.to[0] != "a@bound.example" || s.to[1] != "b@bound.example" {
		t.Errorf("recorded recipients = %v, want only the two accepted ones", s.to)
	}
}

func TestRcptWithoutFilterAcceptsEverything(t *testing.T) {
	s := &session{srv: New(testCfg())}
	if err := s.Rcpt("anyone@anywhere.example", nil); err != nil {
		t.Fatalf("Rcpt without a filter: %v, want accepted", err)
	}
}

// TestRealTCPRcptFilterRejectsBeforeData proves on the wire that a mail whose
// every recipient is rejected never reaches DATA or the handler.
func TestRealTCPRcptFilterRejectsBeforeData(t *testing.T) {
	var calls int32
	s := New(testCfg())
	s.SetRecipientFilter(func(string) bool { return false })
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) { atomic.AddInt32(&calls, 1) })
		close(serveDone)
	}()

	c, err := netsmtp.Dial(s.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if err := c.Hello("localhost"); err != nil {
		t.Fatalf("hello: %v", err)
	}
	if err := c.Mail("a@b.com"); err != nil {
		t.Fatalf("mail: %v", err)
	}
	err = c.Rcpt("nobody@unbound.example")
	if err == nil || !strings.Contains(err.Error(), "550") {
		t.Fatalf("RCPT to an unbound domain = %v, want a 550 rejection", err)
	}
	if _, err := c.Data(); err == nil {
		t.Error("DATA after every recipient was rejected succeeded, want it refused")
	}
	_ = c.Quit()

	s.CloseAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
	waitOrTimeout(t, 2*time.Second, s.WaitConnectionsZero)
	<-serveDone
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Errorf("handler called %d time(s), want 0", n)
	}
}

// --- delivery queue ---

const queueTestMail = "Subject: hi\r\n\r\nbody\r\n"

// TestDataQueueFullReturns451 fills the delivery queue (no worker drains it)
// and checks the next DATA gets a retryable 451 instead of a 250.
func TestDataQueueFullReturns451(t *testing.T) {
	srv := New(testCfg())
	s := &session{srv: srv, from: "f@x.com", to: []string{"a@example.com"}}
	for i := 0; i < deliveryQueueSize; i++ {
		if err := s.Data(strings.NewReader(queueTestMail)); err != nil {
			t.Fatalf("Data #%d with room in the queue: %v", i+1, err)
		}
	}
	err := s.Data(strings.NewReader(queueTestMail))
	var se *gosmtp.SMTPError
	if !errors.As(err, &se) || se.Code != 451 {
		t.Fatalf("Data with a full queue = %v, want a 451 SMTPError", err)
	}
	if n := len(srv.queue); n != deliveryQueueSize {
		t.Errorf("queue holds %d mail(s), want %d (the rejected one not queued)", n, deliveryQueueSize)
	}
}

// TestDeliveriesCloseDrainsQueue checks that closing the queue lets the workers
// deliver everything already accepted before they exit.
func TestDeliveriesCloseDrainsQueue(t *testing.T) {
	var delivered int32
	srv := New(testCfg())
	s := &session{srv: srv, from: "f@x.com", to: []string{"a@example.com"}}
	for i := 0; i < 5; i++ {
		if err := s.Data(strings.NewReader(queueTestMail)); err != nil {
			t.Fatalf("Data: %v", err)
		}
	}
	srv.startWorkers(func(*ParsedMail) { atomic.AddInt32(&delivered, 1) })
	srv.CloseDeliveries()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !srv.WaitDeliveries(ctx) {
		t.Fatal("workers did not finish after the queue was closed")
	}
	if n := atomic.LoadInt32(&delivered); n != 5 {
		t.Errorf("delivered %d mail(s), want all 5 queued ones", n)
	}
	if err := s.Data(strings.NewReader(queueTestMail)); err == nil {
		t.Error("Data after CloseDeliveries succeeded, want a 451")
	}
}

// TestDeliveriesAbortDropsQueued checks the shutdown escalation: after
// AbortDeliveries the workers finish the mails they hold and drop the rest.
func TestDeliveriesAbortDropsQueued(t *testing.T) {
	const total = deliveryWorkers + 3
	entered := make(chan struct{}, total)
	release := make(chan struct{})
	var delivered int32
	srv := New(testCfg())
	srv.startWorkers(func(*ParsedMail) {
		entered <- struct{}{}
		<-release
		atomic.AddInt32(&delivered, 1)
	})
	s := &session{srv: srv, from: "f@x.com", to: []string{"a@example.com"}}
	for i := 0; i < total; i++ {
		if err := s.Data(strings.NewReader(queueTestMail)); err != nil {
			t.Fatalf("Data: %v", err)
		}
	}
	for i := 0; i < deliveryWorkers; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d workers picked up a mail", i, deliveryWorkers)
		}
	}

	srv.AbortDeliveries()
	srv.CloseDeliveries()
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !srv.WaitDeliveries(ctx) {
		t.Fatal("workers did not finish after abort + close")
	}
	if n := atomic.LoadInt32(&delivered); n != deliveryWorkers {
		t.Errorf("delivered %d mail(s), want the %d already in progress", n, deliveryWorkers)
	}
	if n := srv.DroppedDeliveries(); n != total-deliveryWorkers {
		t.Errorf("dropped %d mail(s), want the %d still queued", n, total-deliveryWorkers)
	}
}

// TestDeliveryWorkerSurvivesHandlerPanic checks a panicking handler does not
// kill the worker: the next mail is still delivered.
func TestDeliveryWorkerSurvivesHandlerPanic(t *testing.T) {
	got := make(chan string, 2)
	srv := New(testCfg())
	srv.startWorkers(func(m *ParsedMail) {
		if m.Subject == "boom" {
			panic("handler failure")
		}
		got <- m.Subject
	})
	s := &session{srv: srv, from: "f@x.com", to: []string{"a@example.com"}}
	// More panics than workers, so at least one worker must survive a panic.
	for i := 0; i < deliveryWorkers+1; i++ {
		if err := s.Data(strings.NewReader("Subject: boom\r\n\r\nx\r\n")); err != nil {
			t.Fatalf("Data: %v", err)
		}
	}
	if err := s.Data(strings.NewReader("Subject: ok\r\n\r\nx\r\n")); err != nil {
		t.Fatalf("Data: %v", err)
	}
	select {
	case subj := <-got:
		if subj != "ok" {
			t.Errorf("delivered subject %q, want ok", subj)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mail after the panics was never delivered: a panic killed the workers")
	}
	srv.CloseDeliveries()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !srv.WaitDeliveries(ctx) {
		t.Fatal("workers did not exit")
	}
}

// TestStartWorkersAfterCloseStartsNothing covers shutdown running before
// Serve: no worker may be added after the queue is closed.
func TestStartWorkersAfterCloseStartsNothing(t *testing.T) {
	srv := New(testCfg())
	srv.CloseDeliveries()
	srv.startWorkers(func(*ParsedMail) {})
	if srv.workersStarted {
		t.Fatal("workers started after CloseDeliveries")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !srv.WaitDeliveries(ctx) {
		t.Fatal("WaitDeliveries blocked with no workers")
	}
}

// --- connection caps ---

// TestRealTCPPerIPConnectionCap checks an over-cap connection gets a 421 and
// is closed, and that the slot is free again once a connection ends.
func TestRealTCPPerIPConnectionCap(t *testing.T) {
	cfg := testCfg()
	cfg.Limits.MaxConnectionsPerIP = 1
	s := New(cfg)
	if err := s.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		s.Serve(func(*ParsedMail) {})
		close(serveDone)
	}()
	addr := s.Addr().String()

	readLine := func(c net.Conn) string {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil {
			t.Fatalf("read reply: %v", err)
		}
		return line
	}

	first, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial first: %v", err)
	}
	if line := readLine(first); !strings.HasPrefix(line, "220 ") {
		t.Fatalf("first connection greeting = %q, want 220", line)
	}

	second, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial second: %v", err)
	}
	if line := readLine(second); !strings.HasPrefix(line, "421 4.7.0 ") {
		t.Fatalf("second connection from the same IP got %q, want a 421 4.7.0", line)
	}
	_ = second.Close()

	_ = first.Close()
	waitOrTimeout(t, 3*time.Second, s.WaitConnectionsZero)

	third, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial third: %v", err)
	}
	if line := readLine(third); !strings.HasPrefix(line, "220 ") {
		t.Fatalf("connection after the slot was freed got %q, want 220", line)
	}
	_ = third.Close()

	s.CloseAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
	s.HardClose()
	waitOrTimeout(t, 3*time.Second, s.WaitConnectionsZero)
	<-serveDone
}
