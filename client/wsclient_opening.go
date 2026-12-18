package client

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"sync"
)

// wsOpeningTransport opens each connection on the calling goroutine, so the
// attempt finishes only after its dial and TLS hooks return.
type wsOpeningTransport struct {
	*http.Transport
}

func (t wsOpeningTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	addr := net.JoinHostPort(req.URL.Hostname(), req.URL.Port())
	conn, err := t.NewClientConn(req.Context(), req.URL.Scheme, addr)
	if err != nil {
		return nil, err
	}
	resp, err := conn.RoundTrip(req)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	// A successful protocol switch transfers ownership to its writable body.
	// For other responses, keep the body readable until Coder closes it.
	if _, upgraded := resp.Body.(io.ReadWriteCloser); !upgraded {
		resp.Body = wsOpeningResponseBody{ReadCloser: resp.Body, conn: conn}
	}
	return resp, nil
}

type wsOpeningResponseBody struct {
	io.ReadCloser
	conn *http.ClientConn
}

func (b wsOpeningResponseBody) Close() error {
	err := b.ReadCloser.Close()
	_ = b.conn.Close()
	return err
}

type wsOpeningAttemptKey struct{}

// wsOpeningAttempt owns the socket until the WebSocket upgrade is complete.
type wsOpeningAttempt struct {
	mu     sync.Mutex
	socket net.Conn
}

func (a *wsOpeningAttempt) close() {
	a.mu.Lock()
	socket := a.socket
	a.mu.Unlock()
	if socket != nil {
		_ = socket.Close()
	}
}

// recordWSOpeningSocket registers the TCP connection before any proxy or TLS
// handshake can block. Close the underlying socket to avoid TLS close_notify.
func recordWSOpeningSocket(ctx context.Context, conn net.Conn) error {
	attempt, ok := ctx.Value(wsOpeningAttemptKey{}).(*wsOpeningAttempt)
	if !ok {
		return nil
	}
	raw := conn
	for {
		tlsConn, ok := raw.(*tls.Conn)
		if !ok {
			break
		}
		raw = tlsConn.NetConn()
	}
	attempt.mu.Lock()
	err := ctx.Err()
	if err == nil {
		attempt.socket = raw
	}
	attempt.mu.Unlock()
	if err != nil {
		_ = raw.Close()
	}
	return err
}
