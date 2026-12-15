package server

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

func TestServerRejectsIncompleteWebSocketMessages(t *testing.T) {
	message := &protobufs.AgentToServer{InstanceUid: testInstanceUid}
	// Make a valid protobuf the size of the first WSMessageReader buffer.
	// The next socket read after this prefix sees EOF with no more bytes.
	tag := protowire.AppendTag(nil, 1000, protowire.BytesType)
	message.ProtoReflect().SetUnknown(protowire.AppendBytes(tag, make([]byte, 490)))
	prefix, err := proto.Marshal(message)
	require.NoError(t, err)
	require.Len(t, prefix, 512)

	for _, tc := range []struct {
		name         string
		firstByte    byte
		declaredSize int
	}{
		{"missing continuation", 0x02, len(prefix)},
		{"short final frame", 0x82, len(prefix) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type result struct {
				mt   int
				data []byte
				err  error
			}
			results := make(chan result, 2)
			settings := &StartSettings{Settings: Settings{Callbacks: types.Callbacks{
				OnConnecting: func(*http.Request) types.ConnectionResponse {
					return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
						OnMessage: func(context.Context, types.Connection, *protobufs.AgentToServer) *protobufs.ServerToAgent {
							results <- result{}
							return nil
						},
						OnReadMessageError: func(_ types.Connection, mt int, data []byte, err error) {
							results <- result{mt: mt, data: data, err: err}
						},
					}}
				},
			}}}
			srv := startServer(t, settings)
			t.Cleanup(func() { _ = srv.Stop(context.Background()) })
			conn, _, err := dialClient(settings)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })

			frame := binary.BigEndian.AppendUint16([]byte{tc.firstByte, 0x80 | 126}, uint16(tc.declaredSize))
			mask := []byte{1, 2, 3, 4}
			frame = append(frame, mask...)
			for i, b := range prefix {
				frame = append(frame, b^mask[i%len(mask)])
			}
			_, err = conn.netConn.Write(frame)
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			select {
			case got := <-results:
				require.ErrorIs(t, got.err, io.ErrUnexpectedEOF, "incomplete message reached OnMessage")
				assert.Equal(t, int(websocket.MessageBinary), got.mt)
				assert.Equal(t, prefix, got.data)
			case <-time.After(5 * time.Second):
				t.Fatal("incomplete message was neither rejected nor delivered")
			}
		})
	}
}
