package config

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
)

// DefaultAppID is the App_ID synthesized from a legacy single-App configuration
// (no "apps" array). It is also the owner assigned to every pre-existing row
// when an old database is migrated, so the synthesized App inherits that data.
const DefaultAppID = "default"

// Shape limits for the multi-App configuration model.
const (
	maxAppIDLen   = 64 // requirement 2.1: App_ID is 1..64 bytes
	maxAppNameLen = 64 // requirement 1.1: apps[].name is 0..64 characters
	maxApps       = 64 // requirement 1.1: apps[] holds 1..64 elements
)

// credentialMask is THE single mask text for all four credential fields
// (requirement 14.4). It is a fixed text: it never contains any fragment of the
// underlying value, not even a truncated one.
//
// It is emptiness-invariant on purpose: a mask that differed for an unset value
// would carry "configured vs not configured", which is information about the
// value. Whether a credential is configured is reported by HasAdmin() /
// HasUpload() and by the startup summary's boolean flags instead.
//
// It contains no '<', '>' or '&', so encoding/json's HTML escaping leaves it
// byte-identical to the %v rendering (requirement 14.4; the two surfaces must be
// the same bytes or the 8-byte credential window judgement has a blind spot).
const credentialMask = "[redacted]"

// Credential holds one of an App's four credential values (app_secret,
// verification_token, encrypt_key, upload_token) in a form that no fmt verb and
// no container shape can print (requirements 2.21, 14.4). Reveal is the single,
// greppable way to read the value, and it is meant only for the call that hands
// the credential to the platform SDK or the upload request.
//
// It is a struct holding a pointer, not a named string, on purpose. fmt calls a
// value's String / GoString only when it may Interface() that value, and a value
// reached through an UNEXPORTED struct field may not — config.Config keeps its
// Apps in unexported fields, and lark.Bot holds its App in one. On that path fmt
// walks the value by reflection instead: a string-kinded field (named or not)
// prints its bytes, while a pointer below the top level prints only its address.
// A named string type with a masking String() would therefore still leak under
// `%+v` of any such holder (and under `%d` of any shape); this one renders the
// mask wherever fmt consults methods and an opaque address everywhere else.
//
// The pointee is written once, in NewCredential, and never again (the field is
// unexported), so copies that share it are still independent immutable snapshots.
// The zero value is the unconfigured credential, and NewCredential("") returns it.
//
// == therefore compares identity, not value: copies of one snapshot (Apps()[i]
// and App(id) of the same Load) are ==, while two NewCredential calls with the
// same non-empty value are not. Compare Reveal() results when value equality is
// what is meant.
//
// Credential deliberately has no UnmarshalText: decoding JSON into it fails
// loudly instead of turning a round-tripped mask into the credential value.
type Credential struct {
	v *string
}

// NewCredential wraps a credential value. The empty value maps to the zero
// Credential, so "not configured" has exactly one representation.
func NewCredential(value string) Credential {
	if value == "" {
		return Credential{}
	}
	return Credential{v: &value}
}

// Reveal returns the credential value, or "" when it is not configured. It is the
// only accessor that yields the value; every other method renders the mask.
func (c Credential) Reveal() string {
	if c.v == nil {
		return ""
	}
	return *c.v
}

// IsZero reports whether the credential is not configured.
func (c Credential) IsZero() bool { return c.Reveal() == "" }

// String renders the fixed mask for %v, %s, %q, %x and %X (requirement 2.21).
func (Credential) String() string { return credentialMask }

// GoString renders the fixed mask for %#v, so the Go-syntax verb cannot recover
// the value either (requirement 2.21).
func (Credential) GoString() string { return credentialMask }

// MarshalText renders the fixed mask for encoding/json (as a value and as a map
// key) and for every other encoding.TextMarshaler consumer (requirement 2.21).
func (Credential) MarshalText() ([]byte, error) { return []byte(credentialMask), nil }

// App is the immutable snapshot of a single App's configuration (requirement
// 2.9). Every field is a string or a Credential, whose value is never written
// after construction, so returning an App by value is already a deep copy for
// every observable purpose: a caller mutating the returned value cannot affect
// any later call, and no locking is needed to share it across goroutines.
type App struct {
	// ID is apps[].id: the App_ID used for data ownership and log identity.
	// Its shape is validated by ValidAppID (requirement 2.1).
	ID string
	// Name is apps[].name, used only for logs and documentation. An empty value
	// means "not configured" and is omitted from log lines (requirement 14.9).
	Name string

	// Platform is PlatformFeishu or PlatformLark and is the sole source of this
	// App's API/WebSocket endpoints (requirements 1.13, 2.13).
	Platform string

	// MailDomain is this App's own mail host, already normalized to lowercase
	// punycode. It has exactly two uses: the MX target shown in a successful
	// manual-binding receipt (requirements 1.5, 6.9), and the fallback source
	// for the SMTP greeting host when Global_Config omits mail_domain
	// (requirement 1.10). It is never used to allocate domains.
	MailDomain string
	// DefaultMailDomain is normalized as well. It is the only parent domain used
	// by "quick start" to allocate "<random>.<DefaultMailDomain>"
	// (requirements 1.6, 6.7).
	DefaultMailDomain string

	// LarkAppID is apps[].app_id (the "cli_..." identifier). It authenticates
	// the platform connection and never appears in a database key.
	LarkAppID string
	// AppSecret, VerificationToken, and EncryptKey are credentials: they are
	// redacted by String and MarshalJSON (requirement 14.4), and their Credential
	// type redacts them on every other formatting route (requirement 2.21).
	AppSecret         Credential
	VerificationToken Credential
	EncryptKey        Credential

	// AdminOpenID identifies this App's sole broadcast administrator. Empty
	// means broadcasting is unavailable for the App (requirements 2.7, 10.6).
	AdminOpenID string

	// UploadURL and UploadToken configure the optional HTML upload endpoint.
	// They are either both empty or both non-empty (requirement 2.5).
	UploadURL   string
	UploadToken Credential
}

// HasAdmin reports whether this App has a broadcast administrator configured.
// It is the single definition point for the "admin configured" boolean flag in
// the startup summary log line (requirement 14.2).
func (a App) HasAdmin() bool { return a.AdminOpenID != "" }

// HasUpload reports whether this App's HTML upload endpoint is fully
// configured. It is the single definition point for the "upload configured"
// boolean flag in the startup summary log line (requirement 14.2).
func (a App) HasUpload() bool { return a.UploadURL != "" && !a.UploadToken.IsZero() }

// APIBaseURL returns this App's open-platform API base URL, sourced from the SDK
// constants so it stays in lockstep with the SDK. The endpoint is decided solely
// by the App's platform, which lets one deployment serve feishu and lark Apps
// at the same time (requirements 1.13, 9.1).
//
// Both accepted values are explicit cases; there is no silent default
// (requirement 2.3, invariant RI11). Any other value — the empty string above
// all, the zero value of an App that did not come from Load — resolves to "",
// NOT to one of the two platforms: configuration validation rejects every such
// value (validatePlatform, requirements 2.13, 2.14), so reaching this branch
// means an App was built outside Load, and handing it a concrete endpoint would
// connect it to an open platform nobody chose. "" is used rather than a panic
// because the Bot constructor reports construction problems as errors, never as
// panics (requirement 9.12); an SDK client given an empty base URL fails its
// first request instead of silently talking to Feishu.
func (a App) APIBaseURL() string {
	switch a.Platform {
	case PlatformFeishu:
		return lark.FeishuBaseUrl
	case PlatformLark:
		return lark.LarkBaseUrl
	default: // unset or unknown platform: no endpoint (requirement 2.3)
		return ""
	}
}

// WSDomain returns the value to pass to larkws.WithDomain. The WebSocket client
// uses the same open-platform base URL as the HTTP API, so this mirrors
// APIBaseURL per platform — including "" for an unset or unknown platform
// (requirement 2.3).
func (a App) WSDomain() string { return a.APIBaseURL() }

// LogTag returns this App's log identity prefix: "app=<ID>", with
// ` app_name="<Name>"` appended when Name is non-empty. When Name is empty the key
// is omitted entirely rather than emitted as an empty placeholder
// (requirements 14.1, 14.8, 14.9).
//
// The name is always rendered with strconv.Quote, not only when it looks like it
// needs it. apps[].name is free text — requirement 1.1 bounds only its length —
// and a bare value ends at the first whitespace byte, so "Team A Ops" would read
// back as "Team", and a name such as "ops app=team-b" would put a second `app`
// key on every line of this App (requirement 14.1). Inside the quotes whitespace
// and '=' are data, '"' and '\' are backslash-escaped, and a newline or any other
// non-printable byte becomes an escape sequence, so the entry stays one line and
// strconv.Unquote restores the name byte for byte (requirement 2.8). Quoting
// unconditionally also leaves consumers exactly one app_name shape to parse.
//
// The delimiter applies to the app_name VALUE only: "app=<ID>" is emitted
// exactly as before (requirement 3.15). ValidAppID admits only [a-z0-9_-], so a
// configured App_ID has nothing a delimiter would need to protect.
func (a App) LogTag() string {
	if a.Name == "" {
		return "app=" + a.ID
	}
	return "app=" + a.ID + " app_name=" + strconv.Quote(a.Name)
}

// String overrides the default struct formatting so %v and %s print a redacted
// form: the four credential fields always render as a fixed mask rather than any
// truncated fragment of the real value (requirement 14.4).
func (a App) String() string {
	var b strings.Builder
	b.WriteString("config.App{")
	fmt.Fprintf(&b, "ID:%q", a.ID)
	fmt.Fprintf(&b, " Name:%q", a.Name)
	fmt.Fprintf(&b, " Platform:%q", a.Platform)
	fmt.Fprintf(&b, " MailDomain:%q", a.MailDomain)
	fmt.Fprintf(&b, " DefaultMailDomain:%q", a.DefaultMailDomain)
	fmt.Fprintf(&b, " LarkAppID:%q", a.LarkAppID)
	fmt.Fprintf(&b, " AppSecret:%s", mask(a.AppSecret))
	fmt.Fprintf(&b, " VerificationToken:%s", mask(a.VerificationToken))
	fmt.Fprintf(&b, " EncryptKey:%s", mask(a.EncryptKey))
	fmt.Fprintf(&b, " AdminOpenID:%q", a.AdminOpenID)
	fmt.Fprintf(&b, " UploadURL:%q", a.UploadURL)
	fmt.Fprintf(&b, " UploadToken:%s", mask(a.UploadToken))
	b.WriteString("}")
	return b.String()
}

// appJSON is the redacted wire form used by MarshalJSON. It is a distinct type
// (not App) so marshaling it cannot recurse back into App.MarshalJSON.
type appJSON struct {
	ID                string `json:"id"`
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

// MarshalJSON redacts the same four credential fields as String, so an App that
// is accidentally serialized into a log line or an error message cannot leak
// them (requirement 14.4).
func (a App) MarshalJSON() ([]byte, error) {
	return json.Marshal(appJSON{
		ID:                a.ID,
		Name:              a.Name,
		Platform:          a.Platform,
		MailDomain:        a.MailDomain,
		DefaultMailDomain: a.DefaultMailDomain,
		AppID:             a.LarkAppID,
		AppSecret:         mask(a.AppSecret),
		VerificationToken: mask(a.VerificationToken),
		EncryptKey:        mask(a.EncryptKey),
		AdminOpenID:       a.AdminOpenID,
		UploadURL:         a.UploadURL,
		UploadToken:       mask(a.UploadToken),
	})
}

// mask maps any credential value to the single fixed mask. It deliberately
// ignores its argument entirely — content, length and emptiness alike — so the
// output carries no information about the value at all, not even whether one was
// configured (requirement 14.4).
func mask(Credential) string { return credentialMask }

// ValidAppID is the single decision point for App_ID shape (requirement 2.1):
// 1..64 bytes long, containing only a-z, 0-9, '-', and '_'. Uppercase letters,
// dots, and any non-ASCII byte are invalid, so "Team-A" is rejected during
// configuration validation. The db layer's parameter check (requirement 4.11)
// reuses this function so the two layers can never drift apart.
func ValidAppID(s string) bool {
	if len(s) == 0 || len(s) > maxAppIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
		case c == '-' || c == '_':
		default:
			return false
		}
	}
	return true
}
