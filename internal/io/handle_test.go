package io

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"lark-forsaken-mail/internal/smtp"
)

// recordedCall captures one Sender invocation for later assertions. ctxErr is
// the context error observed at call time, which lets tests prove the send used
// a context derived from mailCtx (cancelling mailCtx surfaces here).
type recordedCall struct {
	openID  string
	payload string // text body (SendText) or card JSON (SendCard)
	name    string // file name (SendFile only)
	content []byte // file content (SendFile only)
	ctxErr  error
}

// mockSender records every call and can be configured to fail specific methods.
// It also propagates context cancellation (returning ctx.Err() when the context
// is done) so it behaves like a real sender under shutdown. HandleMail invokes
// it synchronously in the test goroutine, but the mutex keeps it race-free if a
// future test drives it concurrently.
type mockSender struct {
	mu sync.Mutex

	textCalls []recordedCall
	cardCalls []recordedCall
	fileCalls []recordedCall

	failCard      bool
	failText      bool
	failFileNames map[string]bool
}

func newMockSender() *mockSender {
	return &mockSender{failFileNames: map[string]bool{}}
}

func (m *mockSender) SendText(ctx context.Context, openID, text string) error {
	m.mu.Lock()
	m.textCalls = append(m.textCalls, recordedCall{openID: openID, payload: text, ctxErr: ctx.Err()})
	m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.failText {
		return errors.New("mock: send text failed")
	}
	return nil
}

func (m *mockSender) SendCard(ctx context.Context, openID, card string) error {
	m.mu.Lock()
	m.cardCalls = append(m.cardCalls, recordedCall{openID: openID, payload: card, ctxErr: ctx.Err()})
	m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.failCard {
		return errors.New("mock: send card failed")
	}
	return nil
}

func (m *mockSender) SendFile(ctx context.Context, openID, name string, content []byte) error {
	m.mu.Lock()
	m.fileCalls = append(m.fileCalls, recordedCall{openID: openID, name: name, content: content, ctxErr: ctx.Err()})
	m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.failFileNames[name] {
		return errors.New("mock: send file failed: " + name)
	}
	return nil
}

// fileNames returns the names of every SendFile call, in order.
func (m *mockSender) fileNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, len(m.fileCalls))
	for i, fc := range m.fileCalls {
		names[i] = fc.name
	}
	return names
}

// newHandleIO builds an IO wired to a fresh in-memory DB seeded with the given
// domain->owner bindings, with contexts established, the domain map loaded, and
// a fresh mockSender injected.
func newHandleIO(t *testing.T, seed map[string]string) (*IO, *mockSender) {
	t.Helper()
	database, cfg := newTestDB(t)
	ctx := context.Background()
	for dom, uid := range seed {
		if err := database.InsertDomain(ctx, dom, uid); err != nil {
			t.Fatalf("InsertDomain %s: %v", dom, err)
		}
	}
	o := New(cfg, database)
	o.SetContexts(ctx)
	if err := o.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	ms := newMockSender()
	o.SetSender(ms)
	return o, ms
}

// mailWithEnvelope builds a minimal ParsedMail with the given MIME From and
// envelope recipients. The MIME To is intentionally left empty so tests can set
// a forged value where relevant.
func mailWithEnvelope(from string, rcpts ...string) *smtp.ParsedMail {
	return &smtp.ParsedMail{
		From:     from,
		Subject:  "Hello there",
		Text:     "body text preview",
		Envelope: smtp.Envelope{MailFrom: from, Rcpts: rcpts},
	}
}

func containsAddr(t *testing.T, payload, addr string) bool {
	t.Helper()
	return strings.Contains(payload, addr)
}

// TestHandleMailMultiRCPTGroupedOnce covers requirement 1.4: several envelope
// recipients owned by the same user produce a single delivery whose card shows
// all matched addresses.
func TestHandleMailMultiRCPTGroupedOnce(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{
		"one.example.com": "ou_1",
		"two.example.com": "ou_1",
	})

	mail := mailWithEnvelope("Sender <s@ext.com>", "a@one.example.com", "b@two.example.com")
	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want exactly 1 (deliver once per user)", len(ms.cardCalls))
	}
	if ms.cardCalls[0].openID != "ou_1" {
		t.Fatalf("delivered to %q, want ou_1", ms.cardCalls[0].openID)
	}
	payload := ms.cardCalls[0].payload
	if !containsAddr(t, payload, "a@one.example.com") || !containsAddr(t, payload, "b@two.example.com") {
		t.Fatalf("card must show both matched addresses; got: %s", payload)
	}
}

// TestHandleMailRoutesByEnvelopeNotMIMETo covers requirement 1.3: routing uses
// the envelope RCPT TO, so a forged MIME To that does not match is irrelevant
// and delivery still goes to the envelope owner.
func TestHandleMailRoutesByEnvelopeNotMIMETo(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})

	mail := mailWithEnvelope("s@ext.com", "real@one.example.com")
	mail.To = "victim@evil.example" // forged MIME To, unmapped

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 || ms.cardCalls[0].openID != "ou_1" {
		t.Fatalf("expected 1 delivery to ou_1 by envelope; got %d calls", len(ms.cardCalls))
	}
}

// TestHandleMailMIMEToMatchEnvelopeMissSkipped is the complement of the routing
// test: when only the (forged) MIME To matches but no envelope recipient does,
// nothing is delivered (requirement 1.3/4.1).
func TestHandleMailMIMEToMatchEnvelopeMissSkipped(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})

	mail := mailWithEnvelope("s@ext.com", "nobody@unmapped.example")
	mail.To = "real@one.example.com" // matches a binding, but only in MIME To

	o.HandleMail(mail)

	if len(ms.cardCalls)+len(ms.textCalls)+len(ms.fileCalls) != 0 {
		t.Fatalf("expected no delivery when only MIME To matches; got card=%d text=%d file=%d",
			len(ms.cardCalls), len(ms.textCalls), len(ms.fileCalls))
	}
}

// TestHandleMailUnmatchedRecipientSilentlySkipped covers requirement 4.1: an
// envelope recipient whose domain is not bound is silently skipped.
func TestHandleMailUnmatchedRecipientSilentlySkipped(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})

	o.HandleMail(mailWithEnvelope("s@ext.com", "x@nope.example"))

	if len(ms.cardCalls)+len(ms.textCalls)+len(ms.fileCalls) != 0 {
		t.Fatalf("expected no delivery for unmatched recipient; got card=%d", len(ms.cardCalls))
	}
}

// TestHandleMailPartialReceiverBlock covers requirement 6.1: one of two hit
// addresses is receiver-blocked, so delivery proceeds to the remaining one and
// the blocked address is not shown.
func TestHandleMailPartialReceiverBlock(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ctx := context.Background()
	if err := o.db.InsertBlockReceiver(ctx, "ou_1", "a@one.example.com"); err != nil {
		t.Fatalf("InsertBlockReceiver: %v", err)
	}

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com", "b@one.example.com"))

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1", len(ms.cardCalls))
	}
	payload := ms.cardCalls[0].payload
	if containsAddr(t, payload, "a@one.example.com") {
		t.Errorf("blocked receiver a@one.example.com must not appear in card")
	}
	if !containsAddr(t, payload, "b@one.example.com") {
		t.Errorf("remaining receiver b@one.example.com must appear in card; got: %s", payload)
	}
}

// TestHandleMailAllReceiversBlocked covers requirement 6.1: when every hit
// address is receiver-blocked, the user is skipped entirely.
func TestHandleMailAllReceiversBlocked(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ctx := context.Background()
	for _, a := range []string{"a@one.example.com", "b@one.example.com"} {
		if err := o.db.InsertBlockReceiver(ctx, "ou_1", a); err != nil {
			t.Fatalf("InsertBlockReceiver: %v", err)
		}
	}

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com", "b@one.example.com"))

	if n := len(ms.cardCalls) + len(ms.textCalls) + len(ms.fileCalls); n != 0 {
		t.Fatalf("expected user skipped when all receivers blocked; got %d sends", n)
	}
}

// TestHandleMailSenderBlocked covers requirement 6.2: a MIME From sender address
// in the user's block list suppresses the whole delivery.
func TestHandleMailSenderBlocked(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ctx := context.Background()
	if err := o.db.InsertBlockSender(ctx, "ou_1", "spammer@bad.example"); err != nil {
		t.Fatalf("InsertBlockSender: %v", err)
	}

	o.HandleMail(mailWithEnvelope("Spammer <spammer@bad.example>", "a@one.example.com"))

	if n := len(ms.cardCalls) + len(ms.textCalls); n != 0 {
		t.Fatalf("expected delivery suppressed by sender block; got %d sends", n)
	}
}

// TestHandleMailSenderDomainBlocked covers requirement 6.2: a MIME From sender
// DOMAIN in the user's block list suppresses the whole delivery.
func TestHandleMailSenderDomainBlocked(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ctx := context.Background()
	if err := o.db.InsertBlockDomain(ctx, "ou_1", "bad.example"); err != nil {
		t.Fatalf("InsertBlockDomain: %v", err)
	}

	o.HandleMail(mailWithEnvelope("whoever@bad.example", "a@one.example.com"))

	if n := len(ms.cardCalls) + len(ms.textCalls); n != 0 {
		t.Fatalf("expected delivery suppressed by domain block; got %d sends", n)
	}
}

// TestHandleMailIDNSenderBlocked proves the P2-1 fix end to end: a blocked IDN
// sender (stored punycode-normalized via the normal Block path) suppresses the
// whole delivery, because the delivery-time extractor (senderTargets) now
// normalizes the IDN From identically instead of missing it with an ASCII regex.
func TestHandleMailIDNSenderBlocked(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ctx := context.Background()
	if _, err := o.BlockSender(ctx, "ou_1", "alice@例子.公司"); err != nil {
		t.Fatalf("BlockSender(IDN): %v", err)
	}

	o.HandleMail(mailWithEnvelope("名字 <alice@例子.公司>", "a@one.example.com"))

	if n := len(ms.cardCalls) + len(ms.textCalls); n != 0 {
		t.Fatalf("expected delivery suppressed by IDN sender block; got %d sends", n)
	}
}

// TestHandleMailIDNSenderDomainBlocked is the domain-block complement: a blocked
// IDN sender DOMAIN suppresses delivery for a bare IDN From (P2-1).
func TestHandleMailIDNSenderDomainBlocked(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ctx := context.Background()
	if _, err := o.BlockDomain(ctx, "ou_1", "例子.公司"); err != nil {
		t.Fatalf("BlockDomain(IDN): %v", err)
	}

	o.HandleMail(mailWithEnvelope("whoever@例子.公司", "a@one.example.com"))

	if n := len(ms.cardCalls) + len(ms.textCalls); n != 0 {
		t.Fatalf("expected delivery suppressed by IDN domain block; got %d sends", n)
	}
}

// TestSenderBlockedForIDNRoundTrips is the focused unit behind the P2-1 fix: the
// senderTargets extraction of an IDN From matches a block stored via the normal
// Block path for the same sender (extract-then-normalize round-trips), while a
// different IDN sender is not matched.
func TestSenderBlockedForIDNRoundTrips(t *testing.T) {
	o, _ := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ctx := context.Background()
	if _, err := o.BlockSender(ctx, "ou_1", "alice@例子.公司"); err != nil {
		t.Fatalf("BlockSender(IDN): %v", err)
	}

	addr, domain := senderTargets("名字 <alice@例子.公司>")
	if addr == "" {
		t.Fatalf("senderTargets returned empty addr for an IDN From")
	}
	if !o.senderBlockedFor(ctx, "ou_1", addr, domain) {
		t.Fatalf("senderBlockedFor = false for a blocked IDN sender; extract/normalize did not round-trip")
	}

	// A different IDN sender address (same domain, but only the address was
	// blocked, not the domain) must NOT be treated as blocked.
	other, _ := senderTargets("someone.else@例子.公司")
	if o.senderBlockedFor(ctx, "ou_1", other, "") {
		t.Fatalf("senderBlockedFor = true for a non-blocked IDN sender address")
	}
}

// TestHandleMailDeliveryPlanOversizeAttachment covers requirement 5.5: an
// attachment over the platform file limit goes to the card's skipped hints and
// is not sent, while a normal attachment is sent.
func TestHandleMailDeliveryPlanOversizeAttachment(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})

	big := make([]byte, platformMaxFileBytes+1)
	mail := mailWithEnvelope("s@ext.com", "a@one.example.com")
	mail.Attachments = []smtp.Attachment{
		{Filename: "big.bin", Content: big},
		{Filename: "ok.txt", Content: []byte("hello")},
	}

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1", len(ms.cardCalls))
	}
	names := ms.fileNames()
	if len(names) != 1 || names[0] != "ok.txt" {
		t.Fatalf("file sends = %v, want exactly [ok.txt]", names)
	}
	if !strings.Contains(ms.cardCalls[0].payload, "big.bin") {
		t.Errorf("oversize big.bin must be listed in card skipped hints; got: %s", ms.cardCalls[0].payload)
	}
}

// TestHandleMailSMTPStageSkippedHints covers requirement 5.5: parser-stage
// skipped attachments (mail.Skipped) are surfaced in the card's skipped hints.
func TestHandleMailSMTPStageSkippedHints(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})

	mail := mailWithEnvelope("s@ext.com", "a@one.example.com")
	mail.Skipped = []smtp.SkippedAttachment{
		{Filename: "huge.zip", Reason: smtp.SkipReasonTooLarge},
		{Filename: "extra.pdf", Reason: smtp.SkipReasonTooMany},
	}

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1", len(ms.cardCalls))
	}
	payload := ms.cardCalls[0].payload
	if !strings.Contains(payload, "huge.zip") || !strings.Contains(payload, "extra.pdf") {
		t.Fatalf("SMTP-stage skipped files must appear in card hints; got: %s", payload)
	}
}

// TestHandleMailCardFormatErrorFallsBackToText covers requirement 4.9: when
// FormatMailCard cannot fit the card (tiny MaxCardBytes), delivery degrades to
// SendText and no card is sent.
func TestHandleMailCardFormatErrorFallsBackToText(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	o.cfg.Limits.MaxCardBytes = 1 // force FormatMailCard to fail

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com"))

	if len(ms.cardCalls) != 0 {
		t.Fatalf("card sends = %d, want 0 when format fails", len(ms.cardCalls))
	}
	if len(ms.textCalls) != 1 || ms.textCalls[0].openID != "ou_1" {
		t.Fatalf("expected 1 text fallback to ou_1; got %d text calls", len(ms.textCalls))
	}
}

// TestHandleMailSendCardFailureFallsBackToText covers requirement 4.9: when
// SendCard fails, delivery degrades to SendText.
func TestHandleMailSendCardFailureFallsBackToText(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ms.failCard = true

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com"))

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1 (attempted)", len(ms.cardCalls))
	}
	if len(ms.textCalls) != 1 {
		t.Fatalf("text sends = %d, want 1 (fallback)", len(ms.textCalls))
	}
}

// TestHandleMailPerFileFailureContinues covers requirement 5.6: a single
// SendFile failure is logged and the remaining files are still attempted.
func TestHandleMailPerFileFailureContinues(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	ms.failFileNames["a.txt"] = true

	mail := mailWithEnvelope("s@ext.com", "a@one.example.com")
	mail.Attachments = []smtp.Attachment{
		{Filename: "a.txt", Content: []byte("aaa")},
		{Filename: "b.txt", Content: []byte("bbb")},
	}

	o.HandleMail(mail)

	names := ms.fileNames()
	if len(names) != 2 {
		t.Fatalf("file sends = %v, want both attempted despite a.txt failure", names)
	}
	var sawA, sawB bool
	for _, n := range names {
		if n == "a.txt" {
			sawA = true
		}
		if n == "b.txt" {
			sawB = true
		}
	}
	if !sawA || !sawB {
		t.Fatalf("both a.txt and b.txt must be attempted; got %v", names)
	}
}

// TestHandleMailBlockReadErrorTolerated covers requirement 6.7: a block-list DB
// read failure is tolerated as an empty set, so delivery still proceeds. Closing
// the DB forces the block/lang reads to error while the in-memory domain map
// (loaded by Init) still routes the mail.
func TestHandleMailBlockReadErrorTolerated(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	if err := o.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com"))

	if len(ms.cardCalls) != 1 {
		t.Fatalf("expected delivery to proceed despite block-read errors; card sends = %d", len(ms.cardCalls))
	}
}

// TestHandleMailUsesMailCtxDerivedContext covers the ctx-derived-from-mailCtx
// requirement: cancelling mailCtx (as the shutdown hard-close path does via
// CancelMail) surfaces as a cancelled context inside the Sender, and delivery
// degrades to the text fallback.
func TestHandleMailUsesMailCtxDerivedContext(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	o.CancelMail() // cancel mailCtx before handling

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com"))

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1 (attempted with derived ctx)", len(ms.cardCalls))
	}
	if !errors.Is(ms.cardCalls[0].ctxErr, context.Canceled) {
		t.Fatalf("sender observed ctxErr=%v, want context.Canceled (ctx must derive from mailCtx)", ms.cardCalls[0].ctxErr)
	}
	// The cancelled context makes SendCard fail, so the text fallback is tried.
	if len(ms.textCalls) != 1 {
		t.Fatalf("text fallback sends = %d, want 1", len(ms.textCalls))
	}
}

// TestHandleMailUploadSuccessAddsViewURL covers requirement 5.3/12.2: a
// successful HTML upload yields a browser-view link in the card without sending
// the raw body as a file.
func TestHandleMailUploadSuccessAddsViewURL(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	o.cfg.UploadURL = "https://view.example.com"
	o.UploadHTMLFunc = func(_ context.Context, _ string) (string, error) { return "uuid123", nil }

	mail := mailWithEnvelope("s@ext.com", "a@one.example.com")
	mail.HTML = "<p>hello</p>"
	mail.Attachments = []smtp.Attachment{
		{Filename: "attached.html", ContentType: "text/html", Content: []byte("<p>attachment</p>")},
	}

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1", len(ms.cardCalls))
	}
	if !strings.Contains(ms.cardCalls[0].payload, "https://view.example.com/mail/uuid123") {
		t.Fatalf("card must contain the browser-view URL; got: %s", ms.cardCalls[0].payload)
	}
	if got := ms.fileNames(); len(got) != 1 || got[0] != "attached.html" {
		t.Fatalf("file sends = %v, want only the explicit HTML attachment", got)
	}
}

// TestHandleMailUploadFailureStillDelivers covers requirement 5.4/12.3: an
// upload failure drops only the view button; the card is still delivered and no
// raw HTML file is sent.
func TestHandleMailUploadFailureStillDelivers(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	o.cfg.UploadURL = "https://view.example.com"
	o.UploadHTMLFunc = func(_ context.Context, _ string) (string, error) {
		return "", errors.New("upload timeout")
	}

	mail := mailWithEnvelope("s@ext.com", "a@one.example.com")
	mail.HTML = "<p>hello</p>"

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1 (delivery proceeds without view button)", len(ms.cardCalls))
	}
	if strings.Contains(ms.cardCalls[0].payload, "/mail/") {
		t.Errorf("card must not contain a view URL after upload failure; got: %s", ms.cardCalls[0].payload)
	}
	if len(ms.fileNames()) != 0 {
		t.Fatalf("HTML body must not be delivered as a file; got files %v", ms.fileNames())
	}
}

// TestHandleMailNilAndNoSenderSafe verifies the defensive guards: a nil mail is
// a no-op, and HandleMail without an injected sender does not panic.
func TestHandleMailNilAndNoSenderSafe(t *testing.T) {
	o, ms := newHandleIO(t, map[string]string{"one.example.com": "ou_1"})
	o.HandleMail(nil) // must not panic
	if n := len(ms.cardCalls) + len(ms.textCalls); n != 0 {
		t.Fatalf("nil mail must not send anything; got %d", n)
	}

	// No sender injected: must not panic.
	database, cfg := newTestDB(t)
	o2 := New(cfg, database)
	o2.SetContexts(context.Background())
	if err := o2.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	o2.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com")) // must not panic
}

// contains reports whether want is in list.
func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
