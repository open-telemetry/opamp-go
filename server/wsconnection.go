package server

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

// ErrSendBeforeNegotiated is returned from Send when the server has a
// PayloadSigner but has not yet processed the connection's first
// AgentToServer, so it cannot know whether the Agent requires attestation.
// It applies to every connection, including Agents that never request
// attestation. Send from OnMessage rather than OnConnected.
var ErrSendBeforeNegotiated = errors.New(
	"server: Send called before Message Attestation negotiation completed; " +
		"push outbound messages from OnMessage rather than OnConnected",
)

// ErrInstanceUidRequired is returned from Send on an attested connection when
// the message has no InstanceUid. Agents reject signed messages addressed to
// another instance, and a push answers no request, so the server does not
// pick a recipient on the caller's behalf.
var ErrInstanceUidRequired = errors.New("server: ServerToAgent.InstanceUid must be set on an attested connection")

// wsConnection represents a persistent OpAMP connection over a WebSocket.
type wsConnection struct {
	// wsConn is safe for concurrent writes. signMutex only serializes signed
	// sends; see Send.
	wsConn    *websocket.Conn
	signMutex sync.Mutex
	// netConn is the network connection that wsConn runs on.
	netConn net.Conn
	closed  atomic.Bool

	maxMessageSize int64
	fragmentWrites bool

	// requiresNegotiation (server has a PayloadSigner) blocks Send until
	// negotiated, i.e. until the first AgentToServer has been processed.
	requiresNegotiation bool
	negotiated          atomic.Bool

	// signing is non-nil once the connection has negotiated attestation;
	// Send then signs every non-heartbeat message. Atomic because user code
	// may call Send from other goroutines.
	signing atomic.Pointer[connectionSigningState]
}

var _ types.Connection = (*wsConnection)(nil)

func newWSConnection(wsConn *websocket.Conn, netConn net.Conn, maxMessageSize int64, requiresNegotiation bool) *wsConnection {
	return &wsConnection{
		wsConn:              wsConn,
		netConn:             netConn,
		maxMessageSize:      maxMessageSize,
		requiresNegotiation: requiresNegotiation,
	}
}

// enableSigning makes Send sign outbound messages with state.
func (c *wsConnection) enableSigning(state *connectionSigningState) {
	c.signing.Store(state)
}

// markNegotiated records that the first AgentToServer has been processed,
// unblocking Send.
func (c *wsConnection) markNegotiated() {
	c.negotiated.Store(true)
}

// isNegotiated reports whether markNegotiated has been called.
func (c *wsConnection) isNegotiated() bool {
	return c.negotiated.Load()
}

// isAttested reports whether the connection negotiated attestation, i.e.
// Send signs its messages.
func (c *wsConnection) isAttested() bool {
	return c.signing.Load() != nil
}

func (c *wsConnection) Connection() net.Conn {
	return c.netConn
}

func (c *wsConnection) Send(ctx context.Context, message *protobufs.ServerToAgent) error {
	if c.requiresNegotiation && !c.negotiated.Load() {
		return ErrSendBeforeNegotiated
	}

	// ctx is deliberately not passed to the write: the WebSocket library closes
	// the whole connection when the context of a write is cancelled, and Send
	// has never tied the connection's lifetime to ctx.
	writeCtx := context.Background()

	state := c.signing.Load()
	if state == nil || internal.IsHeartbeatServerToAgent(message) {
		// Unsigned messages, including the heartbeat responses an attested
		// connection MAY send unsigned, need no locking.
		return c.writeMessage(writeCtx, message)
	}
	if len(message.InstanceUid) == 0 {
		return ErrInstanceUidRequired
	}

	// Signing, the write and markDelivered must not interleave with another
	// signed Send, or a message could omit a certificate chain that the Agent
	// has not received yet.
	c.signMutex.Lock()
	defer c.signMutex.Unlock()

	env, err := state.signOutgoing(ctx, message)
	if err != nil {
		return err
	}
	if err := c.writeMessage(writeCtx, env); err != nil {
		return err
	}
	state.markDelivered(env)
	return nil
}

func (c *wsConnection) writeMessage(ctx context.Context, msg proto.Message) error {
	if c.fragmentWrites {
		return internal.WriteFragmentedWSMessage(ctx, c.wsConn, msg, c.maxMessageSize)
	}
	return internal.WriteWSMessage(ctx, c.wsConn, msg, c.maxMessageSize)
}

func (c *wsConnection) Disconnect() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.wsConn.CloseNow()
}
