//go:build !js

package server

import (
	"context"
	"time"

	"github.com/coder/websocket"

	"github.com/open-telemetry/opamp-go/internal"
)

const wsPongWriteTimeout = time.Second

func setWSControlCallbacks(opts *websocket.AcceptOptions, control *internal.WSServerControlWriter, keepalive *wsKeepalive) {
	opts.OnPingReceived = func(ctx context.Context, payload []byte) bool {
		if keepalive != nil {
			keepalive.extendReadDeadline()
		}
		// If another writer holds the connection, skip the Pong after the
		// deadline and keep reading. The control writer handles I/O errors
		// once a frame has started writing.
		pongCtx, cancel := context.WithTimeout(ctx, wsPongWriteTimeout)
		defer cancel()
		_ = control.Pong(pongCtx, payload)
		return false
	}
	if keepalive != nil {
		opts.OnPongReceived = func(context.Context, []byte) { keepalive.extendReadDeadline() }
	}
}
