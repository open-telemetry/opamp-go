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
}

func (c wsUpgradeConn) Read(p []byte) (int, error) {
	return readWSUpgrade(c.Conn, p)
}

type wsUpgradeBody struct {
	io.ReadWriteCloser
	writer wsClientWriter
}

func (b *wsUpgradeBody) Read(p []byte) (int, error) {
	return readWSUpgrade(b.ReadWriteCloser, p)
}

func (b *wsUpgradeBody) Write(p []byte) (int, error) {
	return b.writer.Write(p)
}

// WSUpgradeTransport marks transport EOF on the read-write body of an upgraded
// client connection and supplies the write-side Close callback to OnUpgrade.
// Ordinary HTTP responses retain their original body.
type WSUpgradeTransport struct {
	http.RoundTripper
	OnUpgrade func(sendClose func() error)
}

func (t WSUpgradeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusSwitchingProtocols {
		if body, ok := resp.Body.(io.ReadWriteCloser); ok {
			upgraded := &wsUpgradeBody{ReadWriteCloser: body, writer: wsClientWriter{wire: body}}
			resp.Body = upgraded
			if t.OnUpgrade != nil {
				t.OnUpgrade(upgraded.writer.sendClose)
			}
		}
	}
	return resp, err
}
