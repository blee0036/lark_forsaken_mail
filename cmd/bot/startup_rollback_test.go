package main

// startup_rollback_test.go owns Property 16 of the multi-app-support design:
// 启动失败的全 App 回滚与关停偏序.
//
// A startup failure must never leave half a process behind. For any App set and
// any failure injection, startup returns a non-nil error naming the failing
// subject and the reason, the WHOLE Bot layer is rolled back — every App, not
// only the ones that got furthest — in the SAME partial order graceful shutdown
// uses (stop receiving -> event drain -> stop broadcasts -> WAL checkpoint ->
// close the database), SMTP never begins listening, log.Fatal is never called,
// and the graceful exit is triggered at most once.
//
// WHAT THIS FILE CAN REACH, AND WHAT IT CANNOT
//
// cmd/bot is package main, so it sees only the exported surface of internal/lark.
// Of the design's four failure injections, two are reachable in-process and two
// are not; one of those two is reached through the real main in a child process
// instead (the last item):
//
//   - SMTP bind failure — fully reachable: occupy a port, configure it, let
//     smtp.Listen fail for the real reason (requirements 9.6, 13.10).
//   - the construction/registration phase — reachable at the orchestration level
//     as an App_Registry registration failure (main's startup step ⑨). A per-App
//     newBot failure itself is NOT reachable through a loaded configuration
//     (config.Load already rejects every input newBot would refuse), so the
//     registration failure is the construction-phase failure main actually has to
//     roll back from, and it is injected here by pre-registering the failing
//     App's App_ID so its Register call returns a duplicate error naming it.
//   - "did not become ready within the timeout" and "initial fatal WebSocket
//     error" are NOT reachable IN-PROCESS: both live inside mgr.StartAll, whose
//     Bot.Start dials the open platform, and the per-App startup timeout /
//     initErr seams are unexported. The property samples therefore replay
//     main's sequence without step ⑩ and keep two failure modes (remediation
//     design §6, requirement 2.33's landing adjustment). Those two arms are
//     covered in-package and without a network by internal/lark —
//     TestManagerRollbackStopsEachAppExactlyOnceUnderEveryFailureMode asserts
//     "every App stopped exactly once" under all FOUR modes, and
//     bot_lifecycle_test.go the per-App readiness state machine's isolation
//     (requirement 9.10: TestReadinessBarrier_FailWinsClosesAdmissionLateReconnectNotDispatched,
//     TestReadinessBarrier_ConcurrentCASAcrossApps,
//     TestFatalClientErrorQueuedToInitErrAndErrors, TestFatalClientErrorIsPerApp).
//     The per-App READY DELAY dimension lands there too (Finding F-116): at
//     main's two rollback sites every App is either never started (⑨) or
//     already ready (⑪), so readiness timing has nothing to act on here.
//   - the App-startup failure through the REAL main, judged by its process exit
//     code: p16CheckAppStartExitCode runs main in a child process whose HTTPS
//     proxy is a loopback sink, so step ⑩ really runs, no App can become ready,
//     each fails on its own 30 second budget, and the exit code is main's own.
//
// How the assertions judge the rollback. "Every App's StopReceiving runs exactly
// once" is read through lark.Manager.StopReceivingCalls (p16CheckStopCalls): 0
// for every App before the rollback, 1 for every App — the failing one included
// — once the Bot layer has been stopped. Beyond the count, what this file
// asserts is the orchestration-level consequence main is responsible for: the
// rollback covers ALL constructed Apps, completes without waiting for anything
// that is not an event, and repeating it is a no-op — which is what makes a
// double teardown (two StopReceiving rounds, a second database close) harmless
// rather than a panic.
//
// The release-order assertion is behavioural rather than structural. A broadcast
// worker is parked mid-send, so the rollback tail cannot progress past
// StopBroadcasts; while it is parked the Bot layer must ALREADY be fully stopped
// (no App's stop waits for a broadcast) and the database must still be OPEN,
// and only after the send is released may the database close. Startup rollback
// and graceful shutdown share that tail (requirement 13.10), so this pins the
// requirement 9.9 / 15.15 ordering from the rollback side; main_test.go's
// TestGracefulShutdownClosesDBLastAfterBroadcastDrain pins it from the
// gracefulShutdown side. The WAL checkpoint is judged by its effect: after
// db.Close the -wal file is truncated, not left holding frames.
//
// Two clauses of the property are judged elsewhere in kind rather than repeated
// here. "log.Fatal is never called" is a source-level invariant no in-process
// assertion can prove (a log.Fatal would take the test binary down with it, which
// is the point) and is asserted for every file of cmd/bot and internal/* by
// no_log_fatal_test.go; every sample below does, however, run the real rollback
// to completion in-process, so any such exit on these paths would be impossible
// to miss. "The graceful exit is triggered at most once" is asserted from its two
// observable ends: the Manager publishes nothing on its single fatal channel, and
// repeating the whole teardown is a no-op.
//
// Every package-level identifier is prefixed p16 so this file can live beside the
// other cmd/bot test files in package main.
//
// Validates: Requirements 9.1, 9.7, 9.8, 9.9, 9.10, 9.12, 13.10

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	larksdk "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	appio "lark-forsaken-mail/internal/io"
	"lark-forsaken-mail/internal/lark"
	"lark-forsaken-mail/internal/smtp"
	"lark-forsaken-mail/internal/testutil"
)

const (
	// p16MinSuccessfulTests is the design's floor for every property test. Each
	// sample writes a configuration, opens and migrates a fresh SQLite database,
	// builds one Bot per App and tears the whole layer down again, so the count
	// stays at the floor.
	p16MinSuccessfulTests = 100

	// p16MaxApps is the inclusive upper bound on the generated App count
	// (1..5 Apps, per the design's generator).
	p16MaxApps = 5

	// p16RequestID is the broadcast request_id used by the parked-worker samples.
	// One broadcast per sample, each with its own database, so a fixed value is
	// enough to keep (App_ID, request_id) unique.
	p16RequestID = "p16-rollback"

	// p16ParkedGrace is how long the rollback is watched for a premature
	// completion while a broadcast worker is parked mid-send — once from the start
	// of the rollback and, when the Bot layer finishes stopping only after that,
	// once more from that moment. It only has to be long enough for a WRONG
	// ordering (a drain that does not wait, a database closed before the worker
	// drained) to show up; the correct ordering blocks for as long as the send is
	// parked, so that half of the check never depends on this value being
	// generous. The Bot layer is NOT required to stop within it: how long
	// stopping every App takes depends on the machine's load, so that half is
	// polled for up to p16StepTimeout (design.md §5 F-141 — a positive check at
	// the end of this window failed under load with no step recorded yet).
	p16ParkedGrace = 50 * time.Millisecond

	// p16PollInterval is how often a step that must be reached on its own is
	// looked for while it is polled for (bounded by p16StepTimeout).
	p16PollInterval = time.Millisecond

	// p16StepTimeout bounds every step that must finish on its own. A hang here is
	// the failure mode the partial order exists to prevent (an App's counter
	// awaited before every App stopped, a database close waiting on a worker that
	// waits on the database), so it is reported as a falsification rather than
	// left to the go test deadline.
	p16StepTimeout = 30 * time.Second

	// p16DuplicateReason is the reason text the App_Registry gives when a second
	// runtime claims an App_ID that is already registered.
	p16DuplicateReason = "duplicate app_id"

	// p16FatalMarker is the phrase the Manager logs when it publishes the FIRST
	// fatal WebSocket error, i.e. when it triggers the single process-wide
	// graceful exit. A startup rollback must never produce it.
	p16FatalMarker = "triggering graceful shutdown"

	// p16ClosedDBMarker is what the SQLite driver reports when something touches
	// the pool after Close. Seeing it in a broadcast worker's aggregated error
	// would mean the database was closed before the workers drained.
	p16ClosedDBMarker = "database is closed"
)

// The three recorded rollback steps, in the order requirement 9.9 prescribes.
const (
	p16StepBotLayerStopped   = "bot_layer_stopped"
	p16StepBroadcastsDrained = "broadcasts_drained"
	p16StepDatabaseClosed    = "database_closed"
)

// p16FailureMode is which startup failure the sample injects.
type p16FailureMode string

const (
	// p16FailRegister fails main's startup step ⑨ (App_Registry registration) for
	// the sample's failing App: the construction-phase failure that is reachable
	// from outside internal/lark (requirement 9.12).
	p16FailRegister p16FailureMode = "register_duplicate_app_id"

	// p16FailSMTPBind fails main's startup step ⑪ (SMTP bind) by configuring a
	// port that is already taken (requirement 9.6).
	p16FailSMTPBind p16FailureMode = "smtp_bind"
)

// p16AppIDPool is the candidate App_ID pool, in ascending byte order, so a subset
// drawn from it is already in the order cfg.Apps() returns. It is deliberately
// adversarial for substring-based judgements ("a" is a prefix of "ab"; "team-a"
// and "team_b" differ only in a byte that sorts before / after '-'). Treat it as
// read-only.
var p16AppIDPool = []string{"a", "ab", "default", "team-a", "team_b", "z"}

// p16Sample is one generated scenario.
type p16Sample struct {
	// AppIDs are the configured App_IDs, ascending — 1..p16MaxApps of them.
	AppIDs []string
	// Platforms holds each App's own platform, index-aligned with AppIDs, so
	// feishu-only, lark-only and mixed deployments all occur (requirement 1.13).
	Platforms []string
	// Upload marks the Apps that configured an upload endpoint, index-aligned with
	// AppIDs. It decides whether that App's runtime must carry its own Uploader or
	// a genuinely nil one (requirement 11.3).
	Upload []bool
	// FailIndex selects the App the failure is injected at (p16FailRegister). It
	// ranges over every index, including the first and the last, so "the App that
	// failed is the only one that had not been registered yet" and "every other
	// App was already registered" both occur.
	FailIndex int
	// Mode is the injected failure.
	Mode p16FailureMode
	// ParkBroadcast parks a broadcast worker mid-send for the whole rollback, which
	// is what makes the release order observable instead of merely asserted.
	ParkBroadcast bool
}

// String renders the sample for a falsification message.
func (s p16Sample) String() string {
	return fmt.Sprintf("{apps=%v platforms=%v upload=%v fail_index=%d fail_id=%q mode=%s parked_broadcast=%t}",
		s.AppIDs, s.Platforms, s.Upload, s.FailIndex, s.FailID(), s.Mode, s.ParkBroadcast)
}

// FailID is the App_ID the injected failure is attributed to.
func (s p16Sample) FailID() string { return s.AppIDs[s.FailIndex] }

// p16Gen generates a p16Sample. No shrinker is attached: the three index-aligned
// slices would have to shrink in step, and the samples are small enough to read
// as they are (the same choice p10Gen makes).
func p16Gen() gopter.Gen {
	return func(params *gopter.GenParameters) *gopter.GenResult {
		return gopter.NewGenResult(p16Draw(params.Rng), gopter.NoShrinker)
	}
}

// p16Draw builds one sample.
func p16Draw(rng *rand.Rand) p16Sample {
	n := 1 + rng.Intn(p16MaxApps)
	picked := rng.Perm(len(p16AppIDPool))[:n]
	sort.Ints(picked)

	s := p16Sample{
		AppIDs:        make([]string, 0, n),
		Platforms:     make([]string, n),
		Upload:        make([]bool, n),
		FailIndex:     rng.Intn(n),
		Mode:          p16FailRegister,
		ParkBroadcast: rng.Intn(2) == 0,
	}
	for _, i := range picked {
		s.AppIDs = append(s.AppIDs, p16AppIDPool[i])
	}
	for i := range s.Platforms {
		s.Platforms[i] = config.PlatformFeishu
		if rng.Intn(2) == 0 {
			s.Platforms[i] = config.PlatformLark
		}
		s.Upload[i] = rng.Intn(2) == 0
	}
	if rng.Intn(2) == 0 {
		s.Mode = p16FailSMTPBind
	}
	return s
}

// TestStartupFailureRollbackProperty is Property 16.
//
// Validates: Requirements 9.1, 9.7, 9.8, 9.9, 9.10, 9.12, 13.10
//
// Feature: multi-app-support, Property 16: 对于任意 App 集合与任意一个失败注入（某个 App 构造失败 / 某个 App 在 30 秒内未 ready / 某个 App 返回初始致命 WebSocket 错误 / SMTP 绑定失败），启动过程返回非 nil 错误且错误信息包含失败 App_ID 与失败原因；已启动的每个 App 的 StopReceiving 恰好被调用 1 次；SMTP 从未开始监听（或已绑定的监听被关闭）；释放顺序与优雅退出的偏序一致（停接 → 事件排空 → 停广播 → WAL checkpoint → 关库）；过程中从不调用 log.Fatal，且优雅退出流程只被触发一次。
func TestStartupFailureRollbackProperty(t *testing.T) {
	// The standard logger is process-global, so this test must not run in parallel
	// with a sibling; CaptureLogs restores the previous writer itself. Capturing
	// also keeps a hundred samples' startup chatter out of the test output.
	buffer := testutil.CaptureLogs(t)

	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = p16MinSuccessfulTests
	properties := gopter.NewProperties(params)

	properties.Property("a startup failure names its subject and reason, rolls every App back in the graceful order, closes the database last, and never triggers the graceful exit twice",
		prop.ForAll(
			func(s p16Sample) string {
				return p16Check(t, buffer, s)
			},
			p16Gen(),
		))

	properties.TestingRun(t)
}

// TestStartupFailureRollbackExamples pins the shapes that carry the most meaning
// as fixed examples, judged by the same assertions as the property: the
// single-App deployment (where the failing App is also the only App to roll
// back), a mixed-platform deployment failing at its FIRST App (so the other Apps
// were never registered), a mixed-platform deployment failing at its LAST App (so
// every other App was already registered and must still be rolled back), and the
// SMTP bind failure — the one arm where every App got through construction and
// registration untouched. A last case takes the App-startup failure (step ⑩)
// through the real main in a child process and judges its exit code
// (p16CheckAppStartExitCode, remediation requirement 2.33).
//
// Validates: Requirements 9.1, 9.6, 9.7, 9.9, 9.12, 13.10
func TestStartupFailureRollbackExamples(t *testing.T) {
	buffer := testutil.CaptureLogs(t)

	cases := []struct {
		name   string
		sample p16Sample
	}{
		{
			name: "single app, registration failure",
			sample: p16Sample{
				AppIDs:    []string{"a"},
				Platforms: []string{config.PlatformFeishu},
				Upload:    []bool{false},
				FailIndex: 0,
				Mode:      p16FailRegister,
			},
		},
		{
			name: "mixed platforms, first app fails registration, broadcast parked",
			sample: p16Sample{
				AppIDs:        []string{"a", "team-a", "z"},
				Platforms:     []string{config.PlatformFeishu, config.PlatformLark, config.PlatformFeishu},
				Upload:        []bool{true, false, true},
				FailIndex:     0,
				Mode:          p16FailRegister,
				ParkBroadcast: true,
			},
		},
		{
			name: "mixed platforms, last app fails registration",
			sample: p16Sample{
				AppIDs:    []string{"ab", "default", "team_b"},
				Platforms: []string{config.PlatformLark, config.PlatformFeishu, config.PlatformLark},
				Upload:    []bool{false, true, false},
				FailIndex: 2,
				Mode:      p16FailRegister,
			},
		},
		{
			name: "mixed platforms, smtp bind failure, broadcast parked",
			sample: p16Sample{
				AppIDs:        []string{"a", "ab"},
				Platforms:     []string{config.PlatformFeishu, config.PlatformLark},
				Upload:        []bool{true, true},
				FailIndex:     1,
				Mode:          p16FailSMTPBind,
				ParkBroadcast: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if msg := p16Check(t, buffer, tc.sample); msg != "" {
				t.Error(msg)
			}
		})
	}

	// The samples above replay main's sequence in-process, so they can judge
	// what the rollback released but never the process exit code. This case runs
	// the REAL main in a child process through an App-startup failure (step ⑩)
	// and judges exactly that (remediation requirement 2.33).
	t.Run("app startup failure through the real main exits non-zero", p16CheckAppStartExitCode)
}

// ---------------------------------------------------------------------------
// The App-startup failure path through the real main, judged by exit code
// ---------------------------------------------------------------------------

const (
	// p16ReadyBudget is each App's own readiness budget (requirements 2.8, 9.7).
	// An App whose WebSocket is not ready by then fails startup, and because every
	// App gets its own budget concurrently, the whole step takes one budget, not
	// one per App.
	p16ReadyBudget = 30 * time.Second
)

// p16ProxyEnvNames are the variables net/http consults to choose a proxy (both
// spellings of each are matched by ordDropEnv). They are removed from the
// child's environment before the sink is installed, so an inherited NO_PROXY
// cannot route the child around the sink.
var p16ProxyEnvNames = []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "REQUEST_METHOD"}

// p16CheckAppStartExitCode drives the real entry point through main's startup
// step ⑩ (mgr.StartAll) with no network, and asserts the process exits with
// main's startup-failure code after rolling the whole startup back
// (remediation requirement 2.33; Source_Spec requirements 9.6, 9.7, 13.10).
//
// How the failure is made deterministic without a network: the child's HTTPS
// proxy is a loopback sink held by this test (p16ProxySink). Each App's
// WebSocket bootstrap is an HTTPS request to its own platform's open-platform
// host, so it reaches the sink as a CONNECT, is refused, and the SDK treats the
// refusal as a transient error and keeps retrying. No App can become ready, so
// every App fails startup on its OWN 30 second budget — the "did not become
// ready" arm, reached through the production code rather than through a seam —
// and StartAll rolls the Bot layer back before main finishes the rollback and
// exits. Nothing leaves the machine: the sink refuses every tunnel.
//
// The evidence that the failure is the App-startup one and nothing earlier or
// later: the sink saw each App's own platform host (the child reached step ⑩
// for both Apps), the migration line is present (steps ② and ③ ran), the fatal
// line names the Bot_Manager stage and the readiness cause, the second App's
// failure is logged under its own App_ID, and no line of a later stage exists —
// the configured SMTP port is held by this test, so a premature bind could not
// have passed quietly. The WAL of the migrated database is gone or empty, which
// only a real db.Close achieves: an exit without the rollback would leave the
// migration's frames behind.
//
// The gate is ordChildGate (-short only), never the child test's own switch.
//
// What is NOT asserted: the absence of race-detector reports in the child's
// output. The child is this race-enabled binary running the third-party SDK's
// reconnect loop, and that SDK's (*ws.Client).Close writes its autoReconnect
// flag without synchronization while Start has already read it (Finding F-117).
// Whether the detector sees a happens-before edge between the two depends only
// on the SDK's random first-reconnect jitter (0–30 s) landing inside the 30 s
// budget, so a check on it would judge that jitter, not this repository. The
// exit code is unaffected either way: main exits through os.Exit(1), and the
// race runtime only rewrites a zero exit status.
func p16CheckAppStartExitCode(t *testing.T) {
	ordChildGate(t, "an App-startup failure waits out each App's 30 second readiness budget")

	sink := p16NewProxySink(t)
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	port := ordOccupyPort(t)
	// One App per platform, so each App's bootstrap goes to ITS OWN platform's
	// host and the sink can tell the two apart (requirement 1.13).
	cfgPath := ordWriteConfigPlatforms(t, dir, dataDir, port, config.PlatformFeishu, config.PlatformLark)

	out := ordRunStartupWith(t, cfgPath, ordChildOptions{
		DropEnv: p16ProxyEnvNames,
		Env:     []string{"HTTPS_PROXY=" + sink.proxyURL(), "HTTP_PROXY=" + sink.proxyURL()},
	})

	// The exit code main gives every startup failure.
	if out.exitCode != 1 {
		t.Errorf("startup exited %d after every App failed to become ready, want 1 (run() returned an error and main exited non-zero, requirement 13.10); output:\n%s",
			out.exitCode, out.output)
	}
	if strings.Contains(out.output, ordNoErrorMarker) {
		t.Errorf("startup returned no error although no App could become ready; output:\n%s", out.output)
	}

	// The failing step: step ⑩, for the reason "not ready in time", naming the
	// first App in App_ID order as StartAll returns it (requirement 9.7).
	fatal := p16LinesContaining(out.output, "fatal: ")
	if len(fatal) != 1 {
		t.Fatalf("the child printed %d fatal line(s), want exactly 1; output:\n%s", len(fatal), out.output)
	}
	for _, want := range []string{"fatal: start lark manager: ", "lark: app ord-a startup failed: ", lark.ErrWSNotReady.Error()} {
		if !strings.Contains(fatal[0], want) {
			t.Errorf("the fatal line does not contain %q, so the abort cannot be attributed to App ord-a's readiness at step ⑩: %s", want, fatal[0])
		}
	}
	// The other App's failure is still diagnosable, under its own App_ID, read as
	// a parsed value rather than a substring (requirement 15.26).
	additional := p16LinesContaining(out.output, "additional startup failure")
	if len(additional) != 1 {
		t.Errorf("the child logged %d additional startup failure line(s), want exactly 1 (App ord-b); output:\n%s", len(additional), out.output)
	} else if got := testutil.ParseLogFieldsMulti(additional[0])["app"]; !reflect.DeepEqual(got, []string{"ord-b"}) {
		t.Errorf("the additional startup failure is attributed to app=%q, want exactly [\"ord-b\"]: %s", got, additional[0])
	}

	// Every App got its own full budget, concurrently: at least one budget, and
	// well short of one budget per App.
	if out.elapsed < p16ReadyBudget {
		t.Errorf("the child exited after %s, before an App's %s readiness budget could have elapsed; the failure is not the readiness timeout", out.elapsed, p16ReadyBudget)
	}
	if out.elapsed >= 2*p16ReadyBudget {
		t.Errorf("the child took %s for two Apps, i.e. at least one %s budget per App; the Apps must start concurrently, each on its own budget (requirements 2.8, 9.7)", out.elapsed, p16ReadyBudget)
	}

	// Step ⑩ really ran for BOTH Apps, each against its own platform, and
	// nothing else was dialed.
	if got, want := sink.targets(), p16PlatformTargets(t); !reflect.DeepEqual(got, want) {
		t.Errorf("the child's outbound tunnels went to %v, want exactly each App's own platform host %v", got, want)
	}
	if other := sink.others(); len(other) != 0 {
		t.Errorf("the child sent %d non-CONNECT request(s) to the proxy sink: %v", len(other), other)
	}

	// The earlier steps ran and no later one did.
	if !strings.Contains(out.output, "migration committed") {
		t.Errorf("the child logged no migration line, so the abort may have happened before step ⑩; output:\n%s", out.output)
	}
	for _, marker := range append([]string{p16FatalMarker}, ordLaterStageMarkers...) {
		if strings.Contains(out.output, marker) {
			t.Errorf("the child reached a stage it must not reach after an App-startup failure (log contains %q); SMTP must never be bound and the graceful exit never triggered (requirements 9.6, 9.8); output:\n%s",
				marker, out.output)
		}
	}

	// The rollback closed the database: the migration wrote WAL frames, and only
	// db.Close checkpoints them away.
	dbPath := filepath.Join(dataDir, "mail.db")
	if _, err := os.Stat(dbPath); err != nil {
		t.Errorf("%s does not exist (stat: %v); the child never opened the database, so it did not reach step ⑩", dbPath, err)
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil && info.Size() != 0 {
		t.Errorf("%s-wal still holds %d byte(s) after the child exited; the rollback must close the database (WAL checkpoint) before the exit (requirement 13.10)", dbPath, info.Size())
	}
}

// p16LinesContaining returns the lines of output that contain fragment.
func p16LinesContaining(output, fragment string) []string {
	var out []string
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, fragment) {
			out = append(out, strings.TrimRight(line, "\r"))
		}
	}
	return out
}

// p16PlatformTargets is the set of CONNECT targets the two-platform child must
// tunnel to — each platform's open-platform host on the HTTPS port — read from
// the SDK constants so it stays in lockstep with them, sorted.
func p16PlatformTargets(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, base := range []string{larksdk.FeishuBaseUrl, larksdk.LarkBaseUrl} {
		u, err := url.Parse(base)
		if err != nil || u.Hostname() == "" {
			t.Fatalf("parse SDK base URL %q: %v", base, err)
		}
		out = append(out, net.JoinHostPort(u.Hostname(), "443"))
	}
	sort.Strings(out)
	return out
}

// p16ProxySink is a loopback HTTP proxy that refuses to tunnel anywhere. It
// records every CONNECT target it is asked for, so the test can tell which hosts
// the child tried to reach, and answers each with 403, which the SDK's HTTP
// client reports as an ordinary (retryable) request error.
type p16ProxySink struct {
	ln net.Listener
	wg sync.WaitGroup

	mu      sync.Mutex
	connect map[string]bool
	other   []string
}

// p16NewProxySink starts a sink on a loopback port; it stops with the test.
func p16NewProxySink(t *testing.T) *p16ProxySink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("start the proxy sink: %v", err)
	}
	s := &p16ProxySink{ln: ln, connect: make(map[string]bool)}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

// proxyURL is the proxy URL to hand the child.
func (s *p16ProxySink) proxyURL() string { return "http://" + s.ln.Addr().String() }

func (s *p16ProxySink) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return // the listener was closed by the test's cleanup
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.refuse(conn)
		}()
	}
}

// refuse reads one proxy request, records it, and refuses it.
func (s *p16ProxySink) refuse(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(p16StepTimeout))
	req, err := http.ReadRequest(bufio.NewReader(conn))

	s.mu.Lock()
	switch {
	case err != nil:
		s.other = append(s.other, "unreadable request: "+err.Error())
	case req.Method == http.MethodConnect:
		s.connect[req.Host] = true
	default:
		s.other = append(s.other, req.Method+" "+req.URL.String())
	}
	s.mu.Unlock()

	_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
}

// targets returns the distinct CONNECT targets seen so far, sorted.
func (s *p16ProxySink) targets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.connect))
	for host := range s.connect {
		out = append(out, host)
	}
	sort.Strings(out)
	return out
}

// others returns every request that was not a readable CONNECT.
func (s *p16ProxySink) others() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.other...)
}

// p16Check runs one sample end to end and returns the falsification message, or
// "" when the property held for it. Failures of the harness itself (a
// configuration that will not load, a database that will not open) are reported
// with t.Fatalf: they are defects in the test setup, not counter-examples.
//
// The sequence mirrors main.run() exactly, minus the one step an in-process test
// cannot take (⑩ mgr.StartAll, which dials; the real main takes it in
// p16CheckAppStartExitCode): db.New -> Migrate -> App_Registry + IO + Init ->
// Startup_Gate (closed) -> NewManager -> SetBroadcastFinalizer -> register every
// runtime -> SMTP bind -> and then the rollback main performs for whichever of
// those steps the sample failed.
func p16Check(t *testing.T, buffer *testutil.LogBuffer, s p16Sample) string {
	t.Helper()
	ctx := context.Background()

	// The SMTP arm needs a port that is genuinely taken, so the bind fails for the
	// real reason rather than a synthetic one. The register arm never reaches the
	// bind, and configuring the same occupied port for it keeps both arms'
	// configurations identical in shape.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy a port: %v", err)
	}
	defer func() { _ = occupied.Close() }()
	port := occupied.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	cfg := p16WriteConfig(t, dir, s, port)

	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer func() { _ = database.Close() }()
	// db.New only opens the pool and sets WAL; the schema is the migrator's job
	// (startup step ③), and io.Init below reads domain_user.
	if _, err := db.NewMigrator(database).Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// ⑥ ONE App_Registry, shared by main's side and the core.
	reg := appio.NewAppRegistry()
	core := appio.NewWithRegistry(cfg, database, reg)
	core.SetContexts(ctx)
	if err := core.Init(ctx); err != nil {
		t.Fatalf("io.Init: %v", err)
	}

	// ⑦ + ⑧ the closed process-level Startup_Gate and the Bot_Manager, which dials
	// nothing.
	gate := lark.NewStartupGate()
	mgr, err := lark.NewManager(ctx, cfg, core, gate)
	if err != nil {
		t.Fatalf("lark.NewManager for %v: %v", s, err)
	}
	core.SetBroadcastFinalizer(mgr)
	// Whatever this sample decides, the Bot layer must not outlive it. Both calls
	// are idempotent, so they cost nothing when the rollback below already ran.
	defer stopBotLayer(mgr)

	runtimes := mgr.Runtimes(uploadHTTPTimeout)
	if msg := p16CheckConstruction(s, mgr, runtimes); msg != "" {
		return msg
	}

	// A parked worker needs a Sender it can park in, registered the way production
	// registers one, so the broadcast resolves it out of the App_Registry.
	var parked *p16Sender
	if s.ParkBroadcast {
		parked = p16NewSender()
		// However this sample ends, the parked send must be released, or the worker
		// (and the rollback waiting for it) would leak into the rest of the run.
		defer parked.release()
		for _, rt := range runtimes {
			rt.Sender = parked
		}
	}

	// ⑨ Registration, with the register arm's failure injected by claiming the
	// failing App_ID first.
	startupErr, msg := p16Register(t, s, reg, runtimes, parked)
	if msg != "" {
		return msg
	}

	if s.ParkBroadcast {
		if msg := p16ParkBroadcast(t, ctx, s, database, core, parked); msg != "" {
			return msg
		}
	}

	// ⑪ The SMTP bind. The register arm never gets here in main, so its server is
	// built but never asked to listen — either way no listener may exist.
	smtpSrv := smtp.New(cfg)
	if s.Mode == p16FailSMTPBind {
		startupErr = smtpSrv.Listen()
		if startupErr == nil {
			return fmt.Sprintf("for %v: smtp.Listen on the occupied port %d returned nil, want a bind error", s, port)
		}
		if !strings.Contains(startupErr.Error(), strconv.Itoa(port)) {
			return fmt.Sprintf("for %v: the bind error does not name the address it failed on (port %d): %v", s, port, startupErr)
		}
	}
	if addr := smtpSrv.Addr(); addr != nil {
		return fmt.Sprintf("for %v: SMTP began listening on %v during a failed startup; it must never listen (req 9.6)", s, addr)
	}
	if startupErr == nil {
		return fmt.Sprintf("for %v: startup returned no error at all, want the injected %s failure", s, s.Mode)
	}

	return p16CheckRollback(t, ctx, buffer, s, cfg, database, core, mgr, parked)
}

// p16Register performs main's startup step ⑨ and returns the startup error the
// sample expects from it (nil for the SMTP arm), plus a falsification message.
//
// The register arm's injection is a pre-claim: a SECOND runtime for the failing
// App_ID is registered before the loop, so when the loop reaches that App the
// registry refuses it, exactly as it would refuse a configuration that slipped a
// duplicate App_ID past config.Load (requirement 9.12). Every earlier App is
// already registered at that point and every later one never is — which is
// precisely the state the rollback has to cope with.
func p16Register(t *testing.T, s p16Sample, reg *appio.AppRegistry, runtimes []*appio.AppRuntime, parked *p16Sender) (error, string) {
	t.Helper()

	if s.Mode == p16FailRegister {
		claim := &appio.AppRuntime{App: runtimes[s.FailIndex].App, Sender: runtimes[s.FailIndex].Sender}
		if parked != nil {
			claim.Sender = parked
		}
		if err := reg.Register(claim); err != nil {
			t.Fatalf("pre-claiming app_id %q for %v: %v", s.FailID(), s, err)
		}
	}

	for i, rt := range runtimes {
		err := reg.Register(rt)
		if err == nil {
			continue
		}
		if s.Mode != p16FailRegister || i != s.FailIndex {
			return nil, fmt.Sprintf("for %v: registering app %q (index %d) failed unexpectedly: %v", s, rt.App.ID, i, err)
		}
		// The error main wraps and returns must identify BOTH the App and the
		// reason. The App_ID is matched in its quoted form, never as a bare
		// substring: a valid App_ID may be a single byte and would otherwise match
		// inside another App_ID, a domain or the prose (requirement 15.26).
		text := err.Error()
		if !strings.Contains(text, strconv.Quote(s.FailID())) {
			return nil, fmt.Sprintf("for %v: the registration error does not name the failing app_id %q: %v", s, s.FailID(), err)
		}
		if !strings.Contains(text, p16DuplicateReason) {
			return nil, fmt.Sprintf("for %v: the registration error does not state the reason %q: %v", s, p16DuplicateReason, err)
		}
		return err, ""
	}

	if s.Mode == p16FailRegister {
		return nil, fmt.Sprintf("for %v: every App registered although app_id %q was already claimed; a duplicate App_ID must abort startup (req 9.12)", s, s.FailID())
	}
	return nil, ""
}

// p16ParkBroadcast seeds one recipient for the FIRST App and parks its broadcast
// worker inside SendText, so the whole rollback below runs with in-flight
// broadcast work outstanding. The first App is used because it is registered in
// every arm — either by the loop or, when it is the failing App itself, by the
// pre-claim.
//
// A broadcast cannot actually be in flight during a real startup rollback (the
// Startup_Gate never opened, so no event could have started one). It is injected
// deliberately: the rollback tail it exercises — StopBroadcasts before the
// database close — is the very tail graceful shutdown uses, where in-flight
// workers ARE reachable, and requirement 13.10 is the statement that the two
// paths share it.
func p16ParkBroadcast(t *testing.T, ctx context.Context, s p16Sample, database *db.DB, core *appio.IO, parked *p16Sender) string {
	t.Helper()

	appID := s.AppIDs[0]
	if err := database.InsertDomain(ctx, "d0.example.com", appID, "ou_0"); err != nil {
		t.Fatalf("seed a broadcast recipient for app %q: %v", appID, err)
	}
	if _, err := core.StartBroadcast(appID, p16RequestID, "hello"); err != nil {
		t.Fatalf("StartBroadcast for app %q: %v", appID, err)
	}
	select {
	case <-parked.entered:
		return ""
	case <-time.After(p16StepTimeout):
		return fmt.Sprintf("for %v: the broadcast worker of app %q never reached SendText", s, appID)
	}
}

// p16CheckRollback runs the rollback main performs for this sample's failure and
// judges it.
//
// main's two rollback sites (steps ⑨ and ⑪) run the same three actions in the
// same order — stopBotLayer, StopBroadcasts, db.Close — so one sequence covers
// both arms. It runs in a goroutine because a correct rollback BLOCKS while a
// broadcast worker is parked, and that blocking is what the ordering assertions
// read.
func p16CheckRollback(t *testing.T, ctx context.Context, buffer *testutil.LogBuffer, s p16Sample,
	cfg *config.Config, database *db.DB, core *appio.IO, mgr *lark.Manager, parked *p16Sender) string {
	t.Helper()

	// Nothing has stopped any App yet: construction, registration and the SMTP
	// bind never call StopReceiving, so the count the rollback adds is exactly
	// what it reads afterwards.
	if msg := p16CheckStopCalls(s, mgr, 0, "before the rollback"); msg != "" {
		return msg
	}

	rec := &p16Recorder{}
	var bcErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		// ① every App stops receiving, THEN all their event counters are awaited,
		//    THEN the Manager-owned shared resources are released.
		stopBotLayer(mgr)
		rec.mark(p16StepBotLayerStopped)
		// ③ broadcast workers drained (main logs their aggregated errors).
		bcErr = core.StopBroadcasts()
		rec.mark(p16StepBroadcastsDrained)
		// ④ WAL checkpoint + connection pool closed, LAST.
		_ = database.Close()
		rec.mark(p16StepDatabaseClosed)
	}()

	if parked != nil {
		// While the send is parked the rollback must be stuck in the broadcast
		// drain: past the Bot layer (no App's stop waits for a broadcast) and not
		// yet at the database.
		//
		// (a) For p16ParkedGrace it must not complete.
		select {
		case <-done:
			return p16CompletedWhileParked(s)
		case <-time.After(p16ParkedGrace):
		}
		// (b) The Bot layer must stop on its own while the send stays parked. It
		//     is polled for, bounded by p16StepTimeout, rather than required
		//     within the grace: its cost is the machine's load, not the ordering
		//     (F-141). A Bot layer that waits for broadcast work never gets there.
		late, msg := p16AwaitBotLayerStopped(s, rec, done)
		if msg != "" {
			return msg
		}
		// (c) If it got there only after the grace, the drain and the close have
		//     had no time yet to go wrong: watch for one more grace from here, so
		//     a rollback that does not wait for the parked worker is caught
		//     whatever the Bot layer cost.
		if late {
			select {
			case <-done:
				return p16CompletedWhileParked(s)
			case <-time.After(p16ParkedGrace):
			}
		}
		if steps := rec.snapshot(); p16Reached(steps, p16StepDatabaseClosed) {
			return fmt.Sprintf("for %v: the database was closed while a broadcast worker was still mid-send; it must be closed LAST (reqs 9.9, 13.10); recorded steps: %v", s, steps)
		}
		// The Bot layer is done with, so every App has been stopped — once — before
		// anything waits on broadcast work.
		if msg := p16CheckStopCalls(s, mgr, 1, "while the rollback waits on a parked broadcast"); msg != "" {
			return msg
		}
		// ... and the database is not merely "not marked closed": it is still usable.
		if _, err := database.SelectAllUniqueLarkIDs(ctx, s.AppIDs[0]); err != nil {
			return fmt.Sprintf("for %v: the database was already unusable while a broadcast worker was mid-send (%v); it must be closed LAST (reqs 9.9, 13.10)", s, err)
		}
		parked.release()
	}

	select {
	case <-done:
	case <-time.After(p16StepTimeout):
		return fmt.Sprintf("for %v: the rollback did not complete within %s; recorded steps: %v (a step that waits on a later one deadlocks here)", s, p16StepTimeout, rec.snapshot())
	}

	// The release order IS the graceful-shutdown order (requirements 9.9, 13.10).
	want := []string{p16StepBotLayerStopped, p16StepBroadcastsDrained, p16StepDatabaseClosed}
	if got := rec.snapshot(); !p16SameSteps(got, want) {
		return fmt.Sprintf("for %v: the rollback released in the order %v, want %v", s, got, want)
	}
	// A worker that touched the pool after it closed would prove the opposite
	// ordering even though the marks came out right.
	if bcErr != nil && strings.Contains(bcErr.Error(), p16ClosedDBMarker) {
		return fmt.Sprintf("for %v: a broadcast worker found the database closed: %v; the database must be closed only after the workers drain (req 13.10)", s, bcErr)
	}
	// Every constructed App — the failing one included — was stopped by exactly
	// one responsible party (remediation requirement 2.33). Read BEFORE
	// p16CheckReleased, whose repeated teardown adds one more call per App.
	if msg := p16CheckStopCalls(s, mgr, 1, "after the rollback"); msg != "" {
		return msg
	}

	if msg := p16CheckReleased(ctx, s, cfg, database, core, mgr); msg != "" {
		return msg
	}
	// No fatal WebSocket error can exist here (no WebSocket ran), so the single
	// process-wide graceful exit must never have been triggered — and the rollback
	// must not have invented a trigger of its own.
	for _, line := range buffer.Lines() {
		if strings.Contains(line, p16FatalMarker) {
			return fmt.Sprintf("for %v: the rollback triggered the graceful exit: %q; a startup failure returns a non-zero exit instead (reqs 9.8, 13.10)", s, line)
		}
	}
	return ""
}

// p16CheckReleased judges the state the rollback left behind: the database
// closed with its WAL checkpointed, no fatal error published, and every step
// repeatable — because both rollback sites and graceful shutdown share these
// calls, so a second round must be a no-op rather than a panic or a hang.
func p16CheckReleased(ctx context.Context, s p16Sample, cfg *config.Config,
	database *db.DB, core *appio.IO, mgr *lark.Manager) string {

	if _, err := database.SelectAllUniqueLarkIDs(ctx, s.AppIDs[0]); err == nil {
		return fmt.Sprintf("for %v: the database is still open after the rollback; it must be closed (req 13.10)", s)
	}
	// db.Close checkpoints the WAL with TRUNCATE before closing the pool, so the
	// -wal file cannot be left holding frames (requirement 11.7). It is either
	// gone or empty.
	wal := cfg.DBPath() + "-wal"
	if info, err := os.Stat(wal); err == nil && info.Size() != 0 {
		return fmt.Sprintf("for %v: %s still holds %d byte(s) after the rollback; the WAL must be checkpointed before the database is closed", s, wal, info.Size())
	}

	select {
	case err := <-mgr.Errors():
		return fmt.Sprintf("for %v: the Manager published a fatal error during a startup rollback: %v; no WebSocket ever ran (req 9.8)", s, err)
	default:
	}

	// A second round of exactly the same teardown: idempotent per App (no double
	// stop), idempotent for the shared resources (no double close), and prompt.
	again := make(chan struct{})
	go func() {
		defer close(again)
		stopBotLayer(mgr)
		_ = core.StopBroadcasts()
		_ = database.Close()
	}()
	select {
	case <-again:
	case <-time.After(p16StepTimeout):
		return fmt.Sprintf("for %v: repeating the rollback did not complete within %s; every step of it must be idempotent (req 13.10)", s, p16StepTimeout)
	}
	return ""
}

// p16CheckConstruction judges what construction produced, before anything is
// registered or started (requirements 9.1, 11.3, 1.13).
//
// One runtime per App in ascending App_ID order; no Sender, Uploader or Bot
// instance shared by two App_IDs; every App's endpoints decided by its OWN
// platform; and the runtime's Sender is that App's own Bot's Sender, not a
// neighbour's.
//
// The SDK client and EventDispatcher instances a Bot builds are unexported, so
// their pairwise distinctness is asserted in-package by
// internal/lark/manager_test.go (task 15.16); what is visible from here is the
// per-App identity of everything the App_Registry receives.
func p16CheckConstruction(s p16Sample, mgr *lark.Manager, runtimes []*appio.AppRuntime) string {
	if len(runtimes) != len(s.AppIDs) {
		return fmt.Sprintf("for %v: Runtimes returned %d runtime(s), want one per App (%d)", s, len(runtimes), len(s.AppIDs))
	}

	senders := make(map[uintptr]string, len(runtimes))
	uploaders := make(map[uintptr]string, len(runtimes))
	bots := make(map[*lark.Bot]string, len(runtimes))

	for i, rt := range runtimes {
		appID := s.AppIDs[i]
		if rt.App.ID != appID {
			return fmt.Sprintf("for %v: runtime #%d belongs to app %q, want %q (runtimes come in ascending App_ID order)", s, i, rt.App.ID, appID)
		}
		if rt.App.Platform != s.Platforms[i] {
			return fmt.Sprintf("for %v: app %q carries platform %q, want its own %q", s, appID, rt.App.Platform, s.Platforms[i])
		}
		want := p16Endpoint(s.Platforms[i])
		if got := rt.App.APIBaseURL(); got != want {
			return fmt.Sprintf("for %v: app %q addresses API base %q, want %q — the endpoint follows that App's OWN platform (req 1.13)", s, appID, got, want)
		}
		if got := rt.App.WSDomain(); got != want {
			return fmt.Sprintf("for %v: app %q addresses WebSocket domain %q, want %q — the endpoint follows that App's OWN platform (req 1.13)", s, appID, got, want)
		}

		if rt.Sender == nil {
			return fmt.Sprintf("for %v: app %q has no Sender; a registered runtime is always deliverable", s, appID)
		}
		if owner, dup := senders[p16Instance(rt.Sender)]; dup {
			return fmt.Sprintf("for %v: apps %q and %q share ONE Sender instance; no component may be reused across App_IDs (req 9.1)", s, owner, appID)
		}
		senders[p16Instance(rt.Sender)] = appID

		if (rt.Uploader != nil) != s.Upload[i] {
			return fmt.Sprintf("for %v: app %q has Uploader != nil = %t, want %t (an App without an upload endpoint gets a genuinely nil Uploader, req 11.3)",
				s, appID, rt.Uploader != nil, s.Upload[i])
		}
		if rt.Uploader != nil {
			if owner, dup := uploaders[p16Instance(rt.Uploader)]; dup {
				return fmt.Sprintf("for %v: apps %q and %q share ONE Uploader instance; each App uploads through its own endpoint and token (reqs 11.1, 11.2)", s, owner, appID)
			}
			uploaders[p16Instance(rt.Uploader)] = appID
		}

		b, ok := mgr.Bot(appID)
		if !ok {
			return fmt.Sprintf("for %v: the Manager has no Bot for app %q", s, appID)
		}
		if b.AppID() != appID {
			return fmt.Sprintf("for %v: the Bot looked up by %q reports app_id %q", s, appID, b.AppID())
		}
		if owner, dup := bots[b]; dup {
			return fmt.Sprintf("for %v: apps %q and %q share ONE Bot instance (req 9.1)", s, owner, appID)
		}
		bots[b] = appID
		if b.Sender() != rt.Sender {
			return fmt.Sprintf("for %v: the runtime registered for app %q does not carry that App's own Bot's Sender (req 9.1)", s, appID)
		}
	}
	return ""
}

// p16CheckStopCalls compares the Manager's per-App StopReceiving call counts
// (lark.Manager.StopReceivingCalls, the counting seam of remediation
// requirements 2.2 / 2.33) with want for EVERY configured App, and returns a
// falsification message when they differ. The map must hold exactly the
// sample's App_IDs: a missing App would be one the rollback cannot see, an
// extra one an App that was never configured.
//
// It counts calls, not effects: StopReceiving is idempotent, so a second
// responsible party stopping the same App changes nothing about that App yet
// shows up here as 2 — which is what makes "exactly once" observable from
// outside internal/lark at all.
func p16CheckStopCalls(s p16Sample, mgr *lark.Manager, want int, when string) string {
	wantCalls := make(map[string]int, len(s.AppIDs))
	for _, appID := range s.AppIDs {
		wantCalls[appID] = want
	}
	if got := mgr.StopReceivingCalls(); !reflect.DeepEqual(got, wantCalls) {
		return fmt.Sprintf("for %v: StopReceivingCalls() = %v %s, want %v: every constructed App is stopped by exactly one responsible party, the failing one included (remediation req 2.33)",
			s, got, when, wantCalls)
	}
	return ""
}

// p16Recorder records the rollback steps as they complete. The rollback runs in
// its own goroutine while the assertions read the marks, so the mutex is what
// keeps the partial-order check race-free under -race.
type p16Recorder struct {
	mu    sync.Mutex
	steps []string
}

// mark records that a step has completed.
func (r *p16Recorder) mark(step string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = append(r.steps, step)
}

// snapshot returns a copy of the steps recorded so far.
func (r *p16Recorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.steps))
	copy(out, r.steps)
	return out
}

// p16Reached reports whether steps contains step.
func p16Reached(steps []string, step string) bool {
	for _, s := range steps {
		if s == step {
			return true
		}
	}
	return false
}

// p16AwaitBotLayerStopped polls the rollback's recorded steps until the Bot
// layer has stopped, for at most p16StepTimeout (design.md §5 F-141). The
// broadcast worker stays parked throughout, so the rollback must not complete in
// the meantime; done closing is reported as exactly that. late reports whether
// the step was still missing at the first look, i.e. whether the Bot layer
// needed longer than the grace that preceded the call.
func p16AwaitBotLayerStopped(s p16Sample, rec *p16Recorder, done <-chan struct{}) (late bool, msg string) {
	bound := time.NewTimer(p16StepTimeout)
	defer bound.Stop()
	tick := time.NewTicker(p16PollInterval)
	defer tick.Stop()
	for {
		if p16Reached(rec.snapshot(), p16StepBotLayerStopped) {
			return late, ""
		}
		late = true
		select {
		case <-done:
			return late, p16CompletedWhileParked(s)
		case <-bound.C:
			return late, fmt.Sprintf("for %v: the Bot layer had not finished stopping within %s although only a BROADCAST was in flight; stopping every App and draining its events must never wait for broadcast work (req 9.9); recorded steps: %v",
				s, p16StepTimeout, rec.snapshot())
		case <-tick.C:
		}
	}
}

// p16CompletedWhileParked is the falsification for a rollback that got all the
// way through while a broadcast worker was still parked mid-send.
func p16CompletedWhileParked(s p16Sample) string {
	return fmt.Sprintf("for %v: the rollback completed while a broadcast worker was still mid-send; the database must be closed only after the workers drain (reqs 9.9, 13.10)", s)
}

// p16SameSteps reports whether two step sequences are identical.
func p16SameSteps(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// p16Sender is a Sender whose SendText signals it has been entered (once) and
// then blocks until released, so a broadcast worker can be parked mid-send for
// the whole rollback and the release order can be driven with channels instead of
// sleeps. release is idempotent, which lets every exit path defer it.
type p16Sender struct {
	enteredOnce sync.Once
	entered     chan struct{}
	releaseOnce sync.Once
	released    chan struct{}
}

// p16NewSender returns a parked-send Sender.
func p16NewSender() *p16Sender {
	return &p16Sender{entered: make(chan struct{}), released: make(chan struct{})}
}

func (s *p16Sender) SendText(_ context.Context, _, _ string) error {
	s.enteredOnce.Do(func() { close(s.entered) })
	<-s.released
	return nil
}

func (s *p16Sender) SendCard(context.Context, string, string) error         { return nil }
func (s *p16Sender) SendFile(context.Context, string, string, []byte) error { return nil }

// release unblocks every parked send. It is safe to call more than once.
func (s *p16Sender) release() {
	s.releaseOnce.Do(func() { close(s.released) })
}

// p16Instance returns a comparable identity for one component instance, so two
// App_IDs sharing an instance is detectable without assuming a concrete type.
// Every component compared here (Sender, Uploader) is a pointer; a value type
// would report 0 and is reported as such by the caller's duplicate check.
func p16Instance(v any) uintptr {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Map, reflect.Chan, reflect.Func, reflect.Slice:
		return rv.Pointer()
	default:
		return 0
	}
}

// p16Endpoint is the open-platform base URL a platform implies, read from the SDK
// constants so it stays in lockstep with them.
func p16Endpoint(platform string) string {
	if platform == config.PlatformLark {
		return larksdk.LarkBaseUrl
	}
	return larksdk.FeishuBaseUrl
}

// p16WriteConfig writes a valid multi-App config.json into dir — one App per
// generated entry, each with its own platform and its own optional upload
// endpoint — and loads it. dir doubles as data_dir, so db.New writes mail.db next
// to the configuration and the whole sample disappears with the temp dir.
//
// mailin points at the occupied port so the SMTP arm's bind fails for the real
// reason. Per-App values are derived from the App's INDEX rather than its id: a
// valid App_ID may contain '_', which a mail domain may not, and (platform,
// Lark_App_ID) pairs have to stay distinct (requirement 13.8).
func p16WriteConfig(t *testing.T, dir string, s p16Sample, port int) *config.Config {
	t.Helper()

	apps := make([]string, 0, len(s.AppIDs))
	for i, appID := range s.AppIDs {
		upload := ""
		if s.Upload[i] {
			upload = fmt.Sprintf(`,
	      "upload_url": "https://u%d.example.com",
	      "upload_token": "upload-token-%d"`, i, i)
		}
		apps = append(apps, fmt.Sprintf(`{
	      "id": %s,
	      "platform": %q,
	      "mail_domain": "m%d.example.com",
	      "app_id": "lark-app-%d",
	      "app_secret": "secret-%d"%s
	    }`, strconv.Quote(appID), s.Platforms[i], i, i, i, upload))
	}

	body := `{
	  "default_lang": "en",
	  "data_dir": ` + strconv.Quote(filepath.ToSlash(dir)) + `,
	  "mail_domain": "greet.example.com",
	  "mailin": {"host": "127.0.0.1", "port": ` + strconv.Itoa(port) + `},
	  "apps": [` + strings.Join(apps, ",") + `]
	}`

	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load for %v: %v", s, err)
	}
	return cfg
}
