package internal

import (
	"bufio"
	"bytes"
	"context"
	"io"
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
	conn          net.Conn
	initialHeader http.Header
	upgradeHeader http.Header
	hijacked      bool

	validateCompression bool
	maxMessageSize      int64
	compressed          *wsCompressedReader
	pingWriter          *wsServerPingWriter
}

// CanHijack reports whether w, or a writer in its Unwrap chain, implements
// http.Hijacker, the same way github.com/coder/websocket looks for it.
//
// A HijackRecorder always implements http.Hijacker. Wrap only writers for
// which CanHijack is true so the library can detect unsupported hijacking.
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
	return &HijackRecorder{ResponseWriter: w, initialHeader: w.Header().Clone()}
}

// ValidateCompression enables checks for negotiated DEFLATE without context takeover.
func (h *HijackRecorder) ValidateCompression(maxMessageSize int64) {
	h.validateCompression = true
	h.maxMessageSize = maxMessageSize
}

// EnablePings returns a function that writes a Ping without waiting for a Pong.
// Enable it before the handshake and call the returned function after it succeeds.
// The caller must close the transport if a network write exceeds its deadline.
func (h *HijackRecorder) EnablePings() func(context.Context) error {
	h.pingWriter = &wsServerPingWriter{}
	return h.pingWriter.ping
}

func (h *HijackRecorder) Header() http.Header {
	if h.hijacked && h.upgradeHeader != nil {
		return h.upgradeHeader
	}
	return h.ResponseWriter.Header()
}

func (h *HijackRecorder) WriteHeader(status int) {
	if h.hijacked {
		return
	}
	// Coder writes 101 before calling Hijack. Hold it until the network
	// connection is ours so that a failed hijack can still return an HTTP error.
	if status == http.StatusSwitchingProtocols {
		h.upgradeHeader = h.ResponseWriter.Header().Clone()
		return
	}
	h.ResponseWriter.WriteHeader(status)
}

func (h *HijackRecorder) Write(p []byte) (int, error) {
	if h.hijacked {
		return 0, http.ErrHijacked
	}
	return h.ResponseWriter.Write(p)
}

// Hijack implements http.Hijacker by delegating to the wrapped
// http.ResponseWriter (following its Unwrap chain) and recording the result.
func (h *HijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err != nil {
		if h.upgradeHeader != nil {
			h.restoreUpgradeHeaders()
		}
		return conn, brw, err
	}
	h.hijacked = true
	// Any deadline left by the HTTP server applies only to the handshake.
	_ = conn.SetDeadline(time.Time{})
	if h.upgradeHeader != nil {
		if err := writeSwitchingProtocols(brw.Writer, h.upgradeHeader); err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
	}
	h.conn = conn
	upgraded := wsUpgradeConn{Conn: conn}
	if h.validateCompression {
		upgraded.compressed = newWSCompressedReader(conn, h.Header(), true, h.maxMessageSize)
		h.compressed = upgraded.compressed
		if upgraded.compressed != nil {
			// Route any prefetched frame bytes through the verifier too. Preserve
			// them before resetting the reader Coder receives from Hijack.
			if buffered, _ := brw.Reader.Peek(brw.Reader.Buffered()); len(buffered) > 0 {
				upgraded.compressed.wire = io.MultiReader(bytes.NewReader(bytes.Clone(buffered)), conn)
				brw.Reader.Reset(upgraded)
			}
		}
	}
	if h.pingWriter != nil {
		h.pingWriter.wire = conn
		brw.Writer.Reset(h.pingWriter)
	}
	return upgraded, brw, nil
}

// CompressionCheck returns the result of validating a received message, by
// its one-based position among data messages on this connection.
func (h *HijackRecorder) CompressionCheck() func(uint64) error {
	if h.compressed != nil {
		return h.compressed.checkMessage
	}
	return nil
}

func (h *HijackRecorder) restoreUpgradeHeaders() {
	header := h.Header()
	// Restore the headers Coder sets while preparing 101 before it writes 500.
	for _, key := range []string{"Connection", "Upgrade", "Sec-Websocket-Accept", "Sec-Websocket-Protocol", "Sec-Websocket-Extensions"} {
		if value, ok := h.initialHeader[key]; ok {
			header[key] = value
		} else {
			delete(header, key)
		}
	}
}

func writeSwitchingProtocols(w *bufio.Writer, header http.Header) error {
	if _, err := w.WriteString("HTTP/1.1 101 Switching Protocols\r\n"); err != nil {
		return err
	}
	exclude := make(map[string]bool)
	for name := range header {
		switch http.CanonicalHeaderKey(name) {
		case "Content-Length", "Transfer-Encoding", "Trailer":
			exclude[name] = true
		}
	}
	if err := header.WriteSubset(w, exclude); err != nil {
		return err
	}
	if _, err := w.WriteString("\r\n"); err != nil {
		return err
	}
	return w.Flush()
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
