package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/testutil"
)

// Paths this file asserts against, relative to ./cmd/bot (where the binary is
// built from). Both artifacts live at the repository root.
const (
	scShippedConfig = "../../config-simple.json"
	scDockerfile    = "../../Dockerfile"

	// scContainerConfigPath is the in-image config path requirements 16.8/16.9
	// freeze: the COPY destination of the shipped sample AND the path the
	// default CMD reads. Task 20.5 may rewrite the smoke scripts, but not this.
	scContainerConfigPath = "/app/config.json"
	// scContainerDataDir is the image's DATA_DIR, which makes the container's
	// database /data/mail.db.
	scContainerDataDir = "/data"
)

// scWantApps is requirement 3.10's shipped sample, App by App: exactly two
// App_Configs, `default` (whose App_ID is also the owner a migrated legacy
// database inherits) on feishu and `lark-global` on lark, so the sample
// demonstrates cross-platform co-hosting out of the box.
var scWantApps = []struct {
	id       string
	platform string
}{
	{id: config.DefaultAppID, platform: config.PlatformFeishu},
	{id: "lark-global", platform: config.PlatformLark},
}

// TestShippedConfigSimpleLoads is the Docker-free half of the task 18.11 Docker
// smoke test (requirements 14.2, 16.8). config-simple.json is COPYied verbatim
// into the image at /app/config.json (see Dockerfile) and is the file the default
// CMD reads, so the image "runs out of the box" ONLY if this exact shipped file
// parses AND validates. This locks in that premise: any future edit that makes
// the shipped sample fail config.Load — or makes it rely on the deprecated
// top-level fallback — is caught here in a plain `go test`, without needing
// Docker.
//
// It deliberately asserts nothing about credentials or connectivity: the
// placeholder credentials are EXPECTED to fail later at the WebSocket/credential
// stage. That second half — that the container progresses PAST config+DB init
// into the credential/network stage — is what scripts/docker-smoke-test.sh
// (and its .ps1 mirror) exercises against a real image.
func TestShippedConfigSimpleLoads(t *testing.T) {
	// Capture the global logger for the whole Load so requirement 3.11's
	// "no deprecation warning" claim can be judged by log level below. Hence no
	// t.Parallel() here.
	logs := testutil.CaptureLogs(t)

	// Mirror the container's DATA_DIR=/data wiring with a writable temp dir so
	// resolveDataDir never touches the working tree (config-simple.json sets
	// data_dir="", so Load falls back to the DATA_DIR env var).
	dataDir := t.TempDir()
	t.Setenv("DATA_DIR", dataDir)

	cfg, err := config.Load(scShippedConfig)
	if err != nil {
		t.Fatalf("shipped %s must pass config.Load so the image runs out of the box, got: %v",
			filepath.Base(scShippedConfig), err)
	}

	// ---- Requirement 3.10: the two documented Apps, exactly ----
	apps := cfg.Apps()
	if len(apps) != len(scWantApps) {
		t.Fatalf("len(cfg.Apps()) = %d, want %d; shipped sample must show exactly the %d documented Apps, got ids %v",
			len(apps), len(scWantApps), len(scWantApps), scAppIDs(apps))
	}
	// Apps() is sorted by App_ID, and scWantApps is written in that same order,
	// so the id set and the per-App platform can be asserted position by
	// position ("default" < "lark-global" bytewise).
	if got, want := scAppIDs(apps), scWantAppIDs(); !scEqualStrings(got, want) {
		t.Fatalf("App_ID set = %v, want exactly %v", got, want)
	}
	for i, want := range scWantApps {
		app := apps[i]
		if app.Platform != want.platform {
			t.Errorf("%s: platform = %q, want %q; the sample must demonstrate feishu and lark side by side",
				app.LogTag(), app.Platform, want.platform)
		}

		// A non-empty normalized domain pair proves validation actually ran,
		// not merely JSON parsing.
		if app.MailDomain == "" {
			t.Errorf("%s: mail_domain must normalize to a non-empty value", app.LogTag())
		}
		// The shipped sample must demonstrate the two roles as distinct values:
		// mail_domain is the MX target / SMTP greeting host, default_mail_domain
		// the parent domain quick-start allocates under.
		if app.DefaultMailDomain == "" {
			t.Errorf("%s: default_mail_domain must normalize to a non-empty value", app.LogTag())
		}
		if app.DefaultMailDomain == app.MailDomain {
			t.Errorf("%s: shipped sample has default_mail_domain == mail_domain (%q); it should show the two as separate domains",
				app.LogTag(), app.MailDomain)
		}

		// Requirement 3.10: an `ou_`-prefixed placeholder, so a reader can see
		// what shape the broadcast administrator's open_id has. Empty would
		// silently disable broadcasting for the App (requirement 2.7).
		if app.AdminOpenID == "" {
			t.Errorf("%s: admin_open_id must be a non-empty placeholder", app.LogTag())
		} else if !strings.HasPrefix(app.AdminOpenID, "ou_") {
			t.Errorf("%s: admin_open_id = %q, want an %q-prefixed placeholder",
				app.LogTag(), app.AdminOpenID, "ou_")
		}
	}

	// Requirement 3.10 / 13.8: the two Apps must carry different Lark_App_IDs.
	// Load already rejects a duplicate (platform, Lark_App_ID) pair, but these
	// two Apps sit on different platforms, so that check would pass even with
	// one credential pasted twice — assert the ids directly.
	if apps[0].LarkAppID == apps[1].LarkAppID {
		t.Errorf("both Apps share app_id %q; the sample must show one Lark application per App",
			apps[0].LarkAppID)
	}

	// ---- Requirement 3.11: zero deprecation warnings ----
	// Every App declares all of its own fields, so step S4 must inherit nothing
	// from the deprecated top level and no App_Config may carry a
	// Global_Config-only key. Both of those (and the legacy single-App synthesis)
	// are reported at warning level, so an empty warning set is the assertion —
	// judged by level, not by substring, which also means the informational
	// requirement 1.8 notice about the related default_mail_domain values
	// (example.com vs intl.example.com) cannot make this fail.
	if warnings := logs.Warnings(); len(warnings) != 0 {
		t.Errorf("loading the shipped sample emitted %d warning line(s), want 0: it must not rely on "+
			"the deprecated top-level fallback (requirement 3.11):\n%s",
			len(warnings), strings.Join(warnings, "\n"))
	}
	if errs := logs.Errors(); len(errs) != 0 {
		t.Errorf("loading the shipped sample emitted %d error line(s), want 0:\n%s",
			len(errs), strings.Join(errs, "\n"))
	}

	// ---- The container's /data/mail.db, expressed against the temp DATA_DIR ----
	dbPath := cfg.DBPath()
	if got := filepath.Base(dbPath); got != "mail.db" {
		t.Errorf("DBPath base = %q, want %q", got, "mail.db")
	}
	if got, want := filepath.Dir(dbPath), filepath.Clean(dataDir); got != want {
		t.Errorf("DBPath dir = %q, want the DATA_DIR %q: the DB must land in the mounted data "+
			"directory, which in the image makes it %s",
			got, want, scContainerDataDir+"/mail.db")
	}
}

// TestShippedConfigContainerContract freezes the container side of requirement
// 16.8: the shipped sample is COPYied to /app/config.json and the default CMD
// reads that exact path. TestShippedConfigSimpleLoads proves the *file* is
// loadable; without this, a Dockerfile edit could move the config elsewhere and
// the image would stop running out of the box while every Go test still passed.
func TestShippedConfigContainerContract(t *testing.T) {
	raw, err := os.ReadFile(scDockerfile)
	if err != nil {
		t.Fatalf("read %s: %v", scDockerfile, err)
	}
	lines := scInstructions(string(raw))

	// The sample must be copied to the path the CMD reads.
	copies := scInstructionsNamed(lines, "COPY")
	shipped := filepath.Base(scShippedConfig)
	found := false
	for _, line := range copies {
		if strings.Contains(line, shipped) && strings.Contains(line, scContainerConfigPath) {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no COPY instruction ships %s to %s; the image must carry the sample config at the "+
			"path its default CMD reads (requirement 16.8). COPY lines:\n%s",
			shipped, scContainerConfigPath, strings.Join(copies, "\n"))
	}

	// Exactly one CMD is in effect (a second would silently override the first),
	// and it must still point at the frozen config path.
	cmds := scInstructionsNamed(lines, "CMD")
	if len(cmds) != 1 {
		t.Fatalf("got %d CMD instruction(s), want exactly 1:\n%s", len(cmds), strings.Join(cmds, "\n"))
	}
	if !strings.Contains(cmds[0], scContainerConfigPath) {
		t.Errorf("default CMD = %q, want it to keep reading %s (requirement 16.8)",
			cmds[0], scContainerConfigPath)
	}
	if !strings.Contains(cmds[0], "-config") {
		t.Errorf("default CMD = %q, want it to pass the config path via the -config flag", cmds[0])
	}

	// DATA_DIR is what turns TestShippedConfigSimpleLoads' DBPath assertion into
	// the image's /data/mail.db.
	if !scHasInstruction(lines, "ENV", "DATA_DIR="+scContainerDataDir) {
		t.Errorf("no `ENV DATA_DIR=%s` instruction; the SQLite database must land in the declared "+
			"volume, i.e. at %s", scContainerDataDir, scContainerDataDir+"/mail.db")
	}
}

// scAppIDs lists the App_IDs of apps in the order Apps() returned them.
func scAppIDs(apps []config.App) []string {
	out := make([]string, 0, len(apps))
	for _, app := range apps {
		out = append(out, app.ID)
	}
	return out
}

// scWantAppIDs is the expected App_ID set in Apps()' ascending order.
func scWantAppIDs() []string {
	out := make([]string, 0, len(scWantApps))
	for _, want := range scWantApps {
		out = append(out, want.id)
	}
	sort.Strings(out)
	return out
}

// scEqualStrings compares two string slices element by element.
func scEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// scInstructions returns the Dockerfile's instruction lines: comments and blank
// lines are dropped and a trailing-backslash continuation is folded into the
// instruction it belongs to, so a multi-line CMD is still matched as one line.
func scInstructions(content string) []string {
	var out []string
	var pending string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if pending == "" && (line == "" || strings.HasPrefix(line, "#")) {
			continue
		}
		if strings.HasSuffix(line, "\\") {
			pending += strings.TrimSpace(strings.TrimSuffix(line, "\\")) + " "
			continue
		}
		out = append(out, strings.TrimSpace(pending+line))
		pending = ""
	}
	if pending != "" {
		out = append(out, strings.TrimSpace(pending))
	}
	return out
}

// scInstructionsNamed selects the instructions whose keyword is name (compared
// case-insensitively, as Docker does).
func scInstructionsNamed(lines []string, name string) []string {
	var out []string
	for _, line := range lines {
		keyword, _, ok := strings.Cut(line, " ")
		if ok && strings.EqualFold(keyword, name) {
			out = append(out, line)
		}
	}
	return out
}

// scHasInstruction reports whether some `name ...` instruction contains want.
func scHasInstruction(lines []string, name, want string) bool {
	for _, line := range scInstructionsNamed(lines, name) {
		if strings.Contains(line, want) {
			return true
		}
	}
	return false
}
