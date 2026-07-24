package io

import (
	"context"
	"log"
	"net/mail"
	"strings"
	"time"

	"lark-forsaken-mail/internal/normalize"
	"lark-forsaken-mail/internal/smtp"
)

// platformMaxFileBytes is the per-file byte ceiling for a Lark / Feishu file
// message. The open-platform "upload file" API (im/v1/files) documents a 30 MB
// limit per file, so any attachment or the content.html blob larger than this
// cannot be delivered as a file message and is reported as a platform-stage
// skip instead (requirement 5.5). The SMTP-stage per-attachment limit
// (config MaxAttachmentBytes, default 20 MiB) is enforced earlier in the
// parser; this second, coarser ceiling guards the platform boundary and also
// covers content.html (which is never subject to the SMTP attachment limit).
//
// 30 MiB (30<<20) is used as a safe interpretation of the documented ~30 MB
// value; if a future SDK revision publishes a more precise figure, adjust here.
const platformMaxFileBytes int64 = 30 << 20

// contentHTMLName is the file name used when delivering the raw HTML body as a
// file message (requirement 5.2).
const contentHTMLName = "content.html"

// perMailDeliveryTimeout bounds the whole delivery of a single mail (optional
// HTML upload + card/text send + every file send). Every send derives its
// context from mailCtx with this timeout, so the shutdown path's CancelMail
// (which cancels mailCtx) also interrupts in-flight delivery, and a stuck
// platform call cannot pin a delivery goroutine indefinitely. Delivery is
// best-effort, so a generous value accommodates several large file uploads.
const perMailDeliveryTimeout = 2 * time.Minute

// textPreviewRunes caps the body preview included in the plain-text fallback
// message (requirement 4.9). It is generous relative to the card preview since
// the fallback carries no card-size ceiling, but still bounded so a huge body
// cannot produce an unwieldy text message.
const textPreviewRunes = 2000

// ownerGroup is the set of matched recipient addresses that route to a single
// owner (open_id). Grouping by owner is what lets HandleMail deliver at most
// once per user even when several envelope recipients belong to the same person
// (requirement 1.4).
type ownerGroup struct {
	larkID string
	// addrs are the normalized, de-duplicated hit recipient addresses in
	// first-seen envelope order.
	addrs []string
}

// deliveryPlan is the result of the pre-card platform precheck (requirement
// 5.5): which attachments / content.html can actually be sent, and the combined
// human-readable "skipped" hints (SMTP-stage + platform-stage) to surface on the
// card.
type deliveryPlan struct {
	// attachments are the attachments small enough to send as file messages.
	attachments []smtp.Attachment
	// html is the raw HTML body to send as content.html, or nil when there is
	// no HTML body or it exceeds the platform file limit.
	html []byte
	// skippedHints are localized, display-ready lines describing every skipped
	// item, combining the parser's SMTP-stage skips (mail.Skipped) with the
	// platform-stage skips computed here (requirement 5.5).
	skippedHints []string
}

// HandleMail routes and delivers a parsed inbound message (requirements 1.3,
// 1.4, 4.1, 4.9, 5.x, 6.x, 12.x). It is the concrete smtp.MailHandler wired in
// task 15 (smtp.Serve(io.HandleMail)).
//
// Flow:
//  1. Route by ENVELOPE RCPT TO — never MIME To (requirement 1.3). Each
//     recipient's domain is resolved against the in-memory domain->owner map;
//     unmatched recipients are silently skipped (requirement 4.1). Recipients
//     are grouped by owner so a user hit by several addresses is delivered to
//     at most once (requirement 1.4).
//  2. Per owner, apply the MIME From sender/domain block (requirement 6.2): if
//     the sender address or its domain is blocked, the whole delivery for that
//     user is skipped. Then filter the hit addresses against the receiver block
//     list (requirement 6.1); if every address is blocked the user is skipped,
//     otherwise delivery proceeds to the remaining addresses.
//  3. deliverToUser builds the delivery plan, optionally uploads the HTML, and
//     sends the card (degrading to text on failure) followed by each sendable
//     file (best-effort).
//
// Delivery is best-effort: failures are logged, never returned, and never abort
// the remaining recipients or files. All platform sends use a context derived
// from mailCtx with perMailDeliveryTimeout, so shutdown (CancelMail) interrupts
// in-flight work.
func (o *IO) HandleMail(mail *smtp.ParsedMail) {
	if mail == nil {
		return
	}
	if o.sender == nil {
		// Defensive: the sender is injected before serving begins (task 15), so
		// this should never happen; dropping the mail is safer than a panic.
		log.Printf("io: HandleMail called before a sender was injected; dropping mail")
		return
	}

	// Per-mail context derived from mailCtx (design context tree). Fall back to
	// Background only if SetContexts was never called (defensive; production
	// always calls it during startup).
	base := o.mailCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, perMailDeliveryTimeout)
	defer cancel()

	// (1) Envelope routing + grouping by owner (requirement 1.3/1.4/4.1).
	groups := o.groupByOwner(mail.Envelope.Rcpts)
	if len(groups) == 0 {
		return // no matching recipient — silently skip (requirement 4.1)
	}

	// The MIME From sender/domain is identical for every recipient, so derive it
	// once; the block SETS it is compared against are per-owner.
	senderAddr, senderDomain := senderTargets(mail.From)

	for _, g := range groups {
		// (2a) MIME From sender/domain block → skip the whole user (req 6.2).
		if o.senderBlockedFor(ctx, g.larkID, senderAddr, senderDomain) {
			continue
		}
		// (2b) Per-recipient receiver-block filter (requirement 6.1).
		kept := filterBlocked(g.addrs, o.blockedReceivers(ctx, g.larkID))
		if len(kept) == 0 {
			continue // every hit address blocked → skip user
		}
		// (3) Deliver once to the remaining addresses.
		o.deliverToUser(ctx, g.larkID, kept, mail)
	}
}

// groupByOwner resolves each envelope recipient to its owner via the in-memory
// domain map and groups the (normalized) hit addresses by owner, preserving
// first-seen order and de-duplicating addresses. Recipients that cannot be
// normalized, have no domain, or whose domain is unmapped are skipped
// (requirement 4.1). Routing is driven exclusively by the envelope RCPT TO list
// — the MIME To header is never consulted (requirement 1.3).
func (o *IO) groupByOwner(rcpts []string) []ownerGroup {
	var order []ownerGroup
	pos := make(map[string]int)                  // owner -> index in order
	seen := make(map[string]map[string]struct{}) // owner -> set of addrs added

	for _, rcpt := range rcpts {
		addr, err := normalize.Email(rcpt)
		if err != nil {
			continue // unparseable recipient — cannot route
		}
		domain := domainOf(addr)
		if domain == "" {
			continue
		}
		owner, ok := o.lookupDomainOwner(domain)
		if !ok {
			continue // domain not bound to anyone — silently skip (req 4.1)
		}
		i, exists := pos[owner]
		if !exists {
			i = len(order)
			pos[owner] = i
			order = append(order, ownerGroup{larkID: owner})
			seen[owner] = make(map[string]struct{})
		}
		if _, dup := seen[owner][addr]; dup {
			continue // same address twice in the envelope — show once
		}
		seen[owner][addr] = struct{}{}
		order[i].addrs = append(order[i].addrs, addr)
	}
	return order
}

// lookupDomainOwner returns the owner open_id bound to domain, reading the
// in-memory routing map under the read lock (requirement 11.8). The map is
// populated at startup by Init and mutated by the domain operations (task 10.3).
func (o *IO) lookupDomainOwner(domain string) (string, bool) {
	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	owner, ok := o.domainUser[domain]
	return owner, ok
}

// deliverToUser performs the single delivery for one owner and its kept (matched,
// un-blocked) recipient addresses: it builds the delivery plan, optionally
// uploads the HTML for a browser-view link, sends the interactive card
// (degrading to plain text if the card cannot be built or sent), then sends
// every sendable file. Per-file failures are logged and do not abort the rest
// (requirement 5.6). All sends use the supplied per-mail context.
func (o *IO) deliverToUser(ctx context.Context, larkID string, hitReceivers []string, mail *smtp.ParsedMail) {
	lang := o.userLang(ctx, larkID)
	plan := buildDeliveryPlan(mail, lang)

	// Optional HTML upload for the "view in browser" button (requirement
	// 5.3/5.4/12.x). On failure/timeout/unconfigured, viewURL stays empty and
	// delivery proceeds without the button.
	viewURL := ""
	if o.UploadHTMLFunc != nil && strings.TrimSpace(mail.HTML) != "" {
		uuid, err := o.UploadHTMLFunc(ctx, mail.HTML)
		if err != nil {
			log.Printf("io: upload HTML for %s failed, delivering without view button: %v", larkID, err)
		} else if strings.TrimSpace(uuid) != "" {
			viewURL = o.viewURL(uuid)
		}
	}

	// Build and send the card; degrade to plain text if it cannot be built
	// (too large after degradation) or the card send fails (requirement 4.9).
	cardJSON, err := FormatMailCard(mail, hitReceivers, plan.skippedHints, lang, viewURL, o.cfg.Limits.MaxCardBytes)
	if err != nil {
		log.Printf("io: format card for %s failed, degrading to text: %v", larkID, err)
		o.sendTextFallback(ctx, larkID, mail, hitReceivers, plan.skippedHints, lang, viewURL)
	} else if serr := o.sender.SendCard(ctx, larkID, cardJSON); serr != nil {
		log.Printf("io: send card to %s failed, degrading to text: %v", larkID, serr)
		o.sendTextFallback(ctx, larkID, mail, hitReceivers, plan.skippedHints, lang, viewURL)
	}

	// Send sendable attachments, then content.html. A single failure logs and
	// continues — it must not abort the whole mail (requirement 5.6).
	for _, att := range plan.attachments {
		if serr := o.sender.SendFile(ctx, larkID, att.Filename, att.Content); serr != nil {
			log.Printf("io: send attachment %q to %s failed (continuing): %v", att.Filename, larkID, serr)
		}
	}
	if plan.html != nil {
		if serr := o.sender.SendFile(ctx, larkID, contentHTMLName, plan.html); serr != nil {
			log.Printf("io: send content.html to %s failed (continuing): %v", larkID, serr)
		}
	}
}

// sendTextFallback delivers a plain-text summary when the card path fails
// (requirement 4.9). A failure here is logged only — delivery is best-effort.
func (o *IO) sendTextFallback(ctx context.Context, larkID string, mail *smtp.ParsedMail, hitReceivers, skipped []string, lang, viewURL string) {
	text := formatMailText(mail, hitReceivers, skipped, lang, viewURL)
	if err := o.sender.SendText(ctx, larkID, text); err != nil {
		log.Printf("io: text fallback to %s failed: %v", larkID, err)
	}
}

// userLang resolves the card language for a user: a DB-stored preference wins,
// otherwise the configured default is used (requirement 9.2). A DB read error is
// tolerated as "no preference" with a log (best-effort). The full event-locale
// auto-detection is task 14; there is no event here, so this is DB-or-default.
func (o *IO) userLang(ctx context.Context, larkID string) string {
	lang, _, found, err := o.db.GetUserLang(ctx, larkID)
	if err != nil {
		log.Printf("io: get user lang for %s failed, using default %q: %v", larkID, o.cfg.DefaultLang, err)
		return o.cfg.DefaultLang
	}
	if found {
		return lang
	}
	return o.cfg.DefaultLang
}

// viewURL composes the browser-view link <upload base>/mail/<uuid>. It returns
// "" when no upload base is configured, in which case FormatMailCard's URL
// validation drops the button anyway.
func (o *IO) viewURL(uuid string) string {
	base := strings.TrimRight(strings.TrimSpace(o.cfg.UploadURL), "/")
	if base == "" {
		return ""
	}
	return base + "/mail/" + strings.TrimSpace(uuid)
}

// --- block-list read helpers (requirement 6.1/6.2/6.7) ---
//
// These small helpers isolate the block-list reads behind a stable
// (map[string]struct{}) signature so HandleMail is unchanged. They consult the
// shared, invalidatable LRU cache first (via loadBlockList, task 10.3) and load
// from the DB on a miss. Per requirement 6.7, a DB read failure is tolerated as
// an EMPTY set plus a log: a broken block query must never fail the whole
// delivery (an empty set means "nothing blocked", i.e., deliver). This is the
// deliberate contrast with the UI-facing GetBlocked* readers, which share the
// same cache but PROPAGATE a DB error.

// blockedSenders returns the set of blocked sender addresses for larkID, or an
// empty set (with a log) if the read fails (requirement 6.2/6.7).
func (o *IO) blockedSenders(ctx context.Context, larkID string) map[string]struct{} {
	list, err := o.loadBlockList(ctx, catSender, larkID)
	if err != nil {
		log.Printf("io: read blocked senders for %s failed, treating as empty: %v", larkID, err)
		return nil
	}
	return toSet(list)
}

// blockedDomains returns the set of blocked sender domains for larkID, or an
// empty set (with a log) if the read fails (requirement 6.2/6.7).
func (o *IO) blockedDomains(ctx context.Context, larkID string) map[string]struct{} {
	list, err := o.loadBlockList(ctx, catDomain, larkID)
	if err != nil {
		log.Printf("io: read blocked domains for %s failed, treating as empty: %v", larkID, err)
		return nil
	}
	return toSet(list)
}

// blockedReceivers returns the set of blocked receiver addresses for larkID, or
// an empty set (with a log) if the read fails (requirement 6.1/6.7).
func (o *IO) blockedReceivers(ctx context.Context, larkID string) map[string]struct{} {
	list, err := o.loadBlockList(ctx, catReceiver, larkID)
	if err != nil {
		log.Printf("io: read blocked receivers for %s failed, treating as empty: %v", larkID, err)
		return nil
	}
	return toSet(list)
}

// senderBlockedFor reports whether the MIME From sender address or its domain is
// in this user's block lists (requirement 6.2). An empty addr/domain (sender
// unparseable) is never treated as blocked, so an unparseable From does not
// suppress an envelope-routed delivery.
func (o *IO) senderBlockedFor(ctx context.Context, larkID, addr, domain string) bool {
	if addr != "" {
		if _, ok := o.blockedSenders(ctx, larkID)[addr]; ok {
			return true
		}
	}
	if domain != "" {
		if _, ok := o.blockedDomains(ctx, larkID)[domain]; ok {
			return true
		}
	}
	return false
}

// filterBlocked returns the addresses in addrs that are NOT in blocked,
// preserving order. When blocked is empty it returns addrs unchanged
// (requirement 6.1).
func filterBlocked(addrs []string, blocked map[string]struct{}) []string {
	if len(blocked) == 0 {
		return addrs
	}
	kept := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if _, ok := blocked[a]; ok {
			continue
		}
		kept = append(kept, a)
	}
	return kept
}

// buildDeliveryPlan computes the pre-card delivery plan (requirement 5.5): it
// combines the parser's SMTP-stage skips with a platform-stage precheck of each
// attachment and the content.html against platformMaxFileBytes, splitting them
// into sendable items and localized "skipped" hints.
func buildDeliveryPlan(mail *smtp.ParsedMail, lang string) deliveryPlan {
	var plan deliveryPlan

	// SMTP-stage skips detected by the parser (over per-attachment size or
	// attachment-count limits) — never forwarded, only surfaced as hints.
	for _, sk := range mail.Skipped {
		plan.skippedHints = append(plan.skippedHints, smtpSkipHint(sk, lang))
	}

	// Platform-stage precheck: attachments over the platform file limit are
	// reported as skipped rather than sent.
	for _, att := range mail.Attachments {
		if int64(len(att.Content)) > platformMaxFileBytes {
			plan.skippedHints = append(plan.skippedHints, platformSkipHint(att.Filename, lang))
			continue
		}
		plan.attachments = append(plan.attachments, att)
	}

	// Platform-stage precheck: the raw HTML body sent as content.html.
	if strings.TrimSpace(mail.HTML) != "" {
		htmlBytes := []byte(mail.HTML)
		if int64(len(htmlBytes)) > platformMaxFileBytes {
			plan.skippedHints = append(plan.skippedHints, platformSkipHint(contentHTMLName, lang))
		} else {
			plan.html = htmlBytes
		}
	}

	return plan
}

// smtpSkipHint renders a localized hint for an attachment skipped during SMTP
// ingestion (requirement 5.5).
func smtpSkipHint(sk smtp.SkippedAttachment, lang string) string {
	name := skipName(sk.Filename, lang)
	zh := IsZhLang(lang)
	switch sk.Reason {
	case smtp.SkipReasonTooLarge:
		if zh {
			return name + "：附件超过大小限制，已跳过"
		}
		return name + ": attachment exceeds size limit, skipped"
	case smtp.SkipReasonTooMany:
		if zh {
			return name + "：附件数量超出限制，已跳过"
		}
		return name + ": attachment count limit exceeded, skipped"
	default:
		if zh {
			return name + "：已跳过"
		}
		return name + ": skipped"
	}
}

// platformSkipHint renders a localized hint for a file skipped by the
// platform-stage size precheck (requirement 5.5).
func platformSkipHint(filename, lang string) string {
	name := skipName(filename, lang)
	if IsZhLang(lang) {
		return name + "：超过平台文件大小限制，已跳过"
	}
	return name + ": exceeds platform file size limit, skipped"
}

// skipName returns a display name for a skipped item, substituting a localized
// placeholder for an empty file name.
func skipName(filename, lang string) string {
	if f := strings.TrimSpace(filename); f != "" {
		return f
	}
	if IsZhLang(lang) {
		return "（未命名附件）"
	}
	return "(unnamed attachment)"
}

// formatMailText builds the plain-text fallback summary used when the card path
// fails (requirement 4.9): sender, hit receivers, subject, time, a truncated
// body preview, an optional view link, and the skipped hints.
func formatMailText(mail *smtp.ParsedMail, hitReceivers, skipped []string, lang, viewURL string) string {
	l := labelsFor(lang)

	subject := truncateRunes(strings.TrimSpace(mail.Subject), maxMetaFieldRunes)
	displaySubject := subject
	if displaySubject == "" {
		displaySubject = l.title
	}

	var b strings.Builder
	b.WriteString(l.title + "\n")
	b.WriteString(l.from + ": " + truncateRunes(strings.TrimSpace(mail.From), maxMetaFieldRunes) + "\n")
	b.WriteString(l.to + ": " + joinReceivers(hitReceivers) + "\n")
	b.WriteString(l.subject + ": " + displaySubject + "\n")
	b.WriteString(l.timeLabel + ": " + FormatMailTime(mail.DateTime, mail.RawDate, lang, time.Now()))

	if preview := buildBodyPreview(mail); preview != "" {
		b.WriteString("\n\n" + truncateRunes(preview, textPreviewRunes))
	}
	if safe, ok := safeHTTPURL(viewURL); ok {
		b.WriteString("\n\n" + l.viewBrowser + ": " + safe)
	}
	if hint := plainSkipped(l, skipped); hint != "" {
		b.WriteString("\n\n" + hint)
	}
	return b.String()
}

// plainSkipped renders the skipped hints as a plain-text bullet list for the
// fallback message, capping the item count and each item's rune length to match
// the card's limits (requirement 5.5).
func plainSkipped(l cardLabels, skipped []string) string {
	if len(skipped) == 0 {
		return ""
	}
	n := len(skipped)
	if n > maxSkippedItems {
		n = maxSkippedItems
	}
	var b strings.Builder
	b.WriteString(l.skipped + ":")
	wrote := false
	for i := 0; i < n; i++ {
		h := truncateRunes(strings.TrimSpace(skipped[i]), maxSkippedRunes)
		if h == "" {
			continue
		}
		b.WriteString("\n- " + h)
		wrote = true
	}
	if !wrote {
		return ""
	}
	return b.String()
}

// extractRawSenderAddress pulls the best-effort raw email token from a MIME
// From header, handling "Display Name <addr>" and bare addresses, and — unlike
// an ASCII regex — preserving Unicode local/domain parts so an IDN sender such
// as alice@例子.公司 survives to normalization (P2-1). It first tries a proper
// RFC 5322 parse (net/mail) and falls back to the content of the last <...>
// group, then to the last whitespace field containing '@', so a raw UTF-8
// From that net/mail rejects still yields the address token.
func extractRawSenderAddress(from string) string {
	from = strings.TrimSpace(from)
	if from == "" {
		return ""
	}
	if addr, err := mail.ParseAddress(from); err == nil && addr.Address != "" {
		return addr.Address
	}
	// Fallback: content of the last <...> group.
	if lt := strings.LastIndex(from, "<"); lt >= 0 {
		if gt := strings.IndexByte(from[lt+1:], '>'); gt >= 0 {
			if inner := strings.TrimSpace(from[lt+1 : lt+1+gt]); inner != "" {
				return inner
			}
		}
	}
	// Fallback: last whitespace field that contains '@', stripped of <>.
	fields := strings.Fields(from)
	for i := len(fields) - 1; i >= 0; i-- {
		if strings.Contains(fields[i], "@") {
			return strings.Trim(fields[i], "<>")
		}
	}
	return ""
}

// senderTargets extracts and canonicalizes the sender address and its domain
// from a MIME From header for BOTH the block-button targets (card.go) and the
// delivery-time block filter, so an IDN or mixed-case sender is extracted once
// and normalized identically at every entry point (requirement 6.2/19). This is
// the single sender-extraction path — there is no ASCII-regex variant — so the
// card button target and the delivery filter can never disagree (P2-1). Either
// result may be "" when no address can be extracted or it cannot be normalized.
func senderTargets(from string) (addr, domain string) {
	raw := extractRawSenderAddress(from)
	if raw == "" {
		return "", ""
	}
	normAddr, err := normalize.Email(raw)
	if err != nil {
		return "", ""
	}
	return normAddr, domainOf(normAddr)
}

// domainOf returns the domain part of a normalized email address (everything
// after the last '@'), or "" when there is none.
func domainOf(email string) string {
	if i := strings.LastIndex(email, "@"); i >= 0 && i < len(email)-1 {
		return email[i+1:]
	}
	return ""
}

// toSet converts a slice of strings to a set for O(1) membership tests. It
// returns nil for an empty input; nil maps are safe to read from, so callers
// need no special-casing.
func toSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	m := make(map[string]struct{}, len(items))
	for _, it := range items {
		m[it] = struct{}{}
	}
	return m
}
