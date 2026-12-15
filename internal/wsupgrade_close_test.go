package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestWSUpgradeTransportDeliversFragmentsAndPongAfterClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fragmentSent := make(chan struct{})
	peerDone := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerDone <- serveWSUpgradeClosePeer(ctx, w, r, fragmentSent)
	}))
	defer server.Close()

	var sendClose func() error
	conn, _, err := websocket.Dial(ctx, server.URL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: WSUpgradeTransport{
			RoundTripper: server.Client().Transport,
			OnUpgrade:    func(closeFrame func() error, _ func(uint64) error) { sendClose = closeFrame },
		}},
	})
	require.NoError(t, err)
	defer conn.CloseNow()
	require.NotNil(t, sendClose)

	select {
	case <-fragmentSent:
	case err := <-peerDone:
		t.Fatalf("peer stopped before sending the fragment: %v", err)
	case <-ctx.Done():
		t.Fatal("peer did not send the fragment")
	}
	require.NoError(t, sendClose())
	mt, data, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageBinary, mt)
	require.Equal(t, []byte("hi!"), data)
	_, _, err = conn.Read(ctx)
	require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err), "%v", err)
	select {
	case err := <-peerDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("peer did not finish checking the close handshake")
	}
}

func serveWSUpgradeClosePeer(ctx context.Context, w http.ResponseWriter, r *http.Request, fragmentSent chan<- struct{}) error {
	recorder := NewHijackRecorder(w)
	peer, err := websocket.Accept(recorder, r, nil)
	if err != nil {
		return err
	}
	defer peer.CloseNow()
	conn := recorder.Conn()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	// Start the binary message and send a Ping before the client starts closing.
	if _, err := conn.Write([]byte{0x02, 2, 'h', 'i', 0x89, 1, 'p'}); err != nil {
		return err
	}
	close(fragmentSent)
	if err := readWSUpgradeTestControl(conn, 0x88, append([]byte{3, 232}, "Normal closure"...)); err != nil {
		return fmt.Errorf("reading client Close: %w", err)
	}
	if err := readWSUpgradeTestControl(conn, 0x8a, []byte{'p'}); err != nil {
		return fmt.Errorf("reading client Pong: %w", err)
	}
	// Finish the pending message and acknowledge the client's Close.
	if _, err := conn.Write([]byte{0x80, 1, '!', 0x88, 2, 3, 232}); err != nil {
		return err
	}
	var extra [1]byte
	if n, err := io.ReadFull(conn, extra[:]); n != 0 || !errors.Is(err, io.EOF) {
		return fmt.Errorf("expected EOF after peer Close, got %d bytes and %v", n, err)
	}
	return nil
}

func readWSUpgradeTestControl(r io.Reader, first byte, want []byte) error {
	var header [6]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	if header[0] != first || header[1] != 0x80|byte(len(want)) {
		return fmt.Errorf("unexpected control frame header: %x", header[:2])
	}
	payload := make([]byte, len(want))
	if _, err := io.ReadFull(r, payload); err != nil {
		return err
	}
	for i := range payload {
		payload[i] ^= header[2+i%4]
	}
	if !bytes.Equal(payload, want) {
		return fmt.Errorf("control frame payload %x, want %x", payload, want)
	}
	return nil
}
