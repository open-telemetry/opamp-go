package client

import (
	"bytes"
	"context"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/internal"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
)

type rcvLog struct {
	mu   sync.Mutex
	msgs []*protobufs.AgentToServer
}

func (l *rcvLog) add(m *protobufs.AgentToServer) {
	l.mu.Lock()
	l.msgs = append(l.msgs, m)
	l.mu.Unlock()
}

func (l *rcvLog) snapshot() []*protobufs.AgentToServer {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*protobufs.AgentToServer(nil), l.msgs...)
}

func rawMsg(uid byte, seq uint64, typ string) *protobufs.AgentToServer {
	u := make([]byte, 16)
	u[0] = uid
	return &protobufs.AgentToServer{
		InstanceUid: u, SequenceNum: seq, Capabilities: 0x1234,
		CustomMessage: &protobufs.CustomMessage{Capability: "other.cap", Type: typ},
	}
}

// serves returns an IsOtherAgent for a proxy that serves the agents with the given uids.
func serves(uids ...[]byte) func([]byte) bool {
	return func(uid []byte) bool {
		for _, u := range uids {
			if bytes.Equal(u, uid) {
				return true
			}
		}
		return false
	}
}

// A message without an instance uid is not written.
func TestSendRawMessageWithoutInstanceUid(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var noUid atomic.Int64
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if len(m.InstanceUid) == 0 {
			noUid.Add(1)
		}
		return nil
	})
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	sendWhenConnected(t, c, rawMsg(5, 1, "x"))

	assert.Error(t, c.SendRawMessage(context.Background(), nil))
	assert.Error(t, c.SendRawMessage(context.Background(), &protobufs.AgentToServer{SequenceNum: 1}))
	require.NoError(t, c.Stop(context.Background()))
	assert.Zero(t, noUid.Load())
}

func TestSendRawMessageNotSupportedOnHTTP(t *testing.T) {
	assert.ErrorIs(t, NewHTTP(nil).SendRawMessage(context.Background(), rawMsg(9, 1, "x")), types.ErrRawSendNotSupported)
}

func TestSendRawMessageBeforeConnect(t *testing.T) {
	assert.ErrorIs(t, NewWebSocket(nil).SendRawMessage(context.Background(), rawMsg(9, 1, "x")), types.ErrRawSendNotConnected)
}

// Two raw sends back to back arrive in order and unmodified; the client's own state
// (instance uid, capabilities, sequence numbers, pending message) is unaffected.
func TestSendRawMessageOrderAndOwnStateUntouched(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var rcv rcvLog
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent { rcv.add(m); return nil })

	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	own := settings.InstanceUid
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())

	eventually(t, func() bool { return len(rcv.snapshot()) >= 1 })
	// own pending state: set health but do not let it matter; raw sends must not flush or consume it
	require.NoError(t, c.SendRawMessage(context.Background(), rawMsg(7, 100, "a")))
	require.NoError(t, c.SendRawMessage(context.Background(), rawMsg(7, 101, "b")))
	require.NoError(t, c.SetHealth(&protobufs.ComponentHealth{Healthy: true, Status: "own"}))

	eventually(t, func() bool {
		for _, m := range rcv.snapshot() {
			if m.Health != nil && m.Health.Status == "own" {
				return true
			}
		}
		return false
	})
	var raw []*protobufs.AgentToServer
	var ownMsgs []*protobufs.AgentToServer
	for _, m := range rcv.snapshot() {
		if m.CustomMessage != nil && m.CustomMessage.Capability == "other.cap" {
			raw = append(raw, m)
		} else {
			ownMsgs = append(ownMsgs, m)
		}
	}
	require.Len(t, raw, 2)
	assert.Equal(t, "a", raw[0].CustomMessage.Type)
	assert.Equal(t, "b", raw[1].CustomMessage.Type)
	for i, m := range raw {
		assert.EqualValues(t, 7, m.InstanceUid[0], "raw uid preserved")
		assert.EqualValues(t, 100+i, m.SequenceNum, "raw seq preserved")
		assert.EqualValues(t, 0x1234, m.Capabilities, "raw caps preserved")
	}
	require.GreaterOrEqual(t, len(ownMsgs), 2)
	for i, m := range ownMsgs {
		assert.Equal(t, own[:], m.InstanceUid)
		assert.EqualValues(t, i, m.SequenceNum, "own sequence numbers have no gaps")
		assert.NotEqualValues(t, 0x1234, m.Capabilities)
	}
}

// Raw sends from many goroutines interleaved with own updates: no corrupted frames, nothing lost.
func TestSendRawMessageConcurrentWithOwnTraffic(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var rcv rcvLog
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent { rcv.add(m); return nil })
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	eventually(t, func() bool { return len(rcv.snapshot()) >= 1 })

	const workers, per = 8, 50
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				assert.NoError(t, c.SendRawMessage(context.Background(), rawMsg(byte(w+1), uint64(i), "x")))
				if i%10 == 0 {
					c.SetHealth(&protobufs.ComponentHealth{Healthy: true, Status: "h"})
				}
			}
		}(w)
	}
	wg.Wait()
	eventually(t, func() bool {
		n := 0
		for _, m := range rcv.snapshot() {
			if m.CustomMessage != nil {
				n++
			}
		}
		return n == workers*per
	})
	last := map[byte]int{}
	for _, m := range rcv.snapshot() {
		if m.CustomMessage == nil {
			continue
		}
		w := m.InstanceUid[0]
		if prev, ok := last[w]; ok {
			assert.Greater(t, int(m.SequenceNum), prev, "per-sender order kept")
		}
		last[w] = int(m.SequenceNum)
	}
}

func TestOnOtherAgentMessage(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	cfg := &protobufs.AgentRemoteConfig{Config: &protobufs.AgentConfigMap{}, ConfigHash: []byte("h")}
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.CustomMessage == nil {
			return nil
		}
		switch m.CustomMessage.Type {
		case "foreign": // reply addressed to another agent
			return &protobufs.ServerToAgent{
				InstanceUid: m.InstanceUid, RemoteConfig: cfg,
				CustomMessage: &protobufs.CustomMessage{Capability: "other.cap", Type: "reply"},
			}
		case "own":
			return &protobufs.ServerToAgent{InstanceUid: m.InstanceUid, RemoteConfig: cfg}
		}
		return nil
	})
	var mu sync.Mutex
	var others []*protobufs.ServerToAgent
	var ownCfg int
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint, Callbacks: types.Callbacks{
		OnMessage: func(_ context.Context, m *types.MessageData) {
			mu.Lock()
			if m.RemoteConfig != nil {
				ownCfg++
			}
			mu.Unlock()
		},
		IsOtherAgent: serves(rawMsg(5, 0, "").InstanceUid),
		OnOtherAgentMessage: func(_ context.Context, m *protobufs.ServerToAgent) {
			mu.Lock()
			others = append(others, m)
			mu.Unlock()
		},
	}}
	prepareClient(t, &settings, c)
	caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
	c.SetCapabilities(&caps)
	own := settings.InstanceUid
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())

	foreign := rawMsg(5, 1, "foreign")
	sendWhenConnected(t, c, foreign)
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(others) == 1 })
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	assert.Equal(t, 0, ownCfg, "foreign RemoteConfig must not be processed as own")
	assert.Equal(t, foreign.InstanceUid, others[0].InstanceUid)
	assert.Equal(t, "reply", others[0].CustomMessage.Type)
	mu.Unlock()

	// reply addressed to our own uid: processed normally, callback not invoked
	m := rawMsg(0, 2, "own")
	m.InstanceUid = own[:]
	sendWhenConnected(t, c, m)
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return ownCfg == 1 })
	mu.Lock()
	assert.Len(t, others, 1)
	mu.Unlock()
}

// Unless both callbacks are set, behaviour is unchanged: a message with another uid is
// processed as the client's own.
func TestOtherAgentMessageWithoutBothCallbacksProcessedAsOwn(t *testing.T) {
	never := func(context.Context, *protobufs.ServerToAgent) { t.Error("OnOtherAgentMessage called") }
	for name, cb := range map[string]types.Callbacks{
		"neither":                  {},
		"only OnOtherAgentMessage": {OnOtherAgentMessage: never},
		"only IsOtherAgent":        {IsOtherAgent: serves(rawMsg(5, 0, "").InstanceUid)},
	} {
		t.Run(name, func(t *testing.T) {
			srv := internal.StartMockServer(t)
			defer srv.Close()
			cfg := &protobufs.AgentRemoteConfig{Config: &protobufs.AgentConfigMap{}, ConfigHash: []byte("h")}
			srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
				if m.CustomMessage != nil {
					return &protobufs.ServerToAgent{InstanceUid: m.InstanceUid, RemoteConfig: cfg}
				}
				return nil
			})
			var ownCfg atomic.Int64
			cb.OnMessage = func(_ context.Context, m *types.MessageData) {
				if m.RemoteConfig != nil {
					ownCfg.Add(1)
				}
			}
			c := NewWebSocket(nil)
			settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint, Callbacks: cb}
			prepareClient(t, &settings, c)
			caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
			require.NoError(t, c.SetCapabilities(&caps))
			require.NoError(t, c.Start(context.Background(), settings))
			defer c.Stop(context.Background())
			sendWhenConnected(t, c, rawMsg(5, 1, "foreign"))
			eventually(t, func() bool { return ownCfg.Load() == 1 })
		})
	}
}

func sendWhenConnected(t *testing.T, c OpAMPClient, m *protobufs.AgentToServer) {
	eventually(t, func() bool { return c.SendRawMessage(context.Background(), m) == nil })
}

func TestSendRawMessageAfterStopNotConnected(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	sendWhenConnected(t, c, rawMsg(3, 1, "x"))
	require.NoError(t, c.Stop(context.Background()))
	assert.ErrorIs(t, c.SendRawMessage(context.Background(), rawMsg(3, 2, "y")), types.ErrRawSendNotConnected)
}

// A ctx deadline bounds a raw write. When the Server stops reading, the write times out
// and does not block the caller, the connection is closed, and the client reconnects.
func TestSendRawMessageWriteDeadline(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	stall := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(stall) }) }
	defer release()
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.CustomMessage != nil && m.CustomMessage.Type == "stall" {
			<-stall // the Server stops reading this connection
		}
		return nil
	})
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	sendWhenConnected(t, c, rawMsg(5, 1, "stall"))

	// Fill the socket buffers until a write cannot complete.
	big := rawMsg(5, 2, "big")
	big.CustomMessage.Data = make([]byte, 1<<20)
	var err error
	start := time.Now()
	for i := 0; i < 200 && err == nil; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err = c.SendRawMessage(ctx, big)
		cancel()
	}
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	assert.True(t, netErr.Timeout())
	assert.NotErrorIs(t, err, context.DeadlineExceeded, "a write timeout, not the error of the context")
	assert.Less(t, time.Since(start), 30*time.Second)

	// The client reconnects, and raw sends work again.
	release()
	sendWhenConnected(t, c, rawMsg(5, 3, "after"))
}

// On every connection the client's own message is written before any raw message, also when
// raw sends are attempted all the time.
func TestSendRawMessageAfterOwnFirstMessage(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var conns, rawFirst, rawSeen atomic.Int64
	srv.SetOnWSConnect(func(c *websocket.Conn) {
		// Read the first message of the connection here. The mock server still delivers
		// buffered messages of a connection after closing it, so OnMessage cannot tell
		// which connection a message arrived on.
		_, b, err := c.ReadMessage()
		if err != nil {
			return
		}
		var m protobufs.AgentToServer
		if proto.Unmarshal(b[1:], &m) != nil || m.CustomMessage != nil {
			rawFirst.Add(1)
		}
		conns.Add(1)
		// Drop the connection after a moment. The client reconnects.
		time.AfterFunc(2*time.Millisecond, func() { _ = c.Close() })
	})
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.CustomMessage != nil {
			rawSeen.Add(1)
		}
		return nil
	})
	c := NewWebSocket(nil)
	settings := types.StartSettings{
		OpAMPServerURL: "ws://" + srv.Endpoint,
		BackoffPolicy:  func() types.BackoffPolicy { return &mockBackoffPolicy{interval: time.Millisecond} },
	}
	prepareClient(t, &settings, c)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := uint64(0); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if c.SendRawMessage(context.Background(), rawMsg(5, i, "raw")) != nil {
				runtime.Gosched()
			}
		}
	}()
	require.NoError(t, c.Start(context.Background(), settings))
	eventually(t, func() bool { return conns.Load() >= 30 && rawSeen.Load() > 0 })
	close(stop)
	<-done
	require.NoError(t, c.Stop(context.Background()))
	assert.Zero(t, rawFirst.Load(), "a raw message was the first message on a connection")
}

// A raw write without a deadline is stuck because the Server stopped reading. Another raw
// send gives up when its context ends.
func TestSendRawMessageBehindStuckWrite(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	stall := make(chan struct{})
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.CustomMessage != nil && m.CustomMessage.Type == "stall" {
			<-stall // the Server stops reading this connection
		}
		return nil
	})
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	sendWhenConnected(t, c, rawMsg(5, 1, "stall"))

	// Write without a deadline until a write is stuck.
	var writes atomic.Int64 // started writes
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		big := rawMsg(5, 2, "big")
		big.CustomMessage.Data = make([]byte, 1<<20)
		for {
			select {
			case <-stop:
				return
			default:
			}
			writes.Add(1)
			if c.SendRawMessage(context.Background(), big) != nil {
				return
			}
		}
	}()
	eventually(t, func() bool {
		n := writes.Load()
		time.Sleep(300 * time.Millisecond)
		return n > 0 && writes.Load() == n
	})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	assert.ErrorIs(t, c.SendRawMessage(ctx, rawMsg(5, 3, "small")), context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 5*time.Second)

	// The Server reads again, and the stuck write completes.
	close(stop)
	close(stall)
	<-done
	require.NoError(t, c.Stop(context.Background()))
}

// With a context that has ended, nothing is written and the connection is kept.
func TestSendRawMessageWithEndedContext(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var conns, ended, last atomic.Int64
	srv.SetOnWSConnect(func(*websocket.Conn) { conns.Add(1) })
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		switch m.GetCustomMessage().GetType() {
		case "ended":
			ended.Add(1)
		case "last":
			last.Add(1)
		}
		return nil
	})
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	sendWhenConnected(t, c, rawMsg(5, 1, "first"))

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, c.SendRawMessage(cancelled, rawMsg(5, 2, "ended")), context.Canceled)
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	assert.ErrorIs(t, c.SendRawMessage(expired, rawMsg(5, 3, "ended")), context.DeadlineExceeded)

	require.NoError(t, c.SendRawMessage(context.Background(), rawMsg(5, 4, "last")))
	eventually(t, func() bool { return last.Load() == 1 })
	assert.Zero(t, ended.Load())
	assert.EqualValues(t, 1, conns.Load())
}

// A deadline that is about to pass does not cost a healthy connection: a write that has
// started gets enough time to complete.
func TestSendRawMessageShortDeadlineKeepsConnection(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var conns, last atomic.Int64
	srv.SetOnWSConnect(func(*websocket.Conn) { conns.Add(1) })
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.GetCustomMessage().GetType() == "last" {
			last.Add(1)
		}
		return nil
	})
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	sendWhenConnected(t, c, rawMsg(5, 0, "first"))

	for i := uint64(1); i <= 2000; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%50)*time.Microsecond)
		err := c.SendRawMessage(ctx, rawMsg(5, i, "short"))
		cancel()
		if err != nil {
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}
	}
	require.NoError(t, c.SendRawMessage(context.Background(), rawMsg(5, 2001, "last")))
	eventually(t, func() bool { return last.Load() == 1 })
	assert.EqualValues(t, 1, conns.Load())
}

// The write deadline of a raw send does not stay on the connection.
func TestSendRawMessageDeadlineNotKept(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var conns, own, last atomic.Int64
	var late atomic.Bool
	srv.SetOnWSConnect(func(*websocket.Conn) { conns.Add(1) })
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		switch {
		case m.GetCustomMessage().GetType() == "last":
			last.Add(1)
		case m.CustomMessage == nil && late.Load():
			own.Add(1)
		}
		return nil
	})
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	sendWhenConnected(t, c, rawMsg(5, 1, "first"))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	require.NoError(t, c.SendRawMessage(ctx, rawMsg(5, 2, "with deadline")))

	// Longer than any write deadline that the send above could have set.
	time.Sleep(1200 * time.Millisecond)
	late.Store(true)
	require.NoError(t, c.SetAgentDescription(createAgentDescr()))
	eventually(t, func() bool { return own.Load() == 1 })
	require.NoError(t, c.SendRawMessage(context.Background(), rawMsg(5, 3, "last")))
	eventually(t, func() bool { return last.Load() == 1 })
	assert.EqualValues(t, 1, conns.Load())
}

// Stop writes the client's AgentDisconnect also while raw sends are in progress.
func TestStopSendsAgentDisconnectDuringRawSends(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var disconnects, raws atomic.Int64
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.AgentDisconnect != nil {
			disconnects.Add(1)
		}
		if m.CustomMessage != nil {
			raws.Add(1)
		}
		return nil
	})
	for i := int64(1); i <= 5; i++ {
		c := NewWebSocket(nil)
		settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
		prepareClient(t, &settings, c)
		require.NoError(t, c.Start(context.Background(), settings))

		stop := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for seq := uint64(0); ; seq++ {
					select {
					case <-stop:
						return
					default:
					}
					if c.SendRawMessage(context.Background(), rawMsg(5, seq, "raw")) != nil {
						runtime.Gosched()
					}
				}
			}()
		}
		seen := raws.Load()
		eventually(t, func() bool { return raws.Load() > seen+100 })
		require.NoError(t, c.Stop(context.Background()))
		close(stop)
		wg.Wait()
		eventually(t, func() bool { return disconnects.Load() == i })
	}
}

// stallConn is a connection whose writes block once stall is set, as they do when the peer
// has stopped reading. A blocked write fails when the connection is closed or when its
// write deadline passes.
type stallConn struct {
	net.Conn
	stall    atomic.Bool
	blocked  atomic.Bool  // a write has blocked
	deadline atomic.Value // time.Time
	closed   chan struct{}
	once     sync.Once
}

func (c *stallConn) Write(p []byte) (int, error) {
	if !c.stall.Load() {
		return c.Conn.Write(p)
	}
	c.blocked.Store(true)
	for {
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		case <-time.After(5 * time.Millisecond):
		}
		if d, _ := c.deadline.Load().(time.Time); !d.IsZero() && !time.Now().Before(d) {
			return 0, os.ErrDeadlineExceeded
		}
	}
}

func (c *stallConn) SetWriteDeadline(t time.Time) error {
	c.deadline.Store(t)
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// A raw send without a deadline, made in a callback, is stuck because the Server stopped
// reading. Stop still returns, and the stuck send fails.
func TestStopWithRawWriteStuckInCallback(t *testing.T) {
	if testing.Short() {
		t.Skip("takes as long as the client waits to write its last messages")
	}
	srv := internal.StartMockServer(t)
	defer srv.Close()
	served := rawMsg(5, 0, "").InstanceUid
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.GetCustomMessage().GetType() == "trigger" {
			return &protobufs.ServerToAgent{InstanceUid: served}
		}
		return nil
	})
	var conn atomic.Pointer[stallConn]
	sent := make(chan error, 1)
	c := NewWebSocket(nil)
	settings := types.StartSettings{
		OpAMPServerURL: "ws://" + srv.Endpoint,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			nc, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			sc := &stallConn{Conn: nc, closed: make(chan struct{})}
			conn.Store(sc)
			return sc, nil
		},
		Callbacks: types.Callbacks{
			IsOtherAgent: serves(served),
			OnOtherAgentMessage: func(context.Context, *protobufs.ServerToAgent) {
				conn.Load().stall.Store(true)
				sent <- c.SendRawMessage(context.Background(), rawMsg(5, 2, "reply"))
			},
		},
	}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	sendWhenConnected(t, c, rawMsg(5, 1, "trigger"))
	eventually(t, func() bool { return conn.Load().blocked.Load() })

	stopped := make(chan error, 1)
	go func() { stopped <- c.Stop(context.Background()) }()
	select {
	case err := <-stopped:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Error("Stop did not return")
		_ = conn.Load().Close()
	}
	select {
	case err := <-sent:
		assert.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Error("the stuck send did not return")
	}
}

// routed records where the client delivered what it received.
type routed struct {
	mu       sync.Mutex
	others   []*protobufs.ServerToAgent
	ownCfg   int
	ownIdent int
}

// callbacks returns the callbacks of a proxy that serves the agents with the given uids.
func (r *routed) callbacks(served ...[]byte) types.Callbacks {
	return types.Callbacks{
		OnMessage: func(_ context.Context, m *types.MessageData) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if m.RemoteConfig != nil {
				r.ownCfg++
			}
			if m.AgentIdentification != nil {
				r.ownIdent++
			}
		},
		IsOtherAgent: serves(served...),
		OnOtherAgentMessage: func(_ context.Context, m *protobufs.ServerToAgent) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.others = append(r.others, m)
		},
	}
}

func (r *routed) get() (others []*protobufs.ServerToAgent, ownCfg, ownIdent int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*protobufs.ServerToAgent(nil), r.others...), r.ownCfg, r.ownIdent
}

func ownMsg(uid types.InstanceUid, typ string) *protobufs.AgentToServer {
	return &protobufs.AgentToServer{
		InstanceUid:   uid[:],
		CustomMessage: &protobufs.CustomMessage{Capability: "probe", Type: typ},
	}
}

func remoteConfig(hash string) *protobufs.AgentRemoteConfig {
	return &protobufs.AgentRemoteConfig{Config: &protobufs.AgentConfigMap{}, ConfigHash: []byte(hash)}
}

// After the Server assigns the client a new instance uid, only messages for an agent that
// the proxy serves go to OnOtherAgentMessage. Messages for the new uid, for the previous uid
// and for a uid that nobody claims are the client's own.
func TestOtherAgentRoutingAfterNewInstanceUid(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	newUid := genNewInstanceUid(t)
	servedUid := genNewInstanceUid(t)
	unknownUid := genNewInstanceUid(t)
	var oldUid types.InstanceUid
	var nextReply atomic.Value // what the Server replies to the client's next message
	nextReply.Store("")
	var lastUid atomic.Value // instance uid of the client's latest message
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		lastUid.Store(m.InstanceUid)
		switch kind := nextReply.Swap("").(string); kind {
		case "assign": // addressed to the uid the Server knows, as the spec requires
			return &protobufs.ServerToAgent{
				InstanceUid:         m.InstanceUid,
				AgentIdentification: &protobufs.AgentIdentification{NewInstanceUid: newUid[:]},
			}
		case "to-new":
			return &protobufs.ServerToAgent{InstanceUid: newUid[:], RemoteConfig: remoteConfig(kind)}
		case "to-old":
			return &protobufs.ServerToAgent{InstanceUid: oldUid[:], RemoteConfig: remoteConfig(kind)}
		case "to-unknown":
			return &protobufs.ServerToAgent{InstanceUid: unknownUid[:], RemoteConfig: remoteConfig(kind)}
		case "to-served":
			return &protobufs.ServerToAgent{InstanceUid: servedUid[:], RemoteConfig: remoteConfig(kind)}
		}
		return &protobufs.ServerToAgent{InstanceUid: m.InstanceUid}
	})

	var r routed
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint, Callbacks: r.callbacks(servedUid[:])}
	prepareClient(t, &settings, c)
	caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
	require.NoError(t, c.SetCapabilities(&caps))
	oldUid = settings.InstanceUid
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	sentWith := func(uid types.InstanceUid) func() bool {
		return func() bool {
			b, ok := lastUid.Load().([]byte)
			return ok && types.InstanceUid(b) == uid
		}
	}
	// reply makes the Server answer the client's next message with the given reply.
	reply := func(kind string) {
		nextReply.Store(kind)
		require.NoError(t, c.SetAgentDescription(createAgentDescr()))
	}
	ownCfgIs := func(n int) func() bool {
		return func() bool { _, ownCfg, _ := r.get(); return ownCfg == n }
	}
	eventually(t, sentWith(oldUid))

	reply("assign")
	eventually(t, func() bool { _, _, ownIdent := r.get(); return ownIdent == 1 })
	reply("to-new")
	eventually(t, ownCfgIs(1))
	eventually(t, sentWith(newUid)) // the client's own messages carry the new uid
	reply("to-old")
	eventually(t, ownCfgIs(2))
	reply("to-unknown")
	eventually(t, ownCfgIs(3))
	others, _, _ := r.get()
	assert.Empty(t, others, "only a message for a served agent goes to OnOtherAgentMessage")

	reply("to-served")
	eventually(t, func() bool { others, _, _ := r.get(); return len(others) == 1 })
	others, ownCfg, _ := r.get()
	assert.Equal(t, servedUid[:], others[0].InstanceUid)
	assert.Equal(t, 3, ownCfg, "a message for a served agent must not be processed as own")
}

// The client sends two messages with its old uid before it has read the reply to the first.
// The first reply assigns a new uid. The second reply is addressed to the old uid, as the
// spec requires, and carries RemoteConfig for the client itself.
func TestOwnReplyToPreviousUidAfterNewInstanceUid(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	newUid := genNewInstanceUid(t)
	gate := make(chan struct{})
	got := make(chan string, 4)
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.CustomMessage == nil {
			return nil
		}
		got <- m.CustomMessage.Type
		switch m.CustomMessage.Type {
		case "m1":
			<-gate // m2 is already in the socket buffer by now
			return &protobufs.ServerToAgent{
				InstanceUid:         m.InstanceUid,
				AgentIdentification: &protobufs.AgentIdentification{NewInstanceUid: newUid[:]},
			}
		case "m2":
			return &protobufs.ServerToAgent{InstanceUid: m.InstanceUid, RemoteConfig: remoteConfig("h")}
		}
		return nil
	})

	var r routed
	c := NewWebSocket(nil)
	settings := types.StartSettings{
		OpAMPServerURL: "ws://" + srv.Endpoint,
		Callbacks:      r.callbacks(rawMsg(5, 0, "").InstanceUid),
	}
	prepareClient(t, &settings, c)
	caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
	require.NoError(t, c.SetCapabilities(&caps))
	oldUid := settings.InstanceUid
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())

	// m1 and m2 are written with SendRawMessage and the client's own uid so that the timing
	// is fixed. On the wire they are the same as the client's own messages.
	sendWhenConnected(t, c, ownMsg(oldUid, "m1"))
	require.Equal(t, "m1", <-got)
	require.NoError(t, c.SendRawMessage(context.Background(), ownMsg(oldUid, "m2")))
	close(gate)
	require.Equal(t, "m2", <-got)

	eventually(t, func() bool { others, ownCfg, _ := r.get(); return ownCfg+len(others) >= 1 })
	others, ownCfg, ownIdent := r.get()
	assert.Equal(t, 1, ownIdent, "the new uid is adopted")
	assert.Equal(t, 1, ownCfg, "RemoteConfig for the client must be processed as own")
	assert.Empty(t, others)
}

// The Server pushes the AgentIdentification and then also replies to the client's message.
// Both are addressed to the old uid, and the reply arrives after the new uid is adopted.
func TestOwnSecondReplyAfterNewInstanceUid(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	newUid := genNewInstanceUid(t)
	var conn atomic.Pointer[websocket.Conn]
	srv.SetOnWSConnect(func(c *websocket.Conn) { conn.Store(c) })
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.CustomMessage == nil || m.CustomMessage.Type != "m1" {
			return nil
		}
		// The mock server writes its reply from this goroutine after the handler returns,
		// so writing here first is safe.
		b, err := proto.Marshal(&protobufs.ServerToAgent{
			InstanceUid:         m.InstanceUid,
			AgentIdentification: &protobufs.AgentIdentification{NewInstanceUid: newUid[:]},
		})
		require.NoError(t, err)
		require.NoError(t, conn.Load().WriteMessage(websocket.BinaryMessage, append([]byte{0}, b...)))
		return &protobufs.ServerToAgent{InstanceUid: m.InstanceUid, RemoteConfig: remoteConfig("h")}
	})

	var r routed
	c := NewWebSocket(nil)
	settings := types.StartSettings{
		OpAMPServerURL: "ws://" + srv.Endpoint,
		Callbacks:      r.callbacks(rawMsg(5, 0, "").InstanceUid),
	}
	prepareClient(t, &settings, c)
	caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
	require.NoError(t, c.SetCapabilities(&caps))
	oldUid := settings.InstanceUid
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())

	sendWhenConnected(t, c, ownMsg(oldUid, "m1"))
	eventually(t, func() bool { _, ownCfg, ownIdent := r.get(); return ownIdent == 1 && ownCfg == 1 })
	others, _, _ := r.get()
	assert.Empty(t, others, "the reply to the client's own message must not go to OnOtherAgentMessage")
}

// A Server that addresses the AgentIdentification to the new uid does not follow the spec.
// The client still adopts the new uid, and later messages for it are the client's own.
func TestNewInstanceUidAddressedToNewUid(t *testing.T) {
	testClients(t, func(t *testing.T, client OpAMPClient) {
		srv := internal.StartMockServer(t)
		defer srv.Close()
		newUid := genNewInstanceUid(t)
		var nextReply atomic.Value
		nextReply.Store("")
		var lastUid atomic.Value
		srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
			lastUid.Store(m.InstanceUid)
			switch nextReply.Swap("") {
			case "assign":
				return &protobufs.ServerToAgent{
					InstanceUid:         newUid[:],
					AgentIdentification: &protobufs.AgentIdentification{NewInstanceUid: newUid[:]},
				}
			case "cfg":
				return &protobufs.ServerToAgent{InstanceUid: newUid[:], RemoteConfig: remoteConfig("h")}
			}
			return nil
		})

		var r routed
		settings := types.StartSettings{
			OpAMPServerURL: "ws://" + srv.Endpoint,
			Callbacks:      r.callbacks(rawMsg(5, 0, "").InstanceUid),
		}
		prepareClient(t, &settings, client)
		caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
		require.NoError(t, client.SetCapabilities(&caps))
		require.NoError(t, client.Start(context.Background(), settings))
		defer client.Stop(context.Background())
		eventually(t, func() bool { return lastUid.Load() != nil })

		nextReply.Store("assign")
		require.NoError(t, client.SetAgentDescription(createAgentDescr()))
		eventually(t, func() bool { _, _, ownIdent := r.get(); return ownIdent == 1 })
		nextReply.Store("cfg")
		require.NoError(t, client.SetAgentDescription(createAgentDescr()))
		eventually(t, func() bool { _, ownCfg, _ := r.get(); return ownCfg == 1 })
		eventually(t, func() bool {
			b, _ := lastUid.Load().([]byte)
			return bytes.Equal(b, newUid[:])
		})
		others, _, _ := r.get()
		assert.Empty(t, others)
	})
}

// The HTTP client cannot send for other agents, so it ignores IsOtherAgent and
// OnOtherAgentMessage and processes every message as its own.
func TestOtherAgentCallbacksIgnoredOnHTTP(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	served := rawMsg(5, 0, "").InstanceUid
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		return &protobufs.ServerToAgent{InstanceUid: served, RemoteConfig: remoteConfig("h")}
	})
	var r routed
	c := NewHTTP(nil)
	settings := types.StartSettings{OpAMPServerURL: "http://" + srv.Endpoint, Callbacks: r.callbacks(served)}
	prepareClient(t, &settings, c)
	caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
	require.NoError(t, c.SetCapabilities(&caps))
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	eventually(t, func() bool { _, ownCfg, _ := r.get(); return ownCfg >= 1 })
	others, _, _ := r.get()
	assert.Empty(t, others)
}
