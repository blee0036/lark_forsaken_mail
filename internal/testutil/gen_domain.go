package testutil

// gen_domain.go holds the shared gopter generators for the three input spaces
// that drive the domain-normalization and inbound-routing properties:
//
//   - GenDomain       — raw domain-name spellings (valid and invalid), for the
//     normalization property (Property 6, requirements 1.7 / 6.6).
//   - GenEnvelope     — a complete SMTP RCPT TO list together with the routing
//     fixture it implies, for the routing properties (Property 11 / 12,
//     requirement 15.7).
//   - GenMIMEHeaders  — To/Cc/Bcc header bodies that deliberately CONFLICT with
//     the envelope, so a test can prove routing consults the
//     envelope only (requirement 8.1).
//
// The file deliberately depends on nothing but gopter and the standard library.
// In particular it does NOT import internal/normalize: the expected normalized
// forms are constructed here by hand so that the normalization property tests
// the implementation against an independent oracle rather than against itself.
//
// All generated values are derived exclusively from the gopter RNG, so every
// generator is reproducible for a given seed.

import (
	"reflect"
	"strings"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
)

// ---------------------------------------------------------------------------
// Shared address namespaces
// ---------------------------------------------------------------------------
//
// The pools below are split so that category membership is decidable by
// construction, without re-implementing normalization:
//
//   - boundDomainPool   — all under ".hit.example"; may be declared bound.
//   - unboundDomainPool — never under ".hit.example"; never declared bound, so
//     an address here is guaranteed to be a routing miss.
//   - envelopeLocals / forgedLocals are DISJOINT local-part namespaces. Envelope
//     recipients only ever use envelopeLocals and MIME headers only ever use
//     forgedLocals, which is what makes every generated header address absent
//     from the envelope — the conflict GenMIMEHeaders exists to create.
var (
	// boundDomainPool holds the domains GenEnvelope may declare as bound. Every
	// entry is already in normalized form (lowercase ASCII, total length <= 253,
	// every label <= 63), so normalizing it is the identity function. The pool is
	// small on purpose: reuse across recipients is what produces several hits for
	// one owner, and hence the grouping/dedup pressure the routing property needs.
	boundDomainPool = []string{
		"hit.example",
		"a.hit.example",
		"one.hit.example",
		"two.hit.example",
		"team-a.hit.example",
		"n0de.hit.example",
	}

	// unboundDomainPool holds domains that are normalizable but never bound, so
	// a recipient built from one of them must be silently skipped by routing.
	unboundDomainPool = []string{
		"miss.example",
		"nobody.miss.example",
		"unbound.miss.example",
		"stranger.miss.test",
	}

	// envelopeLocals are the local parts used for envelope recipients. All
	// lowercase and alphanumeric, so lowercasing them is the identity function.
	envelopeLocals = []string{"alice", "bob", "erin", "frank", "u1"}

	// forgedLocals are the local parts used for MIME To/Cc/Bcc addresses. The set
	// is disjoint from envelopeLocals so a header address can never coincide with
	// an envelope recipient.
	forgedLocals = []string{"victim", "carol", "spoofed", "forged"}

	// forgedDisplayNames are optional display names for header addresses; they
	// exercise the "Name <addr>" spelling that must not be mistaken for an
	// envelope recipient either.
	forgedDisplayNames = []string{"Carol", "Victim User", "妄想", "A. Forger"}

	// asciiLabels / asciiTLDs build syntactically valid, already-normalized
	// ASCII domains.
	asciiLabels = []string{"example", "mail", "corp", "a", "x1", "my-team", "n0de"}
	asciiTLDs   = []string{"com", "example", "net", "test", "invalid"}

	// idnLabels / idnTLDs build internationalized domains: CJK, Hangul, German
	// sharp s and umlauts, and an emoji. All of them are accepted by the
	// non-transitional IDNA2008 lookup profile and all of them GROW once
	// punycode-encoded, which is exactly the pressure the length checks need —
	// a label that looks short in Unicode can exceed the ASCII label limit.
	idnLabels = []string{"例子", "公司", "テスト", "회사", "straße", "grüße", "smile🙂", "日本語"}
	idnTLDs   = []string{"公司", "テスト", "com", "example"}

	// illegalDomainChars are characters that STD3 host rules reject inside a
	// domain. They are inserted in the MIDDLE of an otherwise valid domain: a
	// leading or trailing space would merely be trimmed and yield a valid value.
	illegalDomainChars = []string{" ", "_", "/"}
)

// unnormalizableAddrs are full addresses that DO carry a domain part but cannot
// be normalized: an illegal host character, a label over 63 characters, a total
// length over 253 characters, or an empty local part.
var unnormalizableAddrs = []string{
	"user@bad_domain.example",                      // '_' violates STD3 host rules
	"user@exa mple.example",                        // space inside the domain
	"user@slash/es.example",                        // '/' is not a host character
	"user@" + strings.Repeat("l", 64) + ".example", // label over MaxLabelLength
	"user@" + strings.Repeat("m", 80) + ".example", // label far over the limit
	"user@" + repeatedLabelDomain(260),             // total over MaxDomainLength
	"user@" + repeatedLabelDomain(300),             // total far over the limit
	"@no.local.part.example",                       // empty local part
}

// noDomainAddrs are recipients with no usable domain part at all: no '@'
// separator, or an empty domain after it (including forms that only become
// empty once surrounding whitespace is trimmed).
var noDomainAddrs = []string{
	"plainaddress",
	"alice",
	"alice@",
	"alice@   ",
	"   ",
	"",
}

// ---------------------------------------------------------------------------
// GenDomain
// ---------------------------------------------------------------------------

// GenDomain generates raw domain-name spellings as a user or a remote SMTP peer
// might write them, mixing the categories the normalization layer has to cope
// with (requirement 15.1):
//
//   - plain ASCII, already in normalized form;
//   - mixed-case ASCII (must fold to lowercase);
//   - internationalized labels — CJK, Hangul, German ß/ü and emoji — which are
//     accepted and punycode-encoded, growing well beyond their Unicode length;
//   - one to three trailing DNS root dots (must be stripped);
//   - a single label of 64..100 characters (over MaxLabelLength);
//   - a total length of 254..300 characters (over MaxDomainLength);
//   - an illegal host character (space, underscore, slash) inside the value.
//
// Both accepted and rejected inputs are produced on purpose: the normalization
// property asserts idempotence and the length bounds on success AND asserts that
// a failure yields an empty string rather than a half-normalized value, so it
// needs samples on both sides of the boundary.
//
// The generated value is a string.
func GenDomain() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 6, Gen: genASCIIDomain()},
		{Weight: 3, Gen: genMixedCaseDomain()},
		{Weight: 3, Gen: genIDNDomain()},
		{Weight: 2, Gen: genTrailingDotDomain()},
		{Weight: 2, Gen: genOverLongLabelDomain()},
		{Weight: 2, Gen: genOverLongDomain()},
		{Weight: 2, Gen: genIllegalCharDomain()},
	})
}

// genASCIIDomain generates a valid, already-normalized ASCII domain of two to
// four labels.
func genASCIIDomain() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(1, 3),
		gen.SliceOfN(3, gen.IntRange(0, 255)),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) string {
		count := vals[0].(int)
		picks := vals[1].([]int)
		labels := make([]string, 0, count+1)
		for i := 0; i < count; i++ {
			labels = append(labels, asciiLabels[picks[i]%len(asciiLabels)])
		}
		labels = append(labels, asciiTLDs[vals[2].(int)%len(asciiTLDs)])
		return strings.Join(labels, ".")
	})
}

// genMixedCaseDomain generates a valid ASCII domain with an arbitrary mix of
// upper- and lowercase characters.
func genMixedCaseDomain() gopter.Gen {
	return gopter.CombineGens(
		genASCIIDomain(),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) string {
		return mixCase(vals[0].(string), vals[1].(int))
	})
}

// genIDNDomain generates a domain with one or two non-ASCII labels plus a
// possibly non-ASCII TLD.
func genIDNDomain() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(1, 2),
		gen.SliceOfN(2, gen.IntRange(0, 255)),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) string {
		count := vals[0].(int)
		picks := vals[1].([]int)
		labels := make([]string, 0, count+1)
		for i := 0; i < count; i++ {
			labels = append(labels, idnLabels[picks[i]%len(idnLabels)])
		}
		labels = append(labels, idnTLDs[vals[2].(int)%len(idnTLDs)])
		return strings.Join(labels, ".")
	})
}

// genTrailingDotDomain appends one to three DNS root dots to an ASCII or IDN
// domain.
func genTrailingDotDomain() gopter.Gen {
	return gopter.CombineGens(
		gen.OneGenOf(genASCIIDomain(), genIDNDomain()),
		gen.IntRange(1, 3),
	).Map(func(vals []interface{}) string {
		return vals[0].(string) + strings.Repeat(".", vals[1].(int))
	})
}

// genOverLongLabelDomain generates a domain whose FIRST label is 64..100
// characters long while the total length stays well inside MaxDomainLength, so
// only the per-label limit is violated.
func genOverLongLabelDomain() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(64, 100),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) string {
		return strings.Repeat("a", vals[0].(int)) + "." + asciiTLDs[vals[1].(int)%len(asciiTLDs)]
	})
}

// genOverLongDomain generates a domain of exactly 254..300 characters built from
// short labels, so only the total-length limit is violated.
func genOverLongDomain() gopter.Gen {
	return gen.IntRange(254, 300).Map(func(total int) string {
		return repeatedLabelDomain(total)
	})
}

// genIllegalCharDomain injects a space, underscore or slash INSIDE an otherwise
// valid ASCII domain.
func genIllegalCharDomain() gopter.Gen {
	return gopter.CombineGens(
		genASCIIDomain(),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) string {
		base := vals[0].(string)
		bad := illegalDomainChars[vals[1].(int)%len(illegalDomainChars)]
		// Position 1..len(base)-1 keeps the offending character away from both
		// ends, where a space would simply be trimmed away.
		at := 1 + vals[2].(int)%(len(base)-1)
		return base[:at] + bad + base[at:]
	})
}

// mixCase flips the case of roughly half the ASCII letters of s, choosing which
// ones from seed so the result is reproducible.
func mixCase(s string, seed int) string {
	b := []byte(s)
	for i := range b {
		if (i+seed)%2 != 0 {
			continue
		}
		if b[i] >= 'a' && b[i] <= 'z' {
			b[i] -= 'a' - 'A'
		}
	}
	return string(b)
}

// repeatedLabelDomain builds a domain of EXACTLY total characters from labels of
// at most 21 characters, so the total-length limit can be exceeded without also
// exceeding the per-label limit. total must be positive.
func repeatedLabelDomain(total int) string {
	const labelLen = 20
	if total <= 0 {
		return ""
	}
	var sb strings.Builder
	for sb.Len() < total {
		remaining := total - sb.Len()
		if sb.Len() > 0 {
			if remaining == 1 {
				// A dot would need a character after it; grow the current label
				// by one instead (21 characters, still under the label limit).
				sb.WriteString("a")
				break
			}
			sb.WriteByte('.')
			remaining--
		}
		if remaining > labelLen {
			remaining = labelLen
		}
		sb.WriteString(strings.Repeat("a", remaining))
	}
	return sb.String()
}

// ---------------------------------------------------------------------------
// GenEnvelope
// ---------------------------------------------------------------------------

// AddrKind classifies a generated envelope recipient. The categories are the
// ones inbound routing has to distinguish (requirement 15.7).
type AddrKind string

const (
	// AddrHit is a recipient whose domain is declared bound in Envelope.Bound
	// and must therefore be routed to that domain's owner.
	AddrHit AddrKind = "hit"
	// AddrDuplicateHit is a repetition of an EARLIER hit — possibly spelled
	// differently — which must normalize to the same address and be delivered
	// only once.
	AddrDuplicateHit AddrKind = "duplicate-hit"
	// AddrUnbound is a normalizable recipient whose domain is never bound, so it
	// must be silently skipped.
	AddrUnbound AddrKind = "unbound"
	// AddrUnnormalizable is a recipient that has a domain part but cannot be
	// normalized (illegal character, over-long label or total, empty local part).
	AddrUnnormalizable AddrKind = "unnormalizable"
	// AddrNoDomain is a recipient with no usable domain part at all.
	AddrNoDomain AddrKind = "no-domain"
)

// EnvelopeRcpt is one generated RCPT TO entry together with everything a test
// needs to state the expected routing outcome for it.
type EnvelopeRcpt struct {
	// Raw is the recipient exactly as it appears on the RCPT TO command. For hits
	// it may be spelled with mixed case and/or a trailing root dot.
	Raw string
	// Kind is the routing category this entry was generated for.
	Kind AddrKind
	// Addr is the expected normalized address; empty unless Kind is AddrHit or
	// AddrDuplicateHit.
	Addr string
	// Domain is the expected normalized domain; empty unless Kind is AddrHit or
	// AddrDuplicateHit.
	Domain string
	// OwnerIdx is the owner slot this entry routes to, or -1 when it must not be
	// routed at all.
	OwnerIdx int
}

// BoundDomain is a domain the test must bind before exercising routing, along
// with the owner slot it belongs to. A domain appears at most once: domains are
// globally unique across owners and apps (requirement 4.1).
type BoundDomain struct {
	Domain   string
	OwnerIdx int
}

// HitGroup is the expected per-owner delivery group: the deduplicated normalized
// hit addresses in first-seen envelope order.
type HitGroup struct {
	OwnerIdx int
	Addrs    []string
}

// Envelope is a generated RCPT TO list plus the routing fixture it implies.
//
// Owners are identified by an INDEX (an "owner slot"), not by an App_ID or an
// open_id: the caller maps slot i to whatever (App_ID, open_id) pair its
// scenario needs. That keeps this generator independent of the identity
// generators and lets the same envelope drive a single-app test and a
// four-app cross-isolation test.
type Envelope struct {
	// Rcpts is the RCPT TO list in command order, duplicates preserved.
	Rcpts []EnvelopeRcpt
	// Bound lists the domains to bind before routing, in first-seen order.
	Bound []BoundDomain
	// OwnerSlots is the number of distinct owner slots referenced, 1..4.
	OwnerSlots int
}

// RawRcpts returns the RCPT TO list as it goes on the wire.
func (e Envelope) RawRcpts() []string {
	out := make([]string, len(e.Rcpts))
	for i, r := range e.Rcpts {
		out[i] = r.Raw
	}
	return out
}

// HitGroups returns the expected delivery groups: one per owner slot that has at
// least one hit, in FIRST-HIT order, each holding that owner's normalized
// addresses deduplicated and in first-seen order. A test that expects groups
// ordered by App_ID instead can sort the result with its own slot-to-App_ID
// mapping; the per-group address order is unaffected by that choice.
func (e Envelope) HitGroups() []HitGroup {
	var groups []HitGroup
	at := make(map[int]int)               // owner slot -> index in groups
	seen := make(map[int]map[string]bool) // owner slot -> addresses already added
	for _, r := range e.Rcpts {
		if r.OwnerIdx < 0 {
			continue
		}
		i, ok := at[r.OwnerIdx]
		if !ok {
			i = len(groups)
			at[r.OwnerIdx] = i
			seen[r.OwnerIdx] = make(map[string]bool)
			groups = append(groups, HitGroup{OwnerIdx: r.OwnerIdx})
		}
		if seen[r.OwnerIdx][r.Addr] {
			continue
		}
		seen[r.OwnerIdx][r.Addr] = true
		groups[i].Addrs = append(groups[i].Addrs, r.Addr)
	}
	return groups
}

// maxEnvelopeRcpts is the upper bound on the generated RCPT TO list length. The
// lower bound is 0: an envelope with no recipient at all must be handled without
// any delivery and without an error.
const maxEnvelopeRcpts = 12

// maxOwnerSlots is the upper bound on the number of distinct owners referenced
// by one envelope, matching the 1..4 app count of the routing property.
const maxOwnerSlots = 4

// rcptSpec is the raw, pool-independent draw for one recipient. Selectors are
// plain integers reduced modulo the pool sizes at assembly time, so the pools
// can grow without changing the generator.
type rcptSpec struct {
	kind    AddrKind
	domainI int
	localI  int
	ownerI  int
	variant int
}

// GenEnvelope generates an SMTP RCPT TO list of 0..12 recipients whose
// categories are drawn by weight — hit, repeated hit, unbound, unnormalizable
// and no-domain-part — together with the domain bindings those hits imply
// (requirement 15.7).
//
// Weights favour hits so that most samples exercise real delivery, while every
// skip reason stays frequent enough to appear in a 100-iteration run. Hits reuse
// a small domain pool and a small owner-slot range, which is what produces the
// interesting shapes: several addresses for one owner, several owners in one
// envelope, and the same address twice in different spellings.
//
// The generated value is an Envelope.
func GenEnvelope() gopter.Gen {
	return gen.IntRange(0, maxEnvelopeRcpts).FlatMap(func(v interface{}) gopter.Gen {
		return gopter.CombineGens(
			gen.IntRange(1, maxOwnerSlots),
			gen.SliceOfN(v.(int), genRcptSpec()),
		).Map(func(vals []interface{}) Envelope {
			return buildEnvelope(vals[0].(int), vals[1].([]rcptSpec))
		})
	}, reflect.TypeOf(Envelope{}))
}

// genRcptSpec draws one recipient category plus the selectors used to build it.
func genRcptSpec() gopter.Gen {
	return gopter.CombineGens(
		genAddrKind(),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) rcptSpec {
		return rcptSpec{
			kind:    vals[0].(AddrKind),
			domainI: vals[1].(int),
			localI:  vals[2].(int),
			ownerI:  vals[3].(int),
			variant: vals[4].(int),
		}
	})
}

// genAddrKind draws a recipient category by weight.
func genAddrKind() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 5, Gen: gen.Const(AddrHit)},
		{Weight: 2, Gen: gen.Const(AddrDuplicateHit)},
		{Weight: 3, Gen: gen.Const(AddrUnbound)},
		{Weight: 2, Gen: gen.Const(AddrUnnormalizable)},
		{Weight: 2, Gen: gen.Const(AddrNoDomain)},
	})
}

// buildEnvelope turns the drawn specs into a consistent Envelope: a domain is
// bound to exactly one owner slot, a repeated hit really repeats an earlier one,
// and unbound recipients never collide with a bound domain.
func buildEnvelope(ownerSlots int, specs []rcptSpec) Envelope {
	env := Envelope{OwnerSlots: ownerSlots}
	owners := make(map[string]int) // normalized domain -> owner slot
	var hits []int                 // indices in env.Rcpts of hit/duplicate entries

	for _, sp := range specs {
		kind := sp.kind
		if kind == AddrDuplicateHit && len(hits) == 0 {
			kind = AddrHit // nothing generated yet that could be repeated
		}
		switch kind {
		case AddrHit:
			domain := boundDomainPool[sp.domainI%len(boundDomainPool)]
			owner, bound := owners[domain]
			if !bound {
				// First use of this domain fixes its owner for the whole
				// envelope: a domain has exactly one owner (requirement 4.1).
				owner = sp.ownerI % ownerSlots
				owners[domain] = owner
				env.Bound = append(env.Bound, BoundDomain{Domain: domain, OwnerIdx: owner})
			}
			addr := envelopeLocals[sp.localI%len(envelopeLocals)] + "@" + domain
			env.Rcpts = append(env.Rcpts, EnvelopeRcpt{
				Raw:      spell(addr, sp.variant),
				Kind:     AddrHit,
				Addr:     addr,
				Domain:   domain,
				OwnerIdx: owner,
			})
			hits = append(hits, len(env.Rcpts)-1)

		case AddrDuplicateHit:
			src := env.Rcpts[hits[sp.variant%len(hits)]]
			env.Rcpts = append(env.Rcpts, EnvelopeRcpt{
				// A different spelling of the same address: routing must
				// normalize before deduplicating.
				Raw:      spell(src.Addr, sp.variant+1),
				Kind:     AddrDuplicateHit,
				Addr:     src.Addr,
				Domain:   src.Domain,
				OwnerIdx: src.OwnerIdx,
			})
			hits = append(hits, len(env.Rcpts)-1)

		case AddrUnbound:
			domain := unboundDomainPool[sp.domainI%len(unboundDomainPool)]
			addr := envelopeLocals[sp.localI%len(envelopeLocals)] + "@" + domain
			env.Rcpts = append(env.Rcpts, EnvelopeRcpt{
				Raw:      spell(addr, sp.variant),
				Kind:     AddrUnbound,
				OwnerIdx: -1,
			})

		case AddrUnnormalizable:
			env.Rcpts = append(env.Rcpts, EnvelopeRcpt{
				Raw:      unnormalizableAddrs[sp.domainI%len(unnormalizableAddrs)],
				Kind:     AddrUnnormalizable,
				OwnerIdx: -1,
			})

		case AddrNoDomain:
			env.Rcpts = append(env.Rcpts, EnvelopeRcpt{
				Raw:      noDomainAddrs[sp.domainI%len(noDomainAddrs)],
				Kind:     AddrNoDomain,
				OwnerIdx: -1,
			})
		}
	}
	return env
}

// spell rewrites a normalized address into one of four wire spellings that all
// normalize back to it: as-is, mixed case, with a trailing root dot, or both.
func spell(addr string, variant int) string {
	switch variant % 4 {
	case 1:
		return mixCase(addr, variant)
	case 2:
		return addr + "."
	case 3:
		return mixCase(addr, variant) + "."
	default:
		return addr
	}
}

// ---------------------------------------------------------------------------
// GenMIMEHeaders
// ---------------------------------------------------------------------------

// MIMEHeaders holds generated To/Cc/Bcc header bodies. An empty field means the
// header is absent.
type MIMEHeaders struct {
	To  string
	Cc  string
	Bcc string
}

// GenMIMEHeaders generates To/Cc/Bcc header bodies that deliberately conflict
// with the envelope: every address uses a local part from forgedLocals, a
// namespace disjoint from the one GenEnvelope draws from, so no generated header
// address can coincide with a generated envelope recipient.
//
// The domains, by contrast, are drawn from BOTH the bound and the unbound pool.
// That is the point of the conflict: a header address may well sit on a domain
// that is bound to some owner, so an implementation that let the MIME headers
// influence routing would deliver to a user who was never a recipient — and the
// routing property would catch it. Absent headers, single and multiple
// addresses, display-name forms and unparseable garbage all occur.
//
// The generated value is a MIMEHeaders.
func GenMIMEHeaders() gopter.Gen {
	return gopter.CombineGens(
		genHeaderBody(),
		genHeaderBody(),
		genHeaderBody(),
	).Map(func(vals []interface{}) MIMEHeaders {
		return MIMEHeaders{
			To:  vals[0].(string),
			Cc:  vals[1].(string),
			Bcc: vals[2].(string),
		}
	})
}

// genHeaderBody draws one header body: absent, or a list of one to three forged
// addresses.
func genHeaderBody() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 2, Gen: gen.Const("")},
		{Weight: 5, Gen: genForgedAddrList(1)},
		{Weight: 3, Gen: genForgedAddrList(2)},
		{Weight: 2, Gen: genForgedAddrList(3)},
	})
}

// genForgedAddrList joins n forged addresses the way an address-list header
// does.
func genForgedAddrList(n int) gopter.Gen {
	return gen.SliceOfN(n, genForgedAddr()).Map(func(addrs []string) string {
		return strings.Join(addrs, ", ")
	})
}

// genForgedAddr draws a single header address: a bare address, a display-name
// form, or an unparseable value.
func genForgedAddr() gopter.Gen {
	return gen.Weighted([]gen.WeightedGen{
		{Weight: 5, Gen: genForgedBareAddr()},
		{Weight: 3, Gen: genForgedNamedAddr()},
		{Weight: 1, Gen: gen.IntRange(0, 255).Map(func(i int) string {
			return unnormalizableAddrs[i%len(unnormalizableAddrs)]
		})},
	})
}

// genForgedBareAddr generates "<forged local>@<pooled domain>".
func genForgedBareAddr() gopter.Gen {
	return gopter.CombineGens(
		gen.IntRange(0, 255),
		gen.IntRange(0, 255),
		gen.Bool(),
	).Map(func(vals []interface{}) string {
		local := forgedLocals[vals[0].(int)%len(forgedLocals)]
		pool := boundDomainPool
		if !vals[2].(bool) {
			pool = unboundDomainPool
		}
		return local + "@" + pool[vals[1].(int)%len(pool)]
	})
}

// genForgedNamedAddr wraps a bare forged address in a display name.
func genForgedNamedAddr() gopter.Gen {
	return gopter.CombineGens(
		genForgedBareAddr(),
		gen.IntRange(0, 255),
	).Map(func(vals []interface{}) string {
		name := forgedDisplayNames[vals[1].(int)%len(forgedDisplayNames)]
		return name + " <" + vals[0].(string) + ">"
	})
}
