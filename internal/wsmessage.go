package internal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
)

// Message header is currently uint64 zero value.
const wsMsgHeader = uint64(0)

// StripWSMessageHeader returns the Protobuf bytes of a websocket message
// without the optional header, for callers that choose the message type at
// runtime.
func StripWSMessageHeader(bytes []byte) ([]byte, error) {
	// Message header is optional until the end of grace period that ends Feb 1, 2023.
	// Check if the header is present.
	if len(bytes) > 0 && bytes[0] == 0 {
		// New message format. The Protobuf message is preceded by a zero byte header.
		// Decode the header.
		header, n := binary.Uvarint(bytes)
		if header != wsMsgHeader {
			return nil, errors.New("unexpected non-zero header")
		}
		// Skip the header. It really is just a single zero byte for now.
		bytes = bytes[n:]
	}
	// If no header was present (the "if" check above), then this is the old
	// message format. No header is present.
	return bytes, nil
}

// DecodeWSMessage decodes a websocket message as bytes into a proto.Message.
func DecodeWSMessage(bytes []byte, msg proto.Message) error {
	protoBytes, err := StripWSMessageHeader(bytes)
	if err != nil {
		return err
	}
	return proto.Unmarshal(protoBytes, msg)
}

// WriteWSMessage encodes msg, preceded by the message header, and writes it to
// conn as a single binary WebSocket message.
//
// Note that github.com/coder/websocket closes the connection if ctx is done
// before the write completes.
func WriteWSMessage(ctx context.Context, conn *websocket.Conn, msg proto.Message, maxMessageSize int64) error {
	// Encode header as a varint, then append the encoded message.
	buf := binary.AppendUvarint(nil, wsMsgHeader)
	buf, err := proto.MarshalOptions{}.MarshalAppend(buf, msg)
	if err != nil {
		return fmt.Errorf("marshal message: %w", err)
	}

	if err := CheckSizeLimit(int64(len(buf)), maxMessageSize, "websocket message"); err != nil {
		return err
	}

	if err := conn.Write(ctx, websocket.MessageBinary, buf); err != nil {
		return fmt.Errorf("write message: %w", err)
	}
	return nil
}

// maxRetainedWSReadBuf is the largest message for which a WSMessageReader
// keeps a larger read buffer. A buffer grown for a large message is reused
// while large messages follow, and released once a message that fits in
// maxRetainedWSReadBuf has been read.
const maxRetainedWSReadBuf = 64 << 10

// WSMessageReader reads WebSocket messages into a buffer that it reuses.
//
// Reusing the buffer avoids growing a new one for every message, and keeps the
// number of reads per message, each of which costs a timer when the context
// can be cancelled, independent of the message size. A buffer grown for a
// large message is kept while large messages follow, so that they reuse it,
// and released before waiting for the message after a small one, so that a
// connection does not hold on to it.
//
// The zero value is ready to use. A WSMessageReader must not be used
// concurrently.
type WSMessageReader struct {
	buf bytes.Buffer
}

// ReadMessage reads the next message from conn and returns its type and
// bytes. The bytes are only valid until the next call to ReadMessage.
//
// If reading fails before a message starts, the message type is 0 and there
// are no bytes. If it fails during a message, they are the message's type and
// the part of it that was read. Bytes returned with the error by the failing
// read are left out: github.com/coder/websocket returns the payload of a frame
// it could not read completely without unmasking it.
func (r *WSMessageReader) ReadMessage(ctx context.Context, conn *websocket.Conn) (websocket.MessageType, []byte, error) {
	buf := &r.buf
	if buf.Cap() > maxRetainedWSReadBuf && buf.Len() <= maxRetainedWSReadBuf {
		// The last message did not need the large buffer.
		*buf = bytes.Buffer{}
	}
	mt, rd, err := conn.Reader(ctx)
	if err != nil {
		return 0, nil, err
	}
	buf.Reset()
	for {
		if buf.Available() < bytes.MinRead {
			buf.Grow(bytes.MinRead)
		}
		p := buf.AvailableBuffer()[:buf.Available()]
		n, err := rd.Read(p)
		if err != nil && err != io.EOF {
			return mt, buf.Bytes(), err
		}
		buf.Write(p[:n]) // Appends p in place.
		if err == io.EOF {
			return mt, buf.Bytes(), nil
		}
	}
}

// WSReadLimit converts an OpAMP max message size (negative means unlimited)
// into a read limit for (*websocket.Conn).SetReadLimit. The WebSocket library
// applies a 32 KiB limit unless it is told otherwise, so the limit must always
// be set.
func WSReadLimit(maxMessageSize int64) int64 {
	if maxMessageSize < 0 {
		return -1
	}
	return maxMessageSize
}
