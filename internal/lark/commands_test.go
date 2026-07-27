package lark

import (
	"context"
	"encoding/json"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/dedup"
	"lark-forsaken-mail/internal/i18n"
	appio "lark-forsaken-mail/internal/io"
)

// These tests exercise the text-command layer (requirement 8) directly at the
// runCommand / parseCommand level, bypassing the event lifecycle + dedup guard
// (task 14.5 owns those). Commands route through a real IO backed by an
// in-memory DB, and replies are captured by a recording Sender built on the same
// fake-HTTP transport as sender_test.go, so assertions can check both the io
// side effect and the delivered message.

const testAdminOpenID = "ou_admin"

// recordedSends captures every message the command layer sends, so a test can
// assert the reply's msg_type and content.
type recordedSends struct {
	mu   sync.Mutex
	msgs []messageBody
}

func (r *recordedSends) add(mb messageBody) {
	r.mu.Lock()
	r.msgs = append(r.msgs, mb)
	r.mu.Unlock()
}

func (r *recordedSends) reset() {
	r.mu.Lock()
	r.msgs = nil
	r.mu.Unlock()
}

func (r *recordedSends) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.msgs)
}

// all returns a snapshot copy of every recorded message, so a test can assert
// over the full set of sends (e.g. that no particular card was ever sent).
func (r *recordedSends) all() []messageBody {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]messageBody, len(r.msgs))
	copy(out, r.msgs)
	return out
}

// last returns the most recently sent message, failing the test if none was
// sent.
func (r *recordedSends) last(t *testing.T) messageBody {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.msgs) == 0 {
		t.Fatal("no message was sent")
	}
	return r.msgs[len(r.msgs)-1]
}

// recordingSender builds a *LarkSender whose HTTP transport records every
// im/v1/messages request into rec and answers success.
func recordingSender(rec *recordedSends) *LarkSender {
	return newFakeSender(func(req *http.Request, body []byte) *http.Response {
		if strings.HasSuffix(req.URL.Path, "/im/v1/messages") {
			var mb messageBody
			_ = json.Unmarshal(body, &mb)
			rec.add(mb)
		}
		return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_test"}}`)
	})
}

// newCommandBot builds a Bot wired to a fresh in-memory DB, a real IO, and a
// recording Sender. adminOpenID is configured so the /send_all admin check can
// be exercised.
func newCommandBot(t *testing.T) (*Bot, *recordedSends) {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	body := `{
	  "platform": "feishu",
	  "default_lang": "en",
	  "data_dir": "` + dir + `",
	  "mail_domain": "mx.mailhost.test",
	  "default_mail_domain": "alloc.test",
	  "app_id": "a",
	  "app_secret": "b",
	  "admin_open_id": "` + testAdminOpenID + `"
	}`
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	ioRef := appio.New(cfg, database)
	ioRef.SetContexts(context.Background())
	if err := ioRef.Init(context.Background()); err != nil {
		t.Fatalf("io.Init: %v", err)
	}

	b := New(context.Background(), cfg, ioRef)
	t.Cleanup(func() { b.dedupCache.Close() })

	rec := &recordedSends{}
	b.sender = recordingSender(rec)
	ioRef.SetSender(b.sender)
	return b, rec
}

// textOf decodes the {"text":"..."} content of a text message.
func textOf(t *testing.T, mb messageBody) string {
	t.Helper()
	if mb.MsgType != "text" {
		t.Fatalf("expected a text message, got msg_type=%q", mb.MsgType)
	}
	var c struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(mb.Content), &c); err != nil {
		t.Fatalf("decode text content %q: %v", mb.Content, err)
	}
	return c.Text
}

// --- parseCommand (requirement 8.1) ----------------------------------------

func TestParseCommand(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		wantName string
		wantArg  string
	}{
		{"empty", "", "", ""},
		{"whitespace only", "   \t ", "", ""},
		{"slash only", "/", "", ""},
		{"slash then spaces", "/   ", "", ""},
		{"bare command", "/help", "help", ""},
		{"command no slash", "help", "help", ""},
		{"leading/trailing space", "   /help   ", "help", ""},
		{"bind with arg", "/bind example.com", "bind", "example.com"},
		{"bind no slash", "bind example.com", "bind", "example.com"},
		{"extra inner spaces", "/bind    example.com", "bind", "example.com"},
		{"surrounding whitespace + arg", "   /bind   example.com  ", "bind", "example.com"},
		{"uppercase command lowercased", "/BIND Example.COM", "bind", "Example.COM"},
		{"mixed case command", "/Help", "help", ""},
		{"send_all multiword arg preserved", "/send_all Hello there world", "send_all", "Hello there world"},
		{"send_all keeps inner case+spacing", "/send_all  Hi  You ", "send_all", "Hi  You"},
		{"tab separator", "/bind\texample.com", "bind", "example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseCommand(tt.in)
			if got.name != tt.wantName {
				t.Errorf("parseCommand(%q).name = %q, want %q", tt.in, got.name, tt.wantName)
			}
			if got.arg != tt.wantArg {
				t.Errorf("parseCommand(%q).arg = %q, want %q", tt.in, got.arg, tt.wantArg)
			}
		})
	}
}

// TestParseCommandProperty checks that for a randomly generated command word and
// argument, parseCommand recovers the lowercased name and the trimmed argument
// regardless of an optional leading slash and surrounding whitespace
// (requirement 8.1).
func TestParseCommandProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	const nameChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_"
	const wordChars = "abcdefghijklmnopqrstuvwxyz"

	randStr := func(n int, alphabet string) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteByte(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}

	for i := 0; i < 500; i++ {
		name := randStr(1+rng.Intn(12), nameChars)

		// arg: 0..4 single-space-joined words (no leading/trailing whitespace).
		words := make([]string, rng.Intn(5))
		for w := range words {
			words[w] = randStr(1+rng.Intn(6), wordChars)
		}
		arg := strings.Join(words, " ")

		lead := strings.Repeat(" ", rng.Intn(3))
		trail := strings.Repeat(" ", rng.Intn(3))
		slash := ""
		if rng.Intn(2) == 0 {
			slash = "/"
		}
		mid := ""
		if arg != "" {
			mid = strings.Repeat(" ", 1+rng.Intn(2)) + arg
		}
		raw := lead + slash + name + mid + trail

		got := parseCommand(raw)
		if got.name != strings.ToLower(name) {
			t.Fatalf("iter %d: parseCommand(%q).name = %q, want %q", i, raw, got.name, strings.ToLower(name))
		}
		if got.arg != arg {
			t.Fatalf("iter %d: parseCommand(%q).arg = %q, want %q", i, raw, got.arg, arg)
		}
	}
}

func TestIsCommandWord(t *testing.T) {
	executable := []string{cmdHelp, cmdList, cmdBind, cmdDismiss, cmdBlocks,
		cmdUnblockSender, cmdUnblockDomain, cmdUnblockReceiver, cmdLang, cmdSendAll}
	for _, name := range executable {
		if !isCommandWord(name) {
			t.Errorf("isCommandWord(%q) = false, want true", name)
		}
	}
	// start / empty / unrecognized are welcome-flow triggers, not executable
	// commands (requirement 8.6).
	for _, name := range []string{cmdStart, "", "whatever", "hello", "sendall"} {
		if isCommandWord(name) {
			t.Errorf("isCommandWord(%q) = true, want false", name)
		}
	}
}

// --- domain commands -------------------------------------------------------

func TestCmdBind(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	// Success: normalized, persisted, and echoed with the MX hint (req 3.1/3.7).
	oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/bind Example.COM"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("bind success: outcome=%v err=%v", oc, err)
	}
	domains, err := b.io.GetUserDomains(ctx, "ou_user")
	if err != nil || len(domains) != 1 || domains[0] != "example.com" {
		t.Fatalf("after bind, domains=%v err=%v", domains, err)
	}
	if got := textOf(t, rec.last(t)); !strings.Contains(got, "example.com") {
		t.Errorf("bind reply %q does not mention the domain", got)
	}

	// Missing argument -> usage hint (requirement 8.3).
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/bind")); oc != dedup.Committed || err != nil {
		t.Fatalf("bind missing arg: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("usage_bind", "en"); got != want {
		t.Errorf("bind missing arg reply = %q, want %q", got, want)
	}

	// Invalid domain -> deterministic rejection, no write (requirement 8.5/3.2).
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/bind bad!")); oc != dedup.Committed || err != nil {
		t.Fatalf("bind invalid: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_domain_invalid", "en"); got != want {
		t.Errorf("bind invalid reply = %q, want %q", got, want)
	}

	// Cross-user collision -> "already bound to another" (requirement 3.3).
	if _, e := b.io.Bind(ctx, "ou_owner", "taken.com"); e != nil {
		t.Fatalf("seed owner bind: %v", e)
	}
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/bind taken.com")); oc != dedup.Committed || err != nil {
		t.Fatalf("bind cross-user: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_domain_already_other", "en"); got != want {
		t.Errorf("bind cross-user reply = %q, want %q", got, want)
	}
}

func TestCmdDismiss(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	if _, err := b.io.Bind(ctx, "ou_user", "mine.com"); err != nil {
		t.Fatalf("seed bind: %v", err)
	}

	// Owner unbinds -> success + removed from routing (requirement 3.4).
	oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/dismiss mine.com"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("dismiss: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_unbound", "en"); got != want {
		t.Errorf("dismiss reply = %q, want %q", got, want)
	}
	if domains, _ := b.io.GetUserDomains(ctx, "ou_user"); len(domains) != 0 {
		t.Errorf("domains after dismiss = %v, want empty", domains)
	}

	// Not owned -> "not yours", never affects another user (requirement 17.3).
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/dismiss notmine.com")); oc != dedup.Committed || err != nil {
		t.Fatalf("dismiss not-owned: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_domain_not_yours", "en"); got != want {
		t.Errorf("dismiss not-owned reply = %q, want %q", got, want)
	}

	// Missing argument -> usage hint (requirement 8.3).
	rec.reset()
	if _, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/dismiss")); err != nil {
		t.Fatalf("dismiss missing arg: %v", err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("usage_dismiss", "en"); got != want {
		t.Errorf("dismiss missing arg reply = %q, want %q", got, want)
	}
}

func TestCmdListSendsCard(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()
	if _, err := b.io.Bind(ctx, "ou_user", "a.com"); err != nil {
		t.Fatalf("seed bind: %v", err)
	}
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/list")); oc != dedup.Committed || err != nil {
		t.Fatalf("list: outcome=%v err=%v", oc, err)
	}
	last := rec.last(t)
	if last.MsgType != "interactive" {
		t.Errorf("list msg_type = %q, want interactive", last.MsgType)
	}
	if !strings.Contains(last.Content, "a.com") {
		t.Errorf("list card %q does not contain the bound domain", last.Content)
	}
}

func TestCmdBlocksSendsMenuCard(t *testing.T) {
	b, rec := newCommandBot(t)
	if oc, err := b.runCommand(context.Background(), "ou_user", "en", parseCommand("/blocks")); oc != dedup.Committed || err != nil {
		t.Fatalf("blocks: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("blocks msg_type = %q, want interactive", last.MsgType)
	}
}

func TestCmdHelpSendsCard(t *testing.T) {
	b, rec := newCommandBot(t)
	if oc, err := b.runCommand(context.Background(), "ou_user", "en", parseCommand("/help")); oc != dedup.Committed || err != nil {
		t.Fatalf("help: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("help msg_type = %q, want interactive", last.MsgType)
	}
}

// --- unblock commands (requirement 6.4/8.3/8.5) ----------------------------

func TestCmdUnblock(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	if _, err := b.io.BlockSender(ctx, "ou_user", "spam@evil.com"); err != nil {
		t.Fatalf("seed block: %v", err)
	}

	// Success removes the block through the io domain layer.
	oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/unblock_sender spam@evil.com"))
	if oc != dedup.Committed || err != nil {
		t.Fatalf("unblock: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.Tf("toast_unblocked", "en", "spam@evil.com"); got != want {
		t.Errorf("unblock reply = %q, want %q", got, want)
	}
	if list, _ := b.io.GetBlockedSenders(ctx, "ou_user"); len(list) != 0 {
		t.Errorf("blocked senders after unblock = %v, want empty", list)
	}

	// Missing argument -> usage hint (requirement 8.3).
	rec.reset()
	if _, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/unblock_sender")); err != nil {
		t.Fatalf("unblock missing arg: %v", err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("usage_unblock_sender", "en"); got != want {
		t.Errorf("unblock missing arg reply = %q, want %q", got, want)
	}

	// Invalid target (no '@') -> deterministic email-format rejection (req 8.5).
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/unblock_sender not-an-email")); oc != dedup.Committed || err != nil {
		t.Fatalf("unblock invalid: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_email_invalid", "en"); got != want {
		t.Errorf("unblock invalid reply = %q, want %q", got, want)
	}

	// unblock_domain uses domain validation (a bare "!" is not a valid domain).
	rec.reset()
	if _, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/unblock_domain bad!")); err != nil {
		t.Fatalf("unblock_domain invalid: %v", err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("toast_domain_invalid", "en"); got != want {
		t.Errorf("unblock_domain invalid reply = %q, want %q", got, want)
	}
}

// --- language command (requirement 9.4 / 8.5) ------------------------------

func TestCmdLang(t *testing.T) {
	b, rec := newCommandBot(t)
	ctx := context.Background()

	// No argument -> language-select card.
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/lang")); oc != dedup.Committed || err != nil {
		t.Fatalf("lang no-arg: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("lang no-arg msg_type = %q, want interactive", last.MsgType)
	}

	// Set to zh -> persisted as manual, confirmed in the new language.
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/lang zh")); oc != dedup.Committed || err != nil {
		t.Fatalf("lang zh: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("lang_set", "zh"); got != want {
		t.Errorf("lang set reply = %q, want %q", got, want)
	}
	lang, source, found, err := b.io.GetUserLang(ctx, "ou_user")
	if err != nil || !found || lang != config.LangZH || source != db.LangSourceManual {
		t.Fatalf("stored lang = (%q,%q,%v,%v), want (zh,manual,true,nil)", lang, source, found, err)
	}

	// Invalid argument -> rejected without executing (requirement 8.5); the
	// stored preference is unchanged.
	rec.reset()
	if oc, err := b.runCommand(ctx, "ou_user", "en", parseCommand("/lang klingon")); oc != dedup.Committed || err != nil {
		t.Fatalf("lang invalid: outcome=%v err=%v", oc, err)
	}
	if got, want := textOf(t, rec.last(t)), i18n.T("err_invalid_args", "en"); got != want {
		t.Errorf("lang invalid reply = %q, want %q", got, want)
	}
	if lang, _, _, _ := b.io.GetUserLang(ctx, "ou_user"); lang != config.LangZH {
		t.Errorf("stored lang after invalid = %q, want unchanged zh", lang)
	}
}

// --- unknown command (requirement 8.4) -------------------------------------

func TestReplyUnknownCommandCard(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.replyUnknownCommand(context.Background(), "ou_user", "en")
	if oc != dedup.Committed || err != nil {
		t.Fatalf("replyUnknownCommand: outcome=%v err=%v", oc, err)
	}
	last := rec.last(t)
	if last.MsgType != "interactive" {
		t.Fatalf("unknown-command msg_type = %q, want interactive", last.MsgType)
	}
	// The card must offer Help and Main Menu buttons (requirement 8.4).
	if !strings.Contains(last.Content, `"action":"`+actionHelp+`"`) {
		t.Errorf("unknown card missing help button: %s", last.Content)
	}
	if !strings.Contains(last.Content, `"action":"`+actionMainMenu+`"`) {
		t.Errorf("unknown card missing main-menu button: %s", last.Content)
	}
}

// runCommand's defensive default branch (a non-command word) renders the
// unknown-command card rather than doing nothing.
func TestRunCommandUnknownWordFallsBackToHint(t *testing.T) {
	b, rec := newCommandBot(t)
	oc, err := b.runCommand(context.Background(), "ou_user", "en", parsedCommand{name: "whatever"})
	if oc != dedup.Committed || err != nil {
		t.Fatalf("runCommand unknown word: outcome=%v err=%v", oc, err)
	}
	if last := rec.last(t); last.MsgType != "interactive" {
		t.Errorf("unknown-word fallback msg_type = %q, want interactive", last.MsgType)
	}
}
