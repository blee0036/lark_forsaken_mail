package i18n

import (
	"fmt"
	"strings"
)

// LangTexts stores the English and Chinese versions of a single user-visible
// string. Requirement 9.1 mandates that every catalog entry provide both
// languages; the test in i18n_test.go enforces this over the whole catalog.
type LangTexts struct {
	EN string
	ZH string
}

// texts is the bilingual catalog for every non-card user-visible string.
//
// Scope: this package owns the general UI wording — bot menu labels, welcome /
// main-menu text, help, Card 2.0 form labels, toasts, broadcast receipts,
// language selection, pagination, and confirmation prompts. The mail card's own
// field labels live in internal/io/card.go so that package stays self-contained
// and independently testable (requirement 4.10); a few general "skipped" keys
// are provided here for completeness but card.go renders its own inline hints
// (requirement 5.5).
//
// Wording rules:
//   - No Telegram-specific wording. This service forwards mail to Lark / 飞书.
//   - Interaction is menu-first (免命令): welcome and help emphasize the bot
//     menu and card buttons / forms; text commands are presented only as a
//     secondary compatibility path (requirements 7.1, 8.3).
//   - Strings destined for cards use lark_md markdown (**bold**, `code`), not
//     HTML, matching internal/io/card.go.
var texts = map[string]LangTexts{
	// ---------------------------------------------------------------------
	// Generic / shared
	// ---------------------------------------------------------------------
	"msg_truncated": {
		EN: "Content truncated, open the full mail for details.",
		ZH: "内容已截断，请查看完整邮件。",
	},

	// ---------------------------------------------------------------------
	// Welcome & main menu (menu-first)
	// ---------------------------------------------------------------------
	"welcome_new": {
		EN: "👋 Welcome! This service forwards mail sent to your own domain straight to Lark.\n" +
			"No commands needed — use the bot menu or the buttons below to get started.\n" +
			"Tap Quick Start to create your first address.",
		ZH: "👋 欢迎使用！本服务会把发往你自有域名的邮件转发到飞书。\n" +
			"无需输入命令——使用机器人菜单或下方按钮即可开始。\n" +
			"点击「快速开始」创建你的第一个地址。",
	},
	"welcome_back": {
		EN: "Welcome back! Use the bot menu or pick an option below.",
		ZH: "欢迎回来！使用机器人菜单或选择下方操作。",
	},
	"main_menu": {
		EN: "🏠 Main menu — pick an option below, or use the bot menu anytime.",
		ZH: "🏠 主菜单——选择下方操作，或随时使用机器人菜单。",
	},

	// ---------------------------------------------------------------------
	// Bot custom menu labels (application.bot.menu_v6) — requirement 7.1
	// ---------------------------------------------------------------------
	"menu_quick_start": {EN: "🚀 Quick Start", ZH: "🚀 快速开始"},
	"menu_my_domains":  {EN: "📬 My Domains", ZH: "📬 我的域名"},
	"menu_block_mgmt":  {EN: "🚫 Block Management", ZH: "🚫 屏蔽管理"},
	"menu_help":        {EN: "❓ Help", ZH: "❓ 帮助"},
	"menu_lang":        {EN: "🌐 Language", ZH: "🌐 语言"},

	// ---------------------------------------------------------------------
	// Card button labels
	// ---------------------------------------------------------------------
	"btn_quick_start":       {EN: "🚀 Quick Start", ZH: "🚀 快速开始"},
	"btn_my_domains":        {EN: "📬 My Domains", ZH: "📬 我的域名"},
	"btn_block_mgmt":        {EN: "🚫 Block Management", ZH: "🚫 屏蔽管理"},
	"btn_help":              {EN: "❓ Help", ZH: "❓ 帮助"},
	"btn_main_menu":         {EN: "🏠 Main Menu", ZH: "🏠 主菜单"},
	"btn_lang":              {EN: "🌐 Language", ZH: "🌐 语言"},
	"btn_add_domain":        {EN: "➕ Add Domain", ZH: "➕ 新增域名"},
	"btn_dismiss":           {EN: "🗑 Unbind", ZH: "🗑 解绑"},
	"btn_unblock":           {EN: "🔓 Unblock", ZH: "🔓 解除屏蔽"},
	"btn_confirm":           {EN: "✅ Confirm", ZH: "✅ 确认"},
	"btn_cancel":            {EN: "❌ Cancel", ZH: "❌ 取消"},
	"btn_back":              {EN: "⬅️ Back", ZH: "⬅️ 返回"},
	"btn_view_help":         {EN: "📖 View Help", ZH: "📖 查看帮助"},
	"btn_block_sender":      {EN: "Block Sender", ZH: "屏蔽发件人"},
	"btn_block_domain":      {EN: "Block Domain", ZH: "屏蔽发件域名"},
	"btn_block_receiver":    {EN: "Block Receiver", ZH: "屏蔽收件人"},
	"btn_blocked_domains":   {EN: "🌐 Blocked Domains", ZH: "🌐 屏蔽的域名"},
	"btn_blocked_senders":   {EN: "👤 Blocked Senders", ZH: "👤 屏蔽的发件人"},
	"btn_blocked_receivers": {EN: "📧 Blocked Receivers", ZH: "📧 屏蔽的收件人"},

	// ---------------------------------------------------------------------
	// Pagination (requirement 7.6 / 18.4)
	// ---------------------------------------------------------------------
	"btn_prev":       {EN: "⬅️ Prev", ZH: "⬅️ 上一页"},
	"btn_next":       {EN: "➡️ Next", ZH: "➡️ 下一页"},
	"page_indicator": {EN: "Page %d / %d", ZH: "第 %d / %d 页"},

	// ---------------------------------------------------------------------
	// Bind form — Card 2.0 form / input / submit (requirement 7.4)
	// ---------------------------------------------------------------------
	"form_bind_title": {
		EN: "Bind a domain",
		ZH: "绑定域名",
	},
	"form_bind_input_label": {
		EN: "Domain",
		ZH: "域名",
	},
	"form_bind_placeholder": {
		EN: "example.com",
		ZH: "example.com",
	},
	"form_bind_submit": {
		EN: "Bind",
		ZH: "绑定",
	},

	// ---------------------------------------------------------------------
	// Help — menu-first; text commands are a compatibility path (req 8.2/8.3)
	// ---------------------------------------------------------------------
	"help_title": {
		EN: "📖 Help — pick a category below.\n" +
			"Everything here is also available from the bot menu and card buttons; " +
			"text commands are only a compatibility option.",
		ZH: "📖 帮助——请选择下方分类。\n" +
			"以下功能都可通过机器人菜单和卡片按钮完成；文本命令仅作兼容补充。",
	},
	"help_cat_domain": {
		EN: "📬 Domain Management",
		ZH: "📬 域名管理",
	},
	"help_cat_block": {
		EN: "🚫 Block Management",
		ZH: "🚫 屏蔽管理",
	},
	"help_cat_other": {
		EN: "⚙️ Other",
		ZH: "⚙️ 其他",
	},
	"help_detail_domain": {
		EN: "**Domain Management**\n\n" +
			"Manage domains from the bot menu or the *My Domains* card — tap *Add Domain* to bind a " +
			"new one, or *Unbind* to remove it. Quick Start creates a ready-to-use address for you.\n\n" +
			"Compatibility commands (private chat):\n" +
			"`/bind example.com` — bind a domain to receive mail\n" +
			"`/dismiss example.com` — unbind a domain\n" +
			"`/list` — list your bound domains",
		ZH: "**域名管理**\n\n" +
			"可通过机器人菜单或「我的域名」卡片管理域名——点击「新增域名」绑定新域名，或点击「解绑」移除。" +
			"「快速开始」会为你创建一个开箱即用的地址。\n\n" +
			"兼容命令（私聊）：\n" +
			"`/bind example.com` — 绑定域名以接收邮件\n" +
			"`/dismiss example.com` — 解绑域名\n" +
			"`/list` — 列出已绑定的域名",
	},
	"help_detail_block": {
		EN: "**Block Management**\n\n" +
			"Open *Block Management* from the bot menu to review and remove blocked senders, domains, " +
			"and receivers — each entry has an *Unblock* button. You can also block a sender or domain " +
			"directly from a mail card.\n\n" +
			"Compatibility commands (private chat):\n" +
			"`/unblock_domain example.com` — unblock a sender domain\n" +
			"`/unblock_sender someone@example.com` — unblock a sender\n" +
			"`/unblock_receiver someone@example.com` — unblock a receiver\n" +
			"`/blocks` — list blocked entries",
		ZH: "**屏蔽管理**\n\n" +
			"从机器人菜单打开「屏蔽管理」可查看并移除已屏蔽的发件人、域名和收件人——每一条都带「解除」按钮。" +
			"你也可以直接在邮件卡片上屏蔽发件人或域名。\n\n" +
			"兼容命令（私聊）：\n" +
			"`/unblock_domain example.com` — 解除屏蔽发件域名\n" +
			"`/unblock_sender someone@example.com` — 解除屏蔽发件人\n" +
			"`/unblock_receiver someone@example.com` — 解除屏蔽收件人\n" +
			"`/blocks` — 查看屏蔽名单",
	},
	"help_detail_other": {
		EN: "**Other**\n\n" +
			"Use the bot menu for everyday actions. These commands work in private chat too:\n" +
			"`/start` — open the welcome / main menu\n" +
			"`/help` — show this help\n" +
			"`/lang` — switch language (or use the Language menu)\n\n" +
			"Admin only:\n" +
			"`/send_all message` — broadcast a message to all users",
		ZH: "**其他**\n\n" +
			"日常操作请使用机器人菜单。以下命令也可在私聊中使用：\n" +
			"`/start` — 打开欢迎 / 主菜单\n" +
			"`/help` — 显示本帮助\n" +
			"`/lang` — 切换语言（也可使用「语言」菜单）\n\n" +
			"仅管理员：\n" +
			"`/send_all 消息内容` — 向所有用户广播消息",
	},

	// ---------------------------------------------------------------------
	// Domain list / block menu
	// ---------------------------------------------------------------------
	"domain_list_title": {
		EN: "**Your domains**",
		ZH: "**你的域名**",
	},
	"no_domains": {
		EN: "You have no bound domains yet.\nTap Quick Start, Add Domain, or use `/bind example.com`.",
		ZH: "你还没有绑定任何域名。\n点击「快速开始」「新增域名」，或使用 `/bind example.com`。",
	},
	"block_menu_title": {
		EN: "🚫 Block Management — choose a category.",
		ZH: "🚫 屏蔽管理——请选择分类。",
	},
	"block_list_title": {
		EN: "**Blocked entries**",
		ZH: "**屏蔽名单**",
	},
	"no_blocks": {
		EN: "No blocked entries.",
		ZH: "暂无屏蔽项。",
	},

	// ---------------------------------------------------------------------
	// Toasts / result messages (%s / %d are filled via Tf)
	// ---------------------------------------------------------------------
	// toast_bound confirms a MANUALLY bound domain (/bind, the Add Domain form):
	// the user owns that domain's DNS, so they must point its MX record at the
	// service's mail host. Verbs: bound domain, MX target (config mail_domain),
	// example address domain.
	"toast_bound": {
		EN: "✅ Domain `%s` bound.\nAdd an MX record pointing to `%s`.\nExample address: `someone@%s`",
		ZH: "✅ 域名 `%s` 绑定成功。\n请添加指向 `%s` 的 MX 记录。\n示例地址：`someone@%s`",
	},
	// toast_bound_default confirms a DEFAULT domain allocated by Quick Start
	// under config default_mail_domain. That parent domain's DNS (including the
	// wildcard MX) belongs to the service operator, not the user, so this variant
	// deliberately omits the MX-record instruction — the address works right away
	// and there is nothing for the user to configure. Verbs: bound domain,
	// example address domain.
	"toast_bound_default": {
		EN: "✅ Your address is ready — domain `%s` is bound and already receiving mail.\n" +
			"\nExample address: `someone@%s`",
		ZH: "✅ 地址已就绪——域名 `%s` 已绑定并可直接收信。\n" +
			"\n示例地址：`someone@%s`",
	},
	"toast_unbound": {
		EN: "✅ Domain unbound.",
		ZH: "✅ 域名已解绑。",
	},
	"toast_blocked": {
		EN: "✅ Blocked %s.",
		ZH: "✅ 已屏蔽 %s。",
	},
	"toast_unblocked": {
		EN: "✅ Unblocked %s.",
		ZH: "✅ 已解除屏蔽 %s。",
	},
	"toast_domain_invalid": {
		EN: "Invalid domain format. Example: `example.com`",
		ZH: "域名格式无效。示例：`example.com`",
	},
	"toast_email_invalid": {
		EN: "Invalid email format. Example: `someone@example.com`",
		ZH: "邮箱格式无效。示例：`someone@example.com`",
	},
	"toast_unavailable": {
		EN: "This operation is temporarily unavailable, please try again later.",
		ZH: "操作暂不可用，请稍后再试。",
	},
	"toast_not_authorized": {
		EN: "You are not allowed to perform this action.",
		ZH: "你无权执行此操作。",
	},
	"toast_success": {
		EN: "✅ Done.",
		ZH: "✅ 操作成功。",
	},
	"toast_error": {
		EN: "Something went wrong, please try again.",
		ZH: "出错了，请重试。",
	},
	// toast_action_unavailable is the harmless hint shown when a card callback
	// carries a missing / malformed value or an unknown action, or an untrusted
	// target/category that no longer resolves — the action is ignored with no
	// state change (requirement 17.5).
	"toast_action_unavailable": {
		EN: "This action is no longer available. Please use the bot menu.",
		ZH: "该操作已失效，请使用机器人菜单。",
	},
	"toast_domain_already_yours": {
		EN: "This domain is already bound to your account.",
		ZH: "该域名已绑定到你的账户。",
	},
	"toast_domain_already_other": {
		EN: "This domain is already bound to another account.",
		ZH: "该域名已被其他账户绑定。",
	},
	"toast_domain_not_yours": {
		EN: "This domain is not bound to your account.",
		ZH: "该域名未绑定到你的账户。",
	},
	"toast_bind_default_fail": {
		EN: "Could not create a default domain automatically. Please try Add Domain or `/bind <domain>`.",
		ZH: "自动创建默认域名失败。请尝试「新增域名」或使用 `/bind <域名>`。",
	},
	// domain_default_unavailable is shown when Quick Start exhausted all of its
	// candidate attempts because every generated name collided with an existing
	// domain, so no default domain could be allocated (requirement 6.12). The
	// attempt count and App_ID go to the error log only; the receipt says nothing
	// about who holds the colliding domains.
	"domain_default_unavailable": {
		EN: "Could not allocate a default domain right now. Please try again later, or bind your own domain.",
		ZH: "暂时无法分配默认域名。请稍后重试，或绑定你自己的域名。",
	},

	// ---------------------------------------------------------------------
	// Dismiss (unbind) confirmation (requirement 7.7)
	// ---------------------------------------------------------------------
	"dismiss_confirm_prompt": {
		EN: "Are you sure you want to unbind `%s`?",
		ZH: "确定要解绑 `%s` 吗？",
	},
	"dismiss_cancelled": {
		EN: "Operation cancelled.",
		ZH: "操作已取消。",
	},

	// ---------------------------------------------------------------------
	// Command usage hints — guide users to the menu / form (requirement 8.3)
	// ---------------------------------------------------------------------
	"err_unknown_cmd": {
		EN: "Unrecognized command. Use the bot menu, or tap the button below for help.",
		ZH: "未识别的命令。请使用机器人菜单，或点击下方按钮查看帮助。",
	},
	"err_invalid_args": {
		EN: "Invalid arguments. Check the usage, or use the bot menu / form instead.",
		ZH: "参数格式无效。请检查用法，或改用机器人菜单 / 表单。",
	},
	"usage_bind": {
		EN: "Usage: `/bind example.com` — or just tap Add Domain in the My Domains card.",
		ZH: "用法：`/bind example.com` — 或直接点击「我的域名」卡片中的「新增域名」。",
	},
	"usage_dismiss": {
		EN: "Usage: `/dismiss example.com` — or tap Unbind next to the domain in My Domains.",
		ZH: "用法：`/dismiss example.com` — 或点击「我的域名」中域名旁的「解绑」。",
	},
	"usage_unblock_domain": {
		EN: "Usage: `/unblock_domain example.com` — or use the Block Management menu.",
		ZH: "用法：`/unblock_domain example.com` — 或使用「屏蔽管理」菜单。",
	},
	"usage_unblock_sender": {
		EN: "Usage: `/unblock_sender someone@example.com` — or use the Block Management menu.",
		ZH: "用法：`/unblock_sender someone@example.com` — 或使用「屏蔽管理」菜单。",
	},
	"usage_unblock_receiver": {
		EN: "Usage: `/unblock_receiver someone@example.com` — or use the Block Management menu.",
		ZH: "用法：`/unblock_receiver someone@example.com` — 或使用「屏蔽管理」菜单。",
	},
	"usage_send_all": {
		EN: "Usage: `/send_all message` (admin only, private chat).",
		ZH: "用法：`/send_all 消息内容`（仅管理员，私聊）。",
	},

	// ---------------------------------------------------------------------
	// Language selection (requirement 9.4)
	// ---------------------------------------------------------------------
	"lang_select": {
		EN: "Choose your language / 选择语言：",
		ZH: "Choose your language / 选择语言：",
	},
	"lang_set": {
		EN: "✅ Language set to English.",
		ZH: "✅ 语言已设置为中文。",
	},
	"lang_zh": {
		EN: "中文",
		ZH: "中文",
	},
	"lang_en": {
		EN: "English",
		ZH: "English",
	},

	// ---------------------------------------------------------------------
	// Broadcast (admin) — confirm preview + status receipts (requirement 13)
	// ---------------------------------------------------------------------
	// broadcast_confirm_title is the header of the /send_all confirmation card.
	// It is dedicated to the broadcast flow (it must NOT reuse menu_block_mgmt,
	// whose "Block Management" wording is semantically wrong for a broadcast).
	"broadcast_confirm_title": {
		EN: "📢 Confirm Broadcast",
		ZH: "📢 确认广播",
	},
	"broadcast_confirm_preview": {
		EN: "You are about to broadcast to all users:\n\n%s\n\nConfirm sending?",
		ZH: "你即将向所有用户广播以下内容：\n\n%s\n\n确认发送？",
	},
	"broadcast_accepted": {
		EN: "✅ Broadcast accepted and is being sent.",
		ZH: "✅ 广播已受理，正在发送。",
	},
	"broadcast_running": {
		EN: "⏳ A broadcast for this request is already in progress.",
		ZH: "⏳ 该广播请求正在进行中。",
	},
	"broadcast_done": {
		EN: "✅ Broadcast complete. Delivered: %d, failed: %d.",
		ZH: "✅ 广播已完成。成功：%d，失败：%d。",
	},
	"broadcast_failed": {
		EN: "⚠️ The previous broadcast failed. Please start a new broadcast.",
		ZH: "⚠️ 上次广播失败。请新建一个广播。",
	},
	"broadcast_interrupted": {
		EN: "⚠️ The previous broadcast was interrupted. Please start a new broadcast.",
		ZH: "⚠️ 上次广播被中断。请新建一个广播。",
	},
	// broadcast_summary is an optional suffix the channel layer appends only when
	// a safe, sanitized error summary is present (requirement 13.13). Raw errors /
	// tokens / stacks are never placed here — they go to logs only.
	"broadcast_summary": {
		EN: "Details: %s",
		ZH: "详情：%s",
	},
	"broadcast_shutting_down": {
		EN: "The service is shutting down, please try again later.",
		ZH: "服务关停中，请稍后再试。",
	},
	// broadcast_expired is shown when a broadcast confirmation is tapped but its
	// server-side pending message is gone (already confirmed / cancelled / evicted
	// / lost across a restart), so there is nothing to send (requirement 13.1).
	"broadcast_expired": {
		EN: "This broadcast confirmation has expired. Start a new one with /send_all.",
		ZH: "该广播确认已失效。请使用 /send_all 重新发起广播。",
	},
	"broadcast_empty": {
		EN: "Broadcast message cannot be empty.",
		ZH: "广播内容不能为空。",
	},
	"broadcast_too_long": {
		EN: "Broadcast message is too long.",
		ZH: "广播内容过长。",
	},
	// broadcast_forbidden is the AUTHORIZATION rejection: this app does have an
	// administrator configured, but the operator is not it (requirement 10.2).
	// The wording states only that the operator may not perform the action — it
	// must never hint that other apps exist, name an App_ID / admin_open_id, or
	// acknowledge that the operator is an administrator of some other app.
	// It is deliberately worded differently from broadcast_no_admin so the two
	// rejection reasons stay distinguishable on the user side (requirement 10.17).
	"broadcast_forbidden": {
		EN: "This action is available to administrators only.",
		ZH: "此操作仅限管理员使用。",
	},
	// broadcast_no_admin is the CONFIGURATION rejection: the app that received
	// the event has no admin_open_id configured, so no one can broadcast through
	// it. Every broadcast entry checks this first and returns this text instead
	// of the broadcast_forbidden "not authorized" wording (requirements 10.6,
	// 10.17).
	"broadcast_no_admin": {
		EN: "No administrator is configured for this app, so broadcasting is unavailable.",
		ZH: "该应用未配置管理员，无法使用广播功能。",
	},
	// broadcast_too_many_pending is returned when the app already holds the
	// maximum number of live pending broadcasts, so a new one cannot be accepted
	// (requirement 10.7). It is per-app, but the wording stays app-agnostic: no
	// App_ID, no counts of other apps.
	"broadcast_too_many_pending": {
		EN: "Too many broadcasts are waiting for confirmation. Confirm or cancel one, or wait for them to expire, then try again.",
		ZH: "待确认的广播过多。请先确认或取消其中一条，或等待其失效后再试。",
	},
	// broadcast_app_unavailable is returned when the receiving app has no usable
	// sender registered, so the broadcast cannot be created (requirement 10.11).
	// The diagnosis (App_ID + missing-sender reason) goes to the error log only.
	"broadcast_app_unavailable": {
		EN: "Broadcasting is temporarily unavailable, please try again later.",
		ZH: "广播功能暂时不可用，请稍后再试。",
	},
	// broadcast_cancel_in_progress is shown when an admin taps Cancel but a
	// confirm has already claimed the pending broadcast and its StartBroadcast is
	// in flight. Cancellation can no longer take effect, so this reports an honest
	// "being processed, cannot cancel" instead of a false "cancelled".
	"broadcast_cancel_in_progress": {
		EN: "The broadcast is being processed and can no longer be cancelled.",
		ZH: "广播正在处理中，无法取消。",
	},
	// broadcast_confirm_in_progress is shown when an admin taps Confirm but
	// another confirm for the same request_id (a double-click, or a platform
	// redelivery with a new event_id) has already claimed the pending broadcast
	// and its StartBroadcast is in flight. It reports an honest "already being
	// processed, please wait" so the admin does not see a false "expired". This
	// is distinct from broadcast_running (the persisted DB running status): here
	// the confirm itself is still in flight, not the broadcast job.
	"broadcast_confirm_in_progress": {
		EN: "This broadcast is already being processed, please wait.",
		ZH: "该广播正在处理中，请稍候。",
	},
	// broadcast_replay is the idempotent-replay receipt: a broadcast for the same
	// (App_ID, request_id) already exists, so nothing is sent again and the
	// existing task's state is reported back (requirements 10.4, 10.9).
	// Verb order (identical in both languages): request_id %s, current status %s,
	// recipient total %d, delivered %d, failed %d. The App_ID that scopes the
	// idempotency key is intentionally absent from the wording — it belongs in
	// logs, not in a receipt.
	"broadcast_replay": {
		EN: "This broadcast `%s` already exists — status: `%s`.\nRecipients: %d, delivered: %d, failed: %d.",
		ZH: "该广播 `%s` 已存在——当前状态：`%s`。\n收件人总数：%d，成功：%d，失败：%d。",
	},
	// broadcast_terminal_done / _failed / _interrupted are the terminal
	// notifications pushed to the app's administrator when a broadcast task
	// reaches done / failed / interrupted (requirement 10.16). They are the only
	// channel that reports completion, so each one carries the request_id plus
	// the three persisted counts (requirement 10.9).
	// Verb order (identical in both languages): request_id %s, recipient total
	// %d, delivered %d, failed %d. No App_ID / open_id appears in the wording.
	"broadcast_terminal_done": {
		EN: "✅ Broadcast `%s` complete.\nRecipients: %d, delivered: %d, failed: %d.",
		ZH: "✅ 广播 `%s` 已完成。\n收件人总数：%d，成功：%d，失败：%d。",
	},
	"broadcast_terminal_failed": {
		EN: "⚠️ Broadcast `%s` failed.\nRecipients: %d, delivered: %d, failed: %d.",
		ZH: "⚠️ 广播 `%s` 发送失败。\n收件人总数：%d，成功：%d，失败：%d。",
	},
	"broadcast_terminal_interrupted": {
		EN: "⚠️ Broadcast `%s` was interrupted.\nRecipients: %d, delivered: %d, failed: %d.",
		ZH: "⚠️ 广播 `%s` 已中断。\n收件人总数：%d，成功：%d，失败：%d。",
	},

	// ---------------------------------------------------------------------
	// Skipped attachments / content — general keys (requirement 5.5).
	// card.go renders its own inline hints; these are provided for any channel-
	// layer composition that needs them.
	// ---------------------------------------------------------------------
	"skipped_title": {
		EN: "Skipped attachments / content",
		ZH: "已跳过的附件 / 内容",
	},
	"skipped_attachment_too_large": {
		EN: "Attachment skipped (too large): %s",
		ZH: "附件已跳过（过大）：%s",
	},
	"skipped_too_many_attachments": {
		EN: "Some attachments were skipped (too many).",
		ZH: "部分附件已跳过（数量过多）。",
	},
	"skipped_html_too_large": {
		EN: "The HTML body was skipped (too large).",
		ZH: "HTML 正文已跳过（过大）。",
	},
}

// isZh reports whether lang belongs to the Chinese (zh) family. It replicates
// the semantics of io.IsZhLang (a case-insensitive match on "zh", "zh-*", or
// "zh_*", covering zh-Hans, zh-Hant, zh_CN, zh-TW, ...) without importing
// internal/io, keeping i18n free of package dependencies (the task requires the
// zh-prefix check be replicated locally, not imported).
func isZh(lang string) bool {
	l := strings.ToLower(strings.TrimSpace(lang))
	if l == "zh" {
		return true
	}
	return strings.HasPrefix(l, "zh-") || strings.HasPrefix(l, "zh_")
}

// T returns the localized text for key in the requested language.
//
// Lookup rules (requirement 9.5):
//   - The language selects ZH for Chinese-family locales, otherwise EN.
//   - If the key exists but the selected language's string is empty, fall back
//     to English (English is both the default and the fallback language).
//   - If the key does not exist, return "" (empty string).
func T(key, lang string) string {
	entry, ok := texts[key]
	if !ok {
		return ""
	}
	if isZh(lang) && entry.ZH != "" {
		return entry.ZH
	}
	// English target, or Chinese requested but empty -> fall back to English.
	return entry.EN
}

// Tf is a convenience wrapper around T for entries that carry fmt verbs (e.g.
// counts or domain names). It looks the key up with T and, when a non-empty
// template is found, formats it with args via fmt.Sprintf. A missing key (T
// returns "") yields "" without invoking fmt.Sprintf, so callers never get the
// "%!(EXTRA ...)" noise for unknown keys.
func Tf(key, lang string, args ...any) string {
	s := T(key, lang)
	if s == "" {
		return ""
	}
	return fmt.Sprintf(s, args...)
}

// Has reports whether the catalog contains an entry for key. Useful for callers
// that want to distinguish "unknown key" from "known key with empty text".
func Has(key string) bool {
	_, ok := texts[key]
	return ok
}

// AllKeys returns every catalog key. Order is unspecified. It exists primarily
// so tests can assert that all entries provide both languages (requirement 9.1).
func AllKeys() []string {
	keys := make([]string, 0, len(texts))
	for k := range texts {
		keys = append(keys, k)
	}
	return keys
}
