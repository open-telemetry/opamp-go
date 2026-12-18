package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"runtime/pprof"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

func TestServerStopCancelsPrefetchedCompressionDuringCallback(t *testing.T) {
	inCallback := make(chan struct{})
	released := make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	notify := sync.OnceFunc(func() { close(inCallback) })
	settings := &StartSettings{Settings: Settings{
		EnableCompression: true,
		Callbacks: types.Callbacks{
			OnConnecting: func(*http.Request) types.ConnectionResponse {
				return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
					OnMessage: func(context.Context, types.Connection, *protobufs.AgentToServer) *protobufs.ServerToAgent {
						notify()
						<-released
						return nil
					},
				}}
			},
		},
	}}
	srv := startServer(t, settings)
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	conn, resp, err := dialClient(settings)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	t.Cleanup(release)
	require.Contains(t, resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate")
	message, err := proto.Marshal(&protobufs.AgentToServer{InstanceUid: testInstanceUid})
	require.NoError(t, err)

	// The first message reaches OnMessage. Its read also picks up the
	// next frame and starts validating its incomplete DEFLATE block.
	first := maskedDeflateTestFrame(t, 0x82, message)
	next := maskedDeflateTestFrame(t, 0x42, []byte{0})
	_, err = conn.netConn.Write(append(first, next...))
	require.NoError(t, err)
	select {
	case <-inCallback:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not deliver the first message")
	}

	activeWorkers := func() bool {
		var stacks bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
		return bytes.Contains(stacks.Bytes(), []byte("/internal.newWSDeflateCheck.func"))
	}
	require.Eventually(t, activeWorkers, time.Second, 5*time.Millisecond, "server did not start validating the prefetched frame")
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, srv.Stop(ctx), context.DeadlineExceeded)
	require.Eventually(t, func() bool { return !activeWorkers() }, 2*time.Second, 20*time.Millisecond,
		"closing the connection must release the compression workers while OnMessage is blocked")
}

func TestServerRejectsTruncatedDeflateMessage(t *testing.T) {
	valid := agentTestDeflate(t, 1, false)
	malformed := agentTestDeflate(t, 2, true)
	// Coder can decode the malformed prefix and append its four-byte tail.
	// The resulting message fits exactly after removing the stored-block header.
	conn, next := dialCompressedTestServer(t, int64(len(malformed)-5+4))

	split := len(valid) / 2
	first := maskedDeflateTestFrame(t, 0x42, valid[:split])
	ping := maskedDeflateTestFrame(t, 0x89, []byte{'p'})
	_, err := conn.netConn.Write(append(first, ping...))
	require.NoError(t, err)

	// The server must answer Ping even while the compressed message is incomplete.
	var pong [3]byte
	_, err = io.ReadFull(conn.netConn, pong[:])
	require.NoError(t, err)
	require.Equal(t, [3]byte{0x8a, 1, 'p'}, pong)
	_, err = conn.netConn.Write(maskedDeflateTestFrame(t, 0x80, valid[split:]))
	require.NoError(t, err)
	require.Equal(t, compressedReadResult{sequence: 1}, next())

	// The WebSocket frame itself is complete. Keep the stream open while the
	// server detects that the declared DEFLATE block extends past its payload.
	_, err = conn.netConn.Write(maskedDeflateTestFrame(t, 0xc2, malformed))
	require.NoError(t, err)
	got := next()
	require.Error(t, got.err, "invalid compressed message reached OnMessage as sequence %d", got.sequence)
	require.Equal(t, int(websocket.MessageBinary), got.messageType)
}

func TestServerRejectsInvalidDeflateDespiteValidMaskedBytes(t *testing.T) {
	conn, next := dialCompressedTestServer(t, 0)
	valid := maskedDeflateTestFrame(t, 0xc2, agentTestDeflate(t, 1, false))

	// The masked byte sequence is a valid final DEFLATE block plus one padding
	// byte. Unmasking changes the first byte to 0x06, a reserved block type.
	// Coder can pass the raw masked bytes to its inflater when the underlying
	// read returns the invalid payload together with an error.
	wire := agentTestDeflate(t, 3, false)
	wire[0] = 0x01
	require.LessOrEqual(t, len(wire), 125)
	malformed := append([]byte{0xc2, 0x80 | byte(len(wire)), 7, 0x92, 0x35, 0x4f}, wire...)
	_, err := conn.netConn.Write(append(valid, malformed...))
	require.NoError(t, err)

	// The invalid frame can already be buffered when the valid message is read.
	require.Equal(t, compressedReadResult{sequence: 1}, next())
	got := next()
	require.Error(t, got.err, "invalid compressed message reached OnMessage as sequence %d", got.sequence)
	require.Equal(t, int(websocket.MessageBinary), got.messageType)
}

type compressedReadResult struct {
	messageType int
	sequence    uint64
	err         error
}

func dialCompressedTestServer(t *testing.T, maxMessageSize int64) (*wsTestConn, func() compressedReadResult) {
	t.Helper()
	results := make(chan compressedReadResult, 2)
	settings := &StartSettings{Settings: Settings{
		EnableCompression: true,
		MaxMessageSize:    maxMessageSize,
		Callbacks: types.Callbacks{
			OnConnecting: func(*http.Request) types.ConnectionResponse {
				return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
					OnMessage: func(_ context.Context, _ types.Connection, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
						results <- compressedReadResult{sequence: msg.SequenceNum}
						return nil
					},
					OnReadMessageError: func(_ types.Connection, mt int, _ []byte, err error) {
						results <- compressedReadResult{messageType: mt, err: err}
					},
				}}
			},
		},
	}}
	srv := startServer(t, settings)
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	conn, _, err := dialClient(settings)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, conn.netConn.SetDeadline(deadline))

	return conn, func() compressedReadResult {
		t.Helper()
		select {
		case got := <-results:
			return got
		case <-time.After(time.Until(deadline)):
			t.Fatal("server did not deliver the message or report the read error")
			return compressedReadResult{}
		}
	}
}

func agentTestDeflate(t *testing.T, sequence uint64, truncated bool) []byte {
	t.Helper()
	payload, err := proto.MarshalOptions{}.MarshalAppend([]byte{0}, &protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
		SequenceNum: sequence,
	})
	require.NoError(t, err)
	var missingBytes int
	if truncated {
		// Coder can fill this protobuf field with its synthetic four-byte tail
		// even though the DEFLATE block still expects more bytes.
		payload = protowire.AppendTag(payload, 100, protowire.BytesType)
		payload = protowire.AppendVarint(payload, 4)
		missingBytes = 10
	}
	blockLength := uint16(len(payload) + missingBytes)
	compressed := binary.LittleEndian.AppendUint16([]byte{0}, blockLength)
	compressed = binary.LittleEndian.AppendUint16(compressed, ^blockLength)
	compressed = append(compressed, payload...)
	if !truncated {
		// Start an empty stored block with the last four bytes omitted on the wire.
		compressed = append(compressed, 0)
	}
	return compressed
}

func maskedDeflateTestFrame(t *testing.T, first byte, payload []byte) []byte {
	t.Helper()
	require.LessOrEqual(t, len(payload), 125)
	mask := [4]byte{first, 2, 3, 4}
	frame := append([]byte{first, 0x80 | byte(len(payload))}, mask[:]...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%len(mask)])
	}
	return frame
}
