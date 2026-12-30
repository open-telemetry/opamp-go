//go:build !go1.27

package signing

import (
	"crypto"
	"crypto/x509"
	"fmt"
)

// ML-DSA requires crypto/mldsa and ML-DSA support in crypto/x509, both added
// in Go 1.27. With older toolchains AlgorithmMLDSA87 is unsupported.

func algorithmFromOtherKey(pub crypto.PublicKey) (Algorithm, error) {
	return unsupportedKeyType(pub)
}

func signMLDSA(crypto.Signer, []byte) ([]byte, error) {
	return nil, errMLDSAUnavailable()
}

func verifyMLDSA(*x509.Certificate, []byte, []byte) error {
	return errMLDSAUnavailable()
}

func newMLDSAKey() (crypto.Signer, error) {
	return nil, errMLDSAUnavailable()
}

func errMLDSAUnavailable() error {
	return fmt.Errorf("%w: %s requires Go 1.27 or later", ErrUnsupportedAlgorithm, AlgorithmMLDSA87)
}
