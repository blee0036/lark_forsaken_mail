package io

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"lark-forsaken-mail/internal/smtp"
)

// Card action identifiers carried in a button's structured callback value. They
// name the operation the channel layer must perform; they intentionally carry
// no user identifier (requirement 7.9 / 17.2 — the operator is derived from the
// event sender, never trusted from the value).
const (
	actionBlockSender = "block_sender"
	actionBlockDomain = "block_domain"
)

// cardDefaultMaxBytes is the fallback whole-card byte ceiling used when the
// caller passes a non-positive maxCardBytes. It mirrors config's
// defaultMaxCardBytes (requirement 10.6).
const cardDefaultMaxBytes = 30000

// Per-field rune caps for untrusted values. Truncation is always performed on
// rune boundaries (requirement 4.5) so the result is valid UTF-8 and never cut
// mid-rune. These are display caps; the whole-card byte ceiling is enforced
// separately by the degradation loop in FormatMailCard.
const (
	maxMetaFieldRunes = 256
	maxReceiverItems  = 20
	maxReceiverRunes  = 256
	maxSkippedItems   = 20
	maxSkippedRunes   = 200
)

// bodyRuneCaps is the descending sequence of body-preview rune budgets tried by
// the degradation loop. A cap of 0 means "drop the preview entirely, keep only
// the truncated hint". If even the smallest card (preview dropped) exceeds
// maxCardBytes, FormatMailCard returns an error so the caller can fall back to a
// plain-text message (requirement 4.5/4.9).
var bodyRuneCaps = []int{3000, 1500, 600, 150, 0}

// errCardTooLarge is returned when the card cannot be reduced to fit within
// maxCardBytes. The caller (task 10.2 HandleMail) treats it as the trigger to
// degrade to SendText (requirement 4.5/4.9).
var errCardTooLarge = errors.New("io: card exceeds max bytes after degradation")

// ---- Card 2.0 JSON structures (built with structs + json.Marshal only) ----
//
// Requirement 4.4 forbids string-templated JSON: every value below is a Go
// struct field, so json.Marshal escapes untrusted content and it can never
// break the card structure. The shape is a minimal, clean Card 2.0 (schema
// "2.0") header + body/elements; the full interactive Card 2.0 contract for
// menus and forms is owned by task 14.3.

type card struct {
	Schema string     `json:"schema"`
	Header cardHeader `json:"header"`
	Body   cardBody   `json:"body"`
}

type cardHeader struct {
	Title    cardText `json:"title"`
	Template string   `json:"template,omitempty"`
}

type cardText struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

type cardBody struct {
	// Elements is heterogeneous (markdown / hr / button); each concrete element
	// type marshals its own fields.
	Elements []any `json:"elements"`
}

type mdElement struct {
	Tag     string `json:"tag"` // always "markdown"
	Content string `json:"content"`
}

type hrElement struct {
	Tag string `json:"tag"` // always "hr"
}

type buttonElement struct {
	Tag       string           `json:"tag"` // always "button"
	Text      cardText         `json:"text"`
	Type      string           `json:"type"` // primary / danger / default
	Behaviors []buttonBehavior `json:"behaviors"`
}

type buttonBehavior struct {
	Type string `json:"type"` // "callback" or "open_url"
	// Value is present only for callback behaviors and carries ONLY the action
	// and target (requirement 7.9 / 6.3) — no open_id or other user identifier.
	Value *blockButtonValue `json:"value,omitempty"`
	// DefaultURL is present only for open_url behaviors and is always a
	// pre-validated http/https URL (requirement 4.7).
	DefaultURL string `json:"default_url,omitempty"`
}

// blockButtonValue is the structured callback payload for a "block" button. It
// deliberately contains only the action name and the normalized target; the
// operator identity is resolved from the event on the server side, so no user
// identifier is ever embedded here (requirement 7.9 / 17.2).
type blockButtonValue struct {
	Action string `json:"action"`
	Target string `json:"target"`
}

// cardLabels holds the localized, controlled label strings used to build a mail
// card. Card labels live here (rather than in internal/i18n) so card.go stays
// self-contained and independently testable; the general i18n package (task 11)
// covers menus/forms/toasts. Only IsZhLang decides the language family.
type cardLabels struct {
	title       string
	from        string
	to          string
	subject     string
	timeLabel   string
	truncated   string
	viewBrowser string
	blockSender string
	blockDomain string
	skipped     string
}

// labelsFor returns the card labels for the user's language (requirement
// 4.10). Chinese-family locales use zh labels; everything else uses en.
func labelsFor(lang string) cardLabels {
	if IsZhLang(lang) {
		return cardLabels{
			title:       "新邮件",
			from:        "发件人",
			to:          "收件人",
			subject:     "主题",
			timeLabel:   "时间",
			truncated:   "内容已截断",
			viewBrowser: "在浏览器查看",
			blockSender: "屏蔽发件人",
			blockDomain: "屏蔽发件域名",
			skipped:     "已跳过的附件 / 内容",
		}
	}
	return cardLabels{
		title:       "New mail",
		from:        "From",
		to:          "To",
		subject:     "Subject",
		timeLabel:   "Time",
		truncated:   "Content truncated",
		viewBrowser: "View in browser",
		blockSender: "Block sender",
		blockDomain: "Block domain",
		skipped:     "Skipped attachments / content",
	}
}

// FormatMailCard builds the Lark interactive card JSON for an incoming mail and
// returns it as a serialized string, or an error when the content cannot be made
// to fit within maxCardBytes (the caller then degrades to plain text).
//
// Parameters:
//   - mail: the parsed message (display fields, body, envelope). Untrusted.
//   - hitReceivers: the matched, un-blocked recipient addresses to display
//     (requirement 1.4 / 4.2).
//   - skipped: pre-composed display hints for skipped content. The caller
//     combines the two categories — SMTP-stage skipped attachments
//     (smtp.Skipped) and platform-stage skipped files — into these strings
//     (requirement 5.5 / 4.10); this function simply renders them.
//   - lang: the user's language, used for labels (4.10) and time-zone
//     conversion (4.8).
//   - viewURL: optional "view in browser" link; rendered only if it is a valid
//     http/https URL (requirement 4.7).
//   - maxCardBytes: the whole-card byte ceiling (config Limits.MaxCardBytes,
//     default 30000). A non-positive value falls back to cardDefaultMaxBytes.
//
// NOTE ON SIGNATURE: the design abbreviates this as
// FormatMailCard(mail, hitReceivers, skipped, lang, viewURL) (string, error)
// and omits maxCardBytes for brevity. We add maxCardBytes as an explicit,
// testable parameter; task 10.2 passes cfg.Limits.MaxCardBytes.
//
// Security / correctness contract:
//   - The JSON is produced solely via structs + json.Marshal; untrusted fields
//     are data values and can never break the card structure (requirement 4.4).
//   - Every untrusted field is rune-truncated (requirement 4.5).
//   - The body preview is derived from a conservative HTML sanitizer
//     (requirement 4.3); over-limit bodies are truncated with a hint without
//     breaking structure (requirement 4.6).
//   - Links (including viewURL) are admitted only when http/https
//     (requirement 4.7).
//   - Time is rendered via FormatMailTime in the user's time zone
//     (requirement 4.8).
//   - Block-button callback values carry only the target (requirement 7.9/6.3).
func FormatMailCard(mail *smtp.ParsedMail, hitReceivers, skipped []string, lang, viewURL string, maxCardBytes int) (string, error) {
	if mail == nil {
		return "", errors.New("io: nil mail")
	}
	if maxCardBytes <= 0 {
		maxCardBytes = cardDefaultMaxBytes
	}

	l := labelsFor(lang)

	// Untrusted display fields, rune-truncated (requirement 4.5).
	subject := truncateRunes(strings.TrimSpace(mail.Subject), maxMetaFieldRunes)
	fromDisplay := truncateRunes(strings.TrimSpace(mail.From), maxMetaFieldRunes)
	receivers := joinReceivers(hitReceivers)
	timeStr := truncateRunes(FormatMailTime(mail.DateTime, mail.RawDate, lang, time.Now()), maxMetaFieldRunes)

	title := subject
	if title == "" {
		title = l.title
	}

	meta := buildMeta(l, fromDisplay, receivers, subject, timeStr)
	skippedContent := buildSkipped(l, skipped)

	// Block buttons: derive the sender address / domain from the MIME From for
	// the callback target, using the SAME extractor (senderTargets) as the
	// delivery-time block filter so an IDN or mixed-case sender is extracted and
	// normalized identically at both entry points (requirement 6.2/6.3/19). The
	// value carries only the target.
	senderAddr, senderDomain := senderTargets(mail.From)
	btns := blockButtons(l, senderAddr, senderDomain)

	// View-in-browser link: admit only http/https (requirement 4.7).
	safeURL, urlOK := safeHTTPURL(viewURL)

	// Body preview: sanitized HTML (or plain text) — requirement 4.3.
	rawPreview := buildBodyPreview(mail)
	hasPreview := rawPreview != ""

	caps := bodyRuneCaps
	if !hasPreview {
		caps = []int{0}
	}

	// Degradation loop: shrink the preview until the whole card fits within
	// maxCardBytes; if even the preview-less card is too large, return an error
	// so the caller degrades to plain text (requirement 4.5/4.6/4.9).
	for _, bc := range caps {
		body, truncated := clampPreview(rawPreview, bc, hasPreview)
		c := buildCard(l, title, meta, body, truncated, skippedContent, safeURL, urlOK, btns)
		raw, err := json.Marshal(c)
		if err != nil {
			return "", fmt.Errorf("io: marshal card: %w", err)
		}
		if len(raw) <= maxCardBytes {
			return string(raw), nil
		}
	}
	return "", fmt.Errorf("%w (limit %d)", errCardTooLarge, maxCardBytes)
}

// clampPreview reduces the preview text to at most cap runes. When cap is 0 the
// preview is dropped entirely. The bool result reports whether a truncation
// occurred so the caller can append the "content truncated" hint
// (requirement 4.6). When there is no preview at all, no truncation is signaled.
func clampPreview(preview string, cap int, hasPreview bool) (string, bool) {
	if !hasPreview {
		return "", false
	}
	if cap <= 0 {
		return "", true // dropped: show hint only.
	}
	if utf8.RuneCountInString(preview) <= cap {
		return preview, false
	}
	return string([]rune(preview)[:cap]), true
}

// buildCard assembles the Card 2.0 struct from already-truncated, already-safe
// inputs. It performs no truncation or URL validation itself — those happen in
// FormatMailCard — so it is a pure, deterministic constructor.
func buildCard(l cardLabels, title, meta, body string, bodyTruncated bool, skippedContent, safeURL string, urlOK bool, btns []buttonElement) card {
	elements := make([]any, 0, 8)
	elements = append(elements, mdElement{Tag: "markdown", Content: meta})

	if body != "" || bodyTruncated {
		content := body
		if bodyTruncated {
			if content != "" {
				content += "\n\n"
			}
			content += "*" + l.truncated + "*"
		}
		elements = append(elements, hrElement{Tag: "hr"}, mdElement{Tag: "markdown", Content: content})
	}

	if skippedContent != "" {
		elements = append(elements, hrElement{Tag: "hr"}, mdElement{Tag: "markdown", Content: skippedContent})
	}

	for _, b := range btns {
		elements = append(elements, b)
	}

	if urlOK {
		elements = append(elements, buttonElement{
			Tag:       "button",
			Text:      cardText{Tag: "plain_text", Content: l.viewBrowser},
			Type:      "primary",
			Behaviors: []buttonBehavior{{Type: "open_url", DefaultURL: safeURL}},
		})
	}

	return card{
		Schema: "2.0",
		Header: cardHeader{
			Title:    cardText{Tag: "plain_text", Content: title},
			Template: "blue",
		},
		Body: cardBody{Elements: elements},
	}
}

// buildMeta composes the header/meta markdown block: sender, hit receivers,
// subject, time (requirement 4.2). Labels are controlled; the interpolated
// values are untrusted but remain data values of the resulting markdown content
// field, which json.Marshal escapes (requirement 4.4).
func buildMeta(l cardLabels, from, receivers, subject, timeStr string) string {
	var b strings.Builder
	b.WriteString("**" + l.from + ":** " + from + "\n")
	b.WriteString("**" + l.to + ":** " + receivers + "\n")
	b.WriteString("**" + l.subject + ":** " + subject + "\n")
	b.WriteString("**" + l.timeLabel + ":** " + timeStr)
	return b.String()
}

// buildSkipped renders the skipped-content hints as a markdown bullet list under
// a localized heading (requirement 5.5 / 4.10). Each hint is rune-truncated and
// the number of items is capped. Returns "" when there are no hints.
func buildSkipped(l cardLabels, skipped []string) string {
	if len(skipped) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("**" + l.skipped + ":**\n")
	n := len(skipped)
	if n > maxSkippedItems {
		n = maxSkippedItems
	}
	wrote := false
	for i := 0; i < n; i++ {
		h := truncateRunes(strings.TrimSpace(skipped[i]), maxSkippedRunes)
		if h == "" {
			continue
		}
		b.WriteString("- " + h + "\n")
		wrote = true
	}
	if !wrote {
		return ""
	}
	return strings.TrimRight(b.String(), "\n")
}

// blockButtons builds the "block sender" / "block domain" buttons. Each button's
// callback value carries only the action and the normalized target — never a
// user identifier (requirement 7.9 / 6.3). Buttons are omitted when the
// corresponding target could not be extracted.
func blockButtons(l cardLabels, senderAddr, senderDomain string) []buttonElement {
	var btns []buttonElement
	if senderAddr != "" {
		btns = append(btns, buttonElement{
			Tag:       "button",
			Text:      cardText{Tag: "plain_text", Content: l.blockSender},
			Type:      "danger",
			Behaviors: []buttonBehavior{{Type: "callback", Value: &blockButtonValue{Action: actionBlockSender, Target: senderAddr}}},
		})
	}
	if senderDomain != "" {
		btns = append(btns, buttonElement{
			Tag:       "button",
			Text:      cardText{Tag: "plain_text", Content: l.blockDomain},
			Type:      "danger",
			Behaviors: []buttonBehavior{{Type: "callback", Value: &blockButtonValue{Action: actionBlockDomain, Target: senderDomain}}},
		})
	}
	return btns
}

// joinReceivers renders the hit receiver addresses as a comma-separated string,
// capping both the number of items and each item's rune length (requirement
// 4.2/4.5).
func joinReceivers(list []string) string {
	n := len(list)
	if n > maxReceiverItems {
		n = maxReceiverItems
	}
	parts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		addr := truncateRunes(strings.TrimSpace(list[i]), maxReceiverRunes)
		if addr == "" {
			continue
		}
		parts = append(parts, addr)
	}
	return strings.Join(parts, ", ")
}

// truncateRunes returns s limited to at most max runes. Truncation is on rune
// boundaries so the result is always valid UTF-8 and never split mid-rune
// (requirement 4.5).
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

// safeHTTPURL validates a link from mail content. It returns the URL and true
// only when the scheme is http or https and a host is present; anything else
// (javascript:, data:, mailto:, scheme-relative //host, empty, unparseable) is
// rejected so the button/link is dropped (requirement 4.7).
func safeHTTPURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", false
	}
	if u.Host == "" {
		return "", false
	}
	return u.String(), true
}

// ---- HTML / markdown preview sanitizer (requirement 4.3) ----

var (
	// scriptStyleRegex removes <script>/<style> blocks together with their
	// contents (case-insensitive, dot-matches-newline).
	scriptStyleRegex = regexp.MustCompile(`(?is)<(script|style)\b[^>]*>.*?</(?:script|style)\s*>`)
	// imgTagRegex removes <img ...> tags (requirement 4.3: strip images).
	imgTagRegex = regexp.MustCompile(`(?is)<img\b[^>]*>`)
	// htmlTagRegex removes any remaining HTML tags, leaving their text content.
	htmlTagRegex = regexp.MustCompile(`(?s)<[^>]+>`)
	// mdImageRegex removes Markdown image syntax ![alt](url).
	mdImageRegex = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	// emptyLinkRegex removes empty-text Markdown links [](url).
	emptyLinkRegex = regexp.MustCompile(`\[\s*\]\([^)]*\)`)
	// mdLinkRegex reduces Markdown links [text](url) to their text, dropping the
	// URL so no unvalidated link survives in the preview (requirement 4.3/4.7).
	mdLinkRegex = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	// mdHeadingRegex removes leading Markdown heading markers (# .. ######).
	mdHeadingRegex = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	// zeroWidthRegex removes zero-width / invisible characters commonly used as
	// preheader padding (requirement 4.3: strip hidden characters).
	zeroWidthRegex = regexp.MustCompile(`[\x{200B}\x{200C}\x{200D}\x{FEFF}\x{034F}\x{00AD}]+`)
)

// buildBodyPreview produces the preview text for the card body: it prefers the
// sanitized HTML part and falls back to the plain-text part (requirement
// 4.3). The returned text is a preview only — the full HTML is delivered
// separately via content.html / the browser-view link.
func buildBodyPreview(mail *smtp.ParsedMail) string {
	if strings.TrimSpace(mail.HTML) != "" {
		if p := sanitizeHTMLPreview(mail.HTML); strings.TrimSpace(p) != "" {
			return p
		}
	}
	return sanitizeTextPreview(mail.Text)
}

// sanitizeHTMLPreview conservatively converts an HTML body into preview text:
// it drops <script>/<style> blocks and <img> tags, strips all remaining tags,
// decodes HTML entities, removes Markdown image/empty-link/heading noise,
// reduces links to plain text, strips hidden characters, and collapses
// whitespace (requirement 4.3).
func sanitizeHTMLPreview(s string) string {
	s = scriptStyleRegex.ReplaceAllString(s, " ")
	s = imgTagRegex.ReplaceAllString(s, " ")
	s = htmlTagRegex.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return sanitizeTextPreview(s)
}

// sanitizeTextPreview cleans Markdown-ish noise and invisible characters from a
// text preview and collapses whitespace. It is applied to both HTML-derived and
// plain-text previews so neither can smuggle images, empty links, or unvalidated
// link URLs into the card (requirement 4.3).
func sanitizeTextPreview(s string) string {
	s = mdImageRegex.ReplaceAllString(s, "")
	s = emptyLinkRegex.ReplaceAllString(s, "")
	s = mdLinkRegex.ReplaceAllString(s, "$1")
	s = mdHeadingRegex.ReplaceAllString(s, "")
	s = zeroWidthRegex.ReplaceAllString(s, "")
	return collapseWhitespace(s)
}

// collapseWhitespace normalizes line endings, collapses intra-line whitespace
// runs to single spaces, drops fully blank lines beyond one, and trims the
// result.
func collapseWhitespace(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blanks := 0
	for _, ln := range lines {
		ln = strings.Join(strings.Fields(ln), " ")
		if ln == "" {
			blanks++
			if blanks > 1 {
				continue
			}
			out = append(out, "")
			continue
		}
		blanks = 0
		out = append(out, ln)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
