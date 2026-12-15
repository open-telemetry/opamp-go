package internal

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/signing"
)

// wsReceiver implements the WebSocket client's receiving portion of OpAMP protocol.
type wsReceiver struct {
	conn      *websocket.Conn
	logger    types.Logger
	sender    *WSSender
	callbacks types.Callbacks
	processor receivedProcessor

	// attestation, when non-nil, verifies inbound messages.
	attestation *attestationState

	// Indicates that the receiver has fully stopped.
	stopped chan struct{}

	onThrottle func()
	retryAfter internal.OptionalDuration

	// Why the loop exited; set before stopped is closed, so read only after
	// <-IsStopped(). connectionError is an abnormal close with attestation
	// enabled, which usually means the server cannot sign.
	attestationFailure bool
	connectionError    bool

	// reader reads the received messages.
	reader internal.WSMessageReader
}

// NewWSReceiver creates a new Receiver that uses WebSocket to receive
// messages from the server. With a payloadVerifier or tofuEnroller, inbound
// messages are verified and a failure terminates the connection.
func NewWSReceiver(
	logger types.Logger,
	callbacks types.Callbacks,
	conn *websocket.Conn,
	maxMessageSize int64,
	sender *WSSender,
	clientSyncedState *ClientSyncedState,
	packagesStateProvider types.PackagesStateProvider,
	packageSyncMutex *sync.Mutex,
	reporterInterval time.Duration,
	payloadVerifier signing.Verifier,
	serverURL string,
	tofuEnroller signing.TOFUEnroller,
) *wsReceiver {
	w := &wsReceiver{
		conn:      conn,
		logger:    logger,
		sender:    sender,
		callbacks: callbacks,
		processor: newReceivedProcessor(logger, callbacks, sender, clientSyncedState, packagesStateProvider, packageSyncMutex, reporterInterval),
		stopped:   make(chan struct{}),
		reader:    internal.NewWSMessageReader(maxMessageSize),
	}
	if payloadVerifier != nil || tofuEnroller != nil {
		var serverName string
		if parsed, err := url.Parse(serverURL); err != nil {
			// An empty serverName fails closed in ValidateChain.
			logger.Errorf(context.Background(), "Cannot parse server URL %q for SAN verification: %v", serverURL, err)
		} else {
			serverName = parsed.Hostname()
		}
		w.attestation = newAttestationState(payloadVerifier, serverName, tofuEnroller,
			func() []byte { return sender.NextMessage().InstanceUid() })
	}

	return w
}

// SetCompressionCheck attaches the upgraded stream's compression checks before Start.
func (r *wsReceiver) SetCompressionCheck(check func(uint64) error) {
	r.reader.CompressionCheck = check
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

// WasAttestationFailure reports whether the receiver stopped on an
// attestation failure. Only valid after <-IsStopped() returns.
func (r *wsReceiver) WasAttestationFailure() bool {
	return r.attestationFailure
}

// WasAttested reports whether any signed message was accepted on this
// connection. Only valid after <-IsStopped() returns.
func (r *wsReceiver) WasAttested() bool {
	return r.attestation != nil && r.attestation.HasAccepted()
}

// WasConnectionError reports whether the receiver stopped on an abnormal
// close with attestation enabled. Only valid after <-IsStopped() returns.
func (r *wsReceiver) WasConnectionError() bool {
	return r.connectionError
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
			if isAttestationFailure(err) {
				// The spec requires terminating the connection. Close now,
				// without the closing handshake, so the sender cannot write
				// more messages to the untrusted server meanwhile.
				r.logger.Errorf(ctx, "Payload trust verification failed; terminating connection: %v", err)
				if r.conn != nil {
					_ = r.conn.CloseNow()
				}
				r.attestationFailure = true
				return
			}
			if ctx.Err() == nil && websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				r.logger.Errorf(ctx, "Unexpected error while receiving: %v", err)
				// Likely a server that cannot sign; back off.
				if r.attestation != nil {
					r.connectionError = true
				}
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
	mt, data, err := r.reader.ReadMessage(ctx, r.conn)
	if err != nil {
		return err
	}
	if mt != websocket.MessageBinary {
		return fmt.Errorf("unsupported message type: %v", mt)
	}
	// Unmarshalling copies what it keeps from data, which is only valid until
	// the next message is read.
	protoBytes, err := internal.StripWSMessageHeader(data)
	if err != nil {
		return fmt.Errorf("cannot decode received message: %w", err)
	}
	if err := unwrapServerToAgent(ctx, r.attestation, protoBytes, msg); err != nil {
		return fmt.Errorf("cannot decode received message: %w", err)
	}
	return nil
}
