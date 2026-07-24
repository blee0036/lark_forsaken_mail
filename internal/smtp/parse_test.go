package smtp

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
	"time"

	gomail "github.com/emersion/go-message/mail"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// buildMultipart builds a valid multipart/mixed message with a single text body
// and the given attachments, using go-message's own writer so the fixture is
// guaranteed well-formed. Attachment i is named "att<i>".
func buildMultipart(t *testing.T, from, subject, body string, attachments [][]byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	var h gomail.Header
	h.SetSubject(subject)
	h.SetDate(time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC))
	h.SetAddressList("From", []*gomail.Address{{Address: from}})

	mw, err := gomail.CreateWriter(&buf, h)
	if err != nil {
		t.Fatalf("CreateWriter: %v", err)
	}

	var ih gomail.InlineHeader
	ih.Set("Content-Type", "text/plain")
	tw, err := mw.CreateSingleInline(ih)
	if err != nil {
		t.Fatalf("CreateSingleInline: %v", err)
	}
	if _, err := io.WriteString(tw, body); err != nil {
		t.Fatalf("write body: %v", err)
	}
	tw.Close()

	for i, content := range attachments {
		var ah gomail.AttachmentHeader
		ah.Set("Content-Type", "application/octet-stream")
		ah.SetFilename(fmt.Sprintf("att%d", i))
		aw, err := mw.CreateAttachment(ah)
		if err != nil {
			t.Fatalf("CreateAttachment: %v", err)
		}
		if _, err := aw.Write(content); err != nil {
			t.Fatalf("write attachment: %v", err)
		}
		aw.Close()
	}
	mw.Close()
	return buf.Bytes()
}

func TestParseMailMultipartBodiesAndAttachment(t *testing.T) {
	msg := buildMultipart(t, "sender@example.com", "Greetings", "hello plain", [][]byte{[]byte("filedata")})

	parsed, err := ParseMail(bytes.NewReader(msg), 1<<20, 20)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if !strings.Contains(parsed.From, "sender@example.com") {
		t.Errorf("From = %q, want it to contain sender@example.com", parsed.From)
	}
	if parsed.Subject != "Greetings" {
		t.Errorf("Subject = %q, want %q", parsed.Subject, "Greetings")
	}
	if parsed.Text != "hello plain" {
		t.Errorf("Text = %q, want %q", parsed.Text, "hello plain")
	}
	if len(parsed.Attachments) != 1 {
		t.Fatalf("len(Attachments) = %d, want 1", len(parsed.Attachments))
	}
	if got := string(parsed.Attachments[0].Content); got != "filedata" {
		t.Errorf("attachment content = %q, want %q", got, "filedata")
	}
	if parsed.Attachments[0].Filename != "att0" {
		t.Errorf("attachment filename = %q, want att0", parsed.Attachments[0].Filename)
	}
	if len(parsed.Skipped) != 0 {
		t.Errorf("Skipped = %v, want empty", parsed.Skipped)
	}
	if parsed.DateTime == nil {
		t.Error("DateTime = nil, want parsed date")
	}
}

func TestParseMailHTMLBody(t *testing.T) {
	var buf bytes.Buffer
	var h gomail.Header
	h.SetSubject("html")
	h.SetAddressList("From", []*gomail.Address{{Address: "a@b.com"}})
	mw, err := gomail.CreateWriter(&buf, h)
	if err != nil {
		t.Fatalf("CreateWriter: %v", err)
	}
	var ih gomail.InlineHeader
	ih.Set("Content-Type", "text/html")
	w, err := mw.CreateSingleInline(ih)
	if err != nil {
		t.Fatalf("CreateSingleInline: %v", err)
	}
	io.WriteString(w, "<p>hi</p>")
	w.Close()
	mw.Close()

	parsed, err := ParseMail(bytes.NewReader(buf.Bytes()), 1<<20, 20)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if parsed.HTML != "<p>hi</p>" {
		t.Errorf("HTML = %q, want %q", parsed.HTML, "<p>hi</p>")
	}
}

func TestParseMailRFC2047Header(t *testing.T) {
	// "Café" encoded as a UTF-8 RFC 2047 Q-word in the Subject.
	raw := "From: a@b.com\r\n" +
		"To: r@example.com\r\n" +
		"Subject: =?UTF-8?Q?Caf=C3=A9?=\r\n" +
		"Date: Mon, 01 Jan 2024 10:00:00 +0000\r\n" +
		"\r\n" +
		"body\r\n"

	parsed, err := ParseMail(strings.NewReader(raw), 1<<20, 20)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if parsed.Subject != "Café" {
		t.Errorf("Subject = %q, want %q", parsed.Subject, "Café")
	}
}

func TestParseMailNonUTF8CharsetHeader(t *testing.T) {
	// A GBK-encoded RFC 2047 B-word in the Subject must decode to UTF-8.
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("你好"))
	if err != nil {
		t.Fatalf("encode gbk: %v", err)
	}
	word := "=?gbk?B?" + base64.StdEncoding.EncodeToString(gbk) + "?="
	raw := "From: a@b.com\r\nSubject: " + word + "\r\n\r\nbody\r\n"

	parsed, err := ParseMail(strings.NewReader(raw), 1<<20, 20)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if parsed.Subject != "你好" {
		t.Errorf("Subject = %q, want %q", parsed.Subject, "你好")
	}
}

func TestParseMailNonUTF8CharsetBody(t *testing.T) {
	// A text/plain part declared as charset=gbk must be decoded to UTF-8 when
	// its body is read (requirement 1.6).
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("你好世界"))
	if err != nil {
		t.Fatalf("encode gbk: %v", err)
	}
	var msg bytes.Buffer
	msg.WriteString("From: a@b.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=gbk\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n")
	msg.Write(gbk)
	msg.WriteString("\r\n")

	parsed, err := ParseMail(bytes.NewReader(msg.Bytes()), 1<<20, 20)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if !strings.Contains(parsed.Text, "你好世界") {
		t.Errorf("Text = %q, want it to contain 你好世界", parsed.Text)
	}
}

func TestParseMailMissingHeaders(t *testing.T) {
	// No From/To/Date headers: parsing must succeed with empty display fields
	// and no panic.
	raw := "Subject: only subject\r\n\r\njust a body\r\n"

	parsed, err := ParseMail(strings.NewReader(raw), 1<<20, 20)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if parsed.From != "" {
		t.Errorf("From = %q, want empty", parsed.From)
	}
	if parsed.To != "" {
		t.Errorf("To = %q, want empty", parsed.To)
	}
	if parsed.DateTime != nil {
		t.Errorf("DateTime = %v, want nil", parsed.DateTime)
	}
	if parsed.Subject != "only subject" {
		t.Errorf("Subject = %q, want %q", parsed.Subject, "only subject")
	}
	if !strings.Contains(parsed.Text, "just a body") {
		t.Errorf("Text = %q, want it to contain the body", parsed.Text)
	}
}

func TestParseMailSingleAttachmentOverLimitSkippedNotTruncated(t *testing.T) {
	small := []byte("tiny")
	big := bytes.Repeat([]byte("X"), 200)
	msg := buildMultipart(t, "a@b.com", "s", "body", [][]byte{small, big})

	// Per-attachment limit of 100 bytes: "small" kept, "big" (200 bytes) skipped.
	parsed, err := ParseMail(bytes.NewReader(msg), 100, 20)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if len(parsed.Attachments) != 1 {
		t.Fatalf("len(Attachments) = %d, want 1 (big one skipped)", len(parsed.Attachments))
	}
	if string(parsed.Attachments[0].Content) != "tiny" {
		t.Errorf("kept attachment content = %q, want tiny", parsed.Attachments[0].Content)
	}
	if len(parsed.Skipped) != 1 {
		t.Fatalf("len(Skipped) = %d, want 1", len(parsed.Skipped))
	}
	if parsed.Skipped[0].Reason != SkipReasonTooLarge {
		t.Errorf("Skipped reason = %q, want %q", parsed.Skipped[0].Reason, SkipReasonTooLarge)
	}
	if parsed.Skipped[0].Filename != "att1" {
		t.Errorf("Skipped filename = %q, want att1", parsed.Skipped[0].Filename)
	}
	// Requirement 1.9: the oversized attachment must not appear (even truncated)
	// among the delivered attachments.
	for _, a := range parsed.Attachments {
		if a.Filename == "att1" {
			t.Fatal("oversized attachment leaked into Attachments")
		}
	}
}

func TestParseMailTooManyAttachmentsSkipped(t *testing.T) {
	atts := [][]byte{[]byte("a"), []byte("b"), []byte("c"), []byte("d")}
	msg := buildMultipart(t, "a@b.com", "s", "body", atts)

	// Count limit of 2: first two kept, remaining two skipped as too-many.
	parsed, err := ParseMail(bytes.NewReader(msg), 1<<20, 2)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if len(parsed.Attachments) != 2 {
		t.Fatalf("len(Attachments) = %d, want 2", len(parsed.Attachments))
	}
	if len(parsed.Skipped) != 2 {
		t.Fatalf("len(Skipped) = %d, want 2", len(parsed.Skipped))
	}
	for _, s := range parsed.Skipped {
		if s.Reason != SkipReasonTooMany {
			t.Errorf("Skipped reason = %q, want %q", s.Reason, SkipReasonTooMany)
		}
	}
}

func TestParseMailZeroLimitsDisableChecks(t *testing.T) {
	atts := [][]byte{bytes.Repeat([]byte("X"), 500), bytes.Repeat([]byte("Y"), 500)}
	msg := buildMultipart(t, "a@b.com", "s", "body", atts)

	// Non-positive limits disable the per-attachment and count checks entirely.
	parsed, err := ParseMail(bytes.NewReader(msg), 0, 0)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if len(parsed.Attachments) != 2 {
		t.Fatalf("len(Attachments) = %d, want 2 (no limits)", len(parsed.Attachments))
	}
	if len(parsed.Skipped) != 0 {
		t.Errorf("len(Skipped) = %d, want 0 (no limits)", len(parsed.Skipped))
	}
}

// TestParseMailSkipInvariants is a randomized property test: for arbitrary
// attachment counts/sizes and limits, ParseMail must (1) never keep an
// attachment larger than the size limit, (2) never keep more than the count
// limit, (3) account for every attachment exactly once (kept + skipped), and
// (4) never truncate a kept attachment.
func TestParseMailSkipInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(0xC0FFEE))

	for iter := 0; iter < 200; iter++ {
		n := rng.Intn(8) // 0..7 attachments
		maxCount := rng.Intn(6)
		maxBytes := int64(rng.Intn(48)) // 0..47

		originals := make([][]byte, n)
		for i := range originals {
			size := rng.Intn(64) // 0..63 bytes
			b := make([]byte, size)
			for j := range b {
				b[j] = byte('A' + rng.Intn(26))
			}
			originals[i] = b
		}

		msg := buildMultipart(t, "a@b.com", "s", "body", originals)
		parsed, err := ParseMail(bytes.NewReader(msg), maxBytes, maxCount)
		if err != nil {
			t.Fatalf("iter %d: ParseMail: %v", iter, err)
		}

		// (2) count limit
		if maxCount > 0 && len(parsed.Attachments) > maxCount {
			t.Fatalf("iter %d: kept %d attachments, exceeds maxCount %d", iter, len(parsed.Attachments), maxCount)
		}
		// (3) full accounting
		if len(parsed.Attachments)+len(parsed.Skipped) != n {
			t.Fatalf("iter %d: kept %d + skipped %d != total %d", iter, len(parsed.Attachments), len(parsed.Skipped), n)
		}

		byName := make(map[string][]byte, n)
		for i, o := range originals {
			byName[fmt.Sprintf("att%d", i)] = o
		}
		for _, a := range parsed.Attachments {
			orig, ok := byName[a.Filename]
			if !ok {
				t.Fatalf("iter %d: kept unknown attachment %q", iter, a.Filename)
			}
			// (1) size limit respected
			if maxBytes > 0 && int64(len(a.Content)) > maxBytes {
				t.Fatalf("iter %d: kept attachment %q of %d bytes exceeds maxBytes %d", iter, a.Filename, len(a.Content), maxBytes)
			}
			// (4) not truncated / corrupted
			if !bytes.Equal(a.Content, orig) {
				t.Fatalf("iter %d: kept attachment %q content differs from original (truncation?)", iter, a.Filename)
			}
		}
	}
}

// TestParseMailBoundedSegmentCount verifies the MIME walk is bounded by maxParts
// so a message with a huge number of segments cannot make ParseMail loop or work
// unbounded (requirement 1.7). The limits here are deliberately generous (well
// above the attachment count and size of every part) so the ONLY thing that can
// cap the result is the segment bound itself, not the attachment-count/size
// checks. The walk must terminate and process at most maxParts segments; because
// the message also carries one inline body part, fewer than maxParts attachments
// survive, and strictly fewer than the number supplied.
func TestParseMailBoundedSegmentCount(t *testing.T) {
	const n = maxParts + 30 // more segments than the bound allows to walk.
	atts := make([][]byte, n)
	for i := range atts {
		atts[i] = []byte("x") // tiny so the size limit never trips.
	}
	msg := buildMultipart(t, "a@b.com", "many parts", "body", atts)

	// Generous limits: count limit above n, size limit above every part.
	parsed, err := ParseMail(bytes.NewReader(msg), 1<<20, n+50)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}

	walked := len(parsed.Attachments) + len(parsed.Skipped)
	if walked > maxParts {
		t.Fatalf("walked %d segments, exceeds maxParts %d (walk not bounded)", walked, maxParts)
	}
	if walked >= n {
		t.Fatalf("walked %d segments for %d attachments; the segment bound never engaged", walked, n)
	}
	// Sanity: the bound should let us walk close to maxParts, not stop early for
	// some unrelated reason.
	if walked < maxParts-5 {
		t.Fatalf("walked only %d segments, want close to maxParts %d", walked, maxParts)
	}
	// Nothing was skipped for size/count reasons here; the cap is purely the
	// segment bound, so every surviving attachment is intact (never truncated).
	if len(parsed.Skipped) != 0 {
		t.Errorf("Skipped = %d, want 0 (generous limits; only the segment bound applies)", len(parsed.Skipped))
	}
}
