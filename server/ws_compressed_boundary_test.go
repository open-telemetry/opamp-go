package server

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/protobufs"
)

func TestServerRejectsIncompleteCompressedWebSocketMessage(t *testing.T) {
	finalBlock := testAgentBFINALBlock(t, 1, 0)
	nonfinal := maskedDeflateTestFrame(t, 0x42, finalBlock)
	nextData := maskedDeflateTestFrame(t, 0xc2, agentTestDeflate(t, 2, false))
	interrupted := append(bytes.Clone(nonfinal), nextData...)
	invalidPing := maskedDeflateTestFrame(t, 0x09, []byte{'p'})
	invalidControl := append(bytes.Clone(nonfinal), invalidPing...)
	invalidControl = append(invalidControl, maskedDeflateTestFrame(t, 0x80, []byte{0})...)
	// Give Coder complete reads of its usual 4 KiB input chunks so it can
	// decode the final DEFLATE block without reading the missing frame byte.
	longBlock := testAgentBFINALBlock(t, 1, 8<<10)
	mask := [...]byte{1, 2, 3, 4}
	shortFinal := binary.BigEndian.AppendUint16([]byte{0xc2, 0x80 | 126}, uint16(len(longBlock)+1))
	shortFinal = append(shortFinal, mask[:]...)
	for i, b := range longBlock {
		shortFinal = append(shortFinal, b^mask[i%len(mask)])
	}
	for _, tt := range []struct {
		name   string
		frame  []byte
		closed bool
	}{
		{"missing continuation", nonfinal, true},
		// The omitted byte would start the empty stored block used for
		// permessage-deflate flush. The DEFLATE payload itself is complete.
		{"short final frame", shortFinal, true},
		{"unexpected new data instead of continuation", interrupted, false},
		{"invalid control before continuation", invalidControl, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn, next := dialCompressedTestServer(t, 0)
			_, err := conn.netConn.Write(tt.frame)
			require.NoError(t, err)
			if tt.closed {
				require.NoError(t, conn.Close())
			}
			got := next()
			require.ErrorIs(t, got.err, io.ErrUnexpectedEOF, "incomplete compressed message reached OnMessage as sequence %d", got.sequence)
			require.Equal(t, int(websocket.MessageBinary), got.messageType)
		})
	}
}

func TestServerDeliversBFINALCompletedInContinuation(t *testing.T) {
	conn, next := dialCompressedTestServer(t, 0)
	block := testAgentBFINALBlock(t, 1, 0)
	split := len(block) - 1
	first := maskedDeflateTestFrame(t, 0x42, block[:split])
	ping := maskedDeflateTestFrame(t, 0x89, []byte{'p'})
	_, err := conn.netConn.Write(append(first, ping...))
	require.NoError(t, err)

	// Wait for Pong before completing the fragmented message, so the server
	// cannot rely on buffering all its framing in a single socket read.
	var pong [3]byte
	_, err = io.ReadFull(conn.netConn, pong[:])
	require.NoError(t, err)
	require.Equal(t, [3]byte{0x8a, 1, 'p'}, pong)
	continuation := maskedDeflateTestFrame(t, 0x80, append(block[split:], 0))
	_, err = conn.netConn.Write(continuation)
	require.NoError(t, err)
	require.Equal(t, compressedReadResult{sequence: 1}, next())
}

func TestServerPreservesPeerCloseDuringCompressedMessage(t *testing.T) {
	conn, next := dialCompressedTestServer(t, 0)
	block := testAgentBFINALBlock(t, 1, 0)
	first := maskedDeflateTestFrame(t, 0x42, block[:len(block)-1])
	closePayload := binary.BigEndian.AppendUint16(nil, uint16(websocket.StatusGoingAway))
	closeFrame := maskedDeflateTestFrame(t, 0x88, closePayload)
	_, err := conn.netConn.Write(append(first, closeFrame...))
	require.NoError(t, err)
	got := next()
	require.Equal(t, int(websocket.MessageBinary), got.messageType)
	require.Equal(t, websocket.StatusGoingAway, websocket.CloseStatus(got.err), "%v", got.err)
}

func testAgentBFINALBlock(t *testing.T, sequence uint64, blockSize int) []byte {
	t.Helper()
	payload, err := proto.MarshalOptions{}.MarshalAppend([]byte{0}, &protobufs.AgentToServer{
		InstanceUid: testInstanceUid,
		SequenceNum: sequence,
	})
	require.NoError(t, err)
	const storedBlockHeaderSize = 5
	if blockSize != 0 {
		payload = protowire.AppendTag(payload, 100, protowire.BytesType)
		// The unknown bytes field's length is encoded in two bytes.
		payload = protowire.AppendBytes(payload, make([]byte, blockSize-storedBlockHeaderSize-len(payload)-2))
		require.Len(t, payload, blockSize-storedBlockHeaderSize)
	}
	length := uint16(len(payload))
	block := binary.LittleEndian.AppendUint16([]byte{1}, length)
	block = binary.LittleEndian.AppendUint16(block, ^length)
	return append(block, payload...)
}
