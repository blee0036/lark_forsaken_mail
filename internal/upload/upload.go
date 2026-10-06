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
	appio "lark-forsaken-mail/internal/io"
)

// Compile-time assertion that *Uploader satisfies the io layer's Uploader
// interface, so an instance can be registered as an AppRuntime.Uploader
// (requirement 11.1). The dependency direction is upload -> io only: internal/io
// never imports internal/upload, so no import cycle exists.
var _ appio.Uploader = (*Uploader)(nil)

// Uploader posts HTML mail bodies to the optional Cloudflare Worker upload
// endpoint (requirement 12.1) and returns the stored uuid, which the io layer
// turns into a "<upload_url>/mail/<uuid>" view button.
//
// One Uploader instance belongs to exactly one App and holds only that App's
// upload_url / upload_token, so two Apps configured with different endpoints or
// tokens can never cross-use each other's credentials (requirements 11.1,
// 11.2). An App without both values configured gets no Uploader at all
// (requirement 11.3) — that decision belongs to the startup wiring, not here.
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

// New constructs an Uploader for a single App from that App's immutable
// configuration snapshot and a per-request timeout. It reads only app.UploadURL
// and app.UploadToken (validated as a pair by config.Load) and builds an
// http.Client whose Timeout bounds the entire upload.
//
// The parameter is config.App rather than *config.Config precisely because an
// instance must be per-App (requirement 11.1): nothing process-wide, and nothing
// belonging to another App, is reachable from here. config.App is an immutable
// value snapshot, so the two values are copied into the Uploader and cannot be
// mutated afterwards by the caller (requirement 11.2).
//
// A trailing slash on the configured URL is trimmed so the request path is a
// clean "<url>/upload" rather than "<url>//upload".
func New(app config.App, timeout time.Duration) *Uploader {
	return &Uploader{
		uploadURL:   strings.TrimRight(app.UploadURL, "/"),
		uploadToken: app.UploadToken.Reveal(),
		client:      &http.Client{Timeout: timeout},
	}
}

// UploadHTML posts html to "<uploadURL>/upload" with a Bearer token and returns
// the stored uuid. The request is built with the caller's context
// (http.NewRequestWithContext) so it honors cancellation and deadlines in
// addition to the client's Timeout. html is accepted as a string (matching the
// io.Uploader interface) and converted to bytes for the request body.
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
