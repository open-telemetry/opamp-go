package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/coder/websocket"
)

// The browser WebSocket API cannot provide the underlying HTTP upgrade,
// custom headers, or network hooks that OpAMP's WebSocket client uses.
type wsDialOptions struct {
	HTTPClient      *http.Client
	HTTPHeader      http.Header
	Host            string
	Subprotocols    []string
	CompressionMode websocket.CompressionMode
}

func dialWebSocket(context.Context, string, *wsDialOptions) (*websocket.Conn, *http.Response, error) {
	return nil, nil, fmt.Errorf("OpAMP WebSocket transport on JavaScript: %w", errors.ErrUnsupported)
}
