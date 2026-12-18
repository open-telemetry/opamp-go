package server

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

func TestServerClearsHTTPDeadlineOnWebSocketUpgrade(t *testing.T) {
	connected := make(chan struct{})
	messageRead := make(chan error, 2)
	settings := &StartSettings{
		HTTPMiddleware: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(wsUpgradeDeadlineWriter{w}, r)
			})
		},
		Settings: Settings{Callbacks: types.Callbacks{
			OnConnecting: func(*http.Request) types.ConnectionResponse {
				return types.ConnectionResponse{
					Accept: true,
					ConnectionCallbacks: types.ConnectionCallbacks{
						OnConnected: func(context.Context, types.Connection) {
							close(connected)
						},
						OnMessage: func(context.Context, types.Connection, *protobufs.AgentToServer) *protobufs.ServerToAgent {
							messageRead <- nil
							return nil
						},
						OnReadMessageError: func(_ types.Connection, _ int, _ []byte, err error) {
							messageRead <- err
						},
					},
				}
			},
		}},
	}
	srv := startServer(t, settings)
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	// Do not send a frame until hijacking is complete, so it cannot already
	// be in the hijacked reader's buffer.
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not complete the upgrade")
	}
	message, err := proto.MarshalOptions{}.MarshalAppend([]byte{0}, &protobufs.AgentToServer{InstanceUid: testInstanceUid})
	require.NoError(t, err)
	const binaryFrame = 2
	writeErr := conn.WriteMessage(binaryFrame, message)

	select {
	case err := <-messageRead:
		require.NoError(t, err)
		require.NoError(t, writeErr)
	case <-time.After(5 * time.Second):
		t.Fatalf("server did not read the WebSocket message (client write error: %v)", writeErr)
	}
}

type wsUpgradeDeadlineWriter struct {
	http.ResponseWriter
}

func (w wsUpgradeDeadlineWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	// A Hijacker is allowed to return a socket with an HTTP deadline.
	if err := conn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, brw, nil
}
