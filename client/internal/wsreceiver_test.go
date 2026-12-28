package internal

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
)

var _ types.Logger = &TestLogger{}

type TestLogger struct {
	*testing.T
}

func (logger TestLogger) Debugf(ctx context.Context, format string, v ...interface{}) {
	logger.Logf(format, v...)
}

func (logger TestLogger) Errorf(ctx context.Context, format string, v ...interface{}) {
	logger.Fatalf(format, v...)
}

type commandAction int

const (
	none commandAction = iota
	restart
	unknown
)

func TestServerToAgentCommand(t *testing.T) {
	tests := []struct {
		command *protobufs.ServerToAgentCommand
		action  commandAction
		message string
	}{
		{
			command: nil,
			action:  none,
			message: "No command should result in no action",
		},
		{
			command: &protobufs.ServerToAgentCommand{
				Type: protobufs.CommandType_CommandType_Restart,
			},
			action:  restart,
			message: "A Restart command should result in a restart",
		},
		{
			command: &protobufs.ServerToAgentCommand{
				Type: -1,
			},
			action:  unknown,
			message: "An unknown command is still passed to the OnCommand callback",
		},
	}

	for i, test := range tests {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			action := none

			callbacks := types.Callbacks{
				OnCommand: func(ctx context.Context, command *protobufs.ServerToAgentCommand) error {
					switch command.Type {
					case protobufs.CommandType_CommandType_Restart:
						action = restart
					default:
						action = unknown
					}
					return nil
				},
			}
			callbacks.SetDefaults()
			clientSyncedState := ClientSyncedState{
				remoteConfigStatus: &protobufs.RemoteConfigStatus{},
			}
			sender := WSSender{}
			capabilities := protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand
			clientSyncedState.SetCapabilities(&capabilities)
			receiver := NewWSReceiver(TestLogger{t}, callbacks, nil, &sender, &clientSyncedState, nil, new(sync.Mutex), time.Second, nil, "", nil)
			receiver.processor.ProcessReceivedMessage(context.Background(), &protobufs.ServerToAgent{
				Command: test.command,
			})
			assert.Equal(t, test.action, action, test.message)
		})
	}
}

func TestServerToAgentCommandExclusive(t *testing.T) {
	cases := []struct {
		capabilities             protobufs.AgentCapabilities
		command                  *protobufs.ServerToAgentCommand
		calledCommand            bool
		calledCommandMsg         string
		calledOnMessageConfig    bool
		calledOnMessageConfigMsg string
	}{
		{
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand,
			command: &protobufs.ServerToAgentCommand{
				Type: protobufs.CommandType_CommandType_Restart,
			},
			calledCommand:            true,
			calledCommandMsg:         "OnCommand should be called when a Command is specified and capabilities are set",
			calledOnMessageConfig:    false,
			calledOnMessageConfigMsg: "OnMessage should not be called when a Command is specified and capabilities are set",
		},
		{
			capabilities: protobufs.AgentCapabilities_AgentCapabilities_Unspecified,
			command: &protobufs.ServerToAgentCommand{
				Type: protobufs.CommandType_CommandType_Restart,
			},
			calledCommand:            false,
			calledCommandMsg:         "OnCommand should not be called when a Command is specified and capabilities are not set",
			calledOnMessageConfig:    true,
			calledOnMessageConfigMsg: "OnMessage should be called when a Command is specified and capabilities are not set",
		},
	}

	for _, test := range cases {
		calledCommand := false
		calledOnMessageConfig := false

		callbacks := types.Callbacks{
			OnCommand: func(ctx context.Context, command *protobufs.ServerToAgentCommand) error {
				calledCommand = true
				return nil
			},
			OnMessage: func(ctx context.Context, msg *types.MessageData) {
				calledOnMessageConfig = true
			},
		}
		clientSyncedState := ClientSyncedState{}
		clientSyncedState.SetCapabilities(&test.capabilities)
		receiver := NewWSReceiver(TestLogger{t}, callbacks, nil, nil, &clientSyncedState, nil, new(sync.Mutex), time.Second, nil, "", nil)
		receiver.processor.ProcessReceivedMessage(context.Background(), &protobufs.ServerToAgent{
			Command: &protobufs.ServerToAgentCommand{
				Type: protobufs.CommandType_CommandType_Restart,
			},
			RemoteConfig: &protobufs.AgentRemoteConfig{},
		})
		assert.Equal(t, test.calledCommand, calledCommand, test.calledCommandMsg)
		assert.Equal(t, test.calledOnMessageConfig, calledOnMessageConfig, test.calledOnMessageConfigMsg)
	}
}

func TestServerToAgentErrorResponse(t *testing.T) {
	tests := []struct {
		name        string
		response    *protobufs.ServerErrorResponse
		retryAfter  internal.OptionalDuration
		unavailable bool
	}{
		{
			name: "no error response",
		},
		{
			name: "unavailable with retry info",
			response: &protobufs.ServerErrorResponse{
				Type: protobufs.ServerErrorResponseType_ServerErrorResponseType_Unavailable,
				Details: &protobufs.ServerErrorResponse_RetryInfo{
					RetryInfo: &protobufs.RetryInfo{RetryAfterNanoseconds: uint64(time.Second)},
				},
			},
			retryAfter:  internal.OptionalDuration{Defined: true, Duration: time.Second},
			unavailable: true,
		},
		{
			name: "unavailable without retry info",
			response: &protobufs.ServerErrorResponse{
				Type: protobufs.ServerErrorResponseType_ServerErrorResponseType_Unavailable,
			},
			unavailable: true,
		},
		{
			name: "bad request with retry info",
			response: &protobufs.ServerErrorResponse{
				Type: protobufs.ServerErrorResponseType_ServerErrorResponseType_BadRequest,
				Details: &protobufs.ServerErrorResponse_RetryInfo{
					RetryInfo: &protobufs.RetryInfo{RetryAfterNanoseconds: uint64(time.Second)},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var received *protobufs.ServerErrorResponse
			callbacks := types.Callbacks{
				OnError: func(ctx context.Context, err *protobufs.ServerErrorResponse) {
					received = err
				},
			}
			callbacks.SetDefaults()
			clientSyncedState := ClientSyncedState{}
			receiver := NewWSReceiver(TestLogger{t}, callbacks, nil, nil, &clientSyncedState, nil, new(sync.Mutex), time.Second, nil, "", nil)
			retryAfter, unavailable := receiver.processor.ProcessReceivedMessage(context.Background(), &protobufs.ServerToAgent{
				ErrorResponse: test.response,
			})
			assert.Equal(t, test.retryAfter, retryAfter)
			assert.Equal(t, test.unavailable, unavailable)
			assert.Equal(t, test.response, received)
		})
	}
}

func TestDecodeMessage(t *testing.T) {
	msgsToTest := []*protobufs.ServerToAgent{
		{}, // Empty message
		{
			InstanceUid: []byte("0123456789123456"),
		},
	}

	// Try with and without header byte. This is only necessary until the
	// end of grace period that ends Feb 1, 2023. After that the header is
	// no longer optional.
	withHeaderTests := []bool{false, true}

	for _, msg := range msgsToTest {
		for _, withHeader := range withHeaderTests {
			bytes, err := proto.Marshal(msg)
			require.NoError(t, err)

			if withHeader {
				// Prepend zero header byte.
				bytes = append([]byte{0}, bytes...)
			}

			var decoded protobufs.ServerToAgent
			err = internal.DecodeWSMessage(bytes, &decoded)
			require.NoError(t, err)

			assert.True(t, proto.Equal(msg, &decoded))
		}
	}
}

func TestReceiverLoopStop(t *testing.T) {
	srv := StartMockServer(t)

	conn, _, err := websocket.DefaultDialer.DialContext(
		context.Background(),
		"ws://"+srv.Endpoint,
		nil,
	)
	require.NoError(t, err)

	var receiverLoopStopped atomic.Bool

	callbacks := types.Callbacks{}
	clientSyncedState := ClientSyncedState{
		remoteConfigStatus: &protobufs.RemoteConfigStatus{},
	}
	sender := WSSender{}
	capabilities := protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand
	clientSyncedState.SetCapabilities(&capabilities)
	receiver := NewWSReceiver(TestLogger{t}, callbacks, conn, &sender, &clientSyncedState, nil, new(sync.Mutex), time.Second, nil, "", nil)
	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		receiver.ReceiverLoop(ctx)
		receiverLoopStopped.Store(true)
	}()
	cancel()

	assert.Eventually(t, func() bool {
		return receiverLoopStopped.Load()
	}, 2*time.Second, 100*time.Millisecond, "ReceiverLoop should stop when context is cancelled")
}

func TestWSPackageUpdatesInParallel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var messages atomic.Int32
	var mux sync.Mutex
	blockSyncCh := make(chan struct{})
	doneCh := make([]<-chan struct{}, 0)
	localPackageState := NewInMemPackagesStore()

	// Use `ch` to simulate blocking behavior on the second call to Sync().
	// This will allow both Sync() calls to be called in parallel; we will
	// first make sure that both are inflight before manually releasing the
	// channel so that both go through in sequence.
	localPackageState.onAllPackagesHash = func() {
		if localPackageState.lastReportedStatuses != nil {
			<-blockSyncCh
		}
	}
	callbacks := types.Callbacks{}
	callbacks.SetDefaults()
	callbacks.OnMessage = func(ctx context.Context, msg *types.MessageData) {
		err := msg.PackageSyncer.Sync(ctx)
		assert.NoError(t, err)
		messages.Add(1)
		doneCh = append(doneCh, msg.PackageSyncer.Done())
	}
	clientSyncedState := &ClientSyncedState{}
	capabilities := protobufs.AgentCapabilities_AgentCapabilities_AcceptsPackages
	sender := NewSender(&internal.NopLogger{})
	clientSyncedState.SetCapabilities(&capabilities)
	receiver := NewWSReceiver(&internal.NopLogger{}, callbacks, nil, sender, clientSyncedState, localPackageState, &mux, time.Second, nil, "", nil)

	receiver.processor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			PackagesAvailable: &protobufs.PackagesAvailable{
				Packages: map[string]*protobufs.PackageAvailable{
					"package1": {
						Type:    protobufs.PackageType_PackageType_TopLevel,
						Version: "1.0.0",
						File: &protobufs.DownloadableFile{
							DownloadUrl: "foo",
							ContentHash: []byte{4, 5},
						},
						Hash: []byte{1, 2, 3},
					},
				},
				AllPackagesHash: []byte{1, 2, 3, 4, 5},
			},
		})
	receiver.processor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			PackagesAvailable: &protobufs.PackagesAvailable{
				Packages: map[string]*protobufs.PackageAvailable{
					"package22": {
						Type:    protobufs.PackageType_PackageType_TopLevel,
						Version: "1.0.0",
						File: &protobufs.DownloadableFile{
							DownloadUrl: "bar",
							ContentHash: []byte{4, 5},
						},
						Hash: []byte{1, 2, 3},
					},
				},
				AllPackagesHash: []byte{1, 2, 3, 4, 5},
			},
		})

	// Make sure that both Sync calls have gone through _before_ releasing the first one.
	// This means that they're both called in parallel, and that the race
	// detector would always report a race condition, but proper locking makes
	// sure that's not the case.
	assert.Eventually(t, func() bool {
		return messages.Load() == 2
	}, 2*time.Second, 100*time.Millisecond, "both messages must have been processed successfully")

	// Release the second Sync call so it can continue and wait for both of them to complete.
	blockSyncCh <- struct{}{}
	<-doneCh[0]
	<-doneCh[1]

	cancel()
}

func TestReceiveMessage(t *testing.T) {
	tests := []struct {
		name     string
		server   func(t *testing.T) *httptest.Server
		hasError bool
	}{{
		name: "binary message",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, r, nil)
				require.NoError(t, err)

				uid, err := uuid.NewV7()
				require.NoError(t, err)
				p, err := uid.MarshalBinary()
				require.NoError(t, err)
				response := &protobufs.ServerToAgent{
					InstanceUid: p,
				}
				msg, err := proto.Marshal(response)
				require.NoError(t, err)
				err = conn.WriteMessage(websocket.BinaryMessage, msg)
				require.NoError(t, err)
			}))
		},
		hasError: false,
	}, {
		name: "text message",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, r, nil)
				require.NoError(t, err)

				err = conn.WriteMessage(websocket.TextMessage, []byte(`Hello, World!`))
				require.NoError(t, err)
			}))
		},
		hasError: true,
	}, {
		name: "invalid protobuf",
		server: func(t *testing.T) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, r, nil)
				require.NoError(t, err)

				// Header byte, then field 1 announcing 5 bytes but carrying only 1.
				err = conn.WriteMessage(websocket.BinaryMessage, []byte{0x00, 0x0a, 0x05, 0x01})
				require.NoError(t, err)
			}))
		},
		hasError: true,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.server(t)
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			conn, _, err := websocket.DefaultDialer.DialContext(
				t.Context(),
				"ws://"+u.Host,
				nil,
			)
			require.NoError(t, err)

			callbacks := types.Callbacks{}
			callbacks.SetDefaults()
			state := &ClientSyncedState{}
			capabilities := protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus
			state.SetCapabilities(&capabilities)
			rec := NewWSReceiver(&internal.NopLogger{}, callbacks, conn, NewSender(&internal.NopLogger{}), state, nil, new(sync.Mutex), time.Second, nil, "", nil)

			_, err = rec.receiveMessage(context.Background(), &protobufs.ServerToAgent{})
			if tc.hasError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestReceiveMessageReturnsReceivedPayloadSize(t *testing.T) {
	// Field 1 (instance_uid) appears twice. Decoding keeps the last value, so
	// re-encoding the decoded message gives fewer bytes than were received.
	payload := []byte{
		0x0a, 0x02, 0x01, 0x02,
		0x0a, 0x02, 0x03, 0x04,
	}
	decoded := &protobufs.ServerToAgent{}
	require.NoError(t, proto.Unmarshal(payload, decoded))
	require.Less(t, proto.Size(decoded), len(payload))

	tests := []struct {
		name    string
		message []byte
	}{
		{name: "with header", message: append([]byte{0x00}, payload...)},
		{name: "without header", message: payload},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, r, nil)
				require.NoError(t, err)
				require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, tc.message))
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			require.NoError(t, err)
			conn, _, err := websocket.DefaultDialer.DialContext(t.Context(), "ws://"+u.Host, nil)
			require.NoError(t, err)
			defer conn.Close()

			callbacks := types.Callbacks{}
			callbacks.SetDefaults()
			rec := NewWSReceiver(&internal.NopLogger{}, callbacks, conn, NewSender(&internal.NopLogger{}), &ClientSyncedState{}, nil, new(sync.Mutex), time.Second, nil, "", nil)

			msg := &protobufs.ServerToAgent{}
			size, err := rec.receiveMessage(context.Background(), msg)
			require.NoError(t, err)
			assert.Equal(t, len(payload), size)
			assert.Equal(t, []byte{0x03, 0x04}, msg.InstanceUid)
		})
	}
}
