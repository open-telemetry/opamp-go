package internal

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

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
