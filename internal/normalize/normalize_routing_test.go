package normalize

import (
	"strings"
	"testing"
)

// TestBoundDomainMatchesRoutedEmailDomain is the core requirement 19.4 check:
// the key produced by normalizing a domain at BIND time (whatever case / dot /
// unicode form the user typed) must equal the domain key derived from
// normalizing an inbound envelope recipient at ROUTE time. If these two paths
// ever diverged, mail would be accepted but never matched to the bound user.
func TestBoundDomainMatchesRoutedEmailDomain(t *testing.T) {
	cases := []struct {
		name     string
		bound    string // domain as bound/configured by the user
		incoming string // envelope recipient address as seen on the wire
	}{
		{"plain lowercase", "example.com", "alice@example.com"},
		{"bound trailing dot vs mixed-case recipient", "Example.COM.", "Alice@example.com"},
		{"bound whitespace vs uppercase recipient", "  Example.com  ", "bob@EXAMPLE.COM"},
		{"bound unicode vs punycode recipient", "Bücher.Example.COM", "carol@xn--bcher-kva.example.com"},
		{"bound punycode vs unicode recipient", "xn--bcher-kva.example.com.", "Dave@Bücher.Example.com"},
		{"multi-label subdomain", "MX.Mail.Example.COM", "eve@mx.mail.example.com."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			boundKey, err := Domain(tc.bound)
			if err != nil {
				t.Fatalf("Domain(%q) bind-time error: %v", tc.bound, err)
			}
			routed, err := Email(tc.incoming)
			if err != nil {
				t.Fatalf("Email(%q) route-time error: %v", tc.incoming, err)
			}
			at := strings.LastIndex(routed, "@")
			if at < 0 {
				t.Fatalf("normalized email %q has no '@'", routed)
			}
			routedDomain := routed[at+1:]
			if boundKey != routedDomain {
				t.Errorf("routing mismatch: bound %q -> %q, but recipient %q -> domain %q",
					tc.bound, boundKey, tc.incoming, routedDomain)
			}
		})
	}
}

// TestEmailLocalPartCaseInsensitive documents and pins the deliberate design
// tradeoff in requirement 19.3: the local part is lowercased, so addresses that
// differ only in local-part case normalize to the same routing key.
func TestEmailLocalPartCaseInsensitive(t *testing.T) {
	variants := []string{
		"User@example.com",
		"USER@example.com",
		"user@example.com",
		"uSeR@Example.COM",
	}
	want := "user@example.com"
	for _, v := range variants {
		got, err := Email(v)
		if err != nil {
			t.Fatalf("Email(%q): %v", v, err)
		}
		if got != want {
			t.Errorf("Email(%q) = %q, want %q (local part must be case-insensitive)", v, got, want)
		}
	}
}
