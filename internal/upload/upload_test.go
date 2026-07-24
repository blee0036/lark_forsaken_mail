package upload

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lark-forsaken-mail/internal/config"
)

const testToken = "secret-token"

// newTestUploader builds an Uploader targeting url with a fixed test token.
func newTestUploader(url string, timeout time.Duration) *Uploader {
	return New(&config.Config{UploadURL: url, UploadToken: testToken}, timeout)
}

// TestNew verifies the constructor wires cfg fields and the client timeout, and
// trims a trailing slash from the configured URL.
func TestNew(t *testing.T) {
	u := New(&config.Config{UploadURL: "https://example.com/", UploadToken: "tok"}, 3*time.Second)
	if u.uploadURL != "https://example.com" {
		t.Errorf("uploadURL = %q, want trailing slash trimmed", u.uploadURL)
	}
	if u.uploadToken != "tok" {
		t.Errorf("uploadToken = %q, want %q", u.uploadToken, "tok")
	}
	if u.client == nil || u.client.Timeout != 3*time.Second {
		t.Errorf("client timeout = %v, want 3s", u.client.Timeout)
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
