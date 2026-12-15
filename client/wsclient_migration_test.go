package client

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/types"
)

func TestWSClientStopCancelsDialContext(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan error, 1)
	settings := types.StartSettings{
		OpAMPServerURL: "ws://127.0.0.1:12345",
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(started)
			<-ctx.Done()
			cancelled <- ctx.Err()
			return nil, ctx.Err()
		},
	}
	client := NewWebSocket(nil)
	prepareClient(t, &settings, client)
	require.NoError(t, client.Start(context.Background(), settings))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopped := false
	defer func() {
		if !stopped {
			_ = client.Stop(ctx)
		}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("dial hook did not start")
	}
	err := client.Stop(ctx)
	stopped = true
	require.NoError(t, err)
	select {
	case err := <-cancelled:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("Stop left the dial hook active")
	}
}

func TestWSClientOffersConfiguredSubprotocols(t *testing.T) {
	for _, fromCallback := range []bool{false, true} {
		name := "Header"
		if fromCallback {
			name = "HeaderFunc"
		}
		t.Run(name, func(t *testing.T) {
			selected := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"third"}})
				if err != nil {
					return
				}
				defer conn.CloseNow()
				selected <- conn.Subprotocol()
				_, _, _ = conn.Read(r.Context())
			}))
			defer srv.Close()

			// Use a noncanonical map key to cover headers constructed directly.
			offer := http.Header{"Sec-WebSocket-Protocol": {"first, second", "third"}}
			originalOffer := offer.Clone()
			connected := make(chan struct{}, 1)
			settings := types.StartSettings{
				OpAMPServerURL: "ws" + strings.TrimPrefix(srv.URL, "http"),
				Callbacks: types.Callbacks{
					OnConnect: func(context.Context) {
						select {
						case connected <- struct{}{}:
						default:
						}
					},
				},
			}
			if fromCallback {
				settings.HeaderFunc = func(http.Header) http.Header { return offer }
			} else {
				settings.Header = offer
			}
			client := NewWebSocket(nil)
			prepareClient(t, &settings, client)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, client.Start(ctx, settings))
			defer func() { _ = client.Stop(ctx) }()
			select {
			case <-connected:
				require.Equal(t, "third", <-selected)
			case <-ctx.Done():
				t.Fatal("client did not negotiate the offered subprotocol")
			}
			require.Equal(t, originalOffer, offer)
		})
	}
}

func TestWSClientRejectsURLUserinfo(t *testing.T) {
	requests := make(chan struct{}, 1)
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	defer destination.Close()
	destinationURL, err := url.Parse(destination.URL)
	require.NoError(t, err)
	destinationURL.Scheme = "ws"
	destinationURL.User = url.UserPassword("test-user", "test-password")

	for _, redirected := range []bool{false, true} {
		name := "initial URL"
		if redirected {
			name = "redirect URL"
		}
		t.Run(name, func(t *testing.T) {
			endpoint := destinationURL.String()
			if redirected {
				redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, destinationURL.String(), http.StatusTemporaryRedirect)
				}))
				defer redirect.Close()
				endpoint = "ws" + strings.TrimPrefix(redirect.URL, "http")
			}
			rejected := make(chan struct{}, 1)
			settings := types.StartSettings{
				OpAMPServerURL: endpoint,
				Callbacks: types.Callbacks{
					OnConnectFailed: func(_ context.Context, err error) {
						if strings.Contains(err.Error(), "are not allowed in websocket URL") {
							select {
							case rejected <- struct{}{}:
							default:
							}
						}
					},
				},
			}
			client := NewWebSocket(nil)
			prepareClient(t, &settings, client)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, client.Start(ctx, settings))
			defer func() { _ = client.Stop(ctx) }()
			select {
			case <-requests:
				t.Fatal("client dialed a destination with URL userinfo")
			case <-rejected:
			case <-ctx.Done():
				t.Fatal("client did not reject URL userinfo")
			}
		})
	}
}
