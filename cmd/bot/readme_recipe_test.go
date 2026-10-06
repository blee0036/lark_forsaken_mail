package main

// readme_recipe_test.go pins README's "按 App 取日志" recipe (remediation bugfix
// 2.12, Findings F-019 / F-089 / F-096 / F-097) against log lines the production
// code actually writes. The recipe is prose nothing compiles, and it went wrong
// in four independent ways before this test existed:
//
//   - no right delimiter (F-019): `grep 'app=a'` also selects `app=ab`;
//   - `grep -w` / `\b` as the delimiter (F-097): '-' is not a word character and
//     ValidAppID admits it, so `app=a` is a "whole word" inside `app=a-b`;
//   - no left delimiter (F-097): the process-level summary line ends in
//     `greet_source=app=<smallest App_ID>`, a VALUE that is not an `app` key;
//   - no `2>&1` (F-096): this service logs through the standard log package,
//     i.e. to stderr, while `docker logs` replays a non-TTY container's stderr on
//     its own stderr — so a bare pipe hands grep nothing but the Lark SDK's stdout
//     lines and every service line bypasses the filter.
//
// The judgement is the one requirement 15.26 prescribes for attribution: key
// parsing. For every captured line and every probe App_ID, the recipe (with the
// README's example App_ID replaced by the probe, exactly as an operator would)
// must select the line if and only if testutil.ParseLogFieldsMulti finds that
// App_ID among the line's `app` values — with one documented exception, F-089:
// a line whose quoted app_name spells ` app=<other App_ID> ` is also selected for
// that other App. README states that the recipe is a substring approximation;
// the exception is written into the fixture (rdmRecipeForged) and asserted in
// both directions, so the caveat can neither go stale nor widen silently.
//
// The judgement has discriminating power only if it rejects the broken
// recipes, so the same function is run on each of them as a counterexample and
// must report the specific mismatch that motivated the fix (invariant RI7: the
// self-check calls the real judgement rather than a copy of it).
//
// The name starts with TestRdmReadme so 2.12's observation command
// (`go test -race -count=1 -v -run '^TestRdmReadme' ./cmd/bot`) selects it.
//
// Every package-level identifier added by this file is prefixed with rdmRecipe.

import (
	"log"
	"regexp"
	"slices"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
	"lark-forsaken-mail/internal/testutil"
)

// rdmRecipeExampleID is the App_ID README's recipe is written for. An operator
// substitutes their own App_ID for it; so does the test.
const rdmRecipeExampleID = "lark-global"

// rdmRecipeGrepRe pulls the single-quoted ERE out of the `grep -E '...'` stage
// of the recipe command.
var rdmRecipeGrepRe = regexp.MustCompile(`grep -E '([^']+)'`)

// rdmRecipeForged maps an App_ID to the App_ID its configured name spells as
// ` app=<id> ` — the F-089 shape README documents as the recipe's residual
// over-match. Every other (line, probe) pair must agree with key parsing. The
// forging App is deliberately not "ab": the forged-name exception would then
// also absorb that line's prefix hit, and the no-delimiter counterexample
// could no longer be shown failing on `app=ab`.
var rdmRecipeForged = map[string]string{"b": "a"}

// rdmRecipeProbes are the App_IDs each captured line is filtered for: the four
// configured ones (single-byte "a" is a proper prefix of "a-b" and "ab"), the
// Orphan_App_ID "old" the recovery line reports, and "a-", which prefixes
// "a-b" up to the '-' that word-boundary matching would treat as a boundary.
var rdmRecipeProbes = []string{"a", "a-", "a-b", "ab", "b", "old"}

// rdmRecipeLinesPerPass is how many lines one pass of rdmRecipeLines captures:
// config.Load's greeting-host line, four per-App summaries, the global summary,
// and four broadcast-recovery lines.
const rdmRecipeLinesPerPass = 1 + 4 + 1 + 4

// TestRdmReadmePerAppLogRecipe asserts that the recipe README gives for
// filtering one App's log lines (section 「启动容器」) merges stderr, is a
// portable POSIX ERE, selects exactly the lines key parsing attributes to that
// App apart from the documented F-089 over-match, and is accompanied by the
// caveats 2.12 and F-089 require.
//
// Validates: Requirements 2.12, 3.37
func TestRdmReadmePerAppLogRecipe(t *testing.T) {
	sec, ok := rdmFindSection(rdmSections(rdmDoc(t)), "启动容器")
	if !ok {
		t.Fatal(`README has no section whose heading contains "启动容器", which is where the per-App log recipe belongs`)
	}

	var recipes []string
	for _, cmd := range rdmFencedCommands(sec.body, "docker") {
		if strings.HasPrefix(cmd, "docker logs ") && strings.Contains(cmd, "grep") {
			recipes = append(recipes, cmd)
		}
	}
	if len(recipes) != 1 {
		t.Fatalf("section %q has %d fenced `docker logs ... | grep ...` command(s), want exactly 1: %q", sec.heading, len(recipes), recipes)
	}
	cmd := recipes[0]

	// F-096: the service's own lines are on stderr.
	merge, pipe := strings.Index(cmd, "2>&1"), strings.Index(cmd, "|")
	if merge < 0 || pipe < 0 || merge > pipe {
		t.Errorf("recipe %q does not merge stderr into the pipe (`docker logs <name> 2>&1 | grep ...`): the service logs to stderr, so grep would see none of its lines and every one of them would reach the terminal unfiltered", cmd)
	}

	found := rdmRecipeGrepRe.FindAllStringSubmatch(cmd, -1)
	if len(found) != 1 {
		t.Fatalf("recipe %q: found %d `grep -E '<pattern>'` stage(s), want exactly 1", cmd, len(found))
	}
	pattern := found[0][1]
	if n := strings.Count(pattern, "app="+rdmRecipeExampleID); n != 1 {
		t.Fatalf("recipe pattern %q names app=%s %d time(s), want exactly 1: the reader is told to substitute that App_ID", pattern, rdmRecipeExampleID, n)
	}
	// CompilePOSIX accepts POSIX ERE syntax only, so a Perl-ism such as \s or \b
	// — which GNU grep -E happens to accept and other greps do not — fails here.
	if _, err := regexp.CompilePOSIX(pattern); err != nil {
		t.Fatalf("recipe pattern %q is not portable POSIX ERE (grep -E): %v", pattern, err)
	}

	// The caveats 2.12 and F-089 require next to the recipe. Token-level, like
	// rdmChecks: rewording is free, dropping the fact is not.
	for _, token := range []string{"2>&1", "子串近似", "按键解析", "不完备"} {
		if !strings.Contains(sec.body, token) {
			t.Errorf("section %q is missing %q next to the per-App log recipe", sec.heading, token)
		}
	}

	lines := rdmRecipeLines(t)

	t.Run("README_recipe_agrees_with_key_parsing", func(t *testing.T) {
		mismatches, forgedHits := rdmRecipeMismatches(t, pattern, lines)
		for _, m := range mismatches {
			t.Errorf("README recipe %q: %s", pattern, m)
		}
		// The documented exception must really be exercised, or the equality
		// above proves less than it claims.
		if forgedHits == 0 {
			t.Error("fixture drift: no captured line carries the F-089 forged app_name, so the documented over-match is untested")
		}
	})

	// Each broken recipe must be rejected, and for the reason it was fixed.
	counterexamples := []struct {
		name, pattern string
		// probe / lineHas identify the mismatch that motivated the fix.
		probe, lineHas string
	}{
		{"no_delimiters_F-019", "app=" + rdmRecipeExampleID, "a", "app=ab "},
		{"word_boundary_as_grep_-w_F-097", "(^|[^[:alnum:]_])app=" + rdmRecipeExampleID + "([^[:alnum:]_]|$)", "a", "app=a-b "},
		{"right_delimiter_only_F-097", "app=" + rdmRecipeExampleID + "([[:space:]]|$)", "a", "greet_source=app=a"},
	}
	for _, ce := range counterexamples {
		t.Run("self_check_rejects_"+ce.name, func(t *testing.T) {
			mismatches, _ := rdmRecipeMismatches(t, ce.pattern, lines)
			want := "probe " + ce.probe + " "
			hit := false
			for _, m := range mismatches {
				if strings.HasPrefix(m, want) && strings.Contains(m, ce.lineHas) {
					hit = true
					break
				}
			}
			if !hit {
				t.Errorf("the judgement did not report the pattern %q selecting a line containing %q for probe %q; got %d mismatch(es): %q",
					ce.pattern, ce.lineHas, ce.probe, len(mismatches), mismatches)
			}
		})
	}
}

// rdmRecipeMismatches filters every line for every probe with pattern — the
// README's example App_ID replaced by the probe — and reports each (probe, line)
// pair where the verdict differs from key parsing, plus how many selected lines
// were F-089 forged-name hits. App_IDs use only [a-z0-9_-], none of which is an
// ERE metacharacter outside a bracket expression, so the substitution is the
// literal one README asks of the reader.
func rdmRecipeMismatches(t *testing.T, pattern string, lines []string) (mismatches []string, forgedHits int) {
	t.Helper()
	for _, probe := range rdmRecipeProbes {
		re, err := regexp.CompilePOSIX(strings.Replace(pattern, "app="+rdmRecipeExampleID, "app="+probe, 1))
		if err != nil {
			t.Fatalf("pattern %q for probe %q does not compile as POSIX ERE: %v", pattern, probe, err)
		}
		for _, line := range lines {
			owners := testutil.ParseLogFieldsMulti(line)["app"]
			attributed := slices.Contains(owners, probe)
			forged := len(owners) == 1 && rdmRecipeForged[owners[0]] == probe
			selected := re.MatchString(line)
			switch {
			case selected && forged:
				forgedHits++
			case selected != attributed:
				verdict := "selects"
				if !selected {
					verdict = "misses"
				}
				keys := strings.Join(owners, ",")
				if keys == "" {
					keys = "(none)"
				}
				mismatches = append(mismatches, "probe "+probe+" "+verdict+" a line whose app keys are "+keys+": "+line)
			}
		}
	}
	return mismatches, forgedHits
}

// rdmRecipeLines captures real production lines of every `app=` placement the
// recipe has to handle: after "config: " and "app ready: " (preceded by a
// space), at the very start of the entry (logBroadcastRecovery's format begins
// with the tag), inside a quoted app_name (F-089), and as the bare value of
// greet_source on the process-level line. It runs twice — with the capture's
// flag-less format and with log.LstdFlags, the date/time prefix production
// actually writes (main never calls log.SetFlags) — and returns both passes.
func rdmRecipeLines(t *testing.T) []string {
	t.Helper()

	// No global mail_domain, so the greeting host comes from the smallest
	// App_ID "a" and the global line ends in greet_source=app=a. "b" carries
	// the F-089 name (forging "a"); "a-b" a name with whitespace and a '-';
	// "a" and "ab" none, so `app=a` is followed directly by " platform=".
	fx := sumFixture{apps: []sumApp{
		{id: "ab", platform: config.PlatformFeishu, rawMailDomain: "mx.ab.example.com", larkAppID: "cli_rdmrecipe0000001", creds: sumCredsA},
		{id: "b", name: "ops app=a x", platform: config.PlatformLark, rawMailDomain: "mx.b.example.com", larkAppID: "cli_rdmrecipe0000002", creds: sumCredsB},
		{id: "a-b", name: "Team A-B", platform: config.PlatformLark, rawMailDomain: "mx.a-b.example.com", larkAppID: "cli_rdmrecipe0000003", creds: sumCredsC},
		{id: "a", platform: config.PlatformFeishu, rawMailDomain: "mx.a.example.com", larkAppID: "cli_rdmrecipe0000004", creds: sumCredsD},
	}}
	recovery := []db.BroadcastRecovery{{AppID: "a", Count: 1}, {AppID: "ab", Count: 2}, {AppID: "b", Count: 3}, {AppID: "old", Count: 4}}

	logs := testutil.CaptureLogs(t) // restores writer, flags and prefix on cleanup
	var all []string
	for _, flags := range []int{0, log.LstdFlags} {
		logs.Reset()
		log.SetFlags(flags)
		cfg := sumLoadConfig(t, fx)
		logAppSummaries(cfg)
		logGlobalSummary(cfg, nil)
		logBroadcastRecovery(cfg, recovery)

		got := logs.Lines()
		if len(got) != rdmRecipeLinesPerPass {
			t.Fatalf("fixture drift (flags=%d): captured %d line(s), want %d:\n\t%s", flags, len(got), rdmRecipeLinesPerPass, strings.Join(got, "\n\t"))
		}
		global := 0
		for _, line := range got {
			switch n := len(testutil.ParseLogFieldsMulti(line)["app"]); {
			case n > 1:
				t.Fatalf("fixture drift: a line carries %d app keys, so attribution by key parsing is itself ambiguous: %s", n, line)
			case n == 0:
				global++
				if src := testutil.ParseLogFields(line)["greet_source"]; src != "app=a" {
					t.Fatalf("fixture drift: the one line without an app key should be the global summary with greet_source=app=a, got greet_source=%q: %s", src, line)
				}
			}
		}
		if global != 1 {
			t.Fatalf("fixture drift: %d line(s) without an app key, want exactly the global summary:\n\t%s", global, strings.Join(got, "\n\t"))
		}
		all = append(all, got...)
	}
	return all
}
