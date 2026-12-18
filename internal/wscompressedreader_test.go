package internal

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWSCompressedReaderReadsSplitExtendedHeaders(t *testing.T) {
	for _, tt := range []struct {
		name   string
		header []byte
		length int
	}{
		{"16-bit length", binary.BigEndian.AppendUint16([]byte{0x82, 0x80 | 126}, 300), 300},
		{"64-bit length", binary.BigEndian.AppendUint64([]byte{0x82, 0x80 | 127}, 65536), 65536},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mask := []byte{1, 2, 3, 4}
			header := append(tt.header, mask...)
			wire := append(bytes.Clone(header), bytes.Repeat([]byte{0xa5}, tt.length)...)
			for i := 0; i < tt.length; i++ {
				wire[len(header)+i] ^= mask[i%len(mask)]
			}
			reader := newTestWSCompressedReader(t, wire, true)
			var one [1]byte
			for _, want := range header {
				_, err := io.ReadFull(reader, one[:])
				require.NoError(t, err)
				require.Equal(t, want, one[0])
			}
			payload := make([]byte, tt.length)
			_, err := io.ReadFull(reader, payload)
			require.NoError(t, err)
			require.Equal(t, wire[len(header):], payload)
			require.Zero(t, reader.payloadLeft)
			require.NoError(t, reader.checkMessage(1))
		})
	}
}

func TestWSCompressedReaderRejectsInvalidFrameHeaders(t *testing.T) {
	for _, tt := range []struct {
		name         string
		wire         []byte
		clientFrames bool
		wantError    string
	}{
		{"unmasked client frame", []byte{0x82, 0}, true, "invalid WebSocket frame masking"},
		{"masked server frame", []byte{0x82, 0x80, 1, 2, 3, 4}, false, "invalid WebSocket frame masking"},
		{"high bit in 64-bit length", binary.BigEndian.AppendUint64([]byte{0x82, 127}, 1<<63), false, "invalid WebSocket frame length"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := newTestWSCompressedReader(t, tt.wire, tt.clientFrames)
			data, err := io.ReadAll(reader)
			require.ErrorContains(t, err, tt.wantError)
			require.Less(t, len(data), len(tt.wire), "do not pass a complete invalid header to Coder")
			var one [1]byte
			n, retryErr := reader.Read(one[:])
			require.Zero(t, n)
			require.ErrorIs(t, retryErr, err)
		})
	}
}

func TestWSCompressedReaderRecordsEOFOnIncompleteMessage(t *testing.T) {
	// An empty uncompressed message followed by a compressed nonfinal frame.
	// The transport ends before a continuation can complete the second message.
	wire := []byte{0x82, 0, 0x42, 1, 0x01}
	reader := newTestWSCompressedReader(t, wire, false)
	data, err := io.ReadAll(reader)
	require.ErrorIs(t, err, errWSTransportEOF)
	require.Equal(t, wire, data)
	require.NoError(t, reader.checkMessage(1))
	require.ErrorIs(t, reader.checkMessage(2), errWSTransportEOF)
	require.ErrorIs(t, reader.ctx.Err(), context.Canceled)
}

func newTestWSCompressedReader(t *testing.T, wire []byte, clientFrames bool) *wsCompressedReader {
	t.Helper()
	header := make(http.Header)
	header.Set("Sec-WebSocket-Extensions", "permessage-deflate; client_no_context_takeover; server_no_context_takeover")
	reader := newWSCompressedReader(bytes.NewReader(wire), header, clientFrames, 0)
	require.NotNil(t, reader)
	t.Cleanup(reader.cancel)
	return reader
}
