package lark

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	larksdk "github.com/larksuite/oapi-sdk-go/v3"
)

// These tests exercise LarkSender against a fake *http.Client injected via
// lark.WithHttpClient, so no real network calls are made. They cover the request
// shape asserted by requirement 15.4 (receive_id_type=open_id, msg_type, text /
// card content, file file_type / file_name) and that a non-zero business code
// becomes an error. The comprehensive network-layer suite is task 18.9; this is
// the basic coverage the sender task can own.

// jsonResp builds a 200 application/json response with the given body. The SDK
// only pre-decodes the business CodeError when the content type is JSON, so the
// header must be set.
func jsonResp(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// fakeRT is an http.RoundTripper that reads each request body, transparently
// answers the tenant-access-token fetch (so the SDK can authenticate without a
// real network call), and delegates every other request to handler.
type fakeRT struct {
	handler func(req *http.Request, body []byte) *http.Response
}

func (f *fakeRT) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		body = b
	}
	if strings.HasSuffix(req.URL.Path, "/tenant_access_token/internal") {
		return jsonResp(`{"code":0,"msg":"ok","tenant_access_token":"t-test-token","expire":7200}`), nil
	}
	return f.handler(req, body), nil
}

// newFakeSender builds a LarkSender whose client routes all HTTP through handler.
func newFakeSender(handler func(req *http.Request, body []byte) *http.Response) *LarkSender {
	client := larksdk.NewClient(
		"test-app-id", "test-app-secret",
		larksdk.WithHttpClient(&http.Client{Transport: &fakeRT{handler: handler}}),
		larksdk.WithOpenBaseUrl(larksdk.FeishuBaseUrl),
	)
	return NewLarkSender(client)
}

// messageBody is the JSON shape of the im.v1 message create request body.
type messageBody struct {
	ReceiveID string `json:"receive_id"`
	MsgType   string `json:"msg_type"`
	Content   string `json:"content"`
}

func TestSendText_RequestShape(t *testing.T) {
	var got messageBody
	var gotReceiveIDType string
	var messageCalls int

	s := newFakeSender(func(req *http.Request, body []byte) *http.Response {
		if !strings.HasSuffix(req.URL.Path, "/im/v1/messages") {
			t.Errorf("unexpected path %q", req.URL.Path)
			return jsonResp(`{"code":0}`)
		}
		messageCalls++
		gotReceiveIDType = req.URL.Query().Get("receive_id_type")
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("unmarshal request body: %v", err)
		}
		return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_1"}}`)
	})

	// Text containing a quote and newline verifies JSON escaping (built via
	// json.Marshal, not string concatenation).
	const text = "hello \"world\"\nsecond line"
	if err := s.SendText(context.Background(), "ou_target", text); err != nil {
		t.Fatalf("SendText: %v", err)
	}

	if messageCalls != 1 {
		t.Fatalf("message calls = %d, want 1", messageCalls)
	}
	if gotReceiveIDType != "open_id" {
		t.Errorf("receive_id_type = %q, want open_id", gotReceiveIDType)
	}
	if got.ReceiveID != "ou_target" {
		t.Errorf("receive_id = %q, want ou_target", got.ReceiveID)
	}
	if got.MsgType != "text" {
		t.Errorf("msg_type = %q, want text", got.MsgType)
	}
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(got.Content), &content); err != nil {
		t.Fatalf("content is not valid JSON %q: %v", got.Content, err)
	}
	if content.Text != text {
		t.Errorf("content.text = %q, want %q", content.Text, text)
	}
}

func TestSendCard_PassthroughContent(t *testing.T) {
	var got messageBody
	var gotReceiveIDType string

	s := newFakeSender(func(req *http.Request, body []byte) *http.Response {
		gotReceiveIDType = req.URL.Query().Get("receive_id_type")
		_ = json.Unmarshal(body, &got)
		return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_2"}}`)
	})

	const card = `{"schema":"2.0","body":{"elements":[]}}`
	if err := s.SendCard(context.Background(), "ou_target", card); err != nil {
		t.Fatalf("SendCard: %v", err)
	}

	// A card is addressed to a user by open_id, same as text (requirement 15.4).
	if gotReceiveIDType != "open_id" {
		t.Errorf("receive_id_type = %q, want open_id", gotReceiveIDType)
	}
	if got.ReceiveID != "ou_target" {
		t.Errorf("receive_id = %q, want ou_target", got.ReceiveID)
	}
	if got.MsgType != "interactive" {
		t.Errorf("msg_type = %q, want interactive", got.MsgType)
	}
	// The card JSON must be passed through verbatim as the message content.
	if got.Content != card {
		t.Errorf("content = %q, want verbatim card %q", got.Content, card)
	}
}

func TestSendText_NonZeroBusinessCodeIsError(t *testing.T) {
	s := newFakeSender(func(req *http.Request, body []byte) *http.Response {
		// A generic non-zero business code (not a token-invalid code, which would
		// trigger an SDK retry).
		return jsonResp(`{"code":99999,"msg":"invalid request"}`)
	})

	err := s.SendText(context.Background(), "ou_target", "hi")
	if err == nil {
		t.Fatal("SendText: expected error for non-zero business code, got nil")
	}
	if !strings.Contains(err.Error(), "99999") || !strings.Contains(err.Error(), "invalid request") {
		t.Errorf("error should include code and msg, got: %v", err)
	}
}

func TestSendFile_UploadThenFileMessage(t *testing.T) {
	var fileType, fileName string
	var uploadedContent []byte
	var msgBody messageBody
	var gotReceiveIDType string
	var fileCalls, messageCalls int

	s := newFakeSender(func(req *http.Request, body []byte) *http.Response {
		switch {
		case strings.HasSuffix(req.URL.Path, "/im/v1/files"):
			fileCalls++
			ft, fn, content := parseFileUpload(t, req, body)
			fileType, fileName, uploadedContent = ft, fn, content
			return jsonResp(`{"code":0,"msg":"ok","data":{"file_key":"file_v2_key"}}`)
		case strings.HasSuffix(req.URL.Path, "/im/v1/messages"):
			messageCalls++
			gotReceiveIDType = req.URL.Query().Get("receive_id_type")
			if err := json.Unmarshal(body, &msgBody); err != nil {
				t.Errorf("unmarshal message body: %v", err)
			}
			return jsonResp(`{"code":0,"msg":"ok","data":{"message_id":"om_3"}}`)
		default:
			t.Errorf("unexpected path %q", req.URL.Path)
			return jsonResp(`{"code":0}`)
		}
	})

	const name = "report.pdf"
	raw := []byte("%PDF-1.4 fake bytes")
	if err := s.SendFile(context.Background(), "ou_target", name, raw); err != nil {
		t.Fatalf("SendFile: %v", err)
	}

	if fileCalls != 1 {
		t.Errorf("file upload calls = %d, want 1", fileCalls)
	}
	if messageCalls != 1 {
		t.Errorf("message calls = %d, want 1", messageCalls)
	}
	if fileType != "stream" {
		t.Errorf("file_type = %q, want stream", fileType)
	}
	if fileName != name {
		t.Errorf("file_name = %q, want %q", fileName, name)
	}
	if !bytes.Equal(uploadedContent, raw) {
		t.Errorf("uploaded content = %q, want %q", uploadedContent, raw)
	}
	// The file message is addressed to the same user by open_id (requirement 15.4).
	if gotReceiveIDType != "open_id" {
		t.Errorf("file message receive_id_type = %q, want open_id", gotReceiveIDType)
	}
	if msgBody.ReceiveID != "ou_target" {
		t.Errorf("file message receive_id = %q, want ou_target", msgBody.ReceiveID)
	}
	if msgBody.MsgType != "file" {
		t.Errorf("msg_type = %q, want file", msgBody.MsgType)
	}
	var content struct {
		FileKey string `json:"file_key"`
	}
	if err := json.Unmarshal([]byte(msgBody.Content), &content); err != nil {
		t.Fatalf("file message content not valid JSON %q: %v", msgBody.Content, err)
	}
	if content.FileKey != "file_v2_key" {
		t.Errorf("file message file_key = %q, want file_v2_key", content.FileKey)
	}
}

func TestSendFile_UploadFailureNoMessageSent(t *testing.T) {
	var fileCalls, messageCalls int

	s := newFakeSender(func(req *http.Request, body []byte) *http.Response {
		switch {
		case strings.HasSuffix(req.URL.Path, "/im/v1/files"):
			fileCalls++
			return jsonResp(`{"code":99999,"msg":"upload rejected"}`)
		case strings.HasSuffix(req.URL.Path, "/im/v1/messages"):
			messageCalls++
			return jsonResp(`{"code":0}`)
		default:
			return jsonResp(`{"code":0}`)
		}
	})

	err := s.SendFile(context.Background(), "ou_target", "report.pdf", []byte("data"))
	if err == nil {
		t.Fatal("SendFile: expected error when upload fails, got nil")
	}
	if fileCalls != 1 {
		t.Errorf("file upload calls = %d, want 1", fileCalls)
	}
	// When the upload fails, no file message must be sent.
	if messageCalls != 0 {
		t.Errorf("message calls = %d, want 0 (no message after failed upload)", messageCalls)
	}
}

// parseFileUpload parses the multipart/form-data upload request and returns the
// file_type field, the uploaded file's name, and its raw bytes.
func parseFileUpload(t *testing.T, req *http.Request, body []byte) (fileType, fileName string, content []byte) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("parse content-type: %v", err)
	}
	if !strings.HasPrefix(mediaType, "multipart/") {
		t.Fatalf("file upload content-type = %q, want multipart/*", mediaType)
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read multipart part: %v", err)
		}
		data, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("read part body: %v", err)
		}
		// The authoritative file name is the "file_name" form field. The SDK
		// writes the raw bytes under the "file" part with a placeholder
		// multipart filename ("unknown-file", since a *bytes.Reader has no
		// Name()), so we deliberately do NOT read the name from part.FileName().
		switch part.FormName() {
		case "file_type":
			fileType = string(data)
		case "file_name":
			fileName = string(data)
		case "file":
			content = data
		}
		_ = part.Close()
	}
	return fileType, fileName, content
}

// TestAppClientsApplyTimeouts drives the two clients newAppClients builds
// against a real HTTP server: a stalled message send must fail once the API
// timeout passes (the SDK's default client has none), while an upload slower
// than that API timeout must still succeed on the file client.
func TestAppClientsApplyTimeouts(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal"):
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-timeout-token","expire":7200}`)
		case strings.HasSuffix(r.URL.Path, "/im/v1/messages"):
			select { // stall until the client gives up (or the test ends)
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"message_id":"om_1"}}`)
		case strings.HasSuffix(r.URL.Path, "/im/v1/files"):
			time.Sleep(300 * time.Millisecond) // slower than the API timeout below
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"file_key":"file_ok"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer close(release)

	api, file := newAppClients("cli_timeout_test", "secret", srv.URL, 100*time.Millisecond, 5*time.Second)
	s := NewLarkSenderWithFileClient(api, file)

	start := time.Now()
	if err := s.SendText(context.Background(), "ou_x", "hi"); err == nil {
		t.Fatal("SendText against a stalled server returned nil, want a timeout error")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("SendText gave up after %v, want about the 100ms API timeout", took)
	}

	key, err := s.uploadFile(context.Background(), "a.txt", []byte("x"))
	if err != nil {
		t.Fatalf("uploadFile slower than the API timeout failed: %v, want it to use the file client's longer timeout", err)
	}
	if key != "file_ok" {
		t.Errorf("file_key = %q, want file_ok", key)
	}
}

// TestNewLarkSenderUsesOneClientForFiles keeps NewLarkSender's contract: with
// a single client, file uploads go through that same client.
func TestNewLarkSenderUsesOneClientForFiles(t *testing.T) {
	client := larksdk.NewClient("cli_one", "secret")
	s := NewLarkSender(client)
	if s.fileClient != client {
		t.Fatal("NewLarkSender: fileClient is not the given client")
	}
}
