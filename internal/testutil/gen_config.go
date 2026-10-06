package testutil

// gen_config.go holds the shared gopter generators for CONFIGURATION FILE
// FRAGMENTS — not for parsed configuration types:
//
//   - GenAppConfig    — one `apps[]` element as a map[string]any, ready to be
//     json.Marshal'ed (requirements 1.1, 3.2, 3.3).
//   - GenGlobalConfig — the top-level (Global_Config) object, with and without
//     `mail_domain` (requirements 1.3, 1.4, 1.10).
//   - GenInjectedKeys — keys that MUST be ignored wherever they appear: keys
//     outside the requirement-1.1 manifest, the migration /
//     bot-swap alert fields (requirement 2.10), and the
//     Global-only keys of requirement 1.3 (requirement 1.11).
//
// Everything is produced in JSON shape (map[string]any) rather than as a
// config.App value, so this file — like gen_identity.go and gen_domain.go —
// depends on nothing but gopter and the standard library. That is deliberate:
// the config package is what these generators are meant to TEST, so the input
// space must not be defined in terms of it. The key names below are therefore
// written as literals and kept aligned with the JSON tags of the config package
// by the tests that consume them.
//
// Two properties of the generated shapes deserve emphasis, because the config
// properties are built on them:
//
//  1. The three spellings of "empty" that requirement 3.2 defines — key absent,
//     JSON null, and a string that is empty after trimming — are all reachable
//     for every string-valued key, drawn independently per key. A consumer can
//     therefore decide "was this field empty on the App side?" from the map
//     alone (key missing, value nil, or strings.TrimSpace(value) == ""), which
//     makes the map its own fallback oracle.
//  2. Value pools are small (a handful of domains, three Lark_App_IDs, the
//     shared open_id pool). Collisions are the interesting cases here: two Apps
//     on the same (platform, Lark_App_ID) pair (requirement 13.8), two Apps
//     whose default_mail_domain values are identical or in a parent/child
//     relationship (requirement 1.8), and one Lark_App_ID reused across the two
//     platforms (requirement 15.16) all need to occur, not merely be possible.
//
// Two caveats for consumers:
//
//   - Ids are drawn independently, so two elements from GenAppConfig can carry
//     the same `id` and be rejected by requirement 2.2. A test that needs a
//     loadable document should assign ids itself (GenAppID / GenAppIDPair) or
//     deduplicate after the draw.
//   - GenGlobalConfig never emits a non-empty `data_dir`: config.Load creates
//     and write-probes that directory, so the caller must set it to a per-test
//     temporary directory before writing the document out.
//
// All generated values are derived exclusively from the gopter RNG (except the
// credential alphabet rotation documented on GenSecret), so every generator is
// reproducible for a given seed.

import (
	"reflect"
	"strings"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
)

// ---------------------------------------------------------------------------
// Key manifests
// ---------------------------------------------------------------------------

// AppConfigKeys is the complete manifest of keys an `apps[]` element supports
// (requirement 1.1), in the order that requirement lists them. Any key outside
// this set must be ignored.
var AppConfigKeys = []string{
	"id",
	"name",
	"platform",
	"mail_domain",
	"default_mail_domain",
	"app_id",
	"app_secret",
	"verification_token",
	"encrypt_key",
	"admin_open_id",
	"upload_url",
	"upload_token",
}

// FallbackKeys is the subset of AppConfigKeys that falls back to the
// Global_Config field of the same name when the App side is empty
// (requirements 3.2 and 3.3). `id` and `name` are absent on purpose:
// requirement 3.4 forbids any fallback for those two.
var FallbackKeys = []string{
	"platform",
	"mail_domain",
	"default_mail_domain",
	"app_id",
	"app_secret",
	"verification_token",
	"encrypt_key",
	"admin_open_id",
	"upload_url",
	"upload_token",
}

// GlobalOnlyKeys are the keys requirement 1.3 keeps at the top level only.
// Inside an `apps[]` element each of them must be ignored — the Global value
// stays in force — while producing one warning naming the App_ID and the
// ignored keys (requirement 1.11). `mailin` stands for the whole object
// (`mailin.host` / `mailin.port`), since that is the key a config file writes.
var GlobalOnlyKeys = []string{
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
}

// MigrationAlertKeys are the migration / bot-swap alert fields inherited from
// the reference project (main spec requirement 10.7). Requirement 2.10 requires
// them to be ignored in BOTH Global_Config and App_Config: never parsed into any
// field, never a reason to fail startup.
var MigrationAlertKeys = []string{
	"telegram_bot_token",
	"admin_tg_id",
	"old_telegram_bot_token",
	"change_bot_alert_msg",
	"close_old_date",
}

// UnlistedKeys are keys outside every manifest above; requirement 1.1 requires
// them to be ignored.
//
// None of them is a case variant of a manifest key, and that restriction is
// load-bearing rather than cosmetic: encoding/json matches object keys to struct
// tags case-insensitively when no exact match exists, so "Platform" would be
// decoded into the `platform` field by any struct-based decoder. Such a key
// would test the decoder's case sensitivity, not the "ignore unlisted keys"
// rule, so it belongs to a dedicated test rather than to this pool.
//
// The near-miss spellings ("appid", "app-id", "mailDomain") differ by more than
// case and must therefore stay ignored, as must the empty key "" — a valid JSON
// member name that no manifest entry matches.
var UnlistedKeys = []string{
	"",
	"note",
	"comment",
	"_comment",
	"description",
	"extra",
	"unknown_key",
	"x-custom",
	"appid",
	"app-id",
	"mailDomain",
	"备注",
}

// IsGlobalOnlyKey reports whether key is one of the requirement-1.3 Global-only
// keys. Consumers use it to split a GenInjectedKeys draw into the part that
// triggers the requirement-1.11 warning and the part that must pass unnoticed,
// and to filter Global-only entries out when injecting into a Global_Config
// document (see GenInjectedKeys).
func IsGlobalOnlyKey(key string) bool {
	for _, k := range GlobalOnlyKeys {
		if k == key {
			return true
		}
	}
	return false
}

// CloneConfigMap deep-copies a generated configuration fragment, following
// nested map[string]any and []any values. Property 19 component (c) compares a
// document with injected keys against the same document without them, so it
// needs two independent copies of one draw.
func CloneConfigMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cfgCloneValue(v)
	}
	return out
}

// cfgCloneValue deep-copies one JSON-shaped value.
func cfgCloneValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return CloneConfigMap(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = cfgCloneValue(e)
		}
		return out
	default:
		// Strings, numbers, bools and nil are immutable values.
		return v
	}
}

// ---------------------------------------------------------------------------
// Presence: the three spellings of "empty"
// ---------------------------------------------------------------------------

// cfgPresence is how one key materializes in the generated object. The last
// three constants are exactly the three "empty" forms of requirement 3.2, which
// must be indistinguishable to the loader.
type cfgPresence int

const (
	// cfgValued writes the key with its generated value.
	cfgValued cfgPresence = iota
	// cfgMissing omits the key entirely.
	cfgMissing
	// cfgNull writes the key with a JSON null value.
	cfgNull
	// cfgBlank writes the key with a string that is empty after trimming.
	cfgBlank
)

// cfgBlankForms are the "empty after trimming" spellings. They cover the plain
// empty string as well as spaces, tabs and CR/LF, so an implementation that
// trims with anything narrower than unicode.IsSpace is caught.
var cfgBlankForms = []string{"", " ", "  ", "\t", "\n", " \t\r\n "}

// cfgSlot is one drawn key: whether it is written at all and, if so, the JSON
// value to write (nil meaning JSON null).
type cfgSlot struct {
	present bool
	value   any
}

// cfgValuedSlot wraps a generated string into a present slot.
func cfgValuedSlot(v string) cfgSlot {
	return cfgSlot{present: true, value: v}
}

// cfgPut writes one slot into an object under key, doing nothing when the slot
// stands for an absent key.
func cfgPut(m map[string]any, key string, s cfgSlot) {
	if !s.present {
		return
	}
	m[key] = s.value
}

// cfgGenAppPresence weights the presence forms for a string-valued key of an
// `apps[]` element: roughly 60% carry a value and 40% are empty in one of the
// three forms. Emptiness is frequent on purpose — every empty App-side field is
// one more exercise of the requirement 3.2 / 3.3 fallback.
func cfgGenAppPresence() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: gen.Const(cfgValued)},
		{Weight: 2, Gen: gen.Const(cfgMissing)},
		{Weight: 1, Gen: gen.Const(cfgNull)},
		{Weight: 1, Gen: gen.Const(cfgBlank)},
	})
}

// cfgGenGlobalPresence weights the presence forms for a string-valued
// Global_Config key. The Global side is present far more often than the App
// side: a non-empty Global value is what turns an empty App field into the
// interesting fallback case instead of the "both sides empty" case of
// requirement 3.8 — which still occurs on roughly a quarter of the draws.
func cfgGenGlobalPresence() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 8, Gen: gen.Const(cfgValued)},
		{Weight: 1, Gen: gen.Const(cfgMissing)},
		{Weight: 1, Gen: gen.Const(cfgNull)},
		{Weight: 1, Gen: gen.Const(cfgBlank)},
	})
}

// cfgGenMailDomainPresence weights the presence forms for the Global
// `mail_domain`. Both outcomes must be well represented: a non-empty value is
// the SMTP greeting host name (requirement 1.4), an empty one makes the greeting
// fall back to the lowest App_ID's mail_domain (requirement 1.10).
func cfgGenMailDomainPresence() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 5, Gen: gen.Const(cfgValued)},
		{Weight: 2, Gen: gen.Const(cfgMissing)},
		{Weight: 1, Gen: gen.Const(cfgNull)},
		{Weight: 2, Gen: gen.Const(cfgBlank)},
	})
}

// cfgGenNonStringPresence weights the presence forms for a key whose JSON value
// is a number or an object. The blank-string form is excluded: a string where a
// number is expected is a type mismatch that fails at json.Unmarshal, which is a
// different (and separately tested) failure mode from "the field is empty".
func cfgGenNonStringPresence() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: gen.Const(cfgValued)},
		{Weight: 3, Gen: gen.Const(cfgMissing)},
		{Weight: 1, Gen: gen.Const(cfgNull)},
	})
}

// cfgSlotWith combines a presence generator with a value generator into a slot
// generator. The value is drawn even when the presence says "missing" so that
// the two generators stay independent and the draw sequence does not depend on
// the presence outcome.
func cfgSlotWith(valueGen, presenceGen gopter.Gen) gopter.Gen {
	return gopter.CombineGens(
		presenceGen,
		valueGen,
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) cfgSlot {
		switch vals[0].(cfgPresence) {
		case cfgMissing:
			return cfgSlot{}
		case cfgNull:
			return cfgSlot{present: true, value: nil}
		case cfgBlank:
			return cfgSlot{present: true, value: cfgBlankForms[vals[2].(int)%len(cfgBlankForms)]}
		default: // cfgValued
			return cfgSlot{present: true, value: vals[1]}
		}
	})
}

// ---------------------------------------------------------------------------
// Value pools and per-field value generators
// ---------------------------------------------------------------------------

// cfgDomainPool holds the mail domains used for both `mail_domain` and
// `default_mail_domain`. Every entry is already normalized, so normalizing it is
// the identity function. The pool is small and deliberately contains parent /
// child pairs ("mx.example.com" under "example.com", "mx-intl.example.com" under
// "intl.example.com"), which is what makes requirement 1.8's "identical or
// parent/child default_mail_domain" case occur frequently instead of never.
var cfgDomainPool = []string{
	"mx.example.com",
	"example.com",
	"mx-intl.example.com",
	"intl.example.com",
	"mail.example.net",
}

// cfgGenMailDomain generates a domain for `mail_domain` / `default_mail_domain`:
// usually a pooled, already-normalized value; sometimes a different spelling of
// one (mixed case and/or a trailing root dot, all of which normalize back to the
// pooled value, requirement 1.7); and occasionally a raw GenDomain draw, which
// may be un-normalizable and must then fail per requirement 2.4.
func cfgGenMailDomain() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: gen.OneConstOf(asAnySlice(cfgDomainPool)...)},
		{Weight: 3, Gen: cfgGenRespelledDomain()},
		{Weight: 1, Gen: GenDomain()},
	})
}

// cfgGenRespelledDomain rewrites a pooled domain into one of the four wire
// spellings that all normalize back to it.
func cfgGenRespelledDomain() gopter.Gen {
	return gopter.CombineGens(
		gen.OneConstOf(asAnySlice(cfgDomainPool)...),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) string {
		return spell(vals[0].(string), vals[1].(int))
	})
}

// cfgLarkAppIDPool holds the Lark_App_ID candidates (`apps[].app_id`). Three
// values over two platforms means the (platform, Lark_App_ID) pair repeats
// often, which is what requirement 13.8's duplicate check and requirement
// 15.16's "same Lark_App_ID under feishu and under lark is NOT a duplicate" case
// need.
//
// The values avoid runs of a repeated character: a credential window of 8 bytes
// (GenSecret's leak-detection unit) must not be findable in a value that is
// legitimately logged, and "cli_a00000000000" would offer exactly such a window.
var cfgLarkAppIDPool = []string{
	"cli_9f3a1c7b2d5e0846",
	"cli_4b8e6d0a5c2f7139",
	"cli_71c2e5a08d394f6b",
}

// cfgGenLarkAppID generates a Lark_App_ID, occasionally padded with surrounding
// whitespace so the trimming requirement 2.3 applies before the emptiness check
// is exercised.
func cfgGenLarkAppID() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 8, Gen: gen.OneConstOf(asAnySlice(cfgLarkAppIDPool)...)},
		{Weight: 1, Gen: cfgGenPadded(gen.OneConstOf(asAnySlice(cfgLarkAppIDPool)...))},
	})
}

// cfgGenPadded surrounds a generated string with whitespace, producing a value
// that is non-empty only because trimming has not happened yet.
func cfgGenPadded(valueGen gopter.Gen) gopter.Gen {
	return gopter.CombineGens(
		valueGen,
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) string {
		pad := cfgBlankForms[1+vals[1].(int)%(len(cfgBlankForms)-1)]
		return pad + vals[0].(string) + pad
	})
}

// cfgPlatformValid are the two accepted `platform` values (requirement 1.13).
var cfgPlatformValid = []string{"feishu", "lark"}

// cfgPlatformInvalid are `platform` values that must be rejected by requirements
// 2.13 and 2.14: case variants and any other token. The empty and blank forms
// are not listed here — they are produced by the presence generator, because on
// the App side they trigger the requirement 3.2 fallback first.
var cfgPlatformInvalid = []string{"Feishu", "LARK", "FeiShu", "Lark", "telegram", "wechat", "feishu-lark"}

// cfgGenPlatform generates a `platform` value: valid the vast majority of the
// time (an invalid platform aborts the whole load, and the fallback / ordering
// components of Property 19 need loads that succeed), sometimes valid only after
// trimming, occasionally invalid.
func cfgGenPlatform() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 10, Gen: gen.OneConstOf(asAnySlice(cfgPlatformValid)...)},
		{Weight: 2, Gen: cfgGenPadded(gen.OneConstOf(asAnySlice(cfgPlatformValid)...))},
		{Weight: 1, Gen: gen.OneConstOf(asAnySlice(cfgPlatformInvalid)...)},
	})
}

// cfgNamePool holds `apps[].name` values: absent-like empties, a single
// character, non-ASCII names, a padded name, a name carrying an '=' and a name
// carrying a space (both stress the `app_name=<name>` log parsing of Property
// 21), and the 64-character upper bound of requirement 1.1.
//
// No entry contains a newline: `name` is only bounded in length by requirement
// 1.1, but the meaning of a log line whose field value spans several lines is
// not specified anywhere, so that case is out of scope here.
var cfgNamePool = []string{
	"A",
	"Feishu 主应用",
	"Lark 国际版",
	"team a",
	"name=with-equals",
	"  padded name  ",
	"多 App 名称",
	strings.Repeat("n", 64),
}

// cfgGenName generates an `apps[]` name. The empty forms come from the presence
// generator; requirement 3.4 forbids any fallback for this key, so an empty name
// must stay empty rather than inherit anything.
func cfgGenName() gopter.Gen {
	return gen.OneConstOf(asAnySlice(cfgNamePool)...)
}

// cfgInvalidOpenIDs are `admin_open_id` values that must be rejected by
// requirement 2.6: the bare prefix (length exactly 3), a truncated prefix, case
// variants, a different prefix, and a Cyrillic 'о' homoglyph.
var cfgInvalidOpenIDs = []string{"ou_", "ou", "OU_1a2b3c", "Ou_1a2b3c", "on_1a2b3c", "u_1a2b3c", "1a2b3c", "ou-1a2b3c", "оu_1a2b3c"}

// cfgGenAdminOpenID generates an `admin_open_id`, drawing valid values from the
// shared open_id pool so that a broadcast administrator can coincide with a
// regular user of another App — the requirement 15.9 cross-App authorization
// case. Padded values exercise the trimming of requirement 2.6.
func cfgGenAdminOpenID() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: GenOpenID()},
		{Weight: 2, Gen: cfgGenPadded(GenOpenID())},
		{Weight: 1, Gen: gen.OneConstOf(asAnySlice(cfgInvalidOpenIDs)...)},
	})
}

// cfgUploadURLPool holds `upload_url` values: two https endpoints and one plain
// http endpoint. `upload_url` and `upload_token` are drawn independently, so the
// "exactly one of the pair is empty" error of requirement 2.5 occurs on its own.
var cfgUploadURLPool = []string{
	"https://mail.example.workers.dev",
	"https://view.example.com/mail",
	"http://127.0.0.1:8787/mail",
}

// cfgGenUploadURL generates an `upload_url`.
func cfgGenUploadURL() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 8, Gen: gen.OneConstOf(asAnySlice(cfgUploadURLPool)...)},
		{Weight: 1, Gen: cfgGenPadded(gen.OneConstOf(asAnySlice(cfgUploadURLPool)...))},
	})
}

// ---------------------------------------------------------------------------
// GenAppConfig
// ---------------------------------------------------------------------------

// cfgNonStringIDs are non-string JSON values for `id`. Requirement 2.1 lists
// "not a JSON string" as its own rejection reason, distinct from "missing" and
// from "empty after trimming", and the error must echo the raw value text.
var cfgNonStringIDs = []any{
	42,
	float64(1.5),
	true,
	false,
	[]any{"team-a"},
	map[string]any{"value": "team-a"},
}

// cfgGenIDSlot generates the `id` slot. Unlike every other key, `id` is
// generated as a valid App_ID the overwhelming majority of the time: an invalid
// or missing id aborts the whole load (requirement 2.1), and a document of
// several Apps would otherwise almost never load at all. Tests that want the
// negative side draw from GenInvalidAppID directly.
//
// The rejected forms are still reachable here, each in its own right: key
// missing, JSON null (present but not a string), a non-string JSON value, and a
// string of an invalid shape.
func cfgGenIDSlot() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 24, Gen: GenAppID().Map(cfgValuedSlot)},
		{Weight: 2, Gen: cfgGenPadded(GenAppID()).Map(cfgValuedSlot)},
		{Weight: 1, Gen: gen.Const(cfgSlot{})},
		{Weight: 1, Gen: gen.Const(cfgSlot{present: true, value: nil})},
		{Weight: 1, Gen: cfgGenNonStringIDSlot()},
		{Weight: 1, Gen: GenInvalidAppID().Map(cfgValuedSlot)},
	})
}

// cfgGenNonStringIDSlot draws one of the non-string `id` values.
func cfgGenNonStringIDSlot() gopter.Gen {
	return gen.IntRange(0, len(cfgNonStringIDs)-1).Map(func(i int) cfgSlot {
		return cfgSlot{present: true, value: cfgNonStringIDs[i]}
	})
}

// GenAppConfig generates one `apps[]` element as a map[string]any that
// json.Marshal turns into a configuration-file fragment (requirement 1.1).
//
// Each of the twelve manifest keys is drawn independently, so the generated
// element carries a random SUBSET of the manifest, and every string-valued key
// can be empty in any of the three forms requirement 3.2 defines (absent, JSON
// null, blank after trimming). That is the whole point of the shape: the map is
// simultaneously the input and the oracle for the per-field fallback of
// requirements 3.2 / 3.3 and for the "both sides empty" case of requirement 3.8.
//
// Credentials come from GenSecret, so a document built from these fragments can
// also drive the credential-leak property (requirement 14.4) without any extra
// wiring.
//
// The generated value is a map[string]any.
func GenAppConfig() gopter.Gen {
	return gopter.CombineGens(
		cfgGenIDSlot(),
		cfgSlotWith(cfgGenName(), cfgGenAppPresence()),
		cfgSlotWith(cfgGenPlatform(), cfgGenAppPresence()),
		cfgSlotWith(cfgGenMailDomain(), cfgGenAppPresence()),
		cfgSlotWith(cfgGenMailDomain(), cfgGenAppPresence()),
		cfgSlotWith(cfgGenLarkAppID(), cfgGenAppPresence()),
		cfgSlotWith(GenSecret(), cfgGenAppPresence()),
		cfgSlotWith(GenSecret(), cfgGenAppPresence()),
		cfgSlotWith(GenSecret(), cfgGenAppPresence()),
		cfgSlotWith(cfgGenAdminOpenID(), cfgGenAppPresence()),
		cfgSlotWith(cfgGenUploadURL(), cfgGenAppPresence()),
		cfgSlotWith(GenSecret(), cfgGenAppPresence()),
	).Map(func(vals []interface{}) map[string]any {
		m := make(map[string]any, len(AppConfigKeys))
		for i, key := range AppConfigKeys {
			cfgPut(m, key, vals[i].(cfgSlot))
		}
		return m
	})
}

// ---------------------------------------------------------------------------
// GenGlobalConfig
// ---------------------------------------------------------------------------

// cfgLangValid are the accepted `default_lang` values.
var cfgLangValid = []string{"en", "zh"}

// cfgLangInvalid are `default_lang` values that must be rejected.
var cfgLangInvalid = []string{"EN", "ZH", "fr", "zh-CN", "en_US"}

// cfgGenLang generates a `default_lang` value, valid most of the time.
func cfgGenLang() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 8, Gen: gen.OneConstOf(asAnySlice(cfgLangValid)...)},
		{Weight: 2, Gen: cfgGenPadded(gen.OneConstOf(asAnySlice(cfgLangValid)...))},
		{Weight: 1, Gen: gen.OneConstOf(asAnySlice(cfgLangInvalid)...)},
	})
}

// cfgGenDataDirSlot generates the `data_dir` slot in its empty forms ONLY.
// config.Load creates the configured directory and probes it for writability, so
// generating an arbitrary path would have the generator touch the file system.
// The caller is expected to overwrite this key with a per-test temporary
// directory; leaving it empty here keeps that overwrite explicit.
func cfgGenDataDirSlot() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 3, Gen: gen.Const(cfgSlot{})},
		{Weight: 1, Gen: gen.Const(cfgSlot{present: true, value: nil})},
		{Weight: 2, Gen: cfgGenBlank().Map(cfgValuedSlot)},
	})
}

// cfgGenBlank draws one of the "empty after trimming" spellings.
func cfgGenBlank() gopter.Gen {
	return gen.OneConstOf(asAnySlice(cfgBlankForms)...)
}

// cfgMailinHosts are `mailin.host` values: the default bind address, loopback in
// both address families, and a host name.
var cfgMailinHosts = []string{"0.0.0.0", "127.0.0.1", "::1", "localhost"}

// cfgGenMailinPort generates a `mailin.port` value: the SMTP default, common
// alternatives, 0 (which selects the default), and occasionally a value outside
// 1..65535 that must be rejected.
func cfgGenMailinPort() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: gen.OneConstOf(25, 2525, 587, 10025)},
		{Weight: 2, Gen: gen.Const(0)},
		{Weight: 1, Gen: gen.OneConstOf(-1, 65536, 100000)},
	})
}

// cfgGenMailin generates the `mailin` object, each of whose two keys is itself
// optional.
func cfgGenMailin() gopter.Gen {
	return gopter.CombineGens(
		cfgSlotWith(gen.OneConstOf(asAnySlice(cfgMailinHosts)...), cfgGenGlobalPresence()),
		cfgSlotWith(cfgGenMailinPort(), cfgGenNonStringPresence()),
	).Map(func(vals []interface{}) map[string]any {
		m := make(map[string]any, 2)
		cfgPut(m, "host", vals[0].(cfgSlot))
		cfgPut(m, "port", vals[1].(cfgSlot))
		return m
	})
}

// cfgGenLimit generates a numeric limit / timeout value. Zero is drawn on
// purpose: omitted and 0 must both resolve to the built-in default, while a
// negative value must fail startup.
func cfgGenLimit(pool ...interface{}) gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: gen.OneConstOf(pool...)},
		{Weight: 2, Gen: gen.Const(0)},
		{Weight: 1, Gen: gen.OneConstOf(-1, -4096)},
	})
}

// cfgGenGlobalOnly generates the requirement-1.3 Global-only part of the
// top-level object: locale, data directory, SMTP bind, the four resource limits,
// the two SMTP timeouts and the recipient cap.
func cfgGenGlobalOnly() gopter.Gen {
	return gopter.CombineGens(
		cfgSlotWith(cfgGenLang(), cfgGenGlobalPresence()),
		cfgGenDataDirSlot(),
		cfgSlotWith(cfgGenMailin(), cfgGenNonStringPresence()),
		cfgSlotWith(cfgGenLimit(26214400, 1048576, 52428800), cfgGenNonStringPresence()),
		cfgSlotWith(cfgGenLimit(20971520, 524288, 41943040), cfgGenNonStringPresence()),
		cfgSlotWith(cfgGenLimit(20, 1, 100), cfgGenNonStringPresence()),
		cfgSlotWith(cfgGenLimit(30000, 4096, 60000), cfgGenNonStringPresence()),
		cfgSlotWith(cfgGenLimit(60, 1, 300), cfgGenNonStringPresence()),
		cfgSlotWith(cfgGenLimit(60, 1, 300), cfgGenNonStringPresence()),
		cfgSlotWith(cfgGenLimit(100, 1, 1000), cfgGenNonStringPresence()),
	).Map(func(vals []interface{}) map[string]any {
		m := make(map[string]any, len(GlobalOnlyKeys))
		for i, key := range GlobalOnlyKeys {
			cfgPut(m, key, vals[i].(cfgSlot))
		}
		return m
	})
}

// cfgGenGlobalShared generates the part of the top-level object that doubles as
// the per-field fallback source for `apps[]` (requirements 3.2 and 3.3). The key
// order matches FallbackKeys.
func cfgGenGlobalShared() gopter.Gen {
	return gopter.CombineGens(
		cfgSlotWith(cfgGenPlatform(), cfgGenGlobalPresence()),
		cfgSlotWith(cfgGenMailDomain(), cfgGenMailDomainPresence()),
		cfgSlotWith(cfgGenMailDomain(), cfgGenGlobalPresence()),
		cfgSlotWith(cfgGenLarkAppID(), cfgGenGlobalPresence()),
		cfgSlotWith(GenSecret(), cfgGenGlobalPresence()),
		cfgSlotWith(GenSecret(), cfgGenGlobalPresence()),
		cfgSlotWith(GenSecret(), cfgGenGlobalPresence()),
		cfgSlotWith(cfgGenAdminOpenID(), cfgGenGlobalPresence()),
		cfgSlotWith(cfgGenUploadURL(), cfgGenGlobalPresence()),
		cfgSlotWith(GenSecret(), cfgGenGlobalPresence()),
	).Map(func(vals []interface{}) map[string]any {
		m := make(map[string]any, len(FallbackKeys))
		for i, key := range FallbackKeys {
			cfgPut(m, key, vals[i].(cfgSlot))
		}
		return m
	})
}

// GenGlobalConfig generates the top-level configuration object as a
// map[string]any: a random subset of the Global-only keys of requirement 1.3
// plus a random subset of the keys that also serve as the per-field fallback
// source for `apps[]` (requirements 3.2, 3.3).
//
// `mail_domain` is present in roughly two thirds of the draws and empty in the
// rest, so both SMTP-greeting rules are exercised: the configured value
// (requirement 1.4) and the fallback to the lowest App_ID's mail_domain
// (requirement 1.10).
//
// The object carries NO `apps` key. The caller adds it — as an array, as JSON
// null, or not at all — because the choice between "several Apps", "an empty
// array" (requirement 2.8) and "absent or null, synthesize one default App"
// (requirement 3.1) is what the consuming property varies.
//
// `data_dir` is only ever emitted in one of its empty forms; see
// cfgGenDataDirSlot for why, and set it to a per-test temporary directory before
// loading.
//
// The generated value is a map[string]any.
func GenGlobalConfig() gopter.Gen {
	return gopter.CombineGens(
		cfgGenGlobalShared(),
		cfgGenGlobalOnly(),
	).Map(func(vals []interface{}) map[string]any {
		m := vals[0].(map[string]any)
		for k, v := range vals[1].(map[string]any) {
			m[k] = v
		}
		return m
	})
}

// ---------------------------------------------------------------------------
// GenInjectedKeys
// ---------------------------------------------------------------------------

// cfgUnlistedValues are the JSON values written under an unlisted key. Objects,
// arrays and null are included because "ignored" must mean "not even parsed":
// a decoder that tried to interpret these would fail rather than skip them.
var cfgUnlistedValues = []any{
	"a string",
	"",
	42,
	float64(1.5),
	true,
	false,
	nil,
	[]any{1, "two", nil},
	map[string]any{"nested": map[string]any{"deep": true}},
}

// cfgMigrationAlertValues are the values written under the migration /
// bot-swap alert keys, keyed by the same index as MigrationAlertKeys. They look
// like the real thing (a bot token, a numeric chat id, a message, a date) so an
// implementation cannot ignore them merely because their values are implausible.
var cfgMigrationAlertValues = []any{
	"7654321098:AAF-tokenLikeValueForTelegramBot",
	123456789,
	"1234567890:AAE-previousTokenLikeValue",
	"This bot has moved, please use the new one.",
	"2026-12-31",
}

// cfgGlobalOnlyInjectedValues are the values written under a Global-only key
// injected into an `apps[]` element, keyed by the same index as GlobalOnlyKeys.
//
// They are chosen to be loudly wrong: an out-of-range locale, a path that must
// never be created, an out-of-range port, and negative limits. Requirement 1.11
// says the App-side value is ignored and the Global value stays in force, so
// none of these may have any effect. Were one of them adopted instead, the load
// would fail outright rather than merely differ — the strongest possible signal
// for the "field-by-field equal to the un-injected load" assertion.
var cfgGlobalOnlyInjectedValues = []any{
	"zz",                             // default_lang
	"/nonexistent/injected/data/dir", // data_dir
	map[string]any{"host": "203.0.113.1", "port": -7}, // mailin
	-1, // max_message_bytes
	-2, // max_attachment_bytes
	-3, // max_attachments
	-4, // max_card_bytes
	-5, // smtp_read_timeout_seconds
	-6, // smtp_write_timeout_seconds
	-7, // max_recipients
}

// cfgInjectedCategory is which manifest an injected key is drawn from.
type cfgInjectedCategory int

const (
	// cfgInjectUnlisted draws a key outside every manifest (requirement 1.1).
	cfgInjectUnlisted cfgInjectedCategory = iota
	// cfgInjectMigrationAlert draws a migration / bot-swap alert key
	// (requirement 2.10).
	cfgInjectMigrationAlert
	// cfgInjectGlobalOnly draws a requirement-1.3 Global-only key
	// (requirement 1.11).
	cfgInjectGlobalOnly
)

// cfgKV is one injected key/value pair.
type cfgKV struct {
	key   string
	value any
}

// cfgMaxInjectedKeys bounds one draw. Zero keys is included: "no injection" is
// the baseline the injected document is compared against.
const cfgMaxInjectedKeys = 6

// GenInjectedKeys generates a map of 0..6 keys that a configuration object may
// carry and that the loader must ignore, drawn across the three categories the
// requirements treat separately:
//
//   - keys outside the requirement-1.1 manifest — ignored silently;
//   - migration / bot-swap alert keys — ignored silently in Global_Config as
//     well as in App_Config, and never a reason to fail (requirement 2.10);
//   - requirement-1.3 Global-only keys — ignored as VALUES but reported: the
//     Global value stays in force and one warning names the App_ID together
//     with the ignored keys (requirement 1.11).
//
// Use IsGlobalOnlyKey to split a draw into the reported and the silent part.
//
// The Global-only entries are meant for injection into an `apps[]` element,
// where they must have no effect; their values are deliberately out of range
// (see cfgGlobalOnlyInjectedValues). Injecting them into a Global_Config object
// instead would make the load fail for a legitimate reason, so a test that
// injects into the top level should filter them out with IsGlobalOnlyKey.
//
// The generated value is a map[string]any. Because keys are drawn
// independently, a draw of n entries can contain fewer than n distinct keys.
func GenInjectedKeys() gopter.Gen {
	return gen.IntRange(0, cfgMaxInjectedKeys).FlatMap(func(v interface{}) gopter.Gen {
		return gen.SliceOfN(v.(int), cfgGenInjectedKey()).Map(func(entries []cfgKV) map[string]any {
			m := make(map[string]any, len(entries))
			for _, e := range entries {
				m[e.key] = e.value
			}
			return m
		})
	}, reflect.TypeOf(map[string]any{}))
}

// cfgGenInjectedKey draws one injected key/value pair. The single Map keeps the
// generator's result type uniform, which gen.SliceOfN relies on.
func cfgGenInjectedKey() gopter.Gen {
	return gopter.CombineGens(
		cfgGenInjectedCategory(),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) cfgKV {
		keyI := vals[1].(int)
		valI := vals[2].(int)
		switch vals[0].(cfgInjectedCategory) {
		case cfgInjectMigrationAlert:
			i := keyI % len(MigrationAlertKeys)
			return cfgKV{key: MigrationAlertKeys[i], value: cfgMigrationAlertValues[i]}
		case cfgInjectGlobalOnly:
			i := keyI % len(GlobalOnlyKeys)
			return cfgKV{key: GlobalOnlyKeys[i], value: cfgCloneValue(cfgGlobalOnlyInjectedValues[i])}
		default: // cfgInjectUnlisted
			return cfgKV{
				key:   UnlistedKeys[keyI%len(UnlistedKeys)],
				value: cfgCloneValue(cfgUnlistedValues[valI%len(cfgUnlistedValues)]),
			}
		}
	})
}

// cfgGenInjectedCategory draws an injection category by weight, keeping all
// three frequent enough to appear in a 100-iteration run.
func cfgGenInjectedCategory() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 3, Gen: gen.Const(cfgInjectUnlisted)},
		{Weight: 2, Gen: gen.Const(cfgInjectMigrationAlert)},
		{Weight: 3, Gen: gen.Const(cfgInjectGlobalOnly)},
	})
}
