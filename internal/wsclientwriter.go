package internal

import (
	"crypto/rand"
	"encoding/binary"
	"io"
	"sync"
)

// wsClientWriter lets OpAMP send a Close without invoking Coder's draining
// close handshake. It serializes that one masked control frame with Coder's
// writes, including automatic Pongs, and drops the duplicate Close Coder
// generates in response to the peer. The reader stays with Coder throughout.
// The sender requests Close after its final application write.
type wsClientWriter struct {
	wire io.Writer
	mu   sync.Mutex

	frame       wsFrameBoundary
	dropFrame   bool
	closeQueued bool
	closeSent   bool
	writeErr    error
}

const (
	wsCloseOpcode   = 8
	wsNormalClosure = 1000
)

func (w *wsClientWriter) sendClose() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.writeErr != nil || w.closeSent {
		return w.writeErr
	}
	if !w.frame.atBoundary() {
		w.closeQueued = true
		return nil
	}
	return w.writeClose()
}

func (w *wsClientWriter) writeClose() error {
	const reason = "Normal closure"
	const payloadSize = 2 + len(reason)
	var frame [6 + payloadSize]byte
	frame[0] = 0x80 | wsCloseOpcode     // FIN, Close.
	frame[1] = 0x80 | byte(payloadSize) // Client frames must be masked.
	mask, payload := frame[2:6], frame[6:]
	rand.Read(mask)
	binary.BigEndian.PutUint16(payload, wsNormalClosure)
	copy(payload[2:], reason)
	for i := range payload {
		payload[i] ^= mask[i%len(mask)]
	}
	w.closeSent = true
	w.closeQueued = false
	_, err := w.write(frame[:])
	return err
}

func (w *wsClientWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.writeErr != nil {
		return 0, w.writeErr
	}

	// An io.Writer call can contain part of a frame or several frames. Keep
	// the common path as one write and split only to omit or insert a Close.
	start := 0
	for pos := 0; pos < len(p); {
		if w.frame.atBoundary() {
			isClose := p[pos]&0x0f == wsCloseOpcode
			w.dropFrame = isClose && w.closeSent
			w.closeSent = w.closeSent || isClose
		}
		end := pos + w.frame.advance(p[pos:])
		if w.dropFrame {
			if n, err := w.write(p[start:pos]); err != nil {
				return start + n, err
			}
			start = end
		}
		pos = end
		if w.closeQueued && w.frame.atBoundary() {
			if n, err := w.write(p[start:pos]); err != nil {
				return start + n, err
			}
			start = pos
			if err := w.writeClose(); err != nil {
				return start, err
			}
		}
	}
	n, err := w.write(p[start:])
	return start + n, err
}

func (w *wsClientWriter) write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := w.wire.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	// After a partial write we cannot safely resume at a frame boundary.
	w.writeErr = err
	return n, err
}

// wsFrameBoundary tracks only the length of frames emitted by Coder. Mask
// bytes travel with the payload, which can be skipped without inspecting it.
type wsFrameBoundary struct {
	header    [10]byte
	headerLen int
	remaining uint64
}

func (f *wsFrameBoundary) atBoundary() bool { return f.headerLen == 0 }

func (f *wsFrameBoundary) advance(p []byte) int {
	consumed := 0
	if f.remaining == 0 {
		if f.headerLen < 2 {
			consumed = copy(f.header[f.headerLen:2], p)
			f.headerLen += consumed
			if f.headerLen < 2 {
				return consumed
			}
		}
		length := uint64(f.header[1] & 0x7f)
		headerSize := 2
		switch length {
		case 126:
			headerSize = 4
		case 127:
			headerSize = 10
		}
		n := copy(f.header[f.headerLen:headerSize], p[consumed:])
		f.headerLen += n
		consumed += n
		if f.headerLen < headerSize {
			return consumed
		}
		switch headerSize {
		case 4:
			length = uint64(binary.BigEndian.Uint16(f.header[2:4]))
		case 10:
			length = binary.BigEndian.Uint64(f.header[2:10])
		}
		f.remaining = length
		if f.header[1]&0x80 != 0 {
			f.remaining += 4
		}
	}
	n := min(f.remaining, uint64(len(p)-consumed))
	f.remaining -= n
	if f.remaining == 0 {
		f.headerLen = 0
	}
	return consumed + int(n)
}
