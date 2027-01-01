package data

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

type testConnection struct{ conn net.Conn }

func (c testConnection) Connection() net.Conn { return c.conn }

func (testConnection) Send(context.Context, *protobufs.ServerToAgent) error { return nil }

func (testConnection) Disconnect() error { return nil }

func testCertificate(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsConnection returns the server side of a TLS connection on which the
// client presented cert.
func tlsConnection(t *testing.T, cert tls.Certificate) net.Conn {
	t.Helper()
	serverSide, clientSide := net.Pipe()
	t.Cleanup(func() {
		serverSide.Close()
		clientSide.Close()
	})
	server := tls.Server(serverSide, &tls.Config{
		Certificates:           []tls.Certificate{testCertificate(t, "server")},
		ClientAuth:             tls.RequireAnyClientCert,
		SessionTicketsDisabled: true,
	})
	client := tls.Client(clientSide, &tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{cert}})
	done := make(chan error, 1)
	go func() { done <- client.Handshake() }()
	require.NoError(t, server.Handshake())
	require.NoError(t, <-done)
	return server
}

func TestHTTPAgentShowsRotatedClientCertificate(t *testing.T) {
	agents := &Agents{agentsById: map[InstanceId]*Agent{}, connections: map[types.Connection]map[InstanceId]bool{}}
	id := InstanceId([]byte("rotated-cert-001"))
	fingerprint := func(cert tls.Certificate) string { return fmt.Sprintf("%X", sha256.Sum256(cert.Certificate[0])) }
	first, second := testCertificate(t, "first"), testCertificate(t, "second")

	agent := agents.FindOrCreateHTTPAgent(id, testConnection{tlsConnection(t, first)})
	agent.UpdateStatus(&protobufs.AgentToServer{InstanceUid: id[:], SequenceNum: 1, Health: &protobufs.ComponentHealth{Healthy: true}}, &protobufs.ServerToAgent{})
	assert.Equal(t, fingerprint(first), agents.GetAgentReadonlyClone(id).ClientCertSha256Fingerprint)

	require.Same(t, agent, agents.FindOrCreateHTTPAgent(id, testConnection{tlsConnection(t, second)}))
	clone := agents.GetAgentReadonlyClone(id)
	assert.Equal(t, fingerprint(second), clone.ClientCertSha256Fingerprint)
	assert.Equal(t, "second", clone.ClientCert.Subject.CommonName)
	assert.Equal(t, "Up", clone.HealthStatus(), "keep the status")

	plain, _ := net.Pipe()
	t.Cleanup(func() { plain.Close() })
	agents.FindOrCreateHTTPAgent(id, testConnection{plain})
	clone = agents.GetAgentReadonlyClone(id)
	assert.Nil(t, clone.ClientCert)
	assert.Empty(t, clone.ClientCertSha256Fingerprint)
}
