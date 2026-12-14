package internal

import (
	"context"
	"errors"
	"net"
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

	// minRawWriteTimeout is the least time that a raw write gets once it has started,
	// however close the deadline of its context is. A write on a healthy connection takes
	// far less, and a write that times out costs the connection.
	minRawWriteTimeout = time.Second
)

// WSSender implements the WebSocket client's sending portion of OpAMP protocol.
type WSSender struct {
	SenderCommon
	conn           *websocket.Conn
	logger         types.Logger
	maxMessageSize int64

	// writeTurn is held for every message written on a connection. It is a channel and not
	// a mutex so that a writer can stop waiting for it when its context ends.
	writeTurn chan struct{}
	// rawConn is the connection that SendRaw writes on. It is set once the client's own
	// first message on a connection is written, and cleared when the sender stops.
	rawConn atomic.Pointer[websocket.Conn]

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
		writeTurn:                make(chan struct{}, 1),
		heartbeatIntervalUpdated: make(chan struct{}, 1),
		heartbeatTimer:           time.NewTimer(0),
		SenderCommon:             NewSenderCommon(),
	}
	s.heartbeatIntervalMs.Store(defaultHeartbeatIntervalMs)
	s.maxMessageSize = internal.DefaultMaxMessageSize

	return s
}

// Start the sender and send the first message that was set via NextMessage().Update()
// earlier. To stop the WSSender cancel the ctx.
func (s *WSSender) Start(ctx context.Context, conn *websocket.Conn) error {
	s.conn = conn
	err := s.sendNextMessage(ctx)
	if err == nil {
		// Only now, so that the client's own message is the first one on the connection.
		s.rawConn.Store(conn)
	}

	// Run the sender in the background.
	s.stopped = make(chan struct{})
	s.err = nil
	go s.run(ctx, conn)

	return err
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

func (s *WSSender) run(ctx context.Context, conn *websocket.Conn) {
out:
	for {
		select {
		case <-s.shouldSendHeartbeat():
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

		case <-ctx.Done():
			// No raw message is accepted from here on.
			s.rawConn.CompareAndSwap(conn, nil)

			select {
			// If there is a pending message, we will try to send it before closing the connection.
			case <-s.hasPendingMessage:
				stopCtx, cancel := context.WithTimeout(context.Background(), defaultSendCloseMessageTimeout)
				defer cancel()
				if err := s.sendNextMessage(stopCtx); errors.Is(err, context.DeadlineExceeded) {
					// A raw write held the write turn all that time: it is stuck.
					failRawWrite(conn)
				}
			default:
			}

			if err := s.sendCloseMessage(); err != nil && err != websocket.ErrCloseSent {
				s.err = err
			}
			break out
		}
	}

	s.heartbeatTimer.Stop()
	// SendRaw reports ErrRawSendNotConnected until the next connection.
	s.rawConn.CompareAndSwap(conn, nil)
	failRawWrite(conn)
	close(s.stopped)
}

// failRawWrite makes a raw write that is stuck in conn fail now. The sender calls it when it
// is done with conn. Without it, a stuck raw write that was made in a callback would keep
// the receiver, and so the client, from stopping.
func failRawWrite(conn *websocket.Conn) {
	_ = conn.NetConn().SetWriteDeadline(time.Now())
}

func (s *WSSender) sendCloseMessage() error {
	return s.conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "Normal closure"),
		time.Now().Add(defaultSendCloseMessageTimeout),
	)
}

func (s *WSSender) sendNextMessage(ctx context.Context) error {
	// The turn is taken before the message is taken out, so that a message is not lost when
	// ctx ends during the wait. It stays pending for the next attempt.
	if err := s.takeWriteTurn(ctx); err != nil {
		s.ScheduleSend()
		return err
	}
	defer func() { <-s.writeTurn }()

	msgToSend := s.nextMessage.PopPending()
	if msgToSend != nil && !proto.Equal(msgToSend, &protobufs.AgentToServer{}) {
		// There is a pending message and the message has some fields populated.
		return s.sendMessage(ctx, msgToSend)
	}
	return nil
}

// takeWriteTurn waits for the turn to write on the connection, or for ctx to end. A free turn
// is taken even when ctx has ended.
func (s *WSSender) takeWriteTurn(ctx context.Context) error {
	select {
	case s.writeTurn <- struct{}{}:
		return nil
	default:
	}
	select {
	case s.writeTurn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SendRaw writes msg as-is on the current connection. It does not touch NextMessage
// (pending state, instance uid, capabilities, sequence number).
//
// ctx bounds the wait for other writes to finish. A deadline on ctx also bounds the write,
// to no less than minRawWriteTimeout. A write that times out leaves the WebSocket unusable
// for further writes, so the connection is closed and the client reconnects.
func (s *WSSender) SendRaw(ctx context.Context, msg *protobufs.AgentToServer) error {
	if err := s.takeWriteTurn(ctx); err != nil {
		return err
	}
	defer func() { <-s.writeTurn }()
	if err := ctx.Err(); err != nil {
		return err
	}
	conn := s.rawConn.Load()
	if conn == nil {
		return types.ErrRawSendNotConnected
	}
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		if earliest := time.Now().Add(minRawWriteTimeout); deadline.Before(earliest) {
			deadline = earliest
		}
		_ = conn.SetWriteDeadline(deadline)
	}
	err := internal.WriteWSMessage(conn, msg, s.maxMessageSize)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		_ = conn.Close()
		return err
	}
	if hasDeadline {
		_ = conn.SetWriteDeadline(time.Time{})
	}
	return err
}

func (s *WSSender) sendMessage(ctx context.Context, msg *protobufs.AgentToServer) error {
	if err := internal.WriteWSMessage(s.conn, msg, s.maxMessageSize); err != nil {
		s.logger.Errorf(ctx, "Cannot write WS message: %v", err)
		return err
	}
	return nil
}
