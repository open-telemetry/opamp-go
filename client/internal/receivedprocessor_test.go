package internal

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
)

func TestOtherAgentMessage(t *testing.T) {
	a, b, other := types.InstanceUid{1}, types.InstanceUid{2}, types.InstanceUid{3}
	var others, restarts int
	callbacks := types.Callbacks{
		OnCommand: func(context.Context, *protobufs.ServerToAgentCommand) error {
			restarts++
			return nil
		},
		OnOtherAgentMessage: func(context.Context, *protobufs.ServerToAgent) { others++ },
	}
	callbacks.SetDefaults()
	sender := NewSender(TestLogger{t})
	require.NoError(t, sender.SetInstanceUid(a))
	state := &ClientSyncedState{}
	caps := protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand
	require.NoError(t, state.SetCapabilities(&caps))
	newConnection := func() receivedProcessor {
		return newReceivedProcessor(TestLogger{t}, callbacks, sender, state, nil, new(sync.Mutex), time.Second)
	}
	r := newConnection()

	// restart sends a restart Command to uid, and reports whether the client ran it as its own.
	restart := func(uid []byte) bool {
		o, own := others, restarts
		r.ProcessReceivedMessage(context.Background(), &protobufs.ServerToAgent{
			InstanceUid: uid,
			Command:     &protobufs.ServerToAgentCommand{Type: protobufs.CommandType_CommandType_Restart},
		}, false)
		require.Equal(t, 1, others-o+restarts-own, "processed exactly once")
		return restarts > own
	}

	assert.True(t, restart(a[:]), "the client's uid")
	assert.True(t, restart(nil), "no uid")
	assert.False(t, restart(other[:]), "another agent's uid")
	assert.False(t, restart(a[:8]), "only the first bytes of the client's uid")

	// The Server assigns b. Replies to messages that the client sent with a are still own.
	r.ProcessReceivedMessage(context.Background(), &protobufs.ServerToAgent{
		InstanceUid:         a[:],
		AgentIdentification: &protobufs.AgentIdentification{NewInstanceUid: b[:]},
	}, false)
	require.Equal(t, b[:], sender.NextMessage().InstanceUid())
	assert.True(t, restart(a[:]), "the uid used earlier on this connection")
	assert.True(t, restart(b[:]), "the new uid")
	assert.True(t, restart(a[:]), "the earlier uid, also after the new one was used")
	assert.False(t, restart(other[:]), "another agent's uid")

	// An AgentIdentification for another agent is not applied to the client.
	r.ProcessReceivedMessage(context.Background(), &protobufs.ServerToAgent{
		InstanceUid:         other[:],
		AgentIdentification: &protobufs.AgentIdentification{NewInstanceUid: other[:]},
	}, false)
	assert.Equal(t, b[:], sender.NextMessage().InstanceUid())

	// On the next connection, the uid used before is another agent's.
	r = newConnection()
	assert.False(t, restart(a[:]), "a uid used on an earlier connection")
	assert.True(t, restart(b[:]), "the client's uid")

	// Without the callback, every message is the client's own, as before.
	callbacks.OnOtherAgentMessage = nil
	r = newConnection()
	assert.True(t, restart(other[:]))
}
