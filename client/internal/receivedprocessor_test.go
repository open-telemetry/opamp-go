package internal

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
)

func TestCommandStatusReporting(t *testing.T) {
	commandID := []byte("command-1")

	tests := []struct {
		name         string
		capabilities protobufs.AgentCapabilities
		// Defaults to Restart.
		commandType protobufs.CommandType
		commandErr  error
		// Whether OnCommand is expected to be called.
		notCalled bool
		// Status observed from inside OnCommand.
		duringStatus *protobufs.CommandStatus
		// Status in the state and the pending message after OnCommand returns.
		afterStatus *protobufs.CommandStatus
	}{
		{
			name:         "capability not set",
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand,
		},
		{
			name: "command succeeds",
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand |
				protobufs.AgentCapabilities_AgentCapabilities_ReportsCommandStatus,
			duringStatus: &protobufs.CommandStatus{
				CommandId: commandID,
				Type:      protobufs.CommandType_CommandType_Restart,
				Status:    protobufs.CommandStatuses_CommandStatuses_EXECUTING,
			},
			afterStatus: &protobufs.CommandStatus{
				CommandId: commandID,
				Type:      protobufs.CommandType_CommandType_Restart,
				Status:    protobufs.CommandStatuses_CommandStatuses_EXECUTING,
			},
		},
		{
			name: "command fails",
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand |
				protobufs.AgentCapabilities_AgentCapabilities_ReportsCommandStatus,
			commandErr: errors.New("restart failed"),
			duringStatus: &protobufs.CommandStatus{
				CommandId: commandID,
				Type:      protobufs.CommandType_CommandType_Restart,
				Status:    protobufs.CommandStatuses_CommandStatuses_EXECUTING,
			},
			afterStatus: &protobufs.CommandStatus{
				CommandId:    commandID,
				Type:         protobufs.CommandType_CommandType_Restart,
				Status:       protobufs.CommandStatuses_CommandStatuses_FAILED,
				ErrorMessage: "restart failed",
			},
		},
		{
			name:         "restart not accepted",
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_ReportsCommandStatus,
			notCalled:    true,
			afterStatus: &protobufs.CommandStatus{
				CommandId:    commandID,
				Type:         protobufs.CommandType_CommandType_Restart,
				Status:       protobufs.CommandStatuses_CommandStatuses_UNSUPPORTED,
				ErrorMessage: "command CommandType_Restart is not accepted by the agent",
			},
		},
		{
			name: "agent does not support the command type",
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand |
				protobufs.AgentCapabilities_AgentCapabilities_ReportsCommandStatus,
			commandType: protobufs.CommandType(42),
			commandErr:  fmt.Errorf("unknown command: %w", types.ErrCommandUnsupported),
			duringStatus: &protobufs.CommandStatus{
				CommandId: commandID,
				Type:      protobufs.CommandType(42),
				Status:    protobufs.CommandStatuses_CommandStatuses_EXECUTING,
			},
			afterStatus: &protobufs.CommandStatus{
				CommandId:    commandID,
				Type:         protobufs.CommandType(42),
				Status:       protobufs.CommandStatuses_CommandStatuses_UNSUPPORTED,
				ErrorMessage: "unknown command: command is not supported",
			},
		},
		{
			name:      "restart not accepted without status capability",
			notCalled: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientSyncedState := &ClientSyncedState{}
			require.NoError(t, clientSyncedState.SetCapabilities(&test.capabilities))
			sender := NewSender(&sharedinternal.NopLogger{})

			var duringStatus *protobufs.CommandStatus
			called := false
			callbacks := types.Callbacks{
				OnCommand: func(_ context.Context, _ *protobufs.ServerToAgentCommand) error {
					called = true
					duringStatus = clientSyncedState.CommandStatus()
					return test.commandErr
				},
			}
			callbacks.SetDefaults()

			processor := newReceivedProcessor(&sharedinternal.NopLogger{}, callbacks, sender, clientSyncedState, nil, new(sync.Mutex), time.Second)
			processor.ProcessReceivedMessage(t.Context(), &protobufs.ServerToAgent{
				Command: &protobufs.ServerToAgentCommand{
					Type:      test.commandType,
					CommandId: commandID,
				},
			})

			assert.Equal(t, !test.notCalled, called)

			assertCommandStatus(t, test.duringStatus, duringStatus)
			assertCommandStatus(t, test.afterStatus, clientSyncedState.CommandStatus())
			assertCommandStatus(t, test.afterStatus, sender.NextMessage().PopPending().GetCommandStatus())
		})
	}
}

func assertCommandStatus(t *testing.T, expected, actual *protobufs.CommandStatus) {
	t.Helper()
	if expected == nil {
		assert.Nil(t, actual)
		return
	}
	require.NotNil(t, actual)
	assert.Equal(t, expected.CommandId, actual.CommandId)
	assert.Equal(t, expected.Type, actual.Type)
	assert.Equal(t, expected.Status, actual.Status)
	assert.Equal(t, expected.ErrorMessage, actual.ErrorMessage)
}

func TestCommandStatusReportedInFullState(t *testing.T) {
	tests := []struct {
		name         string
		capabilities protobufs.AgentCapabilities
		wantStatus   bool
	}{
		{
			name:         "capability set",
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_ReportsCommandStatus,
			wantStatus:   true,
		},
		{
			name:         "capability not set",
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientSyncedState := &ClientSyncedState{}
			require.NoError(t, clientSyncedState.SetCapabilities(&test.capabilities))
			require.NoError(t, clientSyncedState.SetCommandStatus(&protobufs.CommandStatus{
				CommandId: []byte("command-1"),
				Status:    protobufs.CommandStatuses_CommandStatuses_COMPLETED,
			}))
			sender := NewSender(&sharedinternal.NopLogger{})
			callbacks := types.Callbacks{}
			callbacks.SetDefaults()

			processor := newReceivedProcessor(&sharedinternal.NopLogger{}, callbacks, sender, clientSyncedState, nil, new(sync.Mutex), time.Second)
			processor.ProcessReceivedMessage(t.Context(), &protobufs.ServerToAgent{
				Flags: uint64(protobufs.ServerToAgentFlags_ServerToAgentFlags_ReportFullState),
			})

			status := sender.NextMessage().PopPending().GetCommandStatus()
			if test.wantStatus {
				require.NotNil(t, status)
				assert.Equal(t, []byte("command-1"), status.CommandId)
				assert.Equal(t, protobufs.CommandStatuses_CommandStatuses_COMPLETED, status.Status)
			} else {
				assert.Nil(t, status)
			}
		})
	}
}

func TestRcvCommandNil(t *testing.T) {
	capabilities := protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsCommandStatus
	clientSyncedState := &ClientSyncedState{}
	require.NoError(t, clientSyncedState.SetCapabilities(&capabilities))
	sender := NewSender(&sharedinternal.NopLogger{})
	called := false
	callbacks := types.Callbacks{
		OnCommand: func(context.Context, *protobufs.ServerToAgentCommand) error {
			called = true
			return nil
		},
	}
	callbacks.SetDefaults()

	processor := newReceivedProcessor(&sharedinternal.NopLogger{}, callbacks, sender, clientSyncedState, nil, new(sync.Mutex), time.Second)
	processor.rcvCommand(t.Context(), nil)

	assert.False(t, called)
	assert.Nil(t, clientSyncedState.CommandStatus())
}

func TestSetCommandStatusNilIsNotSent(t *testing.T) {
	clientSyncedState := &ClientSyncedState{}
	sender := NewSender(&sharedinternal.NopLogger{})
	callbacks := types.Callbacks{}
	callbacks.SetDefaults()

	processor := newReceivedProcessor(&sharedinternal.NopLogger{}, callbacks, sender, clientSyncedState, nil, new(sync.Mutex), time.Second)
	processor.setCommandStatus(t.Context(), nil)

	assert.Nil(t, clientSyncedState.CommandStatus())
	assert.Nil(t, sender.NextMessage().PopPending())
}
