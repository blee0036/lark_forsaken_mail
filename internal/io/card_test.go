package io

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/quick"
	"time"
	"unicode/utf8"

	"lark-forsaken-mail/internal/normalize"
	"lark-forsaken-mail/internal/smtp"
)

// ---- helpers ----

func mustUnmarshalCard(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("card is not valid JSON: %v\ncard=%s", err, s)
	}
	return m
}

func cardElements(t *testing.T, m map[string]any) []any {
	t.Helper()
	body, ok := m["body"].(map[string]any)
	if !ok {
		t.Fatalf("card missing body object; got %T", m["body"])
	}
	els, ok := body["elements"].([]any)
	if !ok {
		t.Fatalf("card missing body.elements array; got %T", body["elements"])
	}
	return els
}

func headerTitle(t *testing.T, m map[string]any) string {
	t.Helper()
	header, ok := m["header"].(map[string]any)
	if !ok {
		t.Fatalf("card missing header; got %T", m["header"])
	}
	title, ok := header["title"].(map[string]any)
	if !ok {
		t.Fatalf("header missing title; got %T", header["title"])
	}
	content, _ := title["content"].(string)
	return content
}

func markdownContents(t *testing.T, m map[string]any) []string {
	t.Helper()
	var out []string
	for _, e := range cardElements(t, m) {
		el, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if el["tag"] == "markdown" {
			s, _ := el["content"].(string)
			out = append(out, s)
		}
	}
	return out
}

// buttonBehaviorValues returns the decoded callback "value" objects across all
// button elements in the card.
func buttonBehaviorValues(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, e := range cardElements(t, m) {
		el, ok := e.(map[string]any)
		if !ok || el["tag"] != "button" {
			continue
		}
		behaviors, ok := el["behaviors"].([]any)
		if !ok {
			continue
		}
		for _, b := range behaviors {
			beh, ok := b.(map[string]any)
			if !ok {
				continue
			}
			if v, ok := beh["value"].(map[string]any); ok {
				out = append(out, v)
			}
		}
	}
	return out
}

func sampleMail() *smtp.ParsedMail {
	dt := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	return &smtp.ParsedMail{
		From:     "Alice Example <alice@example.com>",
		To:       "bob@mydomain.com",
		Subject:  "Hello World",
		RawDate:  "Sat, 15 Jun 2024 12:00:00 +0000",
		DateTime: &dt,
		Text:     "This is the plain text body.",
		HTML:     "<html><body><h1>Title</h1><p>Hello <b>Bob</b></p></body></html>",
	}
}

// ---- tests ----

func TestFormatMailCard_ValidJSONRoundTrip(t *testing.T) {
	mail := sampleMail()
	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"}, nil, "en", "https://view.example.com/mail/abc", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m := mustUnmarshalCard(t, out)

	if m["schema"] != "2.0" {
		t.Errorf("schema = %v, want 2.0", m["schema"])
	}
	if got := headerTitle(t, m); got != "Hello World" {
		t.Errorf("header title = %q, want %q", got, "Hello World")
	}
	// Meta block should mention the sender, receiver, subject and time labels.
	md := strings.Join(markdownContents(t, m), "\n")
	for _, want := range []string{"From", "alice@example.com", "bob@mydomain.com", "Subject", "Time"} {
		if !strings.Contains(md, want) {
			t.Errorf("card markdown missing %q; got:\n%s", want, md)
		}
	}
}

func TestFormatMailCard_RuneTruncationMultibyte(t *testing.T) {
	// A subject of 500 Chinese runes must be truncated on rune boundaries.
	longSubject := strings.Repeat("测", 500)
	mail := sampleMail()
	mail.Subject = longSubject

	out, err := FormatMailCard(mail, nil, nil, "zh", "", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("card is not valid UTF-8")
	}
	m := mustUnmarshalCard(t, out)
	title := headerTitle(t, m)

	if utf8.RuneCountInString(title) != maxMetaFieldRunes {
		t.Errorf("title rune count = %d, want %d", utf8.RuneCountInString(title), maxMetaFieldRunes)
	}
	if !utf8.ValidString(title) {
		t.Errorf("title is not valid UTF-8 (cut mid-rune)")
	}
	// The truncation must be a clean prefix of the original (no mangled runes).
	if !strings.HasPrefix(longSubject, title) {
		t.Errorf("title is not a rune-boundary prefix of the original subject")
	}
	// Every rune must be the intact multibyte character.
	for _, r := range title {
		if r != '测' {
			t.Errorf("unexpected rune %q in truncated title", r)
			break
		}
	}
}

func TestFormatMailCard_OverMaxBytesReturnsError(t *testing.T) {
	mail := sampleMail()
	mail.HTML = "<p>" + strings.Repeat("word ", 5000) + "</p>"

	// A tiny ceiling cannot fit even the minimal (preview-dropped) card.
	_, err := FormatMailCard(mail, []string{"bob@mydomain.com"}, nil, "en", "", 50)
	if err == nil {
		t.Fatalf("expected error when card cannot fit within maxCardBytes, got nil")
	}
}

func TestFormatMailCard_DegradesThenFits(t *testing.T) {
	mail := sampleMail()
	// Huge body, but a generous ceiling: the loop should truncate the preview
	// and still produce a valid card within the limit.
	mail.HTML = "<p>" + strings.Repeat("hello world ", 10000) + "</p>"

	const limit = 8000
	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"}, nil, "en", "", limit)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out) > limit {
		t.Errorf("card size %d exceeds limit %d", len(out), limit)
	}
	m := mustUnmarshalCard(t, out)
	md := strings.Join(markdownContents(t, m), "\n")
	if !strings.Contains(md, "Content truncated") {
		t.Errorf("expected truncation hint in body; got:\n%s", md)
	}
}

func TestFormatMailCard_MaliciousURLFiltered(t *testing.T) {
	unsafe := []string{
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"mailto:evil@example.com",
		"//evil.example.com/path",
		"ftp://files.example.com/x",
		"file:///etc/passwd",
		"   ",
		"",
	}
	for _, u := range unsafe {
		mail := sampleMail()
		out, err := FormatMailCard(mail, nil, nil, "en", u, 30000)
		if err != nil {
			t.Fatalf("unexpected error for url %q: %v", u, err)
		}
		if strings.Contains(out, "open_url") {
			t.Errorf("unsafe url %q produced an open_url button", u)
		}
	}

	// http and https must be admitted.
	for _, u := range []string{"http://view.example.com/mail/x", "https://view.example.com/mail/x"} {
		mail := sampleMail()
		out, err := FormatMailCard(mail, nil, nil, "en", u, 30000)
		if err != nil {
			t.Fatalf("unexpected error for url %q: %v", u, err)
		}
		if !strings.Contains(out, "open_url") || !strings.Contains(out, u) {
			t.Errorf("safe url %q was not rendered as an open_url button", u)
		}
	}
}

func TestFormatMailCard_ButtonValueOnlyTarget(t *testing.T) {
	mail := sampleMail()
	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"}, nil, "en", "", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// No user identifier may appear anywhere in the serialized card.
	if strings.Contains(out, "open_id") || strings.Contains(out, "ou_") {
		t.Errorf("card leaked a user identifier: %s", out)
	}

	m := mustUnmarshalCard(t, out)
	values := buttonBehaviorValues(t, m)
	if len(values) == 0 {
		t.Fatalf("expected at least one callback button value")
	}
	sawSender, sawDomain := false, false
	for _, v := range values {
		// The value must contain ONLY "action" and "target".
		if len(v) != 2 {
			t.Errorf("button value has %d keys, want exactly 2 (action,target): %v", len(v), v)
		}
		if _, ok := v["action"]; !ok {
			t.Errorf("button value missing action: %v", v)
		}
		target, ok := v["target"].(string)
		if !ok {
			t.Errorf("button value missing target: %v", v)
			continue
		}
		switch v["action"] {
		case actionBlockSender:
			sawSender = true
			if target != "alice@example.com" {
				t.Errorf("block_sender target = %q, want alice@example.com", target)
			}
		case actionBlockDomain:
			sawDomain = true
			if target != "example.com" {
				t.Errorf("block_domain target = %q, want example.com", target)
			}
		}
	}
	if !sawSender || !sawDomain {
		t.Errorf("expected both block_sender and block_domain buttons; sender=%v domain=%v", sawSender, sawDomain)
	}
}

func TestFormatMailCard_SkippedHintsRendered(t *testing.T) {
	mail := sampleMail()
	skipped := []string{
		"big.zip (attachment too large, skipped at SMTP stage)",
		"report.pdf (exceeds platform file limit)",
	}
	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"}, skipped, "en", "", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m := mustUnmarshalCard(t, out)
	md := strings.Join(markdownContents(t, m), "\n")
	for _, want := range skipped {
		if !strings.Contains(md, want) {
			t.Errorf("skipped hint %q not rendered; got:\n%s", want, md)
		}
	}
	if !strings.Contains(md, "Skipped") {
		t.Errorf("skipped section heading missing; got:\n%s", md)
	}
}

func TestFormatMailCard_UntrustedSubjectDoesNotBreakStructure(t *testing.T) {
	// A subject full of JSON metacharacters must remain a data value.
	evil := `"}],"evil":1,"x":["`
	mail := sampleMail()
	mail.Subject = evil
	mail.From = `"<script>"@evil}.com`

	out, err := FormatMailCard(mail, []string{`"}]injection`}, []string{`{"skip":true}`}, "en", "", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The card must still be structurally valid JSON.
	m := mustUnmarshalCard(t, out)
	// And the injected key must NOT have become a real top-level field.
	if _, leaked := m["evil"]; leaked {
		t.Errorf("untrusted subject leaked into card structure as a real key")
	}
	// The evil subject must survive intact as the (data value) title.
	if got := headerTitle(t, m); got != evil {
		t.Errorf("title = %q, want the exact untrusted subject %q", got, evil)
	}
}

func TestFormatMailCard_TimeByLanguage(t *testing.T) {
	dt := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	mail := sampleMail()
	mail.DateTime = &dt

	zhOut, err := FormatMailCard(mail, nil, nil, "zh", "", 30000)
	if err != nil {
		t.Fatalf("zh: unexpected error: %v", err)
	}
	if !strings.Contains(strings.Join(markdownContents(t, mustUnmarshalCard(t, zhOut)), "\n"), "2024-06-15 20:00:00 +08:00") {
		t.Errorf("zh card missing UTC+8 time")
	}

	enOut, err := FormatMailCard(mail, nil, nil, "en", "", 30000)
	if err != nil {
		t.Fatalf("en: unexpected error: %v", err)
	}
	if !strings.Contains(strings.Join(markdownContents(t, mustUnmarshalCard(t, enOut)), "\n"), "2024-06-15 12:00:00 +00:00") {
		t.Errorf("en card missing UTC+0 time")
	}
}

func TestFormatMailCard_LocalizedLabels(t *testing.T) {
	mail := sampleMail()

	zhOut, _ := FormatMailCard(mail, nil, nil, "zh", "", 30000)
	if !strings.Contains(zhOut, "发件人") || !strings.Contains(zhOut, "屏蔽发件人") {
		t.Errorf("zh labels missing in card")
	}
	enOut, _ := FormatMailCard(mail, nil, nil, "en", "", 30000)
	if !strings.Contains(enOut, "From") || !strings.Contains(enOut, "Block sender") {
		t.Errorf("en labels missing in card")
	}
}

func TestSafeHTTPURL(t *testing.T) {
	tests := []struct {
		raw    string
		wantOK bool
	}{
		{"http://example.com", true},
		{"https://example.com/mail/uuid?a=b#c", true},
		{"HTTPS://EXAMPLE.COM", true},
		{"  https://example.com  ", true},
		{"javascript:alert(1)", false},
		{"data:text/html,x", false},
		{"mailto:a@b.com", false},
		{"//example.com", false},
		{"ftp://example.com", false},
		{"file:///etc/passwd", false},
		{"example.com", false},
		{"", false},
		{"   ", false},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, ok := safeHTTPURL(tt.raw)
			if ok != tt.wantOK {
				t.Errorf("safeHTTPURL(%q) ok = %v, want %v", tt.raw, ok, tt.wantOK)
			}
			if !ok && got != "" {
				t.Errorf("safeHTTPURL(%q) returned non-empty url %q when not ok", tt.raw, got)
			}
		})
	}
}

func TestSanitizeHTMLPreview(t *testing.T) {
	tests := []struct {
		name    string
		html    string
		wantHas []string
		wantNot []string
	}{
		{
			name:    "strips tags and images",
			html:    `<h1>Heading</h1><p>Hello <img src="x.png"> <b>World</b></p>`,
			wantHas: []string{"Heading", "Hello", "World"},
			wantNot: []string{"<", ">", "x.png", "img"},
		},
		{
			name:    "drops script content",
			html:    `<p>Safe</p><script>alert('xss')</script>`,
			wantHas: []string{"Safe"},
			wantNot: []string{"alert", "script"},
		},
		{
			name:    "decodes entities",
			html:    `<p>A &amp; B &lt;tag&gt;</p>`,
			wantHas: []string{"A & B <tag>"},
			wantNot: []string{"&amp;", "&lt;"},
		},
		{
			name:    "removes markdown image and empty link and heading",
			html:    "# Head\n![alt](http://img)\n[](http://empty)\ntext",
			wantHas: []string{"text"},
			wantNot: []string{"![", "](http://img)", "# Head", "http://empty"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeHTMLPreview(tt.html)
			for _, w := range tt.wantHas {
				if !strings.Contains(got, w) {
					t.Errorf("sanitized %q missing %q", got, w)
				}
			}
			for _, w := range tt.wantNot {
				if strings.Contains(got, w) {
					t.Errorf("sanitized %q should not contain %q", got, w)
				}
			}
		})
	}
}

func TestTruncateRunes(t *testing.T) {
	tests := []struct {
		s    string
		max  int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello", 3, "hel"},
		{"测试文本", 2, "测试"},
		{"测试", 0, ""},
		{"", 5, ""},
		{"abc", -1, ""},
	}
	for _, tt := range tests {
		got := truncateRunes(tt.s, tt.max)
		if got != tt.want {
			t.Errorf("truncateRunes(%q,%d) = %q, want %q", tt.s, tt.max, got, tt.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("truncateRunes(%q,%d) produced invalid UTF-8", tt.s, tt.max)
		}
	}
}

// TestSenderTargets covers the single, Unicode-aware sender extractor shared by
// the card block buttons and the delivery-time block filter (P2-1). ASCII and
// mixed-case inputs keep their existing behavior, and IDN inputs — both the
// "Display Name <addr>" and bare forms — survive to normalization and come back
// punycode-normalized and lowercased, matching normalize.Email/normalize.Domain.
func TestSenderTargets(t *testing.T) {
	// IDN expectations are computed via normalize so the test tracks the real
	// canonical form rather than a hand-transcribed punycode string.
	idnAddr, err := normalize.Email("alice@例子.公司")
	if err != nil {
		t.Fatalf("normalize.Email(IDN): %v", err)
	}
	idnDomain, err := normalize.Domain("例子.公司")
	if err != nil {
		t.Fatalf("normalize.Domain(IDN): %v", err)
	}
	// Guard the test's own premise: the IDN input must actually change under
	// normalization, otherwise it would not exercise the Unicode path.
	if idnDomain == "例子.公司" {
		t.Fatalf("test setup: IDN domain did not change under normalization")
	}

	tests := []struct {
		name       string
		from       string
		wantAddr   string
		wantDomain string
	}{
		{"ascii display name", "Alice <alice@example.com>", "alice@example.com", "example.com"},
		{"ascii bare", "bob@sub.example.org", "bob@sub.example.org", "sub.example.org"},
		{"ascii mixed case", "NoName <UPPER@EXAMPLE.COM>", "upper@example.com", "example.com"},
		{"mixed case with display", "Alice <ALICE@Example.COM>", "alice@example.com", "example.com"},
		{"idn display name", "名字 <alice@例子.公司>", idnAddr, idnDomain},
		{"idn bare", "alice@例子.公司", idnAddr, idnDomain},
		{"no address", "no address here", "", ""},
		{"empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr, domain := senderTargets(tt.from)
			if addr != tt.wantAddr || domain != tt.wantDomain {
				t.Errorf("senderTargets(%q) = (%q,%q), want (%q,%q)", tt.from, addr, domain, tt.wantAddr, tt.wantDomain)
			}
		})
	}
}

// TestFormatMailCard_IDNSenderBlockButtons proves the card's block-sender /
// block-domain buttons carry the punycode-normalized targets for an IDN sender
// (P2-1): the ASCII regex used to miss these entirely, so no button appeared.
func TestFormatMailCard_IDNSenderBlockButtons(t *testing.T) {
	wantAddr, err := normalize.Email("alice@例子.公司")
	if err != nil {
		t.Fatalf("normalize.Email: %v", err)
	}
	wantDomain, err := normalize.Domain("例子.公司")
	if err != nil {
		t.Fatalf("normalize.Domain: %v", err)
	}

	mail := sampleMail()
	mail.From = "名字 <alice@例子.公司>"

	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"}, nil, "en", "", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	values := buttonBehaviorValues(t, mustUnmarshalCard(t, out))
	sawSender, sawDomain := false, false
	for _, v := range values {
		switch v["action"] {
		case actionBlockSender:
			sawSender = true
			if target, _ := v["target"].(string); target != wantAddr {
				t.Errorf("block_sender target = %q, want normalized %q", target, wantAddr)
			}
		case actionBlockDomain:
			sawDomain = true
			if target, _ := v["target"].(string); target != wantDomain {
				t.Errorf("block_domain target = %q, want normalized %q", target, wantDomain)
			}
		}
	}
	if !sawSender || !sawDomain {
		t.Errorf("expected both block buttons for an IDN sender; sender=%v domain=%v", sawSender, sawDomain)
	}
}

// TestFormatMailCard_Property is a lightweight property check (stdlib
// testing/quick): for arbitrary inputs, FormatMailCard must never panic and must
// either return an error (the degradation trigger) or valid, size-bounded,
// UTF-8 JSON.
func TestFormatMailCard_Property(t *testing.T) {
	f := func(subject, from, htmlBody string, nRecv uint8, maxBytes uint16) bool {
		n := int(nRecv % 6)
		recv := make([]string, n)
		for i := range recv {
			recv[i] = fmt.Sprintf("r%d@example.com", i)
		}
		mail := &smtp.ParsedMail{Subject: subject, From: from, HTML: htmlBody}

		out, err := FormatMailCard(mail, recv, nil, "en", "", int(maxBytes))
		if err != nil {
			return true // an error is an acceptable (degradation) outcome.
		}
		var m map[string]any
		if json.Unmarshal([]byte(out), &m) != nil {
			return false
		}
		limit := int(maxBytes)
		if limit <= 0 {
			limit = cardDefaultMaxBytes
		}
		if len(out) > limit {
			return false
		}
		return utf8.ValidString(out)
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 400}); err != nil {
		t.Error(err)
	}
}

// ===========================================================================
// Task 18.5 — additional high-risk coverage.
//
// The tests above already cover the happy-path valid-JSON round trip, a single
// 3-byte (Chinese) rune-truncation size, generous-ceiling degradation, the
// common malicious-URL schemes, the block-button "only target" value, and the
// en skipped-hints rendering. The tests below fill the remaining high-risk gaps
// the task calls out explicitly and that the existing suite does NOT exercise:
//
//   - 4.4  untrusted fields containing backslashes / control chars / emoji
//          survive as escaped DATA and never break structure.
//   - 4.5  rune truncation on 4-byte emoji AROUND the cap boundary, and a
//          multibyte body preview that stays rune-safe after degradation.
//   - 4.6  the documented degrade SIGNAL (errCardTooLarge sentinel + empty
//          string), not merely "some error".
//   - 4.7  vbscript: and whitespace/control-obfuscated schemes are dropped,
//          both directly (safeHTTPURL) and via FormatMailCard's viewURL.
//   - 17.2 no user-identifier key appears ANYWHERE in the card (recursive scan).
//   - 5.5  both skipped categories surface, as distinct ordered bullets, under
//          the localized (zh) heading.
// ===========================================================================

// walkJSONKeys recursively visits every object key in a decoded JSON value and
// fails the test if any key matches a forbidden user-identifier name. This is a
// stronger guarantee than a substring scan: it proves no nested object anywhere
// in the card carries a user identifier (requirement 17.2).
func walkJSONKeys(t *testing.T, v any, forbidden map[string]struct{}, path string) {
	t.Helper()
	switch tv := v.(type) {
	case map[string]any:
		for k, child := range tv {
			if _, bad := forbidden[strings.ToLower(k)]; bad {
				t.Errorf("forbidden user-identifier key %q found at %s", k, path)
			}
			walkJSONKeys(t, child, forbidden, path+"."+k)
		}
	case []any:
		for i, child := range tv {
			walkJSONKeys(t, child, forbidden, fmt.Sprintf("%s[%d]", path, i))
		}
	}
}

// assertCleanRunePrefix asserts that got is a valid-UTF-8, rune-boundary prefix
// of original (no rune was split), the core guarantee of requirement 4.5.
func assertCleanRunePrefix(t *testing.T, original, got string) {
	t.Helper()
	if !utf8.ValidString(got) {
		t.Fatalf("truncated value is not valid UTF-8: %q", got)
	}
	if !strings.HasPrefix(original, got) {
		t.Fatalf("truncated value %q is not a rune-boundary prefix of %q", got, original)
	}
}

// TestFormatMailCard_UntrustedControlAndEmojiAreEscapedData proves requirement
// 4.4: untrusted fields packed with quotes, backslashes, control characters
// (NUL/ESC/DEL/newline/tab), HTML-sensitive chars, a JSON-injection payload, and
// emoji are emitted as escaped DATA values by json.Marshal. The card stays
// structurally valid (Card 2.0 shape) and the subject round-trips EXACTLY as the
// title — it can never break out of its string to alter structure.
func TestFormatMailCard_UntrustedControlAndEmojiAreEscapedData(t *testing.T) {
	// Contains a JSON-injection payload plus control chars, backslash, quotes,
	// HTML-sensitive chars, emoji and multibyte text — all within the meta cap
	// so we can assert an exact round trip.
	subject := "hi\",\"evil\":1,\"x\":[\"\n\td\\e<f>g&h\x00\x1b\x7f 😀🚀 测试"
	mail := sampleMail()
	mail.Subject = subject
	mail.From = "\"weird\\name\"\n<eve@example.com>"

	out, err := FormatMailCard(mail,
		[]string{"quote\"user@example.com", "emoji😀@example.com"},
		[]string{"attach\t\"1\".zip skipped", "b\\a\x1bd.bin"},
		"en", "", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("card is not valid UTF-8")
	}

	// Structurally valid JSON with the expected Card 2.0 shape.
	m := mustUnmarshalCard(t, out)
	if m["schema"] != "2.0" {
		t.Errorf("schema = %v, want 2.0", m["schema"])
	}
	if _, ok := m["header"].(map[string]any); !ok {
		t.Errorf("card missing header object; got %T", m["header"])
	}
	if len(cardElements(t, m)) == 0 {
		t.Errorf("card body.elements is empty")
	}

	// The untrusted subject round-trips EXACTLY as the (data value) title —
	// proof json.Marshal escaped it rather than letting it change structure.
	if got := headerTitle(t, m); got != subject {
		t.Errorf("title = %q, want exact untrusted subject %q", got, subject)
	}

	// The JSON-injection payload must NOT have become real structural keys.
	for _, bad := range []string{"evil", "x"} {
		if _, leaked := m[bad]; leaked {
			t.Errorf("untrusted content leaked structural key %q into the card", bad)
		}
	}
}

// TestFormatMailCard_RuneTruncationEmojiAroundCap proves requirement 4.5 for
// 4-byte emoji at and around the per-field rune cap: the title is truncated on
// rune boundaries (valid UTF-8, clean prefix, every rune intact) and is never
// cut mid-multibyte.
func TestFormatMailCard_RuneTruncationEmojiAroundCap(t *testing.T) {
	const cap = maxMetaFieldRunes
	for _, n := range []int{cap - 1, cap, cap + 1, cap * 3} {
		emoji := strings.Repeat("😀", n)
		mail := sampleMail()
		mail.Subject = emoji

		out, err := FormatMailCard(mail, nil, nil, "en", "", 30000)
		if err != nil {
			t.Fatalf("n=%d: unexpected error: %v", n, err)
		}
		if !utf8.ValidString(out) {
			t.Fatalf("n=%d: card not valid UTF-8", n)
		}
		title := headerTitle(t, mustUnmarshalCard(t, out))

		want := n
		if want > cap {
			want = cap
		}
		if got := utf8.RuneCountInString(title); got != want {
			t.Errorf("n=%d: title rune count = %d, want %d", n, got, want)
		}
		assertCleanRunePrefix(t, emoji, title)
		for _, r := range title {
			if r != '😀' {
				t.Errorf("n=%d: unexpected rune %q in truncated title (cut mid-rune?)", n, r)
				break
			}
		}
	}
}

// TestFormatMailCard_MultibyteBodyDegradesRuneSafe proves that when the body
// preview must be shrunk to fit maxCardBytes (requirement 4.6), the truncation
// is rune-safe for multibyte content (requirement 4.5): the resulting card is
// valid UTF-8 and carries the truncation hint, with no character split.
func TestFormatMailCard_MultibyteBodyDegradesRuneSafe(t *testing.T) {
	mail := sampleMail()
	mail.HTML = "<p>" + strings.Repeat("测", 8000) + "</p>"

	const limit = 4000
	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"}, nil, "zh", "", limit)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out) > limit {
		t.Errorf("card size %d exceeds limit %d", len(out), limit)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("degraded card body was cut mid-rune (invalid UTF-8)")
	}
	m := mustUnmarshalCard(t, out)
	for _, md := range markdownContents(t, m) {
		if !utf8.ValidString(md) {
			t.Errorf("markdown element not valid UTF-8 after degradation")
		}
	}
	if !strings.Contains(strings.Join(markdownContents(t, m), "\n"), "内容已截断") {
		t.Errorf("expected zh truncation hint after degradation")
	}
}

// TestFormatMailCard_DegradeSignalIsSentinel proves requirement 4.6's degrade
// CONTRACT precisely: when the card cannot be reduced to fit, FormatMailCard
// returns the documented errCardTooLarge sentinel (so HandleMail falls back to
// plain text) and an empty card string — not a partial/invalid card.
func TestFormatMailCard_DegradeSignalIsSentinel(t *testing.T) {
	mail := sampleMail()
	mail.HTML = "<p>" + strings.Repeat("word ", 5000) + "</p>"

	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"}, nil, "en", "", 40)
	if err == nil {
		t.Fatalf("expected error when card cannot fit within maxCardBytes")
	}
	if !errors.Is(err, errCardTooLarge) {
		t.Errorf("error = %v, want errors.Is(err, errCardTooLarge)", err)
	}
	if out != "" {
		t.Errorf("expected empty card string on degrade, got %q", out)
	}

	// A nil mail is a distinct (non-sentinel) error but must still be non-nil.
	if _, err := FormatMailCard(nil, nil, nil, "en", "", 30000); err == nil {
		t.Errorf("expected error for nil mail")
	}
}

// TestSafeHTTPURL_ObfuscatedAndUncommonSchemes extends the URL allow-list test
// with the vectors the task calls out that the existing TestSafeHTTPURL misses:
// vbscript:, control-character-obfuscated schemes (embedded tab/newline/CR/NUL),
// backslash tricks, opaque https (no host) and scheme-relative forms. Only real
// http/https with a host may survive (requirement 4.7).
func TestSafeHTTPURL_ObfuscatedAndUncommonSchemes(t *testing.T) {
	reject := []string{
		"vbscript:msgbox(1)",
		"VBScript:msgbox(1)",
		"java\tscript:alert(1)",            // embedded tab (control char)
		"java\nscript:alert(1)",            // embedded newline
		"jav\rascript:alert(1)",            // embedded carriage return
		"\x00https://evil.example",         // leading NUL byte
		"https://ok.example\njavascript:x", // smuggled newline in an otherwise-ok URL
		"https:evil.example",               // opaque, no host
		"https://",                         // scheme only, no host
		"http:\\\\evil.example",            // backslashes, no host
		"\\\\evil.example\\share",          // UNC-style, no scheme
		"  vbscript:x  ",                   // trims down to vbscript
		"\x01\x02http://evil.example",      // leading control bytes
	}
	for _, u := range reject {
		if got, ok := safeHTTPURL(u); ok {
			t.Errorf("safeHTTPURL(%q) admitted %q, want rejected", u, got)
		}
	}
	for _, u := range []string{"http://ok.example", "https://ok.example/p?q=1"} {
		if _, ok := safeHTTPURL(u); !ok {
			t.Errorf("safeHTTPURL(%q) rejected, want admitted", u)
		}
	}
}

// TestFormatMailCard_ObfuscatedURLNotActionable proves requirement 4.7 end to
// end: obfuscated / non-http(s) viewURLs never become an actionable open_url
// button, and the card remains valid JSON regardless.
func TestFormatMailCard_ObfuscatedURLNotActionable(t *testing.T) {
	for _, u := range []string{
		"vbscript:msgbox(1)",
		"java\tscript:alert(1)",
		"\x00https://evil.example",
		"http://good.example\njavascript:x",
		"https:evil.example",
		"  javascript:alert(1)  ",
	} {
		mail := sampleMail()
		out, err := FormatMailCard(mail, nil, nil, "en", u, 30000)
		if err != nil {
			t.Fatalf("url %q: unexpected error: %v", u, err)
		}
		mustUnmarshalCard(t, out) // must stay valid JSON
		if strings.Contains(out, "open_url") {
			t.Errorf("obfuscated url %q produced an open_url button", u)
		}
	}
}

// TestFormatMailCard_NoUserIdentifierKeyAnywhere proves requirement 17.2 with a
// structural (not substring) guarantee: NO object anywhere in the serialized
// card — button values, behaviors, elements, header — carries a user-identifier
// key. Callback values may carry only the action + target.
func TestFormatMailCard_NoUserIdentifierKeyAnywhere(t *testing.T) {
	mail := sampleMail()
	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"},
		[]string{"x.zip skipped"}, "en", "https://view.example.com/x", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m := mustUnmarshalCard(t, out)
	forbidden := map[string]struct{}{
		"open_id": {}, "openid": {}, "user_id": {}, "userid": {},
		"uid": {}, "operator": {}, "sender_id": {}, "chat_id": {},
		"union_id": {},
	}
	walkJSONKeys(t, m, forbidden, "$")
}

// TestFormatMailCard_SkippedTwoCategoriesLocalized proves requirement 5.5: BOTH
// skipped categories — (1) attachments skipped at SMTP ingest and (2) files
// skipped by the delivery-plan platform-limit precheck — surface in the card as
// distinct, ordered bullets under the localized (zh) heading.
func TestFormatMailCard_SkippedTwoCategoriesLocalized(t *testing.T) {
	smtpStage := "big.zip（附件过大，SMTP 阶段跳过）"
	platformStage := "report.pdf（超过平台文件大小限制）"
	mail := sampleMail()

	out, err := FormatMailCard(mail, []string{"bob@mydomain.com"},
		[]string{smtpStage, platformStage}, "zh", "", 30000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	md := strings.Join(markdownContents(t, mustUnmarshalCard(t, out)), "\n")

	if !strings.Contains(md, "已跳过") {
		t.Errorf("missing localized skipped heading; got:\n%s", md)
	}
	// Each category appears as its own bullet item.
	if !strings.Contains(md, "- "+smtpStage) {
		t.Errorf("SMTP-stage skipped hint missing as a bullet; got:\n%s", md)
	}
	if !strings.Contains(md, "- "+platformStage) {
		t.Errorf("platform-stage skipped hint missing as a bullet; got:\n%s", md)
	}
	// Order is preserved: SMTP-stage before platform-stage.
	if strings.Index(md, smtpStage) > strings.Index(md, platformStage) {
		t.Errorf("skipped categories rendered out of order; got:\n%s", md)
	}
}
