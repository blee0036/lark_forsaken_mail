package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"

	"lark-forsaken-mail/internal/normalize"
)

// Supported platform and language enum values.
const (
	// PlatformFeishu selects the mainland Feishu open-platform endpoints.
	PlatformFeishu = "feishu"
	// PlatformLark selects the international Lark (larksuite.com) endpoints.
	PlatformLark = "lark"

	// LangEN is the English locale identifier.
	LangEN = "en"
	// LangZH is the Simplified Chinese locale identifier.
	LangZH = "zh"
)

// Default SMTP listener values (requirement 1.1: 0.0.0.0:25).
const (
	defaultMailinHost = "0.0.0.0"
	defaultMailinPort = 25
)

// Default values applied to numeric configuration fields when the field is
// omitted or explicitly set to 0 (requirement 10.6). Only negative values are
// rejected at load time; 0/omitted always resolve to these defaults. Applying a
// positive default to the SMTP timeouts also eliminates the go-smtp
// "0 == no timeout" bug condition.
const (
	defaultSMTPReadTimeoutSeconds  = 60
	defaultSMTPWriteTimeoutSeconds = 60
	defaultMaxRecipients           = 100
	defaultMaxAttachments          = 20
	defaultMaxCardBytes            = 30000

	defaultMaxMessageBytes    int64 = 25 << 20 // 25 MiB
	defaultMaxAttachmentBytes int64 = 20 << 20 // 20 MiB
)

// errNegativeValue is the sentinel returned by applyDefault/applyDefault64 for a
// negative input. Callers wrap it with the offending field name so the startup
// error clearly identifies the misconfigured field.
var errNegativeValue = errors.New("must not be negative")

// MailinConfig holds the SMTP listener bind configuration.
type MailinConfig struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// LimitsConfig groups all resource limits and SMTP timeouts. Byte-size limits
// are int64 so they can exceed 2 GiB on 32-bit platforms and interoperate with
// go-smtp's int64 MaxMessageBytes; the remaining counts/timeouts are plain int.
// A plain int (never *int) is intentional: the omitted/zero/negative semantics
// are handled uniformly by applyDefault, which removes the need to distinguish
// "field absent" from "explicit 0" and guarantees the SMTP timeouts can never
// resolve to 0 (go-smtp treats 0 as "no timeout").
type LimitsConfig struct {
	MaxMessageBytes    int64
	MaxAttachmentBytes int64
	MaxAttachments     int
	MaxCardBytes       int

	SMTPReadTimeoutSeconds  int
	SMTPWriteTimeoutSeconds int
	MaxRecipients           int
}

// Config is the fully parsed, validated application configuration. All numeric
// limits have been resolved to their effective values and both mail domains have
// been normalized (requirement 19) so they match the routing key derived from
// inbound envelopes.
type Config struct {
	Platform    string
	DefaultLang string
	DataDir     string // raw configured value; "" means "unset" (see resolveDataDir)
	Mailin      MailinConfig

	// MailDomain is this service's own mail host name (e.g. "mx.example.com"),
	// normalized to punycode/lowercase. It has exactly two roles: the MX-record
	// target advertised to users, and the SMTP greeting (EHLO) host name. It is
	// NEVER used to allocate addresses or domains.
	MailDomain string

	// DefaultMailDomain is the parent domain under which quick-start default
	// domains are allocated as "<random>.<default_mail_domain>" (e.g.
	// "<random>.example.com"), normalized to punycode/lowercase. This is the
	// only domain used for allocation. When omitted it falls back to MailDomain,
	// which preserves the behavior of configs written before the two roles were
	// split.
	DefaultMailDomain string

	Limits LimitsConfig

	// Lark credentials. AppID and AppSecret authenticate the WebSocket long
	// connection and HTTP API; VerificationToken and EncryptKey configure the
	// event dispatcher and are optional under the WS long-connection model.
	AppID             string
	AppSecret         string
	VerificationToken string
	EncryptKey        string

	// AdminOpenID identifies the sole broadcast administrator (requirement 13).
	AdminOpenID string

	// Optional Cloudflare Worker HTML upload endpoint. Both fields must be set
	// together or both left empty (requirement 10.5 upload pairing).
	UploadURL   string
	UploadToken string

	// dataDir is the resolved, writable data directory computed during Load.
	dataDir string
}

// fileConfig mirrors the on-disk JSON layout. Migration/alert fields from the
// reference project (telegram_bot_token, admin_tg_id, old_telegram_bot_token,
// change_bot_alert_msg, close_old_date) are deliberately absent so they are
// never parsed (requirement 10.7); unknown keys are ignored by encoding/json.
type fileConfig struct {
	Platform    string       `json:"platform"`
	DefaultLang string       `json:"default_lang"`
	DataDir     string       `json:"data_dir"`
	Mailin      MailinConfig `json:"mailin"`

	// MailDomain ("mail_domain") is the MX target / SMTP greeting host only;
	// DefaultMailDomain ("default_mail_domain") is the allocation parent domain
	// and defaults to MailDomain when omitted.
	MailDomain        string `json:"mail_domain"`
	DefaultMailDomain string `json:"default_mail_domain"`

	// Numeric limits/timeouts. 0 or omitted => default, negative => error.
	MaxMessageBytes    int64 `json:"max_message_bytes"`
	MaxAttachmentBytes int64 `json:"max_attachment_bytes"`
	MaxAttachments     int   `json:"max_attachments"`
	MaxCardBytes       int   `json:"max_card_bytes"`

	SMTPReadTimeoutSeconds  int `json:"smtp_read_timeout_seconds"`
	SMTPWriteTimeoutSeconds int `json:"smtp_write_timeout_seconds"`
	MaxRecipients           int `json:"max_recipients"`

	AppID             string `json:"app_id"`
	AppSecret         string `json:"app_secret"`
	VerificationToken string `json:"verification_token"`
	EncryptKey        string `json:"encrypt_key"`

	AdminOpenID string `json:"admin_open_id"`

	UploadURL   string `json:"upload_url"`
	UploadToken string `json:"upload_token"`
}

// Load reads, parses, and validates the JSON configuration file at path
// (requirement 10.1/10.2). A missing file or invalid JSON yields a clear,
// wrapped error. On success every field has been validated (requirement 10.5),
// numeric fields resolved (requirement 10.6), the mail domain normalized, and
// the data directory resolved, created, and probed for writability
// (requirement 10.4).
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %q: %w", path, err)
	}

	var raw fileConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse config JSON from %q: %w", path, err)
	}

	cfg := &Config{
		Platform:          strings.TrimSpace(raw.Platform),
		DefaultLang:       strings.TrimSpace(raw.DefaultLang),
		DataDir:           strings.TrimSpace(raw.DataDir),
		Mailin:            raw.Mailin,
		AppID:             strings.TrimSpace(raw.AppID),
		AppSecret:         strings.TrimSpace(raw.AppSecret),
		VerificationToken: strings.TrimSpace(raw.VerificationToken),
		EncryptKey:        strings.TrimSpace(raw.EncryptKey),
		AdminOpenID:       strings.TrimSpace(raw.AdminOpenID),
		UploadURL:         strings.TrimSpace(raw.UploadURL),
		UploadToken:       strings.TrimSpace(raw.UploadToken),
	}

	if err := cfg.validateEnums(); err != nil {
		return nil, err
	}
	if err := cfg.validateCredentials(); err != nil {
		return nil, err
	}
	if err := cfg.validateMailDomains(raw.MailDomain, raw.DefaultMailDomain); err != nil {
		return nil, err
	}
	if err := cfg.validateMailin(); err != nil {
		return nil, err
	}
	if err := cfg.validateUpload(); err != nil {
		return nil, err
	}
	if err := cfg.validateAdmin(); err != nil {
		return nil, err
	}
	if err := cfg.applyNumericDefaults(&raw); err != nil {
		return nil, err
	}

	dir, err := cfg.resolveDataDir()
	if err != nil {
		return nil, err
	}
	cfg.dataDir = dir

	return cfg, nil
}

// validateEnums checks the platform and default_lang enums (requirement 10.5).
func (c *Config) validateEnums() error {
	switch c.Platform {
	case PlatformFeishu, PlatformLark:
	default:
		return fmt.Errorf("invalid platform %q: must be %q or %q", c.Platform, PlatformFeishu, PlatformLark)
	}
	switch c.DefaultLang {
	case LangEN, LangZH:
	default:
		return fmt.Errorf("invalid default_lang %q: must be %q or %q", c.DefaultLang, LangEN, LangZH)
	}
	return nil
}

// validateCredentials requires the core Lark API credentials to be present
// (requirement 10.5). Under the WebSocket long-connection model, verification
// token and encrypt key are optional (they configure webhook verification /
// event encryption, which the WS channel does not require), so they are not
// forced to be non-empty here.
func (c *Config) validateCredentials() error {
	if c.AppID == "" {
		return errors.New("app_id must not be empty")
	}
	if c.AppSecret == "" {
		return errors.New("app_secret must not be empty")
	}
	return nil
}

// validateMailDomains normalizes and validates the two distinct mail domains via
// internal/normalize, so both match the routing key derived from inbound
// envelopes (requirement 10.5 / 19):
//
//   - mail_domain (e.g. "mx.example.com") is required. It is the service's own
//     mail host: the MX-record target shown to users and the SMTP greeting host.
//   - default_mail_domain (e.g. "example.com") is optional and is the parent
//     domain used to allocate quick-start defaults as
//     "<random>.<default_mail_domain>". When omitted it falls back to
//     mail_domain, so pre-split configs keep their previous behavior.
func (c *Config) validateMailDomains(rawMail, rawDefault string) error {
	nd, err := normalize.Domain(rawMail)
	if err != nil {
		return fmt.Errorf("invalid mail_domain: %w", err)
	}
	c.MailDomain = nd

	if strings.TrimSpace(rawDefault) == "" {
		// Omitted: reuse mail_domain as the allocation parent (backward compat).
		c.DefaultMailDomain = nd
		return nil
	}
	dd, err := normalize.Domain(rawDefault)
	if err != nil {
		return fmt.Errorf("invalid default_mail_domain: %w", err)
	}
	c.DefaultMailDomain = dd
	return nil
}

// validateMailin applies host/port defaults (0.0.0.0:25) and validates the port
// range (requirement 10.5). Port is not subject to the applyDefault
// omitted/zero/negative rule because it carries its own default (25) and an
// out-of-range value (including negatives) is caught by the range check.
func (c *Config) validateMailin() error {
	if strings.TrimSpace(c.Mailin.Host) == "" {
		c.Mailin.Host = defaultMailinHost
	} else {
		c.Mailin.Host = strings.TrimSpace(c.Mailin.Host)
	}
	if c.Mailin.Port == 0 {
		c.Mailin.Port = defaultMailinPort
	}
	if c.Mailin.Port < 1 || c.Mailin.Port > 65535 {
		return fmt.Errorf("invalid mailin.port %d: must be in 1..65535", c.Mailin.Port)
	}
	return nil
}

// validateUpload enforces that the optional HTML upload endpoint is configured
// as a pair (requirement 10.5): both url and token, or neither.
func (c *Config) validateUpload() error {
	hasURL := c.UploadURL != ""
	hasToken := c.UploadToken != ""
	if hasURL != hasToken {
		return errors.New("upload_url and upload_token must both be set or both be empty")
	}
	return nil
}

// validateAdmin checks the shape of admin_open_id when present (requirement
// 10.5). An empty admin is permitted (broadcast administration is then
// unavailable); a non-empty value must look like a Lark open_id.
func (c *Config) validateAdmin() error {
	if c.AdminOpenID == "" {
		return nil
	}
	if !isOpenID(c.AdminOpenID) {
		return fmt.Errorf("invalid admin_open_id %q: expected a Lark open_id (e.g. \"ou_...\")", c.AdminOpenID)
	}
	return nil
}

// isOpenID reports whether s has the shape of a Lark open_id ("ou_" prefix with
// a non-empty identifier body).
func isOpenID(s string) bool {
	return strings.HasPrefix(s, "ou_") && len(s) > len("ou_")
}

// applyNumericDefaults resolves every defaulted numeric field via applyDefault /
// applyDefault64 (requirement 10.6): omitted/zero -> default, negative -> error.
func (c *Config) applyNumericDefaults(raw *fileConfig) error {
	var err error

	if c.Limits.MaxMessageBytes, err = applyDefault64(raw.MaxMessageBytes, defaultMaxMessageBytes); err != nil {
		return fmt.Errorf("max_message_bytes: %w", err)
	}
	if c.Limits.MaxAttachmentBytes, err = applyDefault64(raw.MaxAttachmentBytes, defaultMaxAttachmentBytes); err != nil {
		return fmt.Errorf("max_attachment_bytes: %w", err)
	}
	if c.Limits.MaxAttachments, err = applyDefault(raw.MaxAttachments, defaultMaxAttachments); err != nil {
		return fmt.Errorf("max_attachments: %w", err)
	}
	if c.Limits.MaxCardBytes, err = applyDefault(raw.MaxCardBytes, defaultMaxCardBytes); err != nil {
		return fmt.Errorf("max_card_bytes: %w", err)
	}
	if c.Limits.SMTPReadTimeoutSeconds, err = applyDefault(raw.SMTPReadTimeoutSeconds, defaultSMTPReadTimeoutSeconds); err != nil {
		return fmt.Errorf("smtp_read_timeout_seconds: %w", err)
	}
	if c.Limits.SMTPWriteTimeoutSeconds, err = applyDefault(raw.SMTPWriteTimeoutSeconds, defaultSMTPWriteTimeoutSeconds); err != nil {
		return fmt.Errorf("smtp_write_timeout_seconds: %w", err)
	}
	if c.Limits.MaxRecipients, err = applyDefault(raw.MaxRecipients, defaultMaxRecipients); err != nil {
		return fmt.Errorf("max_recipients: %w", err)
	}
	return nil
}

// applyDefault implements the single omitted/zero/negative semantics for int
// configuration fields (requirement 10.6): a negative value is an error, 0 (or
// an omitted field, which JSON decodes to 0) selects def, and any positive
// value is used as-is.
func applyDefault(v, def int) (int, error) {
	if v < 0 {
		return 0, errNegativeValue
	}
	if v == 0 {
		return def, nil
	}
	return v, nil
}

// applyDefault64 is the int64 counterpart of applyDefault for byte-size limits.
func applyDefault64(v, def int64) (int64, error) {
	if v < 0 {
		return 0, errNegativeValue
	}
	if v == 0 {
		return def, nil
	}
	return v, nil
}

// resolveDataDir determines the data directory using the precedence
// config.data_dir (non-empty) > env DATA_DIR > "." (requirement 10.4). It
// creates the directory (MkdirAll) and verifies it is writable via a probe
// file, returning an error that terminates startup if either step fails.
func (c *Config) resolveDataDir() (string, error) {
	dir := "."
	if c.DataDir != "" {
		dir = c.DataDir
	} else if env := strings.TrimSpace(os.Getenv("DATA_DIR")); env != "" {
		dir = env
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create data dir %q: %w", dir, err)
	}
	if err := probeWritable(dir); err != nil {
		return "", fmt.Errorf("data dir %q is not writable: %w", dir, err)
	}
	return dir, nil
}

// probeWritable confirms dir accepts writes by creating and removing a temporary
// file. This surfaces permission problems at startup rather than on the first
// database write.
func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

// DBPath returns the SQLite database file path, <data-dir>/mail.db, using the
// data directory resolved during Load (requirement 10.4).
func (c *Config) DBPath() string {
	return filepath.Join(c.dataDir, "mail.db")
}

// DSN returns the SQLite data source name with per-connection PRAGMAs
// (requirement 11.2): foreign_keys and busy_timeout are applied to every
// pooled connection, and _txlock=immediate makes write transactions take the
// write lock up front. The path is slash-normalized so the file: URI is valid
// on Windows as well as POSIX systems.
func (c *Config) DSN() string {
	p := filepath.ToSlash(c.DBPath())
	return "file:" + p + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate"
}

// APIBaseURL returns the platform-specific open-platform API base URL, sourced
// from the SDK constants so it stays in lockstep with the SDK.
func (c *Config) APIBaseURL() string {
	switch c.Platform {
	case PlatformLark:
		return lark.LarkBaseUrl
	default: // PlatformFeishu (validated in Load)
		return lark.FeishuBaseUrl
	}
}

// WSDomain returns the value to pass to larkws.WithDomain. The WebSocket client
// uses the same open-platform base URL as the HTTP API (its built-in default is
// lark.FeishuBaseUrl), so this mirrors APIBaseURL per platform.
func (c *Config) WSDomain() string {
	return c.APIBaseURL()
}
