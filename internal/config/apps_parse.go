// This file owns steps S3–S5 of the configuration load pipeline (design
// "#### 1.3 加载流水线", requirement 3.9): parsing the `apps` array into drafts,
// filling empty per-App fields from the deprecated top-level Global_Config, and
// normalizing the two mail domains. Validation (S6) lives in apps_validate.go
// and snapshot building (S7) in config.go, so this file never rejects a
// configuration on content grounds — the only errors it returns are structural
// ones about the shape of `apps` itself (requirements 1.1, 2.8).
//
// The split matters for error reporting: every stage leaves its inputs in place
// on the draft (raw JSON text of `id`, pre-normalization domain strings, the
// deferred normalization errors), so a validation failure can echo the value the
// operator actually wrote rather than a half-processed one.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"lark-forsaken-mail/internal/normalize"
)

// fileApp is the strongly typed view of one `apps[]` element. Keys outside the
// documented list are ignored by encoding/json (requirement 1.1), which is also
// why the migration / bot-change alert fields are never parsed and never cause a
// startup failure (requirement 2.10).
//
// Note the absence of `id`: it must distinguish "missing" from "not a JSON
// string" from "empty after trimming" and echo its raw text in the resulting
// error (requirement 2.1), so it is read from appDraft.raw instead.
type fileApp struct {
	Name              string `json:"name"`
	Platform          string `json:"platform"`
	MailDomain        string `json:"mail_domain"`
	DefaultMailDomain string `json:"default_mail_domain"`
	AppID             string `json:"app_id"`
	AppSecret         string `json:"app_secret"`
	VerificationToken string `json:"verification_token"`
	EncryptKey        string `json:"encrypt_key"`
	AdminOpenID       string `json:"admin_open_id"`
	UploadURL         string `json:"upload_url"`
	UploadToken       string `json:"upload_token"`
}

// appDraft is one App "parsed but not yet a snapshot". Each pipeline stage
// records its output next to its input rather than overwriting it, which is what
// lets the fixed order (parse -> fallback -> normalize -> validate, requirement
// 3.9) still report the original text of an offending field.
type appDraft struct {
	// index is this element's position in the apps array. It appears in
	// requirement 2.1's error message and orders drafts whose id is not yet
	// known to be valid or unique.
	index int
	// raw is the element's key set, kept for two jobs: reading `id` in its
	// original JSON form, and detecting Global_Config-only keys placed inside an
	// App (requirement 1.11).
	raw map[string]json.RawMessage
	// app holds the typed fields. applyFallback trims them and fills the empty
	// ones from Global_Config.
	app fileApp

	// rawID is the raw JSON text of the `id` key exactly as written (quotes
	// included for a JSON string, "null" for JSON null), so requirement 2.1's
	// error can echo the offending value verbatim.
	rawID string
	// idPresent reports whether the `id` key exists at all.
	idPresent bool
	// idIsStr reports whether the `id` value is a JSON string. A present but
	// non-string id is invalid (requirement 2.1) and leaves id empty.
	idIsStr bool
	// id is the trimmed id — the App_ID candidate. Trimming here is the only
	// transformation ever applied to an App_ID; every later comparison is a
	// plain byte comparison (requirement 4.14).
	id string

	// fallbacks lists, in requirement 3.2/3.3 order, the field names this App
	// actually inherited from Global_Config. Only names are recorded: the
	// deprecation warning must never print a value (requirements 3.5, 3.6).
	fallbacks []string

	// rawMailDomain / rawDefaultMailDomain are the post-fallback,
	// pre-normalization domain strings, kept for requirement 2.4's error text.
	rawMailDomain        string
	rawDefaultMailDomain string
	// mailDomain / defaultMailDomain are the normalized (lowercase punycode)
	// values, and the *Err fields hold the deferred failures: normalization runs
	// before validation (requirements 1.7, 3.9) but must be reported at
	// requirement 2.4's position in the validation order, so the error is
	// parked here instead of returned immediately.
	mailDomain           string
	mailDomainErr        error
	defaultMailDomain    string
	defaultMailDomainErr error
}

// globalOnlyKeys is requirement 1.3's field list: keys that belong to
// Global_Config and never to an App_Config. It doubles as the detection set for
// requirement 1.11 — finding one inside an `apps[]` element produces a warning
// and is otherwise ignored, because fileApp has no field to receive it.
var globalOnlyKeys = []string{
	"default_lang",
	"data_dir",
	"mailin",
	"max_message_bytes",
	"max_attachment_bytes",
	"max_attachments",
	"max_card_bytes",
	"smtp_read_timeout_seconds",
	"smtp_write_timeout_seconds",
	"max_recipients",
	"max_connections",
	"max_connections_per_ip",
}

// errNoApps is requirement 2.8/13.1's "at least one App" rejection. Requirement
// 2.8 folds two shapes into this one error — an `apps` value that is present but
// not a JSON array, and an array of length 0 — so parseApps returns this same
// sentinel for both and the operator reads one wording for either mistake, on
// every load (requirement 2.11). It is the `apps` value's own shape only: an
// array whose element is not an object is a per-element error (apps[i]).
var errNoApps = errors.New("apps must contain at least one App configuration")

// parseApps turns the raw `apps` value into one draft per element (pipeline step
// S3). The three shapes requirement 3.1 and 2.8 distinguish map to three
// results:
//
//   - field absent (raw == nil) or explicit JSON null -> (nil, nil): the caller
//     must synthesize the legacy single App via synthesizeLegacy.
//   - present but not a JSON array, or an empty array -> errNoApps, the one
//     "at least one App" error requirement 2.8 assigns to both (and 13.1);
//     more than maxApps elements -> a startup error of its own (requirement 1.1).
//   - a 1..maxApps array -> one draft per element, in array order. Ordering by
//     App_ID happens later, once validation has proven the ids valid and unique
//     and the sort is therefore a total order (requirement 1.2).
//
// Global_Config-only keys found inside an element are reported here (one warning
// line per App) and their values are dropped, which never terminates startup
// (requirement 1.11).
func parseApps(raw *json.RawMessage) ([]appDraft, error) {
	if raw == nil || isJSONNull(*raw) {
		return nil, nil
	}

	var elems []json.RawMessage
	if err := json.Unmarshal(*raw, &elems); err != nil {
		// raw came out of a top-level decode that succeeded, so it is valid
		// JSON and the only way this can fail is a type mismatch: an object,
		// string, number or boolean where the array belongs. Requirement 2.8
		// reports that exactly like an empty array, so the decoder's type error
		// is deliberately not wrapped — its text would make the two shapes read
		// differently again (F-001).
		return nil, errNoApps
	}
	if len(elems) == 0 {
		return nil, errNoApps
	}
	if len(elems) > maxApps {
		return nil, fmt.Errorf("apps must contain at most %d App configurations, got %d", maxApps, len(elems))
	}

	drafts := make([]appDraft, 0, len(elems))
	for i, elem := range elems {
		d, err := parseAppDraft(i, elem)
		if err != nil {
			return nil, err
		}
		drafts = append(drafts, d)
	}
	return drafts, nil
}

// parseAppDraft decodes one `apps[]` element twice: into the key map (for `id`
// and the requirement 1.11 check) and into the typed fileApp. Both decodes read
// the same bytes, so an element that is not a JSON object fails on the first
// one and reports that shape error rather than a confusing field error.
func parseAppDraft(index int, elem json.RawMessage) (appDraft, error) {
	d := appDraft{index: index}

	if err := json.Unmarshal(elem, &d.raw); err != nil {
		return appDraft{}, fmt.Errorf("apps[%d] must be a JSON object: %w", index, err)
	}
	if err := json.Unmarshal(elem, &d.app); err != nil {
		return appDraft{}, fmt.Errorf("apps[%d]: %w", index, err)
	}

	if v, ok := d.raw["id"]; ok {
		d.idPresent = true
		d.rawID = string(v)
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			d.idIsStr = true
			d.id = strings.TrimSpace(s)
		}
	}

	warnGlobalOnlyKeys(&d)
	return d, nil
}

// synthesizeLegacy builds the single draft a legacy (pre-multi-App)
// configuration describes: App_ID is DefaultAppID and all ten credential /
// platform / domain fields come from Global_Config field by field (requirement
// 3.1). Because DefaultAppID is exactly the owner the migrator writes onto every
// pre-existing row (requirement 5.4), the synthesized App inherits the old
// database.
//
// The field copying is applyFallback's job — the same code path an explicit
// `apps[]` entry takes — so "empty on both sides stays empty" (requirement 3.8)
// and the recorded fallback field names behave identically here. applyFallback
// is idempotent, so a caller that also runs step S4 over every draft (as Load
// does) produces the same result.
//
// The synthesis log line is emitted here, and this function runs at most once
// per load, which is what bounds it to one line (requirement 3.7).
func synthesizeLegacy(fc *fileConfig) appDraft {
	d := appDraft{
		index:     0,
		raw:       map[string]json.RawMessage{},
		rawID:     strconv.Quote(DefaultAppID),
		idPresent: true,
		idIsStr:   true,
		id:        DefaultAppID,
	}
	applyFallback(&d, fc)

	log.Printf("config: WARNING app=%s apps is absent or null, so one App was synthesized "+
		"from the legacy top-level Global_Config fields with App_ID=%q; the legacy format is a "+
		"temporary compatibility shim, migrate to the apps array",
		DefaultAppID, DefaultAppID)
	return d
}

// fallbackField pairs one fallback-eligible field of a draft with its
// Global_Config counterpart.
type fallbackField struct {
	name   string  // JSON key, as printed in the deprecation warning
	draft  *string // the App's own value
	global *string // the Global_Config value used when the App's is empty
}

// fallbackFields lists the ten fields requirements 3.2 and 3.3 allow to fall
// back, in the order those requirements list them, which is also the order the
// warning prints. `id` and `name` are deliberately absent: neither ever falls
// back (requirement 3.4).
func fallbackFields(d *appDraft, fc *fileConfig) []fallbackField {
	return []fallbackField{
		{"app_secret", &d.app.AppSecret, &fc.AppSecret},
		{"verification_token", &d.app.VerificationToken, &fc.VerificationToken},
		{"encrypt_key", &d.app.EncryptKey, &fc.EncryptKey},
		{"admin_open_id", &d.app.AdminOpenID, &fc.AdminOpenID},
		{"upload_url", &d.app.UploadURL, &fc.UploadURL},
		{"upload_token", &d.app.UploadToken, &fc.UploadToken},
		{"platform", &d.app.Platform, &fc.Platform},
		{"mail_domain", &d.app.MailDomain, &fc.MailDomain},
		{"default_mail_domain", &d.app.DefaultMailDomain, &fc.DefaultMailDomain},
		{"app_id", &d.app.AppID, &fc.AppID},
	}
}

// applyFallback is pipeline step S4 (requirements 3.2, 3.3, 3.8). For each of
// the ten fields in fallbackFields it treats "missing", "JSON null" and "empty
// after trimming" as the same state — all three decode to the empty string — and
// fills that state from the identically named Global_Config field. When both
// sides are empty the field is left empty and handed to validation, which then
// decides whether it was required (requirement 3.8).
//
// Every field it touches is trimmed in place, including the ones it does not
// fill and `name`, so the drafts that reach validation and snapshot building
// carry the post-fallback, post-trim values requirements 2.3–2.6 are phrased
// against. Trimming `name` is not a fallback: `name` and `id` are never filled
// from Global_Config (requirement 3.4).
//
// Each field actually filled is appended to d.fallbacks; call
// logFallbackWarnings once all drafts have been processed to emit the deprecation
// warnings in App_ID order. Repeated calls are idempotent and never duplicate a
// recorded field name.
func applyFallback(d *appDraft, fc *fileConfig) {
	d.app.Name = strings.TrimSpace(d.app.Name)

	for _, f := range fallbackFields(d, fc) {
		*f.draft = strings.TrimSpace(*f.draft)
		if *f.draft != "" {
			continue
		}
		global := strings.TrimSpace(*f.global)
		if global == "" {
			// Empty on both sides: stay empty (requirement 3.8).
			continue
		}
		*f.draft = global
		d.fallbacks = append(d.fallbacks, f.name)
	}
}

// normalizeDomains is pipeline step S5 (requirements 1.6, 1.7). It runs after
// the fallback so both inputs are the effective values, and before validation so
// requirement 2.4 judges the normalized result:
//
//  1. an empty default_mail_domain becomes this same App's mail_domain, making it
//     the parent domain quick-start allocates under (requirement 1.6);
//  2. both domains go through normalize.Domain, which lowercases, converts to
//     punycode and enforces the DNS length limits (total <= 253, label <= 63,
//     decision D11).
//
// Failures are parked on the draft rather than returned: an over-long or
// malformed domain must surface as requirement 2.4's validation error, in
// validation's order, with the pre-normalization text available for the message.
// normalize.Domain rejects the empty string as well, so "mail_domain missing
// entirely" arrives at validation through the same field.
func normalizeDomains(d *appDraft) {
	if strings.TrimSpace(d.app.DefaultMailDomain) == "" {
		d.app.DefaultMailDomain = d.app.MailDomain
	}

	d.rawMailDomain = d.app.MailDomain
	d.rawDefaultMailDomain = d.app.DefaultMailDomain

	d.mailDomain, d.mailDomainErr = normalize.Domain(d.rawMailDomain)
	d.defaultMailDomain, d.defaultMailDomainErr = normalize.Domain(d.rawDefaultMailDomain)
}

// logFallbackWarnings emits one deprecation warning per App that inherited at
// least one field from Global_Config, ordered by App_ID (requirement 3.5). Each
// line carries the App's log identity (logTag: the App_ID, plus its name when it
// has one), the list of inherited field names and the note that the fallback is
// temporary; it carries none of the inherited values, not even a truncated one
// (requirement 3.6), which is why d.fallbacks stores names only.
//
// Drafts sharing an id (a duplicate that validation is about to reject) are
// further ordered by array index, so the output is deterministic for every
// configuration, including the ones that fail to start.
func logFallbackWarnings(drafts []appDraft) {
	affected := make([]*appDraft, 0, len(drafts))
	for i := range drafts {
		if len(drafts[i].fallbacks) > 0 {
			affected = append(affected, &drafts[i])
		}
	}
	sort.SliceStable(affected, func(i, j int) bool {
		if affected[i].id != affected[j].id {
			return affected[i].id < affected[j].id
		}
		return affected[i].index < affected[j].index
	})

	for _, d := range affected {
		log.Printf("config: WARNING %s fields=[%s] these fields were filled from the deprecated "+
			"top-level Global_Config; that per-field fallback is a temporary compatibility shim and "+
			"will be removed, so move the keys into this apps[] entry",
			d.logTag(), strings.Join(d.fallbacks, ","))
	}
}

// warnGlobalOnlyKeys reports the Global_Config-only keys written inside one
// App_Config: one warning line listing the App_ID and every ignored key name
// (requirement 1.11). The values need no explicit dropping — fileApp has no
// fields for them — and startup continues with the top-level values in effect.
func warnGlobalOnlyKeys(d *appDraft) {
	var ignored []string
	for _, key := range globalOnlyKeys {
		if _, ok := d.raw[key]; ok {
			ignored = append(ignored, key)
		}
	}
	if len(ignored) == 0 {
		return
	}
	log.Printf("config: WARNING %s ignored_fields=[%s] these keys belong to Global_Config only "+
		"and are ignored inside apps[]; the top-level values stay in effect",
		d.logTag(), strings.Join(ignored, ","))
}

// logTag renders a draft's log identity as `app=<id> apps_index=<n>`, followed
// by ` app_name="<name>"` when the App's name is non-empty after trimming. The
// `app=` key is always present so warnings can be filtered exactly like every
// other App-scoped log line (requirement 14.1). The array index is included
// because it is the only stable identifier a draft with a broken id has.
//
// A valid id is written bare, exactly as App.LogTag writes it (requirement
// 3.15). Any other id is written with %q — the rule invalidAppLogTag applies to
// Register's invalid_app_id line in internal/io — because both warnings that
// use this tag run before step S6 validates the ids: d.id is then whatever the
// JSON string trimmed to, and a bare space, '=' or newline in it would truncate
// the value, forge a second `app` key or split the entry into two lines
// (Finding F-152). A missing, non-string or blank id therefore prints `app=""`,
// keeping the field parseable while making the missing id obvious.
//
// The name is rendered exactly as App.LogTag renders it — always through
// strconv.Quote, and omitted entirely when empty (requirements 14.8, 14.9) — so
// the two config-load warnings name an App the way every later line of that App
// does (Finding F-147). It is trimmed here rather than printed as stored:
// warnGlobalOnlyKeys runs at step S3, before applyFallback trims `name`, and the
// trimmed value is the one the App's snapshot ends up holding.
func (d *appDraft) logTag() string {
	var tag string
	if !ValidAppID(d.id) {
		tag = fmt.Sprintf("app=%q apps_index=%d", d.id, d.index)
	} else {
		tag = fmt.Sprintf("app=%s apps_index=%d", d.id, d.index)
	}
	if name := strings.TrimSpace(d.app.Name); name != "" {
		tag += " app_name=" + strconv.Quote(name)
	}
	return tag
}

// isJSONNull reports whether raw is the JSON literal null. Together with a nil
// *json.RawMessage (key absent) this is the second of the two shapes that select
// the legacy synthesis path (requirement 3.1).
func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
