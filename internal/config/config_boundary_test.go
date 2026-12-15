package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// configJSON builds a complete, valid config JSON with an explicit data_dir and
// an arbitrary trailing fragment (e.g. `,"max_recipients":0`). It is the shared
// fixture for the numeric-boundary and data-dir tests below.
func configJSON(t *testing.T, dataDir, extra string) string {
	t.Helper()
	return `{
	  "platform": "feishu",
	  "default_lang": "zh",
	  "data_dir": "` + dataDir + `",
	  "mail_domain": "example.com",
	  "app_id": "cli_x",
	  "app_secret": "secret"` + extra + `
	}`
}

// baseConfigWith returns a valid config whose data_dir is a fresh writable temp
// dir, with extra appended inside the top-level object.
func baseConfigWith(t *testing.T, extra string) string {
	t.Helper()
	return configJSON(t, filepath.ToSlash(t.TempDir()), extra)
}

// numField describes one defaulted numeric config field for the
// omitted/zero/negative matrix (requirement 10.6). pos is a distinct positive
// value used to detect field mis-wiring (e.g. two fields sharing a default).
type numField struct {
	key string
	def int64
	pos int64
	get func(*Config) int64
}

func numFields() []numField {
	return []numField{
		{"smtp_read_timeout_seconds", 60, 15, func(c *Config) int64 { return int64(c.Limits.SMTPReadTimeoutSeconds) }},
		{"smtp_write_timeout_seconds", 60, 25, func(c *Config) int64 { return int64(c.Limits.SMTPWriteTimeoutSeconds) }},
		{"max_recipients", 100, 7, func(c *Config) int64 { return int64(c.Limits.MaxRecipients) }},
		{"max_message_bytes", 25 << 20, 123456, func(c *Config) int64 { return c.Limits.MaxMessageBytes }},
		{"max_attachment_bytes", 20 << 20, 67890, func(c *Config) int64 { return c.Limits.MaxAttachmentBytes }},
		{"max_attachments", 20, 3, func(c *Config) int64 { return int64(c.Limits.MaxAttachments) }},
		{"max_card_bytes", 30000, 4096, func(c *Config) int64 { return int64(c.Limits.MaxCardBytes) }},
		{"max_connections", 100, 37, func(c *Config) int64 { return int64(c.Limits.MaxConnections) }},
		{"max_connections_per_ip", 10, 4, func(c *Config) int64 { return int64(c.Limits.MaxConnectionsPerIP) }},
	}
}

// TestLoadNumericExplicitZeroResolvesToDefault covers case (b) of requirement
// 10.6 for EVERY defaulted numeric field: an explicit 0 in the JSON resolves to
// the documented default (never stays 0). This is the go-smtp "0 == no timeout"
// bug-condition guard for the SMTP timeouts, and consistent semantics for the
// remaining limits.
func TestLoadNumericExplicitZeroResolvesToDefault(t *testing.T) {
	for _, f := range numFields() {
		t.Run(f.key, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, baseConfigWith(t, `,"`+f.key+`": 0`)))
			if err != nil {
				t.Fatalf("Load(%s=0): %v", f.key, err)
			}
			if got := f.get(cfg); got != f.def {
				t.Errorf("%s explicit 0 = %d, want default %d", f.key, got, f.def)
			}
		})
	}
}

// TestLoadNumericPositiveUsedAsIs verifies a positive value is used verbatim and
// lands in the correct Limits field. Distinct per-field values catch mis-wiring
// between fields that happen to share a default (e.g. the two SMTP timeouts).
func TestLoadNumericPositiveUsedAsIs(t *testing.T) {
	for _, f := range numFields() {
		t.Run(f.key, func(t *testing.T) {
			body := baseConfigWith(t, `,"`+f.key+`": `+strconv.FormatInt(f.pos, 10))
			cfg, err := Load(writeConfig(t, body))
			if err != nil {
				t.Fatalf("Load(%s=%d): %v", f.key, f.pos, err)
			}
			if got := f.get(cfg); got != f.pos {
				t.Errorf("%s positive = %d, want %d (field mis-wired?)", f.key, got, f.pos)
			}
			// Every OTHER field must still hold its default: setting one field
			// must not perturb the others.
			for _, other := range numFields() {
				if other.key == f.key {
					continue
				}
				if got := other.get(cfg); got != other.def {
					t.Errorf("setting %s changed %s to %d, want default %d", f.key, other.key, got, other.def)
				}
			}
		})
	}
}

// TestLoadNumericNegativeIsStartupError covers case (c) of requirement 10.6 for
// EVERY defaulted numeric field: a negative value is a fatal startup error
// wrapping errNegativeValue.
func TestLoadNumericNegativeIsStartupError(t *testing.T) {
	for _, f := range numFields() {
		t.Run(f.key, func(t *testing.T) {
			_, err := Load(writeConfig(t, baseConfigWith(t, `,"`+f.key+`": -1`)))
			if err == nil {
				t.Fatalf("%s = -1: Load returned nil error, want startup error", f.key)
			}
			if !errors.Is(err, errNegativeValue) {
				t.Errorf("%s = -1: err = %v, want errors.Is(_, errNegativeValue)", f.key, err)
			}
		})
	}
}

// TestSMTPTimeoutsNeverZero is the explicit requirement 10.6 bug-condition
// guard: go-smtp treats a 0 ReadTimeout/WriteTimeout as "no timeout", so both an
// omitted and an explicit-0 config MUST resolve to a strictly positive value.
func TestSMTPTimeoutsNeverZero(t *testing.T) {
	cases := map[string]string{
		"omitted":    "",
		"explicit 0": `,"smtp_read_timeout_seconds":0,"smtp_write_timeout_seconds":0`,
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, baseConfigWith(t, extra)))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Limits.SMTPReadTimeoutSeconds <= 0 || cfg.Limits.SMTPWriteTimeoutSeconds <= 0 {
				t.Errorf("SMTP timeouts must be > 0 (go-smtp treats 0 as no timeout), got read=%d write=%d",
					cfg.Limits.SMTPReadTimeoutSeconds, cfg.Limits.SMTPWriteTimeoutSeconds)
			}
		})
	}
}

// TestResolveDataDirCreatesMissingDir verifies Load creates a not-yet-existing
// (nested) data directory via MkdirAll and roots the DB file under it
// (requirement 10.4).
func TestResolveDataDirCreatesMissingDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "sub", "nested")
	cfg, err := Load(writeConfig(t, configJSON(t, filepath.ToSlash(missing), "")))
	if err != nil {
		t.Fatalf("Load with missing data dir: %v", err)
	}
	if info, err := os.Stat(missing); err != nil || !info.IsDir() {
		t.Fatalf("data dir was not created: stat err=%v", err)
	}
	if want := filepath.Join(missing, "mail.db"); cfg.DBPath() != want {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath(), want)
	}
}

// TestResolveDataDirParentIsFileFails covers the "unusable data dir -> startup
// error" branch on ALL platforms: when a path component is a regular file,
// MkdirAll fails and Load must return an error (requirement 10.4).
func TestResolveDataDirParentIsFileFails(t *testing.T) {
	f := filepath.Join(t.TempDir(), "iamafile")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	bad := filepath.Join(f, "sub") // parent "iamafile" is not a directory
	if _, err := Load(writeConfig(t, configJSON(t, filepath.ToSlash(bad), ""))); err == nil {
		t.Error("Load with unusable data dir (parent is a file) = nil error, want startup error")
	}
}

// TestResolveDataDirNotWritable verifies a non-writable data dir fails the
// startup write-probe (requirement 10.4). Directory permission bits are not
// reliably enforced on Windows, and root bypasses them, so those cases are
// skipped with a clear reason; the check runs on Linux CI.
func TestResolveDataDirNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory write-permission bits are not reliably enforced on Windows; covered on Linux CI")
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses directory permission checks")
	}
	dir := filepath.Join(t.TempDir(), "readonly")
	if err := os.Mkdir(dir, 0o555); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Restore write permission so the parent TempDir cleanup can remove it.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	c := &Config{DataDir: dir}
	if _, err := c.resolveDataDir(); err == nil {
		t.Error("resolveDataDir on non-writable dir = nil error, want startup error")
	}
}

// TestDSNAndDBPathUseResolvedDataDir ties the DSN and DB path to the data
// directory resolved during Load and asserts the per-connection PRAGMAs
// (requirement 11.2 / 10.4): foreign_keys, busy_timeout, and _txlock=immediate.
func TestDSNAndDBPathUseResolvedDataDir(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := Load(writeConfig(t, configJSON(t, filepath.ToSlash(dataDir), "")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantDB := filepath.Join(dataDir, "mail.db")
	if cfg.DBPath() != wantDB {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath(), wantDB)
	}
	dsn := cfg.DSN()
	wantPrefix := "file:" + filepath.ToSlash(wantDB) + "?"
	if !strings.HasPrefix(dsn, wantPrefix) {
		t.Errorf("DSN = %q, want prefix %q", dsn, wantPrefix)
	}
	for _, frag := range []string{"_pragma=foreign_keys(1)", "_pragma=busy_timeout(5000)", "_txlock=immediate"} {
		if !strings.Contains(dsn, frag) {
			t.Errorf("DSN %q missing %q", dsn, frag)
		}
	}
	if strings.Contains(dsn, "\\") {
		t.Errorf("DSN %q must be slash-normalized (valid file: URI on Windows)", dsn)
	}
}

// TestLoadUploadPairing exercises the both-or-neither rule for the optional HTML
// upload endpoint (requirement 10.5), including both positive pairings.
func TestLoadUploadPairing(t *testing.T) {
	cases := []struct {
		name    string
		extra   string
		wantErr bool
	}{
		{"neither set", "", false},
		{"both set", `,"upload_url":"https://x","upload_token":"t"`, false},
		{"url only", `,"upload_url":"https://x"`, true},
		{"token only", `,"upload_token":"t"`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, baseConfigWith(t, tc.extra)))
			if tc.wantErr && err == nil {
				t.Errorf("upload pairing %q: want error, got nil", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("upload pairing %q: want nil error, got %v", tc.name, err)
			}
			// The accepted pair lands on the App snapshot, which is what the
			// upload client reads.
			if tc.name == "both set" {
				if app := cfg.Apps()[0]; app.UploadURL != "https://x" || app.UploadToken.Reveal() != "t" || !app.HasUpload() {
					t.Errorf("Apps()[0] upload = %q/%q (HasUpload %t), want https://x/t and true",
						app.UploadURL, app.UploadToken.Reveal(), app.HasUpload())
				}
			}
		})
	}
}

// TestLoadCredentialAndAdminValidation covers the credential/admin shape checks
// not already exercised: empty app_secret is rejected, an empty admin_open_id is
// permitted (broadcast admin optional), and a well-formed ou_ id is accepted
// (requirement 10.5).
func TestLoadCredentialAndAdminValidation(t *testing.T) {
	dd := filepath.ToSlash(t.TempDir())
	// Empty app_secret is rejected (companion to the existing empty app_id case).
	emptySecret := `{"platform":"feishu","default_lang":"zh","data_dir":"` + dd +
		`","mail_domain":"example.com","app_id":"a","app_secret":""}`
	if _, err := Load(writeConfig(t, emptySecret)); err == nil {
		t.Error("empty app_secret: want error, got nil")
	}
	// Empty admin_open_id is allowed; the App simply has no broadcast admin.
	cfg, err := Load(writeConfig(t, baseConfigWith(t, "")))
	if err != nil {
		t.Fatalf("empty admin_open_id should be allowed: %v", err)
	}
	if app := cfg.Apps()[0]; app.AdminOpenID != "" || app.HasAdmin() {
		t.Errorf("Apps()[0] admin = %q (HasAdmin %t), want unset", app.AdminOpenID, app.HasAdmin())
	}
	// A well-formed ou_ admin id is accepted and lands on the App snapshot.
	cfg, err = Load(writeConfig(t, baseConfigWith(t, `,"admin_open_id":"ou_1234567890"`)))
	if err != nil {
		t.Fatalf("valid admin_open_id rejected: %v", err)
	}
	if app := cfg.Apps()[0]; app.AdminOpenID != "ou_1234567890" || !app.HasAdmin() {
		t.Errorf("Apps()[0] admin = %q (HasAdmin %t), want %q and true",
			app.AdminOpenID, app.HasAdmin(), "ou_1234567890")
	}
}
