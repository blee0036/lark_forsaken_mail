package lark

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// Wire-level network tests for LarkSender (task 18.9, requirement 15.4). These
// exercise LarkSender through the same fake *http.Client transport as
// sender_test.go (see newFakeSender / jsonResp / parseFileUpload there) and add
// the request-shape assertions not already covered by that file:
//
//   - receive_id_type=open_id + receive_id on card and file-message requests are
//     asserted in TestSendCard_PassthroughContent / TestSendFile_UploadThenFileMessage
//     (sender_test.go); msg_type (text/interactive/file), the text/card content
//     JSON and the file file_type/file_name/file_key are asserted there too.
//   - This file adds the missing non-zero business code error paths for SendCard
//     and for the second step of the two-step SendFile flow.
//
// No real network calls are made; the fake transport also answers the SDK's
// tenant-access-token fetch so Create requests authenticate.

// TestSendCard_NonZeroBusinessCodeIsError locks the contract that a card send
// surfaces a non-zero business code (HTTP 200 with code!=0) as an error. The io
// mail pipeline relies on this: when SendCard returns an error it degrades to a
// plain-text send (requirement 4.9). Only SendText's non-zero path is covered
// elsewhere; the success/content path is TestSendCard_PassthroughContent.
func TestSendCard_NonZeroBusinessCodeIsError(t *testing.T) {
	s := newFakeSender(func(req *http.Request, body []byte) *http.Response {
		// A generic non-zero business code (not a token-invalid code, which would
		// trigger an SDK token refresh / retry).
		return jsonResp(`{"code":99999,"msg":"invalid card"}`)
	})

	err := s.SendCard(context.Background(), "ou_target", `{"schema":"2.0","body":{"elements":[]}}`)
	if err == nil {
		t.Fatal("SendCard: expected error for non-zero business code, got nil")
	}
	if !strings.Contains(err.Error(), "99999") || !strings.Contains(err.Error(), "invalid card") {
		t.Errorf("error should include code and msg, got: %v", err)
	}
}

// TestSendFile_MessageStepNonZeroBusinessCodeIsError covers the second half of
// the two-step file flow: the upload succeeds and returns a file_key, but the
// follow-up file message create responds with a non-zero business code. SendFile
// must surface that as an error (requirement 15.4). The upload-failure half is
// covered by TestSendFile_UploadFailureNoMessageSent.
func TestSendFile_MessageStepNonZeroBusinessCodeIsError(t *testing.T) {
	var fileCalls, messageCalls int

	s := newFakeSender(func(req *http.Request, body []byte) *http.Response {
		switch {
		case strings.HasSuffix(req.URL.Path, "/im/v1/files"):
			fileCalls++
			// Upload succeeds and yields a file_key.
			return jsonResp(`{"code":0,"msg":"ok","data":{"file_key":"file_v2_key"}}`)
		case strings.HasSuffix(req.URL.Path, "/im/v1/messages"):
			messageCalls++
			// The message that references the uploaded file_key is rejected.
			return jsonResp(`{"code":99999,"msg":"message rejected"}`)
		default:
			t.Errorf("unexpected path %q", req.URL.Path)
			return jsonResp(`{"code":0}`)
		}
	})

	err := s.SendFile(context.Background(), "ou_target", "report.pdf", []byte("data"))
	if err == nil {
		t.Fatal("SendFile: expected error when the file message step returns a non-zero code, got nil")
	}
	if !strings.Contains(err.Error(), "99999") || !strings.Contains(err.Error(), "message rejected") {
		t.Errorf("error should include code and msg from the message step, got: %v", err)
	}
	// The upload must have run once, and the failing message step must have been
	// attempted exactly once (a generic business code is not retried).
	if fileCalls != 1 {
		t.Errorf("file upload calls = %d, want 1", fileCalls)
	}
	if messageCalls != 1 {
		t.Errorf("message calls = %d, want 1", messageCalls)
	}
}

// --- per-App Sender wiring (requirements 9.1, 9.5, 10.5, 11.2) --------------

// TestSender_PerAppInstanceIsRegisteredUnderItsOwnAppID is the App-dimension wire
// assertion for the outbound path: each Bot exposes its OWN Sender, that exact
// instance is what the App_Registry hands out for that App_ID, and a send through
// one App's Sender is observable ONLY on that App's transport. Together those three
// facts are what make "one App's mail / broadcast can never leave through another
// App's credentials" checkable rather than merely intended.
//
// It also pins requirement 9.5's ordering consequence: the Sender exists and is
// registered before any WebSocket is started (no Start is called here at all).
func TestSender_PerAppInstanceIsRegisteredUnderItsOwnAppID(t *testing.T) {
	a, bb, recA, recB := newCommandBotPair(t)
	ctx := context.Background()

	// No component instance is shared between the two App_IDs (requirement 9.1).
	if a.sender == bb.sender {
		t.Fatal("the two Apps share one Sender; each App must have its own (req 9.1)")
	}
	if a.apiClient == bb.apiClient {
		t.Fatal("the two Apps share one HTTP API client (req 9.1)")
	}

	// The registry hands out THIS App's Sender for THIS App_ID, and nothing else.
	for _, bot := range []*Bot{a, bb} {
		rt, ok := bot.io.Registry().Get(bot.AppID())
		if !ok || rt == nil {
			t.Fatalf("no runtime registered for app %q (req 9.5)", bot.AppID())
		}
		if rt.Sender != bot.Sender() {
			t.Errorf("app %q registry Sender is not that Bot's own Sender (req 10.5)", bot.AppID())
		}
	}

	// A send through app-a's registered Sender is recorded only by app-a's
	// transport: app-b's is untouched.
	rtA, _ := a.io.Registry().Get(a.AppID())
	if err := rtA.Sender.SendText(ctx, "ou_target", "hello from app-a"); err != nil {
		t.Fatalf("send through app-a's Sender: %v", err)
	}
	if recA.count() != 1 {
		t.Fatalf("app-a recorded %d sends, want 1", recA.count())
	}
	if got := recA.last(t); got.ReceiveID != "ou_target" || got.MsgType != "text" {
		t.Errorf("app-a recorded (receive_id=%q, msg_type=%q), want (ou_target, text)", got.ReceiveID, got.MsgType)
	}
	if recB.count() != 0 {
		t.Errorf("app-b recorded %d sends, want 0: one App's send must not traverse another's transport", recB.count())
	}
}
