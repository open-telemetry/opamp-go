package internal

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWSReadLimit(t *testing.T) {
	assert.Equal(t, int64(-1), WSReadLimit(-1), "negative size means unlimited")
	assert.Equal(t, int64(-1), WSReadLimit(-100), "negative size means unlimited")
	assert.Equal(t, int64(0), WSReadLimit(0))
	assert.Equal(t, int64(1024), WSReadLimit(1024))
}

func TestWSMessageReader(t *testing.T) {
	large := bytes.Repeat([]byte("b"), 100<<10)
	messages := [][]byte{
		bytes.Repeat([]byte("a"), 10),
		bytes.Repeat([]byte("b"), 20),
		large,
		bytes.Repeat([]byte("c"), 3),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for _, m := range messages {
			if err := conn.Write(r.Context(), websocket.MessageBinary, m); err != nil {
				return
			}
		}
		// Wait for the client to close the connection.
		_, _, _ = conn.Read(r.Context())
	}))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.Dial(context.Background(), srv.URL, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	conn.SetReadLimit(-1)

	var r WSMessageReader
	read := func(want []byte) {
		t.Helper()
		mt, got, err := r.ReadMessage(context.Background(), conn)
		require.NoError(t, err)
		assert.Equal(t, websocket.MessageBinary, mt)
		assert.Equal(t, want, got)
	}

	read(messages[0])
	smallBuffer := &r.buf.Bytes()[0]
	read(messages[1])
	assert.Same(t, smallBuffer, &r.buf.Bytes()[0], "the small buffer is reused")
	read(messages[2])
	require.Greater(t, r.buf.Cap(), maxRetainedWSReadBuf)
	read(messages[3])
	assert.LessOrEqual(t, r.buf.Cap(), maxRetainedWSReadBuf)
}

func TestWSMessageReaderReleasesBufferBeforeRead(t *testing.T) {
	large := bytes.Repeat([]byte("a"), 100<<10)
	headerWritten := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := NewHijackRecorder(w)
		conn, err := websocket.Accept(recorder, r, nil)
		if err != nil {
			headerWritten <- err
			return
		}
		defer conn.CloseNow()
		if err := conn.Write(r.Context(), websocket.MessageBinary, large); err != nil {
			headerWritten <- err
			return
		}
		// Send the header of a one-byte binary message and withhold the payload.
		_, err = recorder.Conn().Write([]byte{0x82, 0x01})
		headerWritten <- err
		if err != nil {
			return
		}
		_, _, _ = conn.Read(r.Context())
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, srv.URL, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	conn.SetReadLimit(-1)

	var r WSMessageReader
	_, got, err := r.ReadMessage(ctx, conn)
	require.NoError(t, err)
	require.Equal(t, large, got)
	require.Greater(t, r.buf.Cap(), maxRetainedWSReadBuf)
	select {
	case err := <-headerWritten:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	readCtx, cancelRead := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelRead()
	mt, got, err := r.ReadMessage(readCtx, conn)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, websocket.MessageBinary, mt)
	assert.Empty(t, got)
	assert.LessOrEqual(t, r.buf.Cap(), maxRetainedWSReadBuf)
}
