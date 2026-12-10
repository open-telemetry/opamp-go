package internal

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
)

// wsReceiver implements the WebSocket client's receiving portion of OpAMP protocol.
type wsReceiver struct {
	conn      *websocket.Conn
	logger    types.Logger
	sender    *WSSender
	callbacks types.Callbacks
	processor receivedProcessor

	// Indicates that the receiver has fully stopped.
	stopped chan struct{}

	onThrottle func()
	retryAfter internal.OptionalDuration
}

// NewWSReceiver creates a new Receiver that uses WebSocket to receive
// messages from the server.
func NewWSReceiver(
	logger types.Logger,
	callbacks types.Callbacks,
	conn *websocket.Conn,
	sender *WSSender,
	clientSyncedState *ClientSyncedState,
	packagesStateProvider types.PackagesStateProvider,
	packageSyncMutex *sync.Mutex,
	reporterInterval time.Duration,
) *wsReceiver {
	w := &wsReceiver{
		conn:      conn,
		logger:    logger,
		sender:    sender,
		callbacks: callbacks,
		processor: newReceivedProcessor(logger, callbacks, sender, clientSyncedState, packagesStateProvider, packageSyncMutex, reporterInterval),
		stopped:   make(chan struct{}),
	}

	return w
}

// Start starts the receiver loop.
func (r *wsReceiver) Start(ctx context.Context, onThrottle func()) {
	r.onThrottle = onThrottle
	go r.ReceiverLoop(ctx)
}

// IsStopped returns a channel that's closed when the receiver is stopped.
func (r *wsReceiver) IsStopped() <-chan struct{} {
	return r.stopped
}

// RetryAfter must be called after IsStopped is closed.
func (r *wsReceiver) RetryAfter() time.Duration {
	return r.retryAfter.Duration
}

// ReceiverLoop runs the receiver loop.
// To stop the receiver cancel the context. Note that cancelling the context
// while a read is in progress closes the websocket connection.
func (r *wsReceiver) ReceiverLoop(ctx context.Context) {
	defer func() { close(r.stopped) }()

	for {
		if ctx.Err() != nil {
			return
		}

		var message protobufs.ServerToAgent
		if err := r.receiveMessage(ctx, &message); err != nil {
			if ctx.Err() == nil && websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				r.logger.Errorf(ctx, "Unexpected error while receiving: %v", err)
			}
			return
		}
		if r.retryAfter.Defined {
			// Keep reading for the WebSocket close handshake.
			continue
		}

		r.retryAfter = r.processor.ProcessReceivedMessage(ctx, &message)
		if r.retryAfter.Defined && r.onThrottle != nil {
			r.onThrottle()
		}
	}
}

func (r *wsReceiver) receiveMessage(ctx context.Context, msg *protobufs.ServerToAgent) error {
	mt, bytes, err := r.conn.Read(ctx)
	if err != nil {
		return err
	}
	if mt != websocket.MessageBinary {
		return fmt.Errorf("unsupported message type: %v", mt)
	}
	err = internal.DecodeWSMessage(bytes, msg)
	if err != nil {
		return fmt.Errorf("cannot decode received message: %w", err)
	}
	return err
}
