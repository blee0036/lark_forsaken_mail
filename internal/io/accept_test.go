package io

import (
	"context"
	"testing"
)

// TestAcceptsRecipientMatchesRouting pins the SMTP RCPT-time filter to the
// routing rule HandleMail uses: a recipient is accepted exactly when its
// normalized domain is bound, orphaned bindings included, and an unbound,
// unparseable or domain-less recipient is refused.
func TestAcceptsRecipientMatchesRouting(t *testing.T) {
	o, _ := newHandleIO(t, map[string]Owner{
		"bound-a.example.com": {AppID: appA, LarkID: "ou_a"},
		"bound-b.example.com": {AppID: appB, LarkID: "ou_b"},
		"orphan.example.com":  {AppID: "removed-app", LarkID: "ou_gone"},
	})

	cases := []struct {
		rcpt string
		want bool
	}{
		{"alice@bound-a.example.com", true},
		{"Alice@BOUND-A.Example.COM", true}, // normalized like routing does
		{"bob@bound-b.example.com", true},
		{"x@orphan.example.com", true}, // reported by HandleMail, not refused here
		{"carol@unbound.example.com", false},
		{"a.example.com", false},                     // no local part / domain split
		{"not an address", false},                    // unparseable
		{"dave@sub.bound-a.example.com", false},      // subdomains are not implied
		{"eve@bound-a.example.com.evil.test", false}, // suffix tricks do not match
	}
	for _, tc := range cases {
		if got := o.AcceptsRecipient(tc.rcpt); got != tc.want {
			t.Errorf("AcceptsRecipient(%q) = %v, want %v", tc.rcpt, got, tc.want)
		}
	}
}

// TestAcceptsRecipientFollowsBindings checks the filter reads the live routing
// map: a domain bound after startup is accepted at once, and an unbound one is
// refused again once it is removed.
func TestAcceptsRecipientFollowsBindings(t *testing.T) {
	o, _ := newHandleIO(t, nil)
	ctx := context.Background()
	const rcpt = "someone@late.example.org"

	if o.AcceptsRecipient(rcpt) {
		t.Fatalf("AcceptsRecipient(%q) before any binding = true, want false", rcpt)
	}
	if _, err := o.Bind(ctx, appA, "ou_late", "late.example.org"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if !o.AcceptsRecipient(rcpt) {
		t.Fatalf("AcceptsRecipient(%q) after Bind = false, want true", rcpt)
	}
	if removed, err := o.RemoveDomain(ctx, appA, "ou_late", "late.example.org"); err != nil || !removed {
		t.Fatalf("RemoveDomain = %v, %v; want true, nil", removed, err)
	}
	if o.AcceptsRecipient(rcpt) {
		t.Fatalf("AcceptsRecipient(%q) after RemoveDomain = true, want false", rcpt)
	}
}
