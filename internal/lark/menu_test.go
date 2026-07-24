package lark

import "testing"

// These tests exercise the bot custom-menu event_key -> action mapping (menu.go)
// as a pure function (menu.go had no test file of its own). They lock:
//   - that the five menu entries mandated by requirement 7.1 (quick start, my
//     domains, block management, help, language) each map to the card action the
//     equivalent card button uses, so a menu tap and a card button converge on
//     one handler;
//   - that an empty or unrecognized event_key is reported as unknown rather than
//     guessed, since event_key is untrusted input (requirements 17.1, 17.5);
//   - that the documented (README) event_key literals do not drift.
// The onBotMenu routing of these keys is exercised in dispatch_test.go.

func TestMenuAction(t *testing.T) {
	tests := []struct {
		name       string
		eventKey   string
		wantAction string
		wantOK     bool
	}{
		{"quick start", menuKeyQuickStart, actionQuickStart, true},
		{"my domains", menuKeyMyDomains, actionMyDomains, true},
		{"block management", menuKeyBlockMgmt, actionBlockMgmt, true},
		{"help", menuKeyHelp, actionHelp, true},
		{"language", menuKeyLang, actionLang, true},
		// Untrusted / unexpected keys are rejected, not guessed (req 17.1 / 17.5).
		{"empty", "", "", false},
		{"unknown", "not_a_real_key", "", false},
		// event_key is matched exactly; a whitespaced variant is not fuzzily matched.
		{"trailing space not tolerated", "quick_start ", "", false},
		{"case sensitive", "Quick_Start", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action, ok := menuAction(tt.eventKey)
			if action != tt.wantAction || ok != tt.wantOK {
				t.Errorf("menuAction(%q) = (%q,%v), want (%q,%v)",
					tt.eventKey, action, ok, tt.wantAction, tt.wantOK)
			}
		})
	}
}

// TestMenuActionKeyLiterals locks the documented event_key wire values. Operators
// enter these strings when configuring the bot menu in the developer console
// (requirement 7.1: "文档给出 event_key 清单"); a silent change here would break
// every already-configured menu.
func TestMenuActionKeyLiterals(t *testing.T) {
	literals := map[string]string{
		menuKeyQuickStart: "quick_start",
		menuKeyMyDomains:  "my_domains",
		menuKeyBlockMgmt:  "block_mgmt",
		menuKeyHelp:       "help",
		menuKeyLang:       "lang",
	}
	for got, want := range literals {
		if got != want {
			t.Errorf("menu key literal = %q, want %q", got, want)
		}
	}
}
