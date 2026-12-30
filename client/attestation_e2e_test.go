package client

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal/testhelpers"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server"
	servertypes "github.com/open-telemetry/opamp-go/server/types"
	"github.com/open-telemetry/opamp-go/signing"
)

// requireNeverReceived asserts the client does not accept name within d.
func requireNeverReceived(t *testing.T, c *e2eClient, name string, d time.Duration) {
	t.Helper()
	require.Never(t, func() bool { return c.received(name) }, d, 20*time.Millisecond,
		"client accepted RemoteConfig %q", name)
}

// requireBackoff asserts the server sees repeated attempts that are neither
// absent nor a tight loop over window.
func requireBackoff(t *testing.T, count func() int32, window time.Duration, maxAttempts int32) {
	t.Helper()
	start := count()
	time.Sleep(window)
	got := count() - start
	assert.GreaterOrEqual(t, got, int32(1), "client stopped retrying")
	assert.Less(t, got, maxAttempts, "client retried in a tight loop")
}

func TestAttestationE2EFixedAnchor(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			pki := newE2EPKI(t)
			srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{signer: pki.signer})
			c := startE2EClient(t, tr, srv.addr, pki.fixedAnchor(t), attestedCaps)

			c.requireReceived(t, "server")
			assert.True(t, srv.sawRequires.Load())
			assert.Zero(t, c.logger.attestationFailures.Load())
		})
	}
}

func TestAttestationE2ETOFU(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			pki := newE2EPKI(t)
			srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{signer: pki.signer})
			path := filepath.Join(t.TempDir(), "anchor.pem")

			c := startE2EClient(t, tr, srv.addr, signing.TOFUAnchor(signing.NewFileTOFUStore(path)), attestedCaps)
			c.requireReceived(t, "server")
			stored, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, pki.caPEM, stored)
			c.stop()

			// A restarted client loads the stored anchor instead of enrolling.
			store := &countingStore{TOFUStore: signing.NewFileTOFUStore(path)}
			c2 := startE2EClient(t, tr, srv.addr, signing.TOFUAnchor(store), attestedCaps)
			c2.requireReceived(t, "server")
			assert.Zero(t, store.saves.Load())
		})
	}
}

// After enrollment, reconnecting to the same server reuses the enrolled
// verifier rather than enrolling again.
func TestAttestationE2ETOFUReconnectDoesNotReenroll(t *testing.T) {
	pki := newE2EPKI(t)
	srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{
		signer: pki.signer,
		onMessage: func(n int32, _ *protobufs.AgentToServer) *protobufs.ServerToAgent {
			return &protobufs.ServerToAgent{RemoteConfig: remoteConfig(fmt.Sprintf("msg%d", n))}
		},
	})
	store := &countingStore{TOFUStore: signing.NewFileTOFUStore(filepath.Join(t.TempDir(), "anchor.pem"))}
	c := startE2EClient(t, transports[0], srv.addr, signing.TOFUAnchor(store), attestedCaps)
	c.requireReceived(t, "msg1")

	srv.disconnect()
	require.Eventually(t, func() bool { return srv.connects.Load() >= 2 }, e2eTimeout, 10*time.Millisecond)
	// The first message on the new connection carries the chain again.
	require.Eventually(t, func() bool { return c.configCount() >= 2 }, e2eTimeout, 10*time.Millisecond)
	assert.Equal(t, int32(1), store.saves.Load(), "reconnect must not re-enroll")
}

// A reconnect to a server under a different CA must not be trusted.
func TestAttestationE2ETOFUPinnedAcrossReconnect(t *testing.T) {
	addr := testhelpers.GetAvailableLocalAddress()
	first := newE2EPKI(t)
	srvA := startE2EServer(t, addr, e2eServerOpts{signer: first.signer, name: "first"})
	path := filepath.Join(t.TempDir(), "anchor.pem")
	c := startE2EClient(t, transports[0], addr, signing.TOFUAnchor(signing.NewFileTOFUStore(path)), attestedCaps)
	c.requireReceived(t, "first")

	srvA.stop()
	impostor := newE2EPKI(t)
	srvB := startE2EServer(t, addr, e2eServerOpts{signer: impostor.signer, name: "impostor"})

	require.Eventually(t, func() bool { return srvB.messages.Load() >= 1 }, e2eTimeout, 10*time.Millisecond)
	requireNeverReceived(t, c, "impostor", time.Second)
	assert.Positive(t, c.logger.attestationFailures.Load())

	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, first.caPEM, stored, "the pinned anchor must not be replaced")
}

// The client advertises AcceptsPayloadTrustAnchorTOFU only while enrolling,
// so after enrollment a server whose signer cannot provide an anchor still
// serves it.
func TestAttestationE2ETOFUCapabilityOnlyWhileEnrolling(t *testing.T) {
	const tofuBit = uint64(protobufs.AgentCapabilities_AgentCapabilities_AcceptsPayloadTrustAnchorTOFU)
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			addr := testhelpers.GetAvailableLocalAddress()
			pki := newE2EPKI(t)
			srvA := startE2EServer(t, addr, e2eServerOpts{signer: pki.signer, name: "first"})
			store := signing.NewFileTOFUStore(filepath.Join(t.TempDir(), "anchor.pem"))
			c := startE2EClient(t, tr, addr, signing.TOFUAnchor(store), attestedCaps)
			c.requireReceived(t, "first")
			srvA.stop()

			var sawTOFU atomic.Bool
			startE2EServer(t, addr, e2eServerOpts{
				signer: signOnly{pki.signer},
				onMessage: func(_ int32, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
					if msg.Capabilities&tofuBit != 0 {
						sawTOFU.Store(true)
					}
					return &protobufs.ServerToAgent{RemoteConfig: remoteConfig("second")}
				},
			})
			c.requireReceived(t, "second")
			assert.False(t, sawTOFU.Load())
		})
	}
}

func TestAttestationE2EWrongAnchor(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			server := newE2EPKI(t)
			other := newE2EPKI(t)
			srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{signer: server.signer})
			c := startE2EClient(t, tr, srv.addr, other.fixedAnchor(t), attestedCaps)

			require.Eventually(t, func() bool { return c.logger.attestationFailures.Load() >= 1 }, e2eTimeout, 10*time.Millisecond)
			requireBackoff(t, srv.messages.Load, 2*time.Second, 20)
			assert.False(t, c.received("server"))
		})
	}
}

func TestAttestationE2EHostnameMismatch(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			pki := newE2EPKI(t, "other.example")
			srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{signer: pki.signer})
			c := startE2EClient(t, tr, srv.addr, pki.fixedAnchor(t), attestedCaps)

			require.Eventually(t, func() bool { return c.logger.attestationFailures.Load() >= 1 }, e2eTimeout, 10*time.Millisecond)
			assert.False(t, c.received("server"))
		})
	}
}

// After a redirect, the leaf's SANs are matched against the redirect target,
// the host the Agent actually connected to, on both transports.
func TestAttestationE2ERedirectMatchesRedirectTarget(t *testing.T) {
	tests := []struct {
		name     string
		leaf     signing.CertOptions
		accepted bool
	}{
		{
			name:     "leaf covers the redirect target",
			leaf:     signing.CertOptions{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}},
			accepted: true,
		},
		{
			name:     "leaf covers only the original host",
			leaf:     signing.CertOptions{DNSNames: []string{"localhost"}},
			accepted: false,
		},
	}
	for _, tr := range transports {
		for _, tt := range tests {
			t.Run(tr.name+"/"+tt.name, func(t *testing.T) {
				pki := newE2EPKI(t)
				leaf, key, err := signing.GenerateLeaf(signing.AlgorithmECDSAP256SHA256, pki.ca, pki.caKey, tt.leaf)
				require.NoError(t, err)
				signer, err := signing.NewLocalSigner(key, []*x509.Certificate{leaf})
				require.NoError(t, err)
				srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{signer: signer})

				// The client connects to localhost and is redirected to 127.0.0.1.
				redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "http://"+srv.addr+"/v1/opamp", http.StatusTemporaryRedirect)
				}))
				t.Cleanup(redirector.Close)
				c := startE2EClient(t, tr, strings.TrimPrefix(redirector.URL, "http://"), pki.fixedAnchor(t), attestedCaps)

				if tt.accepted {
					c.requireReceived(t, "server")
					assert.Zero(t, c.logger.attestationFailures.Load())
					return
				}
				require.Eventually(t, func() bool { return c.logger.attestationFailures.Load() >= 1 }, e2eTimeout, 10*time.Millisecond)
				assert.False(t, c.received("server"))
			})
		}
	}
}

// A leaf rotation mid-connection re-delivers the chain without reconnecting.
func TestAttestationE2ERotationWithoutReconnect(t *testing.T) {
	pki := newE2EPKI(t)
	signer := &rotatingSigner{a: pki.signer, b: pki.newSigner(t)}
	srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{signer: signer, name: "before"})
	c := startE2EClient(t, transports[0], srv.addr, pki.fixedAnchor(t), attestedCaps)
	c.requireReceived(t, "before")

	signer.useB.Store(true)
	srv.send(t, &protobufs.ServerToAgent{RemoteConfig: remoteConfig("after")})
	c.requireReceived(t, "after")
	assert.Equal(t, int32(1), srv.connects.Load(), "rotation must not force a reconnect")
	assert.Zero(t, c.logger.attestationFailures.Load())
}

// A server whose signer fails drops the connection; the client backs off
// instead of reconnecting in a tight loop.
func TestAttestationE2ESignerFailureBacksOff(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			pki := newE2EPKI(t)
			srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{signer: failingSigner{}})
			c := startE2EClient(t, tr, srv.addr, pki.fixedAnchor(t), attestedCaps)

			// Over HTTP each poll is a connection, answered with 503, which
			// the client retries with its BackoffPolicy rather than its
			// 50ms polling interval.
			require.Eventually(t, func() bool { return srv.connects.Load() >= 2 }, e2eTimeout, 10*time.Millisecond)
			requireBackoff(t, srv.connects.Load, 2*time.Second, 20)
			assert.False(t, c.received("server"))
			if tr.name != "ws" {
				return
			}
			srv.mu.Lock()
			defer srv.mu.Unlock()
			require.NotEmpty(t, srv.sendErrs)
			assert.ErrorContains(t, srv.sendErrs[0], "signing backend unavailable")
		})
	}
}

// Over HTTP, no-op polls are answered with unsigned heartbeats, which the
// client accepts before a later signed message.
func TestAttestationE2EHTTPHeartbeatExemption(t *testing.T) {
	pki := newE2EPKI(t)
	srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{
		signer: pki.signer,
		onMessage: func(n int32, _ *protobufs.AgentToServer) *protobufs.ServerToAgent {
			if n <= 3 {
				return nil
			}
			return &protobufs.ServerToAgent{RemoteConfig: remoteConfig("late")}
		},
	})
	c := startE2EClient(t, transports[1], srv.addr, pki.fixedAnchor(t), attestedCaps)

	c.requireReceived(t, "late")
	assert.GreaterOrEqual(t, srv.messages.Load(), int32(4))
	assert.Zero(t, c.logger.attestationFailures.Load())
}

// A server with a signer still serves Agents that do not require attestation.
func TestAttestationE2EAgentWithoutAttestation(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			pki := newE2EPKI(t)
			srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{signer: pki.signer})
			caps := protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus |
				protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig
			c := startE2EClient(t, tr, srv.addr, nil, caps)

			c.requireReceived(t, "server")
			assert.False(t, srv.sawRequires.Load())
			for _, msg := range c.receivedMessages() {
				assert.False(t, msg.payloadTrustVerified, "message %+v reported as verified without attestation", msg)
			}
		})
	}
}

// OnMessage reports a signed message as verified and an unsigned heartbeat
// as not verified, so an Agent can tell a trusted Server from any Server.
// With TOFU, the signed message also delivers the anchor, and it is reported
// as verified too.
func TestAttestationE2EPayloadTrustVerified(t *testing.T) {
	for _, tr := range transports {
		for _, anchor := range []struct {
			name string
			tofu bool
		}{{"fixed anchor", false}, {"TOFU", true}} {
			t.Run(tr.name+" "+anchor.name, func(t *testing.T) {
				pki := newE2EPKI(t)
				srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{
					signer: pki.signer,
					// Over HTTP, the nil responses after the first go out as
					// unsigned heartbeats.
					onMessage: func(n int32, _ *protobufs.AgentToServer) *protobufs.ServerToAgent {
						if n == 1 {
							return &protobufs.ServerToAgent{RemoteConfig: remoteConfig("signed")}
						}
						return nil
					},
				})
				var provider signing.PayloadTrustProvider
				anchorPath := filepath.Join(t.TempDir(), "anchor.pem")
				if anchor.tofu {
					provider = signing.TOFUAnchor(signing.NewFileTOFUStore(anchorPath))
				} else {
					provider = pki.fixedAnchor(t)
				}
				c := startE2EClient(t, tr, srv.addr, provider, attestedCaps)
				c.requireReceived(t, "signed")
				if anchor.tofu {
					// The only signed message delivered the anchor that is now stored.
					stored, err := os.ReadFile(anchorPath)
					require.NoError(t, err)
					assert.Equal(t, pki.caPEM, stored)
				}
				if tr.name == "ws" {
					// A push with only instance_uid goes out as an unsigned heartbeat.
					srv.send(t, &protobufs.ServerToAgent{})
				}

				require.Eventually(t, func() bool {
					for _, msg := range c.receivedMessages() {
						if msg.configName == "" && !msg.payloadTrustVerified {
							return true
						}
					}
					return false
				}, e2eTimeout, 10*time.Millisecond, "client did not deliver an unverified heartbeat")
				for _, msg := range c.receivedMessages() {
					if msg.configName == "signed" {
						assert.True(t, msg.payloadTrustVerified, "signed message not reported as verified")
					}
					if msg.configName == "" {
						assert.False(t, msg.payloadTrustVerified, "heartbeat reported as verified")
					}
				}
				assert.Zero(t, c.logger.attestationFailures.Load())
			})
		}
	}
}

func TestAttestationE2ESendBeforeNegotiation(t *testing.T) {
	pki := newE2EPKI(t)
	sendErr := make(chan error, 1)
	srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{
		signer: pki.signer,
		onConnected: func(ctx context.Context, conn servertypes.Connection) {
			select {
			case sendErr <- conn.Send(ctx, &protobufs.ServerToAgent{RemoteConfig: remoteConfig("early")}):
			default:
			}
		},
	})
	c := startE2EClient(t, transports[0], srv.addr, pki.fixedAnchor(t), attestedCaps)

	select {
	case err := <-sendErr:
		assert.ErrorIs(t, err, server.ErrSendBeforeNegotiated)
	case <-time.After(e2eTimeout):
		t.Fatal("OnConnected was not called")
	}
	c.requireReceived(t, "server")
	assert.False(t, c.received("early"))
}

// seqPolicy returns its intervals in order, then -1 (exhausted).
type seqPolicy struct {
	intervals []time.Duration
	i         int
}

func (p *seqPolicy) NextBackOff() time.Duration {
	if p.i >= len(p.intervals) {
		return -1
	}
	d := p.intervals[p.i]
	p.i++
	return d
}

// When a finite policy runs out right after an attestation failure, the
// delay it already scheduled is still honored before reconnecting.
func TestAttestationE2EExhaustedPolicyHonorsScheduledDelay(t *testing.T) {
	const delay = 300 * time.Millisecond
	server := newE2EPKI(t)
	other := newE2EPKI(t)

	var mu sync.Mutex
	var connects []time.Time
	srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{
		signer: server.signer,
		onConnected: func(context.Context, servertypes.Connection) {
			mu.Lock()
			connects = append(connects, time.Now())
			mu.Unlock()
		},
	})

	c := NewWebSocket(nil)
	caps := attestedCaps
	require.NoError(t, c.SetCapabilities(&caps))
	require.NoError(t, c.SetAgentDescription(createAgentDescr()))
	require.NoError(t, c.Start(context.Background(), types.StartSettings{
		OpAMPServerURL:       "ws://" + strings.Replace(srv.addr, "127.0.0.1", "localhost", 1) + "/v1/opamp",
		InstanceUid:          genNewInstanceUid(t),
		PayloadTrustProvider: other.fixedAnchor(t), // wrong anchor: every connection fails attestation
		BackoffPolicy:        func() types.BackoffPolicy { return &seqPolicy{intervals: []time.Duration{delay}} },
	}))
	t.Cleanup(func() { _ = c.Stop(context.Background()) })

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(connects) >= 2
	}, e2eTimeout, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.GreaterOrEqual(t, connects[1].Sub(connects[0]), delay)
}

// UNAVAILABLE responses without RetryInfo keep the backoff growing even
// though each of them is signed and accepted.
func TestAttestationE2EUnavailableBacksOff(t *testing.T) {
	const initialInterval = 50 * time.Millisecond
	pki := newE2EPKI(t)

	var mu sync.Mutex
	var connects []time.Time
	srv := startE2EServer(t, testhelpers.GetAvailableLocalAddress(), e2eServerOpts{
		signer: pki.signer,
		onMessage: func(int32, *protobufs.AgentToServer) *protobufs.ServerToAgent {
			return &protobufs.ServerToAgent{ErrorResponse: &protobufs.ServerErrorResponse{
				Type: protobufs.ServerErrorResponseType_ServerErrorResponseType_Unavailable,
			}}
		},
		onConnected: func(context.Context, servertypes.Connection) {
			mu.Lock()
			connects = append(connects, time.Now())
			mu.Unlock()
		},
	})

	c := NewWebSocket(nil)
	caps := attestedCaps
	require.NoError(t, c.SetCapabilities(&caps))
	require.NoError(t, c.SetAgentDescription(createAgentDescr()))
	require.NoError(t, c.Start(context.Background(), types.StartSettings{
		OpAMPServerURL:       "ws://" + strings.Replace(srv.addr, "127.0.0.1", "localhost", 1) + "/v1/opamp",
		InstanceUid:          genNewInstanceUid(t),
		PayloadTrustProvider: pki.fixedAnchor(t),
		BackoffPolicy: func() types.BackoffPolicy {
			return backoff.NewExponentialBackOff(
				backoff.WithInitialInterval(initialInterval),
				backoff.WithRandomizationFactor(0),
				backoff.WithMultiplier(4),
			)
		},
	}))
	t.Cleanup(func() { _ = c.Stop(context.Background()) })

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(connects) >= 3
	}, e2eTimeout, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.GreaterOrEqual(t, connects[1].Sub(connects[0]), initialInterval)
	// Consecutive UNAVAILABLE responses increase the delay.
	assert.GreaterOrEqual(t, connects[2].Sub(connects[1]), 4*initialInterval)
}
