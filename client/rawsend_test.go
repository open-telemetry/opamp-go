package client

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func TestSendRawMessageNotSupportedOnHTTP(t *testing.T) {
	assert.ErrorIs(t, NewHTTP(nil).SendRawMessage(context.Background(), rawMsg(9, 1, "x")), types.ErrRawSendNotSupported)
}

func TestSendRawMessageBeforeConnect(t *testing.T) {
	assert.ErrorIs(t, NewWebSocket(nil).SendRawMessage(context.Background(), rawMsg(9, 1, "x")), types.ErrNotConnected)
}

// Two raw sends back to back arrive in order and unmodified; the client's own state
// (instance uid, capabilities, sequence numbers, pending message) is unaffected.
func TestSendRawMessageOrderAndOwnStateUntouched(t *testing.T) {
	srv := internal.StartMockServer(t)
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

// Without the callback, behaviour is unchanged: a message with another uid is processed as own.
func TestOtherAgentMessageWithoutCallbackProcessedAsOwn(t *testing.T) {
	srv := internal.StartMockServer(t)
	cfg := &protobufs.AgentRemoteConfig{Config: &protobufs.AgentConfigMap{}, ConfigHash: []byte("h")}
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if m.CustomMessage != nil {
			return &protobufs.ServerToAgent{InstanceUid: m.InstanceUid, RemoteConfig: cfg}
		}
		return nil
	})
	var n int
	var mu sync.Mutex
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint, Callbacks: types.Callbacks{
		OnMessage: func(_ context.Context, m *types.MessageData) { mu.Lock(); n++; mu.Unlock() },
	}}
	prepareClient(t, &settings, c)
	caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
	c.SetCapabilities(&caps)
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	sendWhenConnected(t, c, rawMsg(5, 1, "foreign"))
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return n >= 1 })
}

func sendWhenConnected(t *testing.T, c OpAMPClient, m *protobufs.AgentToServer) {
	eventually(t, func() bool { return c.SendRawMessage(context.Background(), m) == nil })
}

func TestSendRawMessageAfterStopNotConnected(t *testing.T) {
	srv := internal.StartMockServer(t)
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	sendWhenConnected(t, c, rawMsg(3, 1, "x"))
	require.NoError(t, c.Stop(context.Background()))
	assert.ErrorIs(t, c.SendRawMessage(context.Background(), rawMsg(3, 2, "y")), types.ErrNotConnected)
}
