// This file owns step S6 of the configuration load pipeline (design
// "#### 1.3 加载流水线"): deciding whether the drafts produced by apps_parse.go
// describe a startable configuration. It never mutates a draft and never logs —
// its whole contract is "the first failure in requirement 2.11's fixed order, or
// nil".
//
// The order is not cosmetic. Requirement 2.11 demands that loading the same file
// twice yields the *same* error, which rules out reporting whichever failure a
// map iteration happens to reach first. So the checks run as:
//
//	G1  requirement 2.8  — at least one App (already enforced by parseApps)
//	G2  requirement 2.2  — duplicate ids, compared as raw bytes
//	P1  requirement 2.1  — id shape, in apps[] index order
//	P2  requirements 2.13/2.14, 2.3, 2.4, 2.5, 2.6, 1.1 — per App, in App_ID order
//	G3  requirement 13.8 — duplicate (platform, Lark_App_ID) pairs
//
// G2 runs before P1 on purpose: while ids may still be duplicated, sorting by
// App_ID is not a total order, so nothing that iterates in App_ID order can be
// deterministic yet. Only after G2 and P1 have passed are the ids unique and
// valid, which is what makes P2's and G3's ordering well defined.
package config

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// adminOpenIDPrefix is the required prefix of a broadcast administrator's
// open_id (requirement 2.6). The accompanying length rule — strictly longer than
// the prefix — is what rejects the bare prefix with nothing after it.
const adminOpenIDPrefix = "ou_"

// validate is pipeline step S6: it returns the first failure in requirement
// 2.11's order, or nil when every App is startable.
//
// Returning on the first failure (rather than accumulating) is the requirement:
// the message must be reproducible across loads, and a stable "first" is easier
// to guarantee than a stable set. Every message names the App it belongs to —
// by App_ID once the id is known to be valid, by apps[] index while it is not —
// so an operator can find the offending entry without counting array elements.
func validate(drafts []appDraft) error {
	// G1 (requirements 2.8, 13.1). parseApps already rejects an absent-but-not-
	// null, non-array, or empty `apps`, and synthesizeLegacy always yields one
	// draft, so this is unreachable in practice. It is kept as a guard because
	// every check after it assumes at least one App exists, and it reuses the
	// same sentinel so the wording cannot drift from parseApps'.
	if len(drafts) == 0 {
		return errNoApps
	}

	// G2 then P1: prove the ids are unique and well formed before anything
	// relies on ordering by App_ID.
	if err := validateUniqueIDs(drafts); err != nil {
		return err
	}
	if err := validateIDShapes(drafts); err != nil {
		return err
	}

	// P2: the ids are now a total order, so this traversal is deterministic.
	sorted := sortedDrafts(drafts)
	for _, d := range sorted {
		if err := validateApp(d); err != nil {
			return err
		}
	}

	// G3 last: it reports App_IDs, which are only trustworthy once P1 passed,
	// and it compares Lark_App_IDs, which P2 has just proven non-empty.
	return validateUniqueLarkApps(sorted)
}

// sortedDrafts returns pointers to the drafts in App_ID byte order — the single
// traversal order of requirement 1.2, used here for validation and by Load for
// snapshot building. It sorts a slice of pointers rather than the drafts
// themselves so validation leaves its input untouched.
//
// Callers must have passed G2 and P1 first: with duplicate or missing ids the
// comparison is not a total order and the result would depend on the sort's
// internals. The tie-break on index keeps it deterministic even then.
func sortedDrafts(drafts []appDraft) []*appDraft {
	sorted := make([]*appDraft, len(drafts))
	for i := range drafts {
		sorted[i] = &drafts[i]
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].id != sorted[j].id {
			return sorted[i].id < sorted[j].id
		}
		return sorted[i].index < sorted[j].index
	})
	return sorted
}

// validateUniqueIDs is check G2 (requirement 2.2): two Apps must not share an
// id, because the id is the data-ownership key and a collision would silently
// merge two teams' domains and block lists.
//
// Comparison is a plain byte comparison of the trimmed value — the same
// comparison every other layer performs (requirement 4.14) — so no case folding
// or Unicode normalization can make two distinct ids look equal here and differ
// in the database.
//
// Drafts whose id is absent or not a JSON string are skipped: they have no id to
// collide on, and P1 is about to reject them anyway. Drafts whose id is present
// but blank do participate, so two blank ids are reported as a duplicate before
// P1 reports either one's shape — that is the order requirement 2.11 fixes, and
// both messages point at the same entries.
//
// The reported group is the one whose first occurrence comes earliest in the
// array, and the message lists every index it occupies, so the operator can
// delete or rename without hunting for the other copy.
func validateUniqueIDs(drafts []appDraft) error {
	indexes := make(map[string][]int, len(drafts))
	order := make([]string, 0, len(drafts))

	for i := range drafts {
		d := &drafts[i]
		if !d.idPresent || !d.idIsStr {
			continue
		}
		if _, seen := indexes[d.id]; !seen {
			order = append(order, d.id)
		}
		indexes[d.id] = append(indexes[d.id], d.index)
	}

	for _, id := range order {
		if at := indexes[id]; len(at) > 1 {
			return fmt.Errorf("duplicate App id %q at apps indexes %s: each App must have a "+
				"unique id, because the id owns that App's domains and block lists",
				id, formatIndexes(at))
		}
	}
	return nil
}

// validateIDShapes is check P1 (requirement 2.1): every id must be 1..64 bytes
// of a-z, 0-9, '-' or '_'. The restriction is deliberate — App_IDs end up in
// database rows and log lines, so uppercase letters, dots and non-ASCII bytes
// are rejected rather than folded, keeping "the id in the file" and "the id in
// the database" the same string forever.
//
// Iteration is by array index because that is the only identity a draft with a
// broken id has. Each message carries that index plus the value's raw JSON text
// (quotes and all, or `null`), so the operator sees exactly what they wrote
// instead of a trimmed or half-decoded version of it.
func validateIDShapes(drafts []appDraft) error {
	for i := range drafts {
		if err := validateIDShape(&drafts[i]); err != nil {
			return err
		}
	}
	return nil
}

// validateIDShape reports the one way a single draft's id is malformed. The four
// cases are split so the message states the actual problem: a missing key, a
// non-string value, a blank value, and an over-long or ill-charactered value are
// four different edits for the operator to make.
func validateIDShape(d *appDraft) error {
	switch {
	case !d.idPresent:
		return fmt.Errorf("apps[%d]: id is required but the key is missing: it must be a JSON "+
			"string of 1-%d bytes using only a-z, 0-9, '-' and '_'", d.index, maxAppIDLen)
	case !d.idIsStr:
		return fmt.Errorf("apps[%d]: id must be a JSON string, got %s", d.index, d.rawID)
	case d.id == "":
		return fmt.Errorf("apps[%d]: id %s is empty after trimming: it must be 1-%d bytes using "+
			"only a-z, 0-9, '-' and '_'", d.index, d.rawID, maxAppIDLen)
	case !ValidAppID(d.id):
		// The limit is stated in bytes because ValidAppID measures len(s), not
		// runes. The charset rule admits only ASCII, so for any accepted id the
		// two units coincide; naming the unit keeps the message and the check
		// from ever describing different quantities.
		if len(d.id) > maxAppIDLen {
			return fmt.Errorf("apps[%d]: id %s is %d bytes, which exceeds the maximum of %d bytes",
				d.index, d.rawID, len(d.id), maxAppIDLen)
		}
		return fmt.Errorf("apps[%d]: id %s contains characters outside a-z, 0-9, '-' and '_': "+
			"uppercase letters, dots and non-ASCII characters are not allowed",
			d.index, d.rawID)
	}
	return nil
}

// validateApp is check P2 for one App: the per-field rules, in requirement
// 2.11's order, returning on the first failure. Every value it inspects is the
// post-fallback, post-trim one (steps S4 and S5 already ran), which is what
// requirements 2.3-2.6 are phrased against — a field left empty on both the App
// and the Global_Config side arrives here as "" and is judged exactly like a
// field the operator never wrote.
func validateApp(d *appDraft) error {
	if err := validatePlatform(d); err != nil { // requirements 2.13, 2.14
		return err
	}
	if err := validateCredentials(d); err != nil { // requirement 2.3
		return err
	}
	if err := validateDomains(d); err != nil { // requirement 2.4
		return err
	}
	if err := validateUpload(d); err != nil { // requirement 2.5
		return err
	}
	if err := validateAdminOpenID(d); err != nil { // requirement 2.6
		return err
	}
	return validateName(d) // requirement 1.1
}

// validatePlatform enforces requirements 2.13 and 2.14: platform is exactly
// "feishu" or "lark". The comparison is case-sensitive, so "Feishu" and "LARK"
// are errors rather than silently accepted variants, and the empty string — the
// state an App reaches when neither it nor Global_Config set the field
// (requirement 3.13) — is an error too. There is no default: picking one would
// mean connecting a deployment to the wrong open platform without saying so.
func validatePlatform(d *appDraft) error {
	switch d.app.Platform {
	case PlatformFeishu, PlatformLark:
		return nil
	}
	return fmt.Errorf("%s: platform %q is invalid: it must be exactly %q or %q "+
		"(compared case-sensitively), and it selects this App's API and WebSocket endpoints",
		errTag(d), d.app.Platform, PlatformFeishu, PlatformLark)
}

// validateCredentials enforces requirement 2.3: the Lark app_id and app_secret
// must both be present. Without them the App could not authenticate at all, so
// starting up would only produce a stream of failed API calls. Both empty field
// names are listed in one message, which spares the operator a second load to
// discover the other one.
func validateCredentials(d *appDraft) error {
	var missing []string
	if d.app.AppID == "" {
		missing = append(missing, "app_id")
	}
	if d.app.AppSecret == "" {
		missing = append(missing, "app_secret")
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%s: required fields are empty: [%s]: set them in this apps[] entry "+
		"(or, for the deprecated fallback, at the top level)",
		errTag(d), strings.Join(missing, ","))
}

// validateDomains enforces requirement 2.4 for both of the App's domains. The
// normalization in step S5 already ran and parked its failures on the draft, so
// this reports them here — at requirement 2.11's position in the order — using
// the pre-normalization text, which is the string the operator can search for in
// their file.
//
// mail_domain being absent needs no separate branch: normalize.Domain rejects
// the empty string, so "missing" and "malformed" arrive through the same field.
// default_mail_domain is checked as well because step S5 only copies mail_domain
// into it when it is empty; an explicitly written bad value stays put and must
// not reach the domain allocator.
func validateDomains(d *appDraft) error {
	if d.mailDomainErr != nil {
		return fmt.Errorf("%s: mail_domain %q is invalid: %w",
			errTag(d), d.rawMailDomain, d.mailDomainErr)
	}
	if d.mailDomain == "" {
		return fmt.Errorf("%s: mail_domain %q is empty: it is required as this App's MX target",
			errTag(d), d.rawMailDomain)
	}
	if d.defaultMailDomainErr != nil {
		return fmt.Errorf("%s: default_mail_domain %q is invalid: %w",
			errTag(d), d.rawDefaultMailDomain, d.defaultMailDomainErr)
	}
	if d.defaultMailDomain == "" {
		return fmt.Errorf("%s: default_mail_domain %q is empty: it is required as the parent "+
			"domain for quick-start allocation", errTag(d), d.rawDefaultMailDomain)
	}
	return nil
}

// validateUpload enforces requirement 2.5: upload_url and upload_token are
// either both set or both empty. Half a configuration is always a mistake — a
// URL without a token would produce rejected uploads at runtime, a token without
// a URL would be silently dead — so the pair is rejected at startup, while
// leaving both empty simply turns the optional HTML upload off.
func validateUpload(d *appDraft) error {
	url, token := d.app.UploadURL, d.app.UploadToken
	if (url == "") == (token == "") {
		return nil
	}
	empty, set := "upload_url", "upload_token"
	if token == "" {
		empty, set = "upload_token", "upload_url"
	}
	return fmt.Errorf("%s: %s is empty while %s is set: configure both to enable HTML upload, "+
		"or leave both empty to disable it", errTag(d), empty, set)
}

// validateAdminOpenID enforces requirement 2.6 for a non-empty value: it must
// start with "ou_" and carry something after the prefix. An empty value is
// explicitly legal (requirement 2.7) — it means this App simply has no broadcast
// administrator and its broadcast feature stays unavailable — so the check is
// about catching a mistyped id, not about requiring one.
func validateAdminOpenID(d *appDraft) error {
	v := d.app.AdminOpenID
	if v == "" {
		return nil
	}
	if strings.HasPrefix(v, adminOpenIDPrefix) && len(v) > len(adminOpenIDPrefix) {
		return nil
	}
	return fmt.Errorf("%s: admin_open_id %q is invalid: it must start with %q and be longer "+
		"than that prefix, or be empty to leave this App without a broadcast administrator",
		errTag(d), v, adminOpenIDPrefix)
}

// validateName enforces requirement 1.1's length bound on the optional display
// name. The limit counts characters, not bytes, so a CJK name is not penalized
// for its encoding. An empty name is fine: it means "not configured" and is
// omitted from log lines entirely.
func validateName(d *appDraft) error {
	if n := utf8.RuneCountInString(d.app.Name); n > maxAppNameLen {
		return fmt.Errorf("%s: name is %d characters, which exceeds the maximum of %d",
			errTag(d), n, maxAppNameLen)
	}
	return nil
}

// validateUniqueLarkApps is check G3 (requirement 13.8): no two Apps may share
// the same (platform, Lark_App_ID) pair. Two WebSocket connections for one Lark
// application make the platform deliver each event twice, which would show up as
// duplicated cards and doubled broadcasts rather than as an obvious failure — so
// it is rejected at startup instead.
//
// The pair is what matters, not the Lark_App_ID alone: the same identifier under
// feishu and under lark is two different applications on two different open
// platforms, a legitimate cross-platform deployment, and is accepted. Both
// components are compared case-sensitively, matching how the platform treats
// them.
//
// drafts must already be in App_ID order, and the message lists every App_ID in
// the offending group, so the same file always produces the same message.
func validateUniqueLarkApps(sorted []*appDraft) error {
	type larkApp struct {
		platform  string
		larkAppID string
	}

	groups := make(map[larkApp][]string, len(sorted))
	order := make([]larkApp, 0, len(sorted))

	for _, d := range sorted {
		key := larkApp{platform: d.app.Platform, larkAppID: d.app.AppID}
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], d.id)
	}

	for _, key := range order {
		if ids := groups[key]; len(ids) > 1 {
			return fmt.Errorf("apps [%s] share platform %q and app_id %q: one Lark application "+
				"must be configured at most once, because two connections would deliver every "+
				"event twice", strings.Join(ids, ","), key.platform, key.larkAppID)
		}
	}
	return nil
}

// errTag renders an App's identity for a validation error as `app "<id>"
// (apps[<n>])`. Both parts are included on purpose: the App_ID is what
// requirements 2.3-2.6 and 2.13 ask for and what the operator will recognize,
// while the index is what makes the entry findable in a file where several Apps
// look alike. It is quoted rather than bare (unlike the log-side tag) because an
// error message is read by a human, not parsed by a log pipeline.
func errTag(d *appDraft) string {
	return fmt.Sprintf("app %q (apps[%d])", d.id, d.index)
}

// formatIndexes renders apps[] positions as `[0, 3]` for requirement 2.2's
// message. The indexes arrive in ascending order because the caller collects
// them while walking the array.
func formatIndexes(indexes []int) string {
	parts := make([]string, len(indexes))
	for i, idx := range indexes {
		parts[i] = fmt.Sprint(idx)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
