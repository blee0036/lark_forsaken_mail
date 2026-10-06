package testutil

import (
	"math/rand"
	"strings"
	"testing"
	"unicode"

	"github.com/leanovate/gopter"
)

// sampleSize is large enough that every weighted branch and every landmark of
// the identity generators is drawn, while keeping the self-test instant.
const sampleSize = 3000

// params returns deterministic GenParameters so a coverage assertion cannot
// flake on an unlucky seed.
func params(seed int64) *gopter.GenParameters {
	p := gopter.DefaultGenParameters()
	p.Rng = rand.New(rand.NewSource(seed))
	return p
}

// validAppIDRef is the literal restatement of requirement 2.1 used to check the
// generators against themselves. config.ValidAppID is the single production
// judge; a table-driven test on the config side keeps the two aligned.
func validAppIDRef(s string) bool {
	if len(s) < MinAppIDLen || len(s) > MaxAppIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(AppIDCharset, s[i]) < 0 {
			return false
		}
	}
	return true
}

func drawStrings(t *testing.T, g gopter.Gen, n int, seed int64) []string {
	t.Helper()
	p := params(seed)
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		value, ok := g(p).Retrieve()
		if !ok {
			t.Fatalf("draw %d: generator yielded no value", i)
		}
		s, ok := value.(string)
		if !ok {
			t.Fatalf("draw %d: got %T, want string", i, value)
		}
		out = append(out, s)
	}
	return out
}

func TestGenAppIDYieldsOnlyValidAppIDs(t *testing.T) {
	for i, id := range drawStrings(t, GenAppID(), sampleSize, 1) {
		if !validAppIDRef(id) {
			t.Fatalf("draw %d: GenAppID produced invalid App_ID %q", i, id)
		}
	}
}

// Requirement 15.26: the sample space must contain length-1 App_IDs and App_ID
// pairs where one is a prefix of the other, otherwise a substring-based log
// assertion would look sound while being false-positive prone.
func TestGenAppIDCoversMandatedLandmarks(t *testing.T) {
	seen := map[string]bool{}
	for _, id := range drawStrings(t, GenAppID(), sampleSize, 2) {
		seen[id] = true
	}
	for _, want := range []string{"a", "b", "ab", "team", "team-a"} {
		if !seen[want] {
			t.Errorf("GenAppID never produced mandated sample %q", want)
		}
	}
}

func TestGenAppIDCoversFullLengthRange(t *testing.T) {
	minLen, maxLen := MaxAppIDLen, MinAppIDLen
	for _, id := range drawStrings(t, GenAppID(), sampleSize, 3) {
		if len(id) < minLen {
			minLen = len(id)
		}
		if len(id) > maxLen {
			maxLen = len(id)
		}
	}
	if minLen != MinAppIDLen || maxLen != MaxAppIDLen {
		t.Errorf("GenAppID lengths span [%d,%d], want [%d,%d]", minLen, maxLen, MinAppIDLen, MaxAppIDLen)
	}
}

func TestGenAppIDPairIsAlwaysTwoDistinctValidAppIDs(t *testing.T) {
	g := GenAppIDPair()
	p := params(4)
	for i := 0; i < sampleSize; i++ {
		value, ok := g(p).Retrieve()
		if !ok {
			t.Fatalf("draw %d: generator yielded no value", i)
		}
		pair, ok := value.(AppIDPair)
		if !ok {
			t.Fatalf("draw %d: got %T, want AppIDPair", i, value)
		}
		if !validAppIDRef(pair.A) || !validAppIDRef(pair.B) {
			t.Fatalf("draw %d: invalid App_ID in pair %+v", i, pair)
		}
		if pair.A == pair.B {
			t.Fatalf("draw %d: pair members are equal (%q)", i, pair.A)
		}
	}
}

func TestGenAppIDPairCoversPrefixPairs(t *testing.T) {
	g := GenAppIDPair()
	p := params(5)
	seen := map[AppIDPair]bool{}
	for i := 0; i < sampleSize; i++ {
		value, _ := g(p).Retrieve()
		seen[value.(AppIDPair)] = true
	}
	for _, want := range []AppIDPair{
		{A: "a", B: "b"},
		{A: "a", B: "ab"},
		{A: "ab", B: "a"},
		{A: "team", B: "team-a"},
		{A: "team-a", B: "team"},
	} {
		if !seen[want] {
			t.Errorf("GenAppIDPair never produced mandated pair %+v", want)
		}
	}
}

// Requirements 15.1 and 15.17: every invalid category must be reachable, and no
// draw may accidentally be a valid App_ID.
func TestGenInvalidAppIDCoversEveryCategory(t *testing.T) {
	categories := map[string]func(string) bool{
		"empty":          func(s string) bool { return s == "" },
		"whitespaceOnly": func(s string) bool { return s != "" && strings.TrimSpace(s) == "" },
		"uppercase":      func(s string) bool { return isASCII(s) && strings.ToLower(s) != s },
		"dot":            func(s string) bool { return isASCII(s) && strings.Contains(s, ".") },
		"tooLong":        func(s string) bool { return len(s) > MaxAppIDLen },
		"nonASCII":       func(s string) bool { return !isASCII(s) },
	}
	hits := map[string]int{}
	for i, id := range drawStrings(t, GenInvalidAppID(), sampleSize, 6) {
		if validAppIDRef(id) {
			t.Fatalf("draw %d: GenInvalidAppID produced the valid App_ID %q", i, id)
		}
		for name, match := range categories {
			if match(id) {
				hits[name]++
			}
		}
	}
	for name := range categories {
		if hits[name] == 0 {
			t.Errorf("GenInvalidAppID never produced category %q", name)
		}
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func TestGenOpenIDDrawsFromSmallSharedPool(t *testing.T) {
	seen := map[string]bool{}
	for i, id := range drawStrings(t, GenOpenID(), 500, 7) {
		if !strings.HasPrefix(id, "ou_") {
			t.Fatalf("draw %d: open_id %q lacks the ou_ prefix", i, id)
		}
		seen[id] = true
	}
	if len(seen) < 2 || len(seen) > 3 {
		t.Errorf("GenOpenID pool has %d distinct values, want 2..3 so Apps collide on one user", len(seen))
	}
}

func TestGenSecretLengthAndPrintability(t *testing.T) {
	for i, s := range drawStrings(t, GenSecret(), sampleSize, 8) {
		if len(s) < MinSecretLen || len(s) > MaxSecretLen {
			t.Fatalf("draw %d: secret length %d outside [%d,%d]", i, len(s), MinSecretLen, MaxSecretLen)
		}
		for j := 0; j < len(s); j++ {
			if s[j] <= ' ' || s[j] > '~' {
				t.Fatalf("draw %d: secret byte %d (%q) is not printable ASCII", i, j, s[j])
			}
		}
	}
}

// The 8-byte-window leak assertion (Property 20) is only sound if credentials
// cannot share such a window. secretVariants consecutive draws must therefore
// be pairwise free of any common substring of length >= 8.
func TestGenSecretConsecutiveDrawsShareNoLongWindow(t *testing.T) {
	const window = 8
	secrets := drawStrings(t, GenSecret(), secretVariants, 9)
	for i := range secrets {
		for j := i + 1; j < len(secrets); j++ {
			if shared := commonSubstring(secrets[i], secrets[j], window); shared != "" {
				t.Fatalf("secrets %d and %d share the %d-byte window %q", i, j, window, shared)
			}
		}
	}
}

func TestSecretAlphabetsArePairwiseDisjoint(t *testing.T) {
	owner := map[byte]int{}
	for i, alphabet := range secretAlphabets {
		if len(alphabet) != secretAlphabetSize {
			t.Fatalf("alphabet %d has %d chars, want %d", i, len(alphabet), secretAlphabetSize)
		}
		for k := 0; k < len(alphabet); k++ {
			if prev, dup := owner[alphabet[k]]; dup {
				t.Fatalf("char %q shared by alphabets %d and %d", alphabet[k], prev, i)
			}
			owner[alphabet[k]] = i
		}
	}
}

// commonSubstring returns the first substring of length n shared by a and b, or
// "" when they share none.
func commonSubstring(a, b string, n int) string {
	for i := 0; i+n <= len(a); i++ {
		if strings.Contains(b, a[i:i+n]) {
			return a[i : i+n]
		}
	}
	return ""
}
