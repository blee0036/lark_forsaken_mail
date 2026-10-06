package db

import (
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Property 2: Preservation — the legal cross-App reads keep passing the
// source-level guard (multi-app-support-remediation)
// ---------------------------------------------------------------------------
//
// Task 8.1 tightens requirement 4.8's judgement from "app_id appears anywhere in
// the statement" to "app_id appears in a WHERE condition column or an INSERT
// written column", and widens the scan root from this package to the whole
// module. Requirement 3.27 says the cross-App full reads requirements 4.9 / 5.10 /
// 10.8 AUTHORIZE must keep passing that judgement afterwards — the review report
// is explicit that they are not implementation defects.
//
// Every row below was OBSERVED on the unfixed workspace: each statement is
// recovered by sqlsrcCollect at the recorded file and line, is in scope, and is
// accepted today. The assertion is deliberately written against the DECISION the
// scan makes (exempted OR carries the App dimension) rather than against the
// predicate alone, so it stays true when task 8.1 moves these statements from
// "accepted by the predicate" to "accepted by an explicit exemption" — which is
// exactly the move requirement 3.27 prescribes.
//
// Every identifier added here is prefixed `pres`.
//
// Requirements: 3.27

// presCrossAppRead is one statement that reads across App_IDs by specification.
type presCrossAppRead struct {
	name string // the production function that issues it
	// fileSuffix matches the scanned path. It is a SUFFIX, not an equality, so
	// the assertion survives task 8.1 switching the scan to repository-relative
	// paths.
	fileSuffix string
	line       int
	text       string // the normalized statement text sqlsrcCollect recovers
	why        string // the acceptance criterion that authorizes the whole-database read
}

// presCrossAppReads are the legal whole-database reads.
//
// The first three are the ones the remediation plan names. The fourth —
// SelectByDomain — was found while observing this scan: its app_id is likewise
// PROJECTION-ONLY, so the tightened predicate will report it too. It is recorded
// here because preserving three of the four would still leave the suite red, and
// because a read keyed by the globally unique `domain` column legitimately
// returns the owning (app_id, lark_id) rather than filtering on it.
var presCrossAppReads = []presCrossAppRead{
	{
		name:       "SelectAllDomainUser",
		fileSuffix: "domain.go",
		line:       247,
		text:       "SELECT domain, app_id, lark_id FROM domain_user ORDER BY domain",
		why:        "requirement 4.9: the routing map is loaded whole; the App dimension is a RESULT column, not a filter",
	},
	{
		name:       "AppIDsInUse",
		fileSuffix: "db.go",
		line:       141,
		// The statement is assembled with strings.Builder, so the AST walk can
		// only recover this fragment of the per-table UNION.
		text: "SELECT app_id FROM",
		why:  "requirement 5.10: Orphan_App_ID detection needs the union of every app_id in the database",
	},
	{
		name:       "broadcastCountLeftovers",
		fileSuffix: "broadcast.go",
		line:       304,
		text:       "SELECT app_id, COUNT(*) FROM broadcast_job WHERE status IN (?, ?) GROUP BY app_id",
		why:        "requirement 10.8: startup recovery scans every App_ID, Orphans included; app_id is the grouping dimension",
	},
	{
		name:       "SelectByDomain",
		fileSuffix: "domain.go",
		line:       115,
		text:       "SELECT app_id, lark_id FROM domain_user WHERE domain = ?",
		why:        "the inbound routing lookup: `domain` is globally unique, so the read is keyed by it and RETURNS the owner",
	},
}

// presCarriesOrExempt is the decision the requirement 4.8 scan actually makes for
// one in-scope statement: an explicitly exempted statement passes, otherwise the
// judgement function decides.
//
// It composes the two real artifacts (sqlsrcExempt and sqlsrcCarriesAppID) instead
// of restating either, so it cannot drift away from what the scan does.
func presCarriesOrExempt(stmt string) bool {
	if _, ok := sqlsrcExempt[stmt]; ok {
		return true
	}
	return sqlsrcCarriesAppID(stmt)
}

// TestPresLegalCrossAppReadsKeepPassingTheGuard pins requirement 3.27: each legal
// whole-database read is still recovered by the scan, still in scope, and still
// accepted.
//
// "Still recovered" matters as much as "still accepted": a statement the scanner
// stops finding would pass this test vacuously, which is why the lookup is by
// statement text AND location and a miss is a hard failure.
func TestPresLegalCrossAppReadsKeepPassingTheGuard(t *testing.T) {
	stmts := sqlsrcCollect(t)

	for _, want := range presCrossAppReads {
		t.Run(want.name, func(t *testing.T) {
			var found *sqlsrcStmt
			for i := range stmts {
				s := stmts[i]
				if s.text == want.text && strings.HasSuffix(s.file, want.fileSuffix) {
					found = &stmts[i]
					break
				}
			}
			if found == nil {
				t.Fatalf("the scan no longer recovers %s's statement %q from a file ending in %q;"+
					" without it every assertion below would pass for the wrong reason",
					want.name, want.text, want.fileSuffix)
			}
			if found.line != want.line {
				t.Logf("note: %s moved from line %d to %d (location only, text unchanged)",
					want.name, want.line, found.line)
			}
			if !sqlsrcInScope(found.text) {
				t.Fatalf("%s: %s is no longer in scope for requirement 4.8; it would be skipped"+
					" rather than judged", found, found.text)
			}
			if !presCarriesOrExempt(found.text) {
				t.Errorf("%s: the requirement 4.8 scan now REJECTS %s, which %s authorizes as a"+
					" whole-database read (requirement 3.27). Add it to sqlsrcExempt with that"+
					" reason — do not weaken the judgement to let it through.",
					found, found.text, want.why)
			}
		})
	}
}
