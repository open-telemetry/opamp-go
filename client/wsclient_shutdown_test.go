package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
)

func TestWSClientTimesOutWhileClosingStalledFrame(t *testing.T) {
	t.Run("plaintext", func(t *testing.T) {
		testWSClientTimesOutWhileClosingStalledFrame(t, false)
	})
	t.Run("TLS", func(t *testing.T) {
		testWSClientTimesOutWhileClosingStalledFrame(t, true)
	})
}

func testWSClientTimesOutWhileClosingStalledFrame(t *testing.T, useTLS bool) {
	firstPeerDone := make(chan error, 1)
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := sharedinternal.NewHijackRecorder(w)
		peer, err := websocket.Accept(recorder, r, nil)
		if err != nil {
			return
		}
		defer peer.CloseNow()
		if connections.Add(1) != 1 {
			for {
				if _, _, err := peer.Read(r.Context()); err != nil {
					return
				}
			}
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if _, _, err := peer.Read(ctx); err != nil {
			firstPeerDone <- err
			return
		}
		// Text stops OpAMP's receiver while the WebSocket is still live.
		if err := peer.Write(ctx, websocket.MessageText, []byte("not an OpAMP message")); err != nil {
			firstPeerDone <- err
			return
		}
		conn := recorder.Conn()
		if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
			firstPeerDone <- err
			return
		}
		// Start a final binary frame that declares two bytes and send only one.
		// Close must not wait for the missing byte.
		if _, err := conn.Write([]byte{0x82, 2, 'x'}); err != nil {
			firstPeerDone <- err
			return
		}
		_, err = io.Copy(io.Discard, conn)
		firstPeerDone <- err
	}))
	if useTLS {
		server.StartTLS()
	} else {
		server.Start()
	}
	defer server.Close()

	connected := make(chan struct{}, 2)
	client := NewWebSocket(nil)
	client.connShutdownTimeout = 100 * time.Millisecond
	settings := types.StartSettings{
		OpAMPServerURL: server.URL,
		BackoffPolicy: func() types.BackoffPolicy {
			return backoff.NewConstantBackOff(0)
		},
		Callbacks: types.Callbacks{
			OnConnect: func(context.Context) {
				select {
				case connected <- struct{}{}:
				default:
				}
			},
		},
	}
	if useTLS {
		settings.TLSConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	}
	startClient(t, settings, client)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = client.Stop(ctx)
	}()

	deadline := time.After(2 * time.Second)
	for range 2 {
		select {
		case <-connected:
		case <-deadline:
			t.Fatal("client did not reconnect within its shutdown deadline")
		}
	}
	select {
	case err := <-firstPeerDone:
		require.True(t, err == nil || errors.Is(err, io.EOF), "peer did not observe a closed socket: %v", err)
	case <-deadline:
		t.Fatal("reconnect left the old socket open")
	}
}
