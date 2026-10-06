package io

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"lark-forsaken-mail/internal/config"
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
//
// One instance is registered PER App (requirement 11.1), so "delivered through
// this App's own Sender" is checked by asserting on that App's instance while the
// other App's instance must stay untouched.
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

// sendCount is the total number of outbound calls this App's Sender received.
func (m *mockSender) sendCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.textCalls) + len(m.cardCalls) + len(m.fileCalls)
}

// appFakes is ONE App's set of outbound test doubles, exactly mirroring the shape
// of its AppRuntime: its own Sender, and its own Uploader — nil when that App
// configured no upload endpoint (requirements 8.6, 11.3).
type appFakes struct {
	app      config.App
	sender   *mockSender
	uploader *fakeUploader
}

// newHandleIO builds an IO wired to a fresh DB seeded with the given
// domain -> Owner bindings, with contexts established, the routing map loaded,
// and one INDEPENDENT mockSender (plus a fakeUploader for the Apps that configure
// an upload endpoint) registered PER App. The returned map is keyed by App_ID, so
// a test asserts on the fakes of the App that owned the delivery and can prove the
// other App's instances were never touched (requirements 8.3, 11.1, 11.2).
func newHandleIO(t *testing.T, seed map[string]Owner) (*IO, map[string]*appFakes) {
	t.Helper()
	database, cfg := newTestDB(t)
	ctx := context.Background()
	for dom, own := range seed {
		if err := database.InsertDomain(ctx, dom, own.AppID, own.LarkID); err != nil {
			t.Fatalf("InsertDomain %s: %v", dom, err)
		}
	}
	o := newIOOn(t, cfg, database)
	if err := o.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	fakes := make(map[string]*appFakes, len(cfg.Apps()))
	for _, app := range cfg.Apps() {
		f := &appFakes{app: app, sender: newMockSender()}
		// A nil Uploader must be a genuine nil interface, so it is only assigned
		// for an App whose upload endpoint is configured.
		var up Uploader
		if app.HasUpload() {
			f.uploader = &fakeUploader{}
			up = f.uploader
		}
		registerApp(t, o, app.ID, f.sender, up)
		fakes[app.ID] = f
	}
	return o, fakes
}

// newHandleIOForApp is the single-App shorthand the majority of the tests below
// use: it seeds the bindings, registers every App's fakes, and returns the fakes
// of the App under test together with the other App's Sender, which must stay
// silent.
func newHandleIOForApp(t *testing.T, appID string, seed map[string]Owner) (*IO, *mockSender, *fakeUploader) {
	t.Helper()
	o, fakes := newHandleIO(t, seed)
	f, ok := fakes[appID]
	if !ok {
		t.Fatalf("newHandleIOForApp: app %q has no fakes", appID)
	}
	return o, f.sender, f.uploader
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

// TestHandleMailMultiRCPTGroupedOnce covers requirement 8.2: several envelope
// recipients owned by the same User_Key produce a single delivery whose card shows
// all matched addresses.
func TestHandleMailMultiRCPTGroupedOnce(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{
		"one.example.com": userKey(appA, "ou_1"),
		"two.example.com": userKey(appA, "ou_1"),
	})

	mail := mailWithEnvelope("Sender <s@ext.com>", "a@one.example.com", "b@two.example.com")
	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want exactly 1 (deliver once per User_Key)", len(ms.cardCalls))
	}
	if ms.cardCalls[0].openID != "ou_1" {
		t.Fatalf("delivered to %q, want ou_1", ms.cardCalls[0].openID)
	}
	payload := ms.cardCalls[0].payload
	if !containsAddr(t, payload, "a@one.example.com") || !containsAddr(t, payload, "b@two.example.com") {
		t.Fatalf("card must show both matched addresses; got: %s", payload)
	}
}

// TestHandleMailRoutesByEnvelopeNotMIMETo covers requirement 8.1: routing uses
// the envelope RCPT TO, so a forged MIME To that does not match is irrelevant
// and delivery still goes to the envelope owner.
func TestHandleMailRoutesByEnvelopeNotMIMETo(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})

	mail := mailWithEnvelope("s@ext.com", "real@one.example.com")
	mail.To = "victim@evil.example" // forged MIME To, unmapped

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 || ms.cardCalls[0].openID != "ou_1" {
		t.Fatalf("expected 1 delivery to ou_1 by envelope; got %d calls", len(ms.cardCalls))
	}
}

// TestHandleMailMIMEToMatchEnvelopeMissSkipped is the complement of the routing
// test: when only the (forged) MIME To matches but no envelope recipient does,
// nothing is delivered (requirements 8.1, 8.4).
func TestHandleMailMIMEToMatchEnvelopeMissSkipped(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})

	mail := mailWithEnvelope("s@ext.com", "nobody@unmapped.example")
	mail.To = "real@one.example.com" // matches a binding, but only in MIME To

	o.HandleMail(mail)

	if ms.sendCount() != 0 {
		t.Fatalf("expected no delivery when only MIME To matches; got card=%d text=%d file=%d",
			len(ms.cardCalls), len(ms.textCalls), len(ms.fileCalls))
	}
}

// TestHandleMailUnmatchedRecipientSilentlySkipped covers requirement 8.4: an
// envelope recipient whose domain is not bound is silently skipped.
func TestHandleMailUnmatchedRecipientSilentlySkipped(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})

	o.HandleMail(mailWithEnvelope("s@ext.com", "x@nope.example"))

	if ms.sendCount() != 0 {
		t.Fatalf("expected no delivery for unmatched recipient; got card=%d", len(ms.cardCalls))
	}
}

// TestHandleMailPartialReceiverBlock covers requirement 6.1: one of two hit
// addresses is receiver-blocked, so delivery proceeds to the remaining one and
// the blocked address is not shown.
func TestHandleMailPartialReceiverBlock(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	ctx := context.Background()
	if err := o.db.InsertBlockReceiver(ctx, appA, "ou_1", "a@one.example.com"); err != nil {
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
// address is receiver-blocked, the User_Key is skipped entirely.
func TestHandleMailAllReceiversBlocked(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	ctx := context.Background()
	for _, a := range []string{"a@one.example.com", "b@one.example.com"} {
		if err := o.db.InsertBlockReceiver(ctx, appA, "ou_1", a); err != nil {
			t.Fatalf("InsertBlockReceiver: %v", err)
		}
	}

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com", "b@one.example.com"))

	if n := ms.sendCount(); n != 0 {
		t.Fatalf("expected User_Key skipped when all receivers blocked; got %d sends", n)
	}
}

// TestHandleMailBlockListsAreAppScoped covers requirements 8.7 / 12.1: the block
// list of the SAME open_id under another App_ID must not affect this delivery. The
// receiver block is stored for (appB, ou_1) while the mail is routed to
// (appA, ou_1), so the delivery must still happen.
func TestHandleMailBlockListsAreAppScoped(t *testing.T) {
	o, fakes := newHandleIO(t, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	ctx := context.Background()
	if err := o.db.InsertBlockReceiver(ctx, appB, "ou_1", "a@one.example.com"); err != nil {
		t.Fatalf("InsertBlockReceiver (other App): %v", err)
	}

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com"))

	if got := len(fakes[appA].sender.cardCalls); got != 1 {
		t.Fatalf("appA card sends = %d, want 1 (another App's block list must not apply)", got)
	}
	if got := fakes[appB].sender.sendCount(); got != 0 {
		t.Fatalf("appB Sender received %d call(s); appA's mail must never use appB's Sender", got)
	}
}

// TestHandleMailSenderBlocked covers requirement 6.2: a MIME From sender address
// in the User_Key's block list suppresses the whole delivery.
func TestHandleMailSenderBlocked(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	ctx := context.Background()
	if err := o.db.InsertBlockSender(ctx, appA, "ou_1", "spammer@bad.example"); err != nil {
		t.Fatalf("InsertBlockSender: %v", err)
	}

	o.HandleMail(mailWithEnvelope("Spammer <spammer@bad.example>", "a@one.example.com"))

	if n := ms.sendCount(); n != 0 {
		t.Fatalf("expected delivery suppressed by sender block; got %d sends", n)
	}
}

// TestHandleMailSenderDomainBlocked covers requirement 6.2: a MIME From sender
// DOMAIN in the User_Key's block list suppresses the whole delivery.
func TestHandleMailSenderDomainBlocked(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	ctx := context.Background()
	if err := o.db.InsertBlockDomain(ctx, appA, "ou_1", "bad.example"); err != nil {
		t.Fatalf("InsertBlockDomain: %v", err)
	}

	o.HandleMail(mailWithEnvelope("whoever@bad.example", "a@one.example.com"))

	if n := ms.sendCount(); n != 0 {
		t.Fatalf("expected delivery suppressed by domain block; got %d sends", n)
	}
}

// TestHandleMailIDNSenderBlocked proves the P2-1 fix end to end: a blocked IDN
// sender (stored punycode-normalized via the normal Block path) suppresses the
// whole delivery, because the delivery-time extractor (senderTargets) normalizes
// the IDN From identically instead of missing it with an ASCII regex.
func TestHandleMailIDNSenderBlocked(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	ctx := context.Background()
	if _, err := o.BlockSender(ctx, appA, "ou_1", "alice@例子.公司"); err != nil {
		t.Fatalf("BlockSender(IDN): %v", err)
	}

	o.HandleMail(mailWithEnvelope("名字 <alice@例子.公司>", "a@one.example.com"))

	if n := ms.sendCount(); n != 0 {
		t.Fatalf("expected delivery suppressed by IDN sender block; got %d sends", n)
	}
}

// TestHandleMailIDNSenderDomainBlocked is the domain-block complement: a blocked
// IDN sender DOMAIN suppresses delivery for a bare IDN From (P2-1).
func TestHandleMailIDNSenderDomainBlocked(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	ctx := context.Background()
	if _, err := o.BlockDomain(ctx, appA, "ou_1", "例子.公司"); err != nil {
		t.Fatalf("BlockDomain(IDN): %v", err)
	}

	o.HandleMail(mailWithEnvelope("whoever@例子.公司", "a@one.example.com"))

	if n := ms.sendCount(); n != 0 {
		t.Fatalf("expected delivery suppressed by IDN domain block; got %d sends", n)
	}
}

// TestSenderBlockedForIDNRoundTrips is the focused unit behind the P2-1 fix: the
// senderTargets extraction of an IDN From matches a block stored via the normal
// Block path for the same sender (extract-then-normalize round-trips), while a
// different IDN sender is not matched. The block lookup is keyed on the full
// User_Key (requirement 8.7).
func TestSenderBlockedForIDNRoundTrips(t *testing.T) {
	o, _, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	ctx := context.Background()
	own := userKey(appA, "ou_1")
	if _, err := o.BlockSender(ctx, own.AppID, own.LarkID, "alice@例子.公司"); err != nil {
		t.Fatalf("BlockSender(IDN): %v", err)
	}

	addr, domain := senderTargets("名字 <alice@例子.公司>")
	if addr == "" {
		t.Fatalf("senderTargets returned empty addr for an IDN From")
	}
	if !o.senderBlockedFor(ctx, own, addr, domain) {
		t.Fatalf("senderBlockedFor = false for a blocked IDN sender; extract/normalize did not round-trip")
	}

	// A different IDN sender address (same domain, but only the address was
	// blocked, not the domain) must NOT be treated as blocked.
	other, _ := senderTargets("someone.else@例子.公司")
	if o.senderBlockedFor(ctx, own, other, "") {
		t.Fatalf("senderBlockedFor = true for a non-blocked IDN sender address")
	}
	// The same open_id under ANOTHER App_ID has its own (empty) block list.
	if o.senderBlockedFor(ctx, userKey(appB, "ou_1"), addr, domain) {
		t.Fatalf("senderBlockedFor = true under another App_ID; block lists are App-scoped")
	}
}

// TestHandleMailDeliveryPlanOversizeAttachment covers requirement 5.5: an
// attachment over the platform file limit goes to the card's skipped hints and
// is not sent, while a normal attachment is sent.
func TestHandleMailDeliveryPlanOversizeAttachment(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})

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
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})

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
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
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
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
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
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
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
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	if err := o.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	o.HandleMail(mailWithEnvelope("s@ext.com", "a@one.example.com"))

	if len(ms.cardCalls) != 1 {
		t.Fatalf("expected delivery to proceed despite block-read errors; card sends = %d", len(ms.cardCalls))
	}
}

// TestHandleMailUsesMailCtxDerivedContext covers requirement 8.12: cancelling
// mailCtx (as the shutdown hard-close path does via CancelMail) surfaces as a
// cancelled context inside the Sender — each group's context is derived from the
// per-mail lifecycle context — and delivery degrades to the text fallback.
func TestHandleMailUsesMailCtxDerivedContext(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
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

// TestHandleMailUploadSuccessAddsViewURL covers requirements 8.6/11.2/11.5: a
// successful HTML upload THROUGH THIS APP'S OWN UPLOADER yields a browser-view
// link built from this App's own upload_url, without sending the raw body as a
// file.
func TestHandleMailUploadSuccessAddsViewURL(t *testing.T) {
	o, ms, up := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	if up == nil {
		t.Fatalf("appA must have its own Uploader registered (upload endpoint is configured)")
	}
	up.uuid = "uuid123"

	mail := mailWithEnvelope("s@ext.com", "a@one.example.com")
	mail.HTML = "<p>hello</p>"
	mail.Attachments = []smtp.Attachment{
		{Filename: "attached.html", ContentType: "text/html", Content: []byte("<p>attachment</p>")},
	}

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1", len(ms.cardCalls))
	}
	if up.count() != 1 {
		t.Fatalf("this App's uploader was called %d time(s), want 1", up.count())
	}
	if !strings.Contains(ms.cardCalls[0].payload, uploadBaseA+"/mail/uuid123") {
		t.Fatalf("card must contain the browser-view URL; got: %s", ms.cardCalls[0].payload)
	}
	if got := ms.fileNames(); len(got) != 1 || got[0] != "attached.html" {
		t.Fatalf("file sends = %v, want only the explicit HTML attachment", got)
	}
}

// TestHandleMailUploadFailureStillDelivers covers requirements 11.3/11.4: an
// upload failure drops only the view button; the card is still delivered, no raw
// HTML file is sent, and the upload is not retried.
func TestHandleMailUploadFailureStillDelivers(t *testing.T) {
	o, ms, up := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	up.err = errors.New("upload timeout")

	mail := mailWithEnvelope("s@ext.com", "a@one.example.com")
	mail.HTML = "<p>hello</p>"

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1 (delivery proceeds without view button)", len(ms.cardCalls))
	}
	if up.count() != 1 {
		t.Fatalf("uploader called %d time(s), want exactly 1 (no retry)", up.count())
	}
	if strings.Contains(ms.cardCalls[0].payload, "/mail/") {
		t.Errorf("card must not contain a view URL after upload failure; got: %s", ms.cardCalls[0].payload)
	}
	if len(ms.fileNames()) != 0 {
		t.Fatalf("HTML body must not be delivered as a file; got files %v", ms.fileNames())
	}
}

// TestHandleMailNoUploaderStillDelivers covers requirements 8.6/11.3: an App with
// no upload endpoint has a nil Uploader, so the view button is simply omitted and
// the mail is delivered as usual.
func TestHandleMailNoUploaderStillDelivers(t *testing.T) {
	o, ms, up := newHandleIOForApp(t, appB, map[string]Owner{"b.example.com": userKey(appB, "ou_b1")})
	if up != nil {
		t.Fatalf("appB configures no upload endpoint, so it must have a nil Uploader")
	}

	mail := mailWithEnvelope("s@ext.com", "x@b.example.com")
	mail.HTML = "<p>hello</p>"

	o.HandleMail(mail)

	if len(ms.cardCalls) != 1 {
		t.Fatalf("card sends = %d, want 1", len(ms.cardCalls))
	}
	if strings.Contains(ms.cardCalls[0].payload, "/mail/") {
		t.Errorf("card must carry no view URL for an App without an upload endpoint; got: %s",
			ms.cardCalls[0].payload)
	}
}

// TestHandleMailNilAndNoSenderSafe verifies the defensive guards: a nil mail is
// a no-op, and a group whose App has no registered Sender is skipped without a
// panic and without any fallback to another App's Sender (requirement 8.8).
func TestHandleMailNilAndNoSenderSafe(t *testing.T) {
	o, ms, _ := newHandleIOForApp(t, appA, map[string]Owner{"one.example.com": userKey(appA, "ou_1")})
	o.HandleMail(nil) // must not panic
	if n := ms.sendCount(); n != 0 {
		t.Fatalf("nil mail must not send anything; got %d", n)
	}

	// Nothing registered at all: the group is skipped, no panic.
	database, cfg := newTestDB(t)
	if err := database.InsertDomain(context.Background(), "one.example.com", appA, "ou_1"); err != nil {
		t.Fatalf("InsertDomain: %v", err)
	}
	o2 := newIOOn(t, cfg, database)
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
