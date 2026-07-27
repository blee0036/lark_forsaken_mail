package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeConfig writes body to a temp config file and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return p
}

// validConfig returns a complete, valid config JSON whose data_dir points at a
// fresh writable temp directory.
func validConfig(t *testing.T) string {
	t.Helper()
	dataDir := filepath.ToSlash(t.TempDir())
	return `{
	  "platform": "feishu",
	  "default_lang": "zh",
	  "data_dir": "` + dataDir + `",
	  "mailin": {"host": "0.0.0.0", "port": 25},
	  "mail_domain": "MX.Example.COM.",
	  "default_mail_domain": "Example.COM.",
	  "app_id": "cli_x",
	  "app_secret": "secret",
	  "admin_open_id": "ou_abc123"
	}`
}

func TestApplyDefault(t *testing.T) {
	if _, err := applyDefault(-1, 60); !errors.Is(err, errNegativeValue) {
		t.Errorf("applyDefault(-1,60) err = %v, want errNegativeValue", err)
	}
	if got, err := applyDefault(0, 60); err != nil || got != 60 {
		t.Errorf("applyDefault(0,60) = (%d,%v), want (60,nil)", got, err)
	}
	if got, err := applyDefault(5, 60); err != nil || got != 5 {
		t.Errorf("applyDefault(5,60) = (%d,%v), want (5,nil)", got, err)
	}
	if _, err := applyDefault64(-1, 100); !errors.Is(err, errNegativeValue) {
		t.Errorf("applyDefault64(-1,100) err = %v, want errNegativeValue", err)
	}
	if got, err := applyDefault64(0, 100); err != nil || got != 100 {
		t.Errorf("applyDefault64(0,100) = (%d,%v), want (100,nil)", got, err)
	}
	if got, err := applyDefault64(7, 100); err != nil || got != 7 {
		t.Errorf("applyDefault64(7,100) = (%d,%v), want (7,nil)", got, err)
	}
}

func TestLoadDefaultsAndNormalization(t *testing.T) {
	cfg, err := Load(writeConfig(t, validConfig(t)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// Omitted numeric fields resolve to defaults (requirement 10.6).
	if cfg.Limits.SMTPReadTimeoutSeconds != 60 || cfg.Limits.SMTPWriteTimeoutSeconds != 60 {
		t.Errorf("SMTP timeouts = %d/%d, want 60/60", cfg.Limits.SMTPReadTimeoutSeconds, cfg.Limits.SMTPWriteTimeoutSeconds)
	}
	if cfg.Limits.MaxRecipients != 100 || cfg.Limits.MaxAttachments != 20 || cfg.Limits.MaxCardBytes != 30000 {
		t.Errorf("count limits = %d/%d/%d, want 100/20/30000", cfg.Limits.MaxRecipients, cfg.Limits.MaxAttachments, cfg.Limits.MaxCardBytes)
	}
	if cfg.Limits.MaxMessageBytes != 25<<20 || cfg.Limits.MaxAttachmentBytes != 20<<20 {
		t.Errorf("byte limits = %d/%d, want %d/%d", cfg.Limits.MaxMessageBytes, cfg.Limits.MaxAttachmentBytes, 25<<20, 20<<20)
	}
	// Both domains are normalized (lowercased, trailing dot stripped) and stay
	// distinct: mail_domain is the MX host, default_mail_domain the allocation
	// parent.
	if cfg.MailDomain != "mx.example.com" {
		t.Errorf("MailDomain = %q, want %q", cfg.MailDomain, "mx.example.com")
	}
	if cfg.DefaultMailDomain != "example.com" {
		t.Errorf("DefaultMailDomain = %q, want %q", cfg.DefaultMailDomain, "example.com")
	}
}

// TestDefaultMailDomainFallsBackToMailDomain covers the backward-compatible
// path: a config that omits default_mail_domain allocates under mail_domain,
// exactly as it did before the two roles were split.
func TestDefaultMailDomainFallsBackToMailDomain(t *testing.T) {
	body := `{
	  "platform": "feishu", "default_lang": "zh", "data_dir": "` + filepath.ToSlash(t.TempDir()) + `",
	  "mail_domain": "MX.Example.COM.", "app_id": "a", "app_secret": "b"
	}`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MailDomain != "mx.example.com" {
		t.Errorf("MailDomain = %q, want %q", cfg.MailDomain, "mx.example.com")
	}
	if cfg.DefaultMailDomain != cfg.MailDomain {
		t.Errorf("DefaultMailDomain = %q, want fallback to MailDomain %q", cfg.DefaultMailDomain, cfg.MailDomain)
	}
}

// TestInvalidDefaultMailDomainRejected: default_mail_domain, when present, must
// be a valid host name — a bad value fails startup instead of silently falling
// back to mail_domain.
func TestInvalidDefaultMailDomainRejected(t *testing.T) {
	body := `{
	  "platform": "feishu", "default_lang": "zh", "data_dir": "` + filepath.ToSlash(t.TempDir()) + `",
	  "mail_domain": "mx.example.com", "default_mail_domain": "not a domain",
	  "app_id": "a", "app_secret": "b"
	}`
	if _, err := Load(writeConfig(t, body)); err == nil {
		t.Error("invalid default_mail_domain: want error, got nil")
	}
}

func TestExplicitZeroFallsBackToDefault(t *testing.T) {
	body := `{
	  "platform": "lark", "default_lang": "en", "data_dir": "` + filepath.ToSlash(t.TempDir()) + `",
	  "mail_domain": "example.com", "app_id": "a", "app_secret": "b",
	  "smtp_read_timeout_seconds": 0, "max_recipients": 0, "max_message_bytes": 0
	}`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Limits.SMTPReadTimeoutSeconds != 60 || cfg.Limits.MaxRecipients != 100 || cfg.Limits.MaxMessageBytes != 25<<20 {
		t.Errorf("explicit zero did not fall back to defaults: %+v", cfg.Limits)
	}
}

func TestEndpoints(t *testing.T) {
	feishu := &Config{Platform: PlatformFeishu}
	if got := feishu.APIBaseURL(); got != "https://open.feishu.cn" {
		t.Errorf("feishu APIBaseURL = %q", got)
	}
	if got := feishu.WSDomain(); got != "https://open.feishu.cn" {
		t.Errorf("feishu WSDomain = %q", got)
	}
	larkCfg := &Config{Platform: PlatformLark}
	if got := larkCfg.APIBaseURL(); got != "https://open.larksuite.com" {
		t.Errorf("lark APIBaseURL = %q", got)
	}
	if got := larkCfg.WSDomain(); got != "https://open.larksuite.com" {
		t.Errorf("lark WSDomain = %q", got)
	}
}

func TestDSN(t *testing.T) {
	cfg := &Config{dataDir: filepath.Join("some", "dir")}
	dsn := cfg.DSN()
	for _, want := range []string{"file:", "mail.db", "_pragma=foreign_keys(1)", "_pragma=busy_timeout(5000)", "_txlock=immediate"} {
		if !strings.Contains(dsn, want) {
			t.Errorf("DSN %q missing %q", dsn, want)
		}
	}
	if strings.Contains(dsn, "\\") {
		t.Errorf("DSN %q must use forward slashes", dsn)
	}
}

func TestDataDirPrecedence(t *testing.T) {
	cfgDir := t.TempDir()
	envDir := t.TempDir()
	t.Setenv("DATA_DIR", envDir)

	// config.data_dir wins over DATA_DIR.
	c := &Config{DataDir: cfgDir}
	got, err := c.resolveDataDir()
	if err != nil || got != cfgDir {
		t.Errorf("resolveDataDir with config dir = (%q,%v), want %q", got, err, cfgDir)
	}

	// DATA_DIR wins over "." when config.data_dir empty.
	c = &Config{}
	got, err = c.resolveDataDir()
	if err != nil || got != envDir {
		t.Errorf("resolveDataDir with env = (%q,%v), want %q", got, err, envDir)
	}

	// Neither set -> ".".
	os.Unsetenv("DATA_DIR")
	c = &Config{}
	got, err = c.resolveDataDir()
	if err != nil || got != "." {
		t.Errorf("resolveDataDir fallback = (%q,%v), want %q", got, err, ".")
	}
}

func TestLoadValidationErrors(t *testing.T) {
	dd := filepath.ToSlash(t.TempDir())
	base := func(overrides string) string {
		return `{"platform":"feishu","default_lang":"zh","data_dir":"` + dd + `","mail_domain":"example.com","app_id":"a","app_secret":"b"` + overrides + `}`
	}
	cases := []struct{ name, body string }{
		{"bad platform", `{"platform":"slack","default_lang":"zh","data_dir":"` + dd + `","mail_domain":"example.com","app_id":"a","app_secret":"b"}`},
		{"bad lang", `{"platform":"feishu","default_lang":"fr","data_dir":"` + dd + `","mail_domain":"example.com","app_id":"a","app_secret":"b"}`},
		{"empty app_id", `{"platform":"feishu","default_lang":"zh","data_dir":"` + dd + `","mail_domain":"example.com","app_id":"","app_secret":"b"}`},
		{"bad mail_domain", `{"platform":"feishu","default_lang":"zh","data_dir":"` + dd + `","mail_domain":"not a domain","app_id":"a","app_secret":"b"}`},
		{"port out of range", base(`,"mailin":{"port":70000}`)},
		{"negative timeout", base(`,"smtp_read_timeout_seconds":-1`)},
		{"upload pairing", base(`,"upload_url":"https://x"`)},
		{"bad admin", base(`,"admin_open_id":"bogus"`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, tc.body)); err == nil {
				t.Errorf("Load(%s) = nil error, want error", tc.name)
			}
		})
	}
}

func TestLoadMissingFileAndBadJSON(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Error("Load(missing) = nil error, want error")
	}
	if _, err := Load(writeConfig(t, "{not json")); err == nil {
		t.Error("Load(bad json) = nil error, want error")
	}
}
