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
	return writeWSMessage(ctx, conn, msg, maxMessageSize, false)
}

// WriteFragmentedWSMessage allows control frames between fragments of a large message.
func WriteFragmentedWSMessage(ctx context.Context, conn *websocket.Conn, msg proto.Message, maxMessageSize int64) error {
	return writeWSMessage(ctx, conn, msg, maxMessageSize, true)
}

func writeWSMessage(ctx context.Context, conn *websocket.Conn, msg proto.Message, maxMessageSize int64, fragment bool) error {
	// Encode header as a varint, then append the encoded message.
	buf := binary.AppendUvarint(nil, wsMsgHeader)
	buf, err := proto.MarshalOptions{}.MarshalAppend(buf, msg)
	if err != nil {
		return fmt.Errorf("marshal message: %w", err)
	}

	if err := CheckSizeLimit(int64(len(buf)), maxMessageSize, "websocket message"); err != nil {
		return err
	}

	const fragmentSize = 32 << 10
	if fragment && len(buf) > fragmentSize {
		writer, err := conn.Writer(ctx, websocket.MessageBinary)
		if err != nil {
			return fmt.Errorf("open message writer: %w", err)
		}
		for len(buf) > 0 {
			size := min(len(buf), fragmentSize)
			if _, err := writer.Write(buf[:size]); err != nil {
				_ = conn.CloseNow()
				return fmt.Errorf("write message fragment: %w", err)
			}
			buf = buf[size:]
		}
		if err := writer.Close(); err != nil {
			_ = conn.CloseNow()
			return fmt.Errorf("finish message: %w", err)
		}
		return nil
	}

	if err := conn.Write(ctx, websocket.MessageBinary, buf); err != nil {
		return fmt.Errorf("write message: %w", err)
	}
	return nil
}

// maxRetainedWSReadBuf is the largest read buffer that a WSMessageReader keeps
// while it waits for a message.
const maxRetainedWSReadBuf = 64 << 10

// WSMessageReader reads WebSocket messages into a buffer that it reuses.
//
// Reusing small buffers avoids growing a new one for every message. Before
// reading the next message, the reader releases buffers larger than
// maxRetainedWSReadBuf so an idle or stalled connection cannot retain them.
//
// The zero value is ready to use. A WSMessageReader must not be used
// concurrently.
type WSMessageReader struct {
	buf            bytes.Buffer
	maxMessageSize int64
	message        uint64
	// CompressionCheck reports a message that the upgraded stream found invalid
	// or has not yet read to the end of its final frame. Set it before use.
	CompressionCheck func(message uint64) error
}

// NewWSMessageReader sets the size check applied at the end of a read.
// The connection's own read limit still bounds allocations during the read.
func NewWSMessageReader(maxMessageSize int64) WSMessageReader {
	return WSMessageReader{maxMessageSize: maxMessageSize}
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
	if r.buf.Cap() > maxRetainedWSReadBuf {
		r.buf = bytes.Buffer{}
	}

	mt, rd, err := conn.Reader(ctx)
	if err != nil {
		return 0, nil, normalizeWSReadError(err)
	}
	r.message++

	buf := &r.buf
	buf.Reset()
	for {
		if buf.Available() < bytes.MinRead {
			buf.Grow(bytes.MinRead)
		}
		p := buf.AvailableBuffer()[:buf.Available()]
		n, err := rd.Read(p)
		if err != nil && r.CompressionCheck != nil {
			// An inflater can return EOF before the last frame or before seeing
			// an underlying error. Preserve Coder's error if the message merely
			// lacks a confirmed end.
			if validationErr := r.CompressionCheck(r.message); validationErr != nil &&
				(err == io.EOF || validationErr != errWSIncompleteMessage) {
				return mt, buf.Bytes(), normalizeWSReadError(validationErr)
			}
		}
		if err != nil && err != io.EOF {
			return mt, buf.Bytes(), normalizeWSReadError(err)
		}
		buf.Write(p[:n]) // Appends p in place.
		if err == io.EOF {
			// Coder allows a lookahead byte and can return it with EOF.
			return mt, buf.Bytes(), CheckSizeLimit(int64(buf.Len()), ResolveMaxMessageSize(r.maxMessageSize), "websocket message")
		}
	}
}

func normalizeWSReadError(err error) error {
	if errors.Is(err, errWSTransportEOF) || errors.Is(err, errWSIncompleteMessage) {
		return fmt.Errorf("%v: %w", err, io.ErrUnexpectedEOF)
	}
	var invalidCompression wsDeflateError
	if errors.As(err, &invalidCompression) {
		return fmt.Errorf("invalid WebSocket DEFLATE data: %w", invalidCompression.cause)
	}
	return err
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
