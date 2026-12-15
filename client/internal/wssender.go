package internal

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
)

const (
	defaultSendCloseMessageTimeout = 5 * time.Second
	defaultHeartbeatIntervalMs     = 30 * 1000
)

// WSSender implements the WebSocket client's sending portion of OpAMP protocol.
type WSSender struct {
	SenderCommon
	conn           *websocket.Conn
	logger         types.Logger
	maxMessageSize int64

	// Indicates that the sender has fully stopped.
	stopped chan struct{}
	err     error

	heartbeatIntervalUpdated chan struct{}
	heartbeatIntervalMs      atomic.Int64
	heartbeatTimer           *time.Timer
}

// NewSender creates a new Sender that uses WebSocket to send
// messages to the server.
func NewSender(logger types.Logger) *WSSender {
	s := &WSSender{
		logger:                   logger,
		heartbeatIntervalUpdated: make(chan struct{}, 1),
		heartbeatTimer:           time.NewTimer(0),
		SenderCommon:             NewSenderCommon(),
	}
	s.heartbeatIntervalMs.Store(defaultHeartbeatIntervalMs)
	s.maxMessageSize = internal.DefaultMaxMessageSize

	return s
}

// Start the sender and send the first message that was set via NextMessage().Update()
// earlier. Cancel ctx to finish pending writes and call sendClose. The callback
// starts the close handshake without reading from the connection.
func (s *WSSender) Start(ctx context.Context, conn *websocket.Conn, sendClose func() error) error {
	s.conn = conn
	if err := s.sendNextMessage(context.WithoutCancel(ctx)); err != nil {
		return err
	}

	// Run the sender in the background.
	s.stopped = make(chan struct{})
	s.err = nil
	go s.run(ctx, sendClose)

	return nil
}

// IsStopped returns a channel that's closed when the sender is stopped.
func (s *WSSender) IsStopped() <-chan struct{} {
	return s.stopped
}

// StoppingErr returns an error if there was a problem with stopping the sender.
// If stopping was successful will return nil.
// StoppingErr() can be called only after IsStopped() is signalled.
func (s *WSSender) StoppingErr() error {
	return s.err
}

// SetHeartbeatInterval sets the heartbeat interval and triggers timer reset.
func (s *WSSender) SetHeartbeatInterval(d time.Duration) error {
	if d < 0 {
		return errors.New("heartbeat interval for wsclient must be non-negative")
	}

	s.heartbeatIntervalMs.Store(int64(d.Milliseconds()))
	select {
	case s.heartbeatIntervalUpdated <- struct{}{}:
	default:
	}
	return nil
}

func (s *WSSender) SetMaxMessageSize(maxMessageSize int64) {
	s.maxMessageSize = internal.ResolveMaxMessageSize(maxMessageSize)
}

func (s *WSSender) shouldSendHeartbeat() <-chan time.Time {
	t := s.heartbeatTimer

	// Handle both GODEBUG=asynctimerchan=[0|1] properly.
	// ref: https://pkg.go.dev/time#Timer.Reset
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}

	if d := time.Duration(s.heartbeatIntervalMs.Load()) * time.Millisecond; d != 0 {
		t.Reset(d)
		return t.C
	}

	// Heartbeat interval is set to Zero, disable heartbeat.
	return nil
}

func (s *WSSender) run(ctx context.Context, sendClose func() error) {
out:
	for {
		select {
		case <-s.shouldSendHeartbeat():
			s.NextMessage().Update(func(msg *protobufs.AgentToServer) {})
			s.ScheduleSend()
		case <-s.heartbeatIntervalUpdated:
			// trigger heartbeat timer reset
		case <-s.hasPendingMessage:
			// Cancelling ctx must not interrupt a write in progress: the
			// WebSocket library would close the connection, preventing the
			// closing handshake below.
			if err := s.sendNextMessage(context.WithoutCancel(ctx)); err != nil {
				// The WebSocket library reports net.ErrClosed instead of the
				// original error once the connection has been closed, e.g. by
				// a failed read.
				if isConnectionResetError(err) || errors.Is(err, net.ErrClosed) {
					s.err = err
					break out
				}
			}

		case <-ctx.Done():
			select {
			// If there is a pending message, we will try to send it before closing the connection.
			case <-s.hasPendingMessage:
				stopCtx, cancel := context.WithTimeout(context.Background(), defaultSendCloseMessageTimeout)
				defer cancel()
				_ = s.sendNextMessage(stopCtx)
			default:
			}

			// The receiver continues to read application messages through
			// the peer's Close. The cycle deadline bounds a stalled write.
			if err := sendClose(); err != nil && !errors.Is(err, net.ErrClosed) {
				s.logger.Debugf(context.WithoutCancel(ctx), "Could not send WebSocket Close: %v", err)
			}
			break out
		}
	}

	s.heartbeatTimer.Stop()
	close(s.stopped)
}

func (s *WSSender) sendNextMessage(ctx context.Context) error {
	msgToSend := s.nextMessage.PopPending()
	if msgToSend != nil && !proto.Equal(msgToSend, &protobufs.AgentToServer{}) {
		// There is a pending message and the message has some fields populated.
		return s.sendMessage(ctx, msgToSend)
	}
	return nil
}

func (s *WSSender) sendMessage(ctx context.Context, msg *protobufs.AgentToServer) error {
	if err := internal.WriteWSMessage(ctx, s.conn, msg, s.maxMessageSize); err != nil {
		s.logger.Errorf(ctx, "Cannot write WS message: %v", err)
		return err
	}
	return nil
}
