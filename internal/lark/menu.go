package lark

// ---------------------------------------------------------------------------
// Bot custom menu (application.bot.menu_v6) event_key -> action mapping
// (requirement 7.1 / 17.1)
// ---------------------------------------------------------------------------
//
// The bot custom menu is configured in the Lark / Feishu developer console; each
// menu entry carries a developer-chosen event_key that arrives on the
// application.bot.menu_v6 event. This file owns the single, static mapping from
// those event_key strings to the same action vocabulary the cards use
// (cards.go), so a menu tap and the equivalent card button route through one
// handler: task 14.5's onBotMenu translates the event_key to an action via
// menuAction and then reuses the card action handling.
//
// The five menu entries mandated by requirement 7.1 are quick start, my domains,
// block management, help, and language. The event_key values below are the
// canonical keys the README documents (requirement 7.1: "文档给出 event_key 清单")
// and that operators must enter when configuring the menu; they are kept equal
// to the corresponding action string values so the console configuration, this
// mapping, and the card actions all read the same.
//
// event_key is UNTRUSTED input (requirement 17.1): menuAction therefore reports
// ok=false for an empty or unrecognized key instead of guessing, so the
// dispatcher (task 14.5) can safely ignore it with a harmless response rather
// than panicking or mutating state (requirement 17.5).
const (
	menuKeyQuickStart = "quick_start"
	menuKeyMyDomains  = "my_domains"
	menuKeyBlockMgmt  = "block_mgmt"
	menuKeyHelp       = "help"
	menuKeyLang       = "lang"
)

// menuAction maps a bot-menu event_key to the card action it triggers, and
// reports whether the key is recognized. It is a pure lookup with no side
// effects. An empty or unknown event_key yields ("", false) so the caller can
// safely ignore untrusted / unexpected keys (requirements 17.1, 17.5).
//
// The returned action is one of the menu-entry actions defined in cards.go
// (actionQuickStart / actionMyDomains / actionBlockMgmt / actionHelp /
// actionLang), letting task 14.5 dispatch a menu tap through the very same
// action handling as the equivalent card button.
func menuAction(eventKey string) (action string, ok bool) {
	switch eventKey {
	case menuKeyQuickStart:
		return actionQuickStart, true
	case menuKeyMyDomains:
		return actionMyDomains, true
	case menuKeyBlockMgmt:
		return actionBlockMgmt, true
	case menuKeyHelp:
		return actionHelp, true
	case menuKeyLang:
		return actionLang, true
	default:
		return "", false
	}
}
