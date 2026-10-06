package io

// skip_test.go owns Property 12 of the multi-app-support design: the SKIP
// SEMANTICS of inbound routing, i.e. the three-way distinction between a skip
// that must be SILENT, a skip that must produce exactly one WARNING per address,
// and a skip that must produce exactly one ERROR per App.
//
// The design builds this property's generator as "Property 11's generator +
// 0..5 Orphan domains", so one generated sample carries everything Property 11's
// sample does, plus the skip-specific shapes:
//
//   - one envelope RCPT TO list (hits, repeated hits, unbound domains,
//     unnormalizable addresses and addresses with no domain part);
//   - 1..4 configured Apps, each with its own fake Sender and its own fake
//     Uploader, its own `upload_url` carrying 0..3 trailing slashes and its own
//     random `upload_token` (testutil.GenSecret); some Apps configure no upload
//     endpoint at all, and some have their upload fail;
//   - one upload `uuid` shape per mail: normal, empty or whitespace-only;
//   - randomly filled MIME To/Cc/Bcc headers that CONFLICT with the envelope
//     (testutil.GenMIMEHeaders, plus, optionally, a forged address on one of
//     this sample's orphan-owned domains);
//   - 0..5 recipient addresses whose domain is bound to an Orphan_App_ID (an
//     App_ID present in `domain_user` but absent from the configuration), and
//     optionally one configured App whose Sender was never registered.
//
// For every such sample the property asserts, comparing log-line counts EXACTLY
// per level:
//
//   - an address that cannot be normalized, carries no domain part, or whose
//     domain is unbound is skipped SILENTLY: no Sender call, no Uploader call, no
//     user-visible receipt, and NO warning- or error-level log line at all;
//   - an address whose domain is owned by an Orphan_App_ID yields EXACTLY ONE
//     warning-level line per such address, whose parsed fields name that App_ID,
//     that receiving domain and the "App not configured" reason — and nothing is
//     delivered to any App for it;
//   - a configured App_ID with no registered Sender yields EXACTLY ONE
//     error-level line naming that App_ID and the target open_id, and no other
//     App's Sender is substituted;
//   - whichever kind of skip occurred, every other address of the same mail is
//     delivered as usual — one card, the two attachments, one upload attempt
//     through ITS App's uploader when that App configures one (never retried),
//     and a browser-view link that is exactly `<upload_url without trailing
//     slashes>/mail/<uuid>` or absent (no upload endpoint, failed upload, empty
//     or blank uuid) — and the SMTP session result cannot change (the handler is
//     result-less by type — see sk12HandlerIsResultless);
//   - a failed upload is the ONE other source of warning-level lines: exactly one
//     per delivered User_Key of that App, naming the App_ID, the open_id and the
//     hit domains, and never one for a skipped address (design.md §5 F-120 — the
//     warning multiset is subdivided into the two categories, not loosened);
//   - routing ignores the MIME headers: a header address on a bound, an
//     orphan-owned or an unregistered App's domain adds no delivery, no warning
//     and no error;
//   - no line logged while the mail is handled, and no card, carries a window of
//     any App's `upload_token` (requirement 14.4);
//   - when NO recipient resolves to an (App_ID, open_id) at all — an empty RCPT
//     TO list, or one made up entirely of unroutable addresses — nothing is
//     delivered, no receipt is produced and no warning or error is logged.
//
// Log lines are judged by PARSING their `key=value` fields and comparing for
// equality (testutil.ParseLogFields), never by substring search: a valid App_ID
// may be a single byte, so a substring judgement would produce false positives
// against domains, prose and other App_IDs. The one exception is the fixed
// category phrase sk12UploadFailPhrase (see sk12WarnCanon).
//
// Validates: Requirements 8.4, 8.5, 8.10, 13.3, 13.4, 13.12

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/smtp"
	"lark-forsaken-mail/internal/testutil"
)

// sk12HandlerIsResultless is the compile-time half of "the SMTP session result
// does not change" (requirements 8.4, 13.3): the mail handler the SMTP layer
// calls is declared to return NOTHING, so no skip decision inside it can be
// turned into a session-level failure. The runtime half is sk12Run's recover
// guard, which turns a panic — the one remaining way HandleMail could break a
// session — into a falsified property rather than a crashed run.
var sk12HandlerIsResultless smtp.MailHandler = (&IO{}).HandleMail

// sk12MinSuccessfulTests is the number of samples the property must survive.
// Each sample writes a configuration document, opens a fresh SQLite file, runs
// the whole migration and delivers one mail (≈ 90 ms under -race), which is why
// the count was held at the design's floor of 100 until the six Property 11
// dimensions joined (2.35). It is DOUBLED to 200 — still ≥ the floor (3.31) —
// because those dimensions only act on DELIVERED User_Keys (≈ 0.75 per sample)
// and split them six ways: at 100 samples an empty / blank uuid, a link from a
// base with 2+ trailing slashes, a failed upload and the mail carrying both
// warning categories each occur ≈ 10 times (measured), i.e. a
// sk12Coverage.report "never reached" failure in roughly 1 run in 20 000 per
// counter; at 200 the expectation is ≈ 20 and that chance falls below 1e-8.
// A flaky anti-vacuity guard would be the very defect design.md §5 F-119
// records, so the count is raised rather than any dimension narrowed.
const sk12MinSuccessfulTests = 200

const (
	// sk12MaxApps is the upper bound on the configured App count (the task's
	// 1..4). It also bounds the owner slots testutil.GenEnvelope references, so
	// every slot always has an App to map onto.
	sk12MaxApps = 4

	// sk12MaxOrphans is the upper bound on the number of ORPHAN-OWNED recipient
	// addresses added to the envelope (the task's 0..5). The count is drawn
	// separately and a prefix of the drawn specs is used, so a draw is never
	// discarded for being too short.
	sk12MaxOrphans = 5

	// sk12OpenIDDraws is how many open_ids are drawn per sample. The pool
	// testutil.GenOpenID draws from is small, so these frequently collide — and
	// the orphan keys are built from the SAME draws, which is what makes
	// "an orphan and a configured user sharing one open_id" the common case
	// rather than an exotic one.
	sk12OpenIDDraws = 3
)

const (
	// sk12GreetDomain is the top-level `mail_domain` (the SMTP greeting host
	// only). No App uses it, so it can never be mistaken for a routing source.
	sk12GreetDomain = "greet.sk12.example"

	// sk12From is the MIME From of every generated mail. No block list is seeded
	// anywhere in this property — Property 11 owns the block-filter skips — so
	// the sender is never a reason for a skip here.
	sk12From = "Ext Sender <spammer@ext.sk12.example>"

	// sk12UUID is the "normal" uuid every uploading App's fake uploader returns;
	// the other two uuid shapes are the empty string and sk12BlankUUID. An
	// upload failure emits a warning of its own, and this property counts
	// warning-level lines exactly, so those lines are EXPECTED per failing App
	// (sk12UploadWarnKey) rather than tolerated — design.md §5 F-120.
	sk12UUID      = "uuid-sk12-abc"
	sk12BlankUUID = " \t "

	// sk12UploadFailPhrase is the fixed prose of the production upload-failure
	// warning (internal/io/handle.go deliverToUser). It is the category marker
	// of that line: it contains spaces, and no field value of this property (an
	// App_ID, an open_id, a domain) can, so it can only come from the format
	// string.
	sk12UploadFailPhrase = "upload html failed"

	// The two attachments every mail carries, far below both the SMTP and the
	// platform size limits. "The remaining addresses are delivered as usual" is a
	// statement about exactly one card plus these two file sends.
	sk12AttachA = "sk12-a.txt"
	sk12AttachB = "sk12-b.bin"

	// The two machine-readable reasons the skip log lines carry. They are the
	// discriminator between the warning-level and the error-level category, so
	// they are asserted as exact field values.
	sk12ReasonOrphan   = "app_not_configured"
	sk12ReasonNoSender = "no_sender_registered"
)

// sk12OrphanAppIDs are the App_IDs that own the orphan bindings. Neither ever
// appears in a generated configuration, so both are Orphan_App_IDs by
// construction. Two of them exist so that "same open_id under two different
// unconfigured App_IDs" forms TWO groups rather than one.
var sk12OrphanAppIDs = []string{"sk12-orphan-a", "sk12-orphan-b"}

// sk12OrphanDomains are the domains bound to an orphan owner. They are outside
// every testutil address pool, so they can only ever be reached through the
// orphan recipients this file adds.
var sk12OrphanDomains = []string{"o0.sk12.example", "o1.sk12.example", "o2.sk12.example"}

// sk12OrphanLocals are the local parts of the orphan recipients. Two of them, so
// one orphan domain can be hit by two distinct addresses — the case requirement
// 8.5 measures per ADDRESS rather than per domain or per App.
var sk12OrphanLocals = []string{"dave", "gina"}

// sk12Platforms is cycled over the generated Apps so a sample mixes feishu and
// lark Apps while every App keeps its own Lark app_id, satisfying the
// (platform, Lark_App_ID) uniqueness rule.
var sk12Platforms = []string{config.PlatformFeishu, config.PlatformLark}

// sk12MaxSlashes is the upper bound on the trailing slashes of an App's
// `upload_url` (the design's "含 0..3 个末尾斜杠").
const sk12MaxSlashes = 3

// The three uuid shapes of the design's `uuid ∈ {正常, 空串, 全空白}`.
const (
	sk12UUIDNormal = iota
	sk12UUIDEmpty
	sk12UUIDBlank
)

// sk12ForgedOrphanLocal is the local part of the forged MIME-header address the
// MIME dimension may put on one of this sample's orphan-owned domains. It is
// disjoint from sk12OrphanLocals and from every testutil envelope local part,
// so it can never coincide with a recipient: if routing consulted the header,
// that domain's owner would receive one warning more than it has addresses.
const sk12ForgedOrphanLocal = "forged"

// sk12UploadErr is the error an App's fake uploader returns when the sample
// injects an upload failure for it. It carries no `=`, so the production
// warning that embeds it cannot gain a field.
var sk12UploadErr = errors.New("sk12: injected upload failure")

// sk12Failf builds the non-empty string a gopter check function returns to
// falsify the property. An empty string means the property held for the sample.
func sk12Failf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// sk12Params returns the gopter parameters for this file.
func sk12Params() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = sk12MinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// the generated sample
// ---------------------------------------------------------------------------

// sk12SlotSpec maps one of testutil's owner slots onto a configured User_Key.
// Selectors are reduced modulo the sample's App count and open_id draws, so two
// slots may share an App, share an open_id, or resolve to the very same
// User_Key.
type sk12SlotSpec struct {
	AppPick  int
	OpenPick int
}

// sk12OrphanSpec is one orphan-owned recipient address: which orphan domain it
// sits on, which orphan User_Key that domain is bound to (used only the first
// time the domain appears in a sample, since a domain has exactly one owner),
// which local part it carries and which wire spelling it is written in.
type sk12OrphanSpec struct {
	DomainPick int
	KeyPick    int
	LocalPick  int
	Variant    int
}

// sk12Sample is one complete generated scenario.
type sk12Sample struct {
	Env     testutil.Envelope
	NumApps int
	AppIDs  []string
	OpenIDs []string
	Slots   []sk12SlotSpec

	// OrphanCount is how many of Orphans are used (0..5).
	OrphanCount int
	Orphans     []sk12OrphanSpec

	// InsertAt decides where the orphan block is spliced into the envelope,
	// reduced modulo len(envelope)+1. Splicing rather than appending is what makes
	// "the remaining addresses are delivered as usual" a claim about addresses
	// BEFORE and AFTER a skip.
	InsertAt int

	// NoSenderPick selects the configured App whose Sender is deliberately never
	// registered, or is negative when every App is registered.
	NoSenderPick int

	// Barren forces an envelope with NO routable recipient at all and no orphan
	// address: the requirement 8.10 case. Every routable draw is dropped from the
	// wire, so what remains is an empty RCPT TO list or one made up entirely of
	// unnormalizable / no-domain / unbound addresses.
	Barren bool

	// The six dimensions below are the ones the design's Property 11 generator
	// names and this property inherits from it (2.35). The four per-App slices
	// are indexed like AppIDs; only the first NumApps entries are used.

	// Slashes is the number of trailing slashes (0..3) on each App's
	// `upload_url`. They must never reach the browser-view link.
	Slashes []int

	// Tokens is each App's `upload_token`, a random high-entropy credential
	// (testutil.GenSecret). It must never reach a log line or a card.
	Tokens []string

	// UploadOff marks the Apps that configure NO upload endpoint (both
	// `upload_url` and `upload_token` absent): their runtime has a nil Uploader,
	// so no upload is attempted and no browser-view link is shown, while the
	// card and the attachments are delivered as usual.
	UploadOff []bool

	// UploadFails marks the Apps whose uploader returns an error. Each of their
	// DELIVERED User_Keys costs exactly one upload attempt (never retried) and
	// one upload-failure warning, and gets no browser-view link.
	UploadFails []bool

	// UUIDKind is the uuid shape every successful upload of this mail returns.
	UUIDKind int

	// MIME is the mail's randomly filled, envelope-conflicting MIME headers.
	MIME sk12MIMESpec
}

// sk12MIMESpec is the MIME-header dimension: the To/Cc/Bcc bodies drawn by the
// shared testutil.GenMIMEHeaders (forged local parts on bound AND unbound
// domains) plus, when OrphanForge is non-negative and the sample has at least
// one orphan-owned domain, one more forged address on that domain. testutil's
// pools know nothing of this file's orphan domains, so without the forge no
// header address could ever sit on one.
type sk12MIMESpec struct {
	Headers     testutil.MIMEHeaders
	OrphanForge int
}

// String keeps a counter-example readable: the full Envelope would otherwise
// dominate the failure output. Tokens are rendered by length only, so a
// counter-example is not itself a credential dump.
func (s sk12Sample) String() string {
	tokenLens := make([]int, s.NumApps)
	for i := range tokenLens {
		tokenLens[i] = len(s.Tokens[i])
	}
	return fmt.Sprintf("{apps=%d rcpts=%d slots=%d orphans=%d insertAt=%d noSenderPick=%d barren=%v "+
		"appIDs=%v openIDs=%v slotSpecs=%+v orphanSpecs=%+v slashes=%v tokenLens=%v uploadOff=%v "+
		"uploadFails=%v uuidKind=%d mime=%+v}",
		s.NumApps, len(s.Env.Rcpts), s.Env.OwnerSlots, s.OrphanCount, s.InsertAt, s.NoSenderPick,
		s.Barren, s.AppIDs[:s.NumApps], s.OpenIDs, s.Slots[:s.Env.OwnerSlots],
		s.Orphans[:s.OrphanCount], s.Slashes[:s.NumApps], tokenLens, s.UploadOff[:s.NumApps],
		s.UploadFails[:s.NumApps], s.UUIDKind, s.MIME)
}

// sk12GenSlotSpec draws one owner slot's App / open_id selectors.
func sk12GenSlotSpec() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) sk12SlotSpec {
		return sk12SlotSpec{AppPick: vals[0].(int), OpenPick: vals[1].(int)}
	})
}

// sk12GenOrphanSpec draws one orphan-owned recipient address.
func sk12GenOrphanSpec() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) sk12OrphanSpec {
		return sk12OrphanSpec{
			DomainPick: vals[0].(int),
			KeyPick:    vals[1].(int),
			LocalPick:  vals[2].(int),
			Variant:    vals[3].(int),
		}
	})
}

// sk12GenMIMESpec draws the MIME-header dimension. The forge is present twice as
// often as it is absent: it only takes effect in a sample that has an
// orphan-owned domain at all.
func sk12GenMIMESpec() gopter.Gen {
	return gopter.CombineGens(
		testutil.GenMIMEHeaders(),
		gen.Weighted([]gen.WeightedGen{
			{Weight: 1, Gen: gen.Const(-1)},
			{Weight: 2, Gen: gen.IntRange(0, 255)},
		}),
	).Map(func(vals []interface{}) sk12MIMESpec {
		return sk12MIMESpec{Headers: vals[0].(testutil.MIMEHeaders), OrphanForge: vals[1].(int)}
	})
}

// sk12GenFlag draws a per-App boolean that is true with probability 1/4: "upload
// configured and working" stays the common case, while each degraded shape is
// still reached often enough to be asserted non-vacuous (sk12Coverage.report).
func sk12GenFlag() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 3, Gen: gen.Const(false)},
		{Weight: 1, Gen: gen.Const(true)},
	})
}

// sk12GenSample assembles the whole scenario: the ten skip-specific dimensions
// followed by the six Property 11 dimensions the design's generator names (2.35).
// The App_ID, open_id, credential and MIME-header draws come from the shared
// testutil generators, so this property exercises the same spaces as every other
// property.
func sk12GenSample() gopter.Gen {
	return gopter.CombineGens(
		testutil.GenEnvelope(),
		gen.IntRange(1, sk12MaxApps),
		gen.SliceOfN(sk12MaxApps, testutil.GenAppID()),
		gen.SliceOfN(sk12OpenIDDraws, testutil.GenOpenID()),
		gen.SliceOfN(sk12MaxApps, sk12GenSlotSpec()),
		gen.IntRange(0, sk12MaxOrphans),
		gen.SliceOfN(sk12MaxOrphans, sk12GenOrphanSpec()),
		gen.IntRange(0, 255), // InsertAt
		// "Every App registered" stays the common case, but the missing-Sender
		// branch must be reached often enough to be non-vacuous in a 100-sample
		// run: it only becomes observable when a routable group happens to belong
		// to the unregistered App.
		gen.Weighted([]gen.WeightedGen{
			{Weight: 4, Gen: gen.Const(-1)},
			{Weight: 3, Gen: gen.IntRange(0, sk12MaxApps-1)},
		}),
		// Barren samples carry no routable recipient at all (requirement 8.10).
		gen.Weighted([]gen.WeightedGen{
			{Weight: 6, Gen: gen.Const(false)},
			{Weight: 1, Gen: gen.Const(true)},
		}),
		// --- the six Property 11 dimensions (2.35) ---
		gen.SliceOfN(sk12MaxApps, gen.IntRange(0, sk12MaxSlashes)), // Slashes
		gen.SliceOfN(sk12MaxApps, testutil.GenSecret()),            // Tokens
		gen.SliceOfN(sk12MaxApps, sk12GenFlag()),                   // UploadOff
		gen.SliceOfN(sk12MaxApps, sk12GenFlag()),                   // UploadFails
		// The normal uuid carries twice the weight of each degenerate shape: it
		// is the only one that renders a link, so the slash forms only become
		// observable through it.
		gen.Weighted([]gen.WeightedGen{
			{Weight: 2, Gen: gen.Const(sk12UUIDNormal)},
			{Weight: 1, Gen: gen.Const(sk12UUIDEmpty)},
			{Weight: 1, Gen: gen.Const(sk12UUIDBlank)},
		}),
		sk12GenMIMESpec(),
	).Map(func(vals []interface{}) sk12Sample {
		return sk12Sample{
			Env:          vals[0].(testutil.Envelope),
			NumApps:      vals[1].(int),
			AppIDs:       vals[2].([]string),
			OpenIDs:      vals[3].([]string),
			Slots:        vals[4].([]sk12SlotSpec),
			OrphanCount:  vals[5].(int),
			Orphans:      vals[6].([]sk12OrphanSpec),
			InsertAt:     vals[7].(int),
			NoSenderPick: vals[8].(int),
			Barren:       vals[9].(bool),
			Slashes:      vals[10].([]int),
			Tokens:       vals[11].([]string),
			UploadOff:    vals[12].([]bool),
			UploadFails:  vals[13].([]bool),
			UUIDKind:     vals[14].(int),
			MIME:         vals[15].(sk12MIMESpec),
		}
	})
}

// sk12ViewHost is the i-th App's upload endpoint WITHOUT any trailing slash. The
// host carries the App index, so a browser-view link built from another App's
// base is immediately visible.
func sk12ViewHost(i int) string { return fmt.Sprintf("https://view%d.sk12.example", i) }

// sk12UploadBase is the i-th App's raw `upload_url`: its host plus the drawn
// 0..3 trailing slashes, or "" for an App that configures no upload endpoint.
func sk12UploadBase(s sk12Sample, i int) string {
	if s.UploadOff[i] {
		return ""
	}
	return sk12ViewHost(i) + strings.Repeat("/", s.Slashes[i])
}

// sk12UploadToken is the i-th App's configured `upload_token`, or "" for an App
// that configures no upload endpoint (the two are set or absent together,
// requirement 2.5).
func sk12UploadToken(s sk12Sample, i int) string {
	if s.UploadOff[i] {
		return ""
	}
	return s.Tokens[i]
}

// sk12UUIDFor returns the uuid the fake uploaders hand back for this sample.
func sk12UUIDFor(kind int) string {
	switch kind {
	case sk12UUIDEmpty:
		return ""
	case sk12UUIDBlank:
		return sk12BlankUUID
	default:
		return sk12UUID
	}
}

// sk12UploadsFail reports whether a DELIVERED User_Key of App i costs an upload
// attempt that fails: the App must configure an endpoint (otherwise it has no
// uploader to fail) and have the failure injected.
func sk12UploadsFail(s sk12Sample, i int) bool { return !s.UploadOff[i] && s.UploadFails[i] }

// sk12WantViewURL is the INDEPENDENT oracle for the browser-view link of a card
// delivered through App i: exactly `<host>/mail/<uuid>` — whatever trailing
// slashes `upload_url` carries — when that App configures an endpoint whose
// upload succeeds with the normal uuid, and "" (no link) otherwise.
func sk12WantViewURL(s sk12Sample, i int) string {
	if s.UploadOff[i] || s.UploadFails[i] || s.UUIDKind != sk12UUIDNormal {
		return ""
	}
	return sk12ViewHost(i) + "/mail/" + sk12UUID
}

// ---------------------------------------------------------------------------
// per-App test doubles
// ---------------------------------------------------------------------------

// sk12Kind names the three outbound call shapes recorded in the journal.
type sk12Kind string

const (
	sk12KindCard sk12Kind = "card"
	sk12KindText sk12Kind = "text"
	sk12KindFile sk12Kind = "file"
)

// sk12Entry is one recorded outbound call. appIdx identifies WHICH App's Sender
// received it, which is how "no other App's Sender was substituted" is asserted.
type sk12Entry struct {
	appIdx  int
	openID  string
	kind    sk12Kind
	name    string // file name (sk12KindFile only)
	payload string // card JSON or text body (sk12KindCard / sk12KindText)
}

// sk12Journal is the ONE ordered log every App's Sender writes to.
type sk12Journal struct {
	mu      sync.Mutex
	entries []sk12Entry
}

func (j *sk12Journal) add(appIdx int, openID string, kind sk12Kind, name, payload string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = append(j.entries, sk12Entry{appIdx: appIdx, openID: openID, kind: kind, name: name, payload: payload})
}

// payloads returns every recorded card / text body, in call order: the
// user-visible surface the credential-leak check scans.
func (j *sk12Journal) payloads(kind sk12Kind) []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []string
	for _, e := range j.entries {
		if e.kind == kind {
			out = append(out, e.payload)
		}
	}
	return out
}

// forTarget returns the entries of one kind addressed to one (App, open_id)
// delivery target, in call order.
func (j *sk12Journal) forTarget(appIdx int, openID string, kind sk12Kind) []sk12Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []sk12Entry
	for _, e := range j.entries {
		if e.appIdx == appIdx && e.openID == openID && e.kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// countKind returns how many calls of one kind an App's Sender received in
// total, across every open_id. Comparing it with the per-target counts is what
// rules out a delivery to a User_Key that was skipped or never a recipient.
func (j *sk12Journal) countKind(appIdx int, kind sk12Kind) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := 0
	for _, e := range j.entries {
		if e.appIdx == appIdx && e.kind == kind {
			n++
		}
	}
	return n
}

// total returns how many outbound calls of any kind were recorded at all. Zero
// is the observable form of "no user-visible receipt" for a whole mail
// (requirement 8.10).
func (j *sk12Journal) total() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.entries)
}

// sk12Sender is ONE App's Sender. Every call succeeds: this property counts
// warning- and error-level log lines exactly, so a send failure (which logs an
// error of its own) would confuse the categories it exists to separate.
type sk12Sender struct {
	appIdx  int
	journal *sk12Journal
}

func (s *sk12Sender) SendText(_ context.Context, openID, text string) error {
	s.journal.add(s.appIdx, openID, sk12KindText, "", text)
	return nil
}

func (s *sk12Sender) SendCard(_ context.Context, openID, cardJSON string) error {
	s.journal.add(s.appIdx, openID, sk12KindCard, "", cardJSON)
	return nil
}

func (s *sk12Sender) SendFile(_ context.Context, openID, name string, _ []byte) error {
	s.journal.add(s.appIdx, openID, sk12KindFile, name, "")
	return nil
}

// ---------------------------------------------------------------------------
// the fixture configuration document
// ---------------------------------------------------------------------------

// sk12AppJSON is one `apps[]` entry. `name` is deliberately omitted: App.LogTag
// appends " app_name=<Name>" only for a named App, and an unconfigured
// Orphan_App_ID can never carry a name, so leaving every App unnamed keeps the
// two log shapes directly comparable field for field. upload_url / upload_token
// are omitted entirely for an App with no upload endpoint, so the document looks
// exactly like an operator's file rather than carrying empty strings.
type sk12AppJSON struct {
	ID                string `json:"id"`
	Platform          string `json:"platform"`
	MailDomain        string `json:"mail_domain"`
	DefaultMailDomain string `json:"default_mail_domain"`
	AppID             string `json:"app_id"`
	AppSecret         string `json:"app_secret"`
	UploadURL         string `json:"upload_url,omitempty"`
	UploadToken       string `json:"upload_token,omitempty"`
}

// sk12ConfigJSON is the whole document. No credential and no upload field is set
// at the top level, so nothing falls back and every App's configuration is its
// own.
type sk12ConfigJSON struct {
	DefaultLang string        `json:"default_lang"`
	DataDir     string        `json:"data_dir"`
	MailDomain  string        `json:"mail_domain"`
	Apps        []sk12AppJSON `json:"apps"`
}

// sk12ResolveAppIDs makes the drawn App_IDs unique (the configuration rejects a
// duplicate id) and keeps them clear of the orphan App_IDs, without discarding
// the draw: a collision is perturbed into a prefix-neighbour, which stays a valid
// App_ID and is exactly the shape the App_ID landmarks care about.
func sk12ResolveAppIDs(drawn []string) []string {
	used := make(map[string]bool, len(drawn)+len(sk12OrphanAppIDs))
	for _, id := range sk12OrphanAppIDs {
		used[id] = true
	}
	out := make([]string, len(drawn))
	for i, id := range drawn {
		for used[id] {
			if len(id) < testutil.MaxAppIDLen {
				id += "x"
			} else {
				id = id[:len(id)-1]
			}
		}
		used[id] = true
		out[i] = id
	}
	return out
}

// sk12LoadConfig writes the generated document to its own file with its own data
// directory and loads it through the public config.Load, so the App snapshots the
// delivery path reads are produced by the same pipeline a running bot uses.
func sk12LoadConfig(cfgRoot, dataRoot string, apps []sk12AppJSON) (*config.Config, error) {
	dataDir, err := os.MkdirTemp(dataRoot, "sk12-data-*")
	if err != nil {
		return nil, err
	}
	body, err := json.MarshalIndent(sk12ConfigJSON{
		DefaultLang: config.LangEN,
		DataDir:     filepath.ToSlash(dataDir),
		MailDomain:  sk12GreetDomain,
		Apps:        apps,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(cfgRoot, "sk12-config-*.json")
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return config.Load(f.Name())
}

// ---------------------------------------------------------------------------
// the expected-outcome oracle
// ---------------------------------------------------------------------------

// sk12Key is one routing target. appIdx is the index of the configured App that
// owns it, or -1 when the owning App_ID is an Orphan_App_ID.
type sk12Key struct {
	appID  string
	openID string
	appIdx int
}

// orphan reports whether this key's App_ID is absent from the configuration.
func (k sk12Key) orphan() bool { return k.appIdx < 0 }

func (k sk12Key) String() string { return fmt.Sprintf("(app=%s open_id=%s)", k.appID, k.openID) }

// sk12Rcpt is one recipient as it goes on the wire, together with the routing
// outcome the GENERATOR declares for it. routable == false is the silent-skip
// category: unnormalizable, no domain part, or an unbound domain.
type sk12Rcpt struct {
	raw      string
	addr     string // expected normalized address; "" when not routable
	key      sk12Key
	routable bool
}

// sk12Binding is one orphan-owned `domain_user` row the fixture must insert.
type sk12Binding struct {
	domain string
	key    sk12Key
}

// sk12Group is one expected routing group: every hit address of one User_Key,
// deduplicated and in first-seen order — the order the production log line's
// `domains=` field is built in.
type sk12Group struct {
	key      sk12Key
	firstHit int
	addrs    []string
}

// sk12OrphanKeys builds the orphan User_Keys of one sample from the SAME open_id
// draws the configured slots use. Two of the three share an App_ID (so one
// unconfigured App can own two users) and two share an open_id across different
// App_IDs (so the pair, not the open_id, is what groups a delivery target).
func sk12OrphanKeys(openIDs []string) []sk12Key {
	return []sk12Key{
		{appID: sk12OrphanAppIDs[0], openID: openIDs[0], appIdx: -1},
		{appID: sk12OrphanAppIDs[0], openID: openIDs[1%len(openIDs)], appIdx: -1},
		{appID: sk12OrphanAppIDs[1], openID: openIDs[0], appIdx: -1},
	}
}

// sk12Spell rewrites a normalized address into one of four wire spellings that
// all normalize back to it: as-is, uppercased, with a trailing DNS root dot, or
// both. It mirrors what testutil's envelope generator does for hits, so an orphan
// recipient is no easier to route than a normal one.
func sk12Spell(addr string, variant int) string {
	switch variant % 4 {
	case 1:
		return strings.ToUpper(addr)
	case 2:
		return addr + "."
	case 3:
		return strings.ToUpper(addr) + "."
	default:
		return addr
	}
}

// sk12BuildRcpts assembles the RCPT TO list the mail is delivered with, plus the
// orphan `domain_user` rows it implies.
//
// The orphan block is SPLICED into the generated envelope at a drawn position
// rather than appended, so a skip regularly sits between two deliverable
// addresses (requirement 13.12). In a barren sample every routable draw is
// dropped from the wire and no orphan address is added, which is the requirement
// 8.10 shape.
func sk12BuildRcpts(s sk12Sample, slotKeys []sk12Key) (rcpts []sk12Rcpt, bindings []sk12Binding) {
	env := make([]sk12Rcpt, 0, len(s.Env.Rcpts))
	for _, r := range s.Env.Rcpts {
		if r.OwnerIdx < 0 {
			// Unnormalizable, no domain part, or an unbound domain: on the wire,
			// but never routable (requirements 8.4, 13.3).
			env = append(env, sk12Rcpt{raw: r.Raw})
			continue
		}
		if s.Barren {
			continue
		}
		env = append(env, sk12Rcpt{
			raw:      r.Raw,
			addr:     r.Addr,
			key:      slotKeys[r.OwnerIdx],
			routable: true,
		})
	}

	var orphans []sk12Rcpt
	if !s.Barren {
		orphanKeys := sk12OrphanKeys(s.OpenIDs)
		owners := make(map[string]sk12Key, len(sk12OrphanDomains))
		for i := 0; i < s.OrphanCount; i++ {
			sp := s.Orphans[i]
			domain := sk12OrphanDomains[sp.DomainPick%len(sk12OrphanDomains)]
			key, bound := owners[domain]
			if !bound {
				// First use of this domain fixes its owner for the whole sample:
				// a domain has exactly one owner (requirement 4.1).
				key = orphanKeys[sp.KeyPick%len(orphanKeys)]
				owners[domain] = key
				bindings = append(bindings, sk12Binding{domain: domain, key: key})
			}
			addr := sk12OrphanLocals[sp.LocalPick%len(sk12OrphanLocals)] + "@" + domain
			orphans = append(orphans, sk12Rcpt{
				raw:      sk12Spell(addr, sp.Variant),
				addr:     addr,
				key:      key,
				routable: true,
			})
		}
	}

	at := s.InsertAt % (len(env) + 1)
	rcpts = make([]sk12Rcpt, 0, len(env)+len(orphans))
	rcpts = append(rcpts, env[:at]...)
	rcpts = append(rcpts, orphans...)
	rcpts = append(rcpts, env[at:]...)
	return rcpts, bindings
}

// sk12RawRcpts returns the RCPT TO list as it goes on the wire.
func sk12RawRcpts(rcpts []sk12Rcpt) []string {
	out := make([]string, len(rcpts))
	for i, r := range rcpts {
		out[i] = r.raw
	}
	return out
}

// sk12BuildGroups derives the expected routing groups from the GENERATOR's
// declared outcome, never from the routing map or the implementation. Addresses
// keep first-seen order and are deduplicated, and two recipients that resolve to
// the same User_Key merge into one group.
func sk12BuildGroups(rcpts []sk12Rcpt) []*sk12Group {
	byKey := make(map[sk12Key]*sk12Group)
	seen := make(map[sk12Key]map[string]bool)
	var order []*sk12Group
	for i, r := range rcpts {
		if !r.routable {
			continue
		}
		g, ok := byKey[r.key]
		if !ok {
			g = &sk12Group{key: r.key, firstHit: i}
			byKey[r.key] = g
			seen[r.key] = make(map[string]bool)
			order = append(order, g)
		}
		if seen[r.key][r.addr] {
			continue // same address twice in the envelope — one outcome only
		}
		seen[r.key][r.addr] = true
		g.addrs = append(g.addrs, r.addr)
	}
	return order
}

// sk12DomainOf returns the domain part of a normalized address. It is spelled out
// here rather than reusing the production helper so the expected `domain=` /
// `domains=` field values come from an independent oracle.
func sk12DomainOf(addr string) string {
	if i := strings.LastIndex(addr, "@"); i >= 0 && i < len(addr)-1 {
		return addr[i+1:]
	}
	return ""
}

// sk12DomainsOf renders the distinct domains of a group as ONE comma-separated
// token in first-seen order — the single whitespace-free field the error line
// carries, so that one field cannot split into several.
func sk12DomainsOf(addrs []string) string {
	seen := make(map[string]bool, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		d := sk12DomainOf(a)
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return strings.Join(out, ",")
}

// ---------------------------------------------------------------------------
// expected log lines
// ---------------------------------------------------------------------------

// sk12WarnCanon is the canonical form of ONE warning-level line. Two categories
// of warning exist in this property's space, and the form carries the fields of
// both, so the comparison stays one exact multiset over EVERY warning line:
//
//   - the skip warning (orphan-owned recipient): `domain` and `reason` set,
//     `domains` absent, not an upload failure;
//   - the upload-failure warning (design.md §5 F-120): `domains` set, `domain`
//     and `reason` absent, marked by sk12UploadFailPhrase.
//
// A line of either category with a field the other category carries — or any
// third kind of warning — renders to a key no expectation produces.
func sk12WarnCanon(app, openID, domain, domains, reason string, uploadFailed bool) string {
	return fmt.Sprintf("app=%s open_id=%s domain=%s domains=%s reason=%s upload_failed=%t",
		app, openID, domain, domains, reason, uploadFailed)
}

// sk12WarnKey is the canonical form of ONE expected skip warning: the fields
// requirement 13.4 demands (the App_ID, the receiving domain and the "App not
// configured" reason) plus the target open_id.
func sk12WarnKey(k sk12Key, domain string) string {
	return sk12WarnCanon(k.appID, k.openID, domain, "", sk12ReasonOrphan, false)
}

// sk12UploadWarnKey is the canonical form of ONE expected upload-failure
// warning: the App_ID, the target open_id and the hit domains of one DELIVERED
// User_Key whose App's upload failed (requirements 8.9, 11.4).
func sk12UploadWarnKey(k sk12Key, addrs []string) string {
	return sk12WarnCanon(k.appID, k.openID, "", sk12DomainsOf(addrs), "", true)
}

// sk12ErrKey is the canonical form of ONE expected error-level line: the App_ID
// and the target open_id requirement 8.8 demands, plus the hit domains and the
// reason.
func sk12ErrKey(k sk12Key, addrs []string) string {
	return fmt.Sprintf("app=%s open_id=%s domains=%s reason=%s",
		k.appID, k.openID, sk12DomainsOf(addrs), sk12ReasonNoSender)
}

// sk12GotWarnKeys renders the captured warning-level lines in the same canonical
// form by PARSING their fields, so the comparison is field equality rather than a
// substring search (requirement 15.26). The upload-failure marker is the one
// fixed-phrase test (see sk12UploadFailPhrase): it decides a category, never a
// field value.
func sk12GotWarnKeys(lines []string) map[string]int {
	got := make(map[string]int, len(lines))
	for _, line := range lines {
		f := testutil.ParseLogFields(line)
		got[sk12WarnCanon(f["app"], f["open_id"], f["domain"], f["domains"], f["reason"],
			strings.Contains(line, sk12UploadFailPhrase))]++
	}
	return got
}

// sk12GotErrKeys is sk12GotWarnKeys for the error-level lines, which carry the
// plural `domains=` field.
func sk12GotErrKeys(lines []string) map[string]int {
	got := make(map[string]int, len(lines))
	for _, line := range lines {
		f := testutil.ParseLogFields(line)
		got[fmt.Sprintf("app=%s open_id=%s domains=%s reason=%s",
			f["app"], f["open_id"], f["domains"], f["reason"])]++
	}
	return got
}

// sk12SameCounts reports whether two canonical-line multisets are equal.
func sk12SameCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, n := range a {
		if b[k] != n {
			return false
		}
	}
	return true
}

// sk12RenderCounts renders a multiset deterministically for a failure message.
func sk12RenderCounts(m map[string]int) string {
	if len(m) == 0 {
		return "(none)"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d x [%s]", m[k], k))
	}
	return strings.Join(parts, "; ")
}

// sk12DiffCounts compares the observed and expected line multisets of ONE level
// and renders the mismatch together with the raw captured lines.
func sk12DiffCounts(level string, got, want map[string]int, raw []string) string {
	if sk12SameCounts(got, want) {
		return ""
	}
	return sk12Failf("%s-level log lines do not match.\n  got:  %s\n  want: %s\n  raw %s lines (%d):\n    %s",
		level, sk12RenderCounts(got), sk12RenderCounts(want), level, len(raw),
		strings.Join(raw, "\n    "))
}

// ---------------------------------------------------------------------------
// coverage
// ---------------------------------------------------------------------------

// sk12Coverage tallies which branches of the generated space the run reached. A
// property whose samples never delivered anything, never skipped silently, never
// hit an orphan binding and never met a missing Sender would hold vacuously, so
// the counters are logged and the load-bearing ones asserted non-zero.
type sk12Coverage struct {
	mu sync.Mutex

	samples         int
	silentSkips     int // recipients skipped with no log at all
	delivered       int // User_Keys delivered to
	orphanGroups    int
	orphanWarnings  int // expected warning-level lines
	dedupedOrphans  int // an orphan address repeated in one envelope
	noSenderGroups  int // expected error-level lines
	nothingResolved int // samples where NO recipient resolved (requirement 8.10)
	mixed           int // samples with BOTH a skip and a delivery

	// The six Property 11 dimensions (2.35). Each counts the samples or
	// DELIVERED User_Keys on which the dimension actually acted on production
	// code — a value that was drawn but never reached a delivery would be a
	// vacuous dimension.
	noUpload       int                     // deliveries through an App with no upload endpoint
	uploadFailures int                     // deliveries whose upload failed (= expected upload warnings)
	uuidEmpty      int                     // deliveries whose upload succeeded with an empty uuid
	uuidBlank      int                     // ... with a whitespace-only uuid
	linksBySlashes [sk12MaxSlashes + 1]int // deliveries expecting a link, by the base's trailing slashes
	tokenCarriers  int                     // deliveries through an App with a random upload_token configured
	warnMixes      int                     // samples expecting BOTH warning categories at once (F-120)
	mimeRouted     int                     // samples whose MIME headers name a domain the routing map holds
	mimeOrphans    int                     // samples whose MIME headers name an orphan-owned domain
}

func (c *sk12Coverage) observe(s sk12Sample, rcpts []sk12Rcpt, groups []*sk12Group, noSenderIdx int,
	bindings []sk12Binding, mimeTo string, orphanForged bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.samples++

	skipWarned, uploadWarned := false, false
	for _, g := range groups {
		if g.key.orphan() {
			skipWarned = true
			continue
		}
		if g.key.appIdx == noSenderIdx {
			continue
		}
		i := g.key.appIdx
		switch {
		case s.UploadOff[i]:
			c.noUpload++
		case s.UploadFails[i]:
			c.uploadFailures++
			uploadWarned = true
		case s.UUIDKind == sk12UUIDEmpty:
			c.uuidEmpty++
		case s.UUIDKind == sk12UUIDBlank:
			c.uuidBlank++
		default:
			c.linksBySlashes[s.Slashes[i]]++
		}
		if !s.UploadOff[i] {
			c.tokenCarriers++
		}
	}
	if skipWarned && uploadWarned {
		c.warnMixes++
	}

	// The domains this sample's routing map holds: every generated binding and
	// every orphan-owned row, exactly the rows the fixture inserts.
	routed := make(map[string]bool, len(s.Env.Bound)+len(bindings))
	for _, b := range s.Env.Bound {
		routed[b.Domain] = true
	}
	for _, b := range bindings {
		routed[b.domain] = true
	}
	for _, d := range sk12HeaderDomains(mimeTo) {
		if routed[d] {
			c.mimeRouted++
			break
		}
	}
	if orphanForged {
		c.mimeOrphans++
	}

	silent := 0
	orphanAddrs := 0
	for _, r := range rcpts {
		if !r.routable {
			silent++
			continue
		}
		if r.key.orphan() {
			orphanAddrs++
		}
	}
	c.silentSkips += silent

	delivered, skippedGroups, warnings := 0, 0, 0
	for _, g := range groups {
		switch {
		case g.key.orphan():
			c.orphanGroups++
			skippedGroups++
			warnings += len(g.addrs)
		case g.key.appIdx == noSenderIdx:
			c.noSenderGroups++
			skippedGroups++
		default:
			delivered++
		}
	}
	c.orphanWarnings += warnings
	c.delivered += delivered
	if orphanAddrs > warnings {
		c.dedupedOrphans++
	}
	if len(groups) == 0 {
		c.nothingResolved++
	}
	if delivered > 0 && (silent > 0 || skippedGroups > 0) {
		c.mixed++
	}
}

// report logs the tally and fails the test when a load-bearing branch was never
// reached, which would mean the property held only because nothing happened.
func (c *sk12Coverage) report(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Logf("branch coverage over %d samples: silent_skips=%d delivered=%d orphan_groups=%d "+
		"orphan_warnings=%d deduped_orphans=%d no_sender_groups=%d nothing_resolved=%d mixed=%d",
		c.samples, c.silentSkips, c.delivered, c.orphanGroups, c.orphanWarnings,
		c.dedupedOrphans, c.noSenderGroups, c.nothingResolved, c.mixed)
	t.Logf("dimension coverage over %d samples: no_upload=%d upload_failures=%d uuid_empty=%d "+
		"uuid_blank=%d links_by_trailing_slashes=%v token_carriers=%d warn_mixes=%d mime_routed=%d "+
		"mime_orphans=%d",
		c.samples, c.noUpload, c.uploadFailures, c.uuidEmpty, c.uuidBlank, c.linksBySlashes,
		c.tokenCarriers, c.warnMixes, c.mimeRouted, c.mimeOrphans)
	for _, branch := range []struct {
		name string
		n    int
	}{
		{"silently skipped recipients", c.silentSkips},
		{"delivered User_Keys", c.delivered},
		{"orphan-owned recipients", c.orphanWarnings},
		{"App_IDs with no registered Sender", c.noSenderGroups},
		{"mails where nothing resolved", c.nothingResolved},
		{"mails mixing a skip with a delivery", c.mixed},
		// the six Property 11 dimensions (2.35)
		{"deliveries through an App with no upload endpoint", c.noUpload},
		{"deliveries whose upload failed", c.uploadFailures},
		{"deliveries whose upload returned an empty uuid", c.uuidEmpty},
		{"deliveries whose upload returned a whitespace-only uuid", c.uuidBlank},
		{"browser-view links built from an upload_url with 2+ trailing slashes",
			c.linksBySlashes[2] + c.linksBySlashes[3]},
		{"deliveries through an App carrying a random upload_token", c.tokenCarriers},
		{"mails expecting a skip warning AND an upload-failure warning (F-120)", c.warnMixes},
		{"mails whose MIME headers name a routed domain", c.mimeRouted},
		{"mails whose MIME headers name an orphan-owned domain", c.mimeOrphans},
	} {
		if branch.n == 0 {
			t.Errorf("no sample reached %s; the property would hold vacuously", branch.name)
		}
	}
}

// ---------------------------------------------------------------------------
// the property
// ---------------------------------------------------------------------------

// TestHandleMailSkipSemanticsProperty is Property 12: the skip semantics of
// inbound routing — silent vs warning vs error.
//
// Validates: Requirements 8.4, 8.5, 8.10, 13.3, 13.4, 13.12
//
// Feature: multi-app-support, Property 12: 对于任意 envelope，对其中每个未能投递的地址：若该地址无法规范化、不含域名部分、或其域名不在内存路由映射中，则任何 Sender 与任何 Uploader 的调用次数不因该地址增加、不产生用户可见回执、且不输出任何告警级或错误级日志；若其域名归属 Orphan_App_ID，则恰好输出一条包含该 App_ID、该域名与「未配置该 App」原因的告警级日志且不向任何 App 投递；无论哪种跳过，同一封邮件其余地址的投递照常完成，且该封邮件的 SMTP 会话结果不因跳过而改变。
func TestHandleMailSkipSemanticsProperty(t *testing.T) {
	if sk12HandlerIsResultless == nil {
		t.Fatal("smtp.MailHandler binding is nil; the handler must be assignable to the result-less handler type")
	}
	cfgRoot := t.TempDir()
	dataRoot := t.TempDir()
	// The standard logger is process-global, so this test must not run in
	// parallel with anything that logs. The buffer is reset per sample, just
	// before HandleMail, so only the lines that ONE delivery produced are judged.
	logs := testutil.CaptureLogs(t)
	cov := &sk12Coverage{}

	properties := gopter.NewProperties(sk12Params())
	properties.Property("unroutable recipients are skipped silently, orphan-owned recipients warn once each, and a missing Sender errors once per App",
		prop.ForAll(func(s sk12Sample) string {
			return sk12Run(t, cfgRoot, dataRoot, s, logs, cov)
		}, sk12GenSample()))
	properties.TestingRun(t)
	cov.report(t)
}

// sk12Run builds the whole fixture for one sample, delivers the mail and returns
// the first violated expectation (or "" when the property held). t is used only
// as the embedded TB of sk12LeakRecorder, whose Errorf records instead of
// failing, so every verdict still reaches gopter as a counter-example.
func sk12Run(t *testing.T, cfgRoot, dataRoot string, s sk12Sample, logs *testutil.LogBuffer, cov *sk12Coverage) (failure string) {
	ctx := context.Background()

	// A panic in HandleMail is the only remaining way a skip could change the
	// SMTP session result (the handler itself returns nothing — see
	// sk12HandlerIsResultless), so it is reported as a falsification rather than
	// being allowed to abort the run.
	defer func() {
		if r := recover(); r != nil {
			failure = sk12Failf("HandleMail panicked, which would break the SMTP session: %v", r)
		}
	}()

	// --- (1) the configuration: 1..4 Apps, each with its own upload shape ----
	appIDs := sk12ResolveAppIDs(s.AppIDs[:s.NumApps])
	entries := make([]sk12AppJSON, s.NumApps)
	for i := range entries {
		entries[i] = sk12AppJSON{
			ID:                appIDs[i],
			Platform:          sk12Platforms[i%len(sk12Platforms)],
			MailDomain:        fmt.Sprintf("app%d.sk12.example", i),
			DefaultMailDomain: fmt.Sprintf("app%d.sk12.example", i),
			AppID:             fmt.Sprintf("cli-sk12-%d", i),
			AppSecret:         fmt.Sprintf("secret-sk12-%d", i),
			UploadURL:         sk12UploadBase(s, i),
			UploadToken:       sk12UploadToken(s, i),
		}
	}
	cfg, err := sk12LoadConfig(cfgRoot, dataRoot, entries)
	if err != nil {
		return sk12Failf("fixture: load config: %v", err)
	}
	if got := len(cfg.Apps()); got != s.NumApps {
		return sk12Failf("fixture: config carries %d Apps, want %d", got, s.NumApps)
	}

	// --- (2) owner slots -> configured User_Keys ------------------------------
	slotKeys := make([]sk12Key, s.Env.OwnerSlots)
	for i := 0; i < s.Env.OwnerSlots; i++ {
		ai := s.Slots[i].AppPick % s.NumApps
		slotKeys[i] = sk12Key{
			appID:  appIDs[ai],
			openID: s.OpenIDs[s.Slots[i].OpenPick%len(s.OpenIDs)],
			appIdx: ai,
		}
	}
	noSenderIdx := -1
	if s.NoSenderPick >= 0 {
		noSenderIdx = s.NoSenderPick % s.NumApps
	}

	// --- (3) the wire recipients, the MIME headers and the expected groups ---
	rcpts, orphanBindings := sk12BuildRcpts(s, slotKeys)
	groups := sk12BuildGroups(rcpts)
	mimeTo, orphanForged := sk12MIMETo(s.MIME, orphanBindings)
	cov.observe(s, rcpts, groups, noSenderIdx, orphanBindings, mimeTo, orphanForged)

	// --- (4) the database: every generated binding plus the orphan-owned rows --
	database, err := db.New(cfg)
	if err != nil {
		return sk12Failf("fixture: db.New: %v", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		return sk12Failf("fixture: migrate: %v", err)
	}
	for _, b := range s.Env.Bound {
		own := slotKeys[b.OwnerIdx]
		if err := database.InsertDomain(ctx, b.Domain, own.appID, own.openID); err != nil {
			return sk12Failf("fixture: InsertDomain(%s -> %s): %v", b.Domain, own, err)
		}
	}
	// Orphan bindings are ordinary `domain_user` rows: Init loads them like any
	// other, which is what makes an orphaned domain a ROUTED group that must warn
	// rather than an unbound domain that must stay silent (requirement 4.9).
	for _, b := range orphanBindings {
		if err := database.InsertDomain(ctx, b.domain, b.key.appID, b.key.openID); err != nil {
			return sk12Failf("fixture: InsertDomain(orphan %s -> %s): %v", b.domain, b.key, err)
		}
	}

	// --- (5) the IO core, one fake Sender / Uploader per App -----------------
	o := NewWithRegistry(cfg, database, NewAppRegistry())
	o.SetContexts(ctx)
	if err := o.Init(ctx); err != nil {
		return sk12Failf("fixture: Init: %v", err)
	}
	journal := &sk12Journal{}
	uploaders := make([]*fakeUploader, s.NumApps)
	for i := range entries {
		if i == noSenderIdx {
			// Deliberately NOT registered: the configured-but-unregistered case
			// requirement 8.8 / 13.5 puts at ERROR level. Nothing else changes,
			// so any delivery observed for this App would be another App's Sender
			// standing in for it.
			continue
		}
		app, ok := cfg.App(appIDs[i])
		if !ok {
			return sk12Failf("fixture: app %q absent from the loaded configuration", appIDs[i])
		}
		if msg := sk12CheckUploadConfig(s, i, app); msg != "" {
			return msg
		}
		// The startup wiring builds an Uploader only for an App whose upload
		// endpoint is configured; any other App's runtime carries a genuine nil
		// interface (requirements 8.6, 11.3), and the fixture mirrors that.
		var up Uploader
		if app.HasUpload() {
			uploaders[i] = &fakeUploader{uuid: sk12UUIDFor(s.UUIDKind)}
			if s.UploadFails[i] {
				uploaders[i].err = sk12UploadErr
			}
			up = uploaders[i]
		}
		rt := &AppRuntime{
			App:      app,
			Sender:   &sk12Sender{appIdx: i, journal: journal},
			Uploader: up,
		}
		if err := o.Registry().Register(rt); err != nil {
			return sk12Failf("fixture: register app %q: %v", appIDs[i], err)
		}
	}

	// --- (6) deliver, judging only the lines THIS delivery produced ----------
	logs.Reset()
	o.HandleMail(sk12Mail(rcpts, mimeTo))
	warnLines, errLines := logs.Warnings(), logs.Errors()

	// --- (7) assertions ------------------------------------------------------
	if msg := sk12CheckLogs(s, groups, noSenderIdx, warnLines, errLines); msg != "" {
		return msg
	}
	if msg := sk12CheckDeliveries(s, groups, noSenderIdx, journal, uploaders); msg != "" {
		return msg
	}
	return sk12CheckNoTokenLeak(t, s, logs.Output(), journal)
}

// sk12CheckUploadConfig asserts the loaded snapshot of App i carries exactly its
// OWN drawn upload shape: its own `upload_url` (trailing slashes included —
// only the link composition strips them) and its own random `upload_token`, or
// neither for an App drawn with no upload endpoint (requirements 2.5, 8.6, 11.2).
// The token is compared, never printed.
func sk12CheckUploadConfig(s sk12Sample, i int, app config.App) string {
	if want := sk12UploadBase(s, i); app.UploadURL != want {
		return sk12Failf("fixture: app %d loaded with upload_url %q, want its own %q", i, app.UploadURL, want)
	}
	if app.UploadToken.Reveal() != sk12UploadToken(s, i) {
		return sk12Failf("fixture: app %d loaded with an upload_token (len %d) other than its own drawn one (len %d)",
			i, len(app.UploadToken.Reveal()), len(sk12UploadToken(s, i)))
	}
	if app.HasUpload() == s.UploadOff[i] {
		return sk12Failf("fixture: app %d HasUpload() = %v, but it was drawn with upload_off=%v",
			i, app.HasUpload(), s.UploadOff[i])
	}
	return ""
}

// sk12MIMETo renders the MIME-header dimension into the one MIME recipient
// header ParsedMail exposes: the generated To, Cc and Bcc bodies, plus — when the
// spec asks for it and the sample has an orphan-owned domain — one forged
// address on such a domain. It reports whether that forge was added.
func sk12MIMETo(spec sk12MIMESpec, bindings []sk12Binding) (to string, orphanForged bool) {
	var parts []string
	for _, h := range []string{spec.Headers.To, spec.Headers.Cc, spec.Headers.Bcc} {
		if strings.TrimSpace(h) != "" {
			parts = append(parts, h)
		}
	}
	if spec.OrphanForge >= 0 && len(bindings) > 0 {
		b := bindings[spec.OrphanForge%len(bindings)]
		forged := sk12ForgedOrphanLocal + "@" + b.domain
		// Splice it among the generated addresses rather than always last.
		at := spec.OrphanForge % (len(parts) + 1)
		parts = append(parts[:at], append([]string{forged}, parts[at:]...)...)
		orphanForged = true
	}
	return strings.Join(parts, ", "), orphanForged
}

// sk12HeaderDomains returns the lowercased domain part of every address in a
// rendered address-list header, "Name <addr>" and bare forms alike. It is a
// coverage helper only (which header addresses sit on a routed domain), so it
// is deliberately simple and never feeds an assertion's expected value.
func sk12HeaderDomains(header string) []string {
	var out []string
	for _, part := range strings.Split(header, ",") {
		addr := part
		if lt := strings.LastIndex(addr, "<"); lt >= 0 {
			addr = addr[lt+1:]
			if gt := strings.IndexByte(addr, '>'); gt >= 0 {
				addr = addr[:gt]
			}
		}
		addr = strings.ToLower(strings.TrimSpace(addr))
		if d := sk12DomainOf(addr); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// sk12Mail builds the delivered message. Its MIME To is the generated,
// envelope-conflicting header list (sk12MIMETo): routing must use the envelope
// RCPT TO list only (requirement 8.1), so a header address on a bound, an
// orphan-owned or an unregistered App's domain would surface as an extra
// delivery, warning or error in the exact comparisons below.
func sk12Mail(rcpts []sk12Rcpt, mimeTo string) *smtp.ParsedMail {
	return &smtp.ParsedMail{
		From:    sk12From,
		To:      mimeTo,
		Subject: "sk12 subject",
		Text:    "sk12 plain body",
		HTML:    "<p>sk12 html body</p>",
		Attachments: []smtp.Attachment{
			{Filename: sk12AttachA, Content: []byte("aaa")},
			{Filename: sk12AttachB, Content: []byte("bb")},
		},
		Envelope: smtp.Envelope{MailFrom: sk12From, Rcpts: sk12RawRcpts(rcpts)},
	}
}

// sk12CheckLogs is the three-way distinction itself: the warning-level and the
// error-level lines of this delivery must match the expected multisets EXACTLY,
// field for field.
//
// Because the comparison is exact in both directions, it simultaneously asserts
//
//   - one warning per orphan-owned ADDRESS, naming that App_ID, that domain and
//     the "App not configured" reason (requirements 8.5, 13.4);
//   - one error per configured App_ID with no registered Sender, naming that
//     App_ID and the target open_id (requirement 8.8);
//   - one upload-failure warning per DELIVERED User_Key of an App whose upload
//     fails, naming that App_ID, the open_id and the hit domains — and none for
//     a skipped User_Key, whose delivery (and so whose upload) never starts
//     (requirements 8.9, 11.4; design.md §5 F-120: the warning level carries two
//     categories since the upload-failure dimension exists, and BOTH are
//     expected exactly — the skip-warning expectation is unchanged);
//   - and — the load-bearing negative — that a silently skipped recipient
//     contributes NOTHING at either level, since any extra line would make the
//     multisets differ (requirements 8.4, 13.3, 8.10).
func sk12CheckLogs(s sk12Sample, groups []*sk12Group, noSenderIdx int, warnings, errors []string) string {
	wantWarn := make(map[string]int)
	wantErr := make(map[string]int)
	for _, g := range groups {
		switch {
		case g.key.orphan():
			for _, addr := range g.addrs {
				wantWarn[sk12WarnKey(g.key, sk12DomainOf(addr))]++
			}
		case g.key.appIdx == noSenderIdx:
			wantErr[sk12ErrKey(g.key, g.addrs)]++
		case sk12UploadsFail(s, g.key.appIdx):
			// Delivered, through an App whose upload fails (F-120).
			wantWarn[sk12UploadWarnKey(g.key, g.addrs)]++
		}
	}
	if msg := sk12DiffCounts("warning", sk12GotWarnKeys(warnings), wantWarn, warnings); msg != "" {
		return msg
	}
	return sk12DiffCounts("error", sk12GotErrKeys(errors), wantErr, errors)
}

// sk12CheckDeliveries asserts the outbound side of every skip category: a skipped
// User_Key receives no Sender call and triggers no upload, the unregistered App
// is not served by anyone else's Sender, and every remaining User_Key is
// delivered exactly once (requirements 8.4, 8.5, 8.10, 13.12).
func sk12CheckDeliveries(s sk12Sample, groups []*sk12Group, noSenderIdx int, journal *sk12Journal, uploaders []*fakeUploader) string {
	wantCards := make([]int, s.NumApps)
	wantFiles := make([]int, s.NumApps)
	delivered := make([]int, s.NumApps)

	for _, g := range groups {
		skipped := g.key.orphan() || g.key.appIdx == noSenderIdx
		if skipped {
			// A skipped User_Key must receive nothing at all. Orphan keys have no
			// configured App at all, so their only observable footprint would be a
			// send through some OTHER App's Sender — which the per-App totals below
			// would also catch.
			if g.key.orphan() {
				continue
			}
			cards := journal.forTarget(g.key.appIdx, g.key.openID, sk12KindCard)
			texts := journal.forTarget(g.key.appIdx, g.key.openID, sk12KindText)
			files := journal.forTarget(g.key.appIdx, g.key.openID, sk12KindFile)
			if n := len(cards) + len(texts) + len(files); n != 0 {
				return sk12Failf("User_Key %s has no registered Sender but received %d send(s)", g.key, n)
			}
			continue
		}

		cards := journal.forTarget(g.key.appIdx, g.key.openID, sk12KindCard)
		texts := journal.forTarget(g.key.appIdx, g.key.openID, sk12KindText)
		files := journal.forTarget(g.key.appIdx, g.key.openID, sk12KindFile)
		if len(cards) != 1 {
			return sk12Failf("User_Key %s received %d card send(s), want exactly 1 "+
				"(the other addresses of the mail must be delivered as usual)", g.key, len(cards))
		}
		if len(texts) != 0 {
			return sk12Failf("User_Key %s received %d text fallback(s), want 0 (the card send succeeded)",
				g.key, len(texts))
		}
		if len(files) != 2 || files[0].name != sk12AttachA || files[1].name != sk12AttachB {
			names := make([]string, len(files))
			for i, f := range files {
				names[i] = f.name
			}
			return sk12Failf("User_Key %s received files %v, want [%s %s]",
				g.key, names, sk12AttachA, sk12AttachB)
		}
		// The browser-view link of the card: exactly `<upload_url without its
		// trailing slashes>/mail/<uuid>` for an App whose upload succeeded with
		// the normal uuid, and none at all otherwise (requirements 8.6, 11.3,
		// 11.4, 11.5). rt11DecodeCard (route_test.go) reads the open_url
		// buttons out of the Card 2.0 JSON.
		_, urls, err := rt11DecodeCard(cards[0].payload)
		if err != nil {
			return sk12Failf("User_Key %s card is not decodable JSON: %v", g.key, err)
		}
		if want := sk12WantViewURL(s, g.key.appIdx); want == "" {
			if len(urls) != 0 {
				return sk12Failf("User_Key %s card carries browser-view link(s) %v, want none "+
					"(upload_off=%v upload_fails=%v uuid_kind=%d)", g.key, urls,
					s.UploadOff[g.key.appIdx], s.UploadFails[g.key.appIdx], s.UUIDKind)
			}
		} else if len(urls) != 1 || urls[0] != want {
			return sk12Failf("User_Key %s card carries browser-view link(s) %v, want exactly [%s] "+
				"(upload_url %q)", g.key, urls, want, sk12UploadBase(s, g.key.appIdx))
		}
		wantCards[g.key.appIdx]++
		wantFiles[g.key.appIdx] += 2
		delivered[g.key.appIdx]++
	}

	// Per-App totals: the per-target counts above cannot rule out a delivery to a
	// User_Key that was skipped or never a recipient at all; these can.
	for i := 0; i < s.NumApps; i++ {
		for _, c := range []struct {
			kind sk12Kind
			want int
		}{
			{sk12KindCard, wantCards[i]},
			{sk12KindText, 0},
			{sk12KindFile, wantFiles[i]},
		} {
			if got := journal.countKind(i, c.kind); got != c.want {
				return sk12Failf("app %d Sender received %d %s call(s), want %d; a skipped address must "+
					"not add a send and must not be served by another App's Sender", i, got, c.kind, c.want)
			}
		}
		// One upload per DELIVERED User_Key: a skipped address must not consume
		// this App's uploader either (requirements 8.4, 8.5). "No uploader" has
		// two causes since the no-upload dimension exists, and each keeps its
		// own judgement (design.md §5 F-120):
		switch {
		case i == noSenderIdx:
			// Not registered at all: no runtime, so nothing may be delivered.
			if uploaders[i] != nil {
				return sk12Failf("fixture: app %d is unregistered yet has a fake uploader", i)
			}
			if delivered[i] != 0 {
				return sk12Failf("app %d has no registered runtime yet %d delivery/deliveries were expected",
					i, delivered[i])
			}
		case s.UploadOff[i]:
			// Registered with a nil Uploader: no upload can be attempted, while
			// every delivery above still happened in full and carried no link
			// (requirements 8.6, 11.3).
			if uploaders[i] != nil {
				return sk12Failf("fixture: app %d configures no upload endpoint yet has a fake uploader", i)
			}
		default:
			// Whether the upload succeeded or failed: one attempt per delivered
			// User_Key, never retried (requirement 11.4).
			if uploaders[i] == nil {
				return sk12Failf("fixture: app %d configures an upload endpoint but has no fake uploader", i)
			}
			if got := uploaders[i].count(); got != delivered[i] {
				return sk12Failf("app %d uploader was called %d time(s), want %d (one per delivered "+
					"User_Key, never retried; upload_fails=%v)", i, got, delivered[i], s.UploadFails[i])
			}
		}
	}

	// Requirement 8.10: when no recipient resolved, nothing is delivered at all
	// and no receipt is produced. Stated separately from the per-App totals so a
	// regression names the requirement it broke.
	if len(groups) == 0 && journal.total() != 0 {
		return sk12Failf("no recipient resolved to an (App_ID, open_id) yet %d outbound call(s) were made; "+
			"the mail must produce no delivery and no receipt", journal.total())
	}
	return ""
}

// sk12LeakRecorder is a testing.TB whose Errorf records instead of failing. It
// hands the verdict of the real, exported testutil.AssertNoSecretSubstring back
// to gopter as a counter-example string instead of failing the test outside the
// property's reporting. Everything else goes to the embedded TB.
type sk12LeakRecorder struct {
	testing.TB
	reports []string
}

func (r *sk12LeakRecorder) Errorf(format string, args ...any) {
	r.reports = append(r.reports, fmt.Sprintf(format, args...))
}

// sk12CheckNoTokenLeak applies requirement 14.4's 8-byte window judgement to the
// random `upload_token` of every App that configures one, over everything this
// delivery logged at ANY level (the skip warnings and errors, the upload-failure
// warnings) and every card it sent — the only surfaces a token could reach from
// this code path. The tokens are drawn by testutil.GenSecret on pairwise
// disjoint alphabets, so a hit is a leak, never a coincidence. No text fallback
// is ever sent in this property (every Sender call succeeds), so there is no
// third surface.
func sk12CheckNoTokenLeak(t testing.TB, s sk12Sample, logOutput string, journal *sk12Journal) string {
	var tokens []string
	for i := 0; i < s.NumApps; i++ {
		if tok := sk12UploadToken(s, i); tok != "" {
			tokens = append(tokens, tok)
		}
	}
	if len(tokens) == 0 {
		return ""
	}
	rec := &sk12LeakRecorder{TB: t}
	testutil.AssertNoSecretSubstring(rec, logOutput, tokens...)
	for _, card := range journal.payloads(sk12KindCard) {
		testutil.AssertNoSecretSubstringJSON(rec, card, tokens...)
	}
	if len(rec.reports) != 0 {
		return sk12Failf("an upload_token reached the delivery's log output or a card:\n%s",
			strings.Join(rec.reports, "\n"))
	}
	return ""
}
