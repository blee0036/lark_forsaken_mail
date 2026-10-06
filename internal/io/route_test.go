package io

// route_test.go owns Property 11 of the multi-app-support design: inbound
// ROUTE PARTITION and SINGLE DELIVERY.
//
// One generated mail carries one envelope RCPT TO list, a set of deliberately
// CONFLICTING MIME To/Cc/Bcc addresses, 1..4 Apps — each with its own fake
// Sender, its own fake Uploader, its own `upload_url` (with 0..3 trailing
// slashes) and its own `upload_token`, some Apps with no upload configured at
// all and some whose upload fails — and an upload `uuid` that is either normal,
// empty or whitespace-only. For every such sample the property asserts:
//
//   - every recipient whose domain is in the routing map lands in ITS owner's
//     group, deduplicated and in first-seen envelope order;
//   - every User_Key that survives block filtering is delivered EXACTLY once;
//   - groups are delivered in App_ID ascending order, and within one App_ID in
//     first-hit order;
//   - the Sender, the language, the three block lists and the upload
//     configuration of a delivery all come from THAT group's App — never from
//     another App and never from the same open_id under another App_ID;
//   - one App's failure (card send or upload) changes nothing for the others,
//     and a failed upload is not retried;
//   - the in-memory routing map matches every `domain_user` row loaded at
//     startup, row for row, orphan-owned rows included;
//   - the browser-view link is exactly `<upload_url without trailing slashes>
//     /mail/<uuid>`, and the button is omitted when the uuid is empty or
//     whitespace-only or when the composed link is not http(s);
//   - an App with no upload configured attempts no upload and omits the button
//     from BOTH the card and the text fallback, while body and attachments are
//     delivered as usual;
//   - a User_Key with no stored language preference is rendered in
//     Global_Config's `default_lang` and no `user_settings` row is created.
//
// Validates: Requirements 4.9, 8.1, 8.2, 8.3, 8.6, 8.7, 8.11, 11.1, 11.2, 11.3,
// 11.4, 11.5, 11.7, 12.5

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

// rt11MinSuccessfulTests is the number of samples the property must survive.
// Each sample writes a configuration document, opens a fresh SQLite file, runs
// the whole migration and delivers one mail, so the count stays at the design's
// floor of 100 rather than being raised.
const rt11MinSuccessfulTests = 100

// rt11MaxApps is the upper bound on the generated App count (the task's 1..4).
// The generator always draws this many App specs and owner-slot specs and the
// sample uses a prefix of them, so a draw is never discarded for being too
// short.
const rt11MaxApps = 4

const (
	// rt11GreetDomain is the top-level `mail_domain` (the SMTP greeting host
	// only). No App uses it, so it can never be mistaken for a routing source.
	rt11GreetDomain = "greet.rt11.example"

	// rt11DecoyApp owns the DECOY user data: for every delivered open_id the
	// fixture stores a zh language preference plus receiver/sender blocks under
	// this App_ID, which is deliberately absent from the configuration. Any
	// implementation that keyed a language or block read on open_id alone would
	// pick these up and either render the wrong language or suppress the whole
	// delivery (requirements 8.7, 12.5).
	rt11DecoyApp = "rt11-decoy"

	// rt11OrphanApp / rt11OrphanUser / rt11OrphanDomain are one extra
	// `domain_user` row owned by an App_ID that is NOT in the configuration.
	// Init must load it like any other row (requirement 4.9), which is what makes
	// the "routing map equals every row" assertion non-trivial. The domain is
	// outside every generator pool, so it is never a recipient here.
	rt11OrphanApp    = "rt11-orphan"
	rt11OrphanUser   = "ou_rt11_orphan"
	rt11OrphanDomain = "orphan.rt11.example"

	// The MIME From of every generated mail, plus the address and domain it
	// normalizes to. They are the targets of the sender / sender-domain blocks.
	rt11From       = "Ext Sender <spammer@ext.example>"
	rt11SenderAddr = "spammer@ext.example"
	rt11SenderDom  = "ext.example"

	// rt11UUID is the "normal" upload uuid; the other two uuid shapes are the
	// empty string and a whitespace-only string.
	rt11UUID = "uuid-rt11-abc"

	// The two attachments every mail carries. They are far below both the SMTP
	// and the platform size limits, so "body and attachments are delivered as
	// usual" is a statement about exactly these two file sends.
	rt11AttachA = "rt11-a.txt"
	rt11AttachB = "rt11-b.bin"

	// rt11LangZH is the language stored for the User_Keys whose spec sets a
	// preference. Global_Config's default_lang is EN, so the two are always
	// distinguishable in the rendered receipt.
	rt11LangZH = "zh"
)

// rt11Platforms is cycled over the generated Apps so a sample mixes feishu and
// lark Apps. Every App still gets its own Lark app_id, so the (platform,
// Lark_App_ID) uniqueness rule holds regardless of the cycle.
var rt11Platforms = []string{config.PlatformFeishu, config.PlatformLark}

// rt11ForgedLocals are the local-part prefixes testutil's MIME-header generator
// draws from. They are disjoint from the envelope's local parts, so finding one
// in a receipt proves routing consulted the MIME headers (requirement 8.1).
var rt11ForgedLocals = []string{"victim@", "carol@", "spoofed@", "forged@"}

// Upload configuration shapes drawn per App. Only the http/https shapes can
// produce a browser-view button; the other two exist to prove that a composed
// link which is not http(s) is dropped (requirement 11.7) and that an App with
// no upload configured neither uploads nor shows a button (requirements 8.6,
// 11.3).
const (
	rt11UploadNone       = iota // upload_url and upload_token both absent
	rt11UploadHTTPS             // https://... — button expected
	rt11UploadHTTP              // http://...  — button expected
	rt11UploadNonHTTP           // ftp://...   — link rejected, button omitted
	rt11UploadSchemeless        // host only   — link rejected, button omitted
)

// The three uuid shapes of the task's `uuid ∈ {正常, 空串, 全空白}`.
const (
	rt11UUIDNormal = iota
	rt11UUIDEmpty
	rt11UUIDBlank
)

// The block shapes drawn per owner slot. They cover "nothing blocked", the
// partial receiver block (requirement 6.1) and both sender block categories
// (requirement 6.2), each keyed on the FULL User_Key.
const (
	rt11BlockNone         = iota
	rt11BlockReceiverHead // block the group's FIRST hit address
	rt11BlockSenderAddr   // block the MIME From address
	rt11BlockSenderDomain // block the MIME From domain
)

// rt11Failf builds the non-empty string a gopter check function returns to
// falsify the property. An empty string means the property held for the sample.
func rt11Failf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// rt11Params returns the gopter parameters for this file.
func rt11Params() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = rt11MinSuccessfulTests
	return params
}

// ---------------------------------------------------------------------------
// the generated sample
// ---------------------------------------------------------------------------

// rt11AppSpec is one App's generated shape: how its upload endpoint is
// configured, how many trailing slashes its `upload_url` carries, and which of
// its two failure modes are armed.
type rt11AppSpec struct {
	UploadKind  int
	Slashes     int
	UploadFails bool
	CardFails   bool
}

// rt11SlotSpec maps one of testutil's owner slots onto a real User_Key and says
// what user-scoped data that key owns.
type rt11SlotSpec struct {
	// AppPick / OpenPick are reduced modulo the sample's App count and open_id
	// pool, so a slot can share an App with another slot, share an open_id with
	// another slot, or (deliberately) resolve to the very same User_Key.
	AppPick  int
	OpenPick int
	// LangSet stores a zh preference for this User_Key; when false the key has no
	// row at all and must be rendered in default_lang (requirement 12.5).
	LangSet bool
	// Block is one of the rt11Block* shapes.
	Block int
}

// rt11Sample is one complete generated scenario.
type rt11Sample struct {
	Env      testutil.Envelope
	Headers  testutil.MIMEHeaders
	NumApps  int
	AppIDs   []string
	OpenIDs  []string
	Apps     []rt11AppSpec
	Slots    []rt11SlotSpec
	UUIDKind int
}

// String keeps a counter-example readable: the full Envelope would otherwise
// dominate the failure output.
func (s rt11Sample) String() string {
	return fmt.Sprintf("{apps=%d rcpts=%d slots=%d uuidKind=%d appIDs=%v openIDs=%v appSpecs=%+v slotSpecs=%+v}",
		s.NumApps, len(s.Env.Rcpts), s.Env.OwnerSlots, s.UUIDKind,
		s.AppIDs[:s.NumApps], s.OpenIDs, s.Apps[:s.NumApps], s.Slots[:s.Env.OwnerSlots])
}

// rt11GenAppSpec draws one App's upload shape and failure arming. Weights keep
// "upload configured and working" the common case while leaving every other
// branch frequent enough to appear in a 100-sample run.
func rt11GenAppSpec() gopter.Gen {
	return gopter.CombineGens(
		// Every upload shape stays frequent; the two http(s) shapes are weighted
		// slightly higher because they are the only ones that can render a
		// browser-view button, and that branch must be reached in every run.
		gen.Weighted([]gen.WeightedGen{
			{Weight: 2, Gen: gen.Const(rt11UploadNone)},
			{Weight: 3, Gen: gen.Const(rt11UploadHTTPS)},
			{Weight: 3, Gen: gen.Const(rt11UploadHTTP)},
			{Weight: 2, Gen: gen.Const(rt11UploadNonHTTP)},
			{Weight: 2, Gen: gen.Const(rt11UploadSchemeless)},
		}),
		gen.IntRange(0, 3), // 0..3 trailing slashes on upload_url
		gen.Weighted([]gen.WeightedGen{ // UploadFails
			{Weight: 4, Gen: gen.Const(false)},
			{Weight: 1, Gen: gen.Const(true)},
		}),
		gen.Weighted([]gen.WeightedGen{ // CardFails
			{Weight: 3, Gen: gen.Const(false)},
			{Weight: 1, Gen: gen.Const(true)},
		}),
	).Map(func(vals []interface{}) rt11AppSpec {
		return rt11AppSpec{
			UploadKind:  vals[0].(int),
			Slashes:     vals[1].(int),
			UploadFails: vals[2].(bool),
			CardFails:   vals[3].(bool),
		}
	})
}

// rt11GenSlotSpec draws one owner slot's App / open_id selectors and its
// user-scoped data.
func rt11GenSlotSpec() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.Bool(),
		gen.Weighted([]gen.WeightedGen{
			{Weight: 5, Gen: gen.Const(rt11BlockNone)},
			{Weight: 3, Gen: gen.Const(rt11BlockReceiverHead)},
			{Weight: 2, Gen: gen.Const(rt11BlockSenderAddr)},
			{Weight: 2, Gen: gen.Const(rt11BlockSenderDomain)},
		}),
	).Map(func(vals []interface{}) rt11SlotSpec {
		return rt11SlotSpec{
			AppPick:  vals[0].(int),
			OpenPick: vals[1].(int),
			LangSet:  vals[2].(bool),
			Block:    vals[3].(int),
		}
	})
}

// rt11GenSample assembles the whole scenario. The App_ID and open_id draws come
// from the shared identity generators, so this property exercises the same
// identity space as every other property (App_ID landmarks and prefix pairs, and
// a three-value open_id pool that makes cross-App open_id collisions frequent).
func rt11GenSample() gopter.Gen {
	return gopter.CombineGens(
		testutil.GenEnvelope(),
		testutil.GenMIMEHeaders(),
		gen.IntRange(1, rt11MaxApps),
		gen.SliceOfN(rt11MaxApps, testutil.GenAppID()),
		gen.SliceOfN(rt11MaxApps, testutil.GenOpenID()),
		gen.SliceOfN(rt11MaxApps, rt11GenAppSpec()),
		gen.SliceOfN(rt11MaxApps, rt11GenSlotSpec()),
		// The normal uuid carries twice the weight of each degenerate shape, so
		// the "link rendered" branch is reached in every run while the empty and
		// whitespace-only uuids stay frequent.
		gen.Weighted([]gen.WeightedGen{
			{Weight: 3, Gen: gen.Const(rt11UUIDNormal)},
			{Weight: 1, Gen: gen.Const(rt11UUIDEmpty)},
			{Weight: 1, Gen: gen.Const(rt11UUIDBlank)},
		}),
	).Map(func(vals []interface{}) rt11Sample {
		return rt11Sample{
			Env:      vals[0].(testutil.Envelope),
			Headers:  vals[1].(testutil.MIMEHeaders),
			NumApps:  vals[2].(int),
			AppIDs:   vals[3].([]string),
			OpenIDs:  vals[4].([]string),
			Apps:     vals[5].([]rt11AppSpec),
			Slots:    vals[6].([]rt11SlotSpec),
			UUIDKind: vals[7].(int),
		}
	})
}

// ---------------------------------------------------------------------------
// per-App test doubles
// ---------------------------------------------------------------------------

// rt11Kind names the three outbound call shapes recorded in the journal.
type rt11Kind string

const (
	rt11KindCard rt11Kind = "card"
	rt11KindText rt11Kind = "text"
	rt11KindFile rt11Kind = "file"
)

// rt11Entry is one recorded outbound call. appIdx identifies WHICH App's Sender
// received it, which is how "delivered through this App's own Sender" is
// asserted (requirements 8.3, 11.1).
type rt11Entry struct {
	seq     int
	appIdx  int
	openID  string
	kind    rt11Kind
	payload string // card JSON or text body
	name    string // file name (rt11KindFile only)
}

// rt11Journal is the ONE ordered log every App's Sender writes to. A single
// shared journal (rather than per-Sender slices) is what makes the cross-App
// group ordering of requirement 8.2 observable: the relative order of two
// different Apps' sends only exists in a shared sequence.
type rt11Journal struct {
	mu      sync.Mutex
	entries []rt11Entry
}

func (j *rt11Journal) add(appIdx int, openID string, kind rt11Kind, payload, name string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = append(j.entries, rt11Entry{
		seq: len(j.entries), appIdx: appIdx, openID: openID,
		kind: kind, payload: payload, name: name,
	})
}

// forTarget returns the entries of one kind addressed to one (App, open_id)
// delivery target, in call order.
func (j *rt11Journal) forTarget(appIdx int, openID string, kind rt11Kind) []rt11Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []rt11Entry
	for _, e := range j.entries {
		if e.appIdx == appIdx && e.openID == openID && e.kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// countKind returns how many calls of one kind an App's Sender received in
// total, across every open_id. Comparing it with the per-target counts is what
// rules out a delivery to a User_Key that was never a recipient.
func (j *rt11Journal) countKind(appIdx int, kind rt11Kind) int {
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

// cardOrder returns the (App, open_id) targets of every card send in call
// order — the observable delivery order of the groups.
func (j *rt11Journal) cardOrder() []rt11Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []rt11Entry
	for _, e := range j.entries {
		if e.kind == rt11KindCard {
			out = append(out, e)
		}
	}
	return out
}

// rt11Sender is ONE App's Sender: it records into the shared journal under its
// own App index and can be armed to fail SendCard, which is the failure that
// must degrade to the text fallback for THIS App only (requirements 4.9, 8.11).
type rt11Sender struct {
	appIdx   int
	journal  *rt11Journal
	failCard bool
}

func (s *rt11Sender) SendText(_ context.Context, openID, text string) error {
	s.journal.add(s.appIdx, openID, rt11KindText, text, "")
	return nil
}

func (s *rt11Sender) SendCard(_ context.Context, openID, card string) error {
	s.journal.add(s.appIdx, openID, rt11KindCard, card, "")
	if s.failCard {
		return errors.New("rt11: send card failed")
	}
	return nil
}

func (s *rt11Sender) SendFile(_ context.Context, openID, name string, _ []byte) error {
	s.journal.add(s.appIdx, openID, rt11KindFile, "", name)
	return nil
}

// ---------------------------------------------------------------------------
// the fixture configuration document
// ---------------------------------------------------------------------------

// rt11AppJSON is one `apps[]` entry. upload_url / upload_token are omitted
// entirely for an App with no upload endpoint, so the document looks exactly
// like an operator's file rather than carrying empty strings.
type rt11AppJSON struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Platform          string `json:"platform"`
	MailDomain        string `json:"mail_domain"`
	DefaultMailDomain string `json:"default_mail_domain"`
	AppID             string `json:"app_id"`
	AppSecret         string `json:"app_secret"`
	UploadURL         string `json:"upload_url,omitempty"`
	UploadToken       string `json:"upload_token,omitempty"`
}

// rt11ConfigJSON is the whole document. No credential and no upload field is set
// at the top level, so nothing falls back and every App's upload configuration is
// its own (requirement 8.6).
type rt11ConfigJSON struct {
	DefaultLang string        `json:"default_lang"`
	DataDir     string        `json:"data_dir"`
	MailDomain  string        `json:"mail_domain"`
	Apps        []rt11AppJSON `json:"apps"`
}

// rt11UploadBase returns the i-th App's raw `upload_url` for its drawn shape,
// including the 0..3 trailing slashes. The host carries the App index so a
// browser-view link built from another App's base is immediately visible
// (requirement 11.2's "even if several Apps share one upload_url" is the weaker
// case; distinct bases make the mix-up detectable at all).
func rt11UploadBase(i int, spec rt11AppSpec) string {
	var base string
	switch spec.UploadKind {
	case rt11UploadHTTPS:
		base = fmt.Sprintf("https://view%d.rt11.example", i)
	case rt11UploadHTTP:
		base = fmt.Sprintf("http://view%d.rt11.example", i)
	case rt11UploadNonHTTP:
		base = fmt.Sprintf("ftp://view%d.rt11.example", i)
	case rt11UploadSchemeless:
		base = fmt.Sprintf("view%d.rt11.example", i)
	default: // rt11UploadNone
		return ""
	}
	return base + strings.Repeat("/", spec.Slashes)
}

// rt11ExpectButton reports whether a composed browser-view link of this upload
// shape can be rendered. It is an INDEPENDENT oracle: it decides from the shape
// the generator drew, not by calling the production URL validator.
func rt11ExpectButton(kind int) bool {
	return kind == rt11UploadHTTPS || kind == rt11UploadHTTP
}

// rt11UUIDFor returns the uuid the fake uploaders hand back for this sample.
func rt11UUIDFor(kind int) string {
	switch kind {
	case rt11UUIDEmpty:
		return ""
	case rt11UUIDBlank:
		return " \t "
	default:
		return rt11UUID
	}
}

// rt11ResolveAppIDs makes the drawn App_IDs unique (the configuration rejects a
// duplicate id) and keeps them clear of the decoy / orphan App_IDs, without
// discarding the draw: a collision is perturbed into a prefix-neighbour, which
// stays a valid App_ID and is exactly the shape the App_ID landmarks care about.
func rt11ResolveAppIDs(drawn []string) []string {
	used := map[string]bool{rt11DecoyApp: true, rt11OrphanApp: true}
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

// rt11LoadConfig writes the generated document to its own file with its own data
// directory and loads it through the public config.Load, so the App snapshots the
// delivery path reads are produced by the same pipeline a running bot uses.
func rt11LoadConfig(cfgRoot, dataRoot string, apps []rt11AppJSON) (*config.Config, error) {
	dataDir, err := os.MkdirTemp(dataRoot, "rt11-data-*")
	if err != nil {
		return nil, err
	}
	body, err := json.MarshalIndent(rt11ConfigJSON{
		DefaultLang: config.LangEN,
		DataDir:     filepath.ToSlash(dataDir),
		MailDomain:  rt11GreetDomain,
		Apps:        apps,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(cfgRoot, "rt11-config-*.json")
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

// rt11Key is a User_Key plus the index of the App that owns it, so an assertion
// can name both the App_ID and the fake Sender it must have used.
type rt11Key struct {
	appIdx int
	appID  string
	openID string
}

func (k rt11Key) String() string { return fmt.Sprintf("(app=%s open_id=%s)", k.appID, k.openID) }

// rt11Group is one expected delivery group.
type rt11Group struct {
	key       rt11Key
	spec      rt11SlotSpec
	firstHit  int      // envelope index of the first address that hit this key
	addrs     []string // every hit address, deduplicated, first-seen order
	kept      []string // addrs surviving the receiver block
	delivered bool     // false when the whole User_Key is skipped
}

// rt11BuildGroups derives the expected groups from the GENERATOR's declared
// routing outcome (EnvelopeRcpt.OwnerIdx / .Addr), never from the routing map or
// the implementation. Slots that resolve to the same User_Key merge into one
// group — a user reached through two of their own domains is still one delivery
// target (requirement 8.2) — and the merged group takes the user-scoped data of
// the lowest-numbered slot that produced it.
func rt11BuildGroups(s rt11Sample, slotKeys []rt11Key, slotSpec map[rt11Key]rt11SlotSpec) []*rt11Group {
	byKey := make(map[rt11Key]*rt11Group)
	seen := make(map[rt11Key]map[string]bool)
	var order []*rt11Group

	for i, r := range s.Env.Rcpts {
		if r.OwnerIdx < 0 {
			continue // not routable: unbound, unnormalizable or no domain part
		}
		key := slotKeys[r.OwnerIdx]
		g, ok := byKey[key]
		if !ok {
			g = &rt11Group{key: key, spec: slotSpec[key], firstHit: i}
			byKey[key] = g
			seen[key] = make(map[string]bool)
			order = append(order, g)
		}
		if seen[key][r.Addr] {
			continue // same address twice in the envelope — delivered once
		}
		seen[key][r.Addr] = true
		g.addrs = append(g.addrs, r.Addr)
	}

	for _, g := range order {
		switch g.spec.Block {
		case rt11BlockSenderAddr, rt11BlockSenderDomain:
			g.kept, g.delivered = nil, false
		case rt11BlockReceiverHead:
			g.kept = g.addrs[1:]
			g.delivered = len(g.kept) > 0
		default:
			g.kept, g.delivered = g.addrs, true
		}
	}

	// Expected delivery order: App_ID ascending, then first hit within one
	// App_ID (requirement 8.2). App_IDs are unique per sample, so the order is
	// total and the stable sort's tie-break never applies across Apps.
	sort.SliceStable(order, func(a, b int) bool {
		if order[a].key.appID != order[b].key.appID {
			return order[a].key.appID < order[b].key.appID
		}
		return order[a].firstHit < order[b].firstHit
	})
	return order
}

// ---------------------------------------------------------------------------
// card decoding
// ---------------------------------------------------------------------------

// rt11Card is the subset of the Card 2.0 envelope the assertions read.
type rt11Card struct {
	Body struct {
		Elements []json.RawMessage `json:"elements"`
	} `json:"body"`
}

// rt11Element is one card element. Absent fields decode to their zero value, so
// markdown blocks and buttons share one shape here.
type rt11Element struct {
	Tag       string `json:"tag"`
	Content   string `json:"content"`
	Behaviors []struct {
		Type       string `json:"type"`
		DefaultURL string `json:"default_url"`
	} `json:"behaviors"`
}

// rt11DecodeCard returns the concatenated markdown text of a card and the
// default URLs of its open_url buttons. Decoding (rather than substring-matching
// the raw JSON) is what lets the assertions state the receiver list and the
// browser-view link exactly.
func rt11DecodeCard(payload string) (text string, urls []string, err error) {
	var c rt11Card
	if err := json.Unmarshal([]byte(payload), &c); err != nil {
		return "", nil, err
	}
	var md []string
	for _, raw := range c.Body.Elements {
		var el rt11Element
		if err := json.Unmarshal(raw, &el); err != nil {
			return "", nil, err
		}
		if el.Tag == "markdown" {
			md = append(md, el.Content)
		}
		for _, b := range el.Behaviors {
			if b.Type == "open_url" {
				urls = append(urls, b.DefaultURL)
			}
		}
	}
	return strings.Join(md, "\n"), urls, nil
}

// ---------------------------------------------------------------------------
// the property
// ---------------------------------------------------------------------------

// rt11Coverage tallies which branches of the generated space the run actually
// reached. A property whose samples never delivered anything, never blocked a
// User_Key or never rendered a browser-view button would pass vacuously, so the
// counters are logged and the four load-bearing ones are asserted non-zero.
type rt11Coverage struct {
	mu sync.Mutex

	samples       int
	groups        int
	delivered     int
	skipped       int
	mergedSlots   int // two owner slots resolving to ONE User_Key
	multiApp      int // samples delivering to at least two different Apps
	buttons       int // groups whose receipt carries a browser-view button
	noUpload      int // groups whose App configures no upload endpoint
	unsafeLink    int // groups whose composed link is not http(s)
	blankUUID     int // groups whose upload returned an empty / blank uuid
	failedUpload  int // groups whose upload returned an error
	textFallbacks int // groups whose card send failed and degraded to text
	zhGroups      int
	enGroups      int
}

func (c *rt11Coverage) observe(s rt11Sample, appSpecs []rt11AppSpec, slotKeys []rt11Key, groups []*rt11Group) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.samples++
	c.groups += len(groups)
	// Two owner slots resolving to the same (App_ID, open_id) must merge into one
	// group, so more slots hit than groups formed is the merged case.
	hitSlots := make(map[int]bool, len(slotKeys))
	for _, r := range s.Env.Rcpts {
		if r.OwnerIdx >= 0 {
			hitSlots[r.OwnerIdx] = true
		}
	}
	if len(hitSlots) > len(groups) {
		c.mergedSlots++
	}
	apps := make(map[int]bool)
	for _, g := range groups {
		if !g.delivered {
			c.skipped++
			continue
		}
		c.delivered++
		apps[g.key.appIdx] = true
		spec := appSpecs[g.key.appIdx]
		switch {
		case spec.UploadKind == rt11UploadNone:
			c.noUpload++
		case spec.UploadFails:
			c.failedUpload++
		case s.UUIDKind != rt11UUIDNormal:
			c.blankUUID++
		case !rt11ExpectButton(spec.UploadKind):
			c.unsafeLink++
		default:
			c.buttons++
		}
		if spec.CardFails {
			c.textFallbacks++
		}
		if g.spec.LangSet {
			c.zhGroups++
		} else {
			c.enGroups++
		}
	}
	if len(apps) > 1 {
		c.multiApp++
	}
}

// report logs the tally and fails the test when a load-bearing branch was never
// reached, which would mean the property held only because nothing happened.
func (c *rt11Coverage) report(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Logf("branch coverage over %d samples: groups=%d delivered=%d skipped=%d merged_slots=%d "+
		"multi_app=%d buttons=%d no_upload=%d unsafe_link=%d blank_uuid=%d failed_upload=%d "+
		"text_fallbacks=%d zh=%d en=%d",
		c.samples, c.groups, c.delivered, c.skipped, c.mergedSlots, c.multiApp, c.buttons,
		c.noUpload, c.unsafeLink, c.blankUUID, c.failedUpload, c.textFallbacks,
		c.zhGroups, c.enGroups)
	for _, branch := range []struct {
		name string
		n    int
	}{
		{"delivered User_Keys", c.delivered},
		{"block-suppressed User_Keys", c.skipped},
		{"browser-view buttons", c.buttons},
		{"text fallbacks", c.textFallbacks},
	} {
		if branch.n == 0 {
			t.Errorf("no sample reached %s; the property would hold vacuously", branch.name)
		}
	}
}

// TestHandleMailRoutePartitionProperty is Property 11: route partition and
// single delivery.
//
// Validates: Requirements 4.9, 8.1, 8.2, 8.3, 8.6, 8.7, 8.11, 11.1, 11.2, 11.3,
// 11.4, 11.5, 11.7, 12.5
//
// Feature: multi-app-support, Property 11: 对于任意 envelope RCPT TO 列表（可含重复地址、无法规范化的地址、未绑定域名、归属多个不同 App 的域名）与任意与之冲突的 MIME To/Cc/Bcc 头，投递结果恰好是：每个「其域名在内存路由映射中存在」的地址被归入其 (App_ID, open_id) 组；每个通过屏蔽过滤的 User_Key 恰好被投递一次；组间顺序按 App_ID 字节序升序、同一 App_ID 内按首次命中顺序；组内地址按首次出现顺序去重；每次投递使用的 Sender、语言偏好、三类屏蔽名单与上传配置全部取自该组自己的 App_ID / User_Key，不使用任何其它 App 的实例或配置；任一 App 的投递失败或上传失败不改变其余 App 的投递行为，且失败的上传不被重试。
func TestHandleMailRoutePartitionProperty(t *testing.T) {
	cfgRoot := t.TempDir()
	dataRoot := t.TempDir()
	cov := &rt11Coverage{}

	properties := gopter.NewProperties(rt11Params())
	properties.Property("envelope routing partitions recipients and delivers each User_Key exactly once",
		prop.ForAll(func(s rt11Sample) string {
			return rt11Run(cfgRoot, dataRoot, s, cov)
		}, rt11GenSample()))
	properties.TestingRun(t)
	cov.report(t)
}

// rt11Run builds the whole fixture for one sample, delivers the mail and returns
// the first violated expectation (or "" when the property held).
func rt11Run(cfgRoot, dataRoot string, s rt11Sample, cov *rt11Coverage) string {
	ctx := context.Background()

	// --- (1) the configuration: 1..4 Apps, each with its own upload shape -----
	appIDs := rt11ResolveAppIDs(s.AppIDs[:s.NumApps])
	appSpecs := s.Apps[:s.NumApps]
	entries := make([]rt11AppJSON, s.NumApps)
	for i := range entries {
		base := rt11UploadBase(i, appSpecs[i])
		token := ""
		if base != "" {
			token = fmt.Sprintf("token-rt11-%d", i)
		}
		entries[i] = rt11AppJSON{
			ID:                appIDs[i],
			Name:              fmt.Sprintf("rt11 app %d", i),
			Platform:          rt11Platforms[i%len(rt11Platforms)],
			MailDomain:        fmt.Sprintf("app%d.rt11.example", i),
			DefaultMailDomain: fmt.Sprintf("app%d.rt11.example", i),
			AppID:             fmt.Sprintf("cli-rt11-%d", i),
			AppSecret:         fmt.Sprintf("secret-rt11-%d", i),
			UploadURL:         base,
			UploadToken:       token,
		}
	}
	cfg, err := rt11LoadConfig(cfgRoot, dataRoot, entries)
	if err != nil {
		return rt11Failf("fixture: load config: %v", err)
	}
	if got := len(cfg.Apps()); got != s.NumApps {
		return rt11Failf("fixture: config carries %d Apps, want %d", got, s.NumApps)
	}

	// --- (2) owner slots -> User_Keys ---------------------------------------
	slotKeys := make([]rt11Key, s.Env.OwnerSlots)
	slotSpec := make(map[rt11Key]rt11SlotSpec, s.Env.OwnerSlots)
	for i := 0; i < s.Env.OwnerSlots; i++ {
		sl := s.Slots[i]
		ai := sl.AppPick % s.NumApps
		key := rt11Key{appIdx: ai, appID: appIDs[ai], openID: s.OpenIDs[sl.OpenPick%len(s.OpenIDs)]}
		slotKeys[i] = key
		if _, dup := slotSpec[key]; !dup {
			slotSpec[key] = sl
		}
	}

	// --- (3) the database: every generated binding plus one orphan-owned row --
	database, err := db.New(cfg)
	if err != nil {
		return rt11Failf("fixture: db.New: %v", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		return rt11Failf("fixture: migrate: %v", err)
	}
	for _, b := range s.Env.Bound {
		own := slotKeys[b.OwnerIdx]
		if err := database.InsertDomain(ctx, b.Domain, own.appID, own.openID); err != nil {
			return rt11Failf("fixture: InsertDomain(%s -> %s): %v", b.Domain, own, err)
		}
	}
	if err := database.InsertDomain(ctx, rt11OrphanDomain, rt11OrphanApp, rt11OrphanUser); err != nil {
		return rt11Failf("fixture: InsertDomain(orphan): %v", err)
	}

	// --- (4) the IO core, one fake Sender / Uploader per App ----------------
	o := NewWithRegistry(cfg, database, NewAppRegistry())
	o.SetContexts(ctx)
	if err := o.Init(ctx); err != nil {
		return rt11Failf("fixture: Init: %v", err)
	}
	journal := &rt11Journal{}
	senders := make([]*rt11Sender, s.NumApps)
	uploaders := make([]*fakeUploader, s.NumApps)
	for i := range entries {
		app, ok := cfg.App(appIDs[i])
		if !ok {
			return rt11Failf("fixture: app %q absent from the loaded configuration", appIDs[i])
		}
		senders[i] = &rt11Sender{appIdx: i, journal: journal, failCard: appSpecs[i].CardFails}
		// A nil Uploader must be a genuine nil interface, so it is only built for
		// an App whose upload endpoint is configured (requirements 11.1, 11.3).
		var up Uploader
		if app.HasUpload() {
			uploaders[i] = &fakeUploader{uuid: rt11UUIDFor(s.UUIDKind)}
			if appSpecs[i].UploadFails {
				uploaders[i].err = errors.New("rt11: upload failed")
			}
			up = uploaders[i]
		}
		if err := o.Registry().Register(&AppRuntime{App: app, Sender: senders[i], Uploader: up}); err != nil {
			return rt11Failf("fixture: register app %q: %v", appIDs[i], err)
		}
	}

	// --- (5) the expected groups and the user-scoped data they own -----------
	groups := rt11BuildGroups(s, slotKeys, slotSpec)
	cov.observe(s, appSpecs, slotKeys, groups)
	if msg := rt11SeedUserData(ctx, database, groups); msg != "" {
		return msg
	}

	// Snapshot every probe key's language row BEFORE delivery, so "no
	// user_settings row is created" can be checked as a before/after equality
	// rather than as an absolute row count (requirement 12.5).
	probes := rt11ProbeKeys(appIDs, groups)
	before, msg := rt11SnapshotLang(ctx, database, probes)
	if msg != "" {
		return msg
	}

	// --- (6) deliver ---------------------------------------------------------
	mail := rt11Mail(s)
	o.HandleMail(mail)

	// --- (7) assertions -----------------------------------------------------
	if msg := rt11CheckRoutingMap(ctx, o, database); msg != "" {
		return msg
	}
	if msg := rt11CheckGroups(cfg, s, appSpecs, groups, journal); msg != "" {
		return msg
	}
	if msg := rt11CheckPerAppTotals(appSpecs, groups, journal); msg != "" {
		return msg
	}
	if msg := rt11CheckUploads(cfg, appIDs, appSpecs, groups, uploaders, o); msg != "" {
		return msg
	}
	if msg := rt11CheckOrder(appIDs, groups, journal); msg != "" {
		return msg
	}
	after, msg := rt11SnapshotLang(ctx, database, probes)
	if msg != "" {
		return msg
	}
	return rt11CheckLangRows(before, after)
}

// rt11Mail builds the delivered message. Routing must use the envelope RCPT TO
// list only, so the generated CONFLICTING MIME header addresses are all put into
// the one MIME recipient header ParsedMail exposes: if any of them influenced
// routing, a forged local part would surface in a receipt (requirement 8.1).
func rt11Mail(s rt11Sample) *smtp.ParsedMail {
	var mimeTo []string
	for _, h := range []string{s.Headers.To, s.Headers.Cc, s.Headers.Bcc} {
		if strings.TrimSpace(h) != "" {
			mimeTo = append(mimeTo, h)
		}
	}
	return &smtp.ParsedMail{
		From:    rt11From,
		To:      strings.Join(mimeTo, ", "),
		Subject: "rt11 subject",
		Text:    "rt11 plain body",
		HTML:    "<p>rt11 html body</p>",
		Attachments: []smtp.Attachment{
			{Filename: rt11AttachA, Content: []byte("aaa")},
			{Filename: rt11AttachB, Content: []byte("bb")},
		},
		Envelope: smtp.Envelope{MailFrom: rt11From, Rcpts: s.Env.RawRcpts()},
	}
}

// rt11SeedUserData stores each group's own language preference and block list
// entries under its FULL User_Key, plus the decoy copies under rt11DecoyApp for
// the same open_id. The decoys are the point: they are the data an
// implementation that keyed on open_id alone would read (requirements 8.7, 12.5).
func rt11SeedUserData(ctx context.Context, database *db.DB, groups []*rt11Group) string {
	for _, g := range groups {
		if g.spec.LangSet {
			if err := database.SetUserLang(ctx, g.key.appID, g.key.openID, rt11LangZH, db.LangSourceManual); err != nil {
				return rt11Failf("fixture: SetUserLang%s: %v", g.key, err)
			}
		}
		switch g.spec.Block {
		case rt11BlockReceiverHead:
			if err := database.InsertBlockReceiver(ctx, g.key.appID, g.key.openID, g.addrs[0]); err != nil {
				return rt11Failf("fixture: InsertBlockReceiver%s: %v", g.key, err)
			}
		case rt11BlockSenderAddr:
			if err := database.InsertBlockSender(ctx, g.key.appID, g.key.openID, rt11SenderAddr); err != nil {
				return rt11Failf("fixture: InsertBlockSender%s: %v", g.key, err)
			}
		case rt11BlockSenderDomain:
			if err := database.InsertBlockDomain(ctx, g.key.appID, g.key.openID, rt11SenderDom); err != nil {
				return rt11Failf("fixture: InsertBlockDomain%s: %v", g.key, err)
			}
		}

		// Decoys under an App_ID that is NOT configured: a zh language
		// preference, a sender block and a receiver block for every hit address
		// of this group.
		if err := database.SetUserLang(ctx, rt11DecoyApp, g.key.openID, rt11LangZH, db.LangSourceManual); err != nil {
			return rt11Failf("fixture: SetUserLang(decoy, %s): %v", g.key.openID, err)
		}
		if err := database.InsertBlockSender(ctx, rt11DecoyApp, g.key.openID, rt11SenderAddr); err != nil {
			return rt11Failf("fixture: InsertBlockSender(decoy, %s): %v", g.key.openID, err)
		}
		if err := database.InsertBlockDomain(ctx, rt11DecoyApp, g.key.openID, rt11SenderDom); err != nil {
			return rt11Failf("fixture: InsertBlockDomain(decoy, %s): %v", g.key.openID, err)
		}
		for _, addr := range g.addrs {
			if err := database.InsertBlockReceiver(ctx, rt11DecoyApp, g.key.openID, addr); err != nil {
				return rt11Failf("fixture: InsertBlockReceiver(decoy, %s): %v", g.key.openID, err)
			}
		}
	}
	return ""
}

// rt11LangProbe is one (App_ID, open_id) whose user_settings row is compared
// before and after delivery.
type rt11LangProbe struct {
	appID  string
	openID string
}

// rt11ProbeKeys returns every configured App (plus the decoy App) crossed with
// every open_id the sample delivers to. A language row written by the delivery
// path — for this User_Key or for the same open_id under any other App_ID —
// would show up in this set.
func rt11ProbeKeys(appIDs []string, groups []*rt11Group) []rt11LangProbe {
	openIDs := make([]string, 0, len(groups))
	seen := make(map[string]bool, len(groups))
	for _, g := range groups {
		if !seen[g.key.openID] {
			seen[g.key.openID] = true
			openIDs = append(openIDs, g.key.openID)
		}
	}
	probes := make([]rt11LangProbe, 0, (len(appIDs)+1)*len(openIDs))
	for _, appID := range append(append([]string{}, appIDs...), rt11DecoyApp) {
		for _, openID := range openIDs {
			probes = append(probes, rt11LangProbe{appID: appID, openID: openID})
		}
	}
	return probes
}

// rt11SnapshotLang reads every probe's stored language state as a comparable
// string ("-" when the User_Key has no row at all).
func rt11SnapshotLang(ctx context.Context, database *db.DB, probes []rt11LangProbe) (map[rt11LangProbe]string, string) {
	out := make(map[rt11LangProbe]string, len(probes))
	for _, p := range probes {
		lang, source, found, err := database.GetUserLang(ctx, p.appID, p.openID)
		if err != nil {
			return nil, rt11Failf("fixture: GetUserLang(%s, %s): %v", p.appID, p.openID, err)
		}
		if !found {
			out[p] = "-"
			continue
		}
		out[p] = lang + "/" + source
	}
	return out, ""
}

// rt11CheckLangRows asserts the delivery wrote no language row: resolving a
// missing preference to Global_Config's default_lang must not persist anything
// (requirement 12.5).
func rt11CheckLangRows(before, after map[rt11LangProbe]string) string {
	for p, want := range before {
		if got := after[p]; got != want {
			return rt11Failf("user_settings for (app=%s open_id=%s) changed from %q to %q; "+
				"resolving a missing language preference must write nothing",
				p.appID, p.openID, want, got)
		}
	}
	return ""
}

// rt11CheckRoutingMap asserts the in-memory routing map matches EVERY
// `domain_user` row loaded at startup, row for row — including the row owned by
// an App_ID that is absent from the configuration (requirement 4.9).
func rt11CheckRoutingMap(ctx context.Context, o *IO, database *db.DB) string {
	rows, err := database.SelectAllDomainUser(ctx)
	if err != nil {
		return rt11Failf("fixture: SelectAllDomainUser: %v", err)
	}
	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	if len(o.domainUser) != len(rows) {
		return rt11Failf("routing map holds %d entries, want %d (one per domain_user row)",
			len(o.domainUser), len(rows))
	}
	for _, r := range rows {
		want := Owner{AppID: r.AppID, LarkID: r.LarkID}
		got, ok := o.domainUser[r.Domain]
		if !ok {
			return rt11Failf("routing map is missing domain %q (owned by %+v)", r.Domain, want)
		}
		if got != want {
			return rt11Failf("routing map[%q] = %+v, want %+v", r.Domain, got, want)
		}
	}
	return ""
}

// rt11CheckGroups asserts, per expected group, that it was delivered exactly
// once through ITS App's Sender with ITS addresses, language and upload
// configuration — or not at all when the block lists suppressed it.
func rt11CheckGroups(cfg *config.Config, s rt11Sample, appSpecs []rt11AppSpec, groups []*rt11Group, journal *rt11Journal) string {
	for _, g := range groups {
		spec := appSpecs[g.key.appIdx]
		cards := journal.forTarget(g.key.appIdx, g.key.openID, rt11KindCard)
		texts := journal.forTarget(g.key.appIdx, g.key.openID, rt11KindText)
		files := journal.forTarget(g.key.appIdx, g.key.openID, rt11KindFile)

		if !g.delivered {
			if n := len(cards) + len(texts) + len(files); n != 0 {
				return rt11Failf("User_Key %s is fully blocked (%s) but received %d send(s)",
					g.key, rt11BlockName(g.spec.Block), n)
			}
			continue
		}

		// Exactly one receipt per User_Key (requirement 8.2).
		if len(cards) != 1 {
			return rt11Failf("User_Key %s received %d card send(s), want exactly 1", g.key, len(cards))
		}
		wantTexts := 0
		if spec.CardFails {
			wantTexts = 1 // the card send failed, so it degrades to text once
		}
		if len(texts) != wantTexts {
			return rt11Failf("User_Key %s received %d text send(s), want %d (card_fails=%v)",
				g.key, len(texts), wantTexts, spec.CardFails)
		}
		// Body and attachments are delivered as usual, whatever the upload did
		// (requirements 8.11, 11.3, 11.4).
		if len(files) != 2 || files[0].name != rt11AttachA || files[1].name != rt11AttachB {
			names := make([]string, len(files))
			for i, f := range files {
				names[i] = f.name
			}
			return rt11Failf("User_Key %s received files %v, want [%s %s]",
				g.key, names, rt11AttachA, rt11AttachB)
		}

		wantLang := cfg.DefaultLang
		if g.spec.LangSet {
			wantLang = rt11LangZH
		}
		wantURL := ""
		if rt11ExpectButton(spec.UploadKind) && !spec.UploadFails && s.UUIDKind == rt11UUIDNormal {
			wantURL = strings.TrimRight(rt11UploadBase(g.key.appIdx, spec), "/") + "/mail/" + rt11UUID
		}
		if msg := rt11CheckCard(cards[0].payload, g, wantLang, wantURL); msg != "" {
			return msg
		}
		if wantTexts == 1 {
			if msg := rt11CheckText(texts[0].payload, g, wantLang, wantURL); msg != "" {
				return msg
			}
		}
	}
	return ""
}

// rt11CheckCard asserts one card receipt: the receiver line is exactly this
// group's kept addresses in first-seen order, the labels are in this User_Key's
// language, the browser-view button is present with exactly the expected link (or
// absent), and no forged MIME-header address appears anywhere.
func rt11CheckCard(payload string, g *rt11Group, wantLang, wantURL string) string {
	text, urls, err := rt11DecodeCard(payload)
	if err != nil {
		return rt11Failf("User_Key %s card is not decodable JSON: %v", g.key, err)
	}
	l := rt11LabelsFor(wantLang)
	wantLine := "**" + l.to + ":** " + strings.Join(g.kept, ", ") + "\n"
	if !strings.Contains(text, wantLine) {
		return rt11Failf("User_Key %s card receiver line does not match: want %q in\n%s",
			g.key, wantLine, text)
	}
	if msg := rt11CheckLangLabels(g, "card", text, wantLang); msg != "" {
		return msg
	}
	if msg := rt11CheckNoStrays(g, "card", text); msg != "" {
		return msg
	}
	if wantURL == "" {
		if len(urls) != 0 {
			return rt11Failf("User_Key %s card carries browser-view link(s) %v, want none", g.key, urls)
		}
		return ""
	}
	if len(urls) != 1 || urls[0] != wantURL {
		return rt11Failf("User_Key %s card carries browser-view link(s) %v, want exactly [%s]",
			g.key, urls, wantURL)
	}
	return ""
}

// rt11CheckText asserts the same claims on a plain-text fallback receipt, which
// must degrade identically: same receiver list, same language, and the same
// present-or-omitted browser-view link (requirements 4.9, 11.3).
func rt11CheckText(payload string, g *rt11Group, wantLang, wantURL string) string {
	l := rt11LabelsFor(wantLang)
	wantLine := l.to + ": " + strings.Join(g.kept, ", ") + "\n"
	if !strings.Contains(payload, wantLine) {
		return rt11Failf("User_Key %s text fallback receiver line does not match: want %q in\n%s",
			g.key, wantLine, payload)
	}
	if msg := rt11CheckLangLabels(g, "text fallback", payload, wantLang); msg != "" {
		return msg
	}
	if msg := rt11CheckNoStrays(g, "text fallback", payload); msg != "" {
		return msg
	}
	if wantURL == "" {
		if strings.Contains(payload, "/mail/") {
			return rt11Failf("User_Key %s text fallback carries a browser-view link, want none:\n%s",
				g.key, payload)
		}
		return ""
	}
	if !strings.Contains(payload, l.viewBrowser+": "+wantURL) {
		return rt11Failf("User_Key %s text fallback is missing browser-view link %q:\n%s",
			g.key, wantURL, payload)
	}
	return ""
}

// rt11Labels are the two label sets a receipt can be rendered with. They are
// spelled out here rather than read from labelsFor so the language assertion has
// an oracle independent of the production label table.
type rt11Labels struct {
	from        string
	to          string
	viewBrowser string
}

func rt11LabelsFor(lang string) rt11Labels {
	if lang == rt11LangZH {
		return rt11Labels{from: "发件人", to: "收件人", viewBrowser: "在浏览器查看"}
	}
	return rt11Labels{from: "From", to: "To", viewBrowser: "View in browser"}
}

// rt11CheckLangLabels asserts the receipt is rendered in this User_Key's own
// language and NOT in the other one: a stored preference of the same open_id
// under another App_ID must not be read (requirements 8.7, 12.5).
func rt11CheckLangLabels(g *rt11Group, kind, text, wantLang string) string {
	want := rt11LabelsFor(wantLang)
	other := rt11LabelsFor(config.LangEN)
	if wantLang != rt11LangZH {
		other = rt11LabelsFor(rt11LangZH)
	}
	if !strings.Contains(text, want.from) {
		return rt11Failf("User_Key %s %s is not rendered in %q (label %q missing):\n%s",
			g.key, kind, wantLang, want.from, text)
	}
	if strings.Contains(text, other.from) {
		return rt11Failf("User_Key %s %s carries the other language's label %q; language must "+
			"come from this User_Key only:\n%s", g.key, kind, other.from, text)
	}
	return ""
}

// rt11CheckNoStrays asserts a receipt shows neither a receiver-blocked address
// nor any forged MIME-header address (requirements 6.1, 8.1).
func rt11CheckNoStrays(g *rt11Group, kind, text string) string {
	for _, addr := range g.addrs {
		if rt11Contains(g.kept, addr) {
			continue
		}
		if strings.Contains(text, addr) {
			return rt11Failf("User_Key %s %s shows blocked receiver %q:\n%s", g.key, kind, addr, text)
		}
	}
	for _, local := range rt11ForgedLocals {
		if strings.Contains(text, local) {
			return rt11Failf("User_Key %s %s shows a MIME-header address (%q); routing and display "+
				"must use the envelope only:\n%s", g.key, kind, local, text)
		}
	}
	return ""
}

// rt11CheckPerAppTotals asserts each App's Sender received EXACTLY the calls its
// own delivered groups account for. Per-group counts alone could not rule out a
// delivery to a User_Key that was never a recipient (for instance one implied by
// a forged MIME header); these totals can.
func rt11CheckPerAppTotals(appSpecs []rt11AppSpec, groups []*rt11Group, journal *rt11Journal) string {
	wantCards := make([]int, len(appSpecs))
	wantTexts := make([]int, len(appSpecs))
	wantFiles := make([]int, len(appSpecs))
	for _, g := range groups {
		if !g.delivered {
			continue
		}
		wantCards[g.key.appIdx]++
		wantFiles[g.key.appIdx] += 2
		if appSpecs[g.key.appIdx].CardFails {
			wantTexts[g.key.appIdx]++
		}
	}
	for i := range appSpecs {
		for _, c := range []struct {
			kind rt11Kind
			want int
		}{
			{rt11KindCard, wantCards[i]},
			{rt11KindText, wantTexts[i]},
			{rt11KindFile, wantFiles[i]},
		} {
			if got := journal.countKind(i, c.kind); got != c.want {
				return rt11Failf("app index %d Sender received %d %s call(s), want %d; one App's "+
					"outcome must not change another's", i, got, c.kind, c.want)
			}
		}
	}
	return ""
}

// rt11CheckUploads asserts each App uploaded through its OWN uploader exactly
// once per delivered group (never retried after a failure), that an App with no
// upload endpoint has a nil Uploader and so attempts no upload, and that every
// App's runtime carries its own `upload_url` / `upload_token`
// (requirements 8.6, 11.1, 11.2, 11.4).
func rt11CheckUploads(cfg *config.Config, appIDs []string, appSpecs []rt11AppSpec, groups []*rt11Group, uploaders []*fakeUploader, o *IO) string {
	delivered := make([]int, len(appSpecs))
	for _, g := range groups {
		if g.delivered {
			delivered[g.key.appIdx]++
		}
	}
	for i, spec := range appSpecs {
		rt, ok := o.Registry().Get(appIDs[i])
		if !ok {
			return rt11Failf("app %q is not registered", appIDs[i])
		}
		wantBase := rt11UploadBase(i, spec)
		if rt.App.UploadURL != wantBase {
			return rt11Failf("app %q runtime carries upload_url %q, want its own %q",
				appIDs[i], rt.App.UploadURL, wantBase)
		}
		if wantBase == "" {
			// No upload endpoint configured: no uploader exists at all, so no
			// upload can be attempted (requirements 8.6, 11.3).
			if rt.Uploader != nil {
				return rt11Failf("app %q configures no upload endpoint but has Uploader %v",
					appIDs[i], rt.Uploader)
			}
			if !rt.App.UploadToken.IsZero() {
				return rt11Failf("app %q has no upload_url but a non-empty upload_token", appIDs[i])
			}
			continue
		}
		if rt.App.UploadToken.Reveal() != fmt.Sprintf("token-rt11-%d", i) {
			return rt11Failf("app %q runtime carries another App's upload_token", appIDs[i])
		}
		if uploaders[i] == nil {
			return rt11Failf("fixture: app %q has an upload endpoint but no fake uploader", appIDs[i])
		}
		// One upload per delivered group, whether it succeeded or failed: a
		// failure is logged and NOT retried (requirement 11.4).
		if got := uploaders[i].count(); got != delivered[i] {
			return rt11Failf("app %q uploader was called %d time(s), want %d (one per delivered "+
				"User_Key, never retried)", appIDs[i], got, delivered[i])
		}
	}
	return ""
}

// rt11CheckOrder asserts the delivery order of the groups: App_ID ascending
// across Apps, first-hit order within one App_ID (requirement 8.2). The order is
// read from the ONE shared journal, so it is a genuine cross-App order rather
// than each Sender's private sequence.
func rt11CheckOrder(appIDs []string, groups []*rt11Group, journal *rt11Journal) string {
	var want []string
	for _, g := range groups {
		if g.delivered {
			want = append(want, g.key.appID+"/"+g.key.openID)
		}
	}
	var got []string
	for _, e := range journal.cardOrder() {
		got = append(got, appIDs[e.appIdx]+"/"+e.openID)
	}
	if len(got) != len(want) {
		return rt11Failf("observed %d card send(s) %v, want %d (%v: one per delivered User_Key)",
			len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			return rt11Failf("delivery order mismatch at position %d: got %q, want %q "+
				"(groups go by App_ID ascending, then first hit); full order %v, want %v",
				i, got[i], want[i], got, want)
		}
	}
	return ""
}

// rt11BlockName renders a block shape for a failure message.
func rt11BlockName(kind int) string {
	switch kind {
	case rt11BlockReceiverHead:
		return "receiver block on its first address"
	case rt11BlockSenderAddr:
		return "sender address block"
	case rt11BlockSenderDomain:
		return "sender domain block"
	default:
		return "no block"
	}
}

// rt11Contains reports whether list holds want.
func rt11Contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
