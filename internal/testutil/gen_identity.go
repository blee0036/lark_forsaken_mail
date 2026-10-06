// Package testutil holds the gopter generators shared by the property-based
// tests of the config / db / io / lark packages, so every package draws from
// the same input space (design: Testing Strategy).
//
// The package is deliberately plain (non-test) Go source: property tests live
// in other packages and must be able to import it.
//
// This file owns the *identity* generators (App_ID, open_id, credentials).
// It depends on gopter only — never on internal/config — so the identity
// generators can land before config.ValidAppID exists. The App_ID alphabet is
// therefore fixed here as a literal (AppIDCharset) and kept aligned with
// config.ValidAppID by a table-driven test on the config side.
package testutil

import (
	"strings"
	"sync/atomic"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
)

// App_ID shape, mirroring requirement 2.1: 1..64 bytes, only a-z / 0-9 / '-' /
// '_'. Uppercase letters, dots and any non-ASCII byte are invalid, which is why
// "Team-A" is rejected at config-validation time (requirement 15.17).
const (
	// AppIDCharset is the complete set of bytes a valid App_ID may contain.
	AppIDCharset = "abcdefghijklmnopqrstuvwxyz0123456789-_"
	// MinAppIDLen is the inclusive lower length bound of a valid App_ID.
	MinAppIDLen = 1
	// MaxAppIDLen is the inclusive upper length bound of a valid App_ID.
	MaxAppIDLen = 64
)

// appIDLandmarks are the App_IDs that MUST be reachable from GenAppID's sample
// space (requirement 15.26 and design "GenAppID 必须..."):
//
//   - length-1 IDs "a" / "b" — the shortest form requirement 2.1 allows;
//   - the prefix pairs ("a", "ab") and ("team", "team-a") — they prove that a
//     substring-based log assertion would produce false positives, which is why
//     Property 21 parses `app=` key/values instead.
//
// "default" (the App_ID migration assigns to legacy rows) and "renamed" (the
// Orphan_App_ID case of requirement 15.17) are landmarks for the same reason:
// tests need them to occur, not just to be possible.
var appIDLandmarks = []string{
	"a", "b", "ab", "ba",
	"team", "team-a", "team-b", "team_a",
	"default", "renamed",
	"a1", "1a", "-a", "a_",
	strings.Repeat("z", MaxAppIDLen),
}

// GenAppID generates only App_IDs that are valid per requirement 2.1, mixing
// the mandatory landmarks (appIDLandmarks) with uniformly random IDs so the
// sample space covers both the tricky short/prefix cases and the full alphabet
// and length range.
func GenAppID() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: gen.OneConstOf(asAnySlice(appIDLandmarks)...)},
		{Weight: 4, Gen: genRandomAppID()},
	})
}

// genRandomAppID draws a uniformly random valid App_ID: length 1..64 over
// AppIDCharset. No position is special — a leading '-' or '_' is valid.
func genRandomAppID() gopter.Gen {
	return func(params *gopter.GenParameters) *gopter.GenResult {
		n := MinAppIDLen + params.Rng.Intn(MaxAppIDLen-MinAppIDLen+1)
		return gopter.NewGenResult(randomString(params, AppIDCharset, n), gopter.NoShrinker)
	}
}

// AppIDPair is two *distinct* valid App_IDs, the input shape of the cross-App
// isolation properties (requirement 15.5): the same open_id acts under A and
// under B, and nothing done under A may be observable under B.
type AppIDPair struct {
	A string
	B string
}

// appIDLandmarkPairs are the pairs cross-App tests must actually see. Beyond
// the plain ("a", "b") case they include both orders of the prefix pairs, so a
// test cannot pass merely because the shorter ID happened to come first.
var appIDLandmarkPairs = []AppIDPair{
	{A: "a", B: "b"},
	{A: "b", B: "a"},
	{A: "a", B: "ab"},
	{A: "ab", B: "a"},
	{A: "team", B: "team-a"},
	{A: "team-a", B: "team"},
	{A: "team-a", B: "team-b"},
	{A: "a", B: "team-a"},
	{A: "default", B: "renamed"},
}

// GenAppIDPair generates two distinct valid App_IDs (A != B).
func GenAppIDPair() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: gen.OneConstOf(asAnySlice(appIDLandmarkPairs)...)},
		{Weight: 4, Gen: genRandomAppIDPair()},
	})
}

// genRandomAppIDPair draws two App_IDs from GenAppID and, on a collision,
// perturbs the second one instead of discarding the draw (a sieve here would
// turn landmark collisions into discarded property runs). The perturbation
// keeps B valid and makes it a prefix-neighbour of A, which is exactly the
// shape requirement 15.26 cares about.
func genRandomAppIDPair() gopter.Gen {
	base := GenAppID()
	return func(params *gopter.GenParameters) *gopter.GenResult {
		a := drawAppID(base, params)
		b := drawAppID(base, params)
		if a == b {
			b = perturbAppID(b)
		}
		return gopter.NewGenResult(AppIDPair{A: a, B: b}, gopter.NoShrinker)
	}
}

// perturbAppID returns a valid App_ID that differs from id: one byte longer
// when there is room, one byte shorter otherwise. Both directions stay inside
// 1..64 bytes and inside AppIDCharset.
func perturbAppID(id string) string {
	if len(id) < MaxAppIDLen {
		return id + "x"
	}
	return id[:len(id)-1]
}

// invalidAppIDsWhitespaceOnly holds blank-only IDs. They are invalid twice
// over: whitespace is outside AppIDCharset, and config trims the raw value
// before validating, so the trimmed form is empty (requirement 15.1).
var invalidAppIDsWhitespaceOnly = []string{" ", "  ", "\t", "\n", " \t ", "\r\n"}

// invalidAppIDsUppercase holds IDs rejected for case alone. "Team-A" is the
// case requirement 15.17 names explicitly.
var invalidAppIDsUppercase = []string{"Team-A", "A", "Default", "TEAM", "team-A", "teamA"}

// invalidAppIDsDot holds IDs rejected because '.' is outside AppIDCharset —
// the character a domain-like App_ID would carry (requirement 15.1).
var invalidAppIDsDot = []string{".", "a.b", "team.a", "app.", ".app", "a..b"}

// invalidAppIDsNonASCII holds IDs rejected for carrying non-ASCII bytes: CJK,
// a Latin-1 letter, German sharp s, a fullwidth letter and an emoji.
var invalidAppIDsNonASCII = []string{"团队", "チーム", "tëam", "straße", "ｔeam", "app-🚀", "ü"}

// GenInvalidAppID generates App_IDs that every layer must reject, one draw per
// invalid category: empty / whitespace-only / uppercase / containing a dot /
// longer than 64 bytes / non-ASCII (requirements 15.1, 15.17). Consumers use it
// for the negative side of config validation and for db's ErrInvalidAppID path.
func GenInvalidAppID() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 1, Gen: gen.OneConstOf("")},
		{Weight: 1, Gen: gen.OneConstOf(asAnySlice(invalidAppIDsWhitespaceOnly)...)},
		{Weight: 1, Gen: gen.OneConstOf(asAnySlice(invalidAppIDsUppercase)...)},
		{Weight: 1, Gen: gen.OneConstOf(asAnySlice(invalidAppIDsDot)...)},
		{Weight: 1, Gen: genOverlongAppID()},
		{Weight: 1, Gen: gen.OneConstOf(asAnySlice(invalidAppIDsNonASCII)...)},
	})
}

// genOverlongAppID draws an ID whose bytes are all legal but whose length is
// 65..100 — invalid on length only, so a validator that forgot the bound is
// caught even though the charset check passes.
func genOverlongAppID() gopter.Gen {
	const maxOverlong = 100
	return func(params *gopter.GenParameters) *gopter.GenResult {
		n := MaxAppIDLen + 1 + params.Rng.Intn(maxOverlong-MaxAppIDLen)
		return gopter.NewGenResult(randomString(params, AppIDCharset, n), gopter.NoShrinker)
	}
}

// openIDPool is intentionally tiny (three candidates) so that two Apps drawing
// an open_id independently frequently land on the *same* user — the collision
// requirement 15.5 is built on ("App_ID a and App_ID b using the same
// open_id"). Values follow the Lark shape: "ou_" plus 32 hex bytes.
var openIDPool = []string{
	"ou_0f5e1b7c4a2d9e8f3b6c1a4d7e0f2b59",
	"ou_9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c40",
	"ou_1234567890abcdef1234567890abcdef",
}

// GenOpenID generates a Lark open_id ("ou_" prefixed) from the small shared
// pool, so cross-App tests reuse one identity across Apps by construction.
func GenOpenID() gopter.Gen {
	return gen.OneConstOf(asAnySlice(openIDPool)...)
}

// Credential (app_secret / verification_token / encrypt_key / upload_token)
// generation, for the "no credential ever reaches a log line" property.
//
// The leak assertion scans the output for *every* 8-byte window of a
// credential, so two credentials sharing an 8-byte window would make it report
// a leak of the masked one when the other is legitimately printed. To rule that
// out structurally, each secret is drawn from its own alphabet and the
// alphabets are pairwise disjoint: two secrets from different variants share no
// byte at all, hence no common substring of any length.
const (
	// secretVariants is the number of pairwise-disjoint secret alphabets. Any
	// run of at most this many consecutively generated secrets is guaranteed
	// character-disjoint; beyond that the variant index wraps, which is fine
	// because only the credentials alive in one property iteration (at most a
	// handful of Apps times four fields) need to be mutually distinguishable.
	secretVariants = 22
	// secretAlphabetSize is the number of distinct bytes one secret uses.
	// 4 bytes per position over the 32-byte minimum length is 64 bits of
	// entropy, plenty for a leak-detection fixture.
	secretAlphabetSize = 4

	// MinSecretLen is the inclusive lower length bound of a generated secret.
	MinSecretLen = 32
	// MaxSecretLen is the inclusive upper length bound of a generated secret.
	MaxSecretLen = 64
)

// secretCharPool is the printable-ASCII pool the disjoint alphabets are carved
// out of. Space, '"', '\\' and '=' are excluded on purpose: they would collide
// with JSON escaping and with the whitespace/`key=value` log parsing the
// consuming assertions rely on.
const secretCharPool = "0123456789" +
	"ABCDEFGHIJKLMNOPQRSTUVWXYZ" +
	"abcdefghijklmnopqrstuvwxyz" +
	"!#$%&'()*+,-./:;<>?@[]^_{|}~"

// secretAlphabets[i] is the alphabet of variant i. Characters are taken with a
// stride of secretVariants so the alphabets are pairwise disjoint and each one
// still mixes digits, both letter cases and punctuation.
var secretAlphabets = buildSecretAlphabets()

func buildSecretAlphabets() []string {
	alphabets := make([]string, secretVariants)
	for i := range alphabets {
		var b strings.Builder
		for k := 0; k < secretAlphabetSize; k++ {
			b.WriteByte(secretCharPool[i+k*secretVariants])
		}
		alphabets[i] = b.String()
	}
	return alphabets
}

// secretVariantSeq hands out variant indices round-robin. It is package-level
// (not per-generator) on purpose: prop.ForAll(f, GenSecret(), GenSecret())
// builds two independent closures, and only shared state can keep those two
// draws on disjoint alphabets. The trade-off is that the exact bytes of a
// secret are not reproducible from the gopter seed alone — acceptable here
// because no assertion depends on a specific credential value, only on
// credentials being high-entropy and mutually disjoint.
var secretVariantSeq atomic.Uint64

// GenSecret generates a 32..64 byte printable credential. Any two secrets from
// at most secretVariants consecutive draws share no common substring of length
// >= 8 (in fact no character at all), which is what makes the 8-byte-window
// leak assertion free of false positives.
func GenSecret() gopter.Gen {
	return func(params *gopter.GenParameters) *gopter.GenResult {
		variant := int((secretVariantSeq.Add(1) - 1) % secretVariants)
		n := MinSecretLen + params.Rng.Intn(MaxSecretLen-MinSecretLen+1)
		return gopter.NewGenResult(randomString(params, secretAlphabets[variant], n), gopter.NoShrinker)
	}
}

// randomString builds an n-byte string over charset using only the generator's
// RNG (gopter requires generators to be reproducible from GenParameters).
func randomString(params *gopter.GenParameters, charset string, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = charset[params.Rng.Intn(len(charset))]
	}
	return string(b)
}

// drawAppID retrieves one App_ID from an App_ID generator. GenAppID never
// yields an empty result (no sieve, never nil), so the fallback is unreachable;
// it exists so a future sieve cannot silently inject an invalid "" App_ID.
func drawAppID(g gopter.Gen, params *gopter.GenParameters) string {
	value, ok := g(params).Retrieve()
	if !ok {
		return "a"
	}
	id, ok := value.(string)
	if !ok || id == "" {
		return "a"
	}
	return id
}

// asAnySlice adapts a typed slice to the []interface{} gen.OneConstOf takes.
func asAnySlice[T any](values []T) []interface{} {
	out := make([]interface{}, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
