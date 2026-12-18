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

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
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
	firstReport := make(chan struct{}, 1)
	peerDone := make(chan error, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := serveStalledShutdownPeer(w, r, firstReport)
		select {
		case peerDone <- err:
		default:
		}
	}))
	if useTLS {
		server.StartTLS()
	} else {
		server.Start()
	}
	defer server.Close()

	logger := &wsShutdownTestLogger{}
	client := NewWebSocket(logger)
	client.connShutdownTimeout = 100 * time.Millisecond
	settings := types.StartSettings{OpAMPServerURL: server.URL}
	if useTLS {
		settings.TLSConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	}
	startClient(t, settings, client)
	stopped := false
	defer func() {
		if !stopped {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = client.Stop(ctx)
		}
	}()
	select {
	case <-firstReport:
	case err := <-peerDone:
		t.Fatalf("peer exited before receiving the status report: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("peer did not receive the status report")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	err := client.Stop(ctx)
	stopped = err == nil
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(start), client.connShutdownTimeout, "client stopped before giving the peer time to reply")
	select {
	case err := <-peerDone:
		require.True(t, err == nil || errors.Is(err, io.EOF), "peer did not observe a closed socket: %v", err)
	case <-ctx.Done():
		t.Fatal("Stop left the WebSocket transport open")
	}
	require.Zero(t, logger.unexpectedReadErrors.Load(), "normal shutdown timeout was reported as an unexpected read error")
}

type wsShutdownTestLogger struct {
	sharedinternal.NopLogger
	unexpectedReadErrors atomic.Int32
}

func (l *wsShutdownTestLogger) Errorf(_ context.Context, format string, _ ...any) {
	if format == "Unexpected error while receiving: %v" {
		l.unexpectedReadErrors.Add(1)
	}
}

func serveStalledShutdownPeer(w http.ResponseWriter, r *http.Request, firstReport chan<- struct{}) error {
	recorder := sharedinternal.NewHijackRecorder(w)
	peer, err := websocket.Accept(recorder, r, nil)
	if err != nil {
		return err
	}
	defer peer.CloseNow()

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := peer.Read(ctx); err != nil {
		return err
	}
	select {
	case firstReport <- struct{}{}:
	default:
	}
	for {
		_, data, err := peer.Read(ctx)
		if err != nil {
			return err
		}
		var msg protobufs.AgentToServer
		if err := sharedinternal.DecodeWSMessage(data, &msg); err != nil {
			return err
		}
		if msg.AgentDisconnect != nil {
			break
		}
	}

	conn := recorder.Conn()
	if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return err
	}
	// Withhold the second byte of this final binary frame and the Close reply.
	if _, err := conn.Write([]byte{0x82, 2, 'x'}); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, conn)
	return err
}
