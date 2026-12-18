package internal

import (
	"bytes"
	"encoding/binary"
	"io"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWSCompressedReaderMatchesInlineAndStreamingValidation(t *testing.T) {
	modes := []struct {
		name       string
		masked     bool
		chunk      int
		fragmented bool
	}{
		{name: "complete server frame"},
		{name: "complete client frame", masked: true},
		{name: "split server frame", chunk: 3},
		{name: "split client frame", masked: true, chunk: 3},
		{name: "fragmented client message", masked: true, fragmented: true},
	}
	for _, tc := range []struct {
		name    string
		payload []byte
		limit   int64
		wantErr error
	}{
		{"sync-flushed", []byte{0, 3, 0, 0xfc, 0xff, 'a', 'b', 'c', 0}, 3, nil},
		{"final block", []byte{1, 3, 0, 0xfc, 0xff, 'a', 'b', 'c', 0}, 3, nil},
		{"truncated nonfinal block", []byte{0, 13, 0, 0xf2, 0xff, 'a', 'b', 'c'}, 7, io.ErrUnexpectedEOF},
		{"truncated final block", []byte{1, 9, 0, 0xf6, 0xff, 'a', 'b', 'c'}, 7, io.ErrUnexpectedEOF},
		{"wire-only size limit", []byte{0, 3, 0, 0xfc, 0xff, 'a', 'b', 'c', 0}, 2, nil},
	} {
		for _, mode := range modes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				// Prefix a message before the compressed frame so read-ahead
				// cannot attribute a later validation failure to it.
				wire := inlineDeflateTestFrame(0x82, nil, mode.masked)
				if mode.fragmented {
					wire = append(wire, inlineDeflateTestFrame(0x42, tc.payload[:3], mode.masked)...)
					wire = append(wire, inlineDeflateTestFrame(0x89, []byte{'p'}, mode.masked)...)
					wire = append(wire, inlineDeflateTestFrame(0x80, tc.payload[3:], mode.masked)...)
				} else {
					wire = append(wire, inlineDeflateTestFrame(0xc2, tc.payload, mode.masked)...)
				}
				reader := newTestWSCompressedReader(t, wire, mode.masked)
				reader.maxMessageSize = tc.limit
				if mode.chunk != 0 {
					reader.wire = deflateTestChunkReader{Reader: reader.wire, max: mode.chunk}
				}
				got, err := io.ReadAll(reader)
				require.Equal(t, wire, got, "verification must preserve the frame bytes, including any mask")
				require.NoError(t, reader.checkMessage(1))
				if tc.wantErr == nil {
					require.ErrorIs(t, err, errWSTransportEOF)
					require.NoError(t, reader.checkMessage(2))
				} else {
					require.ErrorIs(t, normalizeWSReadError(err), tc.wantErr)
					require.ErrorIs(t, normalizeWSReadError(reader.checkMessage(2)), tc.wantErr)
				}
			})
		}
	}
}

func TestWSCompressedReaderChecksFramesAtInlineLimit(t *testing.T) {
	for _, size := range []int{wsDeflateInlineLimit - 1, wsDeflateInlineLimit, wsDeflateInlineLimit + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			// A nonfinal stored block has a five-byte header. The last byte
			// starts the empty stored block used for permessage-deflate flush.
			length := uint16(size - 6)
			payload := binary.LittleEndian.AppendUint16([]byte{0}, length)
			payload = binary.LittleEndian.AppendUint16(payload, ^length)
			payload = append(payload, bytes.Repeat([]byte{'a'}, int(length))...)
			payload = append(payload, 0)
			wire := inlineDeflateTestFrame(0xc2, payload, false)
			reader := newTestWSCompressedReader(t, wire, false)
			out := make([]byte, len(wire))
			n, err := reader.Read(out)
			require.NoError(t, err)
			require.Equal(t, len(wire), n)
			require.Equal(t, wire, out)
			require.NoError(t, reader.checkMessage(1))
		})
	}
}

type deflateTestChunkReader struct {
	io.Reader
	max int
}

func (r deflateTestChunkReader) Read(p []byte) (int, error) {
	return r.Reader.Read(p[:min(len(p), r.max)])
}

func inlineDeflateTestFrame(first byte, payload []byte, masked bool) []byte {
	var maskBit byte
	if masked {
		maskBit = 0x80
	}
	var wire []byte
	if len(payload) <= 125 {
		wire = []byte{first, maskBit | byte(len(payload))}
	} else {
		wire = binary.BigEndian.AppendUint16([]byte{first, maskBit | 126}, uint16(len(payload)))
	}
	if !masked {
		return append(wire, payload...)
	}
	mask := [...]byte{1, 2, 3, 4}
	wire = append(wire, mask[:]...)
	for i, b := range payload {
		wire = append(wire, b^mask[i%len(mask)])
	}
	return wire
}
