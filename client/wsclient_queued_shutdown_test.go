package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
)

func TestWSClientDeliversQueuedMessageDuringShutdown(t *testing.T) {
	for _, tc := range []struct {
		name        string
		compression websocket.CompressionMode
	}{
		{"uncompressed", websocket.CompressionDisabled},
		{"compressed", websocket.CompressionNoContextTakeover},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const first = "test.opamp.before_shutdown"
			const queued = "test.opamp.during_shutdown"
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			peerDone := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				err := serveQueuedShutdownPeer(ctx, w, r, tc.compression, first, queued)
				select {
				case peerDone <- err:
				case <-ctx.Done():
				}
			}))
			defer server.Close()

			messages := make(chan []string, 2)
			resumeReceiver := make(chan struct{})
			client := NewWebSocket(nil)
			startClient(t, types.StartSettings{
				OpAMPServerURL:    server.URL,
				EnableCompression: tc.compression != websocket.CompressionDisabled,
				Callbacks: types.Callbacks{
					OnMessage: func(_ context.Context, msg *types.MessageData) {
						caps := msg.CustomCapabilities.GetCapabilities()
						select {
						case messages <- caps:
						case <-ctx.Done():
						}
						if len(caps) == 1 && caps[0] == first {
							select {
							case <-resumeReceiver:
							case <-ctx.Done():
							}
						}
					},
				},
			}, client)
			stopStarted := false
			defer func() {
				cancel()
				if stopStarted {
					return
				}
				cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancelCleanup()
				_ = client.Stop(cleanupCtx)
			}()

			select {
			case got := <-messages:
				require.Equal(t, []string{first}, got)
			case err := <-peerDone:
				t.Fatalf("peer exited before the first callback: %v", err)
			case <-ctx.Done():
				t.Fatal("first message did not reach OnMessage")
			}

			stopped := make(chan error, 1)
			stopStarted = true
			go func() { stopped <- client.Stop(ctx) }()
			select {
			case err := <-peerDone:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("peer did not complete its side of the close handshake")
			}
			close(resumeReceiver)
			require.NoError(t, <-stopped)
			select {
			case got := <-messages:
				require.Equal(t, []string{queued}, got)
			default:
				t.Fatal("client stopped without delivering the queued message")
			}
		})
	}
}

func serveQueuedShutdownPeer(ctx context.Context, w http.ResponseWriter, r *http.Request, compression websocket.CompressionMode, first, queued string) error {
	peer, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode:      compression,
		CompressionThreshold: 1,
	})
	if err != nil {
		return err
	}
	defer peer.CloseNow()
	read := func() (*protobufs.AgentToServer, error) {
		mt, data, err := peer.Read(ctx)
		if err != nil {
			return nil, err
		}
		if mt != websocket.MessageBinary {
			return nil, fmt.Errorf("expected binary message, got %v", mt)
		}
		msg := &protobufs.AgentToServer{}
		return msg, sharedinternal.DecodeWSMessage(data, msg)
	}
	initial, err := read()
	if err != nil {
		return err
	}
	write := func(capability string) error {
		// OpAMP binary messages carry a zero header byte before the protobuf.
		data, err := proto.MarshalOptions{}.MarshalAppend([]byte{0}, &protobufs.ServerToAgent{
			InstanceUid:        initial.InstanceUid,
			CustomCapabilities: &protobufs.CustomCapabilities{Capabilities: []string{capability}},
		})
		if err != nil {
			return err
		}
		return peer.Write(ctx, websocket.MessageBinary, data)
	}
	if err := write(first); err != nil {
		return err
	}
	for {
		msg, err := read()
		if err != nil {
			return fmt.Errorf("waiting for AgentDisconnect: %w", err)
		}
		if msg.AgentDisconnect != nil {
			break
		}
	}
	// Send the last application message before reading the client's Close.
	// Reading the Close makes the peer write its own Close response.
	if err := write(queued); err != nil {
		return err
	}
	_, _, err = peer.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		return fmt.Errorf("expected normal close, got %v", err)
	}
	return nil
}
