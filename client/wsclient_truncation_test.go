package client

import (
	"context"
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

func TestWSClientRejectsIncompleteWebSocketMessage(t *testing.T) {
	var firstConnection atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := sharedinternal.NewHijackRecorder(w)
		conn, err := websocket.Accept(recorder, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		if !firstConnection.Swap(true) {
			// A nonfinal binary frame containing a valid empty OpAMP message.
			// Close the socket without sending a continuation frame.
			_, _ = recorder.Conn().Write([]byte{0x02, 1, 0})
			return
		}
		_, _, _ = conn.Read(r.Context())
	}))
	defer srv.Close()

	events := make(chan string, 3)
	client := NewWebSocket(nil)
	startClient(t, types.StartSettings{
		OpAMPServerURL: srv.URL,
		BackoffPolicy: func() types.BackoffPolicy {
			return backoff.NewConstantBackOff(0)
		},
		Callbacks: types.Callbacks{
			OnConnect: func(context.Context) { events <- "connect" },
			OnMessage: func(context.Context, *types.MessageData) { events <- "message" },
		},
	}, client)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Stop(ctx)
	}()

	deadline := time.After(5 * time.Second)
	for range 2 {
		select {
		case event := <-events:
			require.Equal(t, "connect", event, "incomplete message reached OnMessage")
		case <-deadline:
			t.Fatal("client did not reconnect after the incomplete message")
		}
	}
}
