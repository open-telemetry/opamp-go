package server

import (
	"context"
	"net"
	"sync/atomic"

	"github.com/coder/websocket"

	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

// wsConnection represents a persistent OpAMP connection over a WebSocket.
type wsConnection struct {
	// wsConn is safe for concurrent writes, so Send needs no extra locking.
	wsConn *websocket.Conn
	// netConn is the network connection that wsConn runs on.
	netConn net.Conn
	closed  atomic.Bool

	maxMessageSize int64
}

var _ types.Connection = (*wsConnection)(nil)

func newWSConnection(wsConn *websocket.Conn, netConn net.Conn, maxMessageSize int64) types.Connection {
	return &wsConnection{wsConn: wsConn, netConn: netConn, maxMessageSize: maxMessageSize}
}

func (c *wsConnection) Connection() net.Conn {
	return c.netConn
}

func (c *wsConnection) Send(_ context.Context, message *protobufs.ServerToAgent) error {
	// The caller's context is deliberately not passed to the write: the
	// WebSocket library closes the whole connection when the context of a
	// write is cancelled, and Send has never tied the connection's lifetime
	// to the context.
	return internal.WriteWSMessage(context.Background(), c.wsConn, message, c.maxMessageSize)
}

func (c *wsConnection) Disconnect() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.wsConn.CloseNow()
}
