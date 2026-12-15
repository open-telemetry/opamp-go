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
	for _, tt := range []struct {
		name         string
		finalBlock   bool
		missingBytes uint16
	}{
		{name: "nonfinal stored block", missingBytes: 10},
		// Six missing bytes fit inside the verifier's nine-byte synthetic
		// suffix, while Coder's four-byte suffix completes the protobuf field.
		{name: "final stored block", finalBlock: true, missingBytes: 6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testWSClientRejectsTruncatedDeflateMessage(t, tt.finalBlock, tt.missingBytes)
		})
	}
}

func testWSClientRejectsTruncatedDeflateMessage(t *testing.T, finalBlock bool, missingBytes uint16) {
	t.Helper()
	const validCapability = "test.opamp.valid"
	const validFinalCapability = "test.opamp.validfinal"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var connections atomic.Uint32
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
		connection := connections.Add(1)
		if connection == 1 || connection == 2 && finalBlock {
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
			capability := validCapability
			if connection == 2 {
				capability = validFinalCapability
			}
			valid, err := wsTestDeflateFrame(initial.InstanceUid, capability, connection == 2, 0)
			if err != nil {
				reportPeerError(err)
				return
			}
			frames := valid
			if connection == 1 {
				malformed, err := wsTestDeflateFrame(initial.InstanceUid, "test.opamp.truncated", finalBlock, missingBytes)
				if err != nil {
					reportPeerError(err)
					return
				}
				frames = append(frames, malformed...)
			}
			if _, err := recorder.Conn().Write(frames); err != nil {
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
	events := make(chan event, 4)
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

	wantEvents := []event{{connected: true}, {capabilities: []string{validCapability}}, {connected: true}}
	if finalBlock {
		// A valid BFINAL can leave its padding unread. Send that control after
		// reconnecting so an unrelated padding error cannot mask the bad frame.
		wantEvents = append(wantEvents, event{capabilities: []string{validFinalCapability}})
	}
	for _, want := range wantEvents {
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

func wsTestDeflateFrame(instanceUID []byte, capability string, finalBlock bool, missingBytes uint16) ([]byte, error) {
	payload, err := proto.MarshalOptions{}.MarshalAppend([]byte{0}, &protobufs.ServerToAgent{
		InstanceUid:        instanceUID,
		CustomCapabilities: &protobufs.CustomCapabilities{Capabilities: []string{capability}},
	})
	if err != nil {
		return nil, err
	}
	if missingBytes != 0 {
		// Coder's four-byte synthetic DEFLATE tail can complete this unknown
		// protobuf field even though the DEFLATE block itself is still incomplete.
		payload = protowire.AppendTag(payload, 100, protowire.BytesType)
		payload = protowire.AppendVarint(payload, 4)
	}
	blockLength := uint16(len(payload)) + missingBytes
	var blockHeader byte
	if finalBlock {
		blockHeader = 1 // BFINAL
	}
	compressed := binary.LittleEndian.AppendUint16([]byte{blockHeader}, blockLength)
	compressed = binary.LittleEndian.AppendUint16(compressed, ^blockLength)
	compressed = append(compressed, payload...)
	if missingBytes == 0 {
		// The empty stored block ends with the four bytes omitted on the wire
		// by permessage-deflate, including after a valid BFINAL block.
		compressed = append(compressed, 0)
	}
	if len(compressed) > 125 {
		return nil, fmt.Errorf("compressed test payload has %d bytes and needs an extended frame length", len(compressed))
	}
	// FIN and RSV1 are both set, and the frame length matches the actual bytes.
	return append([]byte{0xc2, byte(len(compressed))}, compressed...), nil
}
