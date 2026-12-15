package io

import (
	"context"
	"log"
	"net/mail"
	"sort"
	"strings"
	"time"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/normalize"
	"lark-forsaken-mail/internal/smtp"
)

// platformMaxFileBytes is the per-file byte ceiling for a Lark / Feishu file
// message. The open-platform "upload file" API (im/v1/files) documents a 30 MB
// limit per file, so any attachment larger than this cannot be delivered as a
// file message and is reported as a platform-stage skip instead (requirement
// 5.5). The SMTP-stage per-attachment limit
// (config MaxAttachmentBytes, default 20 MiB) is enforced earlier in the
// parser; this second, coarser ceiling guards the platform boundary.
//
// 30 MiB (30<<20) is used as a safe interpretation of the documented ~30 MB
// value; if a future SDK revision publishes a more precise figure, adjust here.
const platformMaxFileBytes int64 = 30 << 20

// perUserDeliveryTimeout bounds the delivery of one mail to ONE (App_ID,
// open_id) group — its optional HTML upload plus the card/text send and every
// file send. It is deliberately a PER-GROUP budget, not a per-mail one: each
// group derives its own context.WithTimeout from the deadline-less per-mail
// lifecycle context, so the time one group spends (or burns on a timeout) never
// shortens another group's budget (requirement 8.12). A stuck platform call can
// therefore pin at most the group it belongs to. Delivery is best-effort, so a
// generous value accommodates several large file uploads.
//
// Because the only deadline lives at this innermost layer, the upper bound on a
// whole mail is max_recipients × perUserDeliveryTimeout rather than a single
// wall-clock ceiling (design 6.3 "总时长上界").
//
// It is a var rather than a const for ONE reason: the per-group isolation claim
// can only be tested by actually burning a group's whole budget, which at two
// minutes would make a 100-sample property run take hours. A property test in
// this package shrinks it to a few milliseconds and restores it afterwards
// (delivery_deadline_test.go). Production NEVER assigns to it — the value below
// is the only one a running bot ever sees — and a test that does must not run in
// parallel with anything that delivers mail.
var perUserDeliveryTimeout = 2 * time.Minute

// textPreviewRunes caps the body preview included in the plain-text fallback
// message (requirement 4.9). It is generous relative to the card preview since
// the fallback carries no card-size ceiling, but still bounded so a huge body
// cannot produce an unwieldy text message.
const textPreviewRunes = 2000

// userGroup is the set of matched recipient addresses that route to a single
// User_Key. The grouping key is the PAIR (App_ID, open_id) — never open_id alone
// (requirement 4.9) — which is what keeps the same open_id under two App_IDs two
// distinct delivery targets, and what lets HandleMail deliver at most once per
// User_Key even when several envelope recipients belong to the same person
// (requirement 8.2).
type userGroup struct {
	// owner is the User_Key every address in this group routes to.
	owner Owner
	// addrs are the normalized, de-duplicated hit recipient addresses in
	// first-seen envelope order.
	addrs []string
	// firstHit is the envelope index at which this group was first hit. It orders
	// the groups of one App_ID among themselves (requirement 8.2) and is never
	// compared across App_IDs.
	firstHit int
}

// deliveryPlan is the result of the pre-card platform precheck (requirement
// 5.5): which attachments can actually be sent, and the combined
// human-readable "skipped" hints (SMTP-stage + platform-stage) to surface on the
// card.
type deliveryPlan struct {
	// attachments are the attachments small enough to send as file messages.
	attachments []smtp.Attachment
	// skippedHints are localized, display-ready lines describing every skipped
	// item, combining the parser's SMTP-stage skips (mail.Skipped) with the
	// platform-stage skips computed here (requirement 5.5).
	skippedHints []string
}

// HandleMail routes and delivers a parsed inbound message (requirements 8.1,
// 8.2, 8.3, 8.4, 8.5, 8.10, 4.1, 4.9, 5.x, 6.x, 12.x). It is the concrete
// smtp.MailHandler wired at startup (smtp.Serve(core.HandleMail)).
//
// Flow:
//  1. Route by ENVELOPE RCPT TO — never MIME To / Cc / Bcc (requirement 8.1).
//     Each recipient's domain is resolved against the in-memory domain -> Owner
//     map; recipients that cannot be normalized, carry no domain part, or whose
//     domain is unmapped are skipped SILENTLY (requirement 8.4). Recipients are
//     grouped by User_Key so a user hit by several addresses is delivered to at
//     most once (requirement 8.2).
//  2. Per group, resolve the owning App's runtime (resolveApp): an App_ID absent
//     from the configuration is an Orphan_App_ID and yields one warning per
//     address (requirement 8.5); a configured App_ID with no registered Sender
//     yields one error (requirement 8.8). Neither ever falls back to another
//     App's Sender.
//  3. Apply the MIME From sender/domain block (requirement 6.2) and the receiver
//     block filter (requirement 6.1), both keyed on the full User_Key.
//  4. deliverToUser builds the delivery plan, optionally uploads the HTML with
//     THIS App's uploader, and sends the card (degrading to text on failure)
//     followed by each sendable file (best-effort).
//
// Delivery is best-effort: failures are logged, never returned, and never abort
// the remaining groups or files (requirement 8.11).
//
// Deadlines are two-layered (requirement 8.12): the per-mail lifecycle context
// derived here carries NO deadline and only propagates cancellation, while EACH
// (App_ID, open_id) group derives its own context.WithTimeout of
// perUserDeliveryTimeout. One group's timeout can therefore never starve another
// group, yet cancelling mailCtx during shutdown still cascades through the
// lifecycle context into every group still in flight.
func (o *IO) HandleMail(mail *smtp.ParsedMail) {
	if mail == nil {
		return
	}

	// Per-mail LIFECYCLE context derived from mailCtx (design context tree). It
	// carries NO deadline — its only job is cancellation propagation, so that the
	// shutdown path's CancelMail (which cancels mailCtx) still cascades to every
	// group context derived below, including groups not yet started (requirement
	// 8.12, last sentence). Fall back to Background only if SetContexts was never
	// called (defensive; production always calls it during startup).
	base := o.mailCtx
	if base == nil {
		base = context.Background()
	}
	mailLifecycleCtx, cancelMailLifecycle := context.WithCancel(base)
	defer cancelMailLifecycle()

	// (1) Envelope routing + grouping by User_Key (requirements 8.1, 8.2, 8.4).
	groups := o.groupByUserKey(mail.Envelope.Rcpts)
	if len(groups) == 0 {
		// No recipient resolved to an (App_ID, open_id): deliver nothing, produce
		// no user-visible receipt, and end this mail (requirement 8.10).
		return
	}

	// The MIME From sender/domain is identical for every recipient, so derive it
	// once per mail; the block SETS it is compared against are per-User_Key.
	senderAddr, senderDomain := senderTargets(mail.From)

	for _, g := range groups {
		// (2) Resolve THIS group's App runtime BEFORE deriving any context. Both
		// failure modes log at their own level inside resolveApp and skip only
		// this group (requirements 8.5, 8.8); ordering the check first means an
		// unroutable group creates no timer and consumes no group budget at all.
		rt, ok := o.resolveApp(g)
		if !ok {
			continue
		}
		// (3) + (4) run under this group's OWN bounded context: every group gets
		// the same, full perUserDeliveryTimeout budget, independent of what the
		// preceding groups spent (requirement 8.12). The closure exists so cancel
		// releases the timer as soon as THIS group finishes, instead of stacking
		// one deferred cancel per group until HandleMail returns.
		func() {
			ctx, cancel := context.WithTimeout(mailLifecycleCtx, perUserDeliveryTimeout)
			defer cancel()

			// (3a) MIME From sender/domain block → skip whole User_Key (req 6.2).
			if o.senderBlockedFor(ctx, g.owner, senderAddr, senderDomain) {
				return
			}
			// (3b) Per-recipient receiver-block filter (requirement 6.1).
			kept := filterBlocked(g.addrs, o.blockedReceivers(ctx, g.owner))
			if len(kept) == 0 {
				return // every hit address blocked → skip User_Key
			}
			// (4) Deliver once, through this App's own runtime.
			o.deliverToUser(ctx, rt, g.owner, kept, mail)
		}()
	}
}

// groupByUserKey resolves each envelope recipient to its owning User_Key via the
// in-memory domain map and groups the (normalized) hit addresses by Owner.
// Routing is driven exclusively by the envelope RCPT TO list — the MIME To / Cc /
// Bcc headers are never consulted (requirement 8.1).
//
// Ordering (requirement 8.2): addresses inside a group keep their first-seen
// envelope order and are de-duplicated; groups are ordered by App_ID in ascending
// byte order, and within one App_ID by first hit. Sorting on the App_ID first is
// what makes the delivery order of a multi-App mail deterministic and independent
// of how the sender happened to order RCPT TO.
//
// Recipients that cannot be normalized, have no domain part, or whose domain is
// absent from the routing map are skipped SILENTLY: no user-visible receipt and
// no warning- or error-level log line (requirements 8.4, 13.3). The map carries
// every binding, including rows owned by an Orphan_App_ID (requirement 4.9), so
// an orphaned domain forms a group here and is reported by resolveApp rather than
// being mistaken for an unbound domain.
func (o *IO) groupByUserKey(rcpts []string) []userGroup {
	var groups []userGroup
	pos := make(map[Owner]int)                  // owner -> index in groups
	seen := make(map[Owner]map[string]struct{}) // owner -> set of addrs added

	for i, rcpt := range rcpts {
		addr, owner, ok := o.routeRecipient(rcpt)
		if !ok {
			continue // unroutable recipient — silent skip (requirement 8.4)
		}
		idx, exists := pos[owner]
		if !exists {
			idx = len(groups)
			pos[owner] = idx
			groups = append(groups, userGroup{owner: owner, firstHit: i})
			seen[owner] = make(map[string]struct{})
		}
		if _, dup := seen[owner][addr]; dup {
			continue // same address twice in the envelope — show once
		}
		seen[owner][addr] = struct{}{}
		groups[idx].addrs = append(groups[idx].addrs, addr)
	}

	// Groups: App_ID ascending (byte order, no folding — requirement 4.14), then
	// first hit within one App_ID. firstHit values are distinct per group, so the
	// order is total; SliceStable costs nothing extra at these sizes and keeps the
	// comparison intent obvious.
	sort.SliceStable(groups, func(a, b int) bool {
		if groups[a].owner.AppID != groups[b].owner.AppID {
			return groups[a].owner.AppID < groups[b].owner.AppID
		}
		return groups[a].firstHit < groups[b].firstHit
	})
	return groups
}

// routeRecipient resolves one envelope recipient to its normalized address and
// the User_Key bound to its domain. ok is false when the recipient cannot be
// normalized, has no domain part, or its domain is bound to nobody — the three
// cases requirement 8.4 skips silently. Orphaned bindings resolve like any
// other (requirement 4.9).
func (o *IO) routeRecipient(rcpt string) (addr string, owner Owner, ok bool) {
	addr, err := normalize.Email(rcpt)
	if err != nil {
		return "", Owner{}, false
	}
	domain := domainOf(addr)
	if domain == "" {
		return "", Owner{}, false
	}
	owner, ok = o.lookupDomainOwner(domain)
	if !ok {
		return "", Owner{}, false
	}
	return addr, owner, true
}

// AcceptsRecipient reports whether mail for rcpt can be routed: the SMTP
// server's RCPT-time filter. It applies exactly the routing rule HandleMail
// uses, so a recipient accepted here is one groupByUserKey would route at that
// moment, and an unbound recipient is refused before any message data is read.
// A domain owned by an Orphan_App_ID is accepted, as HandleMail reports it.
func (o *IO) AcceptsRecipient(rcpt string) bool {
	_, _, ok := o.routeRecipient(rcpt)
	return ok
}

// lookupDomainOwner returns the User_Key (App_ID, open_id) bound to domain,
// reading the in-memory routing map under the read lock (requirement 11.8). The
// map is populated at startup by Init from EVERY domain_user row — orphaned rows
// included (requirement 4.9) — and mutated by the domain operations
// (domain_ops.go) under domainWriteMu.
func (o *IO) lookupDomainOwner(domain string) (Owner, bool) {
	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	own, ok := o.domainUser[domain]
	return own, ok
}

// resolveApp returns the runtime of the App that owns g, or false when this group
// must be skipped. It distinguishes the two skip categories that requirement 8.5
// and requirements 8.8 / 13.5 deliberately report at DIFFERENT levels:
//
//   - Orphan_App_ID (the App_ID is not in the current configuration at all):
//     WARNING, one line per hit address, naming the App_ID, the domain and the
//     reason (requirements 8.5, 13.4). This is an expected operational state —
//     an App was removed from the configuration while its bindings remain.
//   - Configured but absent from the App_Registry, or registered without a
//     Sender: ERROR (requirements 8.8, 13.5). This is a broken startup
//     invariant, since registration completes before the SMTP listener accepts
//     anything (requirement 9.5).
//
// The judge for "orphan" is the CONFIGURATION set, not the registry: that is what
// keeps a registry gap from being silently downgraded to an orphan warning. In
// neither case is another App's Sender ever substituted.
func (o *IO) resolveApp(g userGroup) (*AppRuntime, bool) {
	if _, configured := o.cfg.App(g.owner.AppID); !configured {
		for _, addr := range g.addrs {
			log.Printf("io: WARNING %s open_id=%s domain=%s reason=app_not_configured skipping delivery for this recipient",
				o.cfg.LogTag(g.owner.AppID), g.owner.LarkID, domainOf(addr))
		}
		return nil, false
	}
	rt, ok := o.registry.Get(g.owner.AppID)
	if !ok || rt.Sender == nil {
		log.Printf("io: ERROR %s open_id=%s domains=%s reason=no_sender_registered skipping delivery for this app",
			o.cfg.LogTag(g.owner.AppID), g.owner.LarkID, domainsOf(g.addrs))
		return nil, false
	}
	return rt, true
}

// deliverToUser performs the single delivery for one User_Key and its kept
// (matched, un-blocked) recipient addresses: it builds the delivery plan,
// optionally uploads the HTML for a browser-view link, sends the interactive card
// (degrading to plain text if the card cannot be built or sent), then sends every
// sendable file. Per-file failures are logged and do not abort the rest
// (requirement 5.6).
//
// EVERY external dependency comes from rt — this App's own Sender, its own
// Uploader and its own upload_url (requirements 8.3, 8.6, 11.2) — and every
// user-scoped read is keyed on own (requirement 8.7), so no part of one App's
// delivery can be served by another App's credentials or data.
func (o *IO) deliverToUser(ctx context.Context, rt *AppRuntime, own Owner, hitReceivers []string, mail *smtp.ParsedMail) {
	// Every delivery log line carries app=<App_ID> (via LogTag), the target
	// open_id and the hit receiving domains (requirements 8.9, 14.1, 14.7).
	domains := domainsOf(hitReceivers)
	lang := o.userLang(ctx, own)
	plan := buildDeliveryPlan(mail, lang)

	// Optional HTML upload for the "view in browser" button (requirements 8.6,
	// 11.2, 11.3). A nil Uploader means this App configured no upload endpoint:
	// the button is omitted and the body plus attachments are delivered as usual.
	// On failure/timeout, viewURL stays empty, the failure is logged once and the
	// upload is NOT retried (requirement 11.4).
	viewURL := ""
	if rt.Uploader != nil && strings.TrimSpace(mail.HTML) != "" {
		uuid, err := rt.Uploader.UploadHTML(ctx, mail.HTML)
		if err != nil {
			log.Printf("io: WARNING %s open_id=%s domains=%s upload html failed, delivering without view button (not retried): %v",
				rt.App.LogTag(), own.LarkID, domains, err)
		} else if strings.TrimSpace(uuid) != "" {
			viewURL = viewURLFor(rt.App, uuid)
		}
	}

	// Build and send the card; degrade to plain text if it cannot be built
	// (too large after degradation) or the card send fails (requirement 4.9).
	cardJSON, err := FormatMailCard(mail, hitReceivers, plan.skippedHints, lang, viewURL, o.cfg.Limits.MaxCardBytes)
	if err != nil {
		log.Printf("io: ERROR %s open_id=%s domains=%s format card failed, degrading to text: %v",
			rt.App.LogTag(), own.LarkID, domains, err)
		o.sendTextFallback(ctx, rt, own, mail, hitReceivers, plan.skippedHints, lang, viewURL)
	} else if serr := rt.Sender.SendCard(ctx, own.LarkID, cardJSON); serr != nil {
		log.Printf("io: ERROR %s open_id=%s domains=%s send card failed, degrading to text: %v",
			rt.App.LogTag(), own.LarkID, domains, serr)
		o.sendTextFallback(ctx, rt, own, mail, hitReceivers, plan.skippedHints, lang, viewURL)
	}

	// Send attachments. A single failure logs and continues; it must not abort
	// the whole mail (requirements 5.6, 8.11).
	for _, att := range plan.attachments {
		if serr := rt.Sender.SendFile(ctx, own.LarkID, att.Filename, att.Content); serr != nil {
			// The file name is the external sender's text, and the Sender's error
			// may repeat it (LarkSender's "upload file %q"), so both sit in
			// %q-delimited fields: nothing in them can end a field early or forge
			// another one, a second `app` key included (Finding F-151).
			log.Printf("io: ERROR %s open_id=%s domains=%s send attachment failed (continuing) filename=%q err=%q",
				rt.App.LogTag(), own.LarkID, domains, att.Filename, serr.Error())
		}
	}
}

// sendTextFallback delivers a plain-text summary through this App's Sender when
// the card path fails (requirement 4.9). A failure here is logged only —
// delivery is best-effort (requirement 8.11).
func (o *IO) sendTextFallback(ctx context.Context, rt *AppRuntime, own Owner, mail *smtp.ParsedMail, hitReceivers, skipped []string, lang, viewURL string) {
	text := formatMailText(mail, hitReceivers, skipped, lang, viewURL)
	if err := rt.Sender.SendText(ctx, own.LarkID, text); err != nil {
		log.Printf("io: ERROR %s open_id=%s domains=%s text fallback failed: %v",
			rt.App.LogTag(), own.LarkID, domainsOf(hitReceivers), err)
	}
}

// userLang resolves the card language for a User_Key: a stored preference of THIS
// (App_ID, open_id) wins, otherwise Global_Config's default_lang is used and
// nothing is written (requirements 8.7, 12.4, 12.5). The same open_id under
// another App_ID is never consulted. A DB read error is tolerated as "no
// preference" with a log (best-effort).
func (o *IO) userLang(ctx context.Context, own Owner) string {
	lang, _, found, err := o.db.GetUserLang(ctx, own.AppID, own.LarkID)
	if err != nil {
		log.Printf("io: WARNING %s open_id=%s get user lang failed, using default %q: %v",
			o.cfg.LogTag(own.AppID), own.LarkID, o.cfg.DefaultLang, err)
		return o.cfg.DefaultLang
	}
	if found {
		return lang
	}
	return o.cfg.DefaultLang
}

// viewURLFor composes the browser-view link <this App's upload_url>/mail/<uuid>,
// ignoring trailing slashes on the base (requirements 11.5, 11.7). The base is
// read from the delivering App's own configuration snapshot and from nowhere else
// (requirement 8.6). It returns "" when that App configured no upload_url, in
// which case FormatMailCard's URL validation drops the button anyway.
func viewURLFor(app config.App, uuid string) string {
	base := strings.TrimRight(strings.TrimSpace(app.UploadURL), "/")
	if base == "" {
		return ""
	}
	return base + "/mail/" + strings.TrimSpace(uuid)
}

// --- block-list read helpers (requirements 6.1, 6.2, 6.7, 8.7, 12.1) ---
//
// These small helpers isolate the block-list reads behind a stable
// (map[string]struct{}) signature. Every one of them is keyed on the FULL
// User_Key, so a block list of the same open_id under another App_ID can never be
// applied here (requirements 8.7, 12.1). They consult the shared, invalidatable
// LRU cache first (via loadBlockList) and load from the DB on a miss. Per
// requirement 6.7, a DB read failure is tolerated as an EMPTY set plus a log: a
// broken block query must never fail the whole delivery (an empty set means
// "nothing blocked", i.e., deliver). This is the deliberate contrast with the
// UI-facing GetBlocked* readers, which share the same cache but PROPAGATE a DB
// error.

// blockedSenders returns the set of blocked sender addresses for own, or an empty
// set (with a log) if the read fails (requirements 6.2, 6.7).
func (o *IO) blockedSenders(ctx context.Context, own Owner) map[string]struct{} {
	return toSet(o.blockList(ctx, own, catSender))
}

// blockedDomains returns the set of blocked sender domains for own, or an empty
// set (with a log) if the read fails (requirements 6.2, 6.7).
func (o *IO) blockedDomains(ctx context.Context, own Owner) map[string]struct{} {
	return toSet(o.blockList(ctx, own, catDomain))
}

// blockedReceivers returns the set of blocked receiver addresses for own, or an
// empty set (with a log) if the read fails (requirements 6.1, 6.7).
func (o *IO) blockedReceivers(ctx context.Context, own Owner) map[string]struct{} {
	return toSet(o.blockList(ctx, own, catReceiver))
}

// blockList is the one tolerant read the three helpers above share: it returns
// the block list of (own, cat) or nil plus a warning naming the App_ID, the
// open_id and the list category (requirements 6.7, 8.9).
func (o *IO) blockList(ctx context.Context, own Owner, cat blockCategory) []string {
	list, err := o.loadBlockList(ctx, own.AppID, cat, own.LarkID)
	if err != nil {
		log.Printf("io: WARNING %s open_id=%s block_list=%s read failed, treating as empty: %v",
			o.cfg.LogTag(own.AppID), own.LarkID, string(cat), err)
		return nil
	}
	return list
}

// senderBlockedFor reports whether the MIME From sender address or its domain is
// in this User_Key's block lists (requirement 6.2). An empty addr/domain (sender
// unparseable) is never treated as blocked, so an unparseable From does not
// suppress an envelope-routed delivery.
func (o *IO) senderBlockedFor(ctx context.Context, own Owner, addr, domain string) bool {
	if addr != "" {
		if _, ok := o.blockedSenders(ctx, own)[addr]; ok {
			return true
		}
	}
	if domain != "" {
		if _, ok := o.blockedDomains(ctx, own)[domain]; ok {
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
// attachment against platformMaxFileBytes, splitting them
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

// domainsOf renders the distinct hit domains of a group's addresses as ONE
// comma-separated token, in first-seen order. It returns a single token rather
// than a slice on purpose: the log lines it feeds are parsed as whitespace
// separated key=value fields, and a %v-formatted slice ("[a.example b.example]")
// would split one field into several (requirement 8.9).
func domainsOf(addrs []string) string {
	seen := make(map[string]struct{}, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		d := domainOf(a)
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return strings.Join(out, ",")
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
