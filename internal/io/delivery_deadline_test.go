package io

// delivery_deadline_test.go owns Property 24 of the multi-app-support design:
// the CROSS-APP ISOLATION OF THE PER-GROUP DELIVERY DEADLINE.
//
// One generated sample is a single mail whose recipients span 2..4 Apps with
// 1..2 delivery groups each, an injection that makes the first j groups burn
// their OWN delivery budget (in the HTML upload, in the card send or in the
// attachment send), and an optional shutdown signal (CancelMail) that lands
// mid-delivery of one group. For every such sample the property asserts:
//
//   - every group's context carries a deadline of exactly "that group's start
//     + perUserDeliveryTimeout": the observed deadline lies inside
//     [previous group's last call returned + budget, this group's first call
//     entered + budget]. A per-MAIL deadline cannot satisfy that bracket once
//     any time has passed, which is what makes the claim "independent of what
//     the preceding groups spent" falsifiable rather than decorative;
//   - the groups after the exhausted prefix ARE reached — their own App's
//     Sender is called — and every call site of theirs observes ctx.Err() ==
//     nil: neither DeadlineExceeded nor Canceled;
//   - each exhausted group fails on its OWN deadline and produces error-level
//     log lines carrying its App_ID, its target open_id and the failure reason,
//     and no other group produces one;
//   - a CancelMail arriving during group i cancels group i and every later
//     group: their call sites observe context.Canceled, so cancellation still
//     covers the whole mail.
//
// Each group is identified at the call site by the IDENTITY of the context it
// was given: the HTML uploader receives no open_id, and a group's context is
// the one value shared by its upload, card, text and file calls. That makes
// "every group gets its own fresh context" and "the groups are processed in
// App_ID order" observable facts rather than assumptions, and the open_id the
// Sender calls do carry is cross-checked against it.
//
// Timing: perUserDeliveryTimeout is shrunk to dl24Budget for the duration of
// these tests, so burning a whole group budget costs one second and a 100-sample
// run takes about two minutes. The fixture (configuration, database,
// routing map, per-App fakes) is built ONCE and reused by every sample; only
// the mail context is re-derived per sample, because a sample that injects
// shutdown cancels it for good.
//
// Log lines are judged by PARSING their key=value fields and comparing for
// equality (testutil.ParseLogFields), never by substring search: a valid App_ID
// may be a single byte, so a substring judgement would produce false positives
// against domains, prose and other App_IDs (requirement 15.26). The single
// exception is the trailing failure REASON of the card, text and upload lines,
// which production formats as free text after "%v" instead of as a field; it is
// compared as a whole-suffix equality against the exact context error, not as a
// loose Contains.
//
// The attachment-send failure line is the one line whose text carries a value
// the external sender chose — the attachment's file name — so every mail's one
// attachment is named from dl24Attachments, hostile names included, and that
// line is held to more: zero ParseLogFieldsStrict anomalies, exactly one `app`
// field equal to the group's App_ID, and `filename` / `err` fields reading back
// the attachment's name and the exact context error (Finding F-151).
//
// Validates: Requirements 8.3, 8.12, 11.4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/smtp"
	"lark-forsaken-mail/internal/testutil"
)

// dl24MinSuccessfulTests is the number of samples the property must survive —
// the design's floor of 100.
const dl24MinSuccessfulTests = 100

// dl24Budget is the perUserDeliveryTimeout these tests inject. Two forces pull
// on it (design.md §5 F-139, F-157):
//
//   - It must exceed a group's own bookkeeping — the time from the group's
//     context.WithTimeout to its first outbound call being entered (three
//     block-list reads and the language read against SQLite, the card
//     rendering) and on to its last outbound call returning. A group whose
//     bookkeeping outlasts the budget observes DeadlineExceeded before its own
//     call could burn anything, and falsifies the property although production
//     is correct: 60 ms was outlasted once by a clean group (F-139) and 200 ms
//     once by an exhausting group before its first call (F-157), each in a
//     full-suite run on a busy machine. Re-measured for F-157 with a temporary
//     probe that delivered the generator's own scenarios through this fixture
//     under -race with every group clean and a budget nothing could exhaust
//     (deadline − budget = the group's start, so both times are exact), on a
//     24-thread machine, over 2.0 million groups: max ≈ 16 ms idle, ≈ 19 ms /
//     31 ms next to one / two full -race suites, ≈ 39 ms / 168 ms next to a
//     suite plus 12 / 20 busy-loop processes; with a suite plus 24 busy loops —
//     every core saturated, the suite 2.4–3.9× slower — the tail has no useful
//     bound (max 2.2 s; 83 / 28 / 8 of 136 743 groups above 200 ms / 500 ms /
//     1 s). 1 s is 6× the worst unsaturated observation and 5× the overrun of
//     F-157; under full saturation about one group in 17 000 still outlasts it.
//   - It must stay cheap to burn: an exhausted group costs exactly this much
//     wall-clock time, a sample can have up to MaxDeadlineApps*MaxGroupsPerApp-1
//     of them, and a 100-sample run burns 100–140, so the property's runtime is
//     that many budgets (≈ 9 s at 60 ms, ≈ 24–29 s at 200 ms, ≈ 1.8–2.4 min at
//     1 s).
//
// Nothing else in these tests depends on the value: the deadline bracket of
// dl24CheckDeadlines is expressed in perUserDeliveryTimeout itself, and the
// shutdown injection cancels without waiting.
const dl24Budget = time.Second

const (
	// dl24GreetDomain is the top-level mail_domain (the SMTP greeting host).
	// No App and no binding uses it, so it can never become a routing source.
	dl24GreetDomain = "greet.dl24.example"

	// dl24From is the MIME From of every generated mail. Its address and domain
	// are blocked for nobody here: this property is about deadlines, so every
	// group must reach delivery.
	dl24From = "Ext Sender <sender@ext.dl24.example>"

	// dl24UUID is the uuid every App's fake uploader returns on success, which
	// makes the browser-view button present but is otherwise irrelevant here.
	dl24UUID = "uuid-dl24"
)

// dl24Attachments are the file names the ONE attachment of a mail may carry, one
// drawn per sample. Exactly one attachment keeps the attachment-send exhaustion
// mode unambiguous: there is precisely one SendFile call per delivered group to
// block in, and so exactly one attachment-failure line per failing group.
//
// The name is the external sender's choice (smtp.ParseMail takes it from the
// Content-Disposition filename), so every entry after the first is hostile:
// whitespace, a forged `app=` key naming another App of the fixture (App slots 0
// and 1 are present in every sample), quotes, '=' with punctuation, and a
// newline. Before Finding F-151 was fixed the line wrote the name as a bare %q
// word of its message text, where such a name parsed as fields of its own — a
// second `app` key re-attributing the line to another App among them.
var dl24Attachments = []string{
	"dl24-note.txt",
	"dl24 quarterly report.pdf",
	"q app=" + dl24AppID(1) + " x.pdf",
	`say "hi" app=` + dl24AppID(0) + `.txt`,
	"k=v;w=(1).txt",
	"line1\napp=" + dl24AppID(1) + ".txt",
}

// dl24Platforms is cycled over the fixture's Apps so the fixture mixes feishu
// and lark Apps; each App still gets its own Lark app_id, so the
// (platform, Lark_App_ID) uniqueness rule holds.
var dl24Platforms = []string{config.PlatformFeishu, config.PlatformLark}

// dl24Failf builds the non-empty string that falsifies the property for a
// sample. An empty string means the property held.
func dl24Failf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// The fixture is dimensioned by the GENERATOR's own bounds, so a wider draw can
// never exceed the Apps and bindings that exist.
func dl24AppID(app int) string   { return fmt.Sprintf("dl24-app-%d", app) }
func dl24AppName(app int) string { return fmt.Sprintf("dl24 app %d", app) }

// dl24OpenID / dl24Domain name the (App slot, group index) pair's delivery
// target and its one bound receiving domain. App_IDs ascend with the slot index
// in byte order, which is the order HandleMail delivers groups in
// (requirement 8.2), so the fixture's slot order IS the generator's group
// order.
func dl24OpenID(app, group int) string { return fmt.Sprintf("ou_dl24_%d_%d", app, group) }
func dl24Domain(app, group int) string { return fmt.Sprintf("g%d-%d.dl24.example", app, group) }
func dl24Rcpt(app, group int) string   { return "mail@" + dl24Domain(app, group) }

// ---------------------------------------------------------------------------
// call-site probes
// ---------------------------------------------------------------------------

// dl24Kind names the four outbound calls a delivery can make. All four take the
// group's context, so all four are observation points for its deadline.
type dl24Kind string

const (
	dl24KindUpload dl24Kind = "upload"
	dl24KindCard   dl24Kind = "card"
	dl24KindText   dl24Kind = "text"
	dl24KindFile   dl24Kind = "file"
)

// dl24KindOf maps a generated exhaustion mode to the call that must block.
func dl24KindOf(mode testutil.ExhaustMode) dl24Kind {
	switch mode {
	case testutil.ExhaustUpload:
		return dl24KindUpload
	case testutil.ExhaustCardSend:
		return dl24KindCard
	default:
		return dl24KindFile
	}
}

// dl24Action is what the injection tells one outbound call to do.
type dl24Action int

const (
	// dl24Pass returns immediately, reporting whatever the context reports — the
	// behaviour of a platform client whose request fails the moment its context
	// is already done.
	dl24Pass dl24Action = iota
	// dl24Burn blocks until THIS group's own deadline expires.
	dl24Burn
	// dl24Cancel delivers the shutdown signal mid-delivery and then waits for the
	// cancellation to arrive.
	dl24Cancel
)

// dl24Probe is one observation of a group's context at one outbound call site.
// The context error is recorded both at entry (what budget the call started
// with) and at exit (what the call ended up reporting), because the two differ
// exactly on the calls that burn a deadline or receive the shutdown signal.
type dl24Probe struct {
	seq         int
	appIdx      int
	openID      string // empty for the uploader, which receives no open_id
	group       int    // group index, assigned by context identity
	kind        dl24Kind
	action      dl24Action
	enteredAt   time.Time
	returnedAt  time.Time
	deadline    time.Time
	hasDeadline bool
	errIn       error
	errOut      error
}

// dl24Recorder interprets one generated scenario at the call sites and records
// every probe. It is replaced per sample.
type dl24Recorder struct {
	mu  sync.Mutex
	scn testutil.DeadlineExhaustion

	// groupOf / ownerOf map a delivery target's open_id to its group index and
	// to the App slot that must serve it.
	groupOf map[string]int
	ownerOf map[string]int

	// cancelMail delivers the shutdown signal (IO.CancelMail).
	cancelMail func()

	// ctxGroup assigns a group index to each DISTINCT delivery context, in the
	// order the contexts appear. nextGroup is the next index to hand out.
	ctxGroup  map[context.Context]int
	nextGroup int

	probes   []dl24Probe
	burned   map[int]bool
	canceled bool

	// faults collects harness-level violations (a Sender called for another
	// App's open_id, a context reused across groups, more contexts than groups).
	// They falsify the property just like an assertion does.
	faults []string
}

func dl24NewRecorder(scn testutil.DeadlineExhaustion, cancelMail func()) *dl24Recorder {
	r := &dl24Recorder{
		scn:        scn,
		groupOf:    make(map[string]int, len(scn.Groups)),
		ownerOf:    make(map[string]int, len(scn.Groups)),
		cancelMail: cancelMail,
		ctxGroup:   make(map[context.Context]int, len(scn.Groups)),
		burned:     make(map[int]bool, len(scn.Groups)),
	}
	for i, g := range scn.Groups {
		openID := dl24OpenID(g.AppIdx, g.GroupIdx)
		r.groupOf[openID] = i
		r.ownerOf[openID] = g.AppIdx
	}
	return r
}

// call is the one entry point every fake outbound call funnels through: it
// attributes the call to a group, records the context state, performs the
// injected action and reports what the context reports.
func (r *dl24Recorder) call(ctx context.Context, appIdx int, openID string, kind dl24Kind) error {
	idx, action := r.begin(ctx, appIdx, openID, kind)
	switch action {
	case dl24Cancel:
		// The shutdown signal lands here — after this group's context was
		// derived and its block lists read, and strictly before its own deadline
		// could expire, so cancellation is the cause of record for this group and
		// every group after it.
		r.cancelMail()
		<-ctx.Done()
	case dl24Burn:
		// Burn exactly this group's own budget.
		<-ctx.Done()
	}
	return r.finish(idx, ctx)
}

// begin attributes the call, decides its action and records the entry
// observation. It returns the probe index and the action to perform.
func (r *dl24Recorder) begin(ctx context.Context, appIdx int, openID string, kind dl24Kind) (int, dl24Action) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// A context never seen before opens the NEXT group: deliveries run one group
	// at a time, so context identity gives every call a group — including the
	// upload, which carries no open_id.
	group, seen := r.ctxGroup[ctx]
	if !seen {
		group = r.nextGroup
		r.nextGroup++
		r.ctxGroup[ctx] = group
	}
	if group >= len(r.scn.Groups) {
		r.faults = append(r.faults, fmt.Sprintf(
			"a %s call arrived on delivery context #%d, but this mail has only %d groups",
			kind, group+1, len(r.scn.Groups)))
	} else {
		r.checkTargetLocked(group, appIdx, openID, kind)
	}

	action := dl24Pass
	if group < len(r.scn.Groups) {
		g := r.scn.Groups[group]
		switch {
		case !seen && r.scn.ShutdownInjected() && group == r.scn.ShutdownAt && !r.canceled:
			action, r.canceled = dl24Cancel, true
		case g.Exhaust && !r.canceled && !r.burned[group] && kind == dl24KindOf(g.Mode):
			// Once the mail is cancelled nothing can burn a deadline any more:
			// cancellation wins over exhaustion (testutil.CanceledGroups).
			action, r.burned[group] = dl24Burn, true
		}
	}

	deadline, hasDeadline := ctx.Deadline()
	r.probes = append(r.probes, dl24Probe{
		seq:         len(r.probes),
		appIdx:      appIdx,
		openID:      openID,
		group:       group,
		kind:        kind,
		action:      action,
		enteredAt:   time.Now(),
		deadline:    deadline,
		hasDeadline: hasDeadline,
		errIn:       ctx.Err(),
	})
	return len(r.probes) - 1, action
}

// checkTargetLocked cross-checks the open_id a Sender call carries against the
// group its context identifies and against the App slot whose Sender received
// it: a delivery must be served by ITS OWN App's Sender (requirement 8.3) and a
// group's context must never serve another group.
func (r *dl24Recorder) checkTargetLocked(group, appIdx int, openID string, kind dl24Kind) {
	if openID == "" {
		return // the uploader receives no open_id
	}
	want, known := r.groupOf[openID]
	if !known {
		r.faults = append(r.faults, fmt.Sprintf(
			"app slot %d received a %s call for open_id %q, which is not a delivery target of this mail",
			appIdx, kind, openID))
		return
	}
	if want != group {
		r.faults = append(r.faults, fmt.Sprintf(
			"group %d's context carried a %s call for open_id %q, which belongs to group %d",
			group, kind, openID, want))
	}
	if owner := r.ownerOf[openID]; owner != appIdx {
		r.faults = append(r.faults, fmt.Sprintf(
			"app slot %d's Sender received a %s call for open_id %q, which belongs to app slot %d",
			appIdx, kind, openID, owner))
	}
}

// finish records the exit observation and returns what the context reports: nil
// for a call that ran inside its budget, the context error otherwise.
func (r *dl24Recorder) finish(idx int, ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := &r.probes[idx]
	p.returnedAt = time.Now()
	p.errOut = ctx.Err()
	return p.errOut
}

// snapshot copies the recorded probes and faults under the lock.
func (r *dl24Recorder) snapshot() ([]dl24Probe, []string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]dl24Probe(nil), r.probes...), append([]string(nil), r.faults...), r.nextGroup
}

// ---------------------------------------------------------------------------
// the fixture
// ---------------------------------------------------------------------------

// dl24Party is ONE App's Sender and Uploader at once. One instance per App slot
// means no two Apps can share an outbound instance (requirements 11.1, 11.2),
// and the appIdx it carries is what makes "served by another App's Sender"
// detectable.
type dl24Party struct {
	appIdx int
	fx     *dl24Fixture
}

func (p *dl24Party) UploadHTML(ctx context.Context, _ string) (string, error) {
	if err := p.fx.rec.call(ctx, p.appIdx, "", dl24KindUpload); err != nil {
		return "", err
	}
	return dl24UUID, nil
}

func (p *dl24Party) SendCard(ctx context.Context, openID, _ string) error {
	return p.fx.rec.call(ctx, p.appIdx, openID, dl24KindCard)
}

func (p *dl24Party) SendText(ctx context.Context, openID, _ string) error {
	return p.fx.rec.call(ctx, p.appIdx, openID, dl24KindText)
}

func (p *dl24Party) SendFile(ctx context.Context, openID, _ string, _ []byte) error {
	return p.fx.rec.call(ctx, p.appIdx, openID, dl24KindFile)
}

// dl24Fixture is the whole environment, built once and reused by every sample:
// MaxDeadlineApps Apps (each with its own upload endpoint, Sender and Uploader)
// and MaxGroupsPerApp bound domains per App, so any generated scenario is a
// prefix of what exists.
type dl24Fixture struct {
	io     *IO
	appIDs []string
	logs   *testutil.LogBuffer
	// rec is the current sample's recorder. Samples run sequentially on the test
	// goroutine and so does every delivery, so a plain field is enough.
	rec *dl24Recorder
}

// dl24AppJSON / dl24ConfigJSON are the fixture configuration document. No
// credential or upload field is set at the top level, so every App's upload
// endpoint is its own (requirement 8.6).
type dl24AppJSON struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Platform          string `json:"platform"`
	MailDomain        string `json:"mail_domain"`
	DefaultMailDomain string `json:"default_mail_domain"`
	AppID             string `json:"app_id"`
	AppSecret         string `json:"app_secret"`
	UploadURL         string `json:"upload_url"`
	UploadToken       string `json:"upload_token"`
}

type dl24ConfigJSON struct {
	DefaultLang string        `json:"default_lang"`
	DataDir     string        `json:"data_dir"`
	MailDomain  string        `json:"mail_domain"`
	Apps        []dl24AppJSON `json:"apps"`
}

// dl24NewFixture builds the configuration, the database, the routing map and the
// per-App fakes, and shrinks perUserDeliveryTimeout to dl24Budget for the rest
// of the test.
func dl24NewFixture(t *testing.T) *dl24Fixture {
	t.Helper()

	prev := perUserDeliveryTimeout
	perUserDeliveryTimeout = dl24Budget
	t.Cleanup(func() { perUserDeliveryTimeout = prev })

	apps := make([]dl24AppJSON, testutil.MaxDeadlineApps)
	for i := range apps {
		apps[i] = dl24AppJSON{
			ID:                dl24AppID(i),
			Name:              dl24AppName(i),
			Platform:          dl24Platforms[i%len(dl24Platforms)],
			MailDomain:        fmt.Sprintf("app%d.dl24.example", i),
			DefaultMailDomain: fmt.Sprintf("app%d.dl24.example", i),
			AppID:             fmt.Sprintf("cli-dl24-%d", i),
			AppSecret:         fmt.Sprintf("secret-dl24-%d", i),
			UploadURL:         fmt.Sprintf("https://view%d.dl24.example", i),
			UploadToken:       fmt.Sprintf("token-dl24-%d", i),
		}
	}
	body, err := json.MarshalIndent(dl24ConfigJSON{
		DefaultLang: config.LangEN,
		DataDir:     filepath.ToSlash(t.TempDir()),
		MailDomain:  dl24GreetDomain,
		Apps:        apps,
	}, "", "  ")
	if err != nil {
		t.Fatalf("fixture: marshal config: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("fixture: write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("fixture: config.Load: %v", err)
	}

	ctx := context.Background()
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("fixture: db.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		t.Fatalf("fixture: migrate: %v", err)
	}
	// Every (App slot, group index) pair gets its own receiving domain bound to
	// its own User_Key, so a scenario only has to pick which of them the mail is
	// addressed to.
	for app := 0; app < testutil.MaxDeadlineApps; app++ {
		for group := 0; group < testutil.MaxGroupsPerApp; group++ {
			if err := database.InsertDomain(ctx, dl24Domain(app, group), dl24AppID(app), dl24OpenID(app, group)); err != nil {
				t.Fatalf("fixture: InsertDomain(%s): %v", dl24Domain(app, group), err)
			}
		}
	}

	o := NewWithRegistry(cfg, database, NewAppRegistry())
	o.SetContexts(ctx)
	if err := o.Init(ctx); err != nil {
		t.Fatalf("fixture: Init: %v", err)
	}
	fx := &dl24Fixture{io: o, logs: testutil.CaptureLogs(t)}
	for i := 0; i < testutil.MaxDeadlineApps; i++ {
		app, ok := cfg.App(dl24AppID(i))
		if !ok {
			t.Fatalf("fixture: app %q absent from the loaded configuration", dl24AppID(i))
		}
		party := &dl24Party{appIdx: i, fx: fx}
		if err := o.Registry().Register(&AppRuntime{App: app, Sender: party, Uploader: party}); err != nil {
			t.Fatalf("fixture: register app %q: %v", dl24AppID(i), err)
		}
		fx.appIDs = append(fx.appIDs, app.ID)
	}
	return fx
}

// dl24Mail builds the delivered message: one recipient per generated group, in
// the generator's group order (App slot major, group index minor), which is also
// the order HandleMail must deliver them in. The HTML is non-empty so every
// group attempts an upload, and there is exactly one attachment, named
// attachment, so every delivered group makes exactly one file send.
func dl24Mail(scn testutil.DeadlineExhaustion, attachment string) *smtp.ParsedMail {
	rcpts := make([]string, 0, len(scn.Groups))
	for _, g := range scn.Groups {
		rcpts = append(rcpts, dl24Rcpt(g.AppIdx, g.GroupIdx))
	}
	return &smtp.ParsedMail{
		From:        dl24From,
		Subject:     "dl24 subject",
		Text:        "dl24 plain body",
		HTML:        "<p>dl24 html body</p>",
		Attachments: []smtp.Attachment{{Filename: attachment, Content: []byte("dl24")}},
		Envelope:    smtp.Envelope{MailFrom: dl24From, Rcpts: rcpts},
	}
}

// ---------------------------------------------------------------------------
// the expected per-group outcome
// ---------------------------------------------------------------------------

// dl24Expect is the expected context cause of one group, derived from the
// GENERATOR's own classification (CanceledGroups / CleanGroups) rather than
// re-derived here: nil for a group that must keep a clean context,
// context.Canceled for the group the shutdown lands in and every group after
// it, context.DeadlineExceeded for a group that burns its own budget.
type dl24Expect struct {
	canceled map[int]bool
	clean    map[int]bool
}

func dl24NewExpect(scn testutil.DeadlineExhaustion) dl24Expect {
	e := dl24Expect{canceled: map[int]bool{}, clean: map[int]bool{}}
	for _, i := range scn.CanceledGroups() {
		e.canceled[i] = true
	}
	for _, i := range scn.CleanGroups() {
		e.clean[i] = true
	}
	return e
}

// cause returns the context error every call site of group i must end up
// observing (nil when the group must never see one).
func (e dl24Expect) cause(i int) error {
	switch {
	case e.canceled[i]:
		return context.Canceled
	case e.clean[i]:
		return nil
	default:
		return context.DeadlineExceeded
	}
}

// ---------------------------------------------------------------------------
// coverage
// ---------------------------------------------------------------------------

// dl24Coverage tallies which branches the run actually reached. A property whose
// samples never burned a deadline, never reached a clean group afterwards or
// never injected a shutdown would hold vacuously, so the counters are logged and
// the load-bearing ones asserted non-zero.
type dl24Coverage struct {
	mu sync.Mutex

	samples      int
	groups       int
	cleanGroups  int
	burned       map[dl24Kind]int
	canceled     int
	shutdowns    int
	twoGroupApps int
	// hostileFileLines counts the attachment-failure lines owed by samples whose
	// attachment carries a hostile name (every dl24Attachments entry but the
	// first): one per failing group, each held to dl24CheckAttachmentLine.
	hostileFileLines int
}

func dl24NewCoverage() *dl24Coverage {
	return &dl24Coverage{burned: make(map[dl24Kind]int)}
}

func (c *dl24Coverage) observe(scn testutil.DeadlineExhaustion, attachment string, probes []dl24Probe) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.samples++
	c.groups += len(scn.Groups)
	c.cleanGroups += len(scn.CleanGroups())
	c.canceled += len(scn.CanceledGroups())
	if scn.ShutdownInjected() {
		c.shutdowns++
	}
	if attachment != dl24Attachments[0] {
		c.hostileFileLines += len(scn.Groups) - len(scn.CleanGroups())
	}
	for _, n := range scn.PerAppGroups {
		if n > 1 {
			c.twoGroupApps++
		}
	}
	for _, p := range probes {
		if p.action == dl24Burn {
			c.burned[p.kind]++
		}
	}
}

func (c *dl24Coverage) report(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Logf("branch coverage over %d samples: groups=%d clean=%d canceled=%d shutdown_samples=%d "+
		"two_group_apps=%d burned_upload=%d burned_card=%d burned_file=%d hostile_file_lines=%d",
		c.samples, c.groups, c.cleanGroups, c.canceled, c.shutdowns, c.twoGroupApps,
		c.burned[dl24KindUpload], c.burned[dl24KindCard], c.burned[dl24KindFile], c.hostileFileLines)
	for _, branch := range []struct {
		name string
		n    int
	}{
		{"groups reached with a full budget", c.cleanGroups},
		{"groups cancelled by a shutdown signal", c.canceled},
		{"samples injecting a shutdown signal", c.shutdowns},
		{"Apps with two delivery groups", c.twoGroupApps},
		{"deadlines burned in the upload", c.burned[dl24KindUpload]},
		{"deadlines burned in the card send", c.burned[dl24KindCard]},
		{"deadlines burned in the attachment send", c.burned[dl24KindFile]},
		{"attachment-failure lines naming a hostile file (Finding F-151)", c.hostileFileLines},
	} {
		if branch.n == 0 {
			t.Errorf("no sample reached %s; the property would hold vacuously", branch.name)
		}
	}
}

// ---------------------------------------------------------------------------
// the property
// ---------------------------------------------------------------------------

// TestHandleMailDeliveryDeadlineIsolationProperty is Property 24: the per-group
// delivery deadline is isolated across Apps, and shutdown cancellation still
// covers the whole mail.
//
// Validates: Requirements 8.3, 8.12, 11.4
//
// Feature: multi-app-support, Property 24: 对于任意一封邮件、任意收件地址集合（其域名分属 k ≥ 2 个不同 App）与任意「令前 j 个组的上传或发送恰好耗尽其自身投递期限」的注入（j ∈ 0..k-1）：每个组在开始投递时拿到的 deadline 都等于「该组开始时刻 + perUserDeliveryTimeout」，与此前各组消耗的时间无关；因此第 j+1..k 个组的 Sender 被调用且其调用点观察到的 ctx.Err() 为 nil（既未 DeadlineExceeded 也未 Canceled）；前 j 个组各输出一条包含 App_ID、目标 open_id 与失败原因的错误级日志，且该失败不改变其余组的投递行为。
func TestHandleMailDeliveryDeadlineIsolationProperty(t *testing.T) {
	fx := dl24NewFixture(t)
	cov := dl24NewCoverage()

	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = dl24MinSuccessfulTests

	properties := gopter.NewProperties(params)
	properties.Property("each delivery group gets its own full budget, and shutdown cancels the rest",
		prop.ForAll(func(scn testutil.DeadlineExhaustion, attachment int) string {
			return dl24Run(fx, scn, dl24Attachments[attachment], cov)
		}, testutil.GenDeadlineExhaustion(), gen.IntRange(0, len(dl24Attachments)-1)))
	properties.TestingRun(t)
	cov.report(t)
}

// dl24Run delivers one mail under one generated scenario, its one attachment
// named attachment, and returns the first violated expectation (or "" when the
// property held).
func dl24Run(fx *dl24Fixture, scn testutil.DeadlineExhaustion, attachment string, cov *dl24Coverage) string {
	// Re-derive the mail context: the previous sample may have cancelled it for
	// good, and cancelling the outgoing one releases it. This is the same call
	// startup makes, so nothing else about the core is reset.
	fx.io.CancelMail()
	fx.io.SetContexts(context.Background())

	fx.rec = dl24NewRecorder(scn, fx.io.CancelMail)
	fx.logs.Reset()

	start := time.Now()
	fx.io.HandleMail(dl24Mail(scn, attachment))

	probes, faults, contexts := fx.rec.snapshot()
	cov.observe(scn, attachment, probes)

	if len(faults) > 0 {
		return dl24Failf("delivery violated the per-App wiring:\n  %s", strings.Join(faults, "\n  "))
	}
	if contexts != len(scn.Groups) {
		return dl24Failf("delivery used %d distinct group contexts, want %d (one per group)",
			contexts, len(scn.Groups))
	}
	byGroup, msg := dl24GroupProbes(scn, probes)
	if msg != "" {
		return msg
	}
	if msg := dl24CheckDeadlines(scn, byGroup, start); msg != "" {
		return msg
	}
	if msg := dl24CheckContextErrors(scn, byGroup); msg != "" {
		return msg
	}
	return dl24CheckErrorLogs(scn, attachment, fx.logs.Errors())
}

// dl24GroupProbes buckets the probes by group and asserts the shape every later
// assertion relies on: the groups are processed one at a time in the generator's
// order (App_ID ascending, first hit within an App_ID), and every group was
// actually reached.
func dl24GroupProbes(scn testutil.DeadlineExhaustion, probes []dl24Probe) ([][]dl24Probe, string) {
	byGroup := make([][]dl24Probe, len(scn.Groups))
	prev := -1
	for _, p := range probes {
		if p.group < prev {
			return nil, dl24Failf("call #%d (%s) belongs to group %d but group %d was already being delivered; "+
				"groups must be delivered one at a time, in App_ID order", p.seq, p.kind, p.group, prev)
		}
		prev = p.group
		byGroup[p.group] = append(byGroup[p.group], p)
	}
	for i, ps := range byGroup {
		if len(ps) == 0 {
			return nil, dl24Failf("group %d (%s) was never reached: its App's Sender was not called at all",
				i, dl24GroupName(scn, i))
		}
		if !dl24HasKind(ps, dl24KindCard) {
			return nil, dl24Failf("group %d (%s) received no card send; its Sender must be called",
				i, dl24GroupName(scn, i))
		}
	}
	return byGroup, ""
}

// dl24CheckDeadlines asserts the core claim: every group's deadline is "that
// group's own start + perUserDeliveryTimeout", whatever the earlier groups
// spent. The group's start is not directly observable, but it is bracketed by
// the moment the previous group's last call returned and the moment this group's
// first call was entered, so the deadline must land in that bracket shifted by
// one budget. A per-MAIL deadline lands below the lower bound as soon as an
// earlier group consumed any time at all.
func dl24CheckDeadlines(scn testutil.DeadlineExhaustion, byGroup [][]dl24Probe, start time.Time) string {
	lower := start
	for i, ps := range byGroup {
		first := ps[0]
		if !first.hasDeadline {
			return dl24Failf("group %d (%s) was given a context with NO deadline; each group must carry its own",
				i, dl24GroupName(scn, i))
		}
		if first.deadline.Before(lower.Add(perUserDeliveryTimeout)) {
			return dl24Failf("group %d (%s) got a deadline %v after this mail started, but its delivery could "+
				"not have begun before %v, so a full %v budget would put the deadline at %v or later; "+
				"the group's budget was shortened by what the earlier groups spent",
				i, dl24GroupName(scn, i), first.deadline.Sub(start), lower.Sub(start),
				perUserDeliveryTimeout, lower.Add(perUserDeliveryTimeout).Sub(start))
		}
		if first.deadline.After(first.enteredAt.Add(perUserDeliveryTimeout)) {
			return dl24Failf("group %d (%s) got a deadline %v after this mail started, which is more than a full "+
				"%v budget past its first call at %v",
				i, dl24GroupName(scn, i), first.deadline.Sub(start), perUserDeliveryTimeout,
				first.enteredAt.Sub(start))
		}
		for _, p := range ps[1:] {
			if !p.hasDeadline || !p.deadline.Equal(first.deadline) {
				return dl24Failf("group %d (%s) %s call saw deadline %v, but its first call saw %v; "+
					"one group must run under ONE context",
					i, dl24GroupName(scn, i), p.kind, p.deadline.Sub(start), first.deadline.Sub(start))
			}
		}
		lower = ps[len(ps)-1].returnedAt
	}
	return ""
}

// dl24CheckContextErrors asserts what each group's call sites observed: a clean
// group never sees a context error at all (requirement 8.12's "the later groups
// still get a full delivery budget"), an exhausted group starts clean and fails
// on ITS OWN deadline, and a cancelled group observes context.Canceled from the
// shutdown signal onwards.
func dl24CheckContextErrors(scn testutil.DeadlineExhaustion, byGroup [][]dl24Probe) string {
	// The groups AFTER the one the shutdown landed in never get a chance to run
	// clean: cancellation reaches them through the per-mail lifecycle context
	// before their own context is even derived, so every call site of theirs sees
	// context.Canceled. This is the cascade claim, checked first so it fails with
	// its own message.
	for _, i := range scn.CanceledGroups() {
		if i == scn.ShutdownAt {
			continue
		}
		for _, p := range byGroup[i] {
			if !errors.Is(p.errIn, context.Canceled) {
				return dl24Failf("group %d (%s) follows the cancelled group %d but its %s call observed "+
					"ctx.Err() = %v, want context.Canceled; cancellation must cover the whole mail",
					i, dl24GroupName(scn, i), scn.ShutdownAt, p.kind, p.errIn)
			}
		}
	}

	expect := dl24NewExpect(scn)
	for i, ps := range byGroup {
		want := expect.cause(i)
		if want == nil {
			// A clean group never observes a context error at all: not at entry
			// (its budget was full when the call began) and not at exit (the call
			// finished well inside it).
			for _, p := range ps {
				if p.errIn != nil || p.errOut != nil {
					return dl24Failf("group %d (%s) must be delivered with a full budget, but its %s call "+
						"observed ctx.Err() = %v at entry and %v at exit",
						i, dl24GroupName(scn, i), p.kind, p.errIn, p.errOut)
				}
			}
			continue
		}
		if ps[0].errIn != nil {
			// The group was already doomed when it started, which only the cascade
			// above can cause; it was verified there.
			if !errors.Is(want, context.Canceled) {
				return dl24Failf("group %d (%s) began with ctx.Err() = %v; a group that is not cancelled must "+
					"start with a full budget", i, dl24GroupName(scn, i), ps[0].errIn)
			}
			continue
		}
		// The group started clean, so exactly one injected call — its own deadline
		// burning out, or the shutdown signal arriving — must turn it into `want`,
		// and every call after that one must observe the same cause.
		trigger := -1
		for _, p := range ps {
			if p.action == dl24Pass {
				continue
			}
			trigger = p.seq
			if !errors.Is(p.errOut, want) {
				return dl24Failf("group %d (%s) %s call ended with ctx.Err() = %v, want %v",
					i, dl24GroupName(scn, i), p.kind, p.errOut, want)
			}
			break
		}
		if trigger < 0 {
			return dl24Failf("group %d (%s) was expected to fail with %v, but no call was injected",
				i, dl24GroupName(scn, i), want)
		}
		for _, p := range ps {
			if p.seq <= trigger {
				continue
			}
			if !errors.Is(p.errIn, want) {
				return dl24Failf("group %d (%s) %s call observed ctx.Err() = %v after the group had already "+
					"failed with %v", i, dl24GroupName(scn, i), p.kind, p.errIn, want)
			}
		}
	}
	return ""
}

// dl24CheckErrorLogs asserts the error-level reporting: every failing group
// produces at least one error-level line carrying ITS App_ID, ITS target open_id
// and ITS hit domain plus the failure reason, and no other group produces one —
// one group's exhausted deadline must not show up as another group's failure.
//
// The App_ID / open_id / domain attribution is field EQUALITY on the parsed line
// (requirement 15.26). On the card, text and upload lines the reason is compared
// as a whole suffix against the exact context error, because production appends
// it there as free text rather than as a field.
//
// The attachment-send failure line — the line that carries a `filename` field —
// is judged by dl24CheckAttachmentLine instead, and every failing group must
// produce exactly one: its one SendFile call runs after the group's context is
// already done, whichever call the failure began in (Finding F-151).
func dl24CheckErrorLogs(scn testutil.DeadlineExhaustion, attachment string, lines []string) string {
	expect := dl24NewExpect(scn)
	want := make(map[string]int, len(scn.Groups))
	group := make(map[string]int, len(scn.Groups))
	for i, g := range scn.Groups {
		key := dl24LogKey(dl24AppID(g.AppIdx), dl24OpenID(g.AppIdx, g.GroupIdx), dl24Domain(g.AppIdx, g.GroupIdx))
		group[key] = i
		want[key] = 0
	}

	seen := make(map[string]int, len(scn.Groups))
	files := make(map[string]int, len(scn.Groups))
	for _, line := range lines {
		f := testutil.ParseLogFields(line)
		key := dl24LogKey(f["app"], f["open_id"], f["domains"])
		i, known := group[key]
		if !known {
			return dl24Failf("error-level log line is attributed to no delivery group of this mail: %q", line)
		}
		cause := expect.cause(i)
		if cause == nil {
			return dl24Failf("group %d (%s) must be delivered with a full budget, but it produced an "+
				"error-level log line: %q", i, dl24GroupName(scn, i), line)
		}
		if _, isFile := f["filename"]; isFile {
			if msg := dl24CheckAttachmentLine(scn, i, attachment, cause, line); msg != "" {
				return msg
			}
			files[key]++
		} else if !strings.HasSuffix(line, cause.Error()) {
			return dl24Failf("group %d (%s) error-level log line does not end in the failure reason %q: %q",
				i, dl24GroupName(scn, i), cause.Error(), line)
		}
		seen[key]++
	}
	for key, i := range group {
		if expect.cause(i) == nil {
			continue
		}
		if seen[key] == 0 {
			return dl24Failf("group %d (%s) failed with %v but produced no error-level log line carrying "+
				"its App_ID, open_id and reason (captured lines: %d)",
				i, dl24GroupName(scn, i), expect.cause(i), len(lines))
		}
		if files[key] != 1 {
			return dl24Failf("group %d (%s) failed with %v and its one attachment send %q failed with it, "+
				"so it must produce exactly one error-level line carrying a filename field, got %d "+
				"(Finding F-151)", i, dl24GroupName(scn, i), expect.cause(i), attachment, files[key])
		}
	}
	return ""
}

// dl24CheckAttachmentLine judges the attachment-send failure line of group i
// (Finding F-151). The file name is the external sender's text, so the line
// must stay a sequence of fields the parse reads back faithfully — zero
// ParseLogFieldsStrict anomalies — with exactly one `app` field equal to the
// group's App_ID (no `app=` inside the name may become a field), and with the
// name and the failure reason each in a field of its own: `filename` equal to
// the attachment's name and `err` equal to the exact context error the group
// failed with, each exactly once.
func dl24CheckAttachmentLine(scn testutil.DeadlineExhaustion, i int, attachment string, cause error, line string) string {
	if _, anomalies := testutil.ParseLogFieldsStrict(line); len(anomalies) != 0 {
		return dl24Failf("group %d (%s) attachment-failure line for %q has %d field anomalies %v, want 0: %q",
			i, dl24GroupName(scn, i), attachment, len(anomalies), anomalies, line)
	}
	multi := testutil.ParseLogFieldsMulti(line)
	if apps, want := multi["app"], dl24AppID(scn.Groups[i].AppIdx); len(apps) != 1 || apps[0] != want {
		return dl24Failf("group %d (%s) attachment-failure line for %q parses out app=%q, want exactly one "+
			"app field equal to %q: %q", i, dl24GroupName(scn, i), attachment, apps, want, line)
	}
	if names := multi["filename"]; len(names) != 1 || names[0] != attachment {
		return dl24Failf("group %d (%s) attachment-failure line parses out filename=%q, want exactly the "+
			"attachment's name %q: %q", i, dl24GroupName(scn, i), names, attachment, line)
	}
	if errs := multi["err"]; len(errs) != 1 || errs[0] != cause.Error() {
		return dl24Failf("group %d (%s) attachment-failure line for %q parses out err=%q, want exactly the "+
			"failure reason %q: %q", i, dl24GroupName(scn, i), attachment, errs, cause.Error(), line)
	}
	return ""
}

// dl24LogKey is the canonical attribution of one delivery log line: the App_ID,
// the target open_id and the hit receiving domains requirement 8.9 demands.
func dl24LogKey(appID, openID, domains string) string {
	return fmt.Sprintf("app=%s open_id=%s domains=%s", appID, openID, domains)
}

// dl24GroupName renders a group for a failure message.
func dl24GroupName(scn testutil.DeadlineExhaustion, i int) string {
	g := scn.Groups[i]
	if g.Exhaust {
		return fmt.Sprintf("app=%s open_id=%s exhausts via %s",
			dl24AppID(g.AppIdx), dl24OpenID(g.AppIdx, g.GroupIdx), g.Mode)
	}
	return fmt.Sprintf("app=%s open_id=%s", dl24AppID(g.AppIdx), dl24OpenID(g.AppIdx, g.GroupIdx))
}

// dl24HasKind reports whether a group made a call of the given kind.
func dl24HasKind(ps []dl24Probe, kind dl24Kind) bool {
	for _, p := range ps {
		if p.kind == kind {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// the two scenarios requirement 15.22 names literally
// ---------------------------------------------------------------------------

// TestHandleMailDeliveryDeadlineTwoApps pins the two concrete scenarios
// requirement 15.22 spells out, using the same harness as the property: a mail
// addressed to two Apps where the first App's send burns its own budget, and a
// shutdown signal arriving mid-delivery. They run in about a second (one burned
// dl24Budget) and fail with
// a readable message, so a regression shows up before the 100-sample property
// has to be read.
//
// Validates: Requirements 8.3, 8.12, 11.4
func TestHandleMailDeliveryDeadlineTwoApps(t *testing.T) {
	fx := dl24NewFixture(t)
	cov := dl24NewCoverage()

	cases := []struct {
		name string
		scn  testutil.DeadlineExhaustion
		// attachment names the mail's one attachment. Both are hostile: the
		// failing groups' attachment lines must still parse out one `app`
		// field and read the name back whole (Finding F-151).
		attachment string
	}{
		{
			// The first App's card send burns its whole budget; the second App
			// must still be delivered with a full one. The attachment name forges
			// the second App's `app=` key on the first App's failure line.
			name:       "first app exhausts its own deadline",
			attachment: dl24Attachments[2],
			scn: testutil.DeadlineExhaustion{
				AppCount:     2,
				PerAppGroups: []int{1, 1},
				Groups: []testutil.DeliveryGroup{
					{AppIdx: 0, GroupIdx: 0, Exhaust: true, Mode: testutil.ExhaustCardSend},
					{AppIdx: 1, GroupIdx: 0},
				},
				ExhaustCount: 1,
				ShutdownAt:   testutil.NoShutdown,
			},
		},
		{
			// The shutdown signal lands in the first group: both groups must end
			// up cancelled. The attachment name carries a newline and forges an
			// `app=` key: one physical line per entry, one `app` field per line.
			name:       "shutdown mid-delivery cancels both apps",
			attachment: dl24Attachments[5],
			scn: testutil.DeadlineExhaustion{
				AppCount:     2,
				PerAppGroups: []int{1, 1},
				Groups: []testutil.DeliveryGroup{
					{AppIdx: 0, GroupIdx: 0},
					{AppIdx: 1, GroupIdx: 0},
				},
				ExhaustCount: 0,
				ShutdownAt:   0,
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if msg := dl24Run(fx, c.scn, c.attachment, cov); msg != "" {
				t.Error(msg)
			}
		})
	}
}
