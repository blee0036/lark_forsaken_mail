package lark

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	larksdk "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	appio "lark-forsaken-mail/internal/io"
)

// LarkSender is the concrete io.Sender (requirement 15.1) that delivers outbound
// messages through the Lark/Feishu open-platform HTTP API (im.v1). Every send
// targets a user by open_id (receive_id_type=open_id) and carries a context so
// callers can propagate deadlines and cancellation.
//
// It wraps a shared *lark.Client rather than constructing one itself: the client
// is built once in bot.go (task 14.2) with the platform endpoint
// (WithOpenBaseUrl) and injected here, so the HTTP Sender keeps working even
// after the WebSocket receive loop is closed during shutdown (the HTTP client is
// independent of wsCli.Close). Taking the client as a dependency also lets tests
// inject one built with a fake http transport (lark.WithHttpClient) to assert
// request shape without real network calls (task 18.9 owns the comprehensive
// fake-HTTP tests; requirement 15.4).
//
// File uploads may use a second client (NewLarkSenderWithFileClient) with a
// longer timeout than the one bounding ordinary API calls.
type LarkSender struct {
	client     *larksdk.Client
	fileClient *larksdk.Client
}

// Compile-time assertion that *LarkSender satisfies the io.Sender contract
// (requirement 15.1). If a method signature drifts, the build breaks here.
var _ appio.Sender = (*LarkSender)(nil)

// NewLarkSender wraps an already-constructed *lark.Client. The caller (bot.go,
// task 14.2) constructs the client once with the platform base URL so the same
// credentials / token cache are shared across all sends, and so tests can supply
// a client backed by a fake http.Client via lark.WithHttpClient.
func NewLarkSender(client *larksdk.Client) *LarkSender {
	return &LarkSender{client: client, fileClient: client}
}

// NewLarkSenderWithFileClient is NewLarkSender with a separate client for file
// uploads, so an attachment upload can be given more time than a message send.
func NewLarkSenderWithFileClient(client, fileClient *larksdk.Client) *LarkSender {
	return &LarkSender{client: client, fileClient: fileClient}
}

// textMessageContent is the message content for msg_type=text: {"text":"..."}.
// It is marshaled with encoding/json so arbitrary text (quotes, newlines,
// unicode) is escaped correctly, rather than built by string concatenation.
type textMessageContent struct {
	Text string `json:"text"`
}

// fileMessageContent is the message content for msg_type=file:
// {"file_key":"..."}, where file_key is returned by the file upload step.
type fileMessageContent struct {
	FileKey string `json:"file_key"`
}

// SendText sends a plain-text message to openID (msg_type=text). The content is
// the JSON-encoded {"text": text}.
func (s *LarkSender) SendText(ctx context.Context, openID, text string) error {
	content, err := json.Marshal(textMessageContent{Text: text})
	if err != nil {
		// json.Marshal of a struct with a single string field does not fail in
		// practice, but propagate rather than send malformed content.
		return fmt.Errorf("lark: marshal text content: %w", err)
	}
	return s.createMessage(ctx, openID, larkim.MsgTypeText, string(content))
}

// SendCard sends an interactive Card 2.0 message to openID (msg_type=interactive).
// card is already the serialized card JSON produced by io.FormatMailCard, so it
// is passed through as the message content verbatim (requirement 5.2). A send
// failure (transport error or non-zero business code) is returned so the io
// layer can degrade to a plain-text send (requirement 4.9).
func (s *LarkSender) SendCard(ctx context.Context, openID, card string) error {
	return s.createMessage(ctx, openID, larkim.MsgTypeInteractive, card)
}

// SendFile sends a file message to openID, preserving the given file name
// (requirement 5.1). Lark requires a two-step flow: upload the raw bytes to
// obtain a file_key, then send a msg_type=file message referencing that key.
func (s *LarkSender) SendFile(ctx context.Context, openID, name string, content []byte) error {
	fileKey, err := s.uploadFile(ctx, name, content)
	if err != nil {
		return err
	}
	body, err := json.Marshal(fileMessageContent{FileKey: fileKey})
	if err != nil {
		return fmt.Errorf("lark: marshal file content: %w", err)
	}
	return s.createMessage(ctx, openID, larkim.MsgTypeFile, string(body))
}

// createMessage sends a single message via im.Message.Create with
// receive_id_type=open_id and the given msg_type/content. A transport error is
// wrapped; a successful HTTP call that carries a non-zero business code (Success
// reports Code != 0) is turned into an error including code, msg, and log id for
// diagnostics (requirement 15.4). The Lark-provided code/msg/log id are safe
// operational diagnostics and contain no credentials.
func (s *LarkSender) createMessage(ctx context.Context, openID, msgType, content string) error {
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(larkim.CreateMessageV1ReceiveIDTypeOpenId).
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(openID).
			MsgType(msgType).
			Content(content).
			Build()).
		Build()

	resp, err := s.client.Im.Message.Create(ctx, req)
	if err != nil {
		return fmt.Errorf("lark: send %s message: %w", msgType, err)
	}
	if !resp.Success() {
		return fmt.Errorf("lark: send %s message failed: code=%d msg=%q log_id=%s",
			msgType, resp.Code, resp.Msg, resp.LogId())
	}
	return nil
}

// uploadFile uploads content as a stream file (file_type=stream handles arbitrary
// binary attachments) preserving name as the file name, and returns the resulting
// file_key. A transport error is wrapped; a non-zero business code or a response
// missing the file_key is turned into an error (requirement 15.4).
func (s *LarkSender) uploadFile(ctx context.Context, name string, content []byte) (string, error) {
	req := larkim.NewCreateFileReqBuilder().
		Body(larkim.NewCreateFileReqBodyBuilder().
			FileType(larkim.CreateFileFileTypeStream).
			FileName(name).
			File(bytes.NewReader(content)).
			Build()).
		Build()

	resp, err := s.fileClient.Im.File.Create(ctx, req)
	if err != nil {
		return "", fmt.Errorf("lark: upload file %q: %w", name, err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("lark: upload file %q failed: code=%d msg=%q log_id=%s",
			name, resp.Code, resp.Msg, resp.LogId())
	}
	if resp.Data == nil || resp.Data.FileKey == nil {
		return "", fmt.Errorf("lark: upload file %q: response missing file_key", name)
	}
	return *resp.Data.FileKey, nil
}
