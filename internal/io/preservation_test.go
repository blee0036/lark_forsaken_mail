package io

import (
	"context"
	"errors"
	"testing"

	"lark-forsaken-mail/internal/db"
)

// ---------------------------------------------------------------------------
// Property 2: Preservation — the invalid-App_ID rejection set
// (multi-app-support-remediation)
// ---------------------------------------------------------------------------
//
// Task 8.2 grows isoInvalidCalls' db-layer list from 19 operations to 22, so that
// the three requireAppID early returns of MarkBroadcastRunning /
// MarkBroadcastFailed / FinishBroadcast are actually executed. Requirement 3.32
// says the ORIGINAL 19 must keep passing one by one after that growth.
//
// The 19 names below were OBSERVED on the unfixed workspace by calling
// isoInvalidCalls and reading back the names it reports. The assertion is written
// as "every pinned name is still present and still rejected", never as an equality
// on the length, so the three additions task 8.2 makes cannot break it while a
// silent REMOVAL still does.
//
// Every identifier added here is prefixed `pres`.
//
// Requirements: 3.32

// presInvalidAppID is the invalid App_ID every call below is made with. It is
// deterministic rather than generated: this is a preservation pin, and the
// generated dimension already belongs to the property test in isolation_test.go.
// It breaks requirement 2.1 in two independent ways (an uppercase letter and a
// dot), so no single relaxation of the shape check could make it valid.
const presInvalidAppID = "Bad.App_ID"

// presIsoDbCalls are the 19 db-layer user-scoped operations isoInvalidCalls
// covered on the unfixed workspace. Requirement 4.11 is a statement about the
// data layer's own gate, which is why the db names — not the io pass-throughs —
// are the set requirement 3.32 freezes.
var presIsoDbCalls = []string{
	"db.InsertDomain",
	"db.SetUserLang",
	"db.InsertBlockSender",
	"db.InsertBlockDomain",
	"db.InsertBlockReceiver",
	"db.DeleteDomainOwned",
	"db.SelectUserDomains",
	"db.CountDomainsByApp",
	"db.SelectAllUniqueLarkIDs",
	"db.BindDefaultDomainTx",
	"db.DeleteBlockSenderOwned",
	"db.DeleteBlockDomainOwned",
	"db.DeleteBlockReceiverOwned",
	"db.SelectUserBlockSender",
	"db.SelectUserBlockDomain",
	"db.SelectUserBlockReceiver",
	"db.GetUserLang",
	"db.CreateBroadcastJob",
	"db.GetBroadcast",
}

// TestPresInvalidAppIDRejectionSetIsUnchanged pins requirement 3.32.
//
// Three things are asserted, in this order, because each protects the next from
// passing vacuously:
//
//	① the pinned list still holds the 19 names requirement 3.32 counts;
//	② every one of those names is still among the calls isoInvalidCalls performs;
//	③ every call isoInvalidCalls performs — the 19 and the io pass-throughs
//	   alongside them — still fails with db.ErrInvalidAppID.
//
// The fixture is seeded exactly as the property test seeds it, so the invalid
// calls target rows that really exist under valid App_IDs: a gate that ran its SQL
// anyway would find something to touch.
func TestPresInvalidAppIDRejectionSetIsUnchanged(t *testing.T) {
	if len(presIsoDbCalls) != 19 {
		t.Fatalf("the pinned list holds %d db-layer call(s), want the 19 of requirement 3.32",
			len(presIsoDbCalls))
	}
	ctx := context.Background()
	const openID = "ou_pres_invalid_appid"

	fx := isoNewFixture(t, "pres-app-a", "pres-app-b")
	defer fx.close()

	isoSeedOwner(ctx, t, fx.d, "pres-app-a", openID, isoOwnDomainA, isoDefaultParentA, "zh", db.LangSourceAuto)
	isoSeedOwner(ctx, t, fx.d, "pres-app-b", openID, isoOwnDomainB, isoDefaultParentB, "en", db.LangSourceManual)
	if err := fx.d.InsertDomain(ctx, isoSharedDomain, "pres-app-b", openID); err != nil {
		t.Fatalf("seed shared domain: %v", err)
	}
	isoSeedBroadcastJobs(ctx, t, fx.d, "pres-app-a", "pres-app-b")
	if err := fx.o.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	calls := isoInvalidCalls(ctx, fx, presInvalidAppID, openID)
	seen := make(map[string]bool, len(calls))
	for _, call := range calls {
		seen[call.name] = true
		// ③ requirement 4.11: every user-scoped operation rejects the App_ID
		// itself, and the rejection is the SAME error everywhere so a caller can
		// branch on it.
		if !errors.Is(call.err, db.ErrInvalidAppID) {
			t.Errorf("%s with App_ID %q returned %v, want db.ErrInvalidAppID",
				call.name, presInvalidAppID, call.err)
		}
	}

	// ② none of the 19 may quietly leave the list.
	for _, name := range presIsoDbCalls {
		if !seen[name] {
			t.Errorf("isoInvalidCalls no longer exercises %s: the operation lost its"+
				" invalid-App_ID assertion (requirement 3.32)", name)
		}
	}
}
