package internal

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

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

func TestReadWSMessageReusesBuffer(t *testing.T) {
	messages := [][]byte{
		bytes.Repeat([]byte("a"), 10),
		bytes.Repeat([]byte("b"), 100<<10),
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

	var buf bytes.Buffer
	for _, want := range messages {
		mt, got, err := ReadWSMessage(context.Background(), conn, &buf)
		require.NoError(t, err)
		assert.Equal(t, websocket.MessageBinary, mt)
		assert.Equal(t, want, got)
	}
}
