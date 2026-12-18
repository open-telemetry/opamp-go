//go:build go1.27

package signing

import (
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"fmt"
)

// mldsaContext is the FIPS 204 context string the specification fixes for
// ML-DSA payload signatures.
const mldsaContext = "opamp-message-attestation-v1"

// algorithmFromOtherKey maps public key types not handled by
// algorithmFromCert. Only the ML-DSA-87 parameter set is supported.
func algorithmFromOtherKey(pub crypto.PublicKey) (Algorithm, error) {
	pk, ok := pub.(*mldsa.PublicKey)
	if !ok {
		return unsupportedKeyType(pub)
	}
	if pk.Parameters() != mldsa.MLDSA87() {
		return AlgorithmUnspecified, fmt.Errorf("%w: unsupported ML-DSA parameter set %s",
			ErrUnsupportedAlgorithm, pk.Parameters())
	}
	return AlgorithmMLDSA87, nil
}

// signMLDSA signs payload directly (pure ML-DSA) with the OpAMP context
// string. It uses only the crypto.Signer interface, so hardware- or
// KMS-backed keys work if they accept *mldsa.Options.
func signMLDSA(key crypto.Signer, payload []byte) ([]byte, error) {
	return key.Sign(rand.Reader, payload, &mldsa.Options{Context: mldsaContext})
}

// verifyMLDSA verifies a pure ML-DSA signature made with the OpAMP context
// string under leaf's public key.
func verifyMLDSA(leaf *x509.Certificate, payload, signature []byte) error {
	pk, ok := leaf.PublicKey.(*mldsa.PublicKey)
	if !ok {
		_, err := unsupportedKeyType(leaf.PublicKey)
		return err
	}
	if err := mldsa.Verify(pk, payload, signature, &mldsa.Options{Context: mldsaContext}); err != nil {
		return fmt.Errorf("%w: %v", ErrSignatureMismatch, err)
	}
	return nil
}

// newMLDSAKey generates an ML-DSA-87 key, for tests and examples.
func newMLDSAKey() (crypto.Signer, error) {
	return mldsa.GenerateKey(mldsa.MLDSA87())
}
