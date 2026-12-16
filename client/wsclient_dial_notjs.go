//go:build !js

package client

import (
	"context"
	"net/http"

	"github.com/coder/websocket"
)

type wsDialOptions = websocket.DialOptions

func dialWebSocket(ctx context.Context, url string, opts *wsDialOptions) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(ctx, url, opts)
}
