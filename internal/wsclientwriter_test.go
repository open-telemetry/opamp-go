package internal

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWSClientWriterQueuesCloseAtFrameBoundary(t *testing.T) {
	for _, tt := range []struct {
		name string
		size int
	}{
		{name: "short length", size: 12},
		{name: "16-bit length", size: 126},
		{name: "64-bit length", size: 65536},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var wire bytes.Buffer
			writer := wsClientWriter{wire: &wire}
			data := wsClientWriterTestFrame(0x82, bytes.Repeat([]byte{0x88}, tt.size))
			pong := wsClientWriterTestFrame(0x8a, []byte("ping"))
			headerLen := len(data) - tt.size

			writeWSClientTestBytes(t, &writer, data[:1])
			require.NoError(t, writer.sendClose())
			require.NoError(t, writer.sendClose())
			for i := 1; i < headerLen; i++ {
				writeWSClientTestBytes(t, &writer, data[i:i+1])
			}
			last := len(data) - 1
			writeWSClientTestBytes(t, &writer, data[headerLen:last])
			require.Equal(t, data[:last], wire.Bytes())

			// The same write finishes the data frame and carries a Pong.
			writeWSClientTestBytes(t, &writer, append([]byte{data[last]}, pong...))
			require.NoError(t, writer.sendClose())
			require.Greater(t, wire.Len(), len(data)+len(pong))
			require.Equal(t, data, wire.Bytes()[:len(data)])
			require.Equal(t, pong, wire.Bytes()[wire.Len()-len(pong):])
			requireWSClientTestClose(t, wire.Bytes()[len(data):wire.Len()-len(pong)])
		})
	}
}

func TestWSClientWriterSuppressesDuplicateClose(t *testing.T) {
	for _, tt := range []struct {
		name  string
		split bool
	}{
		{name: "coalesced"},
		{name: "split", split: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var wire bytes.Buffer
			writer := wsClientWriter{wire: &wire}
			require.NoError(t, writer.sendClose())
			requireWSClientTestClose(t, wire.Bytes())
			wire.Reset()

			before := wsClientWriterTestFrame(0x8a, []byte("first pong"))
			duplicate := wsClientWriterTestFrame(0x88, []byte{3, 232})
			after := wsClientWriterTestFrame(0x8a, nil)
			if tt.split {
				writeWSClientTestBytes(t, &writer, append(bytes.Clone(before), duplicate[0]))
				writeWSClientTestBytes(t, &writer, duplicate[1:5])
				require.Equal(t, before, wire.Bytes())
				writeWSClientTestBytes(t, &writer, append(bytes.Clone(duplicate[5:]), after...))
			} else {
				frames := append(bytes.Clone(before), duplicate...)
				writeWSClientTestBytes(t, &writer, append(frames, after...))
			}
			require.Equal(t, append(bytes.Clone(before), after...), wire.Bytes())
		})
	}
}

func TestWSClientWriterPreservesPriorCoderClose(t *testing.T) {
	var wire bytes.Buffer
	writer := wsClientWriter{wire: &wire}
	coderClose := wsClientWriterTestFrame(0x88, []byte{3, 232})

	writeWSClientTestBytes(t, &writer, coderClose[:1])
	require.NoError(t, writer.sendClose())
	writeWSClientTestBytes(t, &writer, coderClose[1:])
	require.NoError(t, writer.sendClose())
	require.Equal(t, coderClose, wire.Bytes())
}

func TestWSClientWriterKeepsShortWriteError(t *testing.T) {
	var calls int
	writer := wsClientWriter{wire: wsClientWriterTestSink(func(p []byte) (int, error) {
		calls++
		return len(p) - 1, nil
	})}

	frame := wsClientWriterTestFrame(0x82, []byte("message"))
	n, err := writer.Write(frame)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Equal(t, len(frame)-1, n)

	require.ErrorIs(t, writer.sendClose(), io.ErrShortWrite)
	n, err = writer.Write(frame)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Zero(t, n)
	require.Equal(t, 1, calls)
}

func TestWSClientWriterKeepsShortQueuedCloseError(t *testing.T) {
	var calls int
	writer := wsClientWriter{wire: wsClientWriterTestSink(func(p []byte) (int, error) {
		calls++
		if calls == 3 {
			return len(p) - 1, nil
		}
		return len(p), nil
	})}
	data := wsClientWriterTestFrame(0x82, []byte("message"))
	pong := wsClientWriterTestFrame(0x8a, []byte("ping"))
	last := len(data) - 1
	writeWSClientTestBytes(t, &writer, data[:last])
	require.NoError(t, writer.sendClose())

	n, err := writer.Write(append([]byte{data[last]}, pong...))
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Equal(t, 1, n, "only the final data byte was consumed")
	require.ErrorIs(t, writer.sendClose(), io.ErrShortWrite)
	n, err = writer.Write(pong)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Zero(t, n)
	require.Equal(t, 3, calls)
}

type wsClientWriterTestSink func([]byte) (int, error)

func (f wsClientWriterTestSink) Write(p []byte) (int, error) { return f(p) }

func wsClientWriterTestFrame(first byte, payload []byte) []byte {
	frame := []byte{first}
	switch size := len(payload); {
	case size <= 125:
		frame = append(frame, 0x80|byte(size))
	case size <= 65535:
		frame = binary.BigEndian.AppendUint16(append(frame, 0x80|126), uint16(size))
	default:
		frame = binary.BigEndian.AppendUint64(append(frame, 0x80|127), uint64(size))
	}
	mask := [...]byte{1, 2, 3, 4}
	frame = append(frame, mask[:]...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%len(mask)])
	}
	return frame
}

func writeWSClientTestBytes(t *testing.T, w *wsClientWriter, p []byte) {
	t.Helper()
	n, err := w.Write(p)
	require.NoError(t, err)
	require.Equal(t, len(p), n)
}

func requireWSClientTestClose(t *testing.T, frame []byte) {
	t.Helper()
	const reason = "Normal closure"
	require.Len(t, frame, 6+2+len(reason))
	require.Equal(t, byte(0x88), frame[0])
	require.Equal(t, byte(0x80|(2+len(reason))), frame[1])
	payload := bytes.Clone(frame[6:])
	for i := range payload {
		payload[i] ^= frame[2+i%4]
	}
	require.Equal(t, uint16(1000), binary.BigEndian.Uint16(payload[:2]))
	require.Equal(t, reason, string(payload[2:]))
}
