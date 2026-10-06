package testutil

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The log helpers are themselves the judge of Property 20 and Property 21, so
// they get their own table-driven self-test: a parser that silently mis-splits a
// field, or a level classifier that mistakes prose for a marker, would make
// those properties pass while the production code is wrong.

func TestParseLogFields(t *testing.T) {
	cases := []struct {
		name string
		line string
		want map[string]string
	}{
		{
			name: "app tag with name",
			line: "io: app=team-a app_name=Alpha open_id=ou_1 domain=a.example.com",
			want: map[string]string{
				"app":      "team-a",
				"app_name": "Alpha",
				"open_id":  "ou_1",
				"domain":   "a.example.com",
			},
		},
		{
			name: "name omitted leaves the key absent, not empty",
			line: "io: app=a open_id=ou_1",
			want: map[string]string{"app": "a", "open_id": "ou_1"},
		},
		{
			name: "split happens at the first equals sign only",
			line: "reject=lark_app_id_mismatch note=a=b=c",
			want: map[string]string{"reject": "lark_app_id_mismatch", "note": "a=b=c"},
		},
		{
			name: "quoted value keeps its spaces",
			line: `app=a app_name="Team A" broadcast_status=done`,
			want: map[string]string{"app": "a", "app_name": "Team A", "broadcast_status": "done"},
		},
		{
			name: "prose and non-identifier keys contribute nothing",
			line: "db: WARNING: SQLite journal_mode is delete; see https://h/?a=b app=a",
			want: map[string]string{"app": "a"},
		},
		{
			name: "token without a key is skipped",
			line: "=orphan app=a",
			want: map[string]string{"app": "a"},
		},
		{
			name: "empty value is a present key",
			line: "app=a app_name=",
			want: map[string]string{"app": "a", "app_name": ""},
		},
		{
			name: "only the first line is parsed",
			line: "app=a panic\nappended app=b",
			want: map[string]string{"app": "a"},
		},
		{
			name: "duplicate key keeps the first occurrence",
			line: "app=a app=b",
			want: map[string]string{"app": "a"},
		},
		{
			name: "no fields at all",
			line: "lark: websocket reconnecting",
			want: map[string]string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseLogFields(tc.line)
			if len(got) != len(tc.want) {
				t.Fatalf("ParseLogFields(%q) = %v, want %v", tc.line, got, tc.want)
			}
			for key, want := range tc.want {
				value, ok := got[key]
				if !ok {
					t.Errorf("key %q missing from %v", key, got)
					continue
				}
				if value != want {
					t.Errorf("key %q = %q, want %q", key, value, want)
				}
			}
		})
	}
}

// Property 21 criterion (a) is "exactly one app key per line", which only the
// multi-valued parse can prove.
func TestParseLogFieldsMultiKeepsEveryOccurrence(t *testing.T) {
	got := ParseLogFieldsMulti("app=a domain=x.test app=ab")
	if len(got["app"]) != 2 || got["app"][0] != "a" || got["app"][1] != "ab" {
		t.Errorf(`app values = %q, want ["a" "ab"]`, got["app"])
	}
	if len(got["domain"]) != 1 || got["domain"][0] != "x.test" {
		t.Errorf(`domain values = %q, want ["x.test"]`, got["domain"])
	}
}

// Requirement 15.26: a one-byte App_ID occurs as a substring of the domain, of
// the prose and of the other App_ID on the very same line. Equality on the
// parsed value is the only judgement that survives that.
func TestParseLogFieldsSeparatesPrefixAppIDs(t *testing.T) {
	line := "io: app=a app_name=ab domain=a.ab.example.com open_id=ou_a"
	fields := ParseLogFields(line)
	if fields["app"] != "a" {
		t.Errorf("app = %q, want %q", fields["app"], "a")
	}
	if fields["app_name"] != "ab" {
		t.Errorf("app_name = %q, want %q", fields["app_name"], "ab")
	}
	if strings.Contains(line, "app=ab") {
		t.Fatal("fixture no longer exercises the prefix-collision case")
	}
}

// ParseLogFieldsStrict is the judge of "every field of every line is
// parseable": each of its three anomaly classes stands for a silent failure of
// ParseLogFields — a dropped field, a value one byte too wide, a second
// occurrence nobody sees. The table below pins each class to a real production
// shape so the helper cannot start reporting them by accident either.
func TestParseLogFieldsStrict(t *testing.T) {
	cases := []struct {
		name  string
		line  string
		kinds []LogFieldAnomalyKind
		keys  []string
	}{
		{
			name: "a fully parseable line reports nothing",
			line: "io: app=team-a app_name=Alpha open_id=ou_1 domain=a.example.com",
		},
		{
			name:  "a colon glued to a value is reported",
			line:  "lark: ERROR broadcast refused request_id=bc-1: app_id=team-a has no sender",
			kinds: []LogFieldAnomalyKind{LogAnomalyGluedValue},
			keys:  []string{"request_id"},
		},
		{
			name:  "a closing paren whose opener is in another token is reported",
			line:  "lark: ERROR app=team-a broadcast refused (no sender: registered=false)",
			kinds: []LogFieldAnomalyKind{LogAnomalyGluedValue},
			keys:  []string{"registered"},
		},
		{
			name:  "a comma glued to a value is reported",
			line:  "lark: WARNING app=a sent=3 failed=2 total=1, reporting total=5",
			kinds: []LogFieldAnomalyKind{LogAnomalyGluedValue, LogAnomalyDuplicateKey},
			keys:  []string{"total", "total"},
		},
		{
			name:  "a key wrapped in punctuation is reported, not silently dropped",
			line:  `lark: app=a recovered panic in event handler (dedup_key="k"): boom`,
			kinds: []LogFieldAnomalyKind{LogAnomalyInvalidKey},
			keys:  []string{"(dedup_key"},
		},
		{
			name:  "a second app key is reported",
			line:  "io: app=team-a app_name=ops app=team-b",
			kinds: []LogFieldAnomalyKind{LogAnomalyDuplicateKey},
			keys:  []string{"app"},
		},
		{
			name: "a quoted value may end with anything",
			line: `io: app=a app_name="Team A:" stack="frame one) frame two."`,
		},
		{
			name: "closing punctuation whose opener is inside the value is data",
			line: "io: app=a app_secret=[redacted] domains=[a.test,b.test] note=(1+2)",
		},
		{
			name: "an empty value is a present key, not an anomaly",
			line: "io: app=a app_name=",
		},
		{
			name: "message words without an equals sign report nothing",
			line: "lark: websocket reconnecting app=a",
		},
		{
			name:  "a keyless token is an invalid key",
			line:  "=orphan app=a",
			kinds: []LogFieldAnomalyKind{LogAnomalyInvalidKey},
			keys:  []string{""},
		},
		{
			name:  "prose carrying a URL reports the bogus key it would drop",
			line:  "db: WARNING: SQLite journal_mode is delete; see https://h/?a=b app=a",
			kinds: []LogFieldAnomalyKind{LogAnomalyInvalidKey},
			keys:  []string{"https://h/?a"},
		},
		{
			name: "only the first line is inspected",
			line: "app=a panic\nappended app=b glued=x:",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields, anomalies := ParseLogFieldsStrict(tc.line)

			// The map must be what ParseLogFields returns: the strict parse adds
			// a report, it does not change how a field is read.
			want := ParseLogFields(tc.line)
			if len(fields) != len(want) {
				t.Fatalf("ParseLogFieldsStrict(%q) fields = %v, want %v", tc.line, fields, want)
			}
			for key, value := range want {
				if fields[key] != value {
					t.Errorf("field %q = %q, want %q", key, fields[key], value)
				}
			}

			if len(anomalies) != len(tc.kinds) {
				t.Fatalf("ParseLogFieldsStrict(%q) reported %d anomal(ies) %v, want %d %v",
					tc.line, len(anomalies), anomalies, len(tc.kinds), tc.kinds)
			}
			for i, anomaly := range anomalies {
				if anomaly.Kind != tc.kinds[i] {
					t.Errorf("anomaly #%d is %q, want %q: %s", i, anomaly.Kind, tc.kinds[i], anomaly)
				}
				if anomaly.Key != tc.keys[i] {
					t.Errorf("anomaly #%d names key %q, want %q", i, anomaly.Key, tc.keys[i])
				}
				if anomaly.Token == "" || !strings.Contains(tc.line, anomaly.Token) {
					t.Errorf("anomaly #%d token %q is not a token of the line", i, anomaly.Token)
				}
				if anomaly.Offset < 0 || anomaly.Offset+len(anomaly.Token) > len(tc.line) ||
					tc.line[anomaly.Offset:anomaly.Offset+len(anomaly.Token)] != anomaly.Token {
					t.Errorf("anomaly #%d offset %d does not locate token %q in the line",
						i, anomaly.Offset, anomaly.Token)
				}
				if anomaly.Detail == "" {
					t.Errorf("anomaly #%d carries no detail: %+v", i, anomaly)
				}
			}
		})
	}
}

// The anomalies come back leftmost first, so a failure message points at the
// first thing a reader of the line would get wrong.
func TestParseLogFieldsStrictReportsAnomaliesInOrderOfAppearance(t *testing.T) {
	line := `io: app=a (dedup_key="k") request_id=bc-1: app=b`
	_, anomalies := ParseLogFieldsStrict(line)

	wantKinds := []LogFieldAnomalyKind{LogAnomalyInvalidKey, LogAnomalyGluedValue, LogAnomalyDuplicateKey}
	if len(anomalies) != len(wantKinds) {
		t.Fatalf("reported %d anomal(ies) %v, want %d", len(anomalies), anomalies, len(wantKinds))
	}
	for i, anomaly := range anomalies {
		if anomaly.Kind != wantKinds[i] {
			t.Errorf("anomaly #%d is %q, want %q", i, anomaly.Kind, wantKinds[i])
		}
		if i > 0 && anomaly.Offset <= anomalies[i-1].Offset {
			t.Errorf("anomaly #%d is at offset %d, which does not follow #%d at %d",
				i, anomaly.Offset, i-1, anomalies[i-1].Offset)
		}
		if text := anomaly.String(); !strings.Contains(text, strconv.Quote(anomaly.Token)) ||
			!strings.Contains(text, anomaly.Detail) {
			t.Errorf("anomaly #%d renders as %q, which hides its token or detail", i, text)
		}
	}
}

// The existing call sites of ParseLogFields / ParseLogFieldsMulti must not
// notice that the scanner was refactored: the three parses read the same fields
// out of the same tokens.
func TestParseLogFieldsAgreeWithTheStrictParse(t *testing.T) {
	lines := []string{
		"io: app=team-a app_name=Alpha open_id=ou_1 domain=a.example.com",
		`app=a app_name="Team A" broadcast_status=done`,
		"reject=lark_app_id_mismatch note=a=b=c",
		"db: WARNING: SQLite journal_mode is delete; see https://h/?a=b app=a",
		"=orphan app=a app=b app_name=",
		"lark: ERROR broadcast refused request_id=bc-1: app_id=a has no sender (registered=false)",
		"app=a panic\nappended app=b",
		"lark: websocket reconnecting",
	}
	for _, line := range lines {
		strict, _ := ParseLogFieldsStrict(line)
		plain := ParseLogFields(line)
		multi := ParseLogFieldsMulti(line)

		if len(plain) != len(strict) || len(multi) != len(strict) {
			t.Errorf("line %q: plain %v, multi %v and strict %v cover different keys",
				line, plain, multi, strict)
			continue
		}
		for key, value := range strict {
			if plain[key] != value {
				t.Errorf("line %q: ParseLogFields[%q] = %q, strict = %q", line, key, plain[key], value)
			}
			if got := multi[key]; len(got) == 0 || got[0] != value {
				t.Errorf("line %q: ParseLogFieldsMulti[%q] = %q, want %q first", line, key, got, value)
			}
		}
	}
}

func TestLogLineLevel(t *testing.T) {
	cases := []struct {
		line string
		want LogLevel
	}{
		{line: "io: app=a delivered", want: LogLevelInfo},
		{line: "db: WARNING: SQLite journal_mode is \"delete\"", want: LogLevelWarning},
		{line: "io: WARN app=a domain=x reason=app_not_configured", want: LogLevelWarning},
		{line: "io: ERROR app=a open_id=ou_1: no sender registered", want: LogLevelError},
		{line: "ERROR migration rolled back: cause=row_count_mismatch", want: LogLevelError},
		{line: "[ERROR] app=a", want: LogLevelError},
		{line: "io: app=a send failed: connection error", want: LogLevelInfo},
		{line: "io: app=a reason=upload_error", want: LogLevelInfo},
		{line: "db: WARNING: ERROR follows on the same line", want: LogLevelError},
		{line: "io: app=a recovered panic\nERROR inside the stack trace", want: LogLevelInfo},
	}
	for _, tc := range cases {
		if got := LogLineLevel(tc.line); got != tc.want {
			t.Errorf("LogLineLevel(%q) = %s, want %s", tc.line, got, tc.want)
		}
	}
}

func TestCaptureLogsCollectsAndClassifies(t *testing.T) {
	buffer := CaptureLogs(t)

	log.Printf("io: app=a delivered")
	log.Printf("io: WARN app=a domain=x.test reason=app_not_configured")
	log.Printf("io: ERROR app=b open_id=ou_1: no sender registered")

	if got := len(buffer.Entries()); got != 3 {
		t.Fatalf("captured %d entries, want 3", got)
	}
	if got := len(buffer.Infos()); got != 1 {
		t.Errorf("info entries = %d, want 1: %q", got, buffer.Infos())
	}
	if got := buffer.Warnings(); len(got) != 1 || ParseLogFields(got[0])["app"] != "a" {
		t.Errorf("warning entries = %q, want one for app=a", got)
	}
	if got := buffer.Errors(); len(got) != 1 || ParseLogFields(got[0])["app"] != "b" {
		t.Errorf("error entries = %q, want one for app=b", got)
	}
	if got := buffer.Output(); !strings.HasSuffix(got, "\n") || strings.Count(got, "\n") != 3 {
		t.Errorf("Output() = %q, want three newline-terminated entries", got)
	}

	buffer.Reset()
	if got := len(buffer.Entries()); got != 0 {
		t.Errorf("after Reset: %d entries, want 0", got)
	}
}

// A recovered panic logs its stack in one entry: entry boundaries must survive
// so a level filter counts one warning, while Lines() still yields every line
// for per-line field parsing.
func TestCaptureLogsKeepsEntryBoundariesForMultiLineEntries(t *testing.T) {
	buffer := CaptureLogs(t)

	log.Printf("lark: WARN app=a recovered panic\nstack frame one\nstack frame two")

	if got := len(buffer.Entries()); got != 1 {
		t.Fatalf("entries = %d, want 1", got)
	}
	if got := len(buffer.Warnings()); got != 1 {
		t.Errorf("warning entries = %d, want 1", got)
	}
	if got := len(buffer.Lines()); got != 3 {
		t.Errorf("lines = %d, want 3: %q", got, buffer.Lines())
	}
}

func TestCaptureLogsRestoresTheGlobalLoggerOnCleanup(t *testing.T) {
	writer, flags, prefix := log.Writer(), log.Flags(), log.Prefix()

	t.Run("captured", func(t *testing.T) {
		CaptureLogs(t)
		if log.Flags() != 0 {
			t.Errorf("flags = %d during capture, want 0 so lines carry no timestamp", log.Flags())
		}
	})

	if log.Writer() != writer || log.Flags() != flags || log.Prefix() != prefix {
		t.Error("cleanup did not restore the previous writer, flags and prefix")
	}
}

// Production code logs from broadcast workers, the checkpoint ticker and SMTP
// sessions, so the buffer is written and read concurrently.
func TestLogBufferIsGoroutineSafe(t *testing.T) {
	buffer := CaptureLogs(t)

	const writers, perWriter = 8, 50
	done := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				log.Printf("io: app=w%d seq=%d", w, i)
			}
		}(w)
	}
	go func() { // a reader racing the writers
		for {
			select {
			case <-done:
				return
			default:
				buffer.Lines()
			}
		}
	}()
	wg.Wait()
	close(done)

	if got := len(buffer.Entries()); got != writers*perWriter {
		t.Errorf("captured %d entries, want %d", got, writers*perWriter)
	}
}

func TestFindSecretWindow(t *testing.T) {
	const secret = "Kx7#Qp2$Lm9!Zt4%Rb6&Wd8@Nc1^Vf3*Hg5" // 35 bytes, like GenSecret

	if hits := logFindSecretWindows("io: app=a upload failed: 401 unauthorized", secret); len(hits) != 0 {
		t.Errorf("clean output reported %d leak(s): %+v", len(hits), hits)
	}

	// A truncated fragment must leak as loudly as the full value (requirement
	// 14.4 forbids any run of 8 or more characters).
	fragment := secret[5 : 5+SecretWindowLen]
	hits := logFindSecretWindows("io: app=a token="+fragment+" failed", secret)
	if len(hits) != 1 {
		t.Fatalf("the %d-byte fragment %q produced %d hit(s), want exactly 1: %+v",
			SecretWindowLen, fragment, len(hits), hits)
	}
	if hits[0].window != fragment || hits[0].secretStart != 5 || hits[0].secretEnd != 5+SecretWindowLen {
		t.Errorf("hit = %+v, want window %q at credential offsets [5,%d)",
			hits[0], fragment, 5+SecretWindowLen)
	}

	// One byte short of the window is below the threshold and must not fire.
	if hits := logFindSecretWindows("io: app=a token="+secret[:SecretWindowLen-1], secret); len(hits) != 0 {
		t.Errorf("a %d-byte fragment was reported as a leak: %+v", SecretWindowLen-1, hits)
	}

	// Every hit is enumerated, not just the leftmost one (requirement 2.24): two
	// different stretches of the credential on two lines are two hits, ordered by
	// their offset in the surface, and the verbatim run on the third line is one
	// hit covering the whole credential rather than 28 overlapping windows.
	first, second := secret[:SecretWindowLen], secret[12:12+SecretWindowLen+4]
	output := "io: app=a token=" + first + " failed\n" +
		"io: app=b token=" + second + " failed\n" +
		"io: app=c token=" + secret + " failed\n"
	hits = logFindSecretWindows(output, secret)
	if len(hits) != 3 {
		t.Fatalf("the three leaks produced %d hit(s), want 3: %+v", len(hits), hits)
	}
	want := []logSecretHit{
		{window: first, secretStart: 0, secretEnd: len(first), outputOffset: 16, windows: 1},
		{window: second, secretStart: 12, secretEnd: 12 + len(second), outputOffset: 16 + len(first) + 24,
			windows: len(second) - SecretWindowLen + 1},
		{window: secret, secretStart: 0, secretEnd: len(secret),
			outputOffset: 16 + len(first) + 24 + len(second) + 24, windows: len(secret) - SecretWindowLen + 1},
	}
	for i, got := range hits {
		if got != want[i] {
			t.Errorf("hit %d/%d = %+v, want %+v", i+1, len(hits), got, want[i])
		}
	}
}

func TestAssertNoSecretSubstringPassesOnCleanOutputAndUnsetSecrets(t *testing.T) {
	output := "app=a lark_app_id=cli_1 admin_configured=true upload_configured=false\n" +
		"app=a app_secret=[redacted] upload_token=[redacted]\n"
	// Empty and whitespace-only credentials stand for "not configured": they must
	// be skipped, since every output contains the empty string.
	AssertNoSecretSubstring(t, output, "Kx7#Qp2$Lm9!Zt4%Rb6&Wd8@Nc1^Vf3*Hg5", "", "   ")

	// Requirement 3.25 at the exported layer, for both judges: every leak-free
	// sample below reaches the leakRecorder with zero failures of any kind. The
	// samples sit as close to the threshold as a leak-free text can: every 7-byte
	// fragment of the credential (one byte short of a window, 29 of them for 35
	// bytes), the mask in place of each credential field, a 4-byte part of a
	// 5-byte credential (searched whole, requirement 14.4), and blank credentials
	// over texts full of the blanks they consist of.
	const secret = "Kx7#Qp2$Lm9!Zt4%Rb6&Wd8@Nc1^Vf3*Hg5"
	const short = "Qp#Qp" // shorter than a window, so it is searched whole
	var fragments []string
	for i := 0; i+SecretWindowLen-1 <= len(secret); i++ {
		fragments = append(fragments, secret[i:i+SecretWindowLen-1])
	}
	if len(fragments) != len(secret)-SecretWindowLen+2 {
		t.Fatalf("fixture: %d sub-window fragments, want %d", len(fragments), len(secret)-SecretWindowLen+2)
	}
	fragmentsJSON, err := json.Marshal(map[string]any{"app": "a", "fragments": fragments})
	if err != nil {
		t.Fatalf("fixture: marshalling the fragments failed: %v", err)
	}
	samples := []struct{ name, output string }{
		{"clean log line", "io: app=a upload failed: 401 unauthorized\n"},
		{"empty output", ""},
		{"masked credentials on a log line", "io: app=a app_secret=[redacted] verification_token=[redacted] " +
			"encrypt_key=[redacted] upload_token=[redacted]\n"},
		{"masked credentials in a JSON document", `{"app_secret":"[redacted]","encrypt_key":"[redacted]",` +
			`"upload_token":"[redacted]","verification_token":"[redacted]"}`},
		{"masked credential in a JSON payload embedded in a log line",
			`card app=a payload={"app_secret":"[redacted]"} delivered=true` + "\n"},
		{"every 7-byte fragment of the credential on one line", "io: app=a frag " + strings.Join(fragments, " ") + "\n"},
		{"every 7-byte fragment of the credential in a JSON array", string(fragmentsJSON)},
		{"a 4-byte part of the 5-byte credential", "io: app=a hint=Qp#Q tail=p#Qp\n"},
		{"blanks everywhere", " \t\n  \t \n"},
	}
	judges := []struct {
		name  string
		judge func(testing.TB, string, ...string)
	}{
		{"AssertNoSecretSubstring", AssertNoSecretSubstring},
		{"AssertNoSecretSubstringJSON", AssertNoSecretSubstringJSON},
	}
	for _, sample := range samples {
		for _, j := range judges {
			if reports := judgeReports(t, j.judge, sample.output, secret, "", " ", "\t\n", short); len(reports) != 0 {
				t.Errorf("%s judged the leak-free sample %q (%s) a failure: %q", j.name, sample.output, sample.name, reports)
			}
		}
	}

	// The control that keeps the loop above from passing vacuously: one byte more
	// — the credential's first full window — is a leak for both judges, so the
	// recorder does capture what they report.
	for _, j := range judges {
		if reports := judgeReports(t, j.judge, "io: app=a frag "+secret[:SecretWindowLen]+"\n", secret); len(reports) != 1 {
			t.Errorf("%s reported %d failure(s) for a leaked %d-byte window, want 1: %q",
				j.name, len(reports), SecretWindowLen, reports)
		}
	}
}

// leakRecorder is a testing.TB stand-in for the exported credential-leak
// assertions: every failure they report is recorded instead of failing the test
// running them, so a self-check can pin that a judge reported a leak — or, for
// the F-067 false negative, that it did not — and exactly what it said.
//
// Error / Errorf are the channel the judges are specified to use (one Errorf per
// leaking credential sample). The other four failure methods are recorded apart
// from them, so a judge that switched channels cannot slip past a count of
// Errorf calls. Everything else goes to the embedded TB.
type leakRecorder struct {
	testing.TB
	errors []string // one entry per Error / Errorf call, formatted
	others []string // Fatal / Fatalf / Fail / FailNow: channels the judges must not use
}

func (r *leakRecorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *leakRecorder) Error(args ...any) { r.errors = append(r.errors, fmt.Sprint(args...)) }

func (r *leakRecorder) Fatalf(format string, args ...any) {
	r.others = append(r.others, "Fatalf: "+fmt.Sprintf(format, args...))
}

func (r *leakRecorder) Fatal(args ...any) { r.others = append(r.others, "Fatal: "+fmt.Sprint(args...)) }

func (r *leakRecorder) Fail() { r.others = append(r.others, "Fail") }

func (r *leakRecorder) FailNow() { r.others = append(r.others, "FailNow") }

// judgeReports runs judge over output through a leakRecorder and returns the
// Errorf reports it made, in order. A failure through any other channel fails t:
// the contract is one Errorf per leaking sample and nothing else.
func judgeReports(t *testing.T, judge func(testing.TB, string, ...string), output string, secrets ...string) []string {
	t.Helper()
	rec := &leakRecorder{TB: t}
	judge(rec, output, secrets...)
	if len(rec.others) != 0 {
		t.Errorf("the judge failed through a channel other than Error/Errorf: %q", rec.others)
	}
	return rec.errors
}

// The surface labels a report names, verbatim: they are part of the report
// contract (requirement 2.24's "所属目标输出类别"), so they are written out here
// rather than read back from the implementation.
const (
	surfaceOutput      = "the output"
	surfaceRawJSON     = "the raw JSON document"
	surfaceDecodedJSON = "the strings decoded out of the JSON document"
)

// wantLeakHit is one hit line an exported judge is expected to report, with
// every number written out by hand in the test that uses it.
type wantLeakHit struct {
	run        string // the leaked run, verbatim
	start, end int    // its offsets in the credential, end exclusive
	surface    string // the label of the surface that carried it
	offset     int    // where the run starts in that surface
}

// checkLeakReport compares one Errorf report with the expected header and hit
// lines. The header and every hit line are compared byte for byte up to the
// snippet; the snippet — the quoted neighbourhood — must unquote to a stretch of
// the named surface that contains the run. surfaces maps each label to the text
// it names, written out by the caller rather than recomputed.
func checkLeakReport(t *testing.T, report, wantHeader string, want []wantLeakHit, surfaces map[string]string) {
	t.Helper()
	// Fixture guard: the hand-computed offsets must locate the runs, so a slip in
	// the arithmetic fails here and not as a mysterious report mismatch.
	for i, hit := range want {
		text, ok := surfaces[hit.surface]
		if !ok || hit.offset < 0 || hit.offset+len(hit.run) > len(text) || text[hit.offset:hit.offset+len(hit.run)] != hit.run {
			t.Fatalf("fixture: expected hit %d does not locate %q at offset %d of %s", i+1, hit.run, hit.offset, hit.surface)
		}
	}

	lines := strings.Split(report, "\n")
	if lines[0] != wantHeader {
		t.Errorf("report header = %q\nwant            %q", lines[0], wantHeader)
	}
	if len(lines) != 1+len(want) {
		t.Fatalf("report carries %d hit line(s), want %d:\n%s", len(lines)-1, len(want), report)
	}
	for i, hit := range want {
		prefix := fmt.Sprintf("  hit %d/%d: the %d-byte run %s at credential offsets [%d,%d) appears in %s at offset %d, in ",
			i+1, len(want), len(hit.run), strconv.Quote(hit.run), hit.start, hit.end, hit.surface, hit.offset)
		line := lines[1+i]
		if !strings.HasPrefix(line, prefix) {
			t.Errorf("hit line %d = %q\nwant prefix  %q", i+1, line, prefix)
			continue
		}
		snippet, err := strconv.Unquote(strings.TrimPrefix(line, prefix))
		if err != nil {
			t.Errorf("hit line %d: the snippet is not a quoted string: %q", i+1, line)
			continue
		}
		if !strings.Contains(surfaces[hit.surface], snippet) || !strings.Contains(snippet, hit.run) {
			t.Errorf("hit line %d: snippet %q is not a neighbourhood of the run %q in %s", i+1, snippet, hit.run, hit.surface)
		}
	}
}

// F-067 at the exported layer. Each credential below carries one of the three
// bytes encoding/json escapes ('<', '>', '&') at offsets 7, 15, 23 and 31, so
// every one of its 28 8-byte windows (starts 0..27) contains that byte: window i
// spans [i, i+8), and starts 0..7 hold offset 7, 8..15 hold 15, 16..23 hold 23,
// 24..27 hold 31. The byte never reaches the marshalled document — it is written
// as a six-byte \u escape — so not one window of the credential occurs in the raw
// bytes although the value leaked in full. That is the false negative:
// AssertNoSecretSubstring over the document reports nothing, while
// AssertNoSecretSubstringJSON reports the leak on its decoded surface and on that
// surface only.
func TestAssertNoSecretSubstringJSONCatchesTheEscapedLeakThePlainJudgeMisses(t *testing.T) {
	// The shape of a card or an App snapshot: the credential is a struct field.
	type document struct {
		AppID     string `json:"app_id"`
		AppSecret string `json:"app_secret"`
	}
	cases := []struct {
		name    string
		escaped byte
		escape  string
		secret  string
	}{
		{"less-than", '<', `\u003c`, "Kx7#Qp2<Lm9!Zt4<Rb6~Wd8<Nc1^Vf3<Hg5"},
		{"greater-than", '>', `\u003e`, "Kx7#Qp2>Lm9!Zt4>Rb6~Wd8>Nc1^Vf3>Hg5"},
		{"ampersand", '&', `\u0026`, "Kx7#Qp2&Lm9!Zt4&Rb6~Wd8&Nc1^Vf3&Hg5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secret := tc.secret
			// Fixture guards: the construction the miss depends on.
			for i := 0; i+SecretWindowLen <= len(secret); i++ {
				if strings.IndexByte(secret[i:i+SecretWindowLen], tc.escaped) < 0 {
					t.Fatalf("fixture: window [%d,%d) %q carries no %q, so the raw search could find it",
						i, i+SecretWindowLen, secret[i:i+SecretWindowLen], tc.escaped)
				}
			}
			quoted, err := json.Marshal(secret)
			if err != nil {
				t.Fatalf("fixture: %v", err)
			}
			if want := `"` + strings.ReplaceAll(secret, string(tc.escaped), tc.escape) + `"`; string(quoted) != want {
				t.Fatalf("fixture: encoding/json writes %s as %s, want only %q escaped: %s", secret, quoted, tc.escaped, want)
			}

			marshalled, err := json.Marshal(document{AppID: "team-a", AppSecret: secret})
			if err != nil {
				t.Fatalf("marshalling the leaking document failed: %v", err)
			}
			raw := string(marshalled)
			if strings.IndexByte(raw, tc.escaped) >= 0 || strings.Count(raw, tc.escape) != 4 {
				t.Fatalf("fixture: document %s should carry %s four times and no bare %q", raw, tc.escape, tc.escaped)
			}

			// Anti-vacuity: the plain judge is live — the same credential on a log
			// line is reported — so its silence below is the escaping, not a
			// recorder that captures nothing.
			if reports := judgeReports(t, AssertNoSecretSubstring, "io: app=team-a app_secret="+secret+"\n", secret); len(reports) != 1 {
				t.Fatalf("AssertNoSecretSubstring reported %d failure(s) for the credential on a log line, want 1: %q",
					len(reports), reports)
			}

			// The miss (F-067's counterexample): zero failures on the raw document.
			if reports := judgeReports(t, AssertNoSecretSubstring, raw, secret); len(reports) != 0 {
				t.Errorf("AssertNoSecretSubstring reported the escaped leak in %s, so this sample no longer "+
					"witnesses the false negative: %q", raw, reports)
			}

			// The hit: exactly one failure, naming the decoded surface only. Map keys
			// are decoded in sorted order, one string per line, so the surface is
			// "app_id\n" (7) + "team-a\n" (7) + "app_secret\n" (11) + secret + "\n":
			// the credential starts at offset 25, and the 61-byte surface is short
			// enough for the 48-byte snippet context to take all of it.
			reports := judgeReports(t, AssertNoSecretSubstringJSON, raw, secret)
			if len(reports) != 1 {
				t.Fatalf("AssertNoSecretSubstringJSON reported %d failure(s) for %s, want 1: %q", len(reports), raw, reports)
			}
			decoded := "app_id\nteam-a\napp_secret\n" + secret + "\n"
			want := "secret #0 (len 35) leaked: 1 hit(s), 28 window match(es), covering 28 of the credential's 28 8-byte window(s)" +
				"\n  hit 1/1: the 35-byte run " + strconv.Quote(secret) + " at credential offsets [0,35) appears in " +
				surfaceDecodedJSON + " at offset 25, in " + strconv.Quote(decoded)
			if reports[0] != want {
				t.Errorf("AssertNoSecretSubstringJSON report =\n%s\nwant\n%s", reports[0], want)
			}
		})
	}
}

// Requirement 2.24 at the exported layer: the report enumerates every hit, with
// its offsets in the credential and in the surface, and carries the hit count,
// the total window matches and the exposed-window count — one Errorf per
// leaking sample, in the contract design §2 "落地形态" fixes (maximal runs;
// ordered by surface, then offset in the surface, then offset in the
// credential). Every expected number is computed by hand in the comments.
func TestAssertNoSecretSubstringReportsEveryHit(t *testing.T) {
	t.Run("every hit of every sample, one failure per sample", func(t *testing.T) {
		// Two 35-byte credentials, 28 8-byte windows each (starts 0..27). Each
		// consists of 35 distinct bytes and the two share none, so every window
		// occurs once in its own credential and never in the other; neither holds
		// a byte of the delimiters " =:\n", so every leaked run ends exactly at
		// the delimiters around it and the counts below are exact.
		const s = "Kx7#Qp2$Lm9!Zt4%Rb6&Wd8@Nc1^Vf3*Hg5" // sample #0
		const u = "Pq8)Rs7(Tu6]Vw5[Xy4}Za3{Bc2|De1~Fg0" // sample #2: occurs nowhere
		const v = "AaBeCh0DiEjFkGlInJoMqOrPsSuTvUwXyYz" // sample #3
		for _, c := range []string{s, v} {
			seen := make(map[rune]bool)
			for _, r := range c {
				if seen[r] {
					t.Fatalf("fixture: %q repeats %q", c, r)
				}
				seen[r] = true
			}
		}
		if strings.ContainsAny(s, v) || strings.ContainsAny(s+v, " =:\n") {
			t.Fatal("fixture: the two credentials share a byte, or one holds a delimiter")
		}

		output := s[27:] + " leading\n" + // [0,17): s's last window at offset 0
			"io: app=a token=" + s + " failed\n" + // [17,76): s at 17+16 = 33
			"io: app=b head=" + s[:12] + " tail=" + s[5:20] + "\n" + // [76,125): s[:12] at 76+15 = 91, s[5:20] at 91+12+6 = 109
			"io: app=c frag=" + s[20:27] + " t=" + v[:7] + "\n" + // [125,158): two 7-byte fragments, below the window
			"io: app=e t1=" + v[3:15] + " t2=" + v[6:20] + " t3=" + v[6:20] + "\n" + // [158,220): v runs at 158+13 = 171, 171+12+4 = 187, 187+14+4 = 205
			"io: app=d token=" + s // [220,271): s at 220+16 = 236, ending the output
		if len(output) != 271 {
			t.Fatalf("fixture: output is %d bytes, the offsets below assume 271", len(output))
		}
		surfaces := map[string]string{surfaceOutput: output}

		// "" is skipped (unconfigured) and u leaks nowhere, so exactly two
		// failures come back, in sample order, each naming its own index.
		reports := judgeReports(t, AssertNoSecretSubstring, output, s, "", u, v)
		if len(reports) != 2 {
			t.Fatalf("reported %d failure(s), want one per leaking sample (#0 and #3): %q", len(reports), reports)
		}

		// Sample #0: five runs. Window matches 1 + 28 + 5 + 8 + 28 = 70 (a run of
		// n bytes merges n-8+1 windows); the two verbatim leaks alone expose all 28
		// windows, so 70 matches fold to 28 of 28.
		checkLeakReport(t, reports[0],
			"secret #0 (len 35) leaked: 5 hit(s), 70 window match(es), covering 28 of the credential's 28 8-byte window(s)",
			[]wantLeakHit{
				{run: s[27:], start: 27, end: 35, surface: surfaceOutput, offset: 0},
				{run: s, start: 0, end: 35, surface: surfaceOutput, offset: 33},
				{run: s[:12], start: 0, end: 12, surface: surfaceOutput, offset: 91},
				{run: s[5:20], start: 5, end: 20, surface: surfaceOutput, offset: 109},
				{run: s, start: 0, end: 35, surface: surfaceOutput, offset: 236},
			}, surfaces)

		// Sample #3: three runs. v[3:15] merges windows 3..7 (5), each v[6:20]
		// merges windows 6..12 (7), so 5 + 7 + 7 = 19 matches; the leak repeated on
		// the same line and the overlap 6..7 fold away, exposing windows 3..12 —
		// 10 of 28.
		checkLeakReport(t, reports[1],
			"secret #3 (len 35) leaked: 3 hit(s), 19 window match(es), covering 10 of the credential's 28 8-byte window(s)",
			[]wantLeakHit{
				{run: v[3:15], start: 3, end: 15, surface: surfaceOutput, offset: 171},
				{run: v[6:20], start: 6, end: 20, surface: surfaceOutput, offset: 187},
				{run: v[6:20], start: 6, end: 20, surface: surfaceOutput, offset: 205},
			}, surfaces)
	})

	t.Run("runs overlapping in the surface are separate hits, ordered by credential offset", func(t *testing.T) {
		// The credential is x twice, so the 10 leaked bytes of x witness two
		// different stretches of it at the same offset: windows 0, 1, 2 and 10,
		// 11, 12 all match at output offsets 16, 17, 18 (windows 3..9 straddle the
		// seam "tM" and match nowhere). That is two runs of 3 windows each on the
		// very same bytes — two hits, the tie on offset 16 broken by the offset in
		// the credential — and 6 matches exposing 6 of the credential's 13 windows.
		const x = "Mq7#Lp2$Zt"
		secret := x + x
		output := "io: app=a token=" + x + " failed"
		checkLeakReport(t, judgeOne(t, AssertNoSecretSubstring, output, secret),
			"secret #0 (len 20) leaked: 2 hit(s), 6 window match(es), covering 6 of the credential's 13 8-byte window(s)",
			[]wantLeakHit{
				{run: x, start: 0, end: 10, surface: surfaceOutput, offset: 16},
				{run: x, start: 10, end: 20, surface: surfaceOutput, offset: 16},
			}, map[string]string{surfaceOutput: output})
	})

	t.Run("a credential shorter than the window is a hit at each occurrence", func(t *testing.T) {
		// A 5-byte credential is its own single window, so each occurrence is a
		// hit of one window match — including the two that overlap at offsets 4
		// and 7 ("Qp#Qp#Qp" holds it twice) and the one at 18. 3 hits, 3 matches,
		// 1 of 1 window exposed.
		const secret = "Qp#Qp"
		output := "key=Qp#Qp#Qp next=Qp#Qp"
		checkLeakReport(t, judgeOne(t, AssertNoSecretSubstring, output, secret),
			"secret #0 (len 5) leaked: 3 hit(s), 3 window match(es), covering 1 of the credential's 1 5-byte window(s)",
			[]wantLeakHit{
				{run: secret, start: 0, end: 5, surface: surfaceOutput, offset: 4},
				{run: secret, start: 0, end: 5, surface: surfaceOutput, offset: 7},
				{run: secret, start: 0, end: 5, surface: surfaceOutput, offset: 18},
			}, map[string]string{surfaceOutput: output})
	})

	t.Run("the JSON judge reports the raw surface first, then the decoded one", func(t *testing.T) {
		// One escaped byte, at offset 17, splits the credential in the raw
		// document into two 17-byte runs around the six-byte escape; the decoded
		// surface carries it whole. The JSON judge does not stop at the first hit:
		// all three are reported, raw ones first although the decoded offset (11)
		// is smaller than both raw ones (15, 38).
		//
		//   raw     {"app_secret":"Kx7#Qp2$Lm9!Zt4%R\u003cb6~Wd8@Nc1^Vf3*Hg"}
		//           prefix 15 bytes → secret[:17] at 15, \u003c at 32..37, secret[18:] at 38
		//   decoded "app_secret\n" (11) + secret + "\n" → secret at 11
		//
		// Matches 10 + 10 + 28 = 48; the decoded run alone exposes all 28 windows.
		const secret = "Kx7#Qp2$Lm9!Zt4%R<b6~Wd8@Nc1^Vf3*Hg"
		marshalled, err := json.Marshal(map[string]string{"app_secret": secret})
		if err != nil {
			t.Fatalf("marshalling the leaking document failed: %v", err)
		}
		raw := string(marshalled)
		if want := `{"app_secret":"Kx7#Qp2$Lm9!Zt4%R\u003cb6~Wd8@Nc1^Vf3*Hg"}`; raw != want {
			t.Fatalf("fixture: document = %s, want %s", raw, want)
		}
		checkLeakReport(t, judgeOne(t, AssertNoSecretSubstringJSON, raw, secret),
			"secret #0 (len 35) leaked: 3 hit(s), 48 window match(es), covering 28 of the credential's 28 8-byte window(s)",
			[]wantLeakHit{
				{run: secret[:17], start: 0, end: 17, surface: surfaceRawJSON, offset: 15},
				{run: secret[18:], start: 18, end: 35, surface: surfaceRawJSON, offset: 38},
				{run: secret, start: 0, end: 35, surface: surfaceDecodedJSON, offset: 11},
			}, map[string]string{surfaceRawJSON: raw, surfaceDecodedJSON: "app_secret\n" + secret + "\n"})
	})
}

// judgeOne is judgeReports for a single leaking sample: it fails t unless the
// judge made exactly one report, and returns it.
func judgeOne(t *testing.T, judge func(testing.TB, string, ...string), output string, secrets ...string) string {
	t.Helper()
	reports := judgeReports(t, judge, output, secrets...)
	if len(reports) != 1 {
		t.Fatalf("reported %d failure(s), want exactly 1 for the one leaking sample: %q", len(reports), reports)
	}
	return reports[0]
}

// The JSON-aware assertion exists because the credential alphabet contains '<',
// '>' and '&', which encoding/json escapes: the escape lands in the middle of
// every 8-byte window of the credential below, so the raw bytes of the document
// carry no window at all even though the value leaked in full. This test pins
// both halves of AssertNoSecretSubstringJSON at the level of the internal window
// search — the raw surface misses, the decoded surface hits — so the two calls
// cannot be reduced to one without a failure here.
func TestJSONDecodedSurfaceExposesEscapedSecretWindow(t *testing.T) {
	// Escaped bytes at offsets 7, 15, 19 and 27, so no SecretWindowLen-byte
	// window of this value is free of one.
	const secret = "Kx7#Qp2<Lm9!Zt4<Rb6&Wd8@Nc1<Vf3*Hg5"

	document, err := json.Marshal(map[string]string{"app_secret": secret, "name": "Alpha"})
	if err != nil {
		t.Fatalf("marshalling the leaking document failed: %v", err)
	}
	raw := string(document)
	if !strings.Contains(raw, `\u003c`) {
		t.Fatalf("document %q carries no escape, so it cannot witness the false negative", raw)
	}

	if hits := logFindSecretWindows(raw, secret); len(hits) != 0 {
		t.Errorf("the raw document was expected to hide the leak (that is the false negative this "+
			"assertion closes), but %d hit(s) were found: %+v", len(hits), hits)
	}

	decoded := logJSONDecodedStrings(raw)
	hits := logFindSecretWindows(decoded, secret)
	if len(hits) != 1 {
		t.Fatalf("the decoded surface %q produced %d hit(s), want the one run carrying the whole "+
			"leaked credential: %+v", decoded, len(hits), hits)
	}
	if hits[0].window != secret || hits[0].secretStart != 0 || hits[0].secretEnd != len(secret) {
		t.Errorf("hit = %+v, want the whole credential %q at credential offsets [0,%d)",
			hits[0], secret, len(secret))
	}
	// Keys are collected too, and sorted, so the surface is stable across runs.
	if want := "app_secret\n" + secret + "\nname\nAlpha\n"; decoded != want {
		t.Errorf("decoded surface = %q, want %q", decoded, want)
	}

	// A surface that embeds a document in other text — a payload log line — still
	// gets its JSON decoded, so the escaped half of the check is not lost there.
	embedded := "card app=a open_id=ou_1 payload=" + raw + " delivered=true"
	if hits := logFindSecretWindows(logJSONDecodedStrings(embedded), secret); len(hits) == 0 {
		t.Errorf("the credential embedded in %q was not decoded out of it", embedded)
	}

	// And the masked rendering of the same field still passes: a leak-free JSON
	// surface must not be reported (requirement 3.25).
	AssertNoSecretSubstringJSON(t, `{"app_secret":"[redacted]","name":"Alpha"}`, secret, "", "  ")
}
