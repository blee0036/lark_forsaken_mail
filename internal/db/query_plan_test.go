package db

import (
	"context"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// This file is the query plan assertion of requirement 4.2: listing all domains
// of one user of one App - an equality condition on both app_id and lark_id -
// must be served by domain_user_app_lark_idx and must not scan domain_user.
//
// The statement under test is NOT re-typed here. A hand-written lookalike would
// keep passing after somebody rewrites SelectUserDomains into a form the index
// can no longer serve (an OR, a function around app_id, a LIKE), which is
// exactly the regression this assertion exists to catch. Instead the SQL text is
// lifted out of domain.go's source with go/parser (qplanProductionSQL) and then
// cross-checked against the method itself: the extracted statement is executed
// directly and must return exactly what SelectUserDomains returns for the same
// User_Key. Only then is EXPLAIN QUERY PLAN run on it.
//
// Every package-level identifier added by this file is prefixed with qplan.

// qplanSourceFile and qplanMethod name the production code the statement is
// lifted from. domain.go sits next to this test file, and `go test` runs with the
// package directory as its working directory, so the plain file name resolves.
const (
	qplanSourceFile = "domain.go"
	qplanMethod     = "SelectUserDomains"
	qplanCall       = "QueryContext"
	qplanWantIndex  = "domain_user_app_lark_idx"
)

// qplanProductionSQL returns the SQL string literal that method passes to call in
// qplanSourceFile. It fails the test unless exactly one such literal exists, so
// the test can never silently end up asserting the plan of some other statement
// (or of an empty string) after the method is refactored.
func qplanProductionSQL(t *testing.T, file, method, call string) string {
	t.Helper()

	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}

	var found []string
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != method || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := ce.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != call || len(ce.Args) < 2 {
				return true
			}
			lit, ok := ce.Args[1].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				// The query is no longer a literal at the call site, so this test
				// cannot know what statement runs in production.
				t.Fatalf("%s.%s: the argument of %s is not a string literal, "+
					"so the statement under test cannot be lifted from the source",
					file, method, call)
				return false
			}
			text, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("%s.%s: unquote the %s argument: %v", file, method, call, err)
				return false
			}
			found = append(found, text)
			return true
		})
	}

	if len(found) != 1 {
		t.Fatalf("found %d %s string literal(s) in %s.%s, want exactly 1",
			len(found), call, file, method)
	}
	return found[0]
}

// qplanDetails runs EXPLAIN QUERY PLAN on stmt with args bound and returns the
// detail column of every plan row, in plan order.
func qplanDetails(t *testing.T, d *DB, stmt string, args ...any) []string {
	t.Helper()

	rows, err := d.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+stmt, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notUsed sql.NullInt64
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan plan row: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate plan rows: %v", err)
	}
	if len(details) == 0 {
		t.Fatalf("EXPLAIN QUERY PLAN returned no rows for %q", stmt)
	}
	return details
}

// TestQPlanUserDomainsUsesAppLarkIndex is the requirement 4.2 assertion. It seeds
// two Apps sharing one open_id plus a second user under appA, so the statement
// has more than one candidate row set to discriminate, checks that the statement
// lifted from domain.go really is the one SelectUserDomains runs, and then
// asserts the plan: domain_user_app_lark_idx is used and domain_user is not
// scanned.
func TestQPlanUserDomainsUsesAppLarkIndex(t *testing.T) {
	d := newTestDB(t)
	ctx := context.Background()

	const shared = "ou_qplan_shared"
	seed := []struct{ domain, appID, larkID string }{
		{"a.example.com", appA, shared},
		{"b.example.com", appA, shared},
		{"c.example.com", appA, "ou_qplan_other"},
		{"d.example.com", appB, shared},
	}
	for _, s := range seed {
		if err := d.InsertDomain(ctx, s.domain, s.appID, s.larkID); err != nil {
			t.Fatalf("InsertDomain(%q, %q, %q): %v", s.domain, s.appID, s.larkID, err)
		}
	}
	if n := countRows(t, d, "domain_user"); n != len(seed) {
		t.Fatalf("domain_user has %d row(s), want %d", n, len(seed))
	}

	stmt := qplanProductionSQL(t, qplanSourceFile, qplanMethod, qplanCall)

	// The lifted statement must behave exactly like the method: same rows, same
	// order, for the same User_Key. This is what makes the plan assertion below
	// a statement about production behaviour rather than about a test fixture.
	want, err := d.SelectUserDomains(ctx, appA, shared)
	if err != nil {
		t.Fatalf("SelectUserDomains: %v", err)
	}
	if len(want) != 2 || want[0] != "a.example.com" || want[1] != "b.example.com" {
		t.Fatalf("SelectUserDomains(%q, %q) = %v, want [a.example.com b.example.com]", appA, shared, want)
	}

	rows, err := d.db.QueryContext(ctx, stmt, appA, shared)
	if err != nil {
		t.Fatalf("run the statement lifted from %s: %v", qplanSourceFile, err)
	}
	var got []string
	for rows.Next() {
		var domain string
		if err := rows.Scan(&domain); err != nil {
			rows.Close()
			t.Fatalf("scan lifted statement row: %v", err)
		}
		got = append(got, domain)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate lifted statement rows: %v", err)
	}
	rows.Close()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the statement lifted from %s.%s returned %v, but the method returned %v; "+
			"the plan assertion below would not be about the production query",
			qplanSourceFile, qplanMethod, got, want)
	}

	details := qplanDetails(t, d, stmt, appA, shared)
	plan := strings.Join(details, "\n")

	if !strings.Contains(plan, qplanWantIndex) {
		t.Errorf("query plan of %s.%s does not use %s (requirement 4.2).\nstatement:\n%s\nplan:\n%s",
			qplanSourceFile, qplanMethod, qplanWantIndex, stmt, plan)
	}

	// A full scan of domain_user is the exact outcome requirement 4.2 forbids:
	// it would make listing one user's domains cost proportional to the whole
	// database, every other App included. Both the current ("SCAN domain_user")
	// and the pre-3.36 ("SCAN TABLE domain_user") spellings are rejected.
	for _, forbidden := range []string{"SCAN domain_user", "SCAN TABLE domain_user"} {
		if strings.Contains(plan, forbidden) {
			t.Errorf("query plan of %s.%s contains %q, want no full scan of domain_user "+
				"(requirement 4.2).\nstatement:\n%s\nplan:\n%s",
				qplanSourceFile, qplanMethod, forbidden, stmt, plan)
		}
	}
}
