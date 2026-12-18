//go:build !js

package server

import (
	"context"

	"github.com/coder/websocket"
)

func setWSKeepaliveCallbacks(opts *websocket.AcceptOptions, extendReadDeadline func()) {
	opts.OnPingReceived = func(context.Context, []byte) bool {
		extendReadDeadline()
		return true // Let Coder send the Pong.
	}
	opts.OnPongReceived = func(context.Context, []byte) { extendReadDeadline() }
}
