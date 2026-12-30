package internal

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/signing"
)

const requiresAttestation = protobufs.AgentCapabilities_AgentCapabilities_RequiresPayloadTrustVerification

// providerFunc is a PayloadTrustProvider without TOFU support.
type providerFunc func() (signing.Verifier, error)

func (f providerFunc) Verifier() (signing.Verifier, error) { return f() }

func newTestClientCommon(t *testing.T, caps protobufs.AgentCapabilities) *ClientCommon {
	t.Helper()
	c := NewClientCommon(&sharedinternal.NopLogger{}, NewHTTPSender(&sharedinternal.NopLogger{}))
	require.NoError(t, c.SetAgentDescription(&protobufs.AgentDescription{
		IdentifyingAttributes: []*protobufs.KeyValue{{
			Key:   "service.name",
			Value: &protobufs.AnyValue{Value: &protobufs.AnyValue_StringValue{StringValue: "test"}},
		}},
	}))
	require.NoError(t, c.SetCapabilities(&caps))
	return &c
}

func startSettings(p signing.PayloadTrustProvider) types.StartSettings {
	return types.StartSettings{PayloadTrustProvider: p, InstanceUid: types.InstanceUid{1}}
}

func TestPrepareStartPayloadTrust(t *testing.T) {
	pki := newTestPKI(t)
	ctx := context.Background()

	t.Run("fixed anchor", func(t *testing.T) {
		c := newTestClientCommon(t, requiresAttestation)
		require.NoError(t, c.PrepareStart(ctx, startSettings(signing.FixedAnchor(pki.verifier(t)))))
		v, e := c.PayloadTrust()
		assert.NotNil(t, v)
		assert.Nil(t, e)
		assert.True(t, c.PayloadTrustEnabled())
	})

	t.Run("TOFU with empty store", func(t *testing.T) {
		_, enroller := newTOFUStore(t)
		c := newTestClientCommon(t, requiresAttestation)
		require.NoError(t, c.PrepareStart(ctx, startSettings(enroller.(signing.PayloadTrustProvider))))
		v, e := c.PayloadTrust()
		assert.Nil(t, v)
		assert.IsType(t, &promotingEnroller{}, e)
	})

	t.Run("disabled", func(t *testing.T) {
		c := newTestClientCommon(t, protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus)
		require.NoError(t, c.PrepareStart(ctx, startSettings(nil)))
		assert.False(t, c.PayloadTrustEnabled())
	})

	t.Run("TOFU with empty anchor file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "anchor.pem")
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		c := newTestClientCommon(t, requiresAttestation)
		err := c.PrepareStart(ctx, startSettings(signing.TOFUAnchor(signing.NewFileTOFUStore(path))))
		require.ErrorIs(t, err, ErrPayloadVerifierInit)
		require.ErrorIs(t, err, signing.ErrTOFUAnchorFileEmpty, "the cause is visible to callers")
	})

	errs := []struct {
		name     string
		caps     protobufs.AgentCapabilities
		provider signing.PayloadTrustProvider
		want     error
	}{
		{"verifier error", requiresAttestation, providerFunc(func() (signing.Verifier, error) { return nil, errors.New("boom") }), ErrPayloadVerifierInit},
		{"no anchor and no TOFU", requiresAttestation, providerFunc(func() (signing.Verifier, error) { return nil, nil }), ErrPayloadTrustProviderNoAnchor},
		{"capability without provider", requiresAttestation, nil, ErrPayloadVerifierMissing},
		{"provider without capability", protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus, signing.FixedAnchor(pki.verifier(t)), ErrPayloadVerifierWithoutCapability},
	}
	for _, tc := range errs {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClientCommon(t, tc.caps)
			require.ErrorIs(t, c.PrepareStart(ctx, startSettings(tc.provider)), tc.want)
		})
	}
}

// errorRecordingLogger records the messages logged with Errorf.
type errorRecordingLogger struct {
	sharedinternal.NopLogger
	mu            sync.Mutex
	errorMessages []string
}

func (l *errorRecordingLogger) Errorf(_ context.Context, format string, v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errorMessages = append(l.errorMessages, fmt.Sprintf(format, v...))
}

// An anchor that is not valid now may only mean the clock is wrong at boot,
// so Start succeeds and the client logs it.
func TestPrepareStartLogsTrustAnchorNotValidNow(t *testing.T) {
	ctx := context.Background()
	newProvider := func(t *testing.T, notBefore, notAfter time.Time) signing.PayloadTrustProvider {
		t.Helper()
		ca, _, err := signing.GenerateCA(signing.AlgorithmECDSAP256SHA256, signing.CertOptions{
			CommonName: "test root", NotBefore: notBefore, NotAfter: notAfter,
		})
		require.NoError(t, err)
		v, err := signing.VerifierFromPEM(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}))
		require.NoError(t, err)
		return signing.FixedAnchor(v)
	}

	t.Run("expired", func(t *testing.T) {
		logger := &errorRecordingLogger{}
		c := newTestClientCommon(t, requiresAttestation)
		c.Logger = logger
		provider := newProvider(t, time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
		require.NoError(t, c.PrepareStart(ctx, startSettings(provider)))
		require.Len(t, logger.errorMessages, 1)
		assert.Contains(t, logger.errorMessages[0], "CN=test root")
	})

	t.Run("expired, wrapped verifier", func(t *testing.T) {
		logger := &errorRecordingLogger{}
		c := newTestClientCommon(t, requiresAttestation)
		c.Logger = logger
		v, err := newProvider(t, time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)).Verifier()
		require.NoError(t, err)
		wrapped := struct{ *signing.LocalVerifier }{v.(*signing.LocalVerifier)}
		require.NoError(t, c.PrepareStart(ctx, startSettings(signing.FixedAnchor(wrapped))))
		assert.Len(t, logger.errorMessages, 1)
	})

	t.Run("expired, verifier without validity check", func(t *testing.T) {
		logger := &errorRecordingLogger{}
		c := newTestClientCommon(t, requiresAttestation)
		c.Logger = logger
		v, err := newProvider(t, time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)).Verifier()
		require.NoError(t, err)
		// Embedding the Verifier interface hides CheckTrustAnchorValidity, as in
		// a custom Verifier: Start cannot check the anchor, so it logs nothing.
		custom := struct{ signing.Verifier }{v}
		require.NoError(t, c.PrepareStart(ctx, startSettings(signing.FixedAnchor(custom))))
		assert.Empty(t, logger.errorMessages)
	})

	t.Run("valid", func(t *testing.T) {
		logger := &errorRecordingLogger{}
		c := newTestClientCommon(t, requiresAttestation)
		c.Logger = logger
		provider := newProvider(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		require.NoError(t, c.PrepareStart(ctx, startSettings(provider)))
		assert.Empty(t, logger.errorMessages)
	})
}

func TestSetCapabilitiesValidatesPayloadTrustWhenStarted(t *testing.T) {
	pki := newTestPKI(t)
	c := newTestClientCommon(t, requiresAttestation)
	require.NoError(t, c.PrepareStart(context.Background(), startSettings(signing.FixedAnchor(pki.verifier(t)))))
	c.isStarted = true

	caps := protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus
	require.ErrorIs(t, c.SetCapabilities(&caps), ErrPayloadVerifierWithoutCapability)
	caps = requiresAttestation
	require.NoError(t, c.SetCapabilities(&caps))
}

func TestPromotingEnroller(t *testing.T) {
	pki := newTestPKI(t)

	t.Run("success promotes the verifier", func(t *testing.T) {
		_, enroller := newTOFUStore(t)
		c := newTestClientCommon(t, requiresAttestation)
		c.PayloadTOFUEnroller = &promotingEnroller{inner: enroller, common: c}

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						_, _ = c.PayloadTrust()
						_ = c.PayloadTrustEnabled()
					}
				}
			}()
		}
		v, err := c.PayloadTOFUEnroller.Enroll(pki.caPEM)
		close(stop)
		wg.Wait()

		require.NoError(t, err)
		gotV, gotE := c.PayloadTrust()
		assert.Same(t, v, gotV)
		assert.Nil(t, gotE)
	})

	t.Run("failure leaves state untouched", func(t *testing.T) {
		boom := errors.New("boom")
		c := newTestClientCommon(t, requiresAttestation)
		pe := &promotingEnroller{inner: enrollerFunc(func([]byte) (signing.Verifier, error) { return nil, boom }), common: c}
		c.PayloadTOFUEnroller = pe

		_, err := pe.Enroll(pki.caPEM)
		require.ErrorIs(t, err, boom)
		v, e := c.PayloadTrust()
		assert.Nil(t, v)
		assert.Same(t, pe, e)
	})
}

func TestTOFUCapabilityManagedByClient(t *testing.T) {
	pki := newTestPKI(t)
	ctx := context.Background()
	hasTOFU := func(c *ClientCommon) bool { return c.ClientSyncedState.Capabilities()&tofuCapability != 0 }

	t.Run("pending enrollment adds it", func(t *testing.T) {
		_, enroller := newTOFUStore(t)
		c := newTestClientCommon(t, requiresAttestation)
		require.NoError(t, c.PrepareStart(ctx, startSettings(enroller.(signing.PayloadTrustProvider))))
		assert.True(t, hasTOFU(c))
	})

	t.Run("stored anchor removes it", func(t *testing.T) {
		store, enroller := newTOFUStore(t)
		require.NoError(t, store.Save(pki.caPEM))
		c := newTestClientCommon(t, requiresAttestation|tofuCapability)
		require.NoError(t, c.PrepareStart(ctx, startSettings(enroller.(signing.PayloadTrustProvider))))
		assert.False(t, hasTOFU(c))
	})

	t.Run("fixed anchor removes it", func(t *testing.T) {
		c := newTestClientCommon(t, requiresAttestation|tofuCapability)
		require.NoError(t, c.PrepareStart(ctx, startSettings(signing.FixedAnchor(pki.verifier(t)))))
		assert.False(t, hasTOFU(c))
	})

	t.Run("enrollment removes it", func(t *testing.T) {
		_, enroller := newTOFUStore(t)
		c := newTestClientCommon(t, requiresAttestation)
		require.NoError(t, c.PrepareStart(ctx, startSettings(enroller.(signing.PayloadTrustProvider))))
		_, e := c.PayloadTrust()
		_, err := e.Enroll(pki.caPEM)
		require.NoError(t, err)

		assert.False(t, hasTOFU(c))
		var sent uint64
		c.sender.NextMessage().Update(func(msg *protobufs.AgentToServer) { sent = msg.Capabilities })
		assert.Zero(t, sent&uint64(tofuCapability), "next message must not request an anchor")

		caps := requiresAttestation | tofuCapability
		require.NoError(t, c.SetCapabilities(&caps))
		assert.False(t, hasTOFU(c))
	})
}
