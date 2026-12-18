//go:build !js

package server

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

func TestServerWebSocketKeepaliveInterleavesLargeWrite(t *testing.T) {
	for _, mode := range []struct {
		name              string
		serverCompression bool
		agentCompression  websocket.CompressionMode
	}{
		{"negotiated", true, websocket.CompressionNoContextTakeover},
		{"disabled_by_server", false, websocket.CompressionNoContextTakeover},
		{"declined_by_agent", true, websocket.CompressionDisabled},
	} {
		t.Run(mode.name, func(t *testing.T) {
			testKeepaliveInterleavesLargeWrite(t, mode.serverCompression, mode.agentCompression)
		})
	}
}

func testKeepaliveInterleavesLargeWrite(t *testing.T, serverCompression bool, agentCompression websocket.CompressionMode) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	var slowWrites atomic.Bool
	connected := make(chan types.Connection, 1)
	settings := &StartSettings{
		ListenEndpoint: listener.Addr().String(),
		Listener: wsWriteTestListener{Listener: listener, write: func(conn net.Conn, p []byte) (int, error) {
			if !slowWrites.Load() {
				return conn.Write(p)
			}
			// A large frame keeps making progress for longer than the
			// keepalive timeout at this rate.
			written := 0
			for len(p) > 0 {
				size := min(len(p), 1024)
				n, err := conn.Write(p[:size])
				written += n
				if err != nil {
					return written, err
				}
				if n != size {
					return written, io.ErrShortWrite
				}
				p = p[n:]
				if len(p) > 0 {
					time.Sleep(3 * time.Millisecond)
				}
			}
			return written, nil
		}},
		Settings: Settings{
			EnableCompression:     serverCompression,
			WebSocketPingInterval: 100 * time.Millisecond,
			WebSocketPongTimeout:  800 * time.Millisecond,
			Callbacks: types.Callbacks{
				OnConnecting: func(*http.Request) types.ConnectionResponse {
					return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
						OnConnected: func(_ context.Context, c types.Connection) { connected <- c },
					}}
				},
			},
		},
	}
	srv := startServer(t, settings)
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var pings atomic.Int32
	conn, resp, err := websocket.Dial(ctx, "ws://"+settings.ListenEndpoint+settings.ListenPath, &websocket.DialOptions{
		CompressionMode: agentCompression,
		OnPingReceived: func(context.Context, []byte) bool {
			if slowWrites.Load() {
				pings.Add(1)
			}
			return true
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	extensions := resp.Header.Get("Sec-WebSocket-Extensions")
	if serverCompression && agentCompression != websocket.CompressionDisabled {
		require.Contains(t, extensions, "permessage-deflate")
	} else {
		require.Empty(t, extensions)
	}
	conn.SetReadLimit(1 << 20)
	var appConn types.Connection
	select {
	case appConn = <-connected:
	case <-ctx.Done():
		t.Fatal("server did not accept the WebSocket")
	}

	body := make([]byte, 512<<10)
	_, _ = rand.New(rand.NewSource(1)).Read(body)
	msg := &protobufs.ServerToAgent{
		InstanceUid: testInstanceUid,
		RemoteConfig: &protobufs.AgentRemoteConfig{Config: &protobufs.AgentConfigMap{
			ConfigMap: map[string]*protobufs.AgentConfigObject{"config": {Body: body}},
		}},
	}
	slowWrites.Store(true)
	sent := make(chan error, 1)
	go func() { sent <- appConn.Send(ctx, msg) }()
	msgType, data, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageBinary, msgType)
	var response protobufs.ServerToAgent
	require.NoError(t, internal.DecodeWSMessage(data, &response))
	require.True(t, bytes.Equal(body, response.GetRemoteConfig().GetConfig().GetConfigMap()["config"].GetBody()), "incomplete config")
	require.Positive(t, pings.Load(), "keepalive did not send a Ping during the message")
	select {
	case err = <-sent:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("server did not finish writing")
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

	var pings atomic.Int32
	conn, _, err := websocket.Dial(context.Background(), "ws://"+settings.ListenEndpoint+settings.ListenPath, &websocket.DialOptions{
		OnPingReceived: func(context.Context, []byte) bool {
			pings.Add(1)
			return false // A missing Pong must not delay the next Ping.
		},
	})
	require.NoError(t, err)
	defer conn.CloseNow()
	conn.CloseRead(context.Background())

	require.Eventually(t, func() bool { return pings.Load() >= 2 }, time.Second, 10*time.Millisecond)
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
		require.NoError(t, conn.WriteMessage(websocket.MessageBinary, msg))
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

	var pings atomic.Int32
	conn, _, err := websocket.Dial(context.Background(), "ws://"+settings.ListenEndpoint+settings.ListenPath, &websocket.DialOptions{
		OnPingReceived: func(context.Context, []byte) bool {
			pings.Add(1)
			return true
		},
	})
	require.NoError(t, err)
	defer conn.CloseNow()

	readCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, _, err = conn.Read(readCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Zero(t, pings.Load())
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

	conn.CloseRead(context.Background())
	pingCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, conn.Ping(pingCtx))
}
