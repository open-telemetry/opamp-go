package signing

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewLocalVerifierNilRoots(t *testing.T) {
	_, err := NewLocalVerifier(nil)
	assert.ErrorIs(t, err, ErrNilRoots)
}

func TestCheckTrustAnchorValidity(t *testing.T) {
	now := time.Now()
	newCA := func(t *testing.T, cn string, notBefore, notAfter time.Time) []byte {
		t.Helper()
		ca, _, err := GenerateCA(AlgorithmECDSAP256SHA256, CertOptions{CommonName: cn, NotBefore: notBefore, NotAfter: notAfter})
		require.NoError(t, err)
		return pemCert(ca)
	}
	expired := newCA(t, "expired root", now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	notYetValid := newCA(t, "future root", now.Add(24*time.Hour), now.Add(48*time.Hour))
	current := newCA(t, "current root", now.Add(-time.Hour), now.Add(time.Hour))

	for _, tc := range []struct {
		name        string
		anchorPEM   []byte
		wantInError []string
	}{
		{"expired", expired, []string{"CN=expired root"}},
		{"not yet valid", notYetValid, []string{"CN=future root"}},
		{"none valid in a bundle", append(append([]byte{}, expired...), notYetValid...), []string{"CN=expired root", "CN=future root"}},
		{"one valid in a bundle", append(append([]byte{}, expired...), current...), nil},
		{"valid", current, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := VerifierFromPEM(tc.anchorPEM)
			require.NoError(t, err)
			err = v.CheckTrustAnchorValidity(now)
			if tc.wantInError == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, ErrNoValidTrustAnchor)
			for _, want := range tc.wantInError {
				assert.ErrorContains(t, err, want)
			}
		})
	}

	t.Run("TOFU anchor", func(t *testing.T) {
		v, _, err := TOFUAnchorFromPEM(expired)
		require.NoError(t, err)
		assert.ErrorIs(t, v.CheckTrustAnchorValidity(now), ErrNoValidTrustAnchor)
	})

	t.Run("pool without known certificates", func(t *testing.T) {
		root, _ := newTestCA(t, AlgorithmECDSAP256SHA256)
		v, err := NewLocalVerifier(rootPool(root))
		require.NoError(t, err)
		assert.NoError(t, v.CheckTrustAnchorValidity(now.Add(10*365*24*time.Hour)))
	})
}

func TestLocalVerifier(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	leaf, key := newTestLeaf(t, AlgorithmECDSAP256SHA256, root, rootKey)
	v, err := NewLocalVerifier(rootPool(root))
	require.NoError(t, err)

	payload := []byte("payload")
	sig, err := signWithKey(key, AlgorithmECDSAP256SHA256, payload)
	require.NoError(t, err)

	vc, err := v.ValidateChain(t.Context(), ders(leaf), time.Now(), testHost)
	require.NoError(t, err)
	require.NoError(t, v.Verify(t.Context(), payload, sig, vc))

	assert.ErrorIs(t, v.Verify(t.Context(), []byte("other"), sig, vc), ErrSignatureMismatch)
	assert.Error(t, v.Verify(t.Context(), payload, sig, nil))
	assert.Error(t, v.Verify(t.Context(), payload, nil, vc))

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = v.ValidateChain(cancelled, ders(leaf), time.Now(), testHost)
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorIs(t, v.Verify(cancelled, payload, sig, vc), context.Canceled)
}

// A chain validated while still valid must be rejected once it has expired.
func TestLocalVerifierRejectsChainExpiredSinceValidation(t *testing.T) {
	past := time.Now().Add(-48 * time.Hour)
	root, rootKey, err := GenerateCA(AlgorithmECDSAP256SHA256, CertOptions{
		NotBefore: past.Add(-time.Hour),
		NotAfter:  time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	leaf, key, err := GenerateLeaf(AlgorithmECDSAP256SHA256, root, rootKey, CertOptions{
		DNSNames:  []string{testHost},
		NotBefore: past.Add(-time.Hour),
		NotAfter:  past.Add(time.Hour),
	})
	require.NoError(t, err)

	v, err := NewLocalVerifier(rootPool(root))
	require.NoError(t, err)
	vc, err := v.ValidateChain(t.Context(), ders(leaf), past, testHost)
	require.NoError(t, err)

	sig, err := signWithKey(key, AlgorithmECDSAP256SHA256, []byte("p"))
	require.NoError(t, err)
	assert.ErrorIs(t, v.Verify(t.Context(), []byte("p"), sig, vc), ErrChainValidation)
}

// BenchmarkVerify measures what an Agent spends on each signed message:
// Verify re-runs path validation (ValidAt) before checking the signature.
// The chain is a root, two intermediates and a leaf.
func BenchmarkVerify(b *testing.B) {
	for _, alg := range []Algorithm{AlgorithmECDSAP256SHA256, AlgorithmRSAPKCS1v15SHA256} {
		root, rootKey := newTestCA(b, alg)
		parent, parentKey := root, rootKey
		var chain [][]byte
		for _, name := range []string{"intermediate 1", "intermediate 2"} {
			key, err := newKey(alg)
			require.NoError(b, err)
			parent = issueCert(b, &x509.Certificate{
				Subject:               pkix.Name{CommonName: name},
				IsCA:                  true,
				BasicConstraintsValid: true,
				KeyUsage:              x509.KeyUsageCertSign,
			}, parent, key.Public(), parentKey)
			parentKey = key
			chain = append(chain, parent.Raw)
		}
		leaf, leafKey := newTestLeaf(b, alg, parent, parentKey)
		chain = append(chain, leaf.Raw)

		v, err := NewLocalVerifier(rootPool(root))
		require.NoError(b, err)
		vc, err := v.ValidateChain(b.Context(), chain, time.Now(), testHost)
		require.NoError(b, err)
		payload := make([]byte, 1024)
		sig, err := signWithKey(leafKey, alg, payload)
		require.NoError(b, err)

		b.Run(alg.String()+"/ValidAt", func(b *testing.B) {
			for b.Loop() {
				if err := vc.ValidAt(time.Now()); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(alg.String()+"/Verify", func(b *testing.B) {
			for b.Loop() {
				if err := v.Verify(b.Context(), payload, sig, vc); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
