package upload

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"lark-forsaken-mail/internal/config"
)

// Uploader posts HTML mail bodies to the optional Cloudflare Worker upload
// endpoint (requirement 12.1) and returns the stored uuid, which the io layer
// turns into a "<upload_url>/mail/<uuid>" view button.
//
// It differs from the tg_forsaken_mail_go reference in three deliberate ways:
//   - Authentication is an "Authorization: Bearer <token>" header (matching the
//     corrected Worker in task 13) instead of a "?token=<token>" query
//     parameter, so the token never appears in a URL / access log.
//   - Every request is built with the caller's context via
//     http.NewRequestWithContext, so an upload honors cancellation / deadlines.
//   - The http.Client carries a configurable Timeout, bounding the whole upload
//     (connect, TLS, response read) so a slow or hung Worker can never stall
//     mail delivery.
//
// Failures never block delivery: UploadHTML returns an error and the io layer
// logs it and simply omits the view button (requirement 12.3). This package
// intentionally does not log — logging is the io layer's responsibility.
type Uploader struct {
	uploadURL   string
	uploadToken string
	client      *http.Client
}

// uploadResponse is the JSON body returned by the upload endpoint: success
// reports whether the Worker stored the document, and uuid identifies it for
// the later /mail/<uuid> view URL.
type uploadResponse struct {
	UUID    string `json:"uuid"`
	Success bool   `json:"success"`
}

// New constructs an Uploader from the application configuration and a
// per-request timeout. It reads cfg.UploadURL and cfg.UploadToken (validated as
// a pair by config.Load) and builds an http.Client whose Timeout bounds the
// entire upload.
//
// Taking *config.Config (rather than the bare url/token strings) matches the
// task's New(cfg, timeout) signature and keeps the main wiring (task 15)
// trivial; internal/config is already a shared dependency across the codebase.
// A trailing slash on the configured URL is trimmed so the request path is a
// clean "<url>/upload" rather than "<url>//upload".
func New(cfg *config.Config, timeout time.Duration) *Uploader {
	return &Uploader{
		uploadURL:   strings.TrimRight(cfg.UploadURL, "/"),
		uploadToken: cfg.UploadToken,
		client:      &http.Client{Timeout: timeout},
	}
}

// UploadHTML posts html to "<uploadURL>/upload" with a Bearer token and returns
// the stored uuid. The request is built with the caller's context
// (http.NewRequestWithContext) so it honors cancellation and deadlines in
// addition to the client's Timeout. html is accepted as a string (matching
// io.UploadHTMLFunc) and converted to bytes for the request body.
//
// It returns an error — and never a uuid alongside one — on any failure:
// request construction, a transport error or context cancellation/timeout, a
// non-200 status, a response with success=false, an undecodable body, or a
// success response carrying an empty uuid. Callers treat any error as "skip the
// view button" (requirement 12.3).
func (u *Uploader) UploadHTML(ctx context.Context, html string) (string, error) {
	body := []byte(html)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.uploadURL+"/upload", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("upload: build request: %w", err)
	}
	req.Header.Set("Content-Type", "text/html")
	req.Header.Set("Authorization", "Bearer "+u.uploadToken)

	resp, err := u.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("upload: unexpected status %d", resp.StatusCode)
	}

	var result uploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("upload: decode response: %w", err)
	}
	if !result.Success {
		return "", fmt.Errorf("upload: endpoint reported failure")
	}
	if result.UUID == "" {
		return "", fmt.Errorf("upload: endpoint returned empty uuid")
	}
	return result.UUID, nil
}
