package io

import "context"

// Sender abstracts outbound message delivery to a chat platform (Lark / Feishu).
//
// Every method takes a context.Context so callers can carry deadlines and
// cancellation, and so the interface can be mocked in tests (requirement 15.1).
// The concrete implementation (LarkSender, wrapping the HTTP API client) is
// provided by the channel layer and injected via IO.SetSender before event
// dispatch begins; it is unaffected by closing the WebSocket receive loop, so
// it remains usable while draining in-flight mail and broadcasts during
// shutdown.
type Sender interface {
	// SendText sends a plain-text message to the user identified by openID.
	SendText(ctx context.Context, openID, text string) error

	// SendCard sends an interactive card to the user identified by openID.
	// card is the serialized card JSON string (as produced by FormatMailCard).
	SendCard(ctx context.Context, openID, card string) error

	// SendFile sends a file message to the user identified by openID, preserving
	// the given file name and raw content bytes.
	SendFile(ctx context.Context, openID, name string, content []byte) error
}
