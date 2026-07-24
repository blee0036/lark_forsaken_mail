package normalize

import (
	"errors"
	"testing"
)

// bücher.example.com -> xn--bcher-kva.example.com is the canonical example from
// the golang.org/x/net/idna package documentation, so it is a stable fixture.
const (
	idnUnicode = "bücher.example.com"
	idnPuny    = "xn--bcher-kva.example.com"
)

func TestDomain(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"lowercase ascii unchanged", "example.com", "example.com"},
		{"uppercase folded", "EXAMPLE.COM", "example.com"},
		{"mixed case", "ExAmPle.CoM", "example.com"},
		{"trailing dot stripped", "example.com.", "example.com"},
		{"multiple trailing dots stripped", "example.com...", "example.com"},
		{"surrounding whitespace trimmed", "  example.com  ", "example.com"},
		{"whitespace and trailing dot", "  Example.COM.  ", "example.com"},
		{"multi-label subdomain", "MX.Mail.Example.COM", "mx.mail.example.com"},
		{"idn to punycode", idnUnicode, idnPuny},
		{"idn mixed case to punycode", "Bücher.Example.COM", idnPuny},
		{"already punycode is stable", idnPuny, idnPuny},
		{"uppercase punycode folded", "XN--BCHER-KVA.EXAMPLE.COM", idnPuny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Domain(tt.in)
			if err != nil {
				t.Fatalf("Domain(%q) unexpected error: %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("Domain(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestDomainErrors(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr error // nil means "any non-nil error"
	}{
		{"empty", "", ErrEmptyDomain},
		{"whitespace only", "   ", ErrEmptyDomain},
		{"single dot", ".", ErrEmptyDomain},
		{"multiple dots", "...", ErrEmptyDomain},
		{"embedded space", "exa mple.com", nil},
		{"underscore rejected by std3", "foo_bar.com", nil},
		{"slash not allowed", "example.com/path", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Domain(tt.in)
			if err == nil {
				t.Fatalf("Domain(%q) expected error, got result %q", tt.in, got)
			}
			if got != "" {
				t.Errorf("Domain(%q) expected empty result on error, got %q", tt.in, got)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("Domain(%q) error = %v, want errors.Is(_, %v)", tt.in, err, tt.wantErr)
			}
		})
	}
}

func TestDomainIdempotent(t *testing.T) {
	inputs := []string{
		"example.com",
		"EXAMPLE.COM",
		"  Sub.Example.COM.  ",
		idnUnicode,
		"Bücher.Example.COM",
		idnPuny,
	}
	for _, in := range inputs {
		once, err := Domain(in)
		if err != nil {
			t.Fatalf("Domain(%q) unexpected error: %v", in, err)
		}
		twice, err := Domain(once)
		if err != nil {
			t.Fatalf("Domain(%q) (second pass on %q) unexpected error: %v", once, in, err)
		}
		if once != twice {
			t.Errorf("Domain not idempotent for %q: first=%q second=%q", in, once, twice)
		}
	}
}

// TestDomainUnicodeAndPunycodeConverge is a preview of requirement 19.4: a
// domain bound in its Unicode form must normalize to the same value as the
// punycode form seen on incoming-mail routing.
func TestDomainUnicodeAndPunycodeConverge(t *testing.T) {
	uni, err := Domain("Bücher.Example.COM")
	if err != nil {
		t.Fatalf("Domain(unicode) error: %v", err)
	}
	puny, err := Domain("XN--BCHER-KVA.example.com.")
	if err != nil {
		t.Fatalf("Domain(punycode) error: %v", err)
	}
	if uni != puny {
		t.Errorf("unicode form %q and punycode form %q did not converge", uni, puny)
	}
	if uni != idnPuny {
		t.Errorf("converged value = %q, want %q", uni, idnPuny)
	}
}

func TestEmail(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"lowercase unchanged", "user@example.com", "user@example.com"},
		{"uppercase local lowered", "USER@example.com", "user@example.com"},
		{"uppercase domain lowered", "user@EXAMPLE.COM", "user@example.com"},
		{"mixed case whole", "User.Name@Example.COM", "user.name@example.com"},
		{"surrounding whitespace trimmed", "  User@Example.com  ", "user@example.com"},
		{"trailing dot in domain", "user@example.com.", "user@example.com"},
		{"plus tag preserved in local", "User+Tag@Example.com", "user+tag@example.com"},
		{"idn domain", "admin@" + idnUnicode, "admin@" + idnPuny},
		{"idn domain mixed case", "Admin@Bücher.Example.COM", "admin@" + idnPuny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Email(tt.in)
			if err != nil {
				t.Fatalf("Email(%q) unexpected error: %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("Email(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestEmailErrors(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr error // nil means "any non-nil error"
	}{
		{"empty", "", ErrEmptyEmail},
		{"whitespace only", "   ", ErrEmptyEmail},
		{"no at sign", "userexample.com", ErrMissingAt},
		{"empty local", "@example.com", ErrEmptyLocalPart},
		{"empty domain", "user@", ErrEmptyDomain},
		{"domain is only a dot", "user@.", ErrEmptyDomain},
		{"invalid domain", "user@exa mple.com", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Email(tt.in)
			if err == nil {
				t.Fatalf("Email(%q) expected error, got result %q", tt.in, got)
			}
			if got != "" {
				t.Errorf("Email(%q) expected empty result on error, got %q", tt.in, got)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("Email(%q) error = %v, want errors.Is(_, %v)", tt.in, err, tt.wantErr)
			}
		})
	}
}

func TestEmailIdempotent(t *testing.T) {
	inputs := []string{
		"user@example.com",
		"USER@EXAMPLE.COM",
		"  User.Name@Example.COM.  ",
		"admin@" + idnUnicode,
		"Admin@Bücher.Example.COM",
		"User+Tag@Example.com",
	}
	for _, in := range inputs {
		once, err := Email(in)
		if err != nil {
			t.Fatalf("Email(%q) unexpected error: %v", in, err)
		}
		twice, err := Email(once)
		if err != nil {
			t.Fatalf("Email(%q) (second pass on %q) unexpected error: %v", once, in, err)
		}
		if once != twice {
			t.Errorf("Email not idempotent for %q: first=%q second=%q", in, once, twice)
		}
	}
}
