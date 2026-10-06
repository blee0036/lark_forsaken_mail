package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// This file is the documentation smoke test of requirement 16 (design "Testing
// Strategy": «文档断言（SMOKE）：README 与相关文档包含需求 16.1–16.12 要求的小节与
// 关键词»). README.md is a deliverable of this feature just like the code is: a
// deployer who cannot find the per-field contrast, the two DNS models, the
// upgrade ordering or the Orphan_App_ID cleanup has to reverse-engineer them from
// source, which is exactly what requirement 16 exists to prevent. Prose rots
// silently — nothing compiles it — so the load-bearing parts of it are asserted
// here.
//
// What is asserted, and what deliberately is not:
//
//   - Asserted: that a section exists (located by a substring of its heading) and
//     that the tokens carrying its meaning appear inside THAT section — the field
//     names, the copy-pasteable commands, the log keys, the SQL, the numbered
//     ordering. Section-scoped rather than document-wide, because "the string
//     domain_rows appears somewhere in the README" is not the same claim as "the
//     Orphan_App_ID section tells you what the warning contains".
//   - Not asserted: exact prose. Every wording-sensitive obligation is expressed
//     as an alternatives group (anyOf), so rephrasing a sentence is free while
//     deleting the fact is not. No assertion depends on word order, punctuation,
//     bolding or line breaks.
//
// Each case is keyed by the acceptance criterion it defends and runs as its own
// subtest, so a failure names the unmet requirement, the section, and the missing
// token — enough to fix the README without opening the spec.
//
// Two guards keep the file from degrading into a no-op: TestRdmReadmeIsParsed
// pins that the document was really found and split into sections (a truncated or
// renamed README must fail loudly, not vacuously pass), and
// TestRdmSectionExtractorSelfCheck pins the extractor itself — in particular that
// a "#" comment inside a fenced code block is not mistaken for a heading, which
// this README contains several of (the "期望出现 ..." lines under the dig
// commands).
//
// Every package-level identifier added by this file is prefixed with rdm.

// rdmReadmeRel is the deliverable under test, relative to the repository root.
const rdmReadmeRel = "README.md"

// rdmMinReadmeBytes is a floor on the document size. It guards the failure mode
// that matters for a doc assertion: not a false alarm, but a README that got
// truncated or replaced by a stub while the section lookups somehow still passed.
const rdmMinReadmeBytes = 8000

// rdmMinSections is a floor on the number of headings discovered. Same reason: if
// the extractor stops finding sections, the section-scoped assertions below would
// all fail anyway, but this says why in one line.
const rdmMinSections = 20

// rdmHeadingRe matches an ATX heading line. Applied only outside fenced code
// blocks; see rdmSections.
var rdmHeadingRe = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)

// rdmOrderedItemRe matches a top-level ordered-list item ("1. ", "2. ", ...) at
// column zero. Indented continuations and nested lists are intentionally not
// matched: the assertion is about the visible step numbering of a procedure.
var rdmOrderedItemRe = regexp.MustCompile(`^(\d+)\.\s+\S`)

// rdmHostRe matches a dotted hostname, e.g. mx.example.com. It is how "the
// expected MX target is stated" is recognized without pinning the exact host.
var rdmHostRe = regexp.MustCompile(`[a-z0-9][a-z0-9-]*(?:\.[a-z0-9-]+)+`)

// rdmSection is one heading and everything under it, including any deeper nested
// headings (so "## 2. 配置 DNS" contains its "### 模型一 / 模型二" subsections).
type rdmSection struct {
	heading string
	level   int
	body    string
}

// rdmBlock is one fenced code block: its info string (language) and its content.
type rdmBlock struct {
	lang    string
	content string
}

// rdmCheck is one documentation obligation.
//
// section locates the section by a substring of its heading; within, when set,
// requires that section to be a subsection of the one whose heading contains
// within (the obligation is about WHERE the reader finds it, not only that it
// exists); tokens must all appear in that section; each anyOf group must be
// satisfied by at least one of its alternatives (this is where rewordable prose
// lives); extra runs a structural check and returns one description per problem
// found.
type rdmCheck struct {
	req     string
	name    string
	what    string
	section string
	within  string
	tokens  []string
	anyOf   [][]string
	extra   func(sec rdmSection) []string
}

// rdmSmokeScripts are the two container smoke-test deliverables requirement 16.9
// points the reader at, as repository-relative slash paths.
var rdmSmokeScripts = []string{
	"scripts/docker-smoke-test.sh",
	"scripts/docker-smoke-test.ps1",
}

// rdmRepoRootFromPackage is the repository root as seen from this package's
// directory, which is the working directory `go test` runs the test binary in
// (preservation_test.go reaches the same scripts the same way).
const rdmRepoRootFromPackage = "../.."

// rdmChecks is the requirement-by-requirement contract README.md must satisfy.
var rdmChecks = []rdmCheck{
	{
		req:     "16.1",
		name:    "field_contrast",
		what:    "the per-field contrast of apps[].id / apps[].app_id / apps[].platform",
		section: "逐字段对照",
		tokens: []string{
			"apps[].id", "apps[].app_id", "apps[].platform",
			"App_ID", "Lark_App_ID", "feishu", "lark",
		},
		anyOf: [][]string{
			{"写入数据库", "进入数据库"},
			{"不进入数据库主键", "不写入数据库", "不进入数据库"},
			{"数据关联", "数据归属"},
			{"日志标识", "app=<App_ID>"},
			{"API 基址", "API 地址"},
			{"WebSocket 接入地址", "WebSocket 地址"},
		},
	},
	{
		req:     "16.1",
		name:    "two_app_example",
		what:    "a complete configuration example holding at least two App_Config entries",
		section: "创建配置文件",
		tokens:  []string{"apps", "占位"},
		anyOf:   [][]string{{"逐字段对照"}},
		extra:   rdmExtraTwoAppJSON,
	},
	{
		req:     "16.2",
		name:    "dns_model_custom_domain",
		what:    "DNS model one: a custom domain's MX points at that App's mail_domain",
		section: "模型一",
		tokens:  []string{"MX", "mail_domain"},
		extra:   rdmExtraDigSelfCheck,
	},
	{
		req:     "16.2",
		name:    "dns_model_wildcard",
		what:    "DNS model two: the wildcard MX of *.<default_mail_domain> points at that App's mail_domain",
		section: "模型二",
		tokens:  []string{"MX", "mail_domain", "default_mail_domain", "wildcard"},
		extra:   rdmExtraDigSelfCheck,
	},
	{
		req:     "16.3",
		name:    "shared_server_address",
		what:    "several Apps' mail_domain may resolve to the same server address",
		section: "配置 DNS",
		tokens:  []string{"mail_domain"},
		anyOf: [][]string{
			{"可以指向同一台服务器地址", "指向同一台服务器", "指向同一个服务器地址"},
			{"共用同一个 `mail_domain`", "共用同一个 mail_domain"},
		},
	},
	{
		req:     "16.3",
		name:    "greet_hostname_rule",
		what:    "the two-level rule for the single SMTP greeting hostname",
		section: "SMTP 问候主机名",
		tokens:  []string{"mail_domain", "App_ID", "greet"},
		anyOf: [][]string{
			{"顶层", "Global_Config", "全局"},
			{"字节序最小", "最小"},
		},
	},
	{
		req:     "16.4",
		name:    "per_app_checklist",
		what:    "the per-App checklist covering minimum permissions, event subscriptions and menu event_key",
		section: "逐 App 检查清单",
		tokens: []string{
			"最小权限", "事件订阅", "event_key",
			"im:message.p2p_msg:readonly", "im:message:send_as_bot", "im:resource",
			"im.message.receive_v1", "card.action.trigger", "application.bot.menu_v6",
			"quick_start", "my_domains", "block_mgmt",
			"长连接",
		},
		extra: rdmExtraChecklistItems,
	},
	{
		req:     "16.5",
		name:    "upgrade_procedure",
		what:    "the numbered upgrade procedure with the data-dir backup and the startup-log review",
		section: "升级流程",
		tokens: []string{
			"备份", "data", "mail.db", "mail.db-wal", "mail.db-shm",
			"Schema_Version", "apps=", "app_not_configured",
		},
		anyOf: [][]string{
			{"自动迁移", "触发迁移", "迁移"},
			{"迁移行数", "行数"},
			{"回退", "回滚", "换回旧版"},
			{"启动日志", "docker logs"},
		},
		extra: rdmExtraOrderedSteps(4),
	},
	{
		// 5.11 is the same obligation seen from the data side: orphan data is kept
		// and cleanup is a manual, documented procedure.
		req:     "16.6/5.11",
		name:    "orphan_app_id",
		what:    "the Orphan_App_ID section: meaning, startup warning, retention, manual cleanup, uniqueness impact",
		section: "Orphan_App_ID",
		tokens: []string{
			"Orphan_App_ID", "app_id", "domain_user", "domain_rows",
			"app_not_configured", "手工清理", "DELETE FROM", "备份", "全局唯一",
		},
		anyOf: [][]string{
			{"当前配置", "配置的 App_ID 集合"},
			{"不删除", "默认保留", "原样留在库里"},
			{"行数"},
			{"重新绑定", "可以再次绑定", "变为未占用"},
		},
		extra: rdmExtraOrderedSteps(3),
	},
	{
		req:     "16.7",
		name:    "connection_quota",
		what:    "App count to WebSocket connection count is 1:1, and what that costs",
		section: "连接配额",
		tokens:  []string{"WebSocket", "配额", "内存"},
		anyOf: [][]string{
			{"一比一", "1:1", "一对一"},
			{"App 数量", "App 数"},
			{"开放平台"},
		},
	},
	{
		req:     "16.12",
		name:    "app_id_inheritance",
		what:    "the App_ID data-inheritance semantics",
		section: "数据继承语义",
		tokens:  []string{"App_ID", "继承", "Orphan_App_ID", "default", "字节", "小写"},
		anyOf: [][]string{
			{"唯一依据", "唯一的依据"},
			{"沿用", "相同"},
			{"空数据空间", "新开", "空的数据空间"},
			{"必须保留", "需保留", "保留一个"},
		},
	},
	{
		req:     "16.11",
		name:    "cross_platform_mix",
		what:    "one deployment may mix feishu and lark Apps, each set up on its own open platform",
		section: "跨平台混部",
		tokens:  []string{"feishu", "lark", "platform", "事件订阅", "event_key"},
		anyOf: [][]string{
			{"分别创建应用", "各自创建应用", "单独创建应用"},
			{"权限"},
		},
	},
	{
		req:     "16.10",
		name:    "non_goals",
		what:    "the non-goal boundaries: single SMTP port and greeting host, restart to add or remove an App",
		section: "非目标边界",
		tokens:  []string{"SMTP", "重启进程"},
		anyOf: [][]string{
			{"单监听端口", "单个监听端口", "单一监听端口"},
			{"单问候主机名", "单个问候主机名", "单一问候主机名"},
			{"新增或移除 App", "增删 App", "新增或删除 App"},
			{"不会热加载", "不支持", "热增删"},
		},
	},
	{
		req:     "16.8",
		name:    "container_invariants",
		what:    "the container config path /app/config.json and the default CMD are unchanged",
		section: "启动容器",
		tokens:  []string{"/app/config.json", "CMD", "-config", "DATA_DIR"},
		anyOf: [][]string{
			{"./bot -config /app/config.json", "bot -config /app/config.json"},
			{"不改变", "不变", "无需覆盖"},
		},
	},
	{
		// Located inside 「4. 启动容器」 on purpose: the two scripts' header
		// comments point the reader back at that section (2.50), so the pointer
		// only resolves while the smoke-test section stays nested in it.
		req:     "16.9",
		name:    "container_smoke_test",
		what:    "the container smoke test: both scripts, run on the new-format config-simple.json without overriding /app/config.json or the default CMD, and how a pass is recognized",
		section: "容器 smoke test",
		within:  "启动容器",
		tokens: []string{
			"scripts/docker-smoke-test.sh", "scripts/docker-smoke-test.ps1",
			"config-simple.json", "apps", "/app/config.json", "CMD",
		},
		anyOf: [][]string{
			{"新格式", "新配置格式"},
			{"不覆盖", "无需覆盖", "不改写"},
			{"占位凭据", "占位的凭据"},
			{"退出码"},
		},
		extra: rdmExtraScriptsInvoked(rdmSmokeScripts...),
	},
}

// ---------------------------------------------------------------------------
// Requirement 16 — README documents what a deployer needs
// ---------------------------------------------------------------------------

// TestRdmReadmeCoversRequirement16 asserts, one subtest per acceptance criterion,
// that README.md carries the sections and load-bearing keywords requirements
// 16.1–16.12 (plus 5.11) demand.
func TestRdmReadmeCoversRequirement16(t *testing.T) {
	doc := rdmDoc(t)
	sections := rdmSections(doc)

	for _, c := range rdmChecks {
		t.Run(c.req+"_"+c.name, func(t *testing.T) {
			sec, ok := rdmFindSection(sections, c.section)
			if !ok {
				t.Fatalf("requirement %s unmet: README has no section whose heading contains %q, which is where %s belongs; restore that section instead of scattering the facts elsewhere",
					c.req, c.section, c.what)
			}
			if c.within != "" {
				for _, problem := range rdmWithin(sections, sec, c.within) {
					t.Errorf("requirement %s unmet: %s (%s)", c.req, problem, c.what)
				}
			}
			for _, token := range c.tokens {
				if !strings.Contains(sec.body, token) {
					t.Errorf("requirement %s unmet: section %q is missing the token %q, needed for %s",
						c.req, sec.heading, token, c.what)
				}
			}
			for _, group := range c.anyOf {
				if !rdmContainsAny(sec.body, group) {
					t.Errorf("requirement %s unmet: section %q states none of %q, so %s is no longer documented (any one of those wordings is accepted)",
						c.req, sec.heading, group, c.what)
				}
			}
			if c.extra == nil {
				return
			}
			for _, problem := range c.extra(sec) {
				t.Errorf("requirement %s unmet: section %q %s (%s)", c.req, sec.heading, problem, c.what)
			}
		})
	}
}

// TestRdmReadmeIsParsed guards the assertions above against passing for the wrong
// reason: it pins that the README was actually located, is of a plausible size,
// splits into a realistic number of sections, has exactly one H1, and that no
// "heading" was harvested from inside a fenced code block.
func TestRdmReadmeIsParsed(t *testing.T) {
	doc := rdmDoc(t)
	if len(doc) < rdmMinReadmeBytes {
		t.Errorf("README.md is %d byte(s), want at least %d: the document under test looks truncated or replaced by a stub",
			len(doc), rdmMinReadmeBytes)
	}

	sections := rdmSections(doc)
	if len(sections) < rdmMinSections {
		t.Errorf("found %d section(s) in README.md, want at least %d: heading extraction is no longer working, so the section-scoped assertions would not mean anything",
			len(sections), rdmMinSections)
	}

	h1 := 0
	for _, sec := range sections {
		if sec.level == 1 {
			h1++
		}
		// The dig self-check blocks contain shell comments. If fence tracking
		// broke, they would surface here as level-1 headings.
		if strings.HasPrefix(sec.heading, "期望") || strings.HasPrefix(sec.heading, "dig ") {
			t.Errorf("a line inside a fenced code block was parsed as the heading %q: fenced-block tracking is broken",
				sec.heading)
		}
	}
	if h1 != 1 {
		t.Errorf("README.md has %d level-1 heading(s), want exactly 1: either the title changed or a code comment leaked into the heading set", h1)
	}
}

// TestRdmSectionExtractorSelfCheck exercises the extractor on synthetic markdown.
// A healthy README never shows that the extractor CAN be wrong, so the shapes
// that matter are constructed here: nesting (a section owns its deeper
// subsections), sibling boundaries (it stops at the next same-or-higher heading),
// and fenced shell comments (not headings at all).
func TestRdmSectionExtractorSelfCheck(t *testing.T) {
	const doc = "# Title\n" +
		"intro\n" +
		"## Alpha\n" +
		"alpha body\n" +
		"```bash\n" +
		"# 期望出现 App default 的 mail_domain：10 mx.example.com.\n" +
		"dig +short MX probe.inbox.example.com\n" +
		"```\n" +
		"### Alpha One\n" +
		"nested body\n" +
		"## Beta\n" +
		"beta body\n"

	sections := rdmSections(doc)
	var headings []string
	for _, sec := range sections {
		headings = append(headings, sec.heading)
	}
	want := []string{"Title", "Alpha", "Alpha One", "Beta"}
	if len(headings) != len(want) {
		t.Fatalf("headings = %q, want %q (a fenced shell comment or a nested heading was mis-parsed)", headings, want)
	}
	for i := range want {
		if headings[i] != want[i] {
			t.Fatalf("headings = %q, want %q", headings, want)
		}
	}

	alpha, ok := rdmFindSection(sections, "Alpha")
	if !ok {
		t.Fatal(`rdmFindSection(sections, "Alpha") found nothing`)
	}
	if alpha.heading != "Alpha" {
		t.Errorf("rdmFindSection matched %q, want the first match %q", alpha.heading, "Alpha")
	}
	if !strings.Contains(alpha.body, "nested body") {
		t.Error("section Alpha does not contain its ### subsection: nested content would be invisible to the assertions")
	}
	if strings.Contains(alpha.body, "beta body") {
		t.Error("section Alpha bled into the next ## section: a token from a sibling section would satisfy the wrong assertion")
	}

	// The fenced command must be reachable as a command, not as a heading.
	digs := rdmFencedCommands(alpha.body, "dig")
	if len(digs) != 1 || !strings.Contains(digs[0], "MX") {
		t.Errorf("rdmFencedCommands found %q, want the one dig command from the fenced block", digs)
	}

	blocks := rdmFencedBlocks(alpha.body)
	if len(blocks) != 1 || blocks[0].lang != "bash" {
		t.Fatalf("rdmFencedBlocks = %+v, want a single bash block", blocks)
	}
	if strings.Contains(blocks[0].content, "```") {
		t.Error("fenced block content kept its delimiters")
	}

	// A section that lists its steps out of order must be reported, otherwise the
	// ordering assertions of requirements 16.5 and 5.11 would be decorative.
	steps := rdmExtraOrderedSteps(3)(rdmSection{
		heading: "Synthetic",
		body:    "## Synthetic\n1. first\n3. third\n4. fourth\n",
	})
	if len(steps) == 0 {
		t.Error("rdmExtraOrderedSteps accepted the numbering 1, 3, 4: non-consecutive steps must be reported")
	}

	// The nesting judgment behind rdmCheck.within. Each rejection below takes a
	// different branch: a subsection of another chapter (the parent is higher but
	// does not own it), a same-level section, and a parent that does not exist.
	alphaOne, _ := rdmFindSection(sections, "Alpha One")
	beta, _ := rdmFindSection(sections, "Beta")
	if problems := rdmWithin(sections, alphaOne, "Alpha"); len(problems) != 0 {
		t.Errorf("rdmWithin rejected the ### subsection %q of %q: %q", alphaOne.heading, alpha.heading, problems)
	}
	for _, c := range []struct {
		name   string
		sec    rdmSection
		parent string
	}{
		{"subsection of another chapter", alphaOne, "Beta"},
		{"same level", beta, "Alpha"},
		{"missing parent", alphaOne, "Gamma"},
	} {
		if problems := rdmWithin(sections, c.sec, c.parent); len(problems) == 0 {
			t.Errorf("rdmWithin accepted %q as a subsection of %q (%s): a moved section would leave the pointers to it dangling unnoticed",
				c.sec.heading, c.parent, c.name)
		}
	}

	// rdmExtraScriptsInvoked: naming the scripts in prose gives the reader no
	// command, and a fenced command for a script that is not in the repository is
	// a dangling pointer. Both must be reported; the real scripts invoked from
	// fences must not be.
	invoked := rdmExtraScriptsInvoked(rdmSmokeScripts...)
	prose := rdmSection{
		heading: "Synthetic",
		body:    "## Synthetic\nrun " + strings.Join(rdmSmokeScripts, " or ") + "\n",
	}
	if problems := invoked(prose); len(problems) != len(rdmSmokeScripts) {
		t.Errorf("rdmExtraScriptsInvoked reported %q for scripts named only in prose, want one problem per script", problems)
	}
	fenced := rdmSection{
		heading: "Synthetic",
		body: "## Synthetic\n```bash\nbash " + rdmSmokeScripts[0] + "\n```\n" +
			"```powershell\npwsh -File " + rdmSmokeScripts[1] + "\n```\n",
	}
	if problems := invoked(fenced); len(problems) != 0 {
		t.Errorf("rdmExtraScriptsInvoked rejected fenced invocations of the real scripts: %q", problems)
	}
	const ghost = "scripts/no-such-smoke-test.sh"
	dangling := rdmSection{heading: "Synthetic", body: "## Synthetic\n```bash\nbash " + ghost + "\n```\n"}
	if problems := rdmExtraScriptsInvoked(ghost)(dangling); len(problems) != 1 || !strings.Contains(problems[0], "not in the repository") {
		t.Errorf("rdmExtraScriptsInvoked reported %q for a fenced command naming the missing %s, want exactly the missing-file problem", problems, ghost)
	}
}

// ---------------------------------------------------------------------------
// Structural checks
// ---------------------------------------------------------------------------

// rdmExtraTwoAppJSON requires a json code block that declares at least two
// App_Config entries, each with the three fields the contrast table is about plus
// its own credentials (requirement 16.1: «一个至少含两个 App_Config 的完整示例»).
func rdmExtraTwoAppJSON(sec rdmSection) []string {
	// Fields every App_Config element must carry for the example to be complete
	// enough to copy; two occurrences means two elements.
	fields := []string{`"id"`, `"platform"`, `"app_id"`, `"app_secret"`, `"mail_domain"`}

	var best []string
	for _, block := range rdmFencedBlocks(sec.body) {
		if block.lang != "json" || !strings.Contains(block.content, `"apps"`) {
			continue
		}
		var missing []string
		for _, field := range fields {
			if strings.Count(block.content, field) < 2 {
				missing = append(missing, field)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if best == nil || len(missing) < len(best) {
			best = missing
		}
	}
	if best == nil {
		return []string{`has no json code block containing an "apps" array: the configuration example is gone`}
	}
	return []string{`has a json example whose "apps" array does not show two complete App_Config entries; these fields appear fewer than twice: ` + strings.Join(best, ", ")}
}

// rdmExtraDigSelfCheck requires a copy-pasteable dig command for the MX record
// plus a stated expected MX target (requirement 16.2: «各给出至少一条可直接复制执行
// 的 dig 自检命令，同时给出该命令期望结果中应出现的 MX 目标»).
func rdmExtraDigSelfCheck(sec rdmSection) []string {
	var problems []string

	hasMX := false
	for _, cmd := range rdmFencedCommands(sec.body, "dig") {
		if strings.Contains(cmd, "MX") {
			hasMX = true
			break
		}
	}
	if !hasMX {
		problems = append(problems, "has no copy-pasteable `dig ... MX ...` command inside a fenced code block")
	}

	// The expected target is written as an annotation next to the command; any
	// line that says 期望 (or "expect") and names a dotted host satisfies it.
	stated := false
	for _, line := range strings.Split(sec.body, "\n") {
		if !strings.Contains(line, "期望") && !strings.Contains(strings.ToLower(line), "expect") {
			continue
		}
		if rdmHostRe.MatchString(line) {
			stated = true
			break
		}
	}
	if !stated {
		problems = append(problems, "never states the MX target the dig command is expected to print (no line mentioning 期望/expect together with a hostname)")
	}
	return problems
}

// rdmExtraChecklistItems requires the checklist to be item-by-item verifiable
// rather than a paragraph (requirement 16.4: «一份逐 App 重复执行的检查清单 ……
// 可逐项核对的条目»).
func rdmExtraChecklistItems(sec rdmSection) []string {
	const minItems = 6
	if n := strings.Count(sec.body, "- [ ]"); n < minItems {
		return []string{"has " + strconv.Itoa(n) + " checkbox item(s) (`- [ ]`), want at least " + strconv.Itoa(minItems) + ": the checklist must stay item-by-item verifiable"}
	}
	return nil
}

// rdmExtraOrderedSteps requires a procedure to be written as an ordered,
// consecutively numbered list starting at 1 (requirement 16.5: «以有序编号步骤说明
// 升级流程»; the Orphan cleanup is ordered for the same reason — the backup must
// precede the DELETEs).
func rdmExtraOrderedSteps(min int) func(sec rdmSection) []string {
	return func(sec rdmSection) []string {
		numbers := rdmOrderedNumbers(sec.body)
		if len(numbers) < min {
			return []string{"lists " + strconv.Itoa(len(numbers)) + " numbered step(s), want at least " + strconv.Itoa(min) + ": the procedure must stay an ordered, numbered list"}
		}
		if numbers[0] != 1 {
			return []string{"numbers its first step " + strconv.Itoa(numbers[0]) + " instead of 1"}
		}
		for i, n := range numbers {
			if n != i+1 {
				return []string{"has non-consecutive step numbers around step " + strconv.Itoa(n) + " (expected " + strconv.Itoa(i+1) + "): the ordering a reader must follow is no longer unambiguous"}
			}
		}
		return nil
	}
}

// rdmExtraScriptsInvoked requires every named repository file to be invoked from
// a fenced code block (a command the reader can copy, not a passing mention) and
// to exist in the repository. The second half is the reverse check whose absence
// let the scripts' README pointer dangle (root cause E-R1): a section that names a
// renamed or deleted script fails here instead of misleading the reader.
func rdmExtraScriptsInvoked(paths ...string) func(sec rdmSection) []string {
	return func(sec rdmSection) []string {
		var fenced []string
		for _, block := range rdmFencedBlocks(sec.body) {
			fenced = append(fenced, strings.Split(block.content, "\n")...)
		}

		var problems []string
		for _, path := range paths {
			invoked := false
			for _, line := range fenced {
				if strings.Contains(line, path) {
					invoked = true
					break
				}
			}
			if !invoked {
				problems = append(problems, "never invokes "+path+" from a fenced code block, so the reader has no command to copy")
			}
			if _, err := os.Stat(filepath.Join(rdmRepoRootFromPackage, filepath.FromSlash(path))); err != nil {
				problems = append(problems, "points at "+path+", which is not in the repository ("+err.Error()+")")
			}
		}
		return problems
	}
}

// rdmWithin reports, as problem descriptions, whether sec fails to be a
// subsection of the first section whose heading contains parent: the parent must
// exist, sit at a strictly higher level, and own sec's lines. A section owns all
// deeper headings up to its next sibling (rdmSections), so sec is nested exactly
// when the parent's body contains sec's body, which starts with sec's own heading
// line.
func rdmWithin(sections []rdmSection, sec rdmSection, parent string) []string {
	p, ok := rdmFindSection(sections, parent)
	if !ok {
		return []string{"README has no section whose heading contains " + strconv.Quote(parent) + " to hold the section " + strconv.Quote(sec.heading)}
	}
	if p.level >= sec.level || !strings.Contains(p.body, sec.body) {
		return []string{"section " + strconv.Quote(sec.heading) + " is not a subsection of " + strconv.Quote(p.heading) + ", which is where readers (and the pointers to it) look for it"}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Markdown helpers
// ---------------------------------------------------------------------------

// rdmDoc reads README.md from the repository root. It reuses nlfRepoRoot (same
// package, no_log_fatal_test.go), which verifies the go.mod module line so a
// stray go.mod in a parent directory cannot redirect the lookup.
func rdmDoc(t *testing.T) string {
	t.Helper()
	path := filepath.Join(nlfRepoRoot(t), rdmReadmeRel)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// rdmSections splits a markdown document into sections. A section owns every line
// from its heading up to the next heading of the same or a higher level, so
// nested subsections are part of their parent. Lines inside fenced code blocks are
// never treated as headings: this README's dig examples annotate their expected
// output with shell comments.
func rdmSections(doc string) []rdmSection {
	lines := strings.Split(doc, "\n")

	type rdmHead struct {
		level int
		line  int
		text  string
	}
	var heads []rdmHead

	inFence := false
	for i, line := range lines {
		if rdmIsFence(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := rdmHeadingRe.FindStringSubmatch(line); m != nil {
			heads = append(heads, rdmHead{level: len(m[1]), line: i, text: strings.TrimSpace(m[2])})
		}
	}

	sections := make([]rdmSection, 0, len(heads))
	for i, h := range heads {
		end := len(lines)
		for j := i + 1; j < len(heads); j++ {
			if heads[j].level <= h.level {
				end = heads[j].line
				break
			}
		}
		sections = append(sections, rdmSection{
			heading: h.text,
			level:   h.level,
			body:    strings.Join(lines[h.line:end], "\n"),
		})
	}
	return sections
}

// rdmFindSection returns the first section whose heading contains substr.
func rdmFindSection(sections []rdmSection, substr string) (rdmSection, bool) {
	for _, sec := range sections {
		if strings.Contains(sec.heading, substr) {
			return sec, true
		}
	}
	return rdmSection{}, false
}

// rdmFencedBlocks returns the fenced code blocks of a body, delimiters stripped.
func rdmFencedBlocks(body string) []rdmBlock {
	var blocks []rdmBlock
	var current *rdmBlock
	var content []string

	for _, line := range strings.Split(body, "\n") {
		if !rdmIsFence(line) {
			if current != nil {
				content = append(content, line)
			}
			continue
		}
		if current == nil {
			lang := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "`~"))
			current = &rdmBlock{lang: lang}
			content = nil
			continue
		}
		current.content = strings.Join(content, "\n")
		blocks = append(blocks, *current)
		current, content = nil, nil
	}
	if current != nil { // unterminated fence: keep what was collected
		current.content = strings.Join(content, "\n")
		blocks = append(blocks, *current)
	}
	return blocks
}

// rdmFencedCommands returns the lines inside fenced code blocks that invoke the
// named command, i.e. the commands a reader can actually copy and run.
func rdmFencedCommands(body, command string) []string {
	var found []string
	for _, block := range rdmFencedBlocks(body) {
		for _, line := range strings.Split(block.content, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, command+" ") {
				found = append(found, trimmed)
			}
		}
	}
	return found
}

// rdmOrderedNumbers returns the numbers of the top-level ordered-list items of a
// body, in document order, ignoring fenced code blocks (a numbered log line or
// SQL comment is not a step).
func rdmOrderedNumbers(body string) []int {
	var numbers []int
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		if rdmIsFence(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := rdmOrderedItemRe.FindStringSubmatch(line); m != nil {
			numbers = append(numbers, rdmAtoi(m[1]))
		}
	}
	return numbers
}

// rdmIsFence reports whether a line opens or closes a fenced code block. Leading
// whitespace is tolerated: this README fences code inside list items.
func rdmIsFence(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")
}

// rdmContainsAny reports whether body contains at least one of the alternatives.
func rdmContainsAny(body string, alternatives []string) bool {
	for _, alt := range alternatives {
		if strings.Contains(body, alt) {
			return true
		}
	}
	return false
}

// rdmAtoi parses rdmOrderedItemRe's numeric capture. The regexp guarantees the
// input is a decimal run, so a parse error is impossible and reported as 0.
func rdmAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}
