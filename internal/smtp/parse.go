package smtp

import (
	"fmt"
	"io"
	"log"
	"mime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // Register extended charset decoders (gb2312, gbk, big5, ...).
	gomail "github.com/emersion/go-message/mail"
	"golang.org/x/text/encoding/ianaindex"
)

// maxParts bounds how many MIME parts ParseMail will walk. It protects against
// malformed or maliciously nested messages that could otherwise loop or consume
// unbounded work (requirement 1.7).
const maxParts = 100

// Skip reasons recorded in SkippedAttachment.Reason. They describe why an
// attachment was excluded from delivery so the pipeline can surface a
// user-facing hint without ever forwarding truncated content (requirement 1.9).
const (
	// SkipReasonTooLarge marks a single attachment whose size exceeds the
	// configured per-attachment byte limit.
	SkipReasonTooLarge = "attachment-too-large"
	// SkipReasonTooMany marks an attachment dropped because the message already
	// carries the maximum number of attachments.
	SkipReasonTooMany = "too-many-attachments"
)

// Envelope is the SMTP-level routing information captured from the MAIL FROM
// and RCPT TO commands. It is authoritative for delivery routing; the MIME
// To/Cc headers are display-only and must never drive routing (requirement
// 1.2/1.3).
type Envelope struct {
	// MailFrom is the reverse-path from the MAIL FROM command.
	MailFrom string
	// Rcpts is the complete forward-path list from every RCPT TO command,
	// preserving order and including addresses hidden from the MIME headers
	// (Bcc). Routing groups by these recipients (requirement 1.2).
	Rcpts []string
}

// Attachment is a decoded, in-memory attachment that passed the size and count
// limits and is eligible for delivery.
type Attachment struct {
	Filename    string
	ContentType string
	Content     []byte
}

// SkippedAttachment records metadata for an attachment that was detected but
// deliberately excluded (over the per-attachment size limit or over the
// attachment-count limit). Its content is never retained or truncated
// (requirement 1.9); only the filename and reason are kept so the delivery
// card can note what was dropped.
type SkippedAttachment struct {
	Filename string
	Reason   string
}

// ParsedMail is the result of parsing a MIME message together with the SMTP
// envelope and the list of skipped attachments. The smtp package hands this to
// the delivery pipeline and depends on no Lark types (requirement 1.11).
type ParsedMail struct {
	From     string
	To       string
	Subject  string
	Date     string     // date.String() on success, else the raw Date header.
	RawDate  string     // always the raw Date header string.
	DateTime *time.Time // parsed Date header; nil on failure or absence.
	Text     string
	HTML     string

	Attachments []Attachment
	Envelope    Envelope
	Skipped     []SkippedAttachment
}

// MailHandler is invoked with a fully parsed message once DATA completes
// successfully. The io layer supplies the concrete handler; task 10 may adapt
// the signature, so for now it is a plain consumer.
type MailHandler func(mail *ParsedMail)

// lastMailErrorLog rate-limits parse-error logging so a burst of malformed
// messages cannot spin the CPU on log syscalls.
var lastMailErrorLog atomic.Int64

func logMailError(format string, args ...interface{}) {
	now := time.Now().Unix()
	last := lastMailErrorLog.Load()
	if now-last < 5 { // at most once per 5 seconds.
		return
	}
	if lastMailErrorLog.CompareAndSwap(last, now) {
		log.Printf(format, args...)
	}
}

// mimeDecoder decodes RFC 2047 encoded-words in header values, delegating
// non-UTF-8 charsets to golang.org/x/text via ianaindex (requirement 1.6).
var mimeDecoder = &mime.WordDecoder{
	CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
		enc, err := ianaindex.MIME.Encoding(charset)
		if err != nil {
			return input, nil // Unknown charset: fall back to raw bytes.
		}
		if enc == nil {
			return input, nil // UTF-8: no transform needed.
		}
		return enc.NewDecoder().Reader(input), nil
	},
}

// decodeRFC2047 decodes RFC 2047 encoded-words, returning the input unchanged
// if decoding fails.
func decodeRFC2047(s string) string {
	decoded, err := mimeDecoder.DecodeHeader(s)
	if err != nil {
		return s
	}
	return decoded
}

// formatAddress renders a parsed address for display without re-encoding a
// non-ASCII display name back to RFC 2047 (which Address.String would do),
// preserving decoded UTF-8 names as-is.
func formatAddress(addr *gomail.Address) string {
	if addr.Name != "" {
		return addr.Name + " <" + addr.Address + ">"
	}
	return addr.Address
}

// ParseMail parses a MIME message from r and returns the display fields,
// bodies, and attachments. It enforces the per-attachment size limit
// (maxAttachmentBytes) and the attachment-count limit (maxAttachments):
// over-limit attachments are recorded in Skipped and excluded from Attachments,
// never truncated (requirement 1.9). A non-positive limit disables that
// particular check, which keeps the function convenient for isolated testing
// (requirement 15.2). ParseMail is standalone (no SMTP server needed) so MIME
// parsing can be unit tested directly.
func ParseMail(r io.Reader, maxAttachmentBytes int64, maxAttachments int) (*ParsedMail, error) {
	// CreateReader returns a usable reader together with an IsUnknownCharset
	// error when a charset cannot be decoded; treat that as non-fatal and parse
	// what we can (requirement 1.6/1.7) rather than dropping the whole message.
	mr, err := gomail.CreateReader(r)
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, fmt.Errorf("create mail reader: %w", err)
	}
	defer mr.Close()

	parsed := &ParsedMail{}
	header := mr.Header

	if fromList, err := header.AddressList("From"); err == nil && len(fromList) > 0 {
		parsed.From = formatAddress(fromList[0])
	} else {
		parsed.From = decodeRFC2047(header.Get("From"))
	}

	if toList, err := header.AddressList("To"); err == nil && len(toList) > 0 {
		parsed.To = formatAddress(toList[0])
	} else {
		parsed.To = decodeRFC2047(header.Get("To"))
	}

	if subject, err := header.Subject(); err == nil {
		parsed.Subject = subject
	} else {
		parsed.Subject = decodeRFC2047(header.Get("Subject"))
	}

	parsed.RawDate = header.Get("Date")
	if date, err := header.Date(); err == nil {
		if !date.IsZero() {
			d := date
			parsed.Date = d.String()
			parsed.DateTime = &d
		}
	} else {
		parsed.Date = header.Get("Date")
	}

	for i := 0; i < maxParts; i++ {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		// An unknown-charset error still yields a usable part (raw bytes), so
		// process it; only a genuine read error aborts the walk.
		if err != nil && !message.IsUnknownCharset(err) {
			// go-message's error can echo the sender's own bytes (a malformed
			// header line comes back verbatim, CRLF included), so this line and
			// the two body-read lines below carry it whole in one err=%q field:
			// nothing in it can end the line or forge a field (Finding F-154).
			logMailError("smtp: error reading mail part err=%q", err.Error())
			break
		}

		switch h := part.Header.(type) {
		case *gomail.InlineHeader:
			contentType := h.Get("Content-Type")
			body, err := io.ReadAll(part.Body)
			if err != nil {
				logMailError("smtp: error reading inline part err=%q", err.Error())
				continue
			}
			if strings.HasPrefix(contentType, "text/html") {
				parsed.HTML = string(body)
			} else {
				parsed.Text = string(body)
			}
		case *gomail.AttachmentHeader:
			filename, _ := h.Filename()
			contentType := h.Get("Content-Type")
			body, err := io.ReadAll(part.Body)
			if err != nil {
				logMailError("smtp: error reading attachment err=%q", err.Error())
				continue
			}
			// Per-attachment size limit: skip (record metadata) rather than
			// truncate or forward oversized content (requirement 1.9).
			if maxAttachmentBytes > 0 && int64(len(body)) > maxAttachmentBytes {
				parsed.Skipped = append(parsed.Skipped, SkippedAttachment{
					Filename: filename,
					Reason:   SkipReasonTooLarge,
				})
				continue
			}
			// Attachment-count limit: once the cap is reached, remaining
			// attachments are skipped as too-many.
			if maxAttachments > 0 && len(parsed.Attachments) >= maxAttachments {
				parsed.Skipped = append(parsed.Skipped, SkippedAttachment{
					Filename: filename,
					Reason:   SkipReasonTooMany,
				})
				continue
			}
			parsed.Attachments = append(parsed.Attachments, Attachment{
				Filename:    filename,
				ContentType: contentType,
				Content:     body,
			})
		}
	}

	return parsed, nil
}
