package client

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
)

func TestWSClientRejectsTruncatedDeflateMessage(t *testing.T) {
	const validCapability = "test.opamp.valid"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var firstConnection atomic.Bool
	peerErrors := make(chan error, 1)
	reportPeerError := func(err error) {
		select {
		case peerErrors <- err:
		default:
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := sharedinternal.NewHijackRecorder(w)
		peer, err := websocket.Accept(recorder, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionNoContextTakeover,
		})
		if err != nil {
			reportPeerError(err)
			return
		}
		defer peer.CloseNow()
		if !firstConnection.Swap(true) {
			_, data, err := peer.Read(ctx)
			if err != nil {
				reportPeerError(err)
				return
			}
			var initial protobufs.AgentToServer
			if err := sharedinternal.DecodeWSMessage(data, &initial); err != nil {
				reportPeerError(err)
				return
			}
			valid, err := wsTestDeflateFrame(initial.InstanceUid, validCapability, false)
			if err != nil {
				reportPeerError(err)
				return
			}
			malformed, err := wsTestDeflateFrame(initial.InstanceUid, "test.opamp.truncated", true)
			if err != nil {
				reportPeerError(err)
				return
			}
			if _, err := recorder.Conn().Write(append(valid, malformed...)); err != nil {
				reportPeerError(err)
				return
			}
		}
		// Keep the socket open so only the malformed DEFLATE can cause a read error.
		for {
			if _, _, err := peer.Read(ctx); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	type event struct {
		connected    bool
		capabilities []string
	}
	events := make(chan event, 3)
	client := NewWebSocket(nil)
	startClient(t, types.StartSettings{
		OpAMPServerURL:    srv.URL,
		EnableCompression: true,
		BackoffPolicy:     func() types.BackoffPolicy { return backoff.NewConstantBackOff(0) },
		Callbacks: types.Callbacks{
			OnConnect: func(context.Context) { events <- event{connected: true} },
			OnMessage: func(_ context.Context, msg *types.MessageData) {
				events <- event{capabilities: msg.CustomCapabilities.GetCapabilities()}
			},
		},
	}, client)
	defer func() {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelStop()
		_ = client.Stop(stopCtx)
	}()

	for _, want := range []event{{connected: true}, {capabilities: []string{validCapability}}, {connected: true}} {
		select {
		case got := <-events:
			require.Equal(t, want, got, "expected the valid compressed message to reach OnMessage and the malformed message to trigger a reconnect")
		case err := <-peerErrors:
			t.Fatalf("peer failed to send the test frames: %v", err)
		case <-ctx.Done():
			t.Fatal("client did not deliver the valid compressed message and reconnect after the malformed message")
		}
	}
}

func wsTestDeflateFrame(instanceUID []byte, capability string, truncated bool) ([]byte, error) {
	payload, err := proto.MarshalOptions{}.MarshalAppend([]byte{0}, &protobufs.ServerToAgent{
		InstanceUid:        instanceUID,
		CustomCapabilities: &protobufs.CustomCapabilities{Capabilities: []string{capability}},
	})
	if err != nil {
		return nil, err
	}
	var missingBytes int
	if truncated {
		// Coder's four-byte synthetic DEFLATE tail can complete this unknown
		// protobuf field even though the DEFLATE block itself is still incomplete.
		payload = protowire.AppendTag(payload, 100, protowire.BytesType)
		payload = protowire.AppendVarint(payload, 4)
		missingBytes = 10
	}
	blockLength := uint16(len(payload) + missingBytes)
	compressed := binary.LittleEndian.AppendUint16([]byte{0}, blockLength)
	compressed = binary.LittleEndian.AppendUint16(compressed, ^blockLength)
	compressed = append(compressed, payload...)
	if !truncated {
		// The empty stored block ends with the four bytes omitted on the wire
		// by permessage-deflate. The receiver reconstructs those bytes.
		compressed = append(compressed, 0)
	}
	if len(compressed) > 125 {
		return nil, fmt.Errorf("compressed test payload has %d bytes and needs an extended frame length", len(compressed))
	}
	// FIN and RSV1 are both set, and the frame length matches the actual bytes.
	return append([]byte{0xc2, byte(len(compressed))}, compressed...), nil
}
