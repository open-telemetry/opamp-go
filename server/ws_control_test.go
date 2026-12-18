package server

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

func TestServerWebSocketKeepsReadingWhenPongCannotGetWriteLock(t *testing.T) {
	for _, mode := range []struct {
		name     string
		interval time.Duration
	}{
		{name: "default"},
		{name: "keepalive", interval: 10 * time.Second},
	} {
		t.Run(mode.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })

			entered := make(chan struct{})
			released := make(chan struct{})
			release := sync.OnceFunc(func() { close(released) })
			var blockNextWrite atomic.Bool
			connected := make(chan types.Connection, 1)
			received := make(chan uint64, 1)
			settings := &StartSettings{
				ListenEndpoint: listener.Addr().String(),
				Listener: wsWriteTestListener{Listener: listener, write: func(conn net.Conn, p []byte) (int, error) {
					if blockNextWrite.CompareAndSwap(true, false) {
						close(entered)
						<-released
					}
					return conn.Write(p)
				}},
				Settings: Settings{
					WebSocketPingInterval: mode.interval,
					Callbacks: types.Callbacks{
						OnConnecting: func(*http.Request) types.ConnectionResponse {
							return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
								OnConnected: func(_ context.Context, c types.Connection) { connected <- c },
								OnMessage: func(_ context.Context, _ types.Connection, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
									received <- msg.SequenceNum
									return nil
								},
							}}
						},
					},
				},
			}
			srv := startServer(t, settings)
			t.Cleanup(func() { _ = srv.Stop(context.Background()) })
			conn, _, err := dialClient(settings)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			t.Cleanup(release)

			var appConn types.Connection
			select {
			case appConn = <-connected:
			case <-time.After(5 * time.Second):
				t.Fatal("server did not accept the WebSocket")
			}
			blockNextWrite.Store(true)
			sent := make(chan error, 1)
			go func() {
				sent <- appConn.Send(t.Context(), &protobufs.ServerToAgent{InstanceUid: testInstanceUid})
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("server did not start its application write")
			}

			// A masked Ping with an empty payload, followed by an agent
			// message. The server must read that message before we release
			// the write, so it cannot be waiting on the pending Pong.
			_, err = conn.netConn.Write([]byte{0x89, 0x80, 1, 2, 3, 4})
			require.NoError(t, err)
			msg, err := proto.Marshal(&protobufs.AgentToServer{InstanceUid: testInstanceUid, SequenceNum: 1})
			require.NoError(t, err)
			require.NoError(t, conn.WriteMessage(websocket.MessageBinary, msg))
			select {
			case sequence := <-received:
				require.EqualValues(t, 1, sequence)
			case <-time.After(4 * time.Second):
				t.Fatal("waiting to send the Pong prevented the server from reading")
			}

			release()
			select {
			case err = <-sent:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("the application write did not resume")
			}
			readCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			msgType, _, err := conn.Read(readCtx)
			require.NoError(t, err)
			require.Equal(t, websocket.MessageBinary, msgType)
		})
	}
}

type wsWriteTestListener struct {
	net.Listener
	write func(net.Conn, []byte) (int, error)
}

func (l wsWriteTestListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return wsWriteTestConn{Conn: conn, write: l.write}, nil
}

type wsWriteTestConn struct {
	net.Conn
	write func(net.Conn, []byte) (int, error)
}

func (c wsWriteTestConn) Write(p []byte) (int, error) {
	return c.write(c.Conn, p)
}
