package internal

import (
	"bufio"
	"net"
	"net/http"
)

// HijackRecorder wraps an http.ResponseWriter and records the network
// connection taken over when the WebSocket library hijacks it during the
// upgrade. github.com/coder/websocket does not expose the underlying
// connection of an accepted WebSocket, so this is how it is obtained.
type HijackRecorder struct {
	http.ResponseWriter
	conn net.Conn
}

// NewHijackRecorder returns a HijackRecorder wrapping w.
func NewHijackRecorder(w http.ResponseWriter) *HijackRecorder {
	return &HijackRecorder{ResponseWriter: w}
}

// Hijack implements http.Hijacker by delegating to the wrapped
// http.ResponseWriter (following its Unwrap chain) and recording the result.
func (h *HijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err == nil {
		h.conn = conn
	}
	return conn, brw, err
}

// WriteHeaderNow writes the status code passed to WriteHeader if the wrapped
// http.ResponseWriter buffers it until then, as gin's does. Such a writer must
// write the status before it is hijacked, so github.com/coder/websocket calls
// WriteHeaderNow during the upgrade when the writer has it, and this wrapper
// must not hide it.
func (h *HijackRecorder) WriteHeaderNow() {
	if w, ok := h.ResponseWriter.(interface{ WriteHeaderNow() }); ok {
		w.WriteHeaderNow()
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
