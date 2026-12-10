package internal

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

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
