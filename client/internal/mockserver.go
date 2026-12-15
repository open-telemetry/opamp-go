package internal

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"

	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/internal/testhelpers"
	"github.com/open-telemetry/opamp-go/protobufs"
)

type receivedMessageHandler func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent

type MockServer struct {
	t        *testing.T
	Endpoint string
	srv      *httptest.Server

	mu          sync.RWMutex
	onRequest   func(w http.ResponseWriter, r *http.Request)
	onConnect   func(r *http.Request)
	onWSConnect func(conn *websocket.Conn)
	onWSNetConn func(conn *websocket.Conn, netConn net.Conn)
	onWSClosed  func(err error)
	onMessage   func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent

	expectedHandlers  chan receivedMessageHandler
	expectedComplete  chan struct{}
	isExpectMode      bool
	enableCompression bool
}

func (m *MockServer) SetOnRequest(f func(w http.ResponseWriter, r *http.Request)) {
	m.mu.Lock()
	m.onRequest = f
	m.mu.Unlock()
}

func (m *MockServer) SetOnConnect(f func(r *http.Request)) {
	m.mu.Lock()
	m.onConnect = f
	m.mu.Unlock()
}

func (m *MockServer) SetOnWSConnect(f func(conn *websocket.Conn)) {
	m.mu.Lock()
	m.onWSConnect = f
	m.mu.Unlock()
}

// SetOnWSNetConn sets a function that is called with the WebSocket connection
// and the network connection it runs on when a WebSocket connection is accepted.
func (m *MockServer) SetOnWSNetConn(f func(conn *websocket.Conn, netConn net.Conn)) {
	m.mu.Lock()
	m.onWSNetConn = f
	m.mu.Unlock()
}

// SetOnWSClosed sets a function that is called with the error that ended
// reading from a WebSocket connection. When the client closed the connection
// with a closing handshake, websocket.CloseStatus(err) returns its status code.
func (m *MockServer) SetOnWSClosed(f func(err error)) {
	m.mu.Lock()
	m.onWSClosed = f
	m.mu.Unlock()
}

func (m *MockServer) SetOnMessage(f func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent) {
	m.mu.Lock()
	m.onMessage = f
	m.mu.Unlock()
}

func newMockServer(t *testing.T) (*MockServer, *http.ServeMux) {
	srv := &MockServer{
		t:                t,
		expectedHandlers: make(chan receivedMessageHandler),
		expectedComplete: make(chan struct{}),
	}

	m := http.NewServeMux()
	m.HandleFunc(
		"/", func(w http.ResponseWriter, r *http.Request) {
			srv.mu.RLock()
			onRequest := srv.onRequest
			onConnect := srv.onConnect
			srv.mu.RUnlock()

			if onRequest != nil {
				onRequest(w, r)
				return
			}

			if onConnect != nil {
				onConnect(r)
			}

			if r.Header.Get(headerContentType) == contentTypeProtobuf {
				srv.handlePlainHttp(w, r)
				return
			}

			srv.handleWebSocket(w, r)
		},
	)

	return srv, m
}

func StartMockServer(t *testing.T) *MockServer {
	srv, m := newMockServer(t)

	srv.srv = httptest.NewServer(m)

	u, err := url.Parse(srv.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv.Endpoint = u.Host

	testhelpers.WaitForEndpoint(srv.Endpoint)

	return srv
}

func StartTLSMockServer(t *testing.T) *MockServer {
	srv, m := newMockServer(t)

	srv.srv = httptest.NewTLSServer(m)

	u, err := url.Parse(srv.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv.Endpoint = u.Host

	testhelpers.WaitForEndpoint(srv.Endpoint)

	return srv
}

func (m *MockServer) GetHTTPTestServer() *httptest.Server {
	return m.srv
}

// EnableExpectMode enables the expect mode that allows using Expect() method
// to describe what message is expected to be received.
func (m *MockServer) EnableExpectMode() {
	m.isExpectMode = true
}

func (m *MockServer) handlePlainHttp(w http.ResponseWriter, r *http.Request) {
	msgBytes, err := io.ReadAll(r.Body)
	if err != nil {
		// request could not be read for some reason
		http.Error(w, err.Error(), 500)
		return
	}

	// We use alwaysRespond=true here because plain HTTP requests must always have
	// a response.
	msgBytes = m.handleReceivedBytes(msgBytes, true)
	if msgBytes != nil {
		// Send the response.
		w.Header().Set(headerContentType, contentTypeProtobuf)
		_, err = w.Write(msgBytes)
		if err != nil {
			log.Fatal("cannot send:", err)
		}
	}
}

func (m *MockServer) EnableCompression() {
	m.enableCompression = true
}

func (m *MockServer) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	opts := &websocket.AcceptOptions{}
	if m.enableCompression {
		opts.CompressionMode = websocket.CompressionNoContextTakeover
	}

	hijackRecorder := sharedinternal.NewHijackRecorder(w)
	conn, err := websocket.Accept(hijackRecorder, r, opts)
	if err != nil {
		return
	}
	conn.SetReadLimit(-1)

	m.mu.RLock()
	onWSConnect := m.onWSConnect
	onWSNetConn := m.onWSNetConn
	m.mu.RUnlock()
	if onWSConnect != nil {
		onWSConnect(conn)
	}
	if onWSNetConn != nil {
		onWSNetConn(conn, hijackRecorder.Conn())
	}
	for {
		messageType, msgBytes, err := conn.Read(context.Background())
		if err != nil {
			m.mu.RLock()
			onWSClosed := m.onWSClosed
			m.mu.RUnlock()
			if onWSClosed != nil {
				onWSClosed(err)
			}
			return
		}
		assert.EqualValues(m.t, websocket.MessageBinary, messageType)

		if len(msgBytes) > 0 && msgBytes[0] == 0 {
			// New message format. The Protobuf message is preceded by a zero byte header.
			// Skip the zero byte.
			msgBytes = msgBytes[1:]
		}

		// We use alwaysRespond=false here because WebSocket requests must only have
		// a response when a response is provided by the user-defined handler.
		msgBytes = m.handleReceivedBytes(msgBytes, false)
		if msgBytes != nil {
			// Prepend zero-byte header.
			msgBytes = append([]byte{0}, msgBytes...)

			err = conn.Write(context.Background(), websocket.MessageBinary, msgBytes)
			if err != nil {
				log.Fatal("cannot send:", err)
			}
		}
	}
}

func (m *MockServer) handleReceivedBytes(msgBytes []byte, alwaysRespond bool) []byte {
	var request protobufs.AgentToServer
	err := proto.Unmarshal(msgBytes, &request)
	if err != nil {
		log.Fatal("cannot decode:", err)
	}

	var response *protobufs.ServerToAgent

	if m.isExpectMode {
		// We are in expect mode. Call user-defined handler for the message.
		// Note that the user-defined handler may be supplied after we receive the message
		// so we wait for the user-defined handler to provided in the expectedHandlers
		// channel.
		t := time.NewTimer(5 * time.Second)
		defer t.Stop()
		select {
		case h, ok := <-m.expectedHandlers:
			if !ok {
				// expectedHandlers was closed: the server is shutting down.
				return nil
			}
			defer func() { m.expectedComplete <- struct{}{} }()
			response = h(&request)
		case <-t.C:
			m.t.Error("Time out waiting for Expect() to handle the received message")
		}
	} else {
		m.mu.RLock()
		onMessage := m.onMessage
		m.mu.RUnlock()
		if onMessage != nil {
			response = onMessage(&request)
		}
	}

	if alwaysRespond && response == nil {
		// Return minimal response if the handler did not define the response, but
		// we have to return a response.
		response = &protobufs.ServerToAgent{
			InstanceUid: request.InstanceUid,
		}
	}

	if response != nil {
		msgBytes, err = proto.Marshal(response)
		if err != nil {
			log.Fatal("cannot encode:", err)
		}
	} else {
		msgBytes = nil
	}
	return msgBytes
}

// Expect defines a handler that will be called when a message is received. Expect
// must be called when we are certain that the message will be received (if it is not
// received a "time out" error will be recorded.
func (m *MockServer) Expect(handler receivedMessageHandler) {
	t := time.NewTimer(5 * time.Second)
	select {
	case m.expectedHandlers <- handler:
		// push the handler to the channel.
		// the handler will be fetched and called by handleReceivedBytes() when
		// message is received.
		<-m.expectedComplete

	case <-t.C:
		m.t.Error("Time out waiting to receive a message from the client")
	}
}

// EventuallyExpect expects to receive a message and calls the handler for every
// received message until eventually the handler returns true for the second
// element of the return tuple.
// Typically used when we know we expect to receive a particular message but 0 or more
// other messages may be received before that.
func (m *MockServer) EventuallyExpect(
	msg string,
	handler func(msg *protobufs.AgentToServer) (*protobufs.ServerToAgent, bool),
) {
	t := time.NewTimer(5 * time.Second)

	conditionCh := make(chan bool)
	wrappedHandler := func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
		response, condition := handler(msg)
		conditionCh <- condition
		return response
	}

	for {
		select {
		case m.expectedHandlers <- wrappedHandler:
			// push the handler to the channel.
			// the handler will be fetched and called by handleReceivedBytes() when
			// message is received.

			select {
			case condition := <-conditionCh:
				<-m.expectedComplete
				if condition {
					return
				}
			case <-t.C:
				m.t.Errorf("Time out expecting a message from the client: %v", msg)
				<-conditionCh
				<-m.expectedComplete
				return
			}

		case <-t.C:
			m.t.Errorf("Time out expecting a message from the client: %v", msg)
			return
		}
	}
}

func (m *MockServer) Close() {
	close(m.expectedHandlers)
	m.srv.Close()
}
