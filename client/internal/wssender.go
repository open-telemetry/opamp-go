package internal

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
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

	// onMessageSent is called after each message is written to the connection.
	onMessageSent func(ctx context.Context, msg *protobufs.AgentToServer, size int)

	// Indicates that the sender has fully stopped.
	stopped chan struct{}
	err     error

	heartbeatIntervalUpdated chan struct{}
	heartbeatIntervalMs      atomic.Int64
	heartbeatTimer           *time.Timer

	// rawMessages passes the messages of SendRaw to the goroutine that writes the
	// client's own messages, so that one goroutine does all the writing.
	rawMessages chan *protobufs.AgentToServer
}

// NewSender creates a new Sender that uses WebSocket to send
// messages to the server.
func NewSender(logger types.Logger) *WSSender {
	s := &WSSender{
		logger:                   logger,
		heartbeatIntervalUpdated: make(chan struct{}, 1),
		heartbeatTimer:           time.NewTimer(0),
		SenderCommon:             NewSenderCommon(),
		onMessageSent:            func(context.Context, *protobufs.AgentToServer, int) {},
		rawMessages:              make(chan *protobufs.AgentToServer),
	}
	s.heartbeatIntervalMs.Store(defaultHeartbeatIntervalMs)
	s.maxMessageSize = internal.DefaultMaxMessageSize

	return s
}

// Start the sender and send the first message that was set via NextMessage().Update()
// earlier. To stop the WSSender cancel the ctx.
func (s *WSSender) Start(ctx context.Context, conn *websocket.Conn) error {
	s.conn = conn
	s.stopped = make(chan struct{})
	s.err = nil

	if err := s.sendNextMessage(ctx); err != nil {
		close(s.stopped)
		return err
	}

	// Run the sender in the background after the initial message is sent.
	go s.run(ctx)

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

// SetOnMessageSent sets the function that is called after each message is
// successfully written to the connection. It must be called before Start.
// A nil value disables the notification.
func (s *WSSender) SetOnMessageSent(f func(ctx context.Context, msg *protobufs.AgentToServer, size int)) {
	if f == nil {
		f = func(context.Context, *protobufs.AgentToServer, int) {}
	}
	s.onMessageSent = f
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

func (s *WSSender) run(ctx context.Context) {
	heartbeat := s.shouldSendHeartbeat()
out:
	for {
		select {
		case <-heartbeat:
			s.NextMessage().Update(func(msg *protobufs.AgentToServer) {})
			s.ScheduleSend()
		case <-s.heartbeatIntervalUpdated:
			// trigger heartbeat timer reset
		case <-s.hasPendingMessage:
			if err := s.sendNextMessage(ctx); err != nil {
				if isConnectionResetError(err) {
					s.err = err
					break out
				}
			}
		case msg := <-s.rawMessages:
			if err := s.sendMessage(ctx, msg); err != nil {
				if isConnectionResetError(err) {
					s.err = err
					break out
				}
			}
			// A message of another agent is not the client's heartbeat, so the
			// heartbeat timer keeps running.
			continue

		case <-ctx.Done():
			select {
			// If there is a pending message, we will try to send it before closing the connection.
			case <-s.hasPendingMessage:
				stopCtx, cancel := context.WithTimeout(context.Background(), defaultSendCloseMessageTimeout)
				defer cancel()
				_ = s.sendNextMessage(stopCtx)
			default:
			}

			if err := s.sendCloseMessage(); err != nil && err != websocket.ErrCloseSent {
				s.err = err
			}
			break out
		}
		heartbeat = s.shouldSendHeartbeat()
	}

	s.heartbeatTimer.Stop()
	close(s.stopped)
}

// SendRaw passes msg to the goroutine that writes the client's own messages. It returns
// when that goroutine has taken msg, or with ctx.Err() if ctx ends first. While the client
// is not connected, that goroutine is not running and SendRaw waits.
func (s *WSSender) SendRaw(ctx context.Context, msg *protobufs.AgentToServer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.rawMessages <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *WSSender) sendCloseMessage() error {
	return s.conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "Normal closure"),
		time.Now().Add(defaultSendCloseMessageTimeout),
	)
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
	size, err := internal.WriteWSMessage(s.conn, msg, s.maxMessageSize)
	if err != nil {
		s.logger.Errorf(ctx, "Cannot write WS message: %v", err)
		return err
	}
	s.onMessageSent(ctx, msg, size)
	return nil
}
