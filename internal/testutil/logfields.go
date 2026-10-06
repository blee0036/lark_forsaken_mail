// This file owns the *log-side* helpers of the shared test toolkit: the
// structured parser Property 21 judges App attribution with, the global-logger
// capture Property 12 filters by level, and the sliding-window credential-leak
// assertion Property 20 uses.
//
// Two deliberately different judgements live here and must not be swapped
// (design "与 Property 20 的判据为何不同", requirement 15.26):
//
//   - App attribution (`app=` / `app_name=` / `reject=` / `broadcast_status=`)
//     is checked by parsing key/value pairs and comparing for **equality**.
//     A substring search is guaranteed to produce false positives there: a
//     valid App_ID may be a single byte (requirement 2.1), so "a" inevitably
//     occurs inside domains, prose and other App_IDs such as "ab".
//   - Credential leakage is checked by **substring** search over every
//     SecretWindowLen-byte window, because requirement 14.4 forbids any run of
//     8 or more consecutive credential characters, and generated credentials
//     are at least 32 bytes (GenSecret), so windows cannot collide by accident.
//     On a JSON surface that search runs over the *decoded* document as well
//     (AssertNoSecretSubstringJSON): encoding/json escapes three of the
//     credential characters, which splits a window the raw search would find.
//
// Like the rest of the package this is plain (non-test) Go source, so property
// tests in internal/config, internal/db, internal/io, internal/lark and
// cmd/bot can all import it.
package testutil

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// SecretWindowLen is the length of the sliding window AssertNoSecretSubstring
// searches for: requirement 14.4 forbids any credential substring of 8 or more
// consecutive characters from reaching a log line, error text, card or table
// dump, so checking every window of exactly this length also rules out every
// longer run.
const SecretWindowLen = 8

// ParseLogFields splits one log line into its `key=value` fields: tokens are
// separated by whitespace and each token is split at its **first** '=', so a
// value may itself contain '='.
//
// Returned values are compared for equality by the callers — never with
// strings.Contains (requirement 15.26).
//
// Details that matter when writing both the producer and the assertion:
//
//   - Only the first line of the input is parsed. Split multi-line entries with
//     LogBuffer.Lines() first; a stack trace appended to an entry must not be
//     able to contribute fields to the line it follows.
//   - A key must look like an identifier (letter or '_' first, then letters,
//     digits or '_'), so an '=' inside a URL or an expression in the message
//     text does not register a bogus field. A field whose key fails that test is
//     dropped silently; ParseLogFieldsStrict reports it.
//   - A value written with %q is unquoted, which is the only way a value that
//     contains spaces (an App `name`, for instance) survives the whitespace
//     split. Bare values end at the next whitespace byte — punctuation glued to
//     a value stays part of it (`reason=x: msg` yields "x:"), so producers must
//     leave a space after every field value. ParseLogFieldsStrict reports the
//     glue instead of letting it hide inside the value.
//   - On a duplicate key the first occurrence wins. Use ParseLogFieldsMulti
//     when the assertion needs to prove a key occurs exactly once, as Property
//     21 does for `app`, or ParseLogFieldsStrict to have the duplicate reported.
func ParseLogFields(line string) map[string]string {
	fields := make(map[string]string)
	logScanFields(line, func(key, value string) {
		if _, seen := fields[key]; !seen {
			fields[key] = value
		}
	})
	return fields
}

// ParseLogFieldsMulti is ParseLogFields but keeps every occurrence of a key in
// order of appearance. Property 21 needs it for criterion (a) — each line must
// parse out *exactly one* `app` key — which a map[string]string would hide.
func ParseLogFieldsMulti(line string) map[string][]string {
	fields := make(map[string][]string)
	logScanFields(line, func(key, value string) {
		fields[key] = append(fields[key], value)
	})
	return fields
}

// LogFieldAnomalyKind classifies the ways a producer can write a line that
// ParseLogFields cannot faithfully read back. All three are silent there — a
// dropped field, a truncated value or a hidden second occurrence look exactly
// like a line that never carried the field — which is why the strict parse
// reports them instead of the assertion having to guess.
type LogFieldAnomalyKind int

const (
	// LogAnomalyGluedValue is a bare value whose last byte is punctuation from
	// the message around it, so the parsed value carries a byte the producer
	// did not mean as data (`request_id=bc-1:` parses as "bc-1:").
	LogAnomalyGluedValue LogFieldAnomalyKind = iota
	// LogAnomalyInvalidKey is a token written as `key=value` whose key is not
	// identifier-shaped, so ParseLogFields drops the field entirely — not
	// truncated, gone (`(dedup_key="k")` yields no dedup_key at all).
	LogAnomalyInvalidKey
	// LogAnomalyDuplicateKey is a key occurring more than once on one line,
	// where ParseLogFields keeps only the first value. A second `app` key means
	// one line is attributed to two Apps (requirement 14.1).
	LogAnomalyDuplicateKey
)

// String names the kind for failure messages.
func (k LogFieldAnomalyKind) String() string {
	switch k {
	case LogAnomalyGluedValue:
		return "value with glued punctuation"
	case LogAnomalyInvalidKey:
		return "key is not identifier-shaped"
	case LogAnomalyDuplicateKey:
		return "duplicate key on one line"
	default:
		return "unknown anomaly"
	}
}

// LogFieldAnomaly is one anomaly ParseLogFieldsStrict found, with enough of its
// surroundings for a failure message to point at the offending format string.
type LogFieldAnomaly struct {
	Kind   LogFieldAnomalyKind
	Key    string // the key as written, so an invalid one is visible verbatim
	Value  string // the value as parsed; empty for a keyless token
	Token  string // the whole whitespace-delimited token
	Offset int    // byte offset of the token within the line
	Detail string // what the anomaly costs the reader of this line
}

// String renders the anomaly for t.Errorf.
func (a LogFieldAnomaly) String() string {
	return a.Kind.String() + " in token " + strconv.Quote(a.Token) +
		" at offset " + strconv.Itoa(a.Offset) + ": " + a.Detail
}

// ParseLogFieldsStrict parses line exactly as ParseLogFields does — same first
// line only, same first-'=' split, same %q handling, same first-occurrence-wins
// map — and additionally reports every anomaly of the line.
//
// The returned map is byte-for-byte what ParseLogFields returns for the same
// input: nothing here changes how a field is read, so an assertion may use the
// map and the anomalies together. Producers are judged by the anomalies:
//
//   - LogAnomalyGluedValue — a bare value must not end in punctuation. Closing
//     punctuation whose opener occurs inside the same value is part of the
//     value, not glue, so `mask=[redacted]` and `domains=[a.test]` are clean
//     while `registered=true)` and `total=5,` are not. A %q-delimited value is
//     never flagged: the quotes, not the whitespace, delimit it, so whatever it
//     ends with is data.
//   - LogAnomalyInvalidKey — a token containing '=' whose key is not
//     identifier-shaped. A token with no '=' at all is a word of the message
//     text and reports nothing.
//   - LogAnomalyDuplicateKey — one anomaly per repeated occurrence, at the
//     offset of that occurrence, naming the value the map kept.
//
// Anomalies come back in order of appearance, so the first one is the leftmost
// problem on the line.
func ParseLogFieldsStrict(line string) (map[string]string, []LogFieldAnomaly) {
	fields := make(map[string]string)
	var anomalies []LogFieldAnomaly
	logScanTokens(line, func(token logToken) {
		if !token.hasEq {
			return // a plain word of the message text, not a field
		}
		if !token.validKey {
			anomalies = append(anomalies, LogFieldAnomaly{
				Kind:   LogAnomalyInvalidKey,
				Key:    token.key,
				Value:  token.value,
				Token:  token.text,
				Offset: token.start,
				Detail: "key " + strconv.Quote(token.key) + " is not identifier-shaped, so the " +
					"whole field is dropped rather than parsed",
			})
			return
		}
		if kept, seen := fields[token.key]; seen {
			anomalies = append(anomalies, LogFieldAnomaly{
				Kind:   LogAnomalyDuplicateKey,
				Key:    token.key,
				Value:  token.value,
				Token:  token.text,
				Offset: token.start,
				Detail: "key " + strconv.Quote(token.key) + " already carries " + strconv.Quote(kept) +
					" on this line, so " + strconv.Quote(token.value) + " is invisible to the parse",
			})
		} else {
			fields[token.key] = token.value
		}
		if token.quoted {
			return // the quotes delimit the value: its last byte is data
		}
		if punct, glued := logGluedValueSuffix(token.value); glued {
			anomalies = append(anomalies, LogFieldAnomaly{
				Kind:   LogAnomalyGluedValue,
				Key:    token.key,
				Value:  token.value,
				Token:  token.text,
				Offset: token.start,
				Detail: "value " + strconv.Quote(token.value) + " ends with the punctuation " +
					strconv.QuoteRune(rune(punct)) + " of the surrounding message, so it parses " +
					"one byte wider than the producer meant",
			})
		}
	})
	return fields, anomalies
}

// logGluedTerminators are the punctuation bytes that end a sentence or separate
// a clause: they can never be the last byte of a field value, because a value
// is delimited by whitespace and the producer has no way to write them as data
// without a %q-delimited value.
const logGluedTerminators = ":;,.!?"

// logGluedClosers maps a closing punctuation byte to the opening byte that, if
// present inside the same value, makes the pair part of the value instead of
// glue from the message around it. A quote pairs with itself.
var logGluedClosers = map[byte]byte{
	')':  '(',
	']':  '[',
	'}':  '{',
	'>':  '<',
	'"':  '"',
	'\'': '\'',
}

// logGluedValueSuffix reports the punctuation byte a bare value ends with when
// that byte belongs to the message rather than to the value.
func logGluedValueSuffix(value string) (byte, bool) {
	if value == "" {
		return 0, false // an empty value is a present key, not an anomaly
	}
	last := value[len(value)-1]
	if strings.IndexByte(logGluedTerminators, last) >= 0 {
		return last, true
	}
	opener, isCloser := logGluedClosers[last]
	if !isCloser {
		return 0, false
	}
	body := value[:len(value)-1]
	if opener == last {
		// Self-pairing punctuation: an odd number of them in the body leaves one
		// open, which this byte closes.
		return last, strings.Count(body, string(rune(last)))%2 == 0
	}
	if strings.IndexByte(body, opener) >= 0 {
		return 0, false
	}
	return last, true
}

// logScanFields reports every well-formed field of line to emit, left to right.
func logScanFields(line string, emit func(key, value string)) {
	logScanTokens(line, func(token logToken) {
		if token.hasEq && token.validKey {
			emit(token.key, token.value)
		}
	})
}

// logToken is one whitespace-delimited token of a log line, as the scanner read
// it. ParseLogFields keeps the tokens that carry a field (hasEq && validKey);
// ParseLogFieldsStrict also inspects the rejected ones and the shape of the
// accepted values, which is the only difference between the two.
type logToken struct {
	text     string // the token exactly as it appears in the line
	start    int    // byte offset of the token in the (first line of the) input
	end      int    // byte offset just past the token
	key      string // text before the first '=' — only meaningful when hasEq
	value    string // text after the first '=', unquoted when quoted is true
	hasEq    bool   // the token contains an '=' , so it was written as a field
	quoted   bool   // the value was %q-formatted and delimited by the quotes
	validKey bool   // the key is identifier-shaped (logValidFieldKey)
}

// logScanTokens reports every token of line to emit, left to right. Only the
// first line of the input is scanned, and every token strictly advances the
// cursor, so the scan can never stall.
func logScanTokens(line string, emit func(logToken)) {
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	for i := 0; i < len(line); {
		if logIsFieldSpace(line[i]) {
			i++
			continue
		}
		token := logScanToken(line, i)
		i = token.end
		token.text = line[token.start:token.end]
		emit(token)
	}
}

// logScanToken parses the token starting at start (which is not whitespace) and
// returns it with end set just past the token. hasEq is false when the token
// carries no field, in which case end still advances past it.
func logScanToken(line string, start int) logToken {
	token := logToken{start: start}
	i := start
	for i < len(line) && !logIsFieldSpace(line[i]) {
		if line[i] != '=' {
			i++
			continue
		}
		token.hasEq = true
		token.key = line[start:i]
		token.validKey = logValidFieldKey(token.key)
		i++ // step over the first '='
		if i < len(line) && line[i] == '"' {
			// A %q-formatted value: it may contain whitespace, so the token
			// extends to the closing quote rather than to the next space.
			if unquoted, end, quoted := logScanQuoted(line, i); quoted {
				token.value, token.end, token.quoted = unquoted, end, true
				return token
			}
		}
		valueStart := i
		for i < len(line) && !logIsFieldSpace(line[i]) {
			i++
		}
		token.value, token.end = line[valueStart:i], i
		return token
	}
	token.end = i
	return token
}

// logScanQuoted reads the Go-quoted string that starts at line[at] == '"' and
// returns its unquoted content plus the index just past the closing quote.
// quoted is false when the quote is unterminated or not a valid Go literal, in
// which case the caller falls back to bare parsing.
func logScanQuoted(line string, at int) (unquoted string, next int, quoted bool) {
	for i := at + 1; i < len(line); i++ {
		switch line[i] {
		case '\\':
			i++ // the escaped byte cannot close the literal
		case '"':
			value, err := strconv.Unquote(line[at : i+1])
			if err != nil {
				return "", 0, false
			}
			return value, i + 1, true
		}
	}
	return "", 0, false
}

// logValidFieldKey keeps the parser from inventing fields out of message text:
// only identifier-shaped keys count, so `https://h/?a=b` contributes nothing
// while `app_name=...` does.
func logValidFieldKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// logIsFieldSpace reports whether c separates two tokens of a log line. '\n' is
// not included: logScanFields cuts the input at the first newline instead.
func logIsFieldSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\v' || c == '\f'
}

// LogLevel is the severity a captured log entry was classified with. The
// project has no logging framework — every line goes through the standard log
// package — so the level is read back from the line itself.
type LogLevel int

const (
	// LogLevelInfo is the level of a line carrying no severity marker.
	LogLevelInfo LogLevel = iota
	// LogLevelWarning is the level of a line marked WARNING (or WARN).
	LogLevelWarning
	// LogLevelError is the level of a line marked ERROR.
	LogLevelError
)

// String renders the level for test failure messages.
func (l LogLevel) String() string {
	switch l {
	case LogLevelWarning:
		return "warning"
	case LogLevelError:
		return "error"
	default:
		return "info"
	}
}

// LogLineLevel classifies one log line by its severity marker. A line counts as
// error level when it carries the uppercase token ERROR and as warning level
// when it carries WARNING or WARN; anything else is info level.
//
// The marker is matched as a whole token delimited by whitespace, ':', ',',
// brackets or quotes, which covers every shape the production code and the
// design use — `db: WARNING: ...` (internal/db/db.go), `io: ERROR app=... ...`
// and `ERROR migration rolled back: ...` (design) — while a lowercase word such
// as "error" inside a wrapped error message never changes the level.
//
// Only the first line of the input is inspected, so a stack trace appended to
// an entry cannot alter its level.
func LogLineLevel(line string) LogLevel {
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	level := LogLevelInfo
	for _, token := range strings.FieldsFunc(line, logIsLevelSeparator) {
		switch token {
		case "ERROR":
			return LogLevelError // error outranks a warning on the same line
		case "WARNING", "WARN":
			level = LogLevelWarning
		}
	}
	return level
}

// logIsLevelSeparator delimits severity markers. ':' and the brackets/quotes
// are separators so `db: WARNING:` and `[ERROR]` both yield a bare token.
func logIsLevelSeparator(r rune) bool {
	switch r {
	case ' ', '\t', '\r', '\v', '\f', ':', ',', '[', ']', '"', '\'':
		return true
	}
	return false
}

// LogBuffer collects what the standard logger wrote while a test ran. It is an
// io.Writer, and the log package issues exactly one Write per entry, so entry
// boundaries survive even for entries that contain newlines (a recovered panic
// logs its stack in the same entry).
//
// Every method is safe to call while production code keeps logging from other
// goroutines: broadcast workers, the WAL checkpoint ticker and the SMTP session
// handlers all write to the same global logger.
type LogBuffer struct {
	mu      sync.Mutex
	entries []string
}

// Write implements io.Writer. It copies p because the log package reuses its
// formatting buffer between entries.
func (b *LogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = append(b.entries, string(p))
	return len(p), nil
}

// CaptureLogs redirects the standard logger into a fresh LogBuffer for the rest
// of the test and restores the previous writer, flags and prefix via t.Cleanup.
//
// Flags are set to 0 so captured lines are exactly what the production code
// formatted: a date/time prefix would otherwise have to be stripped before the
// fields of a line can be parsed.
//
// The standard logger is process-global, so a test using CaptureLogs must not
// call t.Parallel() — a parallel sibling would have its output captured here and
// its cleanup could restore the writer while this test is still logging.
func CaptureLogs(t testing.TB) *LogBuffer {
	t.Helper()
	buffer := &LogBuffer{}
	prevWriter, prevFlags, prevPrefix := log.Writer(), log.Flags(), log.Prefix()
	log.SetOutput(buffer)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
		log.SetPrefix(prevPrefix)
	})
	return buffer
}

// Entries returns the captured entries in order, each without its trailing
// newline. An entry may still contain newlines of its own.
func (b *LogBuffer) Entries() []string {
	raw := b.snapshot()
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		out = append(out, strings.TrimSuffix(entry, "\n"))
	}
	return out
}

// Lines returns every non-blank line of every captured entry, in order. This is
// the input ParseLogFields expects: Property 21 asserts per line, not per entry.
func (b *LogBuffer) Lines() []string {
	var out []string
	for _, entry := range b.snapshot() {
		for _, line := range strings.Split(entry, "\n") {
			if strings.TrimSpace(line) != "" {
				out = append(out, line)
			}
		}
	}
	return out
}

// Output returns everything captured as one newline-terminated string, which is
// what AssertNoSecretSubstring scans for credential leaks.
func (b *LogBuffer) Output() string {
	var sb strings.Builder
	for _, entry := range b.snapshot() {
		sb.WriteString(entry)
		if !strings.HasSuffix(entry, "\n") {
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

// EntriesAtLevel returns the captured entries whose severity marker classifies
// them as level, in order. An entry is classified by its first line, so a
// stack trace inside it cannot change its level.
func (b *LogBuffer) EntriesAtLevel(level LogLevel) []string {
	var out []string
	for _, entry := range b.Entries() {
		if LogLineLevel(entry) == level {
			out = append(out, entry)
		}
	}
	return out
}

// Errors returns the error-level entries. Property 12 asserts their exact count
// (zero for a silent skip, one per Orphan_App_ID address, and so on).
func (b *LogBuffer) Errors() []string { return b.EntriesAtLevel(LogLevelError) }

// Warnings returns the warning-level entries.
func (b *LogBuffer) Warnings() []string { return b.EntriesAtLevel(LogLevelWarning) }

// Infos returns the entries carrying no severity marker.
func (b *LogBuffer) Infos() []string { return b.EntriesAtLevel(LogLevelInfo) }

// Reset drops everything captured so far, so one test can assert per phase
// (start-up summary, then an operation sequence) without re-installing the
// capture.
func (b *LogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = nil
}

// snapshot copies the entries under the lock: callers iterate the result while
// worker goroutines may still be appending.
func (b *LogBuffer) snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.entries...)
}

// AssertNoSecretSubstring fails the test when output contains any run of
// SecretWindowLen consecutive characters of any of the secrets — the judgement
// requirement 14.4 states and Property 20 exercises over captured logs, error
// texts, card JSON and full-table dumps.
//
// Every window of every secret is searched, so a truncated fragment leaks just
// as loudly as the full value. Secrets shorter than the window are searched
// whole (that is the strictest check available for them), and empty or
// whitespace-only secrets are skipped: an unconfigured credential is the empty
// string, which every output "contains".
//
// The failure message names the offending windows and their surroundings rather
// than the whole credential, and enumerates *every* hit of the secret in one
// failure, with the total hit count (requirement 2.24): a second leaked window
// elsewhere in the output is no longer hidden behind the first one.
//
// Use AssertNoSecretSubstringJSON instead when the scanned text is a JSON
// surface: encoding/json escapes three of the credential characters, which
// splits a window this search would otherwise find.
func AssertNoSecretSubstring(t testing.TB, output string, secrets ...string) {
	t.Helper()
	logAssertNoSecretWindows(t, []logScanSurface{{label: "the output", text: output}}, secrets)
}

// AssertNoSecretSubstringJSON is AssertNoSecretSubstring for a JSON surface: the
// document is decoded before the window search runs, so a credential window that
// encoding/json split with \uXXXX escaping cannot hide the leak (requirement
// 14.4).
//
// Why the raw search alone is not enough: the credential alphabet
// (secretCharPool) contains '<', '>' and '&', and encoding/json escapes all
// three by default, so a leaked window carrying one of them reaches the document
// as, say, `Kx7#Qp2\u003cLm9` — no SecretWindowLen-byte run of the credential
// occurs in those bytes and the plain assertion reports nothing.
//
// Both forms are searched, one window search each:
//
//   - the decoded surface — every string key and every string value of the
//     document, one per line. Numbers, booleans and null are left out: they are
//     written verbatim, so the raw search already covers them. A credential can
//     never contain a newline (secretCharPool is printable ASCII without space),
//     so joining the strings cannot fabricate a window across two of them.
//   - the raw document — a leak may sit outside any string value (in a key the
//     decoder folded into a duplicate, in text surrounding an embedded document),
//     and only the raw search sees those bytes.
//
// A surface that is not one self-contained document still gets both halves:
// every JSON value embedded in raw is decoded and contributes to the decoded
// surface, while the raw search covers whatever sits between them. Nothing is
// skipped silently, and a leak-free surface passes either way (requirement 3.25).
func AssertNoSecretSubstringJSON(t testing.TB, raw string, secrets ...string) {
	t.Helper()
	logAssertNoSecretWindows(t, []logScanSurface{
		{label: "the raw JSON document", text: raw},
		{label: "the strings decoded out of the JSON document", text: logJSONDecodedStrings(raw)},
	}, secrets)
}

// logScanSurface is one text the window search runs over, together with the name
// a failure message calls it by. AssertNoSecretSubstring judges a single
// surface, AssertNoSecretSubstringJSON two, so the search is written against a
// list — and the label is what tells a reader which of the two forms leaked.
type logScanSurface struct {
	label string // named in the failure message ("the raw JSON document")
	text  string // the bytes searched
}

// logAssertNoSecretWindows applies the requirement 14.4 window judgement to
// every surface. Both exported assertions funnel through here so they cannot
// drift apart: the JSON variant differs only in the surfaces it hands over.
//
// Every hit of every surface is enumerated and reported together, one failure
// per secret (requirement 2.24). That keeps the judgement exactly where it was —
// a hit is a failure, and a secret with no hit reports nothing, so a leak-free
// sample passes (requirement 3.25) — while widening the report: a value leaked
// on 40 lines names all 40 places, and a value present in both forms of a JSON
// document names both, instead of the first one standing in for the rest.
func logAssertNoSecretWindows(t testing.TB, surfaces []logScanSurface, secrets []string) {
	t.Helper()
	for i, secret := range secrets {
		if strings.TrimSpace(secret) == "" {
			continue // an unconfigured credential is "", which every text contains
		}
		var hits []logSecretHit
		for _, surface := range surfaces {
			found := logFindSecretWindows(surface.text, secret)
			for j := range found {
				found[j].surface = surface.label
				found[j].snippet = logSnippet(surface.text, found[j].outputOffset, len(found[j].window))
			}
			hits = append(hits, found...)
		}
		if len(hits) == 0 {
			continue
		}
		t.Errorf("%s", logSecretLeakReport(i, secret, hits))
	}
}

// logSecretLeakReport renders every hit of one secret as a single multi-line
// failure message: a header carrying the sample index, the credential length,
// the total hit count and how much of the credential leaked, then one line per
// hit naming the run, its offsets in the credential, the surface that carried it
// and where.
//
// The three counts in the header answer three different questions and none of
// them replaces another: how many separate places leaked (hits), how many window
// matches those places amount to — the same window found twice counts twice —
// and how much of the credential is exposed once the duplicates are folded away
// (distinct windows, at most the credential's window count).
func logSecretLeakReport(index int, secret string, hits []logSecretHit) string {
	matches := 0
	leaked := make([]bool, logSecretWindowCount(secret))
	for _, hit := range hits {
		matches += hit.windows
		for k := 0; k < hit.windows; k++ {
			leaked[hit.secretStart+k] = true
		}
	}
	distinct := 0
	for _, window := range leaked {
		if window {
			distinct++
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "secret #%d (len %d) leaked: %d hit(s), %d window match(es), covering %d of the credential's %d %d-byte window(s)",
		index, len(secret), len(hits), matches, distinct, len(leaked), logSecretWindowWidth(secret))
	for i, hit := range hits {
		fmt.Fprintf(&sb, "\n  hit %d/%d: the %d-byte run %s at credential offsets [%d,%d) appears in %s at offset %d, in %s",
			i+1, len(hits), len(hit.window), strconv.Quote(hit.window), hit.secretStart, hit.secretEnd,
			hit.surface, hit.outputOffset, hit.snippet)
	}
	return sb.String()
}

// logSecretHit locates one leaked run of credential characters: a maximal
// stretch that occurs both in the credential and in the scanned surface and is
// at least SecretWindowLen bytes long — shorter only when the credential itself
// is, which is searched whole.
type logSecretHit struct {
	window       string // the leaked run, verbatim
	secretStart  int    // where the run starts inside the credential
	secretEnd    int    // where it ends inside the credential (exclusive)
	outputOffset int    // where it was found in the scanned surface
	windows      int    // how many window matches the run merged (see below)
	surface      string // which surface carried it (logScanSurface.label)
	snippet      string // quoted neighbourhood in that surface, taken at scan time
}

// logSecretWindowWidth is the width actually searched for secret: the window
// length, or the whole credential when it is shorter than one window (that is
// the strictest check available for it).
func logSecretWindowWidth(secret string) int { return min(SecretWindowLen, len(secret)) }

// logSecretWindowCount is how many windows of that width the credential has, so
// a report can say what fraction of them leaked.
func logSecretWindowCount(secret string) int {
	if len(secret) == 0 {
		return 0
	}
	return len(secret) - logSecretWindowWidth(secret) + 1
}

// logFindSecretWindows enumerates every leak of secret in output — the complete
// enumeration requirement 2.24 asks for, replacing the earlier "first window
// wins" search.
//
// Windows overlap by construction: a credential leaked verbatim matches at every
// one of its windows, which would be 28 near-identical hits for a 35-byte value.
// So the hits reported are the *maximal runs*: window matches sitting at
// consecutive offsets in both the credential and the surface witness one
// contiguous leak and are merged into it, with windows recording how many
// matches were absorbed. Nothing is dropped by the merge — every window match
// belongs to exactly one run, and two runs are two hits even when they overlap
// in the surface (a credential leaked twice, or two different stretches of it
// leaking in two places).
//
// Hits come back ordered by their offset in output, then by their offset in the
// credential, so the report is identical on every run.
func logFindSecretWindows(output, secret string) []logSecretHit {
	width := logSecretWindowWidth(secret)
	if width == 0 {
		return nil // an unconfigured credential: every surface "contains" it
	}
	matches, index := logSecretWindowMatches(output, secret, width)
	hits := make([]logSecretHit, 0, len(matches))
	for _, match := range matches {
		if _, continues := index[logWindowMatch{match.secretStart - 1, match.outputOffset - 1}]; continues {
			continue // reported already, as part of the run starting to its left
		}
		windows := 1
		for {
			next := logWindowMatch{match.secretStart + windows, match.outputOffset + windows}
			if _, ok := index[next]; !ok {
				break
			}
			windows++
		}
		length := width + windows - 1
		hits = append(hits, logSecretHit{
			window:       output[match.outputOffset : match.outputOffset+length],
			secretStart:  match.secretStart,
			secretEnd:    match.secretStart + length,
			outputOffset: match.outputOffset,
			windows:      windows,
		})
	}
	return hits
}

// logWindowMatch is one window of a credential found at one offset of a surface,
// before the merge into runs. It is the diagonal coordinate the merge walks:
// (secretStart+1, outputOffset+1) continues this match.
type logWindowMatch struct {
	secretStart  int
	outputOffset int
}

// logSecretWindowMatches finds every width-byte window of secret at every offset
// of output it occurs at, returned both as a list ordered by offset in output
// (then by offset in the credential) and as a set the merge can probe.
//
// All occurrences of a window are collected, not just the first: two log lines
// carrying the same fragment are two leaks, and only the second one names the
// second line.
func logSecretWindowMatches(output, secret string, width int) ([]logWindowMatch, map[logWindowMatch]struct{}) {
	var matches []logWindowMatch
	index := make(map[logWindowMatch]struct{})
	for i := 0; i+width <= len(secret); i++ {
		window := secret[i : i+width]
		for at := 0; at+width <= len(output); {
			found := strings.Index(output[at:], window)
			if found < 0 {
				break
			}
			match := logWindowMatch{secretStart: i, outputOffset: at + found}
			matches = append(matches, match)
			index[match] = struct{}{}
			at = match.outputOffset + 1 // overlapping occurrences count too
		}
	}
	sort.Slice(matches, func(a, b int) bool {
		if matches[a].outputOffset != matches[b].outputOffset {
			return matches[a].outputOffset < matches[b].outputOffset
		}
		return matches[a].secretStart < matches[b].secretStart
	})
	return matches, index
}

// logJSONDecodedStrings returns every string key and string value carried by the
// JSON in raw, one per line, as the surface AssertNoSecretSubstringJSON searches
// alongside the raw document. Escaping is undone by the decode, which is the
// whole point: `\u003c` is back to '<' before any window is compared.
//
// Map keys are visited in sorted order so the surface — and therefore the offset
// a failure message reports — is the same on every run.
func logJSONDecodedStrings(raw string) string {
	var sb strings.Builder
	for _, value := range logJSONValues(raw) {
		logCollectJSONStrings(value, &sb)
	}
	return sb.String()
}

// logCollectJSONStrings appends every string inside value to sb, one per line.
func logCollectJSONStrings(value any, sb *strings.Builder) {
	switch v := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			logWriteJSONSegment(sb, key)
			logCollectJSONStrings(v[key], sb)
		}
	case []any:
		for _, item := range v {
			logCollectJSONStrings(item, sb)
		}
	case string:
		logWriteJSONSegment(sb, v)
	}
	// Numbers, booleans and null carry no escapes: encoding/json writes them
	// verbatim, so the raw surface is already the strictest search for them.
}

// logWriteJSONSegment appends one decoded string as its own line. The newline is
// the separator that keeps two adjacent strings from forming a window neither of
// them contains: no credential byte is a newline (secretCharPool).
func logWriteJSONSegment(sb *strings.Builder, s string) {
	sb.WriteString(s)
	sb.WriteString("\n")
}

// logJSONValues decodes raw into the JSON values it carries.
//
// The ordinary case is one self-contained document, which json.Unmarshal reads in
// full. When that fails the surface is a dump that embeds JSON in other text — a
// payload log line of the form `card app=a payload={...}`, for instance — and
// every value embedded in it is decoded instead, so the escaped half of the
// check still applies to the parts that are JSON. Bytes between the embedded
// values are covered by the raw search.
func logJSONValues(raw string) []any {
	var document any
	if err := json.Unmarshal([]byte(raw), &document); err == nil {
		return []any{document}
	}
	var values []any
	for i := 0; i < len(raw); {
		if !logJSONValueStart(raw[i]) {
			i++
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(raw[i:]))
		var value any
		if err := decoder.Decode(&value); err != nil {
			i++
			continue
		}
		values = append(values, value)
		// InputOffset is relative to the reader, and it is > 0 for a successful
		// decode, so the scan always advances.
		i += int(decoder.InputOffset())
	}
	return values
}

// logJSONValueStart reports whether c can start a JSON value that carries
// escaped strings. Numbers, booleans and null carry none, so an embedded value
// is only worth decoding when it starts an object, an array or a string.
func logJSONValueStart(c byte) bool {
	return c == '{' || c == '[' || c == '"'
}

// logSnippet quotes the neighbourhood of a hit so the failure message shows
// which log line, card field or table column leaked.
func logSnippet(output string, at, length int) string {
	const context = 48
	start := max(at-context, 0)
	end := min(at+length+context, len(output))
	return strconv.Quote(output[start:end])
}
