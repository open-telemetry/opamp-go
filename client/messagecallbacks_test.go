package client

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/internal"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
)

func TestMessageSentAndReceivedCallbacks(t *testing.T) {
	testClients(t, func(t *testing.T, client OpAMPClient) {
		srv := internal.StartMockServer(t)
		srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
			return &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}
		})

		var sentCount, receivedCount atomic.Int64
		var sentSizeOK, receivedSizeOK atomic.Bool
		sentSizeOK.Store(true)
		receivedSizeOK.Store(true)

		settings := types.StartSettings{
			Callbacks: types.Callbacks{
				OnMessageSent: func(ctx context.Context, msg *protobufs.AgentToServer, size int) {
					// Callback size is the protobuf payload, independent of transport framing.
					if msg == nil || size != proto.Size(msg) {
						sentSizeOK.Store(false)
					}
					sentCount.Add(1)
				},
				OnMessageReceived: func(ctx context.Context, msg *protobufs.ServerToAgent, size int) {
					if msg == nil || size != proto.Size(msg) {
						receivedSizeOK.Store(false)
					}
					receivedCount.Add(1)
				},
			},
		}
		settings.OpAMPServerURL = "ws://" + srv.Endpoint
		startClient(t, settings, client)

		eventually(t, func() bool { return sentCount.Load() > 0 && receivedCount.Load() > 0 })
		assert.True(t, sentSizeOK.Load(), "OnMessageSent reported an invalid size")
		assert.True(t, receivedSizeOK.Load(), "OnMessageReceived reported an invalid size")

		err := client.Stop(context.Background())
		assert.NoError(t, err)
		srv.Close()
	})
}

func TestOnDisconnectCalledWhenServerDropsConnection(t *testing.T) {
	srv := internal.StartMockServer(t)

	var conn atomic.Value
	srv.SetOnWSConnect(func(c *websocket.Conn) {
		conn.Store(c)
	})

	var connected, disconnected atomic.Int64
	var disconnectErr atomic.Value
	settings := types.StartSettings{
		Callbacks: types.Callbacks{
			OnConnect: func(ctx context.Context) {
				connected.Add(1)
			},
			OnDisconnect: func(ctx context.Context, err error) {
				if err != nil {
					disconnectErr.Store(err)
				}
				disconnected.Add(1)
			},
		},
	}
	settings.OpAMPServerURL = "ws://" + srv.Endpoint
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	eventually(t, func() bool { return conn.Load() != nil && connected.Load() == 1 })
	assert.EqualValues(t, 0, disconnected.Load())

	// Drop the connection from the Server side.
	srv.Close()
	_ = conn.Load().(*websocket.Conn).Close()

	eventually(t, func() bool { return disconnected.Load() == 1 })
	assert.NotNil(t, disconnectErr.Load(), "OnDisconnect should report the reason")

	err := client.Stop(context.Background())
	assert.NoError(t, err)
	assert.EqualValues(t, 1, disconnected.Load())
}

func TestOnDisconnectCalledWhenInitialWebSocketMessageFails(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	serverReady := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		reader := bufio.NewReader(conn)
		request, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		acceptHash := sha1.Sum([]byte(request.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(acceptHash[:]) + "\r\n\r\n"))
		close(serverReady)
	}()

	var connected, disconnected atomic.Int64
	settings := types.StartSettings{
		Callbacks: types.Callbacks{
			OnConnect: func(context.Context) {
				connected.Add(1)
			},
			OnDisconnect: func(_ context.Context, err error) {
				assert.Error(t, err)
				disconnected.Add(1)
			},
		},
	}
	settings.OpAMPServerURL = "ws://" + listener.Addr().String()
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	select {
	case <-serverReady:
	case <-time.After(time.Second):
		t.Fatal("server did not complete the WebSocket handshake")
	}
	eventually(t, func() bool { return connected.Load() > 0 })
	eventually(t, func() bool { return disconnected.Load() > 0 })
	assert.Equal(t, connected.Load(), disconnected.Load())

	assert.NoError(t, client.Stop(context.Background()))
}

func TestOnDisconnectNotCalledOnStop(t *testing.T) {
	srv := internal.StartMockServer(t)

	var connected, disconnected atomic.Int64
	settings := types.StartSettings{
		Callbacks: types.Callbacks{
			OnConnect: func(ctx context.Context) {
				connected.Add(1)
			},
			OnDisconnect: func(ctx context.Context, err error) {
				disconnected.Add(1)
			},
		},
	}
	settings.OpAMPServerURL = "ws://" + srv.Endpoint
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	eventually(t, func() bool { return connected.Load() == 1 })

	err := client.Stop(context.Background())
	assert.NoError(t, err)
	assert.EqualValues(t, 0, disconnected.Load())

	srv.Close()
}

func TestOnDisconnectCalledWhenFirstMessageCannotBeSent(t *testing.T) {
	srv := internal.StartMockServer(t)
	t.Cleanup(srv.Close)

	var connected, disconnected atomic.Int64
	var disconnectErr atomic.Value
	settings := types.StartSettings{
		// Every message exceeds the limit, so sender.Start fails right after connecting.
		MaxMessageSize: 1,
		Callbacks: types.Callbacks{
			OnConnect: func(context.Context) { connected.Add(1) },
			OnDisconnect: func(_ context.Context, err error) {
				disconnectErr.Store(err)
				disconnected.Add(1)
			},
		},
	}
	settings.OpAMPServerURL = "ws://" + srv.Endpoint
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	eventually(t, func() bool { return disconnected.Load() > 0 })
	require.NoError(t, client.Stop(context.Background()))

	assert.ErrorContains(t, disconnectErr.Load().(error), "websocket message too large")
	// Stop can interrupt the last reconnect after OnConnect, in which case
	// OnDisconnect is correctly not called for that cycle.
	assert.GreaterOrEqual(t, connected.Load(), disconnected.Load())
	assert.LessOrEqual(t, connected.Load()-disconnected.Load(), int64(1))
}

// connectionResetError returns the error number that the platform reports when
// the peer resets the connection.
func connectionResetError() syscall.Errno {
	if runtime.GOOS == "windows" {
		return syscall.Errno(10054) // WSAECONNRESET
	}
	return syscall.ECONNRESET
}

// resetOnWriteConn fails all writes with a connection reset once failWrite is set.
type resetOnWriteConn struct {
	net.Conn
	failWrite *atomic.Bool
}

func (c *resetOnWriteConn) Write(b []byte) (int, error) {
	if c.failWrite.Load() {
		return 0, &net.OpError{Op: "write", Err: connectionResetError()}
	}
	return c.Conn.Write(b)
}

func TestOnDisconnectCalledWhenSenderFailsBeforeReceiver(t *testing.T) {
	srv := internal.StartMockServer(t)
	t.Cleanup(srv.Close)

	// Only the first connection gets a write failure; reconnects work normally.
	var failWrite atomic.Bool
	var dials atomic.Int64
	var connected, disconnected atomic.Int64
	var disconnectErr atomic.Value
	settings := types.StartSettings{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil || dials.Add(1) > 1 {
				return c, err
			}
			return &resetOnWriteConn{Conn: c, failWrite: &failWrite}, nil
		},
		Callbacks: types.Callbacks{
			OnConnect: func(context.Context) { connected.Add(1) },
			OnDisconnect: func(_ context.Context, err error) {
				disconnectErr.Store(err)
				disconnected.Add(1)
			},
		},
	}
	settings.OpAMPServerURL = "ws://" + srv.Endpoint
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	eventually(t, func() bool { return connected.Load() == 1 })
	assert.EqualValues(t, 0, disconnected.Load())

	// The server keeps the connection open, so the receiver is still blocked
	// in a read when the sender hits the broken connection.
	failWrite.Store(true)
	require.NoError(t, client.SetHealth(&protobufs.ComponentHealth{Healthy: true, LastError: "trigger send"}))

	eventually(t, func() bool { return disconnected.Load() == 1 })
	var opErr *net.OpError
	require.ErrorAs(t, disconnectErr.Load().(error), &opErr)
	assert.Equal(t, connectionResetError(), opErr.Err)

	// The client reconnects on a working connection.
	eventually(t, func() bool { return connected.Load() == 2 })
	require.NoError(t, client.Stop(context.Background()))
	assert.EqualValues(t, 1, disconnected.Load())
}

func TestOnDisconnectReportsAttestationFailure(t *testing.T) {
	srv := internal.StartMockServer(t)
	t.Cleanup(srv.Close)
	// The client requires signed messages, so an unsigned config is rejected.
	srv.SetOnMessage(func(*protobufs.AgentToServer) *protobufs.ServerToAgent {
		return &protobufs.ServerToAgent{RemoteConfig: remoteConfig("unsigned")}
	})

	disconnectErrs := make(chan error, 100)
	client := NewWebSocket(nil)
	caps := attestedCaps
	startClient(t, types.StartSettings{
		OpAMPServerURL:       "ws://" + srv.Endpoint,
		Capabilities:         caps,
		PayloadTrustProvider: newE2EPKI(t).fixedAnchor(t),
		Callbacks: types.Callbacks{
			OnDisconnect: func(_ context.Context, err error) { disconnectErrs <- err },
		},
	}, client)
	t.Cleanup(func() { assert.NoError(t, client.Stop(context.Background())) })

	select {
	case err := <-disconnectErrs:
		assert.ErrorIs(t, err, internal.ErrUnsignedNonHeartbeat)
	case <-time.After(5 * time.Second):
		t.Fatal("OnDisconnect was not called")
	}
}

// An UNAVAILABLE response makes the client close the connection itself. The
// sender then stops without an error while the receiver waits for the server.
func TestOnDisconnectCalledAfterUnavailable(t *testing.T) {
	tests := []struct {
		name string
		// closeHandler runs when the server receives the client's close message.
		closeHandler func(conn *websocket.Conn) error
		assertErr    func(t *testing.T, err error)
	}{
		{
			name: "server closes after the sender stopped",
			closeHandler: func(conn *websocket.Conn) error {
				time.Sleep(100 * time.Millisecond)
				return conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			},
			assertErr: func(t *testing.T, err error) {
				assert.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "got %v", err)
			},
		},
		{
			name:         "server never closes",
			closeHandler: func(*websocket.Conn) error { return nil },
			assertErr: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, errCloseTimeout)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := internal.StartMockServer(t)
			t.Cleanup(srv.Close)
			srv.SetOnWSConnect(func(conn *websocket.Conn) {
				conn.SetCloseHandler(func(int, string) error { return tc.closeHandler(conn) })
			})
			// Only the first message is answered with UNAVAILABLE.
			var messages atomic.Int64
			srv.SetOnMessage(func(*protobufs.AgentToServer) *protobufs.ServerToAgent {
				if messages.Add(1) > 1 {
					return nil
				}
				return &protobufs.ServerToAgent{ErrorResponse: &protobufs.ServerErrorResponse{
					Type: protobufs.ServerErrorResponseType_ServerErrorResponseType_Unavailable,
				}}
			})

			var connected atomic.Int64
			disconnectErrs := make(chan error, 100)
			client := NewWebSocket(nil)
			client.connShutdownTimeout = 500 * time.Millisecond
			startClient(t, types.StartSettings{
				OpAMPServerURL: "ws://" + srv.Endpoint,
				Callbacks: types.Callbacks{
					OnConnect:    func(context.Context) { connected.Add(1) },
					OnDisconnect: func(_ context.Context, err error) { disconnectErrs <- err },
				},
			}, client)

			eventually(t, func() bool { return connected.Load() == 2 })
			require.NoError(t, client.Stop(context.Background()))

			require.Len(t, disconnectErrs, 1, "one lost connection, and Stop does not count")
			tc.assertErr(t, <-disconnectErrs)
		})
	}
}
