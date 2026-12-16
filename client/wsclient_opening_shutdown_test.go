package client

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/types"
)

func TestWSClientStopWaitsForDialCleanup(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	done := make(chan struct{})
	release := make(chan struct{})
	releaseHook := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseHook)
	client := NewWebSocket(nil)
	startClient(t, types.StartSettings{
		OpAMPServerURL: "ws://127.0.0.1:12345",
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			<-release
			close(done)
			return nil, ctx.Err()
		},
	}, client)
	waitForWSOpeningTestEvent(t, started)

	stopCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, client.Stop(stopCtx), context.DeadlineExceeded)
	waitForWSOpeningTestEvent(t, cancelled)
	releaseHook()
	stopWSOpeningTestClient(t, client)
	select {
	case <-done:
	default:
		t.Fatal("Stop returned before dial cleanup finished")
	}
}

func TestWSClientStopWaitsForTLSVerifier(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	started := make(chan struct{})
	done := make(chan struct{})
	release := make(chan struct{})
	releaseHook := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseHook)
	cfg := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.VerifyConnection = func(tls.ConnectionState) error {
		close(started)
		<-release
		close(done)
		return nil
	}
	client := NewWebSocket(nil)
	startClient(t, types.StartSettings{OpAMPServerURL: server.URL, TLSConfig: cfg}, client)
	waitForWSOpeningTestEvent(t, started)

	stopCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, client.Stop(stopCtx), context.DeadlineExceeded)
	releaseHook()
	stopWSOpeningTestClient(t, client)
	select {
	case <-done:
	default:
		t.Fatal("Stop returned before the TLS verifier finished")
	}
}

func TestWSClientStopDoesNotStartTLSVerifierAfterStop(t *testing.T) {
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	started := make(chan struct{})
	closed := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseHandshake := sync.OnceFunc(func() { close(release) })
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		close(started)
		<-release
		return nil, nil
	}}
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Cleanup(releaseHandshake)
	var verified atomic.Int32
	cfg := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.VerifyConnection = func(tls.ConnectionState) error {
		verified.Add(1)
		return nil
	}
	client := NewWebSocket(nil)
	startClient(t, types.StartSettings{OpAMPServerURL: server.URL, TLSConfig: cfg}, client)
	waitForWSOpeningTestEvent(t, started)

	stopWSOpeningTestClient(t, client)
	releaseHandshake()
	waitForWSOpeningTestEvent(t, closed)
	require.Zero(t, verified.Load(), "the TLS verifier ran after Stop")
}

func TestWSClientStopClosesUnansweredProxyConnect(t *testing.T) {
	started := make(chan struct{})
	closed := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return
		}
		close(started)
		if _, err := io.Copy(io.Discard, conn); err == nil {
			close(closed)
		}
	}))
	t.Cleanup(proxy.Close)
	client := NewWebSocket(nil)
	startClient(t, types.StartSettings{
		OpAMPServerURL: "ws://127.0.0.1:12345",
		ProxyURL:       proxy.URL,
	}, client)
	waitForWSOpeningTestEvent(t, started)

	stopWSOpeningTestClient(t, client)
	waitForWSOpeningTestEvent(t, closed)
}

func TestWSClientStopClosesUnansweredSOCKSConnect(t *testing.T) {
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxy.Close() })
	started := make(chan struct{})
	closed := make(chan struct{})
	go func() {
		conn, err := proxy.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return
		}
		var greeting [3]byte
		if _, err := io.ReadFull(conn, greeting[:]); err != nil {
			return
		}
		close(started)
		if _, err := io.Copy(io.Discard, conn); err == nil {
			close(closed)
		}
	}()
	client := NewWebSocket(nil)
	startClient(t, types.StartSettings{
		OpAMPServerURL: "ws://127.0.0.1:12345",
		ProxyURL:       "socks5://" + proxy.Addr().String(),
	}, client)
	waitForWSOpeningTestEvent(t, started)

	stopWSOpeningTestClient(t, client)
	waitForWSOpeningTestEvent(t, closed)
}

func TestWSClientOpeningTLSUsesHTTP1(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer peer.CloseNow()
		for {
			if _, _, err := peer.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	server.StartTLS()
	t.Cleanup(server.Close)

	for _, tt := range []struct {
		name       string
		protocols  []string
		negotiated string
	}{
		{name: "HTTP2 only", protocols: []string{"h2"}},
		{name: "HTTP1 only", protocols: []string{"http/1.1"}, negotiated: "http/1.1"},
		{name: "HTTP2 and HTTP1", protocols: []string{"h2", "http/1.1"}, negotiated: "http/1.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			cfg.NextProtos = slices.Clone(tt.protocols)
			negotiated := make(chan string, 1)
			cfg.VerifyConnection = func(state tls.ConnectionState) error {
				select {
				case negotiated <- state.NegotiatedProtocol:
				default:
				}
				return nil
			}
			connected := make(chan struct{}, 1)
			client := NewWebSocket(nil)
			startClient(t, types.StartSettings{
				OpAMPServerURL: server.URL,
				TLSConfig:      cfg,
				Callbacks: types.Callbacks{
					OnConnect: func(context.Context) {
						select {
						case connected <- struct{}{}:
						default:
						}
					},
				},
			}, client)
			defer stopWSOpeningTestClient(t, client)
			waitForWSOpeningTestEvent(t, connected)
			select {
			case got := <-negotiated:
				require.Equal(t, tt.negotiated, got)
			default:
				t.Fatal("the TLS verifier did not run")
			}
			require.Equal(t, tt.protocols, cfg.NextProtos)
		})
	}
}

func waitForWSOpeningTestEvent(t *testing.T, event <-chan struct{}) {
	t.Helper()
	select {
	case <-event:
	case <-time.After(5 * time.Second):
		t.Fatal("opening handshake did not reach the expected state")
	}
}

func stopWSOpeningTestClient(t *testing.T, client OpAMPClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Stop(ctx))
}
