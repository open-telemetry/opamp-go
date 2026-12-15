package server

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestServerReturnsHTTPErrorWhenWebSocketHijackFails(t *testing.T) {
	for _, tt := range []struct {
		name string
		wrap func(http.ResponseWriter) http.ResponseWriter
	}{
		{"direct", func(w http.ResponseWriter) http.ResponseWriter { return failingWSHijacker{w} }},
		{"behind middleware", func(w http.ResponseWriter) http.ResponseWriter {
			return wrappedWSHijacker{failingWSHijacker{w}}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := New(nil)
			handler, _, err := srv.Attach(Settings{EnableCompression: true})
			require.NoError(t, err)
			httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Opamp-Middleware", "preserved")
				handler(tt.wrap(w), r)
			}))
			defer httpSrv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, resp, err := websocket.Dial(ctx, httpSrv.URL, &websocket.DialOptions{
				CompressionMode: websocket.CompressionNoContextTakeover,
			})
			if conn != nil {
				_ = conn.CloseNow()
			}
			require.Error(t, err)
			require.NotNil(t, resp)
			require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			require.Empty(t, resp.Header.Get("Upgrade"))
			require.Empty(t, resp.Header.Get("Sec-WebSocket-Accept"))
			require.Empty(t, resp.Header.Get("Sec-WebSocket-Extensions"))
			require.Equal(t, "preserved", resp.Header.Get("X-Opamp-Middleware"))
		})
	}
}

func TestServerPreservesPreparedHeadersAfterWebSocketHijack(t *testing.T) {
	srv := New(nil)
	handler, _, err := srv.Attach(Settings{EnableCompression: true})
	require.NoError(t, err)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Opamp-Middleware", "preserved")
		w.Header().Set("Content-Length", "10")
		w.Header().Set("Transfer-Encoding", "chunked")
		handler(retiringHeaderWSHijacker{w}, r)
	}))
	defer httpSrv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, httpSrv.URL, &websocket.DialOptions{
		CompressionMode: websocket.CompressionNoContextTakeover,
	})
	require.NoError(t, err)
	defer conn.CloseNow()
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	require.Equal(t, "preserved", resp.Header.Get("X-Opamp-Middleware"))
	require.NotEmpty(t, resp.Header.Get("Sec-WebSocket-Extensions"))
	require.Empty(t, resp.Header.Get("Content-Length"))
	require.Empty(t, resp.TransferEncoding)
}

type failingWSHijacker struct{ http.ResponseWriter }

func (failingWSHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, errors.New("test: hijack rejected")
}

type wrappedWSHijacker struct{ http.ResponseWriter }

func (w wrappedWSHijacker) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type retiringHeaderWSHijacker struct{ http.ResponseWriter }

func (w retiringHeaderWSHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		clear(w.Header())
	}
	return conn, brw, err
}
