package normalize

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/net/idna"
)

// Sentinel errors returned by the normalization functions. Callers may use
// errors.Is to distinguish the malformed-input cases from IDNA validation
// failures (which are wrapped with %w and carry the offending value).
var (
	// ErrEmptyDomain is returned by Domain when the input is empty after
	// trimming surrounding whitespace and trailing DNS dots.
	ErrEmptyDomain = errors.New("normalize: empty domain")
	// ErrEmptyEmail is returned by Email when the input is empty after trimming
	// surrounding whitespace.
	ErrEmptyEmail = errors.New("normalize: empty email")
	// ErrMissingAt is returned by Email when the input contains no '@' separator.
	ErrMissingAt = errors.New("normalize: email missing '@' separator")
	// ErrEmptyLocalPart is returned by Email when the local part (everything
	// before the last '@') is empty.
	ErrEmptyLocalPart = errors.New("normalize: empty local part")
)

// domainProfile is the single IDNA profile used for all domain normalization.
//
//   - MapForLookup performs UTS #46 mapping (case folding to lowercase, Unicode
//     normalization, width mapping) and enforces STD3 hostname rules, so
//     characters that are not valid in DNS host names (spaces, '_', '/', ...)
//     are rejected.
//   - BidiRule adds the RFC 5893 Bidi validation recommended for any code that
//     relies on proper label validation.
//   - Transitional(false) selects the modern, non-transitional IDNA2008 mapping
//     (for example "ß" is preserved rather than rewritten to "ss"), which keeps
//     the transformation stable across x/net versions.
//
// A *idna.Profile is safe for concurrent use, so a single package-level value
// is shared by all callers.
var domainProfile = idna.New(
	idna.MapForLookup(),
	idna.BidiRule(),
	idna.Transitional(false),
)

// Domain normalizes a DNS domain name into its canonical form for use as the
// authoritative storage/routing key (requirement 19.1/19.2). It:
//
//  1. trims surrounding whitespace,
//  2. strips any trailing DNS root dot(s),
//  3. lowercases and converts to punycode (ASCII) via IDNA2008.
//
// The result is deterministic and idempotent: Domain(x) equals
// Domain(Domain(x)) for every input for which the first call succeeds. Empty or
// malformed input yields an empty string and a non-nil error.
func Domain(s string) (string, error) {
	s = strings.TrimSpace(s)
	// Strip trailing DNS root dot(s) before the IDNA conversion: a trailing dot
	// would otherwise be interpreted as an empty final label and rejected.
	s = strings.TrimRight(s, ".")
	if s == "" {
		return "", ErrEmptyDomain
	}
	ascii, err := domainProfile.ToASCII(s)
	if err != nil {
		// ToASCII returns a (partially) processed string alongside the error;
		// discard it so callers never persist a half-normalized value.
		return "", fmt.Errorf("normalize: invalid domain %q: %w", s, err)
	}
	// The profile already case-folds during mapping; ToLower makes the lowercase
	// invariant explicit and is a no-op for the lowercase ASCII that punycode
	// emits.
	return strings.ToLower(ascii), nil
}

// Email normalizes an email address into its canonical form for use as the
// authoritative storage/routing key (requirement 19.1/19.3). The address is
// split on the LAST '@': the domain part is normalized via Domain and the local
// part is lowercased.
//
// Lowercasing the local part makes it case-INSENSITIVE. This is an explicit
// design tradeoff: a single normalized value is then used consistently at every
// entry point (SMTP envelope routing, domain binding, and block lists), so a
// bound address always matches the routed address.
//
// The result is deterministic and idempotent. An error is returned when the
// input is empty, contains no '@', or has an empty local or domain part.
func Email(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ErrEmptyEmail
	}
	// Split on the last '@' so the domain (everything after it) is unambiguous
	// even for the rare local part that itself contains '@'.
	at := strings.LastIndex(s, "@")
	if at < 0 {
		return "", ErrMissingAt
	}
	local, domain := s[:at], s[at+1:]
	if local == "" {
		return "", ErrEmptyLocalPart
	}
	// Domain performs its own empty/invalid validation, including the empty
	// domain case ("user@").
	normDomain, err := Domain(domain)
	if err != nil {
		return "", err
	}
	return strings.ToLower(local) + "@" + normDomain, nil
}
