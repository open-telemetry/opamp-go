package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/internal"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal/testhelpers"
	"github.com/open-telemetry/opamp-go/protobufs"
)

func TestWSSenderReportsHeartbeat(t *testing.T) {
	tests := []struct {
		name                  string
		clientEnableHeartbeat bool
		serverEnableHeartbeat bool
		expectHeartbeats      bool
	}{
		{"enable heartbeat", true, true, true},
		{"client disable heartbeat", false, true, false},
		{"server disable heartbeat", true, false, false},
	}

	for _, tt := range tests {
		srv := internal.StartMockServer(t)

		var firstMsg atomic.Bool
		var conn atomic.Value
		srv.SetOnWSConnect(func(c *websocket.Conn) {
			conn.Store(c)
			firstMsg.Store(true)
		})
		var msgCount atomic.Int64
		srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
			if firstMsg.Load() {
				firstMsg.Store(false)
				resp := &protobufs.ServerToAgent{
					InstanceUid: msg.InstanceUid,
					ConnectionSettings: &protobufs.ConnectionSettingsOffers{
						Opamp: &protobufs.OpAMPConnectionSettings{
							HeartbeatIntervalSeconds: 1,
						},
					},
				}
				if !tt.serverEnableHeartbeat {
					resp.ConnectionSettings.Opamp.HeartbeatIntervalSeconds = 0
				}
				return resp
			}
			msgCount.Add(1)
			return nil
		})

		// Start an OpAMP/WebSocket client.
		settings := types.StartSettings{
			OpAMPServerURL: "ws://" + srv.Endpoint,
		}
		if tt.clientEnableHeartbeat {
			settings.Capabilities = protobufs.AgentCapabilities_AgentCapabilities_ReportsHeartbeat
		}
		client := NewWebSocket(nil)
		startClient(t, settings, client)

		// Wait for connection to be established.
		eventually(t, func() bool { return conn.Load() != nil })

		if tt.expectHeartbeats {
			assert.Eventually(t, func() bool {
				return msgCount.Load() >= 2
			}, 3*time.Second, 10*time.Millisecond)
		} else {
			assert.Never(t, func() bool {
				return msgCount.Load() >= 2
			}, 50*time.Millisecond, 10*time.Millisecond)
		}

		// Stop the client.
		err := client.Stop(context.Background())
		assert.NoError(t, err)
	}
}

func TestWSClientStartWithHeartbeatInterval(t *testing.T) {
	tests := []struct {
		name                  string
		clientEnableHeartbeat bool
		expectHeartbeats      bool
	}{
		{"client enable heartbeat", true, true},
		{"client disable heartbeat", false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := internal.StartMockServer(t)

			var conn atomic.Value
			srv.SetOnWSConnect(func(c *websocket.Conn) {
				conn.Store(c)
			})
			var msgCount atomic.Int64
			srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
				msgCount.Add(1)
				return nil
			})

			// Start an OpAMP/WebSocket client.
			heartbeat := 10 * time.Millisecond
			settings := types.StartSettings{
				OpAMPServerURL:    "ws://" + srv.Endpoint,
				HeartbeatInterval: &heartbeat,
			}
			if tt.clientEnableHeartbeat {
				settings.Capabilities = protobufs.AgentCapabilities_AgentCapabilities_ReportsHeartbeat
			}
			client := NewWebSocket(nil)
			startClient(t, settings, client)

			// Wait for connection to be established.
			eventually(t, func() bool { return conn.Load() != nil })

			if tt.expectHeartbeats {
				assert.Eventually(t, func() bool {
					return msgCount.Load() >= 2
				}, 5*time.Second, 10*time.Millisecond)
			} else {
				assert.Never(t, func() bool {
					return msgCount.Load() >= 2
				}, 50*time.Millisecond, 10*time.Millisecond)
			}

			// Stop the client.
			err := client.Stop(context.Background())
			assert.NoError(t, err)
		})
	}
}

func TestWSClientResponseMessageSizeLimit(t *testing.T) {
	serverConnCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		serverConnCh <- conn
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	u.Scheme = "ws"

	client := NewWebSocket(nil)
	client.dialOptions = websocket.DialOptions{}
	client.url = u
	client.getHeader = func() http.Header { return nil }
	client.maxMessageSize = 1
	client.common.Callbacks.SetDefaults()

	_, err = client.tryConnectOnce(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.conn.CloseNow() })

	serverConn := <-serverConnCh
	t.Cleanup(func() { _ = serverConn.CloseNow() })

	require.NoError(t, serverConn.Write(context.Background(), websocket.MessageBinary, []byte("xx")))
	readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRead()
	_, _, err = client.conn.Read(readCtx)
	assert.ErrorIs(t, err, websocket.ErrMessageTooBig)
}

func TestDisconnectWSByServer(t *testing.T) {
	// Start a Server.
	srv := internal.StartMockServer(t)

	var conn atomic.Value
	srv.SetOnWSConnect(func(c *websocket.Conn) {
		conn.Store(c)
	})

	// Start an OpAMP/WebSocket client.
	var connected int64
	var connectErr atomic.Value
	settings := types.StartSettings{
		Callbacks: types.Callbacks{
			OnConnect: func(ctx context.Context) {
				atomic.StoreInt64(&connected, 1)
			},
			OnConnectFailed: func(ctx context.Context, err error) {
				connectErr.Store(err)
			},
		},
	}
	settings.OpAMPServerURL = "ws://" + srv.Endpoint
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	// Wait for connection to be established.
	eventually(t, func() bool { return conn.Load() != nil })
	assert.True(t, connectErr.Load() == nil)

	// Close the Server and forcefully disconnect.
	srv.Close()
	_ = conn.Load().(*websocket.Conn).CloseNow()

	// The client must retry and must fail now.
	eventually(t, func() bool { return connectErr.Load() != nil })

	// Stop the client.
	err := client.Stop(context.Background())
	assert.NoError(t, err)
}

func TestVerifyWSCompress(t *testing.T) {
	tests := []bool{false, true}
	for _, withCompression := range tests {
		t.Run(fmt.Sprintf("%v", withCompression), func(t *testing.T) {
			// Start a Server.
			srv := internal.StartMockServer(t)
			srv.EnableExpectMode()
			if withCompression {
				srv.EnableCompression()
			}

			// We use a transparent TCP proxy to be able to count the actual bytes transferred so that
			// we can test the number of actual bytes vs number of expected bytes with and without compression.
			proxy := testhelpers.NewProxy(srv.Endpoint)
			assert.NoError(t, proxy.Start())

			// Start an OpAMP/WebSocket client.
			var clientGotRemoteConfig atomic.Value
			settings := types.StartSettings{
				Callbacks: types.Callbacks{
					OnMessage: func(ctx context.Context, msg *types.MessageData) {
						if msg.RemoteConfig != nil {
							clientGotRemoteConfig.Store(msg.RemoteConfig)
						}
					},
					GetEffectiveConfig: func(ctx context.Context) (*protobufs.EffectiveConfig, error) {
						// If the client already received a remote config offer make sure to report
						// the effective config back to the server.
						var effCfg []byte
						remoteCfg, _ := clientGotRemoteConfig.Load().(*protobufs.AgentRemoteConfig)
						if remoteCfg != nil {
							effCfg = remoteCfg.Config.ConfigMap[""].Body
						}
						return &protobufs.EffectiveConfig{
							ConfigMap: &protobufs.AgentConfigMap{
								ConfigMap: map[string]*protobufs.AgentConfigObject{
									"key": {
										Body: effCfg,
									},
								},
							},
						}, nil
					},
				},
				Capabilities: protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig |
					protobufs.AgentCapabilities_AgentCapabilities_ReportsEffectiveConfig,
			}
			settings.OpAMPServerURL = "ws://" + proxy.IncomingEndpoint()

			if withCompression {
				settings.EnableCompression = true
			}

			client := NewWebSocket(nil)
			startClient(t, settings, client)

			// Use highly compressible config body.
			uncompressedCfg := []byte(strings.Repeat("test", 10000))

			remoteCfg := &protobufs.AgentRemoteConfig{
				Config: &protobufs.AgentConfigMap{
					ConfigMap: map[string]*protobufs.AgentConfigObject{
						"": {
							Body: uncompressedCfg,
						},
					},
				},
				ConfigHash: []byte{1, 2, 3, 4},
			}

			// ---> Server
			srv.Expect(
				func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
					assert.EqualValues(t, 0, msg.SequenceNum)
					// The first status report after Start must have full AgentDescription.
					assert.True(t, proto.Equal(client.AgentDescription(), msg.AgentDescription))
					return &protobufs.ServerToAgent{
						InstanceUid:  msg.InstanceUid,
						RemoteConfig: remoteCfg,
					}
				},
			)

			// Wait to receive remote config
			eventually(t, func() bool { return clientGotRemoteConfig.Load() != nil })

			_ = client.UpdateEffectiveConfig(context.Background())

			// ---> Server
			srv.Expect(
				func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
					return &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}
				},
			)

			// Stop the client.
			var stopWg sync.WaitGroup
			stopWg.Add(1)

			go func() {
				defer stopWg.Done()

				// client.Stop() should send an AgentDisconnect message to the server.
				// because we are using Expect mode, we should stop asynchronously
				err := client.Stop(context.Background())
				assert.NoError(t, err)
			}()
			srv.Expect(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
				return &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}
			})
			stopWg.Wait()

			proxy.Stop()

			fmt.Printf("sent %d, received %d\n", proxy.ClientToServerBytes(), proxy.ServerToClientBytes())

			if withCompression {
				// With compression the entire bytes exchanged should be less than the config body.
				// This is only possible if there is any compression happening.
				assert.Less(t, proxy.ServerToClientBytes(), len(uncompressedCfg))
				assert.Less(t, proxy.ClientToServerBytes(), len(uncompressedCfg))
			} else {
				// Without compression the entire bytes exchanged should be more than the config body.
				assert.Greater(t, proxy.ServerToClientBytes(), len(uncompressedCfg))
				assert.Greater(t, proxy.ClientToServerBytes(), len(uncompressedCfg))
			}
		})
	}
}

func redirectServer(to string, status int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, to, status)
	}))
}

func errServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(302)
	}))
}

type checkRedirectMock struct {
	mock.Mock
	t      testing.TB
	viaLen int
	http   bool
}

func (c *checkRedirectMock) CheckRedirect(req *http.Request, viaReq []*http.Request, via []*http.Response) error {
	if req == nil {
		c.t.Error("nil request in CheckRedirect")
		return errors.New("nil request in CheckRedirect")
	}
	if len(viaReq) > c.viaLen {
		c.t.Error("viaReq should be shorter than viaLen")
	}
	if !c.http {
		// websocket transport
		if len(via) > c.viaLen {
			c.t.Error("via should be shorter than viaLen")
		}
	}
	if !c.http && len(via) > 0 {
		location, err := via[len(via)-1].Location()
		if err != nil {
			c.t.Error(err)
		}
		// the URL of the request should match the location header of the last response
		assert.Equal(c.t, req.URL, location, "request URL should equal the location in the response")
	}
	return c.Called(req, via).Error(0)
}

func mockRedirect(t testing.TB, viaLen int, err error) *checkRedirectMock {
	m := &checkRedirectMock{
		t:      t,
		viaLen: viaLen,
	}
	m.On("CheckRedirect", mock.Anything, mock.Anything, mock.Anything).Return(err)
	return m
}

func TestRedirectWS(t *testing.T) {
	redirectee := internal.StartMockServer(t)
	tests := []struct {
		Name         string
		Redirector   *httptest.Server
		ExpError     bool
		MockRedirect *checkRedirectMock
	}{
		{
			Name:       "redirect ws scheme",
			Redirector: redirectServer("ws://"+redirectee.Endpoint, 302),
		},
		{
			Name:       "redirect http scheme",
			Redirector: redirectServer("http://"+redirectee.Endpoint, 302),
		},
		{
			Name:       "missing location header",
			Redirector: errServer(),
			ExpError:   true,
		},
		{
			Name:         "check redirect",
			Redirector:   redirectServer("ws://"+redirectee.Endpoint, 302),
			MockRedirect: mockRedirect(t, 1, nil),
		},
		{
			Name:         "check redirect returns error",
			Redirector:   redirectServer("ws://"+redirectee.Endpoint, 302),
			MockRedirect: mockRedirect(t, 1, errors.New("hello")),
			ExpError:     true,
		},
	}

	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			var conn atomic.Value
			redirectee.SetOnWSConnect(func(c *websocket.Conn) {
				conn.Store(c)
			})

			// Start an OpAMP/WebSocket client.
			var connected int64
			var connectErr atomic.Value
			settings := types.StartSettings{
				Callbacks: types.Callbacks{
					OnConnect: func(ctx context.Context) {
						atomic.StoreInt64(&connected, 1)
					},
					OnConnectFailed: func(ctx context.Context, err error) {
						if !isBadHandshakeError(err) {
							connectErr.Store(err)
						}
					},
				},
			}
			if test.MockRedirect != nil {
				settings.Callbacks.CheckRedirect = test.MockRedirect.CheckRedirect
			}
			reURL, err := url.Parse(test.Redirector.URL)
			assert.NoError(t, err)
			reURL.Scheme = "ws"
			settings.OpAMPServerURL = reURL.String()
			client := NewWebSocket(nil)
			startClient(t, settings, client)

			// Wait for connection to be established.
			eventually(t, func() bool {
				return conn.Load() != nil || connectErr.Load() != nil || client.lastInternalErr.Load() != nil
			})
			if test.ExpError {
				if connectErr.Load() == nil && client.lastInternalErr.Load() == nil {
					t.Error("expected non-nil error")
				}
			} else {
				assert.True(t, connectErr.Load() == nil)
			}

			// Stop the client.
			err = client.Stop(context.Background())
			assert.NoError(t, err)

			if test.MockRedirect != nil {
				test.MockRedirect.AssertCalled(t, "CheckRedirect", mock.Anything, mock.Anything)
			}
		})
	}
}

func TestRedirectWSFollowChain(t *testing.T) {
	// test that redirect following is recursive
	redirectee := internal.StartMockServer(t)
	middle := redirectServer("http://"+redirectee.Endpoint, 302)
	middleURL, err := url.Parse(middle.URL)
	if err != nil {
		// unlikely
		t.Fatal(err)
	}
	redirector := redirectServer("http://"+middleURL.Host, 302)

	var conn atomic.Value
	redirectee.SetOnWSConnect(func(c *websocket.Conn) {
		conn.Store(c)
	})

	// Start an OpAMP/WebSocket client.
	var connected int64
	var connectErr atomic.Value
	mr := mockRedirect(t, 2, nil)
	settings := types.StartSettings{
		Callbacks: types.Callbacks{
			OnConnect: func(ctx context.Context) {
				atomic.StoreInt64(&connected, 1)
			},
			OnConnectFailed: func(ctx context.Context, err error) {
				if !isBadHandshakeError(err) {
					connectErr.Store(err)
				}
			},
			CheckRedirect: mr.CheckRedirect,
		},
	}
	reURL, err := url.Parse(redirector.URL)
	if err != nil {
		// unlikely
		t.Fatal(err)
	}
	reURL.Scheme = "ws"
	settings.OpAMPServerURL = reURL.String()
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	// Wait for connection to be established.
	eventually(t, func() bool {
		return conn.Load() != nil || connectErr.Load() != nil || client.lastInternalErr.Load() != nil
	})

	assert.True(t, connectErr.Load() == nil)

	// Stop the client.
	err = client.Stop(context.Background())
	assert.NoError(t, err)
}

func TestHandlesStopBeforeStart(t *testing.T) {
	client := NewWebSocket(nil)
	require.Error(t, client.Stop(context.Background()))
}

func TestPerformsClosingHandshake(t *testing.T) {
	srv := internal.StartMockServer(t)
	connected := make(chan struct{})
	closeErr := make(chan error, 1)

	srv.SetOnWSConnect(func(*websocket.Conn) {
		connected <- struct{}{}
	})
	srv.SetOnWSClosed(func(err error) {
		closeErr <- err
	})

	client := NewWebSocket(nil)
	// Stop only returns quickly if the client receives the close message the
	// Server sends back; otherwise it waits for this timeout.
	client.connShutdownTimeout = 10 * time.Second
	startClient(t, types.StartSettings{
		OpAMPServerURL: srv.GetHTTPTestServer().URL,
	}, client)

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Connection never established")
	}

	eventually(t, func() bool {
		client.connMutex.RLock()
		conn := client.conn
		client.connMutex.RUnlock()
		return conn != nil
	})

	start := time.Now()
	require.NoError(t, client.Stop(context.Background()))

	select {
	case err := <-closeErr:
		require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err), "Client sent non-normal closing code")
	case <-time.After(2 * time.Second):
		require.Fail(t, "Connection never closed")
	}
	assert.Less(t, time.Since(start), 2*time.Second, "Close connection without waiting for a close message from server")
}

func TestHandlesSlowCloseMessageFromServer(t *testing.T) {
	srv := internal.StartMockServer(t)
	connected := make(chan struct{})
	closeErr := make(chan error, 1)

	srv.SetOnWSConnect(func(*websocket.Conn) {
		connected <- struct{}{}
	})
	srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if msg.AgentDisconnect != nil {
			// The client's close message follows this message: delay reading
			// it, and so sending the close message back, beyond the client's
			// shutdown timeout.
			time.Sleep(200 * time.Millisecond)
		}
		return nil
	})
	srv.SetOnWSClosed(func(err error) {
		closeErr <- err
	})

	client := NewWebSocket(nil)
	client.connShutdownTimeout = 100 * time.Millisecond
	startClient(t, types.StartSettings{
		OpAMPServerURL: srv.GetHTTPTestServer().URL,
	}, client)

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Connection never established")
	}

	require.Eventually(t, func() bool {
		client.connMutex.RLock()
		conn := client.conn
		client.connMutex.RUnlock()
		return conn != nil
	}, 2*time.Second, 250*time.Millisecond)

	client.Stop(context.Background())

	select {
	case err := <-closeErr:
		require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err), "Client sent non-normal closing code")
	case <-time.After(1 * time.Second):
		require.Fail(t, "Connection never closed")
	}
}

func TestWSClientStopSendAgentDisconnectMessage(t *testing.T) {
	srv := internal.StartMockServer(t)
	srv.EnableExpectMode()

	client := NewWebSocket(nil)
	client.connShutdownTimeout = 100 * time.Millisecond
	startClient(t, types.StartSettings{
		OpAMPServerURL: srv.GetHTTPTestServer().URL,
	}, client)

	// Wait for connection to be established.
	srv.Expect(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
		return &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}
	})

	var stopWg sync.WaitGroup
	stopWg.Add(1)
	go func() {
		defer stopWg.Done()
		client.Stop(context.Background())
	}()

	srv.Expect(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
		assert.NotNil(t, msg.AgentDisconnect)
		return &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}
	})

	stopWg.Wait()
}

func TestHandlesNoCloseMessageFromServer(t *testing.T) {
	srv := internal.StartMockServer(t)
	connected := make(chan struct{})
	closed := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	srv.SetOnWSConnect(func(*websocket.Conn) {
		connected <- struct{}{}
	})
	srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
		if msg.AgentDisconnect != nil {
			// Never read the client's close message that follows, so never
			// send a close message back.
			<-release
		}
		return nil
	})

	client := NewWebSocket(nil)
	client.connShutdownTimeout = 100 * time.Millisecond
	startClient(t, types.StartSettings{
		OpAMPServerURL: srv.GetHTTPTestServer().URL,
	}, client)

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Connection never established")
	}

	require.Eventually(t, func() bool {
		client.connMutex.RLock()
		conn := client.conn
		client.connMutex.RUnlock()
		return conn != nil
	}, 2*time.Second, 250*time.Millisecond)

	go func() {
		client.Stop(context.Background())
		closed <- struct{}{}
	}()

	select {
	case <-closed:
	case <-time.After(1 * time.Second):
		require.Fail(t, "Connection never closed")
	}
}

func TestHandlesConnectionError(t *testing.T) {
	srv := internal.StartMockServer(t)
	var wsConn *websocket.Conn
	connected := make(chan struct{})

	srv.SetOnWSConnect(func(conn *websocket.Conn) {
		wsConn = conn
		connected <- struct{}{}
	})

	client := NewWebSocket(nil)
	startClient(t, types.StartSettings{
		OpAMPServerURL: srv.GetHTTPTestServer().URL,
	}, client)

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Connection never established")
	}

	require.Eventually(t, func() bool {
		client.connMutex.RLock()
		conn := client.conn
		client.connMutex.RUnlock()
		return conn != nil
	}, 2*time.Second, 250*time.Millisecond)

	// Write an invalid message to the connection. The client
	// will take this as an error and reconnect to the server.
	err := wsConn.Write(context.Background(), websocket.MessageBinary, []byte{99, 1, 2, 3, 4, 5})
	require.NoError(t, err)

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Connection never re-established")
	}

	require.Eventually(t, func() bool {
		client.connMutex.RLock()
		conn := client.conn
		client.connMutex.RUnlock()
		return conn != nil
	}, 2*time.Second, 250*time.Millisecond)

	err = client.Stop(context.Background())
	require.NoError(t, err)
}

func TestWSSenderReportsAvailableComponents(t *testing.T) {
	testCases := []struct {
		desc                string
		availableComponents *protobufs.AvailableComponents
	}{
		{
			desc:                "Does not report AvailableComponents",
			availableComponents: nil,
		},
		{
			desc:                "Reports AvailableComponents",
			availableComponents: generateTestAvailableComponents(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			srv := internal.StartMockServer(t)

			var firstMsg atomic.Bool
			var conn atomic.Value
			var availableComponentsMsgReceived atomic.Bool
			srv.SetOnWSConnect(func(c *websocket.Conn) {
				conn.Store(c)
				firstMsg.Store(true)
			})
			var msgCount atomic.Int64
			srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
				if firstMsg.Load() {
					msgCount.Add(1)
					firstMsg.Store(false)
					resp := &protobufs.ServerToAgent{
						InstanceUid: msg.InstanceUid,
					}

					if tc.availableComponents != nil {
						availableComponents := msg.GetAvailableComponents()
						require.NotNil(t, availableComponents)
						require.Nil(t, availableComponents.GetComponents())
						require.Equal(t, tc.availableComponents.GetHash(), availableComponents.GetHash())

						resp.Flags = uint64(protobufs.ServerToAgentFlags_ServerToAgentFlags_ReportAvailableComponents)
					} else {
						require.Nil(t, msg.GetAvailableComponents())
					}

					return resp
				}
				msgCount.Add(1)
				if tc.availableComponents != nil {
					if !availableComponentsMsgReceived.Load() {
						availableComponentsMsgReceived.Store(true)
						availableComponents := msg.GetAvailableComponents()
						require.NotNil(t, availableComponents)
						require.Equal(t, tc.availableComponents.GetHash(), availableComponents.GetHash())
						require.Equal(t, tc.availableComponents.GetComponents(), availableComponents.GetComponents())
					}
				} else {
					require.Error(t, errors.New("should not receive a second message when ReportsAvailableComponents is disabled"))
				}

				return nil
			})

			// Start an OpAMP/WebSocket client.
			settings := types.StartSettings{
				OpAMPServerURL: "ws://" + srv.Endpoint,
			}
			client := NewWebSocket(nil)

			if tc.availableComponents != nil {
				settings.Capabilities = protobufs.AgentCapabilities_AgentCapabilities_ReportsAvailableComponents
				client.SetAvailableComponents(tc.availableComponents)
			}

			startClient(t, settings, client)

			// Wait for connection to be established.
			eventually(t, func() bool { return conn.Load() != nil })

			if tc.availableComponents != nil {
				assert.Eventually(t, func() bool {
					return msgCount.Load() >= 2
				}, 5*time.Second, 10*time.Millisecond)
			} else {
				assert.Never(t, func() bool {
					return msgCount.Load() >= 2
				}, 50*time.Millisecond, 10*time.Millisecond)
			}

			// Stop the client.
			err := client.Stop(context.Background())
			assert.NoError(t, err)
		})
	}
}

func TestReconnectDoesNotSendFirstMessage(t *testing.T) {
	t.Run("reconnect with next message", func(t *testing.T) {
		srv := internal.StartMockServer(t)

		var serverConn atomic.Pointer[websocket.Conn]
		srv.SetOnWSConnect(func(conn *websocket.Conn) {
			serverConn.Store(conn)
		})

		firstMsgCh := make(chan *protobufs.AgentToServer, 1)
		reconnectMsgCh := make(chan *protobufs.AgentToServer, 1)
		var connectCount atomic.Int32

		srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
			if connectCount.Load() == 1 {
				select {
				case firstMsgCh <- proto.Clone(msg).(*protobufs.AgentToServer):
				default:
				}
			} else if msg.Health != nil {
				select {
				case reconnectMsgCh <- proto.Clone(msg).(*protobufs.AgentToServer):
				default:
				}
			}
			return nil
		})

		client := NewWebSocket(nil)
		reconnected := make(chan struct{}, 1)
		settings := types.StartSettings{
			OpAMPServerURL: "ws://" + srv.Endpoint,
			Callbacks: types.Callbacks{
				OnConnect: func(ctx context.Context) {
					if connectCount.Add(1) == 2 {
						// Queue health during reconnection, before sender.Start.
						_ = client.SetHealth(&protobufs.ComponentHealth{Healthy: true})
						select {
						case reconnected <- struct{}{}:
						default:
						}
					}
				},
			},
		}
		startClient(t, settings, client)

		// First message should have full agent state (set by PrepareFirstMessage).
		select {
		case firstMsg := <-firstMsgCh:
			assert.NotNil(t, firstMsg.AgentDescription, "first message should contain AgentDescription")
		case <-time.After(5 * time.Second):
			require.Fail(t, "Timed out waiting for first message")
		}

		// Force disconnect by sending invalid data to the client.
		wsConn := serverConn.Load()
		require.NoError(t, wsConn.Write(context.Background(), websocket.MessageBinary, []byte{99, 1, 2, 3, 4, 5}))

		// Wait for reconnect.
		select {
		case <-reconnected:
		case <-time.After(5 * time.Second):
			require.Fail(t, "Timed out waiting for reconnect")
		}

		// The reconnect message should contain only the health update,
		// not the full agent state.
		select {
		case reconnectMsg := <-reconnectMsgCh:
			assert.Nil(t, reconnectMsg.AgentDescription, "reconnect message should not contain AgentDescription")
			assert.NotNil(t, reconnectMsg.Health)
			assert.True(t, reconnectMsg.Health.Healthy)
		case <-time.After(5 * time.Second):
			require.Fail(t, "Timed out waiting for reconnect message")
		}

		err := client.Stop(context.Background())
		assert.NoError(t, err)
	})

	t.Run("reconnect with no accumulated message", func(t *testing.T) {
		srv := internal.StartMockServer(t)

		var serverConn atomic.Pointer[websocket.Conn]
		srv.SetOnWSConnect(func(conn *websocket.Conn) {
			serverConn.Store(conn)
		})

		firstMsgCh := make(chan *protobufs.AgentToServer, 1)
		reconnectMsgCh := make(chan *protobufs.AgentToServer, 1)
		var connectCount atomic.Int32

		srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
			if connectCount.Load() == 1 {
				select {
				case firstMsgCh <- proto.Clone(msg).(*protobufs.AgentToServer):
				default:
				}
			} else if msg.Health != nil {
				select {
				case reconnectMsgCh <- proto.Clone(msg).(*protobufs.AgentToServer):
				default:
				}
			}
			return nil
		})

		client := NewWebSocket(nil)
		reconnected := make(chan struct{}, 1)
		settings := types.StartSettings{
			OpAMPServerURL: "ws://" + srv.Endpoint,
			Callbacks: types.Callbacks{
				OnConnect: func(ctx context.Context) {
					if connectCount.Add(1) == 2 {
						select {
						case reconnected <- struct{}{}:
						default:
						}
					}
				},
			},
		}
		startClient(t, settings, client)

		// First message should have full agent state.
		select {
		case firstMsg := <-firstMsgCh:
			assert.NotNil(t, firstMsg.AgentDescription, "first message should contain AgentDescription")
		case <-time.After(5 * time.Second):
			require.Fail(t, "Timed out waiting for first message")
		}

		// Force disconnect by sending invalid data to the client.
		wsConn := serverConn.Load()
		require.NoError(t, wsConn.Write(context.Background(), websocket.MessageBinary, []byte{99, 1, 2, 3, 4, 5}))

		// Wait for reconnect without queuing any updates.
		select {
		case <-reconnected:
		case <-time.After(5 * time.Second):
			require.Fail(t, "Timed out waiting for reconnect")
		}

		// Now trigger a send after reconnection. This message should not
		// contain full agent state.
		require.NoError(t, client.SetHealth(&protobufs.ComponentHealth{Healthy: true}))

		select {
		case reconnectMsg := <-reconnectMsgCh:
			assert.Nil(t, reconnectMsg.AgentDescription, "message after reconnect should not contain AgentDescription")
			assert.NotNil(t, reconnectMsg.Health)
			assert.True(t, reconnectMsg.Health.Healthy)
		case <-time.After(5 * time.Second):
			require.Fail(t, "Timed out waiting for health message after reconnect")
		}

		err := client.Stop(context.Background())
		assert.NoError(t, err)
	})
}

func TestWSClientUseProxy(t *testing.T) {
	tests := []struct {
		name    string
		headers http.Header
		url     string
		err     error
	}{{
		name:    "http proxy",
		headers: nil,
		url:     "http://proxy.internal:8080",
		err:     nil,
	}, {
		name:    "https proxy",
		headers: nil,
		url:     "https://proxy.internal:8080",
		err:     nil,
	}, {
		name: "socks5 proxy",
		url:  "socks5://proxy.internal:8080",
		err:  nil,
	}, {
		name:    "no schema",
		headers: nil,
		url:     "proxy.internal:8080",
		err:     nil,
	}, {
		name: "empty url",
		url:  "",
		err:  url.InvalidHostError(""),
	}, {
		name:    "http proxy with headers",
		headers: http.Header{"test-key": []string{"test-val"}},
		url:     "http://proxy.internal:8080",
		err:     nil,
	}, {
		name:    "https proxy with headers",
		headers: http.Header{"test-key": []string{"test-val"}},
		url:     "https://proxy.internal:8080",
		err:     nil,
	}, {
		name: "invalid url",
		url:  "this is not valid",
		err:  url.InvalidHostError("this is not valid"),
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &wsClient{
				transport: &http.Transport{},
			}
			err := client.useProxy(tc.url, nil, nil)
			if tc.err != nil {
				assert.ErrorAs(t, err, &tc.err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// startConnectProxy starts an HTTP proxy that only allows CONNECT. connected
// is set when a client tunnels through it.
func startConnectProxy(t *testing.T) (proxyServer *httptest.Server, connected *atomic.Bool) {
	connected = new(atomic.Bool)
	proxyServer = httptest.NewServer(connectProxyHandler(t, connected))
	t.Cleanup(proxyServer.Close)
	return proxyServer, connected
}

// startTLSConnectProxy is startConnectProxy for an HTTPS proxy.
func startTLSConnectProxy(t *testing.T) (proxyServer *httptest.Server, connected *atomic.Bool) {
	connected = new(atomic.Bool)
	proxyServer = httptest.NewTLSServer(connectProxyHandler(t, connected))
	t.Cleanup(proxyServer.Close)
	return proxyServer, connected
}

// connectProxyHandler handles CONNECT requests, without auth.
func connectProxyHandler(t *testing.T, connected *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Logf("Request: %+v", req)
		if req.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		connected.Store(true)

		targetConn, err := net.DialTimeout("tcp", req.Host, 10*time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer targetConn.Close()

		hijacker, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		clientConn, _, err := hijacker.Hijack()
		if err != nil {
			t.Logf("Hijack error: %v", err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		clientConn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		defer clientConn.Close()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := io.Copy(targetConn, clientConn)
			assert.NoError(t, err, "proxy encountered an error copying to destination")
		}()
		go func() {
			defer wg.Done()
			_, err := io.Copy(clientConn, targetConn)
			assert.NoError(t, err, "proxy encountered an error copying to client")
		}()
		wg.Wait()
	})
}

func TestWSClientUseHTTPProxy(t *testing.T) {
	proxyServer, connected := startConnectProxy(t)
	t.Logf("Proxy server: %s", proxyServer.URL)

	var serverConnected atomic.Bool
	srv := internal.StartMockServer(t)
	t.Cleanup(srv.Close)
	srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
		serverConnected.Store(true)
		return nil
	})
	t.Logf("Server endpoint: %s", srv.Endpoint)

	settings := types.StartSettings{
		OpAMPServerURL: "http://" + srv.Endpoint,
		ProxyURL:       proxyServer.URL,
		ProxyHeaders:   http.Header{"test-key": []string{"test-val"}},
	}
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	assert.Eventually(t, func() bool {
		return connected.Load()
	}, 3*time.Second, 10*time.Millisecond, "WS client did not connect to proxy")

	assert.Eventually(t, func() bool {
		return serverConnected.Load()
	}, 3*time.Second, 10*time.Millisecond, "WS client did not connect to server")

	err := client.Stop(context.Background())
	assert.NoError(t, err)
}

// TestWSClientBackoffPolicyDuringReconnect verifies that the BackoffPolicy is
// consulted during reconnection after a dropped connection.
func TestWSClientBackoffPolicyDuringReconnect(t *testing.T) {
	policy := &mockBackoffPolicy{interval: 1 * time.Millisecond}

	srv := internal.StartMockServer(t)
	t.Cleanup(srv.Close)

	var serverConn atomic.Value
	srv.SetOnWSConnect(func(c *websocket.Conn) {
		serverConn.Store(c)
	})

	settings := types.StartSettings{
		OpAMPServerURL: "ws://" + srv.Endpoint,
		BackoffPolicy:  func() types.BackoffPolicy { return policy },
	}
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	// Wait for the initial connection.
	eventually(t, func() bool { return serverConn.Load() != nil })

	callsAfterConnect := policy.calls.Load()

	// Drop the server-side connection to trigger a client reconnect.
	serverConn.Load().(*websocket.Conn).CloseNow()

	// The client must call the policy again during its reconnection attempt.
	eventually(t, func() bool {
		return policy.calls.Load() > callsAfterConnect
	})

	err := client.Stop(context.Background())
	assert.NoError(t, err)
}

// TestWSClientBackoffPolicyFuncFreshPerConnect verifies that the
// BackoffPolicyFunc is invoked again for each connect sequence, so a reconnect
// obtains a fresh policy instance rather than reusing the already advanced one
// from the previous connect.
func TestWSClientBackoffPolicyFuncFreshPerConnect(t *testing.T) {
	var mu sync.Mutex
	var policies []*mockBackoffPolicy
	factory := func() types.BackoffPolicy {
		mu.Lock()
		defer mu.Unlock()
		p := &mockBackoffPolicy{interval: 1 * time.Millisecond}
		policies = append(policies, p)
		return p
	}

	srv := internal.StartMockServer(t)
	t.Cleanup(srv.Close)

	var serverConn atomic.Value
	srv.SetOnWSConnect(func(c *websocket.Conn) {
		serverConn.Store(c)
	})

	settings := types.StartSettings{
		OpAMPServerURL: "ws://" + srv.Endpoint,
		BackoffPolicy:  factory,
	}
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	// Wait for the initial connection: the func must have produced one policy.
	eventually(t, func() bool { return serverConn.Load() != nil })

	mu.Lock()
	firstCount := len(policies)
	mu.Unlock()
	require.GreaterOrEqual(t, firstCount, 1, "func must be invoked for the initial connect")

	// Drop the server-side connection to trigger a client reconnect.
	serverConn.Load().(*websocket.Conn).CloseNow()

	// The reconnect must invoke the func again, producing a new policy.
	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(policies) > firstCount
	})

	err := client.Stop(context.Background())
	assert.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	// Every produced policy must be a distinct instance (fresh state per connect).
	seen := make(map[*mockBackoffPolicy]struct{}, len(policies))
	for _, p := range policies {
		_, dup := seen[p]
		assert.False(t, dup, "factory returned the same policy instance more than once")
		seen[p] = struct{}{}
		// Each fresh policy must have been consulted by its own connect sequence.
		assert.GreaterOrEqual(t, p.calls.Load(), int64(1))
	}
}

// TestWSClientBackoffPolicyNegativeInterval verifies that a BackoffPolicy
// returning a negative value prevents connection; the client errors out instead
// of retrying.
func TestWSClientBackoffPolicyNegativeInterval(t *testing.T) {
	policy := &mockBackoffPolicy{interval: -1}

	srv := internal.StartMockServer(t)
	t.Cleanup(srv.Close)

	var connected atomic.Bool
	srv.SetOnWSConnect(func(c *websocket.Conn) {
		connected.Store(true)
	})

	settings := types.StartSettings{
		OpAMPServerURL: "ws://" + srv.Endpoint,
		BackoffPolicy:  func() types.BackoffPolicy { return policy },
	}
	client := NewWebSocket(nil)
	startClient(t, settings, client)

	// The negative interval must surface as an internal error and the client
	// must never connect.
	eventually(t, func() bool { return client.lastInternalErr.Load() != nil })
	assert.False(t, connected.Load())
	assert.GreaterOrEqual(t, policy.calls.Load(), int64(1))
	if errPtr := client.lastInternalErr.Load(); assert.NotNil(t, errPtr) {
		assert.EqualError(t, *errPtr, "invalid backoff policy time")
	}

	err := client.Stop(context.Background())
	assert.NoError(t, err)
}

func TestWSClientUnavailable(t *testing.T) {
	for _, tt := range []struct {
		name  string
		delay time.Duration
		stop  bool
	}{
		{name: "reconnect", delay: 200 * time.Millisecond},
		{name: "stop", delay: time.Minute, stop: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := internal.StartMockServer(t)
			t.Cleanup(srv.Close)

			var dials atomic.Int32
			var closedAt, reconnectedAt atomic.Pointer[time.Time]
			var disconnectSent atomic.Bool
			var sent atomic.Bool
			srv.SetOnConnect(func(*http.Request) {
				if dials.Add(1) == 2 {
					now := time.Now()
					reconnectedAt.Store(&now)
				}
			})
			srv.SetOnWSClosed(func(err error) {
				if websocket.CloseStatus(err) != -1 {
					now := time.Now()
					closedAt.CompareAndSwap(nil, &now)
				}
			})
			srv.SetOnMessage(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
				if msg.GetAgentDisconnect() != nil {
					disconnectSent.Store(true)
				}
				if sent.Swap(true) {
					return nil
				}
				return &protobufs.ServerToAgent{ErrorResponse: &protobufs.ServerErrorResponse{
					Type: protobufs.ServerErrorResponseType_ServerErrorResponseType_Unavailable,
					Details: &protobufs.ServerErrorResponse_RetryInfo{
						RetryInfo: &protobufs.RetryInfo{RetryAfterNanoseconds: uint64(tt.delay)},
					},
				}}
			})

			client := NewWebSocket(nil)
			stop := sync.OnceFunc(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				assert.NoError(t, client.Stop(ctx))
			})
			t.Cleanup(stop)
			policy := &mockBackoffPolicy{interval: time.Second}
			startClient(t, types.StartSettings{
				OpAMPServerURL: "ws://" + srv.Endpoint,
				BackoffPolicy:  func() types.BackoffPolicy { return policy },
			}, client)

			eventually(t, func() bool { return closedAt.Load() != nil })
			closed := closedAt.Load()
			require.NotNil(t, closed)
			assert.True(t, disconnectSent.Load())

			if tt.stop {
				eventually(t, func() bool { return policy.calls.Load() > 1 })
				stop()
				assert.EqualValues(t, 1, dials.Load())
				return
			}

			eventually(t, func() bool { return reconnectedAt.Load() != nil })
			reconnected := reconnectedAt.Load()
			require.NotNil(t, reconnected)
			assert.GreaterOrEqual(t, reconnected.Sub(*closed), tt.delay)
		})
	}
}

// isBadHandshakeError reports whether err is the error returned when the
// Server does not upgrade the connection to a WebSocket.
func isBadHandshakeError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "expected handshake response status code 101")
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWSTransportIgnoresDefaultTransport(t *testing.T) {
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })

	t.Run("not an *http.Transport", func(t *testing.T) {
		// Instrumentation libraries commonly wrap the default transport.
		http.DefaultTransport = roundTripperFunc(orig.RoundTrip)
		require.NotPanics(t, func() { newWSTransport() })
	})

	t.Run("custom dial hooks", func(t *testing.T) {
		dialTLS := func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("must not be used")
		}
		http.DefaultTransport = &http.Transport{DialTLSContext: dialTLS}
		tr := newWSTransport()
		assert.Nil(t, tr.DialTLSContext)
		assert.NotNil(t, tr.DialContext)
	})
}

func TestWSClientBoundsDialAndTLSHandshake(t *testing.T) {
	srv := internal.StartMockServer(t)

	deadlines := make(chan time.Time, 1)
	client := NewWebSocket(nil)
	settings := types.StartSettings{
		OpAMPServerURL: "ws://" + srv.Endpoint,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				deadline = time.Time{}
			}
			select {
			case deadlines <- deadline:
			default:
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	prepareClient(t, &settings, client)
	start := time.Now()
	require.NoError(t, client.Start(context.Background(), settings))
	t.Cleanup(func() { _ = client.Stop(context.Background()) })

	select {
	case deadline := <-deadlines:
		require.False(t, deadline.IsZero(), "the dial context has no deadline")
		assert.WithinRange(t, deadline, start, time.Now().Add(defaultHandshakeTimeout))
	case <-time.After(5 * time.Second):
		t.Fatal("DialContext was not called")
	}
	assert.Equal(t, defaultHandshakeTimeout, client.transport.TLSHandshakeTimeout)
}

func TestWSClientUsesEnvironmentProxyThroughConnect(t *testing.T) {
	for _, useProxy := range []bool{true, false} {
		t.Run(fmt.Sprintf("proxy selected=%v", useProxy), func(t *testing.T) {
			proxyServer, connected := startConnectProxy(t)
			proxyURL, err := url.Parse(proxyServer.URL)
			require.NoError(t, err)

			var serverConnected atomic.Bool
			srv := internal.StartMockServer(t)
			t.Cleanup(srv.Close)
			srv.SetOnMessage(func(*protobufs.AgentToServer) *protobufs.ServerToAgent {
				serverConnected.Store(true)
				return nil
			})

			client := NewWebSocket(nil)
			var proxiedURL atomic.Pointer[url.URL]
			client.proxyFromEnvironment = func(req *http.Request) (*url.URL, error) {
				proxiedURL.Store(req.URL)
				if !useProxy {
					return nil, nil // e.g. excluded by NO_PROXY
				}
				return proxyURL, nil
			}
			startClient(t, types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}, client)

			assert.Eventually(t, serverConnected.Load, 3*time.Second, 10*time.Millisecond, "WS client did not connect to server")
			assert.Equal(t, useProxy, connected.Load(), "CONNECT tunnel used")
			// The proxy is selected for the URL of the opening handshake.
			require.NotNil(t, proxiedURL.Load())
			assert.Equal(t, "http", proxiedURL.Load().Scheme)
			assert.Equal(t, srv.Endpoint, proxiedURL.Load().Host)
			require.NoError(t, client.Stop(context.Background()))
		})
	}
}

func TestWSClientHostHeaderOverride(t *testing.T) {
	tests := []struct {
		name     string
		settings func(*types.StartSettings)
		wantHost func(endpoint string) string
	}{{
		name:     "no override",
		settings: func(*types.StartSettings) {},
		wantHost: func(endpoint string) string { return endpoint },
	}, {
		name: "Header",
		settings: func(s *types.StartSettings) {
			s.Header = http.Header{"Host": []string{"opamp.example.com"}}
		},
		wantHost: func(string) string { return "opamp.example.com" },
	}, {
		name: "HeaderFunc",
		settings: func(s *types.StartSettings) {
			s.HeaderFunc = func(h http.Header) http.Header {
				h.Set("Host", "func.example.com")
				return h
			}
		},
		wantHost: func(string) string { return "func.example.com" },
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := internal.StartMockServer(t)
			t.Cleanup(srv.Close)
			hosts := make(chan string, 1)
			srv.SetOnConnect(func(r *http.Request) {
				select {
				case hosts <- r.Host:
				default:
				}
			})

			settings := types.StartSettings{OpAMPServerURL: "ws://" + srv.Endpoint}
			tt.settings(&settings)
			client := NewWebSocket(nil)
			startClient(t, settings, client)
			t.Cleanup(func() { _ = client.Stop(context.Background()) })

			select {
			case host := <-hosts:
				assert.Equal(t, tt.wantHost(srv.Endpoint), host)
			case <-time.After(5 * time.Second):
				t.Fatal("the client did not connect")
			}
		})
	}
}

func TestProxyConnectDialDeadline(t *testing.T) {
	t.Run("unresponsive proxy", func(t *testing.T) {
		// A proxy that accepts connections but never answers CONNECT.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { _ = conn.Close() })
			}
		}()

		proxyDial, err := newProxyConnectDial(&url.URL{Scheme: "http", Host: ln.Addr().String()}, (&net.Dialer{}).DialContext)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			conn, err := proxyDial(ctx, "tcp", "opamp.example.com:80")
			if conn != nil {
				_ = conn.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			assert.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("the dial did not give up at the context's deadline")
		}
	})

	t.Run("deadline cleared after CONNECT", func(t *testing.T) {
		// An echo server reached through the tunnel.
		echo, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = echo.Close() })
		go func() {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = io.Copy(conn, conn)
		}()
		proxyServer, connected := startConnectProxy(t)
		proxyURL, err := url.Parse(proxyServer.URL)
		require.NoError(t, err)

		proxyDial, err := newProxyConnectDial(proxyURL, (&net.Dialer{}).DialContext)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		conn, err := proxyDial(ctx, "tcp", echo.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		assert.True(t, connected.Load())

		// Past the dial deadline, the tunnel still works.
		time.Sleep(200 * time.Millisecond)
		_, err = conn.Write([]byte("ping"))
		require.NoError(t, err)
		got := make([]byte, 4)
		_, err = io.ReadFull(conn, got)
		require.NoError(t, err)
		assert.Equal(t, "ping", string(got))
	})
}

func TestEnvironmentProxyCredentials(t *testing.T) {
	tests := []struct {
		userinfo *url.Userinfo
		want     string // decoded credentials, "" for no Proxy-Authorization
	}{
		{nil, ""},
		{url.User("user"), ""},
		{url.UserPassword("user", "secret"), "user:secret"},
		{url.UserPassword("token", ""), "token:"},
		{url.UserPassword("", "secret"), ":secret"},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%v", tt.userinfo), func(t *testing.T) {
			// A proxy that records the CONNECT request and accepts it.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })
			headers := make(chan http.Header, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				req, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				headers <- req.Header
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
			}()

			proxyDial, err := newEnvironmentProxyDial(&url.URL{Scheme: "http", User: tt.userinfo, Host: ln.Addr().String()}, (&net.Dialer{}).DialContext, nil)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := proxyDial(ctx, "tcp", "opamp.example.com:80")
			require.NoError(t, err)
			_ = conn.Close()

			auth := (<-headers).Values("Proxy-Authorization")
			if tt.want == "" {
				assert.Empty(t, auth)
				return
			}
			require.Len(t, auth, 1)
			assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte(tt.want)), auth[0])
		})
	}
}

func TestEnvironmentHTTPSProxyUsesTLSConfig(t *testing.T) {
	// An echo server reached through the tunnel.
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	proxyServer, connected := startTLSConnectProxy(t)
	proxyURL, err := url.Parse(proxyServer.URL)
	require.NoError(t, err)
	require.Equal(t, "https", proxyURL.Scheme)

	dial := func(tlsConfig *tls.Config) (net.Conn, error) {
		proxyDial, err := newEnvironmentProxyDial(proxyURL, (&net.Dialer{}).DialContext, tlsConfig)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return proxyDial(ctx, "tcp", echo.Addr().String())
	}

	// The proxy's certificate is not trusted by default.
	_, err = dial(nil)
	require.Error(t, err)
	assert.False(t, connected.Load())

	// It is trusted through the client's TLS settings.
	certPool := x509.NewCertPool()
	certPool.AddCert(proxyServer.Certificate())
	conn, err := dial(&tls.Config{RootCAs: certPool})
	require.NoError(t, err)
	defer conn.Close()
	assert.True(t, connected.Load())
	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	got := make([]byte, 4)
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(got))
}

func TestExplicitHTTPSProxyUsesTLSConfig(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		conn, err := echo.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()
	proxyServer, connected := startTLSConnectProxy(t)

	certPool := x509.NewCertPool()
	certPool.AddCert(proxyServer.Certificate())
	client := &wsClient{transport: newWSTransport()}
	require.NoError(t, client.useProxy(proxyServer.URL, nil, &tls.Config{RootCAs: certPool}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := client.transport.DialContext(ctx, "tcp", echo.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	assert.True(t, connected.Load())
}

// When the receiver stops first, the client must still send a close message
// before closing the connection.
func TestWSClientSendsCloseMessageWhenReceiverStops(t *testing.T) {
	closeErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		// A text message stops the client's receiver.
		if err := conn.Write(r.Context(), websocket.MessageText, []byte("not OpAMP")); err != nil {
			return
		}
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				closeErr <- err
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	client := NewWebSocket(nil)
	t.Cleanup(func() { _ = client.Stop(context.Background()) })
	require.NoError(t, client.SetAgentDescription(createAgentDescr()))
	require.NoError(t, client.Start(context.Background(), types.StartSettings{
		OpAMPServerURL: "ws" + strings.TrimPrefix(srv.URL, "http"),
		InstanceUid:    genNewInstanceUid(t),
	}))

	select {
	case err := <-closeErr:
		assert.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err), "%v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was not closed")
	}
}
