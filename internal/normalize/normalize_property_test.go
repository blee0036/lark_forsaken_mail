package normalize

// normalize_property_test.go owns Property 6 of the multi-app-support design:
// domain normalization is DETERMINISTIC, IDEMPOTENT and length-bounded, and a
// rejected input never leaks a half-normalized value.
//
// Validates: Requirements 1.7, 6.6

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/prop"

	"lark-forsaken-mail/internal/testutil"
)

// minSuccessfulTests is the number of accepted samples the property must survive.
const minSuccessfulTests = 200

// newPropFailure builds the non-empty string a gopter property returns when a
// check fails, so the counter-example carries a formatted explanation. An empty
// string means the property held for this sample.
func newPropFailure(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// propertyParams returns the shared gopter parameters for this file.
func propertyParams() *gopter.TestParameters {
	params := gopter.DefaultTestParameters()
	params.MinSuccessfulTests = minSuccessfulTests
	return params
}

// isLowerASCII reports whether s is pure ASCII with no uppercase letter, i.e.
// the shape Domain promises for every value it returns.
func isLowerASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || (c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// longestLabel returns the length of the longest dot-separated label of s.
func longestLabel(s string) int {
	longest := 0
	for _, label := range strings.Split(s, ".") {
		if len(label) > longest {
			longest = len(label)
		}
	}
	return longest
}

// TestDomainNormalizationProperty is Property 6.
//
// For every raw domain spelling a user or a remote peer might send:
//
//   - on success the result is idempotent (Domain(y) == y), lowercase ASCII, at
//     most MaxDomainLength characters in total and MaxLabelLength per label;
//   - on failure the returned string is empty, so a caller can never persist a
//     partially normalized host name;
//   - an ASCII input that already breaks a DNS length limit is always rejected
//     (punycode never shrinks an ASCII value, so the limits can be checked on
//     the input directly for that category).
//
// Validates: Requirements 1.7, 6.6
//
// Feature: multi-app-support, Property 6: 对于任意输入字符串 x，若 normalize.Domain(x) 成功返回 y，则 normalize.Domain(y) == y（幂等）、y 全为小写 ASCII、总长度 ≤ 253 且每个标签长度 ≤ 63；若规范化后会越过上述长度上限，则必返回错误而非半规范化值。
func TestDomainNormalizationProperty(t *testing.T) {
	properties := gopter.NewProperties(propertyParams())

	properties.Property("Domain is deterministic, idempotent and length-bounded", prop.ForAll(
		func(raw string) string {
			got, err := Domain(raw)

			// Determinism: the same input always yields the same outcome.
			again, errAgain := Domain(raw)
			if got != again || (err == nil) != (errAgain == nil) {
				return newPropFailure("Domain(%q) is not deterministic: (%q, %v) then (%q, %v)",
					raw, got, err, again, errAgain)
			}

			if err != nil {
				// Rejected input must not leak a half-normalized value.
				if got != "" {
					return newPropFailure("Domain(%q) failed with %v but returned %q, want %q",
						raw, err, got, "")
				}
				return ""
			}

			if got == "" {
				return newPropFailure("Domain(%q) succeeded but returned an empty string", raw)
			}
			// Idempotence: normalizing the normalized form is a no-op.
			second, err := Domain(got)
			if err != nil {
				return newPropFailure("Domain(%q) = %q, but re-normalizing it failed: %v", raw, got, err)
			}
			if second != got {
				return newPropFailure("Domain is not idempotent: Domain(%q) = %q, Domain(%q) = %q",
					raw, got, got, second)
			}
			if !isLowerASCII(got) {
				return newPropFailure("Domain(%q) = %q is not lowercase ASCII", raw, got)
			}
			if len(got) > MaxDomainLength {
				return newPropFailure("Domain(%q) = %q is %d characters, want at most %d",
					raw, got, len(got), MaxDomainLength)
			}
			if longest := longestLabel(got); longest > MaxLabelLength {
				return newPropFailure("Domain(%q) = %q has a %d-character label, want at most %d",
					raw, got, longest, MaxLabelLength)
			}
			// Trailing root dots must be gone, and no label may be empty.
			for _, label := range strings.Split(got, ".") {
				if label == "" {
					return newPropFailure("Domain(%q) = %q contains an empty label", raw, got)
				}
			}

			// An over-long ASCII input can never be accepted: the IDNA mapping
			// leaves ASCII length untouched.
			trimmed := strings.TrimRight(strings.TrimSpace(raw), ".")
			if isASCII(trimmed) {
				if len(trimmed) > MaxDomainLength {
					return newPropFailure("Domain(%q) accepted a %d-character ASCII input (max %d)",
						raw, len(trimmed), MaxDomainLength)
				}
				if longest := longestLabel(trimmed); longest > MaxLabelLength {
					return newPropFailure("Domain(%q) accepted an ASCII input with a %d-character label (max %d)",
						raw, longest, MaxLabelLength)
				}
			}
			return ""
		},
		testutil.GenDomain(),
	))

	properties.TestingRun(t)
}

// isASCII reports whether s contains only ASCII bytes.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// TestDomainLengthBoundaries pins the exact length limits with table-driven
// cases, which the randomized property cannot guarantee to hit.
//
// Validates: Requirements 1.7, 6.6
func TestDomainLengthBoundaries(t *testing.T) {
	// 63 + 1 + 63 + 1 + 63 + 1 + 61 = 253 characters, every label within the
	// label limit, so only the total-length rule is under test.
	at253 := strings.Join([]string{
		strings.Repeat("a", 63),
		strings.Repeat("b", 63),
		strings.Repeat("c", 63),
		strings.Repeat("d", 61),
	}, ".")
	// One character more: 254 characters in total.
	at254 := strings.Join([]string{
		strings.Repeat("a", 63),
		strings.Repeat("b", 63),
		strings.Repeat("c", 63),
		strings.Repeat("d", 62),
	}, ".")

	label63 := strings.Repeat("l", 63) + ".example"
	label64 := strings.Repeat("l", 64) + ".example"

	tests := []struct {
		name    string
		in      string
		want    string
		wantErr error
	}{
		{name: "total length 253 accepted", in: at253, want: at253},
		{name: "total length 253 accepted with trailing root dot", in: at253 + ".", want: at253},
		{name: "total length 254 rejected", in: at254, wantErr: ErrDomainTooLong},
		{name: "label of 63 accepted", in: label63, want: label63},
		{name: "label of 64 rejected", in: label64, wantErr: ErrLabelTooLong},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			got, err := Domain(tt.in)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Domain(%d-char input) error = %v, want %v", len(tt.in), err, tt.wantErr)
				}
				if got != "" {
					t.Fatalf("Domain(%d-char input) = %q, want empty string on error", len(tt.in), got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Domain(%d-char input) unexpected error: %v", len(tt.in), err)
			}
			if got != tt.want {
				t.Fatalf("Domain(%d-char input) = %q, want %q", len(tt.in), got, tt.want)
			}
			if len(got) > MaxDomainLength {
				t.Fatalf("Domain returned %d characters, want at most %d", len(got), MaxDomainLength)
			}
			if longest := longestLabel(got); longest > MaxLabelLength {
				t.Fatalf("Domain returned a %d-character label, want at most %d", longest, MaxLabelLength)
			}
		})
	}
}
