package internal

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHijackRecorderRecordsConn(t *testing.T) {
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := NewHijackRecorder(w)
		conn, _, err := rec.Hijack()
		results <- result{conn: rec.Conn(), err: err}
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL)
	if err == nil {
		resp.Body.Close()
	}

	res := <-results
	require.NoError(t, res.err)
	assert.NotNil(t, res.conn)
}

func TestHijackRecorderNotSupported(t *testing.T) {
	w := httptest.NewRecorder()
	rec := NewHijackRecorder(w)

	assert.Same(t, w, rec.Unwrap())

	_, _, err := rec.Hijack()
	assert.ErrorIs(t, err, http.ErrNotSupported)
	assert.Nil(t, rec.Conn())
}

func TestCanHijack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.True(t, CanHijack(w))
		assert.True(t, CanHijack(NewHijackRecorder(w)), "found through Unwrap")
		assert.False(t, CanHijack(struct{ http.ResponseWriter }{w}), "hidden by a wrapper without Unwrap")
	}))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.False(t, CanHijack(httptest.NewRecorder()))
}

// bufferedStatusWriter buffers the status code until WriteHeaderNow, as gin's
// response writer does.
type bufferedStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *bufferedStatusWriter) WriteHeader(code int) { w.status = code }

func (w *bufferedStatusWriter) WriteHeaderNow() { w.ResponseWriter.WriteHeader(w.status) }

func (w *bufferedStatusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// unwrappingWriter is middleware that wraps a writer and only exposes it
// through Unwrap.
type unwrappingWriter struct {
	http.ResponseWriter
}

func (w unwrappingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestHijackRecorderUpgradesBufferedStatusWriter(t *testing.T) {
	tests := []struct {
		name string
		wrap func(http.ResponseWriter) http.ResponseWriter
	}{
		{"direct", func(w http.ResponseWriter) http.ResponseWriter {
			return &bufferedStatusWriter{ResponseWriter: w}
		}},
		{"behind middleware", func(w http.ResponseWriter) http.ResponseWriter {
			return unwrappingWriter{&bufferedStatusWriter{ResponseWriter: w}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(NewHijackRecorder(tt.wrap(w)), r, nil)
				if err != nil {
					return
				}
				_ = conn.CloseNow()
			}))
			t.Cleanup(srv.Close)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, srv.URL, nil)
			require.NoError(t, err, "the 101 response was not written before the connection was hijacked")
			_ = conn.CloseNow()
		})
	}
}
