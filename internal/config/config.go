// This file owns the Config type, its accessors, and steps S1, S2 and S7–S10 of
// the load pipeline (design "#### 1.3 加载流水线"); S3–S5 live in apps_parse.go
// and S6 in apps_validate.go.
//
// Config carries Global_Config only (requirement 1.3). Every per-App value —
// platform, the two mail domains, the four Lark credentials, the admin open_id
// and the upload pair — lives on the immutable config.App snapshots reachable
// through Apps/App (design decision D1), together with the platform-derived
// endpoints App.APIBaseURL / App.WSDomain. Read them from the App you are
// acting for: one deployment can serve feishu and lark Apps at the same time
// (requirement 1.13), so there is deliberately no process-wide "the platform"
// or "the credentials".
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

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

	// Concurrent inbound SMTP connection caps. A connection over either cap is
	// answered with a retryable 421 and closed before go-smtp sees it, which
	// bounds the goroutines and DATA buffers one peer (or all peers) can pin.
	defaultMaxConnections      = 100
	defaultMaxConnectionsPerIP = 10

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

	// MaxConnections caps concurrent inbound SMTP connections process-wide;
	// MaxConnectionsPerIP caps them per remote IP address.
	MaxConnections      int
	MaxConnectionsPerIP int
}

// Config is the fully parsed, validated process-level configuration. Everything
// per-App lives in the immutable App snapshots reachable through Apps/App; what
// remains here is Global_Config (requirement 1.3) plus the two derived values
// the process as a whole needs.
type Config struct {
	DefaultLang string
	DataDir     string // raw configured value; "" means "unset" (see resolveDataDir)
	Mailin      MailinConfig
	Limits      LimitsConfig

	// GreetDomain is the SMTP greeting (EHLO) host name, already normalized.
	// It comes from Global_Config's mail_domain when that is non-empty
	// (requirement 1.4), otherwise from the MailDomain of the App with the
	// smallest App_ID (requirement 1.10). It never takes part in domain
	// allocation and is never shown as an MX target.
	GreetDomain string
	// GreetDomainSource is "" when GreetDomain came from Global_Config, and the
	// App_ID that supplied it otherwise, so the startup log can state the
	// origin (requirements 1.10, 14.3).
	GreetDomainSource string

	// apps is in App_ID byte order — the single traversal order of requirement
	// 1.2 — and appByID indexes the very same snapshots. Both are written once
	// during Load and read-only afterwards, which is what makes App/Apps safe
	// for any number of concurrent goroutines (requirement 1.9).
	apps    []App
	appByID map[string]App

	// dataDir is the resolved, writable data directory computed during Load.
	dataDir string
}

// fileConfig mirrors the on-disk JSON layout. Migration/alert fields from the
// reference project (telegram_bot_token, admin_tg_id, old_telegram_bot_token,
// change_bot_alert_msg, close_old_date) are deliberately absent so they are
// never parsed (requirement 10.7); unknown keys are ignored by encoding/json.
type fileConfig struct {
	// ---- Global_Config: top level only, never inside an App (requirement 1.3) ----
	DefaultLang string       `json:"default_lang"`
	DataDir     string       `json:"data_dir"`
	Mailin      MailinConfig `json:"mailin"`

	// Numeric limits/timeouts. 0 or omitted => default, negative => error.
	MaxMessageBytes    int64 `json:"max_message_bytes"`
	MaxAttachmentBytes int64 `json:"max_attachment_bytes"`
	MaxAttachments     int   `json:"max_attachments"`
	MaxCardBytes       int   `json:"max_card_bytes"`

	SMTPReadTimeoutSeconds  int `json:"smtp_read_timeout_seconds"`
	SMTPWriteTimeoutSeconds int `json:"smtp_write_timeout_seconds"`
	MaxRecipients           int `json:"max_recipients"`
	MaxConnections          int `json:"max_connections"`
	MaxConnectionsPerIP     int `json:"max_connections_per_ip"`

	// ---- Global_Config values that double as the per-field fallback source
	// for every App (requirements 3.2, 3.3). mail_domain additionally has a
	// Global_Config-only role: the SMTP greeting host (requirement 1.4).
	Platform          string `json:"platform"`
	MailDomain        string `json:"mail_domain"`
	DefaultMailDomain string `json:"default_mail_domain"`
	AppID             string `json:"app_id"` // legacy Lark_App_ID
	AppSecret         string `json:"app_secret"`
	VerificationToken string `json:"verification_token"`
	EncryptKey        string `json:"encrypt_key"`
	AdminOpenID       string `json:"admin_open_id"`
	UploadURL         string `json:"upload_url"`
	UploadToken       string `json:"upload_token"`

	// Apps is a *json.RawMessage rather than []fileApp so parseApps can tell
	// three cases apart (requirements 3.1, 2.8): nil means the key is absent and
	// "null" means an explicit JSON null — both select the legacy single-App
	// synthesis — while any non-array or empty array is a validation error.
	Apps *json.RawMessage `json:"apps"`
}

// Load reads, parses, and validates the JSON configuration file at path,
// running the ten pipeline steps in the fixed order requirement 3.9 mandates
// (design "#### 1.3 加载流水线"):
//
//	S1  read the file and unmarshal it into fileConfig
//	S2  resolveGlobals   — default_lang / data_dir / mailin / Limits
//	S3  parseApps        — the apps array, or the legacy single-App synthesis
//	S4  applyFallback    — per-field inheritance from the deprecated top level
//	S5  normalizeDomains — lowercase punycode for both domains
//	S6  validate         — requirement 2.11's fixed check order
//	S7  buildSnapshots   — the App_ID-ordered snapshots and lookup map
//	S8  resolveGreetDomain — the SMTP greeting host and its origin
//	S9  overlap notice   — related default_mail_domain values (requirement 1.8)
//	S10 resolveDataDir   — create and probe the data directory
//
// The order is what makes the outcome reproducible: fallback before
// normalization before validation means validation always judges the effective,
// normalized value and can still echo the text the operator wrote.
//
// Every failure in S1–S9 returns before the caller constructs db.New, the
// Migrator, the Bot_Manager or the SMTP listener, so requirements 2.12 and
// 13.11 ("no WebSocket, no listener, no migration on a rejected config") hold
// structurally, by call order, rather than by a check inside those components.
func Load(path string) (*Config, error) {
	// S1: read and decode. Both failures name the path, because a config error
	// is usually "I edited the wrong file" or "I broke the JSON".
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %q: %w", path, err)
	}

	var raw fileConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse config JSON from %q: %w", path, err)
	}

	cfg := &Config{}

	// S2: Global_Config. Unchanged behavior — enum check, mailin defaults and
	// the omitted/zero/negative numeric rule.
	if err := cfg.resolveGlobals(&raw); err != nil {
		return nil, err
	}

	// S3: the apps array, or the legacy single App synthesized from the
	// top-level fields when the key is absent or JSON null (requirement 3.1).
	drafts, err := parseApps(raw.Apps)
	if err != nil {
		return nil, err
	}
	if drafts == nil {
		drafts = []appDraft{synthesizeLegacy(&raw)}
	}

	// S4: per-field fallback, then one deprecation warning per affected App in
	// App_ID order (requirements 3.2, 3.3, 3.5). synthesizeLegacy already ran
	// applyFallback on its draft; the function is idempotent, so running it
	// over every draft here keeps the pipeline uniform without double-counting
	// an inherited field.
	for i := range drafts {
		applyFallback(&drafts[i], &raw)
	}
	logFallbackWarnings(drafts)

	// S5: normalize both domains, parking failures on the draft so they surface
	// at requirement 2.4's position in the validation order.
	for i := range drafts {
		normalizeDomains(&drafts[i])
	}

	// S6: the first failure in requirement 2.11's order, or nil.
	if err := validate(drafts); err != nil {
		return nil, err
	}

	// S7: the ids are valid and unique, so sorting them is a total order and
	// the snapshots (and every later traversal) are deterministic.
	cfg.buildSnapshots(drafts)

	// S8/S9: the two derived, App-dependent values.
	if err := cfg.resolveGreetDomain(raw.MailDomain); err != nil {
		return nil, err
	}
	logDefaultDomainOverlaps(cfg.apps)

	// S10: last, because creating and probing a directory is the only step with
	// a side effect outside the process — a config that is going to be rejected
	// must not leave a data directory behind.
	dir, err := cfg.resolveDataDir()
	if err != nil {
		return nil, err
	}
	cfg.dataDir = dir

	return cfg, nil
}

// resolveGlobals is pipeline step S2: the Global_Config fields, which are
// entirely App-independent (requirement 1.3). Its behavior is unchanged from
// the single-App version — the platform enum check is the only thing that left,
// because platform is now a per-App field validated in step S6.
func (c *Config) resolveGlobals(raw *fileConfig) error {
	c.DefaultLang = strings.TrimSpace(raw.DefaultLang)
	c.DataDir = strings.TrimSpace(raw.DataDir)
	c.Mailin = raw.Mailin

	if err := c.validateDefaultLang(); err != nil {
		return err
	}
	if err := c.validateMailin(); err != nil {
		return err
	}
	return c.applyNumericDefaults(raw)
}

// validateDefaultLang checks the default_lang enum (requirement 10.5).
func (c *Config) validateDefaultLang() error {
	switch c.DefaultLang {
	case LangEN, LangZH:
		return nil
	}
	return fmt.Errorf("invalid default_lang %q: must be %q or %q", c.DefaultLang, LangEN, LangZH)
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
	if c.Limits.MaxConnections, err = applyDefault(raw.MaxConnections, defaultMaxConnections); err != nil {
		return fmt.Errorf("max_connections: %w", err)
	}
	if c.Limits.MaxConnectionsPerIP, err = applyDefault(raw.MaxConnectionsPerIP, defaultMaxConnectionsPerIP); err != nil {
		return fmt.Errorf("max_connections_per_ip: %w", err)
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

// buildSnapshots is pipeline step S7 (requirements 1.2, 2.9): it turns the
// validated drafts into the immutable App snapshots, ordered by App_ID byte
// order, and indexes the same values by id.
//
// It reuses sortedDrafts — the ordering validation itself walked in — so the
// snapshot order and the validation order can never disagree. Every App field
// is a string or a Credential (whose value is never written after
// NewCredential), so storing the value in both the slice and the map stores two
// independent copies; nothing a caller does to one can be observed through the
// other.
//
// It must run after validate: with a duplicate id the map would silently keep
// only one of the colliding Apps.
func (c *Config) buildSnapshots(drafts []appDraft) {
	sorted := sortedDrafts(drafts)

	c.apps = make([]App, 0, len(sorted))
	c.appByID = make(map[string]App, len(sorted))

	for _, d := range sorted {
		app := App{
			ID:                d.id,
			Name:              d.app.Name,
			Platform:          d.app.Platform,
			MailDomain:        d.mailDomain,
			DefaultMailDomain: d.defaultMailDomain,
			LarkAppID:         d.app.AppID,
			AppSecret:         NewCredential(d.app.AppSecret),
			VerificationToken: NewCredential(d.app.VerificationToken),
			EncryptKey:        NewCredential(d.app.EncryptKey),
			AdminOpenID:       d.app.AdminOpenID,
			UploadURL:         d.app.UploadURL,
			UploadToken:       NewCredential(d.app.UploadToken),
		}
		c.apps = append(c.apps, app)
		c.appByID[app.ID] = app
	}
}

// resolveGreetDomain is pipeline step S8: it decides the SMTP greeting (EHLO)
// host name and records where it came from.
//
// Global_Config's mail_domain wins when it is non-empty (requirement 1.4), and
// it is normalized here for the same reason the per-App domains are: the
// greeting host must be the same lowercase punycode form everything else uses.
// A malformed value is a startup error rather than a silent fallback — the
// operator wrote it on purpose.
//
// Otherwise the greeting host is the MailDomain of apps[0], the App with the
// smallest App_ID, and GreetDomainSource names that App so the startup log can
// explain a value the operator never wrote (requirement 1.10). apps[0] is
// always present: validate has already rejected an empty App set, and its
// MailDomain is non-empty and normalized by requirement 2.4's check.
func (c *Config) resolveGreetDomain(rawGlobalMailDomain string) error {
	if strings.TrimSpace(rawGlobalMailDomain) != "" {
		nd, err := normalize.Domain(rawGlobalMailDomain)
		if err != nil {
			return fmt.Errorf("invalid mail_domain %q: it is the SMTP greeting host name: %w",
				strings.TrimSpace(rawGlobalMailDomain), err)
		}
		c.GreetDomain = nd
		c.GreetDomainSource = ""
		return nil
	}

	first := c.apps[0]
	c.GreetDomain = first.MailDomain
	c.GreetDomainSource = first.ID
	log.Printf("config: %s Global_Config has no mail_domain, so the SMTP greeting host name is "+
		"%q, taken from the mail_domain of the App with the smallest App_ID",
		first.LogTag(), c.GreetDomain)
	return nil
}

// logDefaultDomainOverlaps is pipeline step S9 (requirement 1.8): when two or
// more Apps allocate quick-start domains under parents that are identical, or
// where one is a subdomain of another, the configuration is accepted and a
// single explanatory line is logged per related group.
//
// It is deliberately not an error. The global uniqueness constraint on `domain`
// already prevents two Apps from owning the same allocated name, so overlapping
// parents cannot produce an ownership conflict — they are a legitimate setup
// (say, two teams under one company domain) that merely deserves to be visible
// in the startup log.
//
// Grouping is transitive: a.example.com, example.com and b.example.com are
// reported as one group even though the first and third are unrelated to each
// other, because they all allocate under a shared parent and an operator
// reading the line wants to see the whole cluster. apps is already in App_ID
// order, so each group's ids come out ascending and the same file always
// produces the same lines.
func logDefaultDomainOverlaps(apps []App) {
	n := len(apps)
	// group[i] is the index of the group i belongs to; it only ever decreases,
	// so it converges to the smallest index of each cluster.
	group := make([]int, n)
	for i := range group {
		group[i] = i
	}
	related := false

	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			if !domainsRelated(apps[i].DefaultMailDomain, apps[j].DefaultMailDomain) {
				continue
			}
			related = true
			from, to := group[j], group[i]
			if from == to {
				continue
			}
			if to > from {
				from, to = to, from
			}
			for k := range group {
				if group[k] == from {
					group[k] = to
				}
			}
		}
	}
	if !related {
		return
	}

	for root := 0; root < n; root++ {
		var ids, domains []string
		for i := root; i < n; i++ {
			if group[i] == root {
				ids = append(ids, apps[i].ID)
				domains = append(domains, apps[i].DefaultMailDomain)
			}
		}
		if len(ids) < 2 {
			continue
		}
		log.Printf("config: apps [%s] have related default_mail_domain values [%s]: identical or "+
			"parent/child quick-start parents are accepted, because the global uniqueness "+
			"constraint on allocated domains already rules out an ownership conflict",
			strings.Join(ids, ","), strings.Join(domains, ","))
	}
}

// domainsRelated reports whether two normalized default_mail_domain values are
// "related" in requirement 1.8's sense: equal, or one is a subdomain of the
// other. The check is on a label boundary ('.' + parent), so "notexample.com"
// and "example.com" are unrelated — a plain suffix test would have called them
// related and logged a group that does not exist.
func domainsRelated(a, b string) bool {
	return a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a)
}

// Apps returns the App snapshots in App_ID byte order (requirement 1.2). The
// returned slice is a fresh copy, so a caller may sort, filter, truncate or
// overwrite it without affecting any other caller; the Apps themselves are
// copies by value whose fields are strings or Credentials, and a Credential's
// value is never written after construction (see App), so they are independent
// snapshots too.
//
// Every traversal — startup, per-App logging, the summary lines — goes through
// this method, which is what makes two loads of the same file produce the exact
// same order.
func (c *Config) Apps() []App {
	out := make([]App, len(c.apps))
	copy(out, c.apps)
	return out
}

// App returns the immutable snapshot for appID and whether it was found
// (requirement 1.9). A miss returns the zero App together with false: the zero
// value is not a usable configuration, so callers must check the flag rather
// than inspect the App (requirement 1.12).
//
// The map is read-only after Load, so this is safe to call from any number of
// goroutines and always returns the same content for the same id.
func (c *Config) App(appID string) (App, bool) {
	app, ok := c.appByID[appID]
	if !ok {
		return App{}, false
	}
	return app, true
}

// AppIDs returns the configured App_IDs in ascending byte order — the set used
// to decide whether a database row's owner is an Orphan_App_ID, and the order
// the per-App summary lines are emitted in. The slice is freshly allocated on
// every call.
func (c *Config) AppIDs() []string {
	out := make([]string, 0, len(c.apps))
	for _, app := range c.apps {
		out = append(out, app.ID)
	}
	return out
}

// LogTag is the convenience form of App(appID).LogTag(). An unconfigured id —
// an Orphan_App_ID read out of the database, for instance — degrades to
// `app=<appID>` rather than returning an empty string, so orphan warnings stay
// filterable by the same `app=` key as every other App-scoped line
// (requirements 5.10, 14.1).
func (c *Config) LogTag(appID string) string {
	if app, ok := c.App(appID); ok {
		return app.LogTag()
	}
	return "app=" + appID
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
