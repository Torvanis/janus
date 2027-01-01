package voice

import (
	"context"

	"github.com/coder/websocket"
)

// Link is the provider's side of a call: a WebSocket, or something that
// behaves like one (chatgpt.Dial).
type Link interface {
	Read(ctx context.Context) (websocket.MessageType, []byte, error)
	Write(ctx context.Context, kind websocket.MessageType, event []byte) error
	Close(code websocket.StatusCode, reason string) error
	CloseNow() error
}
