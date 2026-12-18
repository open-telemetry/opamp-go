package internal

import (
	"errors"
	"io"
	"net"
	"net/http"
)

// errWSTransportEOF distinguishes the upgraded stream ending from Coder's
// message reader reaching the end of a complete message. It must not wrap
// either EOF error because Coder can turn those into a normal message EOF.
var errWSTransportEOF = errors.New("websocket transport ended")

func readWSUpgrade(r io.Reader, p []byte) (int, error) {
	n, err := r.Read(p)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = errWSTransportEOF
	}
	return n, err
}

type wsUpgradeConn struct {
	net.Conn
	compressed *wsCompressedReader
}

func (c wsUpgradeConn) Read(p []byte) (int, error) {
	if c.compressed != nil {
		return c.compressed.Read(p)
	}
	return readWSUpgrade(c.Conn, p)
}

func (c wsUpgradeConn) Close() error {
	if c.compressed != nil {
		c.compressed.cancel()
	}
	return c.Conn.Close()
}

type wsUpgradeBody struct {
	io.ReadWriteCloser
	writer     wsClientWriter
	compressed *wsCompressedReader
}

func (b *wsUpgradeBody) Read(p []byte) (int, error) {
	if b.compressed != nil {
		return b.compressed.Read(p)
	}
	return readWSUpgrade(b.ReadWriteCloser, p)
}

func (b *wsUpgradeBody) Write(p []byte) (int, error) {
	return b.writer.Write(p)
}

func (b *wsUpgradeBody) Close() error {
	if b.compressed != nil {
		b.compressed.cancel()
	}
	return b.ReadWriteCloser.Close()
}

// WSUpgradeTransport marks transport EOF on the read-write body of an upgraded
// client connection and supplies its Close writer and message check to OnUpgrade.
// Ordinary HTTP responses retain their original body.
type WSUpgradeTransport struct {
	http.RoundTripper
	OnUpgrade func(sendClose func() error, checkCompression func(uint64) error)
	// ValidateCompression applies to permessage-deflate without context takeover.
	ValidateCompression bool
	MaxMessageSize      int64
}

func (t WSUpgradeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusSwitchingProtocols {
		if body, ok := resp.Body.(io.ReadWriteCloser); ok {
			upgraded := &wsUpgradeBody{ReadWriteCloser: body, writer: wsClientWriter{wire: body}}
			if t.ValidateCompression {
				upgraded.compressed = newWSCompressedReader(body, resp.Header, false, t.MaxMessageSize)
			}
			resp.Body = upgraded
			if t.OnUpgrade != nil {
				var checkCompression func(uint64) error
				if upgraded.compressed != nil {
					checkCompression = upgraded.compressed.checkMessage
				}
				t.OnUpgrade(upgraded.writer.sendClose, checkCompression)
			}
		}
	}
	return resp, err
}
