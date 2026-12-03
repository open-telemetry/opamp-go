//go:build go1.27

package signing

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ML-DSA signatures use the OpAMP context string; a signature made without
// it (or with another one) must not verify.
func TestMLDSAContextString(t *testing.T) {
	ca, caKey := newTestCA(t, AlgorithmMLDSA87)
	leaf, key := newTestLeaf(t, AlgorithmMLDSA87, ca, caKey)
	payload := []byte("server-to-agent bytes")

	sig, err := signWithKey(key, AlgorithmMLDSA87, payload)
	require.NoError(t, err)
	pub := leaf.PublicKey.(*mldsa.PublicKey)
	require.NoError(t, mldsa.Verify(pub, payload, sig, &mldsa.Options{Context: "opamp-message-attestation-v1"}))

	for name, opts := range map[string]*mldsa.Options{
		"empty context": {},
		"other context": {Context: "another-protocol"},
	} {
		t.Run(name, func(t *testing.T) {
			other, err := key.Sign(rand.Reader, payload, opts)
			require.NoError(t, err)
			assert.ErrorIs(t, verifyWithCert(leaf, payload, other), ErrSignatureMismatch)
		})
	}
}

// Only the ML-DSA-87 parameter set is defined by the specification.
func TestMLDSAOtherParameterSetsUnsupported(t *testing.T) {
	for _, params := range []mldsa.Parameters{mldsa.MLDSA44(), mldsa.MLDSA65()} {
		t.Run(params.String(), func(t *testing.T) {
			key, err := mldsa.GenerateKey(params)
			require.NoError(t, err)
			alg, err := algorithmFromCert(&x509.Certificate{PublicKey: key.Public()})
			assert.ErrorIs(t, err, ErrUnsupportedAlgorithm)
			assert.Equal(t, AlgorithmUnspecified, alg)
		})
	}
}

// LocalSigner and LocalVerifier work end to end with ML-DSA-87, including
// chains that mix ML-DSA-87 and ECDSA P-384.
func TestMLDSALocalSignerVerifier(t *testing.T) {
	cases := []struct{ ca, leaf Algorithm }{
		{AlgorithmMLDSA87, AlgorithmMLDSA87},
		{AlgorithmMLDSA87, AlgorithmECDSAP384SHA384},
		{AlgorithmECDSAP384SHA384, AlgorithmMLDSA87},
	}
	for _, c := range cases {
		t.Run(c.ca.String()+"->"+c.leaf.String(), func(t *testing.T) {
			ca, caKey := newTestCA(t, c.ca)
			leaf, key := newTestLeaf(t, c.leaf, ca, caKey)

			signer, err := NewLocalSigner(key, []*x509.Certificate{leaf})
			require.NoError(t, err)
			assert.Equal(t, c.leaf, signer.Algorithm())
			res, err := signer.Sign(t.Context(), []byte("payload"))
			require.NoError(t, err)

			verifier, err := NewLocalVerifier(rootPool(ca))
			require.NoError(t, err)
			verified, err := verifier.ValidateChain(t.Context(), res.ChainDER, time.Now(), testHost)
			require.NoError(t, err)
			require.NoError(t, verifier.Verify(t.Context(), res.Payload, res.Signature, verified))
		})
	}
}

// An ML-DSA-87 key in PKCS#8 PEM loads as a signing key.
func TestParsePrivateKeyPEMMLDSA(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	got, err := parsePrivateKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	require.NoError(t, err)
	assert.True(t, key.Equal(got))
}
