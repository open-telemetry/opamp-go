package server

import (
	"github.com/coder/websocket"

	"github.com/open-telemetry/opamp-go/internal"
)

// Coder's Accept is a stub on JavaScript.
func setWSControlCallbacks(*websocket.AcceptOptions, *internal.WSServerControlWriter, *wsKeepalive) {
}
