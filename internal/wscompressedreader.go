package internal

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"
)

// The inline path borrows bytes from one read and bounds the amount of work
// that runs synchronously, including when the decoded limit is disabled.
const wsDeflateInlineLimit = 8 << 10

var errWSIncompleteMessage = errors.New("WebSocket message ended before the final frame was read")

// wsCompressedReader verifies negotiated no-context-takeover DEFLATE streams.
// Coder can treat an unexpected EOF from the inflater as a completed message.
// OpAMP checks the recorded result before delivering each message. Frame bytes
// are passed through unchanged so Coder still handles WebSocket framing,
// control frames, decompression for delivery, and the message size limit.
type wsCompressedReader struct {
	wire           io.Reader
	ctx            context.Context
	cancel         context.CancelFunc
	maxMessageSize int64
	clientFrames   bool

	header              [14]byte
	headerLen           int
	payloadLeft         uint64
	mask                [4]byte
	maskOffset          int
	frameData           bool
	frameFinal          bool
	check               *wsDeflateCheck
	message             uint64
	lastCompleteMessage uint64
	validationStopped   bool
	invalidMessage      uint64
	validationErr       error
}

func newWSCompressedReader(wire io.Reader, header http.Header, clientFrames bool, maxMessageSize int64) *wsCompressedReader {
	for _, value := range header.Values("Sec-WebSocket-Extensions") {
		for extension := range strings.SplitSeq(value, ",") {
			name, _, _ := strings.Cut(extension, ";")
			if strings.TrimSpace(name) == "permessage-deflate" {
				ctx, cancel := context.WithCancel(context.Background())
				return &wsCompressedReader{
					wire: wire, ctx: ctx, cancel: cancel,
					maxMessageSize: maxMessageSize, clientFrames: clientFrames,
				}
			}
		}
	}
	return nil
}

func (r *wsCompressedReader) Read(p []byte) (int, error) {
	if r.validationErr != nil {
		return 0, r.validationErr
	}
	n, err := readWSUpgrade(r.wire, p)
	if accepted, validationErr := r.validateFrames(p[:n]); validationErr != nil {
		r.validationErr = validationErr
		r.cancel()
		return accepted, validationErr
	}
	if err != nil {
		if r.check != nil {
			r.invalidMessage, r.validationErr = r.message, err
			r.check = nil
		}
		r.cancel()
	}
	return n, err
}

func (r *wsCompressedReader) validateFrames(p []byte) (int, error) {
	for pos := 0; pos < len(p) && !r.validationStopped; {
		if r.payloadLeft == 0 {
			n, ready := r.readHeader(p[pos:])
			pos += n
			if !ready {
				break
			}
			compressed, err := r.startFrame()
			if err != nil {
				return pos - 1, err
			}
			if r.validationStopped {
				break
			}
			if compressed {
				if r.frameFinal && r.payloadLeft <= min(uint64(len(p)-pos), wsDeflateInlineLimit) {
					end := pos + int(r.payloadLeft)
					payload := p[pos:end]
					r.toggleMask(payload)
					err := checkWSDeflateInline(r.ctx, payload, r.maxMessageSize)
					r.toggleMask(payload)
					r.payloadLeft = 0
					pos = end
					if err != nil {
						return pos, r.invalidDeflate(err)
					}
					r.lastCompleteMessage = r.message
					continue
				}
				r.check = newWSDeflateCheck(r.ctx, r.maxMessageSize)
			}
		}

		n := int(min(r.payloadLeft, uint64(len(p)-pos)))
		if r.frameData && r.check != nil && n > 0 {
			r.checkPayload(p[pos : pos+n])
		}
		pos += n
		r.payloadLeft -= uint64(n)
		if r.payloadLeft == 0 && r.frameData && r.frameFinal {
			if r.check != nil {
				err := r.check.finish()
				r.check = nil
				if err != nil {
					return pos, r.invalidDeflate(err)
				}
			}
			r.lastCompleteMessage = r.message
		}
	}
	return len(p), nil
}

func (r *wsCompressedReader) invalidDeflate(err error) error {
	// Pass the complete frame so Coder unmasks its bytes. The message check
	// catches the recorded error even if Coder reports success.
	r.invalidMessage = r.message
	return wsDeflateError{cause: err}
}

func (r *wsCompressedReader) checkMessage(message uint64) error {
	if r.invalidMessage != 0 && message == r.invalidMessage {
		return r.validationErr
	}
	if message > r.lastCompleteMessage {
		return errWSIncompleteMessage
	}
	return nil
}

func (r *wsCompressedReader) readHeader(p []byte) (int, bool) {
	consumed := 0
	if r.headerLen < 2 {
		consumed = copy(r.header[r.headerLen:2], p)
		r.headerLen += consumed
		if r.headerLen < 2 {
			return consumed, false
		}
	}
	headerSize := 2
	switch r.header[1] & 0x7f {
	case 126:
		headerSize += 2
	case 127:
		headerSize += 8
	}
	if r.header[1]&0x80 != 0 {
		headerSize += len(r.mask)
	}
	n := copy(r.header[r.headerLen:headerSize], p[consumed:])
	r.headerLen += n
	return consumed + n, r.headerLen == headerSize
}

func (r *wsCompressedReader) startFrame() (compressed bool, err error) {
	masked := r.header[1]&0x80 != 0
	if masked != r.clientFrames {
		return false, errors.New("invalid WebSocket frame masking")
	}
	r.payloadLeft = uint64(r.header[1] & 0x7f)
	switch r.payloadLeft {
	case 126:
		r.payloadLeft = uint64(binary.BigEndian.Uint16(r.header[2:4]))
	case 127:
		r.payloadLeft = binary.BigEndian.Uint64(r.header[2:10])
		if r.payloadLeft>>63 != 0 {
			return false, errors.New("invalid WebSocket frame length")
		}
	}
	if masked {
		copy(r.mask[:], r.header[r.headerLen-len(r.mask):r.headerLen])
		r.maskOffset = 0
	}
	r.headerLen = 0
	opcode := r.header[0] & 0x0f
	r.frameData = opcode == 0 || opcode == 1 || opcode == 2
	r.frameFinal = r.header[0]&0x80 != 0
	if r.check != nil && !r.canContinueMessage(opcode) {
		// Coder handles close and framing errors. Bytes read ahead beyond an
		// interruption must never mark the unfinished message as complete.
		r.check.abort()
		r.check = nil
		r.validationStopped = true
		return false, nil
	}
	if opcode == 1 || opcode == 2 {
		r.message++
		return r.header[0]&0x40 != 0, nil
	}
	return false, nil
}

func (r *wsCompressedReader) canContinueMessage(opcode byte) bool {
	if r.header[0]&0x70 != 0 {
		return false
	}
	switch opcode {
	case 0: // Continuation.
		return true
	case 9, 10: // Ping and pong can be interleaved with data frames.
		return r.frameFinal && r.payloadLeft <= 125
	default:
		return false
	}
}

func (r *wsCompressedReader) checkPayload(p []byte) {
	if !r.clientFrames {
		r.check.write(p)
		return
	}
	// Restore the masked bytes after the verifier has consumed them.
	r.toggleMask(p)
	r.check.write(p)
	r.toggleMask(p)
	r.maskOffset = (r.maskOffset + len(p)) % len(r.mask)
}

func (r *wsCompressedReader) toggleMask(p []byte) {
	if r.clientFrames {
		for i := range p {
			p[i] ^= r.mask[(r.maskOffset+i)%len(r.mask)]
		}
	}
}

// Do not expose the inflater's EOF to Coder's errors.Is checks. The OpAMP
// reader unwraps this error after Coder returns it.
type wsDeflateError struct {
	cause error
}

func (e wsDeflateError) Error() string {
	return "invalid WebSocket DEFLATE data: " + e.cause.Error()
}
