package internal

import (
	"bufio"
	"net"
	"net/http"
	"time"
)

// HijackRecorder wraps an http.ResponseWriter and records the network
// connection taken over when the WebSocket library hijacks it during the
// upgrade. github.com/coder/websocket does not expose the underlying
// connection of an accepted WebSocket, so this is how it is obtained.
type HijackRecorder struct {
	http.ResponseWriter
	conn net.Conn
}

// CanHijack reports whether w, or a writer in its Unwrap chain, implements
// http.Hijacker, the same way github.com/coder/websocket looks for it.
//
// A HijackRecorder always implements http.Hijacker, and the WebSocket library
// writes the 101 response before it hijacks the connection. Wrap only writers
// for which CanHijack is true, so that an upgrade that cannot succeed is
// rejected before a 101 response is sent.
func CanHijack(w http.ResponseWriter) bool {
	for {
		switch t := w.(type) {
		case http.Hijacker:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			w = t.Unwrap()
		default:
			return false
		}
	}
}

// NewHijackRecorder returns a HijackRecorder wrapping w.
func NewHijackRecorder(w http.ResponseWriter) *HijackRecorder {
	return &HijackRecorder{ResponseWriter: w}
}

// Hijack implements http.Hijacker by delegating to the wrapped
// http.ResponseWriter (following its Unwrap chain) and recording the result.
func (h *HijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err != nil {
		return conn, brw, err
	}
	// Any deadline left by the HTTP server applies only to the handshake.
	_ = conn.SetDeadline(time.Time{})
	h.conn = conn
	// Accept preserves any buffered bytes and then reads the transport
	// through the connection returned here.
	return wsUpgradeConn{conn}, brw, nil
}

// WriteHeaderNow writes the status code passed to WriteHeader if the wrapped
// http.ResponseWriter, or a writer in its Unwrap chain, buffers it until then,
// as gin's does. Such a writer must write the status before it is hijacked, so
// github.com/coder/websocket calls WriteHeaderNow during the upgrade when the
// writer has it, and this wrapper must not hide it. Like Hijack, it follows
// the Unwrap chain, so that middleware wrapping such a writer does not hide it
// either.
func (h *HijackRecorder) WriteHeaderNow() {
	w := h.ResponseWriter
	for {
		switch t := w.(type) {
		case interface{ WriteHeaderNow() }:
			t.WriteHeaderNow()
			return
		case interface{ Unwrap() http.ResponseWriter }:
			w = t.Unwrap()
		default:
			return
		}
	}
}

// Unwrap returns the wrapped http.ResponseWriter.
func (h *HijackRecorder) Unwrap() http.ResponseWriter {
	return h.ResponseWriter
}

// Conn returns the hijacked connection, or nil if Hijack was not called or
// failed.
func (h *HijackRecorder) Conn() net.Conn {
	return h.conn
}
