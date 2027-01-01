package data

import (
	"context"
	"net"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

// httpAgentConnection keeps an Agent that polls over HTTP between requests.
// UI operations wait in a queue and go out one per poll. If the Agent moves to
// a WebSocket, new operations are pushed and the queue drains one per message.
type httpAgentConnection struct {
	mux sync.Mutex
	// conn carries the Agent's latest message.
	conn      types.Connection
	webSocket bool
	messages  []pendingHTTPMessage
	// last is the latest request and its response. The client retries a
	// request when the connection fails before the response arrives, and the
	// retry gets the same response.
	last *httpExchange
}

type pendingHTTPMessage struct {
	message *protobufs.ServerToAgent
	notify  chan<- struct{}
}

type httpExchange struct {
	request  *protobufs.AgentToServer
	response *protobufs.ServerToAgent
	// notify watches the queued config in response. The Agent's next request
	// shows that the response arrived.
	notify chan<- struct{}
}

func (c *httpAgentConnection) current() types.Connection {
	c.mux.Lock()
	defer c.mux.Unlock()
	return c.conn
}

func (c *httpAgentConnection) Connection() net.Conn { return c.current().Connection() }

func (c *httpAgentConnection) Disconnect() error { return c.current().Disconnect() }

func (c *httpAgentConnection) Send(ctx context.Context, msg *protobufs.ServerToAgent) error {
	if c.enqueue(msg, nil) {
		return nil
	}
	return c.current().Send(ctx, msg)
}

// enqueue queues msg for the Agent's next poll. It returns false once the
// Agent uses a WebSocket, where msg can be pushed.
func (c *httpAgentConnection) enqueue(msg *protobufs.ServerToAgent, notify chan<- struct{}) bool {
	c.mux.Lock()
	defer c.mux.Unlock()
	if c.webSocket {
		return false
	}
	c.messages = append(c.messages, pendingHTTPMessage{proto.Clone(msg).(*protobufs.ServerToAgent), notify})
	return true
}

// use points the wrapper at the connection carrying the Agent's latest
// message, keeping the queue. It returns the connection it replaces.
func (c *httpAgentConnection) use(conn types.Connection, webSocket bool) (previous types.Connection, wasWebSocket bool) {
	c.mux.Lock()
	defer c.mux.Unlock()
	previous, wasWebSocket = c.conn, c.webSocket
	c.conn, c.webSocket = conn, webSocket
	return previous, wasWebSocket
}

// replay fills response with the previous response when request repeats the
// previous HTTP request.
func (c *httpAgentConnection) replay(request *protobufs.AgentToServer, response *protobufs.ServerToAgent) bool {
	c.mux.Lock()
	defer c.mux.Unlock()
	if c.webSocket || c.last == nil || !proto.Equal(c.last.request, request) {
		return false
	}
	proto.Merge(response, c.last.response)
	return true
}

// deliver adds the next queued message to response. It returns the watcher of
// the config the previous response delivered, because request is the Agent's
// first status update after receiving it.
func (c *httpAgentConnection) deliver(request *protobufs.AgentToServer, response *protobufs.ServerToAgent) (received chan<- struct{}) {
	c.mux.Lock()
	defer c.mux.Unlock()
	if c.last != nil {
		received = c.last.notify
	}
	c.last = &httpExchange{request: proto.Clone(request).(*protobufs.AgentToServer)}
	if c.canDeliver(response) {
		pending := c.messages[0]
		if pending.message.RemoteConfig != nil {
			// response.RemoteConfig can be the Agent's cached config. Replace
			// it, since merging would write the queued config into the cache.
			response.RemoteConfig = nil
		}
		proto.Merge(response, pending.message)
		c.messages[0] = pendingHTTPMessage{}
		c.messages = c.messages[1:]
		c.last.notify = pending.notify
	}
	c.last.response = proto.Clone(response).(*protobufs.ServerToAgent)
	return received
}

func (c *httpAgentConnection) canDeliver(response *protobufs.ServerToAgent) bool {
	switch {
	case len(c.messages) == 0:
		return false
	case response.ErrorResponse != nil:
		// An error response carries no other operation, so the queue waits.
		return false
	case response.ConnectionSettings != nil && c.messages[0].message.ConnectionSettings != nil:
		// Keep the queued offer intact, including its hash, for a later poll.
		return false
	}
	return true
}
