//go:build !go1.27

package signing

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Without Go 1.27, ML-DSA-87 is reported as unsupported rather than failing
// in some other way.
func TestMLDSAUnavailable(t *testing.T) {
	_, _, err := GenerateCA(AlgorithmMLDSA87, CertOptions{})
	assert.ErrorIs(t, err, ErrUnsupportedAlgorithm)

	ca, caKey := newTestCA(t, AlgorithmECDSAP384SHA384)
	_, key := newTestLeaf(t, AlgorithmECDSAP384SHA384, ca, caKey)
	_, err = signWithKey(key, AlgorithmMLDSA87, []byte("payload"))
	assert.ErrorIs(t, err, ErrUnsupportedAlgorithm)
}
