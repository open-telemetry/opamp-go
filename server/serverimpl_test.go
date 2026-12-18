package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/madflojo/testcerts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/proto"

	clienttypes "github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/internal/testhelpers"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

func startServer(t *testing.T, settings *StartSettings) *server {
	return startServerWithLogger(t, settings, &sharedinternal.NopLogger{})
}

func startServerWithLogger(t *testing.T, settings *StartSettings, logger clienttypes.Logger) *server {
	srv := New(logger)
	require.NotNil(t, srv)
	if settings.ListenEndpoint == "" {
		// Find an available port to listen on.
		settings.ListenEndpoint = testhelpers.GetAvailableLocalAddress()
	}
	if settings.ListenPath == "" {
		settings.ListenPath = "/"
	}
	err := srv.Start(*settings)
	require.NoError(t, err)

	return srv
}

func dialClient(serverSettings *StartSettings) (*websocket.Conn, *http.Response, error) {
	srvUrl := "ws://" + serverSettings.ListenEndpoint + serverSettings.ListenPath
	dailer := websocket.DefaultDialer
	dailer.EnableCompression = serverSettings.EnableCompression
	return websocket.DefaultDialer.Dial(srvUrl, nil)
}

func TestServerStartStop(t *testing.T) {
	srv := startServer(t, &StartSettings{})

	err := srv.Start(StartSettings{})
	assert.ErrorIs(t, err, errAlreadyStarted)

	err = srv.Stop(context.Background())
	assert.NoError(t, err)
}

func TestServerStartStopWithCancel(t *testing.T) {
	srv := startServer(t, &StartSettings{})

	err := srv.Start(StartSettings{})
	assert.ErrorIs(t, err, errAlreadyStarted)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err = srv.Stop(canceledCtx)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestServerStartStopIdempotency(t *testing.T) {
	endpoint := testhelpers.GetAvailableLocalAddress()
	for i := 0; i < 10; i++ {
		t.Run(fmt.Sprintf("Attempt #%d: ", i), func(t *testing.T) {
			srv := startServer(t, &StartSettings{
				ListenEndpoint: endpoint,
			})

			err := srv.Start(StartSettings{})
			assert.ErrorIs(t, err, errAlreadyStarted)

			err = srv.Stop(context.Background())
			assert.NoError(t, err)
		})
	}
}

func TestServerStartStopWithMiddleware(t *testing.T) {
	var addedMiddleware atomic.Bool
	assert.False(t, addedMiddleware.Load())

	testHTTPMiddleware := func(handler http.Handler) http.Handler {
		addedMiddleware.Store(true)
		return http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r)
			},
		)
	}

	startSettings := &StartSettings{
		HTTPMiddleware: testHTTPMiddleware,
	}

	srv := startServer(t, startSettings)
	assert.True(t, addedMiddleware.Load())

	err := srv.Start(*startSettings)
	assert.ErrorIs(t, err, errAlreadyStarted)

	err = srv.Stop(context.Background())
	assert.NoError(t, err)
}

func TestServerStopClosesWebSocketConnections(t *testing.T) {
	var connected, closed atomic.Bool
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected:       func(ctx context.Context, conn types.Connection) { connected.Store(true) },
				OnConnectionClose: func(conn types.Connection) { closed.Store(true) },
			}}
		},
	}
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()
	eventually(t, func() bool { return connected.Load() })

	require.NoError(t, srv.Stop(context.Background()))

	// Stop must not return before the connection is closed.
	assert.True(t, closed.Load())
}

func TestServerStopClosesWebSocketConnectionsWhenContextDone(t *testing.T) {
	var connected, closed atomic.Bool
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected:       func(ctx context.Context, conn types.Connection) { connected.Store(true) },
				OnConnectionClose: func(conn types.Connection) { closed.Store(true) },
			}}
		},
	}
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()
	eventually(t, func() bool { return connected.Load() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, srv.Stop(ctx), context.Canceled)

	// The connection is closed even though Stop returned an error.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err = conn.ReadMessage()
	assert.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "got %v", err)
	eventually(t, func() bool { return closed.Load() })
}

func TestServerStopWithCanceledContextDoesNotWaitForBlockedWrites(t *testing.T) {
	const numConns = 3
	var connected, sends atomic.Int64
	var senders sync.WaitGroup
	payload := &protobufs.ServerToAgent{ErrorResponse: &protobufs.ServerErrorResponse{
		ErrorMessage: strings.Repeat("x", 1<<20),
	}}
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					connected.Add(1)
					// The client never reads, so Send blocks once the socket
					// buffers are full and holds the write lock the close
					// frame needs.
					senders.Add(1)
					go func() {
						defer senders.Done()
						for conn.Send(context.Background(), payload) == nil {
							sends.Add(1)
						}
					}()
				},
			}}
		},
	}
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)

	for range numConns {
		conn, _, err := dialClient(settings)
		require.NoError(t, err)
		defer conn.Close()
	}
	eventually(t, func() bool { return connected.Load() == numConns })
	// Wait until every sender is blocked.
	eventually(t, func() bool {
		n := sends.Load()
		time.Sleep(300 * time.Millisecond)
		return sends.Load() == n
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	assert.ErrorIs(t, srv.Stop(ctx), context.Canceled)
	assert.Less(t, time.Since(start), wsCloseFrameTimeout)

	senders.Wait()
}

func TestServerStopAfterRestartWaitsForPreviousConnectionClose(t *testing.T) {
	var connected, closing, closed atomic.Bool
	release := make(chan struct{})
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) { connected.Store(true) },
				OnConnectionClose: func(conn types.Connection) {
					closing.Store(true)
					<-release
					closed.Store(true)
				},
			}}
		},
	}
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()
	eventually(t, func() bool { return connected.Load() })

	// The first Stop times out while OnConnectionClose is blocked.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, srv.Stop(ctx), context.DeadlineExceeded)
	eventually(t, func() bool { return closing.Load() })

	settings.ListenEndpoint = testhelpers.GetAvailableLocalAddress()
	require.NoError(t, srv.Start(*settings))

	stopped := make(chan bool)
	go func() {
		assert.NoError(t, srv.Stop(context.Background()))
		stopped <- closed.Load()
	}()
	select {
	case <-stopped:
		close(release)
		t.Fatal("Stop returned while OnConnectionClose of a connection from before the restart was still running")
	case <-time.After(time.Second):
	}
	close(release)
	assert.True(t, <-stopped)
}

func TestServerAddrWithNonZeroPort(t *testing.T) {
	srv := New(&sharedinternal.NopLogger{})
	require.NotNil(t, srv)

	// Nil if not started
	assert.Nil(t, srv.Addr())

	addr := testhelpers.GetAvailableLocalAddress()

	err := srv.Start(StartSettings{
		ListenEndpoint: addr,
		ListenPath:     "/",
	})
	assert.NoError(t, err)

	assert.Equal(t, addr, srv.Addr().String())

	err = srv.Stop(context.Background())
	assert.NoError(t, err)
}

func TestServerAddrWithZeroPort(t *testing.T) {
	srv := New(&sharedinternal.NopLogger{})
	require.NotNil(t, srv)

	// Nil if not started
	assert.Nil(t, srv.Addr())

	err := srv.Start(StartSettings{
		ListenEndpoint: "127.0.0.1:0",
		ListenPath:     "/",
	})
	assert.NoError(t, err)

	// should be listening on an non-zero ephemeral port
	assert.NotEqual(t, "127.0.0.1:0", srv.Addr().String())
	assert.Regexp(t, `^127.0.0.1:\d+`, srv.Addr().String())

	err = srv.Stop(context.Background())
	assert.NoError(t, err)
}

func TestServerStartRejectConnection(t *testing.T) {
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			// Reject the incoming HTTP connection.
			return types.ConnectionResponse{
				Accept:             false,
				HTTPStatusCode:     503,
				HTTPResponseHeader: map[string]string{"Retry-After": "30"},
			}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Try to connect to the Server.
	conn, resp, err := dialClient(settings)

	// Verify that the connection is rejected and rejection data is available to the client.
	assert.Nil(t, conn)
	assert.Error(t, err)
	assert.EqualValues(t, 503, resp.StatusCode)
	assert.EqualValues(t, "30", resp.Header.Get("Retry-After"))
}

func eventually(t *testing.T, f func() bool) {
	assert.Eventually(t, f, 5*time.Second, 10*time.Millisecond)
}

func decompressGzip(data io.Reader) ([]byte, error) {
	r, err := gzip.NewReader(data)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func TestServerStartAcceptConnection(t *testing.T) {
	connectedCalled := int32(0)
	connectionCloseCalled := int32(0)
	var srvConn types.Connection
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					srvConn = conn
					atomic.StoreInt32(&connectedCalled, 1)
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&connectionCloseCalled, 1)
					assert.EqualValues(t, srvConn, conn)
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Connect to the Server.
	conn, resp, err := dialClient(settings)

	// Verify that the connection is successful.
	assert.NoError(t, err)
	assert.NotNil(t, conn)
	require.NotNil(t, resp)
	assert.EqualValues(t, 101, resp.StatusCode)
	eventually(t, func() bool { return atomic.LoadInt32(&connectedCalled) == 1 })
	assert.True(t, atomic.LoadInt32(&connectionCloseCalled) == 0)

	// Verify that the RemoteAddr is correct.
	require.Equal(t, conn.LocalAddr().String(), srvConn.Connection().RemoteAddr().String())

	// Close the connection from client side.
	conn.Close()

	// Verify that the Server receives the closing notification.
	eventually(t, func() bool { return atomic.LoadInt32(&connectionCloseCalled) == 1 })
}

func TestDisconnectHttpConnection(t *testing.T) {
	// Verify Disconnect() results with Invalid HTTP Connection error
	err := httpConnection{}.Disconnect()
	assert.Error(t, err)
	assert.Equal(t, ErrInvalidHTTPConnection, err)
}

func TestDisconnectClientWSConnection(t *testing.T) {
	connectionCloseCalled := int32(0)
	callback := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&connectionCloseCalled, 1)
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{Callbacks: callback}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Connect to the Server.
	conn, _, err := dialClient(settings)

	// Verify that the connection is successful.
	assert.NoError(t, err)
	assert.True(t, atomic.LoadInt32(&connectionCloseCalled) == 0)

	// Close connection from client side
	clientConn := newWSConnection(conn, sharedinternal.DefaultMaxMessageSize, false)
	err = clientConn.Disconnect()
	assert.NoError(t, err)

	// Verify connection disconnected from server side
	eventually(t, func() bool { return atomic.LoadInt32(&connectionCloseCalled) == 1 })
	// Waiting for wsConnection to fail ReadMessage() over a Disconnected communication
	eventually(t, func() bool {
		_, _, err := conn.ReadMessage()
		return err != nil
	})
}

// testLogger is a struct that adapts a *zap.Logger to opamp-go's Logger interface.
type testLogger struct {
	errorLogs []string
	debugLogs []string
}

func newTestLogger() *testLogger {
	return &testLogger{
		errorLogs: []string{},
		debugLogs: []string{},
	}
}

func (o *testLogger) Debugf(_ context.Context, format string, v ...any) {
	log := fmt.Sprintf(format, v...)
	o.debugLogs = append(o.debugLogs, fmt.Sprintf("Debugf: %s\n", log))
}

func (o *testLogger) Errorf(_ context.Context, format string, v ...any) {
	log := fmt.Sprintf(format, v...)
	o.errorLogs = append(o.errorLogs, fmt.Sprintf("Errorf: %s\n", log))
}

func TestDisconnectServerWSConnection(t *testing.T) {
	connectionCloseCalled := int32(0)
	var serverConn types.Connection
	connReady := make(chan struct{}) // Channel to signal when serverConn is assigned
	callback := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					serverConn = conn
					close(connReady)
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&connectionCloseCalled, 1)
				},
			}}
		},
	}

	// Start a Server.
	logger := newTestLogger()
	settings := &StartSettings{Settings: Settings{Callbacks: callback}}
	srv := startServerWithLogger(t, settings, logger)
	defer srv.Stop(context.Background())

	// Connect to the Server.
	conn, _, err := dialClient(settings)

	// Verify that the connection is successful.
	assert.NoError(t, err)
	assert.True(t, atomic.LoadInt32(&connectionCloseCalled) == 0)

	// Wait for serverConn to be assigned
	<-connReady

	// Close connection from server side
	serverConn.Disconnect()

	// Verify connection disconnected from server side
	eventually(t, func() bool { return atomic.LoadInt32(&connectionCloseCalled) == 1 })
	// Waiting for wsConnection to fail ReadMessage() over a Disconnected communication
	eventually(t, func() bool {
		_, _, err := conn.ReadMessage()
		return err != nil
	})

	// We expect exactly one debug log
	require.Equal(t, 1, len(logger.debugLogs))
}

var testInstanceUid = []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 0, 1, 2, 3, 4, 5, 6}

func TestServerReceiveSendMessage(t *testing.T) {
	var rcvMsg atomic.Value
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					// Remember received message.
					rcvMsg.Store(message)

					// Send a response.
					response := protobufs.ServerToAgent{
						InstanceUid:  message.InstanceUid,
						Capabilities: uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus),
					}
					return &response
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{
		Callbacks:          callbacks,
		CustomCapabilities: []string{"local.test.capability"},
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Connect using a WebSocket client.
	conn, _, _ := dialClient(settings)
	require.NotNil(t, conn)
	defer conn.Close()

	// Send a message to the Server.
	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	bytes, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	err = conn.WriteMessage(websocket.BinaryMessage, bytes)
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })
	assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

	// Read Server's response.
	mt, bytes, err := conn.ReadMessage()
	require.NoError(t, err)
	require.EqualValues(t, websocket.BinaryMessage, mt)

	// Decode the response.

	// Must start with a zero byte header until the end of grace period that ends Feb 1, 2023.
	require.EqualValues(t, 0, bytes[0])

	var response protobufs.ServerToAgent
	err = sharedinternal.DecodeWSMessage(bytes, &response)
	require.NoError(t, err)

	// Verify the response.
	assert.EqualValues(t, sendMsg.InstanceUid, response.InstanceUid)
	assert.EqualValues(t, protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus, response.Capabilities)
	assert.EqualValues(t, settings.CustomCapabilities, response.CustomCapabilities.Capabilities)
}

func TestServerReceiveSendErrorMessage(t *testing.T) {
	var rcvMsg atomic.Value
	type ErrorInfo struct {
		mt      int
		msgByte []byte
		err     error
	}
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnReadMessageError: func(conn types.Connection, mt int, msgByte []byte, err error) {
					rcvMsg.Store(ErrorInfo{
						mt:      mt,
						msgByte: msgByte,
						err:     err,
					})
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{
		Callbacks:          callbacks,
		CustomCapabilities: []string{"local.test.capability"},
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Connect using a WebSocket client.
	conn, _, _ := dialClient(settings)
	require.NotNil(t, conn)
	defer conn.Close()

	// Send an invalid message to the Server. This should result in calling OnReadMessageError().
	err := conn.WriteMessage(websocket.TextMessage, []byte("abc"))
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })
	errInfo := rcvMsg.Load().(ErrorInfo)
	assert.EqualValues(t, websocket.TextMessage, errInfo.mt)
	assert.EqualValues(t, []byte("abc"), errInfo.msgByte)
	assert.NotNil(t, errInfo.err)
}

func TestServerWebSocketRequestMessageSizeLimit(t *testing.T) {
	var onMessageCalled atomic.Bool
	var onReadMessageErrorCalled atomic.Bool
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					onMessageCalled.Store(true)
					return nil
				},
				OnReadMessageError: func(conn types.Connection, mt int, msgByte []byte, err error) {
					onReadMessageErrorCalled.Store(true)
				},
			}}
		},
	}

	settings := &StartSettings{Settings: Settings{
		Callbacks:      callbacks,
		MaxMessageSize: 1,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()

	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	b, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, b))

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err = conn.ReadMessage()
	require.Error(t, err)
	assert.True(t, websocket.IsCloseError(err, websocket.CloseMessageTooBig), "expected close 1009, got %v", err)
	assert.False(t, onMessageCalled.Load(), "oversized request must fail before OnMessage")
	eventually(t, onReadMessageErrorCalled.Load)
}

func TestServerOnMessageResponseError(t *testing.T) {
	var conn *websocket.Conn
	var rcvMsg atomic.Value
	var onMessageResponseErrorCalled atomic.Bool
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					// Remember received message.
					rcvMsg.Store(message)

					// Create a response.
					response := protobufs.ServerToAgent{
						InstanceUid:  message.InstanceUid,
						Capabilities: uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus),
					}

					// Close connection to trigger OnMessageResponseError.
					conn.Disconnect()
					return &response
				},
				OnMessageResponseError: func(conn types.Connection, response *protobufs.ServerToAgent, err error) {
					onMessageResponseErrorCalled.Store(true)
				},
			}}
		},
	}

	settings := &StartSettings{Settings: Settings{
		Callbacks:          callbacks,
		CustomCapabilities: []string{"local.test.capability"},
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Connect using a WebSocket client.
	conn, _, _ = dialClient(settings)
	require.NotNil(t, conn)
	defer conn.Close()

	// Send a message to the Server.
	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	bytes, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	err = conn.WriteMessage(websocket.BinaryMessage, bytes)
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })
	assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

	// Wait until OnMessageResponseError is called and verify it was called.
	eventually(t, func() bool { return onMessageResponseErrorCalled.Load() })
	assert.True(t, onMessageResponseErrorCalled.Load())
}

func TestServerWebSocketResponseMessageSizeLimit(t *testing.T) {
	var onMessageResponseErrorCalled atomic.Bool
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					return &protobufs.ServerToAgent{
						RemoteConfig: &protobufs.AgentRemoteConfig{
							Config: &protobufs.AgentConfigMap{
								ConfigMap: map[string]*protobufs.AgentConfigObject{
									"": {Body: []byte("too large")},
								},
							},
						},
					}
				},
				OnMessageResponseError: func(conn types.Connection, message *protobufs.ServerToAgent, err error) {
					onMessageResponseErrorCalled.Store(true)
				},
			}}
		},
	}

	settings := &StartSettings{Settings: Settings{
		Callbacks:      callbacks,
		MaxMessageSize: 1,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, nil))
	eventually(t, onMessageResponseErrorCalled.Load)
}

func TestServerReceiveSendMessageWithCompression(t *testing.T) {
	// Use highly compressible config body.
	uncompressedCfg := []byte(strings.Repeat("test", 10000))
	tests := []bool{false, true}
	for _, withCompression := range tests {
		t.Run(fmt.Sprintf("%v", withCompression), func(t *testing.T) {
			var rcvMsg atomic.Value
			callbacks := types.Callbacks{
				OnConnecting: func(request *http.Request) types.ConnectionResponse {
					return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
						OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
							// Remember received message.
							rcvMsg.Store(message)

							// Send a response.
							response := protobufs.ServerToAgent{
								InstanceUid:  message.InstanceUid,
								Capabilities: uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus),
								RemoteConfig: &protobufs.AgentRemoteConfig{
									Config: &protobufs.AgentConfigMap{
										ConfigMap: map[string]*protobufs.AgentConfigObject{
											"": {Body: uncompressedCfg},
										},
									},
								},
							}
							return &response
						},
					}}
				},
			}

			// Start a Server.
			settings := &StartSettings{Settings: Settings{Callbacks: callbacks, EnableCompression: withCompression}}
			srv := startServer(t, settings)
			defer srv.Stop(context.Background())

			// We use a transparent TCP proxy to be able to count the actual bytes transferred so that
			// we can test the number of actual bytes vs number of expected bytes with and without compression.
			proxy := testhelpers.NewProxy(settings.ListenEndpoint)
			require.NoError(t, proxy.Start())
			defer proxy.Stop()

			serverSettings := *settings
			serverSettings.ListenEndpoint = proxy.IncomingEndpoint()
			// Connect using a WebSocket client.
			conn, _, _ := dialClient(&serverSettings)
			require.NotNil(t, conn)
			defer conn.Close()

			// Send a message to the Server.
			sendMsg := protobufs.AgentToServer{
				InstanceUid: testInstanceUid,
				EffectiveConfig: &protobufs.EffectiveConfig{
					ConfigMap: &protobufs.AgentConfigMap{
						ConfigMap: map[string]*protobufs.AgentConfigObject{
							"": {Body: uncompressedCfg},
						},
					},
				},
			}
			bytes, err := proto.Marshal(&sendMsg)
			require.NoError(t, err)
			err = conn.WriteMessage(websocket.BinaryMessage, bytes)
			require.NoError(t, err)

			// Wait until Server receives the message.
			eventually(t, func() bool { return rcvMsg.Load() != nil })
			assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

			// Read Server's response.
			mt, bytes, err := conn.ReadMessage()
			require.NoError(t, err)
			require.EqualValues(t, websocket.BinaryMessage, mt)

			// Decode the response.

			// Must start with a zero byte header until the end of grace period that ends Feb 1, 2023.
			require.EqualValues(t, 0, bytes[0])

			var response protobufs.ServerToAgent
			err = sharedinternal.DecodeWSMessage(bytes, &response)
			require.NoError(t, err)

			fmt.Printf("sent %d, received %d\n", proxy.ClientToServerBytes(), proxy.ServerToClientBytes())

			// Verify the response.
			assert.EqualValues(t, sendMsg.InstanceUid, response.InstanceUid)
			assert.EqualValues(t, protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus, response.Capabilities)
			if withCompression {
				// With compression the entire bytes exchanged should be less than the config body.
				// This is only possible if there is any compression happening.
				assert.Less(t, proxy.ClientToServerBytes(), len(uncompressedCfg))
				assert.Less(t, proxy.ServerToClientBytes(), len(uncompressedCfg))
			} else {
				// Without compression the entire bytes exchanged should be more than the config body.
				assert.Greater(t, proxy.ClientToServerBytes(), len(uncompressedCfg))
				assert.Greater(t, proxy.ServerToClientBytes(), len(uncompressedCfg))
			}
		})
	}
}

func TestServerReceiveSendMessagePlainHTTP(t *testing.T) {
	var rcvMsg atomic.Value
	var onConnectedCalled, onCloseCalled int32
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					atomic.StoreInt32(&onConnectedCalled, 1)
				},
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					// Remember received message.
					rcvMsg.Store(message)

					// Send a response.
					response := protobufs.ServerToAgent{
						InstanceUid:  message.InstanceUid,
						Capabilities: uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus),
					}
					return &response
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&onCloseCalled, 1)
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{
		Callbacks:          callbacks,
		CustomCapabilities: []string{"local.test.capability"},
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Send a message to the Server.
	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	b, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	resp, err := http.Post("http://"+settings.ListenEndpoint+settings.ListenPath, contentTypeProtobuf, bytes.NewReader(b))
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })
	assert.True(t, atomic.LoadInt32(&onConnectedCalled) == 1)

	// Verify the received message is what was sent.
	assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

	// Read Server's response.
	b, err = io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.EqualValues(t, http.StatusOK, resp.StatusCode)
	assert.EqualValues(t, contentTypeProtobuf, resp.Header.Get(headerContentType))

	// Decode the response.
	var response protobufs.ServerToAgent
	err = proto.Unmarshal(b, &response)
	require.NoError(t, err)

	// Verify the response.
	assert.EqualValues(t, sendMsg.InstanceUid, response.InstanceUid)
	assert.EqualValues(t, protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus, response.Capabilities)
	assert.EqualValues(t, settings.CustomCapabilities, response.CustomCapabilities.Capabilities)

	eventually(t, func() bool { return atomic.LoadInt32(&onCloseCalled) == 1 })
}

func TestServerPlainHTTPRequestBodySizeLimit(t *testing.T) {
	var onMessageCalled atomic.Bool
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					onMessageCalled.Store(true)
					return nil
				},
			}}
		},
	}

	settings := &StartSettings{Settings: Settings{
		Callbacks:      callbacks,
		MaxMessageSize: 1,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	b, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	b, err = srv.compressGzip(b)
	require.NoError(t, err)

	req, err := http.NewRequest("POST", "http://"+settings.ListenEndpoint+settings.ListenPath, bytes.NewReader(b))
	require.NoError(t, err)
	req.Header.Set(headerContentType, contentTypeProtobuf)
	req.Header.Set(headerContentEncoding, contentEncodingGzip)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	assert.False(t, onMessageCalled.Load(), "oversized request must fail before OnMessage")
}

func TestServerPlainHTTPResponseBodySizeLimit(t *testing.T) {
	var onMessageResponseErrorCalled atomic.Bool
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					return &protobufs.ServerToAgent{
						RemoteConfig: &protobufs.AgentRemoteConfig{
							Config: &protobufs.AgentConfigMap{
								ConfigMap: map[string]*protobufs.AgentConfigObject{
									"": {Body: []byte("too large")},
								},
							},
						},
					}
				},
				OnMessageResponseError: func(conn types.Connection, message *protobufs.ServerToAgent, err error) {
					onMessageResponseErrorCalled.Store(true)
				},
			}}
		},
	}

	settings := &StartSettings{Settings: Settings{
		Callbacks:      callbacks,
		MaxMessageSize: 1,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	resp, err := http.Post("http://"+settings.ListenEndpoint+settings.ListenPath, contentTypeProtobuf, bytes.NewReader(nil))
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.True(t, onMessageResponseErrorCalled.Load(), "oversized response must be reported")
}

func TestServerAttachAcceptConnection(t *testing.T) {
	connectedCalled := int32(0)
	connectionCloseCalled := int32(0)
	var srvConn types.Connection
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					atomic.StoreInt32(&connectedCalled, 1)
					srvConn = conn
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&connectionCloseCalled, 1)
					assert.EqualValues(t, srvConn, conn)
				},
			}}
		},
	}

	// Prepare to attach OpAMP Server to an HTTP Server created separately.
	settings := Settings{Callbacks: callbacks}
	srv := New(&sharedinternal.NopLogger{})
	require.NotNil(t, srv)
	handlerFunc, _, err := srv.Attach(settings)
	require.NoError(t, err)

	// Create an HTTP Server and make it handle OpAMP connections.
	mux := http.NewServeMux()
	path := "/opamppath"
	mux.HandleFunc(path, handlerFunc)
	hs := httptest.NewServer(mux)
	defer hs.Close()

	// Connect using WebSocket client.
	srvUrl := "ws://" + hs.Listener.Addr().String() + path
	conn, resp, err := websocket.DefaultDialer.Dial(srvUrl, nil)

	// Verify that connection is successful.
	assert.NoError(t, err)
	assert.NotNil(t, conn)
	assert.EqualValues(t, 101, resp.StatusCode)
	eventually(t, func() bool { return atomic.LoadInt32(&connectedCalled) == 1 })
	assert.True(t, atomic.LoadInt32(&connectionCloseCalled) == 0)

	conn.Close()
	eventually(t, func() bool { return atomic.LoadInt32(&connectionCloseCalled) == 1 })
}

func TestServerAttachRejectsWebSocketAfterStop(t *testing.T) {
	customRetryAfter := 5 * time.Second
	zero := time.Duration(0)
	tests := []struct {
		name              string
		stoppedRetryAfter *time.Duration
		wantRetryAfter    []string
	}{
		{name: "default", wantRetryAfter: []string{"30"}},
		{name: "custom", stoppedRetryAfter: &customRetryAfter, wantRetryAfter: []string{"5"}},
		{name: "zero omits header", stoppedRetryAfter: &zero},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var connected atomic.Bool
			callbacks := types.Callbacks{
				OnConnecting: func(request *http.Request) types.ConnectionResponse {
					return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
						OnConnected: func(ctx context.Context, conn types.Connection) { connected.Store(true) },
					}}
				},
			}
			srv := New(&sharedinternal.NopLogger{})
			handlerFunc, _, err := srv.Attach(Settings{Callbacks: callbacks, StoppedRetryAfter: tt.stoppedRetryAfter})
			require.NoError(t, err)
			hs := httptest.NewServer(http.HandlerFunc(handlerFunc))
			defer hs.Close()
			srvUrl := "ws://" + hs.Listener.Addr().String()

			conn, _, err := websocket.DefaultDialer.Dial(srvUrl, nil)
			require.NoError(t, err)
			defer conn.Close()
			eventually(t, func() bool { return connected.Load() })

			require.NoError(t, srv.Stop(context.Background()))

			// The open connection gets a close frame.
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, _, err = conn.ReadMessage()
			assert.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "got %v", err)

			// The embedding server still routes requests here; they are refused
			// before the upgrade.
			_, resp, err := websocket.DefaultDialer.Dial(srvUrl, nil)
			require.ErrorIs(t, err, websocket.ErrBadHandshake)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			assert.Equal(t, tt.wantRetryAfter, resp.Header.Values("Retry-After"))
		})
	}
}

func TestStoppedRetryAfterHeader(t *testing.T) {
	d := func(v time.Duration) *time.Duration { return &v }
	tests := []struct {
		in   *time.Duration
		want string
	}{
		{in: nil, want: "30"},
		{in: d(time.Nanosecond), want: "1"},
		{in: d(1500 * time.Millisecond), want: "2"},
		{in: d(2 * time.Second), want: "2"},
		{in: d(0), want: ""},
		{in: d(-time.Second), want: ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, stoppedRetryAfterHeader(tt.in), "in=%v", tt.in)
	}
}

func TestServerAttachSendMessagePlainHTTP(t *testing.T) {
	connectedCalled := int32(0)
	connectionCloseCalled := int32(0)
	var rcvMsg atomic.Value

	var srvConn types.Connection
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					atomic.StoreInt32(&connectedCalled, 1)
					srvConn = conn
				},
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					// Remember received message.
					rcvMsg.Store(message)

					// Send a response.
					response := protobufs.ServerToAgent{
						InstanceUid:  message.InstanceUid,
						Capabilities: uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus),
					}
					return &response
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&connectionCloseCalled, 1)
					assert.EqualValues(t, srvConn, conn)
				},
			}}
		},
	}

	// Prepare to attach OpAMP Server to an HTTP Server created separately.
	settings := Settings{Callbacks: callbacks}
	srv := New(&sharedinternal.NopLogger{})
	require.NotNil(t, srv)
	handlerFunc, ContextWithConn, err := srv.Attach(settings)
	require.NoError(t, err)

	// Create an HTTP Server and make it handle OpAMP connections.
	mux := http.NewServeMux()
	path := "/opamppath"
	mux.HandleFunc(path, handlerFunc)
	hs := httptest.NewUnstartedServer(mux)
	hs.Config.ConnContext = ContextWithConn
	hs.Start()
	defer hs.Close()

	// Send a message to the Server.
	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	b, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	resp, err := http.Post("http://"+hs.Listener.Addr().String()+path, contentTypeProtobuf, bytes.NewReader(b))
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })
	assert.True(t, atomic.LoadInt32(&connectedCalled) == 1)

	// Verify the received message is what was sent.
	assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

	// Read Server's response.
	b, err = io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.EqualValues(t, http.StatusOK, resp.StatusCode)
	assert.EqualValues(t, contentTypeProtobuf, resp.Header.Get(headerContentType))

	// Decode the response.
	var response protobufs.ServerToAgent
	err = proto.Unmarshal(b, &response)
	require.NoError(t, err)

	// Verify the response.
	assert.EqualValues(t, sendMsg.InstanceUid, response.InstanceUid)
	assert.EqualValues(t, protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus, response.Capabilities)

	eventually(t, func() bool { return atomic.LoadInt32(&connectionCloseCalled) == 1 })
}

func TestServerHonoursClientRequestContentEncoding(t *testing.T) {
	hc := http.Client{}
	var rcvMsg atomic.Value
	var onConnectedCalled, onCloseCalled int32
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					atomic.StoreInt32(&onConnectedCalled, 1)
				},
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					// Remember received message.
					rcvMsg.Store(message)

					// Send a response.
					response := protobufs.ServerToAgent{
						InstanceUid:  message.InstanceUid,
						Capabilities: uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus),
					}
					return &response
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&onCloseCalled, 1)
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Send a message to the Server.
	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	b, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)

	// gzip compress the request payload
	b, err = srv.compressGzip(b)
	require.NoError(t, err)

	req, err := http.NewRequest("POST", "http://"+settings.ListenEndpoint+settings.ListenPath, bytes.NewReader(b))
	require.NoError(t, err)
	req.Header.Set(headerContentType, contentTypeProtobuf)
	req.Header.Set(headerContentEncoding, contentEncodingGzip)
	resp, err := hc.Do(req)
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })
	assert.True(t, atomic.LoadInt32(&onConnectedCalled) == 1)

	// Verify the received message is what was sent.
	assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

	// Read Server's response.
	b, err = io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.EqualValues(t, http.StatusOK, resp.StatusCode)
	assert.EqualValues(t, contentTypeProtobuf, resp.Header.Get(headerContentType))

	// Decode the response.
	var response protobufs.ServerToAgent
	err = proto.Unmarshal(b, &response)
	require.NoError(t, err)

	// Verify the response.
	assert.EqualValues(t, sendMsg.InstanceUid, response.InstanceUid)
	assert.EqualValues(t, protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus, response.Capabilities)

	eventually(t, func() bool { return atomic.LoadInt32(&onCloseCalled) == 1 })
}

func TestServerHonoursAcceptEncoding(t *testing.T) {
	hc := http.Client{}
	var rcvMsg atomic.Value
	var onConnectedCalled, onCloseCalled int32
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					atomic.StoreInt32(&onConnectedCalled, 1)
				},
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					// Remember received message.
					rcvMsg.Store(message)

					// Send a response.
					response := protobufs.ServerToAgent{
						InstanceUid:  message.InstanceUid,
						Capabilities: uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus),
					}
					return &response
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&onCloseCalled, 1)
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Send a message to the Server.
	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	b, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	req, err := http.NewRequest("POST", "http://"+settings.ListenEndpoint+settings.ListenPath, bytes.NewReader(b))
	require.NoError(t, err)
	req.Header.Set(headerContentType, contentTypeProtobuf)
	req.Header.Set(headerAcceptEncoding, contentEncodingGzip)
	resp, err := hc.Do(req)
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })
	assert.True(t, atomic.LoadInt32(&onConnectedCalled) == 1)

	// Verify the received message is what was sent.
	assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

	// Decompress the gzip response
	b, err = decompressGzip(resp.Body)
	require.NoError(t, err)

	assert.EqualValues(t, http.StatusOK, resp.StatusCode)
	assert.EqualValues(t, contentTypeProtobuf, resp.Header.Get(headerContentType))

	// Decode the response.
	var response protobufs.ServerToAgent
	err = proto.Unmarshal(b, &response)
	require.NoError(t, err)

	// Verify the response.
	assert.EqualValues(t, sendMsg.InstanceUid, response.InstanceUid)
	assert.EqualValues(t, protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus, response.Capabilities)

	eventually(t, func() bool { return atomic.LoadInt32(&onCloseCalled) == 1 })
}

func TestDecodeMessage(t *testing.T) {
	msgsToTest := []*protobufs.AgentToServer{
		{}, // Empty message
		{
			InstanceUid: testInstanceUid,
			SequenceNum: 123,
		},
	}

	// Try with and without header byte. This is only necessary until the
	// end of grace period that ends Feb 1, 2023. After that the header is
	// no longer optional.
	withHeaderTests := []bool{false, true}

	for _, msg := range msgsToTest {
		for _, withHeader := range withHeaderTests {
			bytes, err := proto.Marshal(msg)
			require.NoError(t, err)

			if withHeader {
				// Prepend zero header byte.
				bytes = append([]byte{0}, bytes...)
			}

			var decoded protobufs.AgentToServer
			err = sharedinternal.DecodeWSMessage(bytes, &decoded)
			require.NoError(t, err)

			assert.True(t, proto.Equal(msg, &decoded))
		}
	}
}

func TestConnectionAllowsConcurrentWrites(t *testing.T) {
	ch := make(chan struct{})
	srvConnVal := atomic.Value{}
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					srvConnVal.Store(conn)
					ch <- struct{}{}
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Connect to the Server.
	conn, _, err := dialClient(settings)

	// Verify that the connection is successful.
	assert.NoError(t, err)
	assert.NotNil(t, conn)

	defer conn.Close()

	timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)

	select {
	case <-timeout.Done():
		t.Error("Client failed to connect before timeout")
	case <-ch:
	}

	cancel()

	srvConn := srvConnVal.Load().(types.Connection)
	for i := 0; i < 20; i++ {
		go func() {
			defer func() {
				if recover() != nil {
					require.Fail(t, "Sending to client panicked")
				}
			}()

			srvConn.Send(context.Background(), &protobufs.ServerToAgent{})
		}()
	}
}

func TestServerCallsHTTPMiddlewareOverWebsocket(t *testing.T) {
	middlewareCalled := int32(0)

	testHTTPMiddleware := func(handler http.Handler) http.Handler {
		return http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&middlewareCalled, 1)
				handler.ServeHTTP(w, r)
			},
		)
	}

	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{
				Accept:              true,
				ConnectionCallbacks: types.ConnectionCallbacks{},
			}
		},
	}

	// Start a Server
	settings := &StartSettings{
		HTTPMiddleware: testHTTPMiddleware,
		Settings:       Settings{Callbacks: callbacks},
	}
	srv := startServer(t, settings)
	defer func() {
		err := srv.Stop(context.Background())
		assert.NoError(t, err)
	}()

	// Connect to the server, ensuring successful connection
	conn, resp, err := dialClient(settings)
	assert.NoError(t, err)
	assert.NotNil(t, conn)
	require.NotNil(t, resp)
	assert.EqualValues(t, 101, resp.StatusCode)

	// Verify middleware was called once for the websocket connection
	eventually(t, func() bool { return atomic.LoadInt32(&middlewareCalled) == int32(1) })
	assert.Equal(t, int32(1), atomic.LoadInt32(&middlewareCalled))
}

func TestServerCallsHTTPMiddlewareOverHTTP(t *testing.T) {
	middlewareCalled := int32(0)

	testHTTPMiddleware := func(handler http.Handler) http.Handler {
		return http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&middlewareCalled, 1)
				handler.ServeHTTP(w, r)
			},
		)
	}

	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{
				Accept:              true,
				ConnectionCallbacks: types.ConnectionCallbacks{},
			}
		},
	}

	// Start a Server
	settings := &StartSettings{
		HTTPMiddleware: testHTTPMiddleware,
		Settings:       Settings{Callbacks: callbacks},
	}
	srv := startServer(t, settings)
	defer func() {
		err := srv.Stop(context.Background())
		assert.NoError(t, err)
	}()

	// Send an AgentToServer message to the Server
	sendMsg1 := protobufs.AgentToServer{InstanceUid: []byte("0123456789123456")}
	serializedProtoBytes1, err := proto.Marshal(&sendMsg1)
	require.NoError(t, err)
	resp, err := http.Post(
		"http://"+settings.ListenEndpoint+settings.ListenPath,
		contentTypeProtobuf,
		bytes.NewReader(serializedProtoBytes1),
	)
	require.NoError(t, err)
	resp.Body.Close()

	// Send another AgentToServer message to the Server
	sendMsg2 := protobufs.AgentToServer{InstanceUid: []byte("0123456789000000")}
	serializedProtoBytes2, err := proto.Marshal(&sendMsg2)
	require.NoError(t, err)
	resp, err = http.Post(
		"http://"+settings.ListenEndpoint+settings.ListenPath,
		contentTypeProtobuf,
		bytes.NewReader(serializedProtoBytes2),
	)
	require.NoError(t, err)
	resp.Body.Close()

	// Verify middleware was triggered for each HTTP call
	eventually(t, func() bool { return atomic.LoadInt32(&middlewareCalled) == int32(2) })
	assert.Equal(t, int32(2), atomic.LoadInt32(&middlewareCalled))
}

func BenchmarkSendToClient(b *testing.B) {
	clientConnections := []*websocket.Conn{}
	serverConnections := []types.Connection{}
	srvConnectionsMutex := sync.Mutex{}
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					srvConnectionsMutex.Lock()
					serverConnections = append(serverConnections, conn)
					srvConnectionsMutex.Unlock()
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{
		Settings:       Settings{Callbacks: callbacks},
		ListenEndpoint: testhelpers.GetAvailableLocalAddress(),
		ListenPath:     "/",
	}
	srv := New(&sharedinternal.NopLogger{})
	err := srv.Start(*settings)
	if err != nil {
		b.Error(err)
	}

	defer srv.Stop(context.Background())

	for i := 0; i < b.N; i++ {
		conn, resp, err := dialClient(settings)

		if err != nil || resp == nil || conn == nil {
			b.Error("Could not establish connection:", err)
		}

		clientConnections = append(clientConnections, conn)
	}

	timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)

	select {
	case <-timeout.Done():
		b.Error("Connections failed to establish in time")
	default:
		if len(serverConnections) == b.N {
			break
		}
	}

	cancel()

	for _, conn := range serverConnections {
		err := conn.Send(context.Background(), &protobufs.ServerToAgent{})
		if err != nil {
			b.Error(err)
		}
	}

	for _, conn := range clientConnections {
		conn.Close()
	}
}

func TestServerNotResponse(t *testing.T) {
	var (
		rcvMsg  atomic.Value
		srvConn atomic.Value
	)
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					srvConn.Store(conn.Connection())
					// Remember received message.
					rcvMsg.Store(message)
					return nil
				},
			}}
		},
	}

	// Start a Server.
	settings := &StartSettings{Settings: Settings{
		Callbacks: callbacks,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Test HTTP Request
	// Send a message to the Server.
	sendMsg := protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
	}
	b, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	resp, err := http.Post("http://"+settings.ListenEndpoint+settings.ListenPath, contentTypeProtobuf, bytes.NewReader(b))
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })

	// Verify the received message is what was sent.
	assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

	// Read Server's response.
	b, err = io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.EqualValues(t, http.StatusOK, resp.StatusCode)
	assert.EqualValues(t, contentTypeProtobuf, resp.Header.Get(headerContentType))

	// Decode the response.
	var response protobufs.ServerToAgent
	err = proto.Unmarshal(b, &response)
	require.NoError(t, err)

	// Verify the response.
	assert.EqualValues(t, sendMsg.InstanceUid, response.InstanceUid)

	// Test WebSocket
	// Reset state from the HTTP phase so the checks below
	// actually wait for the WebSocket message to arrive.
	rcvMsg.Store((*protobufs.AgentToServer)(nil))

	// Connect using a WebSocket client.
	conn, _, _ := dialClient(settings)
	require.NotNil(t, conn)
	defer conn.Close()

	testInstanceUid2 := []byte{9, 8, 7, 6, 5, 4, 3, 2, 1, 0, 1, 2, 3, 4, 5, 6}
	// Send a message to the Server.
	sendMsg = protobufs.AgentToServer{
		InstanceUid: testInstanceUid2,
	}
	bytes, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	err = conn.WriteMessage(websocket.BinaryMessage, bytes)
	require.NoError(t, err)

	// Wait until Server receives the WebSocket message.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		msg, ok := rcvMsg.Load().(*protobufs.AgentToServer)
		assert.True(c, ok, "rcvMsg is not type *protobufs.AgentToServer")
		assert.NotNil(c, msg)
		assert.True(c, proto.Equal(msg, &sendMsg), "message contents mismatch")
	}, 5*time.Second, 10*time.Millisecond, "server did not receive message")
	require.NoError(t, srvConn.Load().(net.Conn).Close())

	// Read Server's response.
	_, _, err = conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseAbnormalClosure))
}

func TestServerTLS(t *testing.T) {
	var rcvMsg atomic.Value
	var onConnectedCalled, onCloseCalled int32
	callbacks := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnected: func(ctx context.Context, conn types.Connection) {
					atomic.StoreInt32(&onConnectedCalled, 1)
				},
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					// Remember received message.
					rcvMsg.Store(message)

					// Send a response.
					response := protobufs.ServerToAgent{
						InstanceUid:  message.InstanceUid,
						Capabilities: uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus),
					}
					return &response
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&onCloseCalled, 1)
				},
			}}
		},
	}

	ca := testcerts.NewCA()
	kp, err := ca.NewKeyPair("localhost")
	require.NoError(t, err)

	srvTLSConfig, err := kp.ConfigureTLSConfig(ca.GenerateTLSConfig())
	require.NoError(t, err)

	// Start a Server.
	settings := &StartSettings{Settings: Settings{Callbacks: callbacks}, TLSConfig: srvTLSConfig}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// Send a message to the Server.
	sendMsg := protobufs.AgentToServer{
		InstanceUid: []byte("12345678"),
	}
	b, err := proto.Marshal(&sendMsg)
	require.NoError(t, err)
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	hc := &http.Client{Transport: tr}
	resp, err := hc.Post("https://"+settings.ListenEndpoint+settings.ListenPath, contentTypeProtobuf, bytes.NewReader(b))
	require.NoError(t, err)

	// Wait until Server receives the message.
	eventually(t, func() bool { return rcvMsg.Load() != nil })
	assert.True(t, atomic.LoadInt32(&onConnectedCalled) == 1)

	// Verify the received message is what was sent.
	assert.True(t, proto.Equal(rcvMsg.Load().(proto.Message), &sendMsg))

	// Read Server's response.
	b, err = io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.EqualValues(t, http.StatusOK, resp.StatusCode)
	assert.EqualValues(t, contentTypeProtobuf, resp.Header.Get(headerContentType))

	// Decode the response.
	var response protobufs.ServerToAgent
	err = proto.Unmarshal(b, &response)
	require.NoError(t, err)

	// Verify the response.
	assert.EqualValues(t, sendMsg.InstanceUid, response.InstanceUid)
	assert.EqualValues(t, protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus, response.Capabilities)

	eventually(t, func() bool { return atomic.LoadInt32(&onCloseCalled) == 1 })
}

func BenchmarkCompressGzip(b *testing.B) {
	input := []byte("Hello, World!")
	s := New(nil)
	b.ResetTimer()
	b.ReportAllocs()

	b.Run("with pool", func(b *testing.B) {
		for range b.N {
			p, err := s.compressGzip(input)
			if p == nil || err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestAcceptsEncoding(t *testing.T) {
	tests := []struct {
		name   string
		header http.Header
		expect bool
	}{{
		name:   "exact match",
		header: http.Header{headerAcceptEncoding: []string{contentEncodingGzip}},
		expect: true,
	}, {
		name:   "matches from list",
		header: http.Header{headerAcceptEncoding: []string{"deflate, gzip"}},
		expect: true,
	}, {
		name:   "matches from header values",
		header: http.Header{headerAcceptEncoding: []string{"deflate", contentEncodingGzip}},
		expect: true,
	}, {
		name:   "matches with params",
		header: http.Header{headerAcceptEncoding: []string{"deflate;q=1.0, gzip;q=0.5"}},
		expect: true,
	}, {
		name:   "matches but disabled with q=0",
		header: http.Header{headerAcceptEncoding: []string{"deflate;q=1.0, gzip;q=0"}},
		expect: false,
	}, {
		name:   "explicitly disabled despite wildcard",
		header: http.Header{headerAcceptEncoding: []string{"gzip;q=0, *;q=1"}},
		expect: false,
	}, {
		name:   "disabled with whitespace",
		header: http.Header{headerAcceptEncoding: []string{"gzip ; q = 0"}},
		expect: false,
	}, {
		name:   "disabled with q=0.0",
		header: http.Header{headerAcceptEncoding: []string{"gzip;q=0.0"}},
		expect: false,
	}, {
		name:   "disabled with multiple params",
		header: http.Header{headerAcceptEncoding: []string{"gzip;level=1;q=0"}},
		expect: false,
	}, {
		name:   "no match",
		header: http.Header{headerAcceptEncoding: []string{"deflate, br"}},
		expect: false,
	}, {
		name:   "wildcard",
		header: http.Header{headerAcceptEncoding: []string{"*"}},
		expect: true,
	}, {
		name:   "case insensitive",
		header: http.Header{headerAcceptEncoding: []string{"GZIP"}},
		expect: true,
	}, {
		name:   "no header",
		header: http.Header{},
		expect: false,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &http.Request{Header: tc.header}

			result := acceptsEncoding(r, contentEncodingGzip)
			assert.Equal(t, tc.expect, result)
		})
	}
}

func TestParseEncoding(t *testing.T) {
	tests := []struct {
		name     string
		val      string
		wantName string
		wantQ    float64
	}{{
		name:     "encoding only defaults q to 1",
		val:      "gzip",
		wantName: "gzip",
		wantQ:    1,
	}, {
		name:     "trims and lowercases name",
		val:      "  GZIP  ",
		wantName: "gzip",
		wantQ:    1,
	}, {
		name:     "parses explicit q value",
		val:      "gzip;q=0.5",
		wantName: "gzip",
		wantQ:    0.5,
	}, {
		name:     "parses q among other params",
		val:      "gzip;level=5;q=0.75",
		wantName: "gzip",
		wantQ:    0.75,
	}, {
		name:     "uses first q when repeated",
		val:      "gzip;q=0.6;q=0.2",
		wantName: "gzip",
		wantQ:    0.6,
	}, {
		name:     "invalid q parses as disallowed",
		val:      "gzip;q=bad",
		wantName: "gzip",
		wantQ:    0,
	}, {
		name:     "out of range q greater than 1 disallowed",
		val:      "gzip;q=1.1",
		wantName: "gzip",
		wantQ:    0,
	}, {
		name:     "out of range q less than 0 disallowed",
		val:      "gzip;q=-0.1",
		wantName: "gzip",
		wantQ:    0,
	}, {
		name:     "supports uppercase q key",
		val:      "gzip;Q=0.4",
		wantName: "gzip",
		wantQ:    0.4,
	}, {
		name:     "ignores malformed params and keeps default q",
		val:      "gzip;foo;bar=baz",
		wantName: "gzip",
		wantQ:    1,
	}, {
		name:     "empty name returns sentinel values",
		val:      " ;q=0.8",
		wantName: "",
		wantQ:    -1,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			name, q := parseEncoding(tc.val)
			assert.Equal(t, tc.wantName, name)
			assert.Equal(t, tc.wantQ, q)
		})
	}
}

func TestServerWebSocketSendsPings(t *testing.T) {
	callback := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true}
		},
	}
	settings := &StartSettings{Settings: Settings{
		Callbacks:             callback,
		WebSocketPingInterval: 20 * time.Millisecond,
		WebSocketPongTimeout:  5 * time.Second,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()

	pings := int32(0)
	conn.SetPingHandler(func(string) error {
		atomic.AddInt32(&pings, 1)
		return conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second))
	})
	// Reading is required for the client to process control frames.
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	eventually(t, func() bool { return atomic.LoadInt32(&pings) >= 2 })
}

func TestServerWebSocketClosesUnresponsiveConnection(t *testing.T) {
	closed := int32(0)
	callback := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&closed, 1)
				},
			}}
		},
	}
	settings := &StartSettings{Settings: Settings{
		Callbacks:             callback,
		WebSocketPingInterval: 20 * time.Millisecond,
		WebSocketPongTimeout:  100 * time.Millisecond,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	// The client never reads, so it never answers the pings.
	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()

	eventually(t, func() bool { return atomic.LoadInt32(&closed) == 1 })
}

// TestServerWebSocketSlowOnMessageKeepsConnection checks that time spent in
// OnMessage doesn't count against the agent's read deadline: the agent answers
// every ping, so the connection must survive an OnMessage that takes longer than
// the pong timeout.
func TestServerWebSocketSlowOnMessageKeepsConnection(t *testing.T) {
	closed := int32(0)
	callback := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnMessage: func(ctx context.Context, conn types.Connection, message *protobufs.AgentToServer) *protobufs.ServerToAgent {
					time.Sleep(300 * time.Millisecond)
					return &protobufs.ServerToAgent{InstanceUid: message.InstanceUid}
				},
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&closed, 1)
				},
			}}
		},
	}
	settings := &StartSettings{Settings: Settings{
		Callbacks:             callback,
		WebSocketPingInterval: 20 * time.Millisecond,
		WebSocketPongTimeout:  100 * time.Millisecond,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()

	// Keep reading so the client answers pings while the server is busy.
	responses := make(chan []byte, 2)
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			responses <- data
		}
	}()

	msg, err := proto.Marshal(&protobufs.AgentToServer{InstanceUid: testInstanceUid})
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, msg))
		select {
		case <-responses:
		case <-time.After(5 * time.Second):
			t.Fatalf("no response to message %d", i+1)
		}
	}
	assert.EqualValues(t, 0, atomic.LoadInt32(&closed))
}

func TestServerWebSocketNoPingsByDefault(t *testing.T) {
	callback := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true}
		},
	}
	settings := &StartSettings{Settings: Settings{Callbacks: callback}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()

	pings := int32(0)
	conn.SetPingHandler(func(string) error {
		atomic.AddInt32(&pings, 1)
		return nil
	})
	_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, _, err = conn.ReadMessage()
	require.Error(t, err) // read timeout, nothing was sent
	assert.Equal(t, int32(0), atomic.LoadInt32(&pings))
}

func TestWSKeepaliveTimeout(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
		timeout  time.Duration
		want     time.Duration
		raised   bool
	}{
		{"unset uses two intervals", 10 * time.Second, 0, 20 * time.Second, false},
		{"negative uses two intervals", 10 * time.Second, -1, 20 * time.Second, false},
		{"below two intervals is raised", 10 * time.Second, 5 * time.Second, 20 * time.Second, true},
		{"below the interval is raised", 10 * time.Second, time.Second, 20 * time.Second, true},
		{"exactly two intervals is kept", 10 * time.Second, 20 * time.Second, 20 * time.Second, false},
		{"larger value is kept", 10 * time.Second, time.Minute, time.Minute, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, raised := wsKeepaliveTimeout(tt.interval, tt.timeout)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.raised, raised)
		})
	}
}

func TestServerWebSocketKeepsIdleConnectionWithShortPongTimeout(t *testing.T) {
	closed := int32(0)
	callback := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
				OnConnectionClose: func(conn types.Connection) {
					atomic.StoreInt32(&closed, 1)
				},
			}}
		},
	}
	// The timeout is shorter than the interval, it has to be raised or the idle
	// connection would be dropped before the first ping arrives.
	settings := &StartSettings{Settings: Settings{
		Callbacks:             callback,
		WebSocketPingInterval: 60 * time.Millisecond,
		WebSocketPongTimeout:  10 * time.Millisecond,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()

	// Reading makes the client answer the server's pings with pongs.
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	time.Sleep(400 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&closed))
}

func TestServerWebSocketAnswersClientPing(t *testing.T) {
	callback := types.Callbacks{
		OnConnecting: func(request *http.Request) types.ConnectionResponse {
			return types.ConnectionResponse{Accept: true}
		},
	}
	settings := &StartSettings{Settings: Settings{
		Callbacks:             callback,
		WebSocketPingInterval: time.Second,
		WebSocketPongTimeout:  5 * time.Second,
	}}
	srv := startServer(t, settings)
	defer srv.Stop(context.Background())

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	defer conn.Close()

	pongs := int32(0)
	conn.SetPongHandler(func(string) error {
		atomic.AddInt32(&pongs, 1)
		return nil
	})
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	require.NoError(t, conn.WriteControl(websocket.PingMessage, []byte("hi"), time.Now().Add(time.Second)))
	eventually(t, func() bool { return atomic.LoadInt32(&pongs) >= 1 })
}
