package upload

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"lark-forsaken-mail/internal/config"
)

const testToken = "secret-token"

// newTestUploader builds an Uploader for a single App targeting url with a fixed
// test token. The App snapshot carries only upload_url / upload_token because
// those are the only fields an Uploader may read (requirement 11.1).
func newTestUploader(url string, timeout time.Duration) *Uploader {
	return New(config.App{ID: "test-app", UploadURL: url, UploadToken: config.NewCredential(testToken)}, timeout)
}

// TestNew verifies the constructor wires the App's upload fields and the client
// timeout, trims a trailing slash from the configured URL, and copies the App
// snapshot so a later mutation of the caller's value cannot retarget an existing
// Uploader (requirement 11.2).
func TestNew(t *testing.T) {
	app := config.App{ID: "team-a", UploadURL: "https://example.com/", UploadToken: config.NewCredential("tok")}
	u := New(app, 3*time.Second)
	if u.uploadURL != "https://example.com" {
		t.Errorf("uploadURL = %q, want trailing slash trimmed", u.uploadURL)
	}
	if u.uploadToken != "tok" {
		t.Errorf("uploadToken = %q, want %q", u.uploadToken, "tok")
	}
	if u.client == nil || u.client.Timeout != 3*time.Second {
		t.Errorf("client timeout = %v, want 3s", u.client.Timeout)
	}

	app.UploadURL = "https://other.example.com"
	app.UploadToken = config.NewCredential("other-tok")
	if u.uploadURL != "https://example.com" || u.uploadToken != "tok" {
		t.Errorf("after mutating the caller's App: uploadURL/uploadToken = %q/%q, want https://example.com/tok",
			u.uploadURL, u.uploadToken)
	}
}

// TestUploadHTMLSuccess covers the happy path: a 200 + success response yields
// the uuid, and the request carried the Bearer header, POST method, /upload
// path, text/html content type, and the html body verbatim.
func TestUploadHTMLSuccess(t *testing.T) {
	var gotAuth, gotPath, gotMethod, gotCT, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotCT = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(uploadResponse{UUID: "abc-123", Success: true})
	}))
	defer srv.Close()

	uuid, err := newTestUploader(srv.URL, 5*time.Second).UploadHTML(context.Background(), "<html>hi</html>")
	if err != nil {
		t.Fatalf("UploadHTML: unexpected error %v", err)
	}
	if uuid != "abc-123" {
		t.Errorf("uuid = %q, want %q", uuid, "abc-123")
	}
	if gotAuth != "Bearer "+testToken {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer "+testToken)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/upload" {
		t.Errorf("path = %q, want /upload", gotPath)
	}
	if gotCT != "text/html" {
		t.Errorf("Content-Type = %q, want text/html", gotCT)
	}
	if gotBody != "<html>hi</html>" {
		t.Errorf("body = %q, want %q", gotBody, "<html>hi</html>")
	}
}

// appEndpoint is a recording stand-in for one App's upload endpoint. It captures
// every request's Authorization header and absolute URL so a test can prove one
// App's Uploader never reaches another App's endpoint nor carries another App's
// token.
type appEndpoint struct {
	srv  *httptest.Server
	uuid string

	mu    sync.Mutex
	auths []string
	urls  []string
}

// newAppEndpoint starts a server that answers every upload with uuid.
func newAppEndpoint(uuid string) *appEndpoint {
	e := &appEndpoint{uuid: uuid}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.auths = append(e.auths, r.Header.Get("Authorization"))
		e.urls = append(e.urls, "http://"+r.Host+r.URL.Path)
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(uploadResponse{UUID: e.uuid, Success: true})
	}))
	return e
}

// requests returns copies of the recorded Authorization headers and URLs.
func (e *appEndpoint) requests() (auths, urls []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.auths...), append([]string(nil), e.urls...)
}

// TestPerAppUploadersDoNotCrossUse verifies that two Apps configured with
// different upload_url / upload_token get instances whose request URL and
// Authorization header never cross over: each endpoint sees exactly one request,
// addressed to its own "<own url>/upload" and bearing only its own App's token
// (requirements 11.2, 15.11).
func TestPerAppUploadersDoNotCrossUse(t *testing.T) {
	const tokenA, tokenB = "token-app-a", "token-app-b"

	endpointA := newAppEndpoint("uuid-a")
	defer endpointA.srv.Close()
	endpointB := newAppEndpoint("uuid-b")
	defer endpointB.srv.Close()

	// app-a's URL carries a trailing slash to also cover trimming in the
	// per-App path; both must still produce a clean "<own url>/upload".
	uploaderA := New(config.App{ID: "app-a", UploadURL: endpointA.srv.URL + "/", UploadToken: config.NewCredential(tokenA)}, 5*time.Second)
	uploaderB := New(config.App{ID: "app-b", UploadURL: endpointB.srv.URL, UploadToken: config.NewCredential(tokenB)}, 5*time.Second)

	uuidA, err := uploaderA.UploadHTML(context.Background(), "<p>mail for app-a</p>")
	if err != nil {
		t.Fatalf("app-a UploadHTML: unexpected error %v", err)
	}
	uuidB, err := uploaderB.UploadHTML(context.Background(), "<p>mail for app-b</p>")
	if err != nil {
		t.Fatalf("app-b UploadHTML: unexpected error %v", err)
	}
	if uuidA != "uuid-a" {
		t.Errorf("app-a uuid = %q, want %q", uuidA, "uuid-a")
	}
	if uuidB != "uuid-b" {
		t.Errorf("app-b uuid = %q, want %q", uuidB, "uuid-b")
	}

	for _, c := range []struct {
		appID     string
		endpoint  *appEndpoint
		wantToken string
		otherTok  string
	}{
		{"app-a", endpointA, tokenA, tokenB},
		{"app-b", endpointB, tokenB, tokenA},
	} {
		auths, urls := c.endpoint.requests()
		if len(auths) != 1 {
			t.Fatalf("%s endpoint: got %d requests, want exactly 1", c.appID, len(auths))
		}
		if want := "Bearer " + c.wantToken; auths[0] != want {
			t.Errorf("%s endpoint: Authorization = %q, want %q", c.appID, auths[0], want)
		}
		if auths[0] == "Bearer "+c.otherTok {
			t.Errorf("%s endpoint: received the other App's token %q", c.appID, c.otherTok)
		}
		if want := c.endpoint.srv.URL + "/upload"; urls[0] != want {
			t.Errorf("%s endpoint: request URL = %q, want %q", c.appID, urls[0], want)
		}
	}
}

// TestUploadHTMLNon200 verifies any non-200 status is an error (no uuid).
func TestUploadHTMLNon200(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		uuid, err := newTestUploader(srv.URL, 5*time.Second).UploadHTML(context.Background(), "x")
		srv.Close()
		if err == nil {
			t.Errorf("status %d: expected error, got nil", code)
		}
		if uuid != "" {
			t.Errorf("status %d: uuid = %q, want empty", code, uuid)
		}
	}
}

// TestUploadHTMLSuccessFalse verifies success=false is an error even on 200.
func TestUploadHTMLSuccessFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(uploadResponse{Success: false})
	}))
	defer srv.Close()
	if _, err := newTestUploader(srv.URL, 5*time.Second).UploadHTML(context.Background(), "x"); err == nil {
		t.Fatal("expected error on success=false, got nil")
	}
}

// TestUploadHTMLEmptyUUID verifies success=true with an empty uuid is rejected,
// so callers never build a broken "/mail/" view URL.
func TestUploadHTMLEmptyUUID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(uploadResponse{UUID: "", Success: true})
	}))
	defer srv.Close()
	if _, err := newTestUploader(srv.URL, 5*time.Second).UploadHTML(context.Background(), "x"); err == nil {
		t.Fatal("expected error on empty uuid, got nil")
	}
}

// TestUploadHTMLBadJSON verifies an undecodable 200 body is an error.
func TestUploadHTMLBadJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "{not valid json")
	}))
	defer srv.Close()
	if _, err := newTestUploader(srv.URL, 5*time.Second).UploadHTML(context.Background(), "x"); err == nil {
		t.Fatal("expected error on bad JSON, got nil")
	}
}

// TestUploadHTMLContextCancelled verifies a cancelled context aborts the upload
// with an error (proving the request honors the caller's ctx).
func TestUploadHTMLContextCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(uploadResponse{UUID: "x", Success: true})
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled before the call
	if _, err := newTestUploader(srv.URL, 5*time.Second).UploadHTML(ctx, "<html/>"); err == nil {
		t.Fatal("expected error on cancelled context, got nil")
	}
}

// TestUploadHTMLTimeout verifies the client Timeout aborts a slow upload. The
// handler blocks until either the client times out (r.Context() cancelled) or
// the test releases it. release is closed before srv.Close() (defers run
// LIFO) so the handler always unblocks and Close never hangs.
func TestUploadHTMLTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	if _, err := newTestUploader(srv.URL, 50*time.Millisecond).UploadHTML(context.Background(), "x"); err == nil {
		t.Fatal("expected error on client timeout, got nil")
	}
}

// TestUploadHTMLTransportError verifies a connection failure (nothing listening)
// is surfaced as an error.
func TestUploadHTMLTransportError(t *testing.T) {
	// Start then immediately close a server to obtain an unused address.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	if _, err := newTestUploader(url, 500*time.Millisecond).UploadHTML(context.Background(), "x"); err == nil {
		t.Fatal("expected error on transport failure, got nil")
	}
}
