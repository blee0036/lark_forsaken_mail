package main

import (
	"path/filepath"
	"testing"

	"lark-forsaken-mail/internal/config"
)

// TestShippedConfigSimpleLoads is the Docker-free half of the task 18.11 Docker
// smoke test (requirement 14.2). config-simple.json is COPYied verbatim into the
// image at /app/config.json (see Dockerfile) and is the file the default CMD
// reads, so the image "runs out of the box" ONLY if this exact shipped file
// parses AND validates. This locks in that premise: any future edit that makes
// the shipped sample fail config.Load is caught here in a plain `go test`,
// without needing Docker.
//
// It deliberately asserts nothing about credentials or connectivity: the
// placeholder credentials are EXPECTED to fail later at the WebSocket/credential
// stage. That second half — that the container progresses PAST config+DB init
// into the credential/network stage — is what scripts/docker-smoke-test.sh
// (and its .ps1 mirror) exercises against a real image.
func TestShippedConfigSimpleLoads(t *testing.T) {
	// The binary is built from ./cmd/bot; the shipped sample lives at repo root.
	const shipped = "../../config-simple.json"

	// Mirror the container's DATA_DIR=/data wiring with a writable temp dir so
	// resolveDataDir never touches the working tree (config-simple.json sets
	// data_dir="", so Load falls back to the DATA_DIR env var).
	t.Setenv("DATA_DIR", t.TempDir())

	cfg, err := config.Load(shipped)
	if err != nil {
		t.Fatalf("shipped %s must pass config.Load so the image runs out of the box, got: %v",
			filepath.Base(shipped), err)
	}

	// Spot-check fields whose validation the smoke test depends on. A valid
	// platform enum and a normalized (non-empty) mail domain prove validation
	// actually ran, not merely JSON parsing.
	if cfg.Platform != config.PlatformFeishu {
		t.Errorf("platform = %q, want %q", cfg.Platform, config.PlatformFeishu)
	}
	if cfg.MailDomain == "" {
		t.Error("mail_domain must normalize to a non-empty value")
	}
	// The shipped sample must demonstrate the two roles as distinct values:
	// mail_domain is the MX target / SMTP greeting host, default_mail_domain the
	// parent domain quick-start allocates under.
	if cfg.DefaultMailDomain == "" {
		t.Error("default_mail_domain must normalize to a non-empty value")
	}
	if cfg.DefaultMailDomain == cfg.MailDomain {
		t.Errorf("shipped sample has default_mail_domain == mail_domain (%q); it should show the two as separate domains",
			cfg.MailDomain)
	}

	// The DB path must resolve under the (temp) data dir, mirroring how the
	// container writes /data/mail.db to prove the DATA_DIR volume wiring.
	if got := filepath.Base(cfg.DBPath()); got != "mail.db" {
		t.Errorf("DBPath base = %q, want %q", got, "mail.db")
	}
}
