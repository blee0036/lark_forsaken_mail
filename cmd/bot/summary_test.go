package main

// summary_test.go owns task 17.9: the startup summary logs of requirements 14.2
// and 14.3, produced by main's logAppSummaries and logGlobalSummary (startup
// step ⑬, emitted once every App is ready and the SMTP port is bound).
//
// What is asserted, per configuration:
//
//   - the per-App summary is EXACTLY one line per configured App, in ascending
//     App_ID byte order regardless of the order the Apps appear in the file, and
//     each line carries all of `app`, `platform`, `lark_app_id`, `mail_domain`
//     (normalized), `default_mail_domain` (post-requirement-1.6 fallback),
//     `admin_configured` and `upload_configured` with the expected VALUES
//     (requirement 14.2);
//   - `app_name` is present exactly when the App configured a non-empty `name`
//     and the key is omitted entirely otherwise (requirements 14.8, 14.9), which
//     is what config.App.LogTag decides;
//   - the global summary is EXACTLY one line carrying the App total, one
//     `platform_<value>=<count>` field per platform that actually occurs — in
//     ascending platform order, so two starts of one file log the same line —
//     the SMTP listen address, the greeting host and `greet_source`
//     (requirement 14.3);
//   - `greet_source` distinguishes requirement 1.4 (`global`, Global_Config
//     supplied mail_domain) from requirement 1.10 (`app=<App_ID>`, the App with
//     the smallest App_ID supplied it);
//   - no credential reaches either summary: every configuration below writes
//     high-entropy app_secret / verification_token / encrypt_key / upload_token
//     values and testutil.AssertNoSecretSubstring searches the captured output
//     for every 8-byte window of each of them (requirement 14.4);
//   - every summary line reads back exactly as written: ParseLogFieldsStrict
//     reports zero anomalies (no value with glued punctuation, no key that is
//     not identifier-shaped, no key twice), so the key/value judgements below
//     are made on the line the producer meant rather than on a parse of it.
//
// Two top-level tests share that judgement (sumCheck). TestStartupSummaryLogs
// holds the original three cases (App counts 2, 3 and 1).
// TestSummaryPerAppLinesAtFourAndFiveApps holds App counts 4 and 5, which the
// review's requirement 8.5 (App counts 2 to 5) also asks for (remediation
// bugfix 2.17, Finding F-061). It is a separate function, not two more rows of
// the first table, because 2.17's observation command filters on
// `-run '^TestSummary'`, which does not select TestStartupSummaryLogs
// (Finding F-095). That test is not renamed: the review spec's frozen records
// reproduce it by name.
//
// How the lines are judged matters. Every criterion is a key/value EQUALITY
// comparison over testutil.ParseLogFields — never strings.Contains — because a
// valid App_ID may be a single byte (requirement 2.1), so the App_ID "a" occurs
// inside "ab", inside every domain and inside the prose of the lines themselves
// (requirement 15.26). Case 2 below deliberately configures the adversarial
// trio "a" / "ab" / "z-app" so a substring-based assertion could not pass.
//
// The two helpers are called directly rather than through a full startup: they
// are pure functions of (*config.Config, net.Addr), and calling them on a freshly
// reset log buffer is what makes "exactly N + 1 lines" assertable — nothing else
// can contribute a line.
//
// Every package-level identifier is prefixed sum so this file can live beside the
// other cmd/bot test files in package main.
//
// Validates: Requirements 14.2, 14.3, 2.17

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/testutil"
)

// sumCreds are one App's four credential values. They are 32 bytes of
// mixed-case alphanumerics with no relation to any other text in the generated
// configuration, which is what makes the 8-byte sliding-window search of
// testutil.AssertNoSecretSubstring meaningful: a window of one of these values
// cannot occur in a log line by accident, so any hit is a real leak
// (requirement 14.4).
type sumCreds struct {
	appSecret         string
	verificationToken string
	encryptKey        string
	uploadToken       string
}

// all lists the four values for the leak assertion. upload_token is included
// even for an App that leaves the upload endpoint unconfigured: the value is
// then absent from the configuration too, so the extra check is free.
func (c sumCreds) all() []string {
	return []string{c.appSecret, c.verificationToken, c.encryptKey, c.uploadToken}
}

// Five independent credential sets. No case gives two of its Apps the same
// set, so the five-App case uses all five.
var (
	sumCredsA = sumCreds{
		appSecret:         "hJ4vQ2xT7mB9sL1kD6pRz3wZ8yF5nC0g",
		verificationToken: "wR8tY3uI6oP1aS4dF7gHj0kL9zX2cV5b",
		encryptKey:        "qM5nB8vC1xZ4lK7jH0gFd3sA6pO9iU2y",
		uploadToken:       "zX9cV6bN3mQ0wE7rT4yUi1oP8aS5dF2g",
	}
	sumCredsB = sumCreds{
		appSecret:         "Lp3Wd8Kj6Rf1Ty9Uh4Bn7Vc2Xz5Qm0Ge",
		verificationToken: "Nv6Mb2Cx9Zl4Ks7Jd0Hg3Fa8Pw5Rt1Yu",
		encryptKey:        "Ti7Ro2Pe5Wq8Yz1Ux4Ic9Ov6As3Df0Gh",
		uploadToken:       "Bj5Nk8Ml2Qp6Wr9Ts4Vd7Xc1Zf3Hy0Ga",
	}
	sumCredsC = sumCreds{
		appSecret:         "Cf2Hs9Jw4Nd7Kq1Lz6Pv3Rb8Tm5Yx0Ug",
		verificationToken: "Dg8Kp3Mz6Qt1Vw9Xb4Yn7Rl2Sc5Hf0Ja",
		encryptKey:        "Ek4Lq7Nr2Sv5Wy8Zc1Bd6Gh9Jm3Pt0Xu",
		uploadToken:       "Fm1Nt6Qw9Sz3Vb7Xd2Yg5Hk8Lp4Rc0Jb",
	}
	sumCredsD = sumCreds{
		appSecret:         "Gn9Pv4Rx7Tb2Wd5Yh8Kc1Lf6Mq3Sz0Ju",
		verificationToken: "Hq2Sw5Ub8Xe1Zg4Bj7Dl0Fn3Pr6Tv9Ky",
		encryptKey:        "Jr6Tx1Vc4Yf7Ah0Ck3Em9Gp2Ls5Nw8Qz",
		uploadToken:       "Ks3Uy8Wd1Zh6Bk4Dm9Fp2Hr7Jt0Lv5Nx",
	}
	sumCredsE = sumCreds{
		appSecret:         "Qa3Wz8Ex1Rc6Tv4Yb9Un2Im7Ok5Pl0Hj",
		verificationToken: "Sd5Fg0Hj3Kl8Zx1Cv6Bn4Mq9Wr2Ty7Ue",
		encryptKey:        "Vh1Nj6Mk9Lp4Oi7Uy2Tr5Ew8Qa3Sd0Fz",
		uploadToken:       "Xc8Vb3Nm6Qw1Er4Ty9Ui2Op7As5Df0Gk",
	}
)

// sumApp is one App to write into the generated configuration, paired with the
// values its summary line must carry. Expected values are spelled out rather
// than read back from the loaded *config.Config: an expectation derived from the
// same snapshot the production code prints would hold no matter what
// normalization or fallback did.
type sumApp struct {
	// id is apps[].id — also the ascending sort key of the summary lines.
	id string
	// name is apps[].name; "" means the key is omitted from the file, so the
	// line must carry no app_name field at all (requirement 14.9).
	name string
	// platform is apps[].platform, and feeds the global line's platform_<value>
	// grouping.
	platform string

	// rawMailDomain is written into the file; wantMailDomain is the normalized
	// (lowercase punycode) form requirement 14.2 asks the line to print.
	rawMailDomain  string
	wantMailDomain string
	// rawDefaultMailDomain is written into the file, or omitted when empty — in
	// which case requirement 1.6's fallback makes the effective value this App's
	// own mail_domain. wantDefaultMailDomain is the post-fallback, normalized
	// value.
	rawDefaultMailDomain  string
	wantDefaultMailDomain string

	// larkAppID is apps[].app_id, a public application identifier and therefore
	// the one identity field the summary prints verbatim.
	larkAppID string

	// adminOpenID non-empty <=> admin_configured=true (App.HasAdmin).
	adminOpenID string
	// upload true writes BOTH upload_url and upload_token (requirement 2.5
	// rejects half a pair) <=> upload_configured=true (App.HasUpload).
	upload bool

	// creds supplies the four credential values for this App.
	creds sumCreds
}

// sumFixture is one whole configuration plus the global line it must produce.
type sumFixture struct {
	// globalMailDomain is Global_Config's mail_domain; "" omits the key, which
	// is what moves the greeting host to the App with the smallest App_ID
	// (requirement 1.10 instead of 1.4).
	globalMailDomain string

	// mailinHost / mailinPort are written as the "mailin" block when either is
	// set; leaving both zero omits the block entirely and lets the 0.0.0.0:25
	// default apply.
	mailinHost string
	mailinPort int

	// bindListener makes the case bind a real ephemeral TCP listener and pass
	// its address to logGlobalSummary, the way startup passes smtpSrv.Addr().
	// The logged smtp= field must then be the port actually in use rather than
	// the configured one.
	bindListener bool
	// wantSMTP is the expected smtp= value when bindListener is false.
	wantSMTP string

	// wantGreet / wantGreetSource are the expected greeting host and its origin
	// marker ("global" or "app=<App_ID>").
	wantGreet       string
	wantGreetSource string

	// apps is in FILE order, which the cases deliberately keep out of App_ID
	// order so the ascending ordering of requirement 14.2 is actually tested.
	apps []sumApp
}

// TestStartupSummaryLogs is the example-based coverage of requirements 14.2 and
// 14.3. The three cases together exercise both greet_source branches, a present
// and an absent `name`, all four admin/upload flag combinations, a single- and a
// two-platform deployment, the configured-vs-bound SMTP address, and an App_ID
// set that is adversarial for substring matching.
//
// Validates: Requirements 14.2, 14.3
func TestStartupSummaryLogs(t *testing.T) {
	cases := []struct {
		name    string
		fixture sumFixture
	}{
		{
			// Requirement 1.4: Global_Config supplies the greeting host, so
			// greet_source is `global`. Two platforms, so the global line groups
			// by both values. No mailin block: the 0.0.0.0:25 default applies.
			name: "two platforms with a Global_Config greeting host",
			fixture: sumFixture{
				globalMailDomain: "Greet.Example.COM",
				wantSMTP:         "0.0.0.0:25",
				wantGreet:        "greet.example.com",
				wantGreetSource:  "global",
				apps: []sumApp{
					{
						// name present, admin + upload both configured.
						id:                    "app-a",
						name:                  "Feishu-Primary",
						platform:              config.PlatformFeishu,
						rawMailDomain:         "A.Example.COM",
						wantMailDomain:        "a.example.com",
						wantDefaultMailDomain: "a.example.com", // requirement 1.6 fallback
						larkAppID:             "cli_a0000000000001",
						adminOpenID:           "ou_admin_a",
						upload:                true,
						creds:                 sumCredsA,
					},
					{
						// name absent, neither admin nor upload configured, and
						// an explicit default_mail_domain of its own.
						id:                    "app-b",
						platform:              config.PlatformLark,
						rawMailDomain:         "b.example.org",
						wantMailDomain:        "b.example.org",
						rawDefaultMailDomain:  "Mail.B.Example.ORG",
						wantDefaultMailDomain: "mail.b.example.org",
						larkAppID:             "cli_b0000000000002",
						creds:                 sumCredsB,
					},
				},
			},
		},
		{
			// Requirement 1.10: Global_Config has no mail_domain, so the
			// greeting host comes from the App with the smallest App_ID ("a")
			// and greet_source names it. The App_IDs are the adversarial set —
			// "a" is a prefix of "ab" and occurs inside every domain and inside
			// the word "apps" in the global line itself — and the file order is
			// descending, so the ascending output order is not inherited from it.
			name: "greeting host falls back to the smallest App_ID",
			fixture: sumFixture{
				mailinHost:      "127.0.0.1",
				mailinPort:      2525,
				wantSMTP:        "127.0.0.1:2525",
				wantGreet:       "a.example.com",
				wantGreetSource: "app=a",
				apps: []sumApp{
					{
						id:                    "z-app",
						platform:              config.PlatformFeishu,
						rawMailDomain:         "z.example.com",
						wantMailDomain:        "z.example.com",
						wantDefaultMailDomain: "z.example.com",
						larkAppID:             "cli_z0000000000003",
						creds:                 sumCredsC,
					},
					{
						// admin configured, upload not.
						id:                    "ab",
						name:                  "Team-AB",
						platform:              config.PlatformFeishu,
						rawMailDomain:         "ab.example.com",
						wantMailDomain:        "ab.example.com",
						wantDefaultMailDomain: "ab.example.com",
						larkAppID:             "cli_ab000000000004",
						adminOpenID:           "ou_admin_ab",
						creds:                 sumCredsD,
					},
					{
						// The single-byte App_ID, and the source of the
						// greeting host.
						id:                    "a",
						platform:              config.PlatformLark,
						rawMailDomain:         "a.example.com",
						wantMailDomain:        "a.example.com",
						wantDefaultMailDomain: "a.example.com",
						larkAppID:             "cli_a0000000000005",
						creds:                 sumCredsA,
					},
				},
			},
		},
		{
			// One App, one platform, and a bound listener: the logged address
			// must be the port actually in use, not the configured one.
			// upload configured while admin is not, completing the flag matrix.
			name: "single App reports the bound listener address",
			fixture: sumFixture{
				globalMailDomain: "greet.example.net",
				mailinHost:       "127.0.0.1",
				mailinPort:       2526,
				bindListener:     true,
				wantGreet:        "greet.example.net",
				wantGreetSource:  "global",
				apps: []sumApp{
					{
						id:                    "solo",
						name:                  "Solo-App",
						platform:              config.PlatformLark,
						rawMailDomain:         "solo.example.com",
						wantMailDomain:        "solo.example.com",
						wantDefaultMailDomain: "solo.example.com",
						larkAppID:             "cli_s0000000000006",
						upload:                true,
						creds:                 sumCredsB,
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// No t.Parallel anywhere in this file: CaptureLogs redirects the
			// process-wide standard logger.
			sumCheck(t, tc.fixture)
		})
	}
}

// TestSummaryPerAppLinesAtFourAndFiveApps adds App counts 4 and 5 to the
// startup summary coverage (remediation bugfix 2.17). The review's requirement
// 8.5 asks for App counts 2 to 5; TestStartupSummaryLogs stops at 3. Each case
// goes through the same sumCheck as the original three. It asserts:
//
//   - exactly one per-App line per App (the line count is N + 1 and the global
//     line carries no `app` key);
//   - the lines come in ascending App_ID byte order. That order is also written
//     out as wantOrder, and sumCheckOrderingFixture checks that it really is
//     the byte order of the configured ids;
//   - each line carries all seven elements of Source_Spec requirement 14.2 with
//     the expected VALUES: `app`, `platform`, `lark_app_id`, normalized
//     `mail_domain`, post-fallback `default_mail_domain`, `admin_configured`,
//     `upload_configured`. `app_name` is present exactly when a name is set.
//
// The App_ID sets are built so a wrong ordering would fail. The file order is
// not ascending, and neither is the order a length-first comparison would give.
// One id is a single byte, and one id is a proper prefix of the others. The
// charset [a-z0-9_-] sorts in byte order as '-' < '0'..'9' < '_' < 'a'..'z', so:
//
//   - four Apps: "m" < "m-x" < "m0" < "m_x". A comparison that ignores
//     punctuation would put "m0" before "m-x", and a length-first one would
//     give "m", "m0", "m-x", "m_x".
//   - five Apps: "-" < "n" < "n10" < "n9" < "n_". A natural (numeric) sort
//     would put "n9" before "n10".
//
// Two of the Apps make substring judgement fail on purpose. The 4-App case
// gives App "m_x" the name "Ops Team app=m0". It is %q-delimited by LogTag, so
// it parses as ONE `app_name` value and the line still carries exactly one
// `app`, yet `grep 'app=m0'` would also return that line. The 5-App case omits
// Global_Config's mail_domain, so the greeting host comes from the smallest
// App_ID "-" (requirement 1.10). Its domain is written in mixed case, and App
// "n" gets an IDN domain, so the normalization claim of requirement 14.2 is
// judged on punycode as well as on case.
//
// Validates: Requirements 2.17 (Source_Spec 14.2, 14.3)
func TestSummaryPerAppLinesAtFourAndFiveApps(t *testing.T) {
	cases := []struct {
		name string
		// wantOrder is the expected App_ID sequence of the per-App lines,
		// written out rather than only computed, so the byte order the case
		// exercises is visible in the table.
		wantOrder []string
		fixture   sumFixture
	}{
		{
			// Four Apps covering all four admin/upload flag combinations, two per
			// platform, with a Global_Config greeting host and a configured
			// mailin address.
			name:      "4 Apps in ascending App_ID byte order",
			wantOrder: []string{"m", "m-x", "m0", "m_x"},
			fixture: sumFixture{
				globalMailDomain: "Greet.Four.Example.COM",
				mailinHost:       "127.0.0.1",
				mailinPort:       2527,
				wantSMTP:         "127.0.0.1:2527",
				wantGreet:        "greet.four.example.com",
				wantGreetSource:  "global",
				apps: []sumApp{
					{
						// Largest in byte order, first in the file. The name has
						// whitespace and an embedded `app=`, both inside the
						// quotes LogTag writes.
						id:                    "m_x",
						name:                  "Ops Team app=m0",
						platform:              config.PlatformLark,
						rawMailDomain:         "MX.Four.Example.COM",
						wantMailDomain:        "mx.four.example.com",
						wantDefaultMailDomain: "mx.four.example.com", // requirement 1.6 fallback
						larkAppID:             "cli_m0000000000011",
						adminOpenID:           "ou_admin_m_x",
						upload:                true,
						creds:                 sumCredsA,
					},
					{
						// The single-byte id, a prefix of the other three.
						// Neither admin nor upload, and an explicit
						// default_mail_domain of its own.
						id:                    "m",
						platform:              config.PlatformFeishu,
						rawMailDomain:         "M.Four.Example.COM",
						wantMailDomain:        "m.four.example.com",
						rawDefaultMailDomain:  "Inbox.M.Four.Example.COM",
						wantDefaultMailDomain: "inbox.m.four.example.com",
						larkAppID:             "cli_m0000000000012",
						creds:                 sumCredsB,
					},
					{
						// admin configured, upload not.
						id:                    "m-x",
						name:                  "M-Dash",
						platform:              config.PlatformFeishu,
						rawMailDomain:         "m-x.four.example.com",
						wantMailDomain:        "m-x.four.example.com",
						wantDefaultMailDomain: "m-x.four.example.com",
						larkAppID:             "cli_m0000000000013",
						adminOpenID:           "ou_admin_m_dash",
						creds:                 sumCredsC,
					},
					{
						// upload configured, admin not.
						id:                    "m0",
						platform:              config.PlatformLark,
						rawMailDomain:         "M0.Four.Example.COM",
						wantMailDomain:        "m0.four.example.com",
						wantDefaultMailDomain: "m0.four.example.com",
						larkAppID:             "cli_m0000000000014",
						upload:                true,
						creds:                 sumCredsD,
					},
				},
			},
		},
		{
			// Five Apps, three feishu and two lark. Global_Config has no
			// mail_domain and there is no mailin block, so the greeting host
			// comes from the smallest App_ID and the 0.0.0.0:25 default applies.
			name:      "5 Apps in ascending App_ID byte order",
			wantOrder: []string{"-", "n", "n10", "n9", "n_"},
			fixture: sumFixture{
				wantSMTP:        "0.0.0.0:25",
				wantGreet:       "dash.five.example.com",
				wantGreetSource: "app=-",
				apps: []sumApp{
					{
						// A non-ASCII name, printed inside LogTag's quotes.
						// Admin and upload both configured.
						id:                    "n9",
						name:                  "Lark 五号",
						platform:              config.PlatformLark,
						rawMailDomain:         "N9.Five.Example.COM",
						wantMailDomain:        "n9.five.example.com",
						wantDefaultMailDomain: "n9.five.example.com",
						larkAppID:             "cli_n0000000000021",
						adminOpenID:           "ou_admin_n9",
						upload:                true,
						creds:                 sumCredsA,
					},
					{
						// A prefix of "n10", "n9" and "n_". The IDN mail_domain
						// and default_mail_domain must both be printed in
						// punycode.
						id:                    "n",
						platform:              config.PlatformFeishu,
						rawMailDomain:         "Bücher.Five.Example.COM",
						wantMailDomain:        "xn--bcher-kva.five.example.com",
						rawDefaultMailDomain:  "Mail.Bücher.Five.Example.COM",
						wantDefaultMailDomain: "mail.xn--bcher-kva.five.example.com",
						larkAppID:             "cli_n0000000000022",
						creds:                 sumCredsB,
					},
					{
						// admin configured, upload not.
						id:                    "n_",
						name:                  "N Underscore",
						platform:              config.PlatformFeishu,
						rawMailDomain:         "n-under.five.example.com",
						wantMailDomain:        "n-under.five.example.com",
						wantDefaultMailDomain: "n-under.five.example.com",
						larkAppID:             "cli_n0000000000023",
						adminOpenID:           "ou_admin_n_under",
						creds:                 sumCredsC,
					},
					{
						// The single-byte id and the smallest in byte order ('-'
						// is the lowest byte of the charset). It supplies the
						// greeting host, normalized.
						id:                    "-",
						platform:              config.PlatformLark,
						rawMailDomain:         "Dash.Five.Example.COM",
						wantMailDomain:        "dash.five.example.com",
						wantDefaultMailDomain: "dash.five.example.com",
						larkAppID:             "cli_n0000000000024",
						adminOpenID:           "ou_admin_dash",
						creds:                 sumCredsD,
					},
					{
						// upload configured, admin not. It sorts before "n9"
						// in byte order.
						id:                    "n10",
						platform:              config.PlatformFeishu,
						rawMailDomain:         "N10.Five.Example.COM",
						wantMailDomain:        "n10.five.example.com",
						wantDefaultMailDomain: "n10.five.example.com",
						larkAppID:             "cli_n0000000000025",
						upload:                true,
						creds:                 sumCredsE,
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sumCheckOrderingFixture(t, tc.fixture, tc.wantOrder)
			sumCheck(t, tc.fixture)
		})
	}
}

// sumCheckOrderingFixture fails the case before anything runs if its App_ID set
// could not catch a wrong ordering. wantOrder must equal the byte-sorted ids,
// and that order must differ from the file order (so a summary that echoes the
// file fails) and from length-first order. The set must also contain a
// single-byte id and an id that is a proper prefix of another.
//
// These are checks on the fixture itself, so a later edit to the table cannot
// quietly make the ordering assertion vacuous.
func sumCheckOrderingFixture(t *testing.T, fx sumFixture, wantOrder []string) {
	t.Helper()

	fileOrder := make([]string, len(fx.apps))
	for i, app := range fx.apps {
		fileOrder[i] = app.id
	}
	byteOrder := append([]string(nil), fileOrder...)
	sort.Strings(byteOrder)
	if !sumEqualStrings(wantOrder, byteOrder) {
		t.Fatalf("fixture: wantOrder %q is not the ascending byte order %q of the configured App_IDs",
			wantOrder, byteOrder)
	}

	lengthFirst := append([]string(nil), fileOrder...)
	sort.Slice(lengthFirst, func(i, j int) bool {
		if len(lengthFirst[i]) != len(lengthFirst[j]) {
			return len(lengthFirst[i]) < len(lengthFirst[j])
		}
		return lengthFirst[i] < lengthFirst[j]
	})

	var oneByte, prefixPair bool
	for _, id := range fileOrder {
		if len(id) == 1 {
			oneByte = true
		}
		for _, other := range fileOrder {
			if other != id && strings.HasPrefix(other, id) {
				prefixPair = true
			}
		}
	}

	if sumEqualStrings(fileOrder, byteOrder) {
		t.Fatalf("fixture: the file order %q is already ascending, so the case cannot tell sorting from echoing the file",
			fileOrder)
	}
	if sumEqualStrings(lengthFirst, byteOrder) {
		t.Fatalf("fixture: length-first order %q equals byte order, so the case cannot tell the two comparisons apart",
			lengthFirst)
	}
	if !oneByte {
		t.Fatalf("fixture: no single-byte App_ID among %q", fileOrder)
	}
	if !prefixPair {
		t.Fatalf("fixture: no App_ID among %q is a proper prefix of another", fileOrder)
	}
}

// sumCheck loads one fixture, emits the two summaries into a freshly reset log
// buffer, and judges every line.
func sumCheck(t *testing.T, fx sumFixture) {
	t.Helper()

	buffer := testutil.CaptureLogs(t)
	cfg := sumLoadConfig(t, fx)
	// What config.Load logged (deprecation warnings, the requirement 1.10 notice,
	// the overlap notice) is judged elsewhere; it is kept only for the credential
	// scan at the end.
	loadOutput := buffer.Output()

	addr, wantSMTP := sumListenAddr(t, fx)

	buffer.Reset()
	logAppSummaries(cfg)
	logGlobalSummary(cfg, addr)
	lines := buffer.Lines()

	// Exactly one line per App plus exactly one global line: both helpers write
	// nothing else, so the count settles "恰好一行" for both requirements at once.
	wantLines := len(fx.apps) + 1
	if len(lines) != wantLines {
		t.Fatalf("the startup summary emitted %d line(s), want exactly %d (one per App plus one global line):\n%s",
			len(lines), wantLines, strings.Join(lines, "\n"))
	}

	// Every line must parse with zero anomalies before any value is compared:
	// ParseLogFields reads a glued `mail_domain=a.example.com,` as a wrong value
	// and silently keeps only the first of two `app` keys, so a clean strict
	// parse is what makes the equality checks below judge the bytes the
	// producer meant.
	for i, line := range lines {
		if _, anomalies := testutil.ParseLogFieldsStrict(line); len(anomalies) != 0 {
			t.Errorf("startup summary line #%d has %d field anomalies %v, want 0:\n%s",
				i, len(anomalies), anomalies, line)
		}
	}

	sumCheckAppLines(t, fx, lines[:len(fx.apps)])
	sumCheckGlobalLine(t, fx, lines[len(fx.apps)], wantSMTP)

	// Requirement 14.4: not one 8-byte window of any credential may appear in
	// anything the startup logged.
	var secrets []string
	for _, app := range fx.apps {
		secrets = append(secrets, app.creds.all()...)
	}
	testutil.AssertNoSecretSubstring(t, loadOutput+buffer.Output(), secrets...)
}

// sumCheckAppLines judges the per-App summary block (requirement 14.2): the
// lines must describe the configured Apps in ascending App_ID byte order, one
// each, with every key present and equal to the expected value.
func sumCheckAppLines(t *testing.T, fx sumFixture, lines []string) {
	t.Helper()

	want := make([]sumApp, len(fx.apps))
	copy(want, fx.apps)
	sort.Slice(want, func(i, j int) bool { return want[i].id < want[j].id })

	for i, app := range want {
		line := lines[i]

		// The App_ID must be carried by exactly one `app` field: a second one
		// would make `grep 'app=<id>'` attribute the line to two Apps
		// (requirements 14.1, 14.7).
		if n := len(testutil.ParseLogFieldsMulti(line)["app"]); n != 1 {
			t.Errorf("per-App summary line #%d parses %d `app` field(s), want exactly 1:\n%s", i, n, line)
		}

		fields := map[string]string{
			"app":                 app.id,
			"platform":            app.platform,
			"lark_app_id":         app.larkAppID,
			"mail_domain":         app.wantMailDomain,
			"default_mail_domain": app.wantDefaultMailDomain,
			"admin_configured":    strconv.FormatBool(app.adminOpenID != ""),
			"upload_configured":   strconv.FormatBool(app.upload),
		}
		if app.name != "" {
			// Requirement 14.8: a configured name is printed under the fixed
			// app_name key.
			fields["app_name"] = app.name
		}
		what := "per-App summary line #" + strconv.Itoa(i)
		sumAssertFields(t, what, line, fields)

		if app.name == "" {
			// Requirement 14.9: the key is omitted, not emitted empty.
			sumAssertNoField(t, what, line, "app_name")
		}
	}
}

// sumCheckGlobalLine judges the single global summary line (requirement 14.3):
// the App total, the per-platform counts (present for exactly the platforms that
// occur, in ascending order), the SMTP listen address, the greeting host and its
// origin.
func sumCheckGlobalLine(t *testing.T, fx sumFixture, line, wantSMTP string) {
	t.Helper()

	counts := make(map[string]int, 2)
	for _, app := range fx.apps {
		counts[app.platform]++
	}

	fields := map[string]string{
		"apps":         strconv.Itoa(len(fx.apps)),
		"smtp":         wantSMTP,
		"greet":        fx.wantGreet,
		"greet_source": fx.wantGreetSource,
	}
	wantPlatformKeys := make([]string, 0, len(counts))
	for platform, count := range counts {
		key := "platform_" + platform
		fields[key] = strconv.Itoa(count)
		wantPlatformKeys = append(wantPlatformKeys, key)
	}
	sort.Strings(wantPlatformKeys)

	sumAssertFields(t, "global summary line", line, fields)

	// Only the platforms that occur are grouped, and they come out in ascending
	// order so two starts of the same configuration log the same line.
	if got := sumPlatformKeys(line); !sumEqualStrings(got, wantPlatformKeys) {
		t.Errorf("global summary line carries platform fields %v, want exactly %v in that order:\n%s",
			got, wantPlatformKeys, line)
	}

	// greet_source=app=<App_ID> must stay INSIDE the greet_source value: a bare
	// `app=` field on the global line would make `grep 'app=<id>'` return a line
	// that is not about that App (requirements 14.1, 14.7).
	if n := len(testutil.ParseLogFieldsMulti(line)["app"]); n != 0 {
		t.Errorf("global summary line parses %d `app` field(s), want 0 — the App_ID belongs to the greet_source value:\n%s",
			n, line)
	}
}

// sumAssertFields checks every expected key of one line by VALUE EQUALITY. Keys
// are walked in sorted order so a line with several wrong fields reports them in
// a stable order.
func sumAssertFields(t *testing.T, what, line string, want map[string]string) {
	t.Helper()

	fields := testutil.ParseLogFields(line)
	keys := make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		got, ok := fields[key]
		if !ok {
			t.Errorf("%s: field %q is missing; the line must carry every summary key:\n%s", what, key, line)
			continue
		}
		if got != want[key] {
			t.Errorf("%s: field %s=%q, want %q:\n%s", what, key, got, want[key], line)
		}
	}
}

// sumAssertNoField fails when key parses out of line at all — the assertion
// requirement 14.9 needs, where an empty placeholder is as wrong as a value.
func sumAssertNoField(t *testing.T, what, line, key string) {
	t.Helper()
	if got, ok := testutil.ParseLogFields(line)[key]; ok {
		t.Errorf("%s: field %s=%q is present, want the key omitted entirely:\n%s", what, key, got, line)
	}
}

// sumPlatformKeys returns the `platform_<value>` field KEYS of line in the order
// they appear. It exists because ParseLogFields returns a map, which cannot
// express ordering: validity of a token as a field is still decided by the
// parser, and only the traversal order is recovered here.
func sumPlatformKeys(line string) []string {
	parsed := testutil.ParseLogFields(line)
	var keys []string
	for _, token := range strings.Fields(line) {
		key, _, ok := strings.Cut(token, "=")
		if !ok {
			continue
		}
		if _, isField := parsed[key]; !isField {
			continue
		}
		if strings.HasPrefix(key, "platform_") {
			keys = append(keys, key)
		}
	}
	return keys
}

// sumEqualStrings compares two key sequences element by element.
func sumEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sumListenAddr returns the net.Addr to hand logGlobalSummary and the smtp=
// value the line must then carry. With bindListener set it binds a real
// ephemeral TCP listener — the way startup passes smtpSrv.Addr() after a
// successful bind — and requires the resulting address to differ from the
// configured one, so the case genuinely proves the bound port wins.
func sumListenAddr(t *testing.T, fx sumFixture) (net.Addr, string) {
	t.Helper()

	if !fx.bindListener {
		return nil, fx.wantSMTP
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bind ephemeral listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	addr := listener.Addr()
	configured := net.JoinHostPort(fx.mailinHost, strconv.Itoa(fx.mailinPort))
	if addr.String() == configured {
		t.Fatalf("the ephemeral listener happened to bind the configured address %s; "+
			"this case cannot distinguish the bound port from the configured one", configured)
	}
	return addr, addr.String()
}

// sumLoadConfig writes fx as a config.json in a temp dir (which doubles as
// data_dir, so nothing is left behind) and loads it through the real pipeline,
// so normalization, the requirement 1.6 default_mail_domain fallback and the
// requirement 1.4/1.10 greeting-host decision are all the production ones.
//
// The JSON is built with encoding/json rather than string concatenation because
// the fixtures carry mixed-case domains and credential values that must reach
// the file verbatim.
func sumLoadConfig(t *testing.T, fx sumFixture) *config.Config {
	t.Helper()

	dir := t.TempDir()
	raw := map[string]any{
		"default_lang": config.LangEN,
		"data_dir":     filepath.ToSlash(dir),
	}
	if fx.globalMailDomain != "" {
		raw["mail_domain"] = fx.globalMailDomain
	}
	if fx.mailinHost != "" || fx.mailinPort != 0 {
		raw["mailin"] = map[string]any{"host": fx.mailinHost, "port": fx.mailinPort}
	}

	entries := make([]map[string]any, 0, len(fx.apps))
	for _, app := range fx.apps {
		entry := map[string]any{
			"id":                 app.id,
			"platform":           app.platform,
			"mail_domain":        app.rawMailDomain,
			"app_id":             app.larkAppID,
			"app_secret":         app.creds.appSecret,
			"verification_token": app.creds.verificationToken,
			"encrypt_key":        app.creds.encryptKey,
		}
		// Each optional key is omitted rather than written empty, so the loaded
		// snapshot is reached the same way an operator's file would reach it.
		if app.name != "" {
			entry["name"] = app.name
		}
		if app.rawDefaultMailDomain != "" {
			entry["default_mail_domain"] = app.rawDefaultMailDomain
		}
		if app.adminOpenID != "" {
			entry["admin_open_id"] = app.adminOpenID
		}
		if app.upload {
			// Requirement 2.5: the pair is all or nothing.
			entry["upload_url"] = "https://upload-" + app.id + ".example.net"
			entry["upload_token"] = app.creds.uploadToken
		}
		entries = append(entries, entry)
	}
	raw["apps"] = entries

	body, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}
