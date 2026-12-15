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
		large,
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
	read(messages[1])
	largeCap := r.buf.Cap()
	require.Greater(t, largeCap, maxRetainedWSReadBuf)
	read(messages[2])
	assert.Equal(t, largeCap, r.buf.Cap(), "the large buffer is reused for the next large message")
	read(messages[3])

	// After a small message, the large buffer is released before waiting.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, _, err = r.ReadMessage(ctx, conn)
	require.Error(t, err)
	assert.LessOrEqual(t, r.buf.Cap(), maxRetainedWSReadBuf)
}

func TestWSMessageReaderReleasesBufferWhenIdle(t *testing.T) {
	orig := largeWSReadBufIdleTimeout
	largeWSReadBufIdleTimeout = 10 * time.Millisecond
	t.Cleanup(func() { largeWSReadBufIdleTimeout = orig })

	large := bytes.Repeat([]byte("a"), 100<<10)
	small := []byte("b")
	sendSmall := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if err := conn.Write(r.Context(), websocket.MessageBinary, large); err != nil {
			return
		}
		<-sendSmall
		if err := conn.Write(r.Context(), websocket.MessageBinary, small); err != nil {
			return
		}
		_, _, _ = conn.Read(r.Context())
	}))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.Dial(context.Background(), srv.URL, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	conn.SetReadLimit(-1)

	var r WSMessageReader
	_, got, err := r.ReadMessage(context.Background(), conn)
	require.NoError(t, err)
	require.Equal(t, large, got)

	done := make(chan []byte)
	go func() {
		_, got, err := r.ReadMessage(context.Background(), conn)
		assert.NoError(t, err)
		done <- got
	}()

	// While waiting for the next message, the large buffer is released.
	assert.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.buf.Cap() <= maxRetainedWSReadBuf
	}, 5*time.Second, time.Millisecond)

	close(sendSmall)
	select {
	case got := <-done:
		assert.Equal(t, small, got)
	case <-time.After(5 * time.Second):
		t.Fatal("the next message was not read")
	}
}
