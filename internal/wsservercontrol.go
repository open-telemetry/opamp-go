package internal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// WSServerControlWriter serializes unmasked server control frames with
// Coder's writes. Controls can be inserted only between WebSocket frames.
type WSServerControlWriter struct {
	wire  net.Conn
	abort func(net.Conn)

	// writeLock protects the wire and the frame state. A control can stop
	// waiting for this lock when its context expires.
	writeLock  chan struct{}
	frame      wsFrameBoundary
	closing    bool
	stopWrites bool

	pendingMu  sync.Mutex
	pending    []*wsServerControl
	hasPending atomic.Bool
}

type wsServerControl struct {
	ctx     context.Context
	opcode  byte
	payload []byte
	result  chan error
}

func newWSServerControlWriter(abort func(net.Conn)) *WSServerControlWriter {
	return &WSServerControlWriter{abort: abort, writeLock: make(chan struct{}, 1)}
}

func (w *WSServerControlWriter) Write(p []byte) (int, error) {
	w.writeLock <- struct{}{}
	defer func() { <-w.writeLock }()

	written := 0
	for {
		w.flushControls()
		if len(p) == 0 {
			return written, nil
		}
		if w.stopWrites {
			return written, net.ErrClosed
		}

		size := len(p)
		if !w.closing && w.hasPending.Load() {
			// A buffered write can span multiple frames. Finish the current
			// frame first and send queued controls before the next one.
			frame := w.frame
			size = frame.advance(p)
		}
		n, err := w.wire.Write(p[:size])
		written += n
		if err == nil && n != size {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.closing = true
			w.flushControls()
			return written, err
		}
		w.observeFrames(p[:n])
		p = p[n:]
	}
}

func (w *WSServerControlWriter) observeFrames(p []byte) {
	for len(p) > 0 && !w.closing {
		if w.frame.atBoundary() && p[0]&0x0f == wsCloseOpcode {
			w.closing = true
			break
		}
		p = p[w.frame.advance(p):]
	}
}

// Ping writes a Ping without waiting for a Pong.
func (w *WSServerControlWriter) Ping(ctx context.Context) error {
	const pingOpcode = 9
	return w.control(ctx, pingOpcode, nil)
}

// Pong replies to a Ping with the same payload.
func (w *WSServerControlWriter) Pong(ctx context.Context, payload []byte) error {
	const pongOpcode = 10
	return w.control(ctx, pongOpcode, payload)
}

// SendClose writes a Close frame. The caller closes the transport afterwards.
func (w *WSServerControlWriter) SendClose(ctx context.Context, code uint16, reason string) error {
	payload := binary.BigEndian.AppendUint16(nil, code)
	return w.control(ctx, wsCloseOpcode, append(payload, reason...))
}

func (w *WSServerControlWriter) control(ctx context.Context, opcode byte, payload []byte) error {
	if len(payload) > 125 {
		return errors.New("WebSocket control payload exceeds 125 bytes")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	req := &wsServerControl{ctx: ctx, opcode: opcode, payload: bytes.Clone(payload), result: make(chan error, 1)}
	w.pendingMu.Lock()
	w.pending = append(w.pending, req)
	w.hasPending.Store(true)
	w.pendingMu.Unlock()
	defer w.removeControl(req)

	select {
	case err := <-req.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case w.writeLock <- struct{}{}:
		// The caller's deadline applies to its own frame. Let application
		// writes service the queue when they reach a frame boundary.
		if (w.closing || w.frame.atBoundary()) && w.removeControl(req) {
			w.sendControl(req)
		}
		<-w.writeLock
	}
	select {
	case err := <-req.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *WSServerControlWriter) removeControl(req *wsServerControl) bool {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	i := slices.Index(w.pending, req)
	if i < 0 {
		return false
	}
	w.pending = slices.Delete(w.pending, i, i+1)
	w.hasPending.Store(len(w.pending) > 0)
	return true
}

func (w *WSServerControlWriter) takeControls() []*wsServerControl {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	batch := w.pending
	w.pending = nil
	w.hasPending.Store(false)
	return batch
}

// flushControls runs with the write lock held.
func (w *WSServerControlWriter) flushControls() {
	if w.hasPending.Load() && (w.closing || w.frame.atBoundary()) {
		// New requests can wait for the next boundary while we complete
		// this batch and let the application write make progress.
		for _, req := range w.takeControls() {
			w.sendControl(req)
		}
	}
}

// sendControl runs with the write lock held at a frame boundary or while closing.
func (w *WSServerControlWriter) sendControl(req *wsServerControl) {
	if w.closing {
		req.result <- net.ErrClosed
		return
	}
	if err := req.ctx.Err(); err != nil {
		req.result <- err
		return
	}

	err := w.writeControl(req)
	w.closing = err != nil || req.opcode == wsCloseOpcode
	w.stopWrites = w.closing
	if err != nil && w.abort != nil {
		// A partial control frame leaves the wire unusable.
		w.abort(w.wire)
	}
	req.result <- err
}

func (w *WSServerControlWriter) writeControl(req *wsServerControl) error {
	if deadline, ok := req.ctx.Deadline(); ok {
		if err := w.wire.SetWriteDeadline(deadline); err != nil {
			return err
		}
		defer w.wire.SetWriteDeadline(time.Time{})
	}
	var frame [2 + 125]byte
	frame[0] = 0x80 | req.opcode // FIN, unmasked server frame.
	frame[1] = byte(len(req.payload))
	length := 2 + copy(frame[2:], req.payload)
	n, err := w.wire.Write(frame[:length])
	if err == nil && n != length {
		return io.ErrShortWrite
	}
	return err
}
