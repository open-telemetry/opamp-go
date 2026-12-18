package internal

import (
	"context"
	"io"
	"net"
	"sync"
)

// wsServerPingWriter inserts unmasked server Pings only between frames. Coder's
// Ping waits for a matching Pong, while the OpAMP keepalive sends on a fixed
// interval and checks for any incoming traffic separately.
type wsServerPingWriter struct {
	wire io.Writer
	mu   sync.Mutex

	frame    wsFrameBoundary
	boundary chan struct{}
	closing  bool
}

func (w *wsServerPingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	n, err := w.wire.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	w.closing = w.closing || err != nil
	for len(p) > 0 && !w.closing {
		if w.frame.atBoundary() && p[0]&0x0f == wsCloseOpcode {
			w.closing = true
			break
		}
		p = p[w.frame.advance(p):]
	}
	if w.boundary != nil && (w.closing || w.frame.atBoundary()) {
		close(w.boundary)
		w.boundary = nil
	}
	return n, err
}

func (w *wsServerPingWriter) ping(ctx context.Context) error {
	for {
		w.mu.Lock()
		if err := ctx.Err(); err != nil {
			w.mu.Unlock()
			return err
		}
		if w.closing {
			w.mu.Unlock()
			return net.ErrClosed
		}
		if w.frame.atBoundary() {
			frame := [2]byte{0x89, 0} // FIN, Ping, no payload.
			n, err := w.wire.Write(frame[:])
			if err == nil && n != len(frame) {
				err = io.ErrShortWrite
			}
			w.closing = err != nil
			w.mu.Unlock()
			return err
		}
		if w.boundary == nil {
			w.boundary = make(chan struct{})
		}
		boundary := w.boundary
		w.mu.Unlock()
		select {
		case <-boundary:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
