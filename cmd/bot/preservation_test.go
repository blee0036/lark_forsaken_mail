package main

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Property 2: Preservation — the README contract and the container smoke
// scripts (multi-app-support-remediation)
// ---------------------------------------------------------------------------
//
// Tasks 5.11 / 5.6 and the E-wave edit README.md (the per-App log recipe, the
// migration-summary key names, a new container smoke-test section) and the header
// comments of the two smoke scripts. Requirements 3.37 and 3.38 say those edits
// must leave two things alone:
//
//	3.37 the eleven acceptance criteria 16.1-16.8 / 16.10-16.12 keep their
//	     rdmChecks subtests, and each one's README section keeps existing;
//	3.38 the two smoke scripts keep their EXECUTABLE contract — run the shipped
//	     `apps`-array config, do not override /app/config.json, do not override
//	     the image's default CMD.
//
// Everything below was OBSERVED on the unfixed workspace. The script assertions
// are deliberately about the docker invocation rather than about the prose:
// task 2.50 rewrites the header comments on purpose, so pinning comment text
// would pin the wrong thing.
//
// Every identifier added here is prefixed `pres`.
//
// Requirements: 3.37, 3.38

// ---------------------------------------------------------------------------
// 3.37 — the README check census
// ---------------------------------------------------------------------------

// presRdmRequirements are the eleven acceptance criteria whose README obligations
// rdmChecks carries. Requirement 3.37 names them explicitly: 16.1-16.8 plus
// 16.10-16.12.
var presRdmRequirements = []string{
	"16.1", "16.2", "16.3", "16.4", "16.5", "16.6", "16.7", "16.8",
	"16.10", "16.11", "16.12",
}

// presRdmCheckCount is the number of rdmChecks entries observed on the unfixed
// workspace: fourteen checks across the eleven criteria (16.1, 16.2 and 16.3 each
// carry two). It is asserted as a FLOOR, so the E-wave may add a check for the new
// container smoke-test section without touching this file.
const presRdmCheckCount = 14

// TestPresReadmeCheckCensusIsUnchanged pins requirement 3.37: no acceptance
// criterion may lose its README check, and every check's section must still be
// findable in the document.
//
// Locating the section is the load-bearing half: TestRdmReadmeCoversRequirement16
// t.Fatals when a section is missing, so a README reorganization that dropped one
// would be reported as a single failing subtest. This states the same fact as a
// census, which is what makes "all eleven are still covered" checkable in one
// place.
func TestPresReadmeCheckCensusIsUnchanged(t *testing.T) {
	if len(rdmChecks) < presRdmCheckCount {
		t.Errorf("rdmChecks holds %d check(s), want at least the %d observed on the baseline:"+
			" a README obligation was deleted rather than added to (requirement 3.37)",
			len(rdmChecks), presRdmCheckCount)
	}

	// A check may name more than one criterion ("16.6/5.11"); every 16.x token it
	// names counts as coverage of that criterion.
	covered := map[string]bool{}
	for _, c := range rdmChecks {
		for _, tok := range strings.Split(c.req, "/") {
			covered[strings.TrimSpace(tok)] = true
		}
	}
	for _, req := range presRdmRequirements {
		if !covered[req] {
			t.Errorf("requirement %s no longer has an rdmChecks entry: its README obligation"+
				" stopped being checked (requirement 3.37)", req)
		}
	}

	// Each check's section must still resolve, so none of the eleven passes by
	// pointing at a heading that no longer exists.
	sections := rdmSections(rdmDoc(t))
	for _, c := range rdmChecks {
		if _, ok := rdmFindSection(sections, c.section); !ok {
			t.Errorf("requirement %s (%s): README has no section whose heading contains %q",
				c.req, c.name, c.section)
		}
	}
}

// ---------------------------------------------------------------------------
// 3.38 — the smoke scripts' executable contract
// ---------------------------------------------------------------------------

// presSmokeScript is one of the two container smoke scripts, with the
// shell-specific details of how its docker invocation is written.
type presSmokeScript struct {
	name string
	path string
	// continuation is the character that continues a command on the next line.
	continuation string
	// imageToken is how the script spells the image tag as the final argument of
	// `docker run`.
	imageToken string
	// appsToken is how the script reads the config's `apps` array.
	appsToken string
}

var presSmokeScripts = []presSmokeScript{
	{
		name:         "docker-smoke-test.sh",
		path:         "../../scripts/docker-smoke-test.sh",
		continuation: `\`,
		imageToken:   `"${IMAGE_TAG}"`,
		appsToken:    "APP_IDS",
	},
	{
		name:         "docker-smoke-test.ps1",
		path:         "../../scripts/docker-smoke-test.ps1",
		continuation: "`",
		imageToken:   "$ImageTag",
		appsToken:    "$cfgJson.apps",
	},
}

// presShippedConfig is the sample the scripts mount. It is the same file
// smoke_config_test.go loads; here only its SHAPE matters — that it is the
// multi-App format the scripts claim to exercise.
const presShippedConfig = "../../config-simple.json"

// TestPresShippedSampleIsStillTheAppsArrayFormat keeps the script assertions below
// from being vacuous: "runs the new-format config" only means something while the
// shipped sample really carries a non-empty top-level `apps` array.
func TestPresShippedSampleIsStillTheAppsArrayFormat(t *testing.T) {
	raw, err := os.ReadFile(presShippedConfig)
	if err != nil {
		t.Fatalf("read %s: %v", presShippedConfig, err)
	}
	var doc struct {
		Apps []struct {
			ID string `json:"id"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal %s: %v", presShippedConfig, err)
	}
	if len(doc.Apps) == 0 {
		t.Fatalf("%s no longer declares a top-level `apps` array; both smoke scripts read the"+
			" App_IDs out of it (requirement 3.38)", presShippedConfig)
	}
	ids := make([]string, 0, len(doc.Apps))
	for _, a := range doc.Apps {
		if a.ID == "" {
			t.Errorf("%s has an apps[] entry without an id; the scripts derive the expected"+
				" startup evidence from those ids", presShippedConfig)
		}
		ids = append(ids, a.ID)
	}
	sort.Strings(ids)
	t.Logf("%s declares %d App(s): %v", presShippedConfig, len(ids), ids)
}

// TestPresSmokeScriptsKeepTheirExecutableContract pins requirement 3.38 for both
// scripts:
//
//	① the shipped multi-App sample is what gets mounted;
//	② it is mounted at the frozen in-image path /app/config.json;
//	③ the data volume is still mounted, so the DATA_DIR wiring stays under test;
//	④ the ENTRYPOINT is not overridden;
//	⑤ nothing follows the image tag, i.e. the image's default CMD is not
//	   overridden either — the first thing after the tag is a redirection.
//
// ⑤ is the assertion that would otherwise be argued from a comment. Reading it off
// the invocation is what makes it survive task 2.50's comment rewrite.
//
// Every check reads the script's CODE only (presCodeOnly): a header comment that
// quotes a compliant `docker run` line — the natural shape of the usage notes 2.50
// asks for — must not stand in for the real invocation, and a comment that names
// config-simple.json must not stand in for the code that mounts it (Finding F-130).
func TestPresSmokeScriptsKeepTheirExecutableContract(t *testing.T) {
	for _, s := range presSmokeScripts {
		t.Run(s.name, func(t *testing.T) {
			raw, err := os.ReadFile(s.path)
			if err != nil {
				t.Fatalf("read %s: %v", s.path, err)
			}
			body := presCodeOnly(string(raw))

			// ① the shipped sample, and the apps array read out of it.
			if !strings.Contains(body, "config-simple.json") {
				t.Errorf("%s no longer references config-simple.json: it would not be running the"+
					" shipped multi-App sample", s.name)
			}
			if !strings.Contains(body, s.appsToken) {
				t.Errorf("%s no longer reads the config's apps[] entries (expected %q): the"+
					" per-App startup evidence check is what proves the whole array was consumed",
					s.name, s.appsToken)
			}

			run, ok := presDockerRunLine(body, s.continuation)
			if !ok {
				t.Fatalf("%s has no `docker run` invocation left to judge", s.name)
			}

			// ② the frozen in-image config path.
			if !strings.Contains(run, ":/app/config.json") {
				t.Errorf("%s: docker run no longer mounts the config at /app/config.json"+
					" (requirement 3.38):\n\t%s", s.name, run)
			}
			// ③ the data volume.
			if !strings.Contains(run, ":/data") {
				t.Errorf("%s: docker run no longer mounts the /data volume:\n\t%s", s.name, run)
			}
			// ④ no entrypoint override.
			if strings.Contains(run, "--entrypoint") {
				t.Errorf("%s: docker run overrides the image ENTRYPOINT, so the image is no longer"+
					" what is under test (requirement 3.38):\n\t%s", s.name, run)
			}
			// ⑤ no command override: the image tag is the last argument.
			idx := strings.Index(run, s.imageToken)
			if idx < 0 {
				t.Fatalf("%s: docker run no longer passes the image tag as %q:\n\t%s",
					s.name, s.imageToken, run)
			}
			tail := strings.TrimLeft(run[idx+len(s.imageToken):], " \t")
			if !presIsRedirection(tail) {
				t.Errorf("%s: docker run passes %q after the image tag, which would override the"+
					" image's default CMD (requirement 3.38):\n\t%s", s.name, tail, run)
			}
		})
	}

	// Self-check (F-130): each synthetic script quotes a compliant invocation in a
	// comment while its real invocation overrides the default CMD. On the raw text
	// the comment is what presDockerRunLine finds — the blind spot; on the code-only
	// view it must find the real invocation, which ⑤ then rejects.
	t.Run("comments never stand in for the invocation", func(t *testing.T) {
		for _, c := range []struct {
			name, continuation, imageToken, body string
		}{
			{
				name: "bash", continuation: `\`, imageToken: `"${IMAGE_TAG}"`,
				body: "#!/usr/bin/env bash\n" +
					"# Usage: mounts the shipped config-simple.json, e.g.\n" +
					"#   docker run -d --name demo -v \"$(pwd)/config.json:/app/config.json:ro\" -v \"$(pwd)/data:/data\" \"${IMAGE_TAG}\"\n" +
					"docker run -d --name real \\\n" +
					"  -v \"$(pwd)/config.json:/app/config.json:ro\" \\\n" +
					"  -v \"$(pwd)/data:/data\" \\\n" +
					"  \"${IMAGE_TAG}\" ./bot -config /tmp/other.json >/dev/null\n",
			},
			{
				name: "powershell", continuation: "`", imageToken: "$ImageTag",
				body: "<#\n.EXAMPLE\n" +
					"    docker run -d --name demo -v \"${PWD}/config.json:/app/config.json:ro\" -v \"${PWD}/data:/data\" $ImageTag\n" +
					"    (mounts the shipped config-simple.json)\n" +
					"#>\n" +
					"# docker run -d --name demo-line -v \"${PWD}/config.json:/app/config.json:ro\" -v \"${PWD}/data:/data\" $ImageTag\n" +
					"& docker run -d --name real `\n" +
					"    -v \"${PWD}/config.json:/app/config.json:ro\" `\n" +
					"    -v \"${PWD}/data:/data\" `\n" +
					"    $ImageTag ./bot 2>&1\n",
			},
		} {
			if raw, ok := presDockerRunLine(c.body, c.continuation); !ok || !strings.Contains(raw, "--name demo ") {
				t.Errorf("%s: on the raw text the comment's invocation should be found first (the blind spot"+
					" this guards against), got %q", c.name, raw)
			}
			code := presCodeOnly(c.body)
			if strings.Contains(code, "demo") || strings.Contains(code, "config-simple.json") {
				t.Errorf("%s: presCodeOnly kept comment text:\n%s", c.name, code)
			}
			run, ok := presDockerRunLine(code, c.continuation)
			if !ok || !strings.Contains(run, "--name real ") {
				t.Errorf("%s: the code-only view does not surface the real invocation, got %q", c.name, run)
				continue
			}
			idx := strings.Index(run, c.imageToken)
			if idx < 0 || presIsRedirection(strings.TrimLeft(run[idx+len(c.imageToken):], " \t")) {
				t.Errorf("%s: ⑤ accepted a real invocation that overrides the default CMD: %q", c.name, run)
			}
		}
	})
}

// presCodeOnly returns body without what bash and PowerShell treat as comments:
// whole lines whose first non-blank character is `#` (the shebang included) and
// PowerShell `<# … #>` block comments. Both scripts keep their comments on lines of
// their own, so dropping whole lines is exact for them. Trailing comments are left
// in place — telling one apart from a `#` inside a string or `${#…}` needs a shell
// parser — and neither script has one that mentions docker.
func presCodeOnly(body string) string {
	var code []string
	inBlock := false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		switch {
		case inBlock:
			inBlock = !strings.Contains(trimmed, "#>")
		case strings.HasPrefix(trimmed, "<#"):
			inBlock = !strings.Contains(trimmed[len("<#"):], "#>")
		case strings.HasPrefix(trimmed, "#"):
		default:
			code = append(code, line)
		}
	}
	return strings.Join(code, "\n")
}

// presDockerRunLine returns the script's `docker run` invocation as one line, with
// continuation-character line breaks folded away, so a multi-line invocation can be
// judged as a single command.
func presDockerRunLine(body, continuation string) (string, bool) {
	var folded []string
	var pending string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if strings.HasSuffix(line, continuation) {
			pending += strings.TrimSpace(strings.TrimSuffix(line, continuation)) + " "
			continue
		}
		folded = append(folded, strings.TrimSpace(pending+line))
		pending = ""
	}
	if pending != "" {
		folded = append(folded, strings.TrimSpace(pending))
	}
	for _, line := range folded {
		// Skip the usage / documentation mentions: only a real invocation has
		// both the subcommand and an argument list.
		if strings.Contains(line, "docker run ") && strings.Contains(line, "--name") {
			return line, true
		}
	}
	return "", false
}

// presIsRedirection reports whether tail starts a redirection rather than another
// argument — i.e. whether the image tag really was the last thing handed to the
// container. `>`, `2>`, `1>` and `2>&1` all count; anything else is an argument
// that the container would receive as its command.
func presIsRedirection(tail string) bool {
	switch {
	case tail == "":
		return true
	case strings.HasPrefix(tail, ">"):
		return true
	case len(tail) >= 2 && tail[0] >= '0' && tail[0] <= '9' && tail[1] == '>':
		return true
	default:
		return false
	}
}
