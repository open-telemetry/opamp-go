package client

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/internal"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
)

// A proxy round trip: the client sends a message of another agent, and the Server's reply
// to that agent goes to OnOtherAgentMessage, not to the client's own callbacks.
func TestSendRawMessage(t *testing.T) {
	other := types.InstanceUid{5}
	raw := &protobufs.AgentToServer{InstanceUid: other[:], SequenceNum: 42, Capabilities: 0x1234}

	srv := internal.StartMockServer(t)
	defer srv.Close()
	var mu sync.Mutex
	var received []*protobufs.AgentToServer
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		mu.Lock()
		received = append(received, m)
		mu.Unlock()
		if !proto.Equal(m, raw) {
			return nil
		}
		return &protobufs.ServerToAgent{
			InstanceUid: m.InstanceUid,
			Command:     &protobufs.ServerToAgentCommand{Type: protobufs.CommandType_CommandType_Restart},
		}
	})

	var restarts atomic.Int64
	others := make(chan *protobufs.ServerToAgent, 100)
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint, Callbacks: types.Callbacks{
		OnCommand: func(context.Context, *protobufs.ServerToAgentCommand) error {
			restarts.Add(1)
			return nil
		},
		OnOtherAgentMessage: func(_ context.Context, m *protobufs.ServerToAgent) { others <- m },
	}}
	prepareClient(t, &settings, c)
	caps := coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand
	require.NoError(t, c.SetCapabilities(&caps))

	// A message passed before the connection is up waits, and is written after the client's
	// first message.
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	require.NoError(t, c.SendRawMessage(context.Background(), raw))

	select {
	case m := <-others:
		assert.Equal(t, other[:], m.InstanceUid)
	case <-time.After(5 * time.Second):
		t.Fatal("the reply for the other agent did not reach OnOtherAgentMessage")
	}
	assert.Zero(t, restarts.Load(), "the other agent's Command ran on the client")

	// With an ended ctx nothing is sent. A message without an instance uid is rejected,
	// because the Server's reply to it would be processed as the client's own.
	ended, end := context.WithCancel(context.Background())
	end()
	for range 20 {
		assert.ErrorIs(t, c.SendRawMessage(ended, raw), context.Canceled)
	}
	assert.Error(t, c.SendRawMessage(context.Background(), &protobufs.AgentToServer{}))
	assert.Error(t, c.SendRawMessage(context.Background(), nil))

	// One more message marks the end: everything sent before it has been received.
	last := &protobufs.AgentToServer{InstanceUid: []byte{6}}
	require.NoError(t, c.SendRawMessage(context.Background(), last))
	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return proto.Equal(received[len(received)-1], last)
	})

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, settings.InstanceUid[:], received[0].InstanceUid, "the client's first message comes first")
	var raws int
	for _, m := range received {
		if proto.Equal(m, raw) {
			raws++
		}
	}
	assert.Equal(t, 1, raws, "the message is written once, as it is")
}

// Misuse fails instead of processing another agent's messages as the client's own:
// SendRawMessage without OnOtherAgentMessage, and the callback with payload trust
// verification, which rejects messages for other agents.
func TestSendRawMessageNeedsCallback(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	c := NewWebSocket(nil)
	settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))
	defer c.Stop(context.Background())
	assert.Error(t, c.SendRawMessage(context.Background(), &protobufs.AgentToServer{InstanceUid: []byte{5}}))

	testClients(t, func(t *testing.T, client OpAMPClient) {
		settings := types.StartSettings{
			OpAMPServerURL:       "ws://" + srv.Endpoint,
			PayloadTrustProvider: newE2EPKI(t).fixedAnchor(t),
			Callbacks: types.Callbacks{
				OnOtherAgentMessage: func(context.Context, *protobufs.ServerToAgent) {},
			},
		}
		prepareClient(t, &settings, client)
		caps := attestedCaps
		require.NoError(t, client.SetCapabilities(&caps))
		assert.Error(t, client.Start(context.Background(), settings))
	})
}

// While a proxy sends all the time, the client still sends its own heartbeats, and Stop
// still writes its AgentDisconnect. Senders that are waiting return when their ctx ends.
func TestSendRawMessageAllTheTime(t *testing.T) {
	srv := internal.StartMockServer(t)
	defer srv.Close()
	var raws, own, disconnects atomic.Int64
	srv.SetOnMessage(func(m *protobufs.AgentToServer) *protobufs.ServerToAgent {
		switch {
		case m.AgentDisconnect != nil:
			disconnects.Add(1)
		case len(m.InstanceUid) == 1:
			raws.Add(1)
		default:
			own.Add(1)
		}
		return nil
	})
	c := NewWebSocket(nil)
	heartbeat := 50 * time.Millisecond
	settings := types.StartSettings{
		OpAMPServerURL:    "ws://" + srv.Endpoint,
		HeartbeatInterval: &heartbeat,
		Capabilities:      coreCapabilities | protobufs.AgentCapabilities_AgentCapabilities_ReportsHeartbeat,
		Callbacks: types.Callbacks{
			OnOtherAgentMessage: func(context.Context, *protobufs.ServerToAgent) {},
		},
	}
	prepareClient(t, &settings, c)
	require.NoError(t, c.Start(context.Background(), settings))

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				_ = c.SendRawMessage(ctx, &protobufs.AgentToServer{InstanceUid: []byte{5}})
			}
		}()
	}
	eventually(t, func() bool { return raws.Load() > 100 })
	first := own.Load()
	eventually(t, func() bool { return own.Load() >= first+3 })
	require.NoError(t, c.Stop(context.Background()))
	eventually(t, func() bool { return disconnects.Load() == 1 })
	cancel()
	wg.Wait()
}
