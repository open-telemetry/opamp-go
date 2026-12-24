package signing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateChainSuccess(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)

	t.Run("leaf only", func(t *testing.T) {
		leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, root, rootKey)
		vc, err := ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), testHost)
		require.NoError(t, err)
		assert.Equal(t, leaf.Raw, vc.Leaf().Raw)
		assert.NoError(t, vc.ValidAt(time.Now()))
	})

	t.Run("with intermediate", func(t *testing.T) {
		interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		inter := issueCert(t, &x509.Certificate{
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}, root, &interKey.PublicKey, rootKey)
		leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, inter, interKey)

		vc, err := ValidateChain(t.Context(), ders(inter, leaf), rootPool(root), time.Now(), testHost)
		require.NoError(t, err)
		assert.Equal(t, leaf.Raw, vc.Leaf().Raw)

		// Without the intermediate the leaf cannot reach the root.
		_, err = ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), testHost)
		assert.ErrorIs(t, err, ErrChainValidation)
	})
}

func TestValidateChainInputErrors(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, root, rootKey)

	_, err := ValidateChain(t.Context(), nil, rootPool(root), time.Now(), testHost)
	assert.ErrorIs(t, err, ErrEmptyChain)

	_, err = ValidateChain(t.Context(), ders(leaf), nil, time.Now(), testHost)
	assert.ErrorIs(t, err, ErrChainValidation)

	_, err = ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), "")
	assert.ErrorIs(t, err, ErrServerNameRequired)

	_, err = ValidateChain(t.Context(), [][]byte{[]byte("not a certificate")}, rootPool(root), time.Now(), testHost)
	assert.ErrorIs(t, err, ErrParseCertificate)
}

func TestValidateChainRejections(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, root, rootKey)

	t.Run("unknown issuer", func(t *testing.T) {
		other, _ := newTestCA(t, AlgorithmECDSAP256SHA256)
		_, err := ValidateChain(t.Context(), ders(leaf), rootPool(other), time.Now(), testHost)
		assert.ErrorIs(t, err, ErrChainValidation)
	})

	t.Run("expired", func(t *testing.T) {
		_, err := ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now().Add(48*time.Hour), testHost)
		assert.ErrorIs(t, err, ErrChainValidation)
	})

	t.Run("missing code signing EKU", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		tlsLeaf := issueCert(t, &x509.Certificate{
			KeyUsage:    x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			DNSNames:    []string{testHost},
		}, root, &key.PublicKey, rootKey)
		_, err = ValidateChain(t.Context(), ders(tlsLeaf), rootPool(root), time.Now(), testHost)
		assert.ErrorIs(t, err, ErrChainValidation)
	})

	t.Run("hostname mismatch", func(t *testing.T) {
		_, err := ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), "attacker.example.com")
		assert.ErrorIs(t, err, ErrHostnameMismatch)
		assert.NotErrorIs(t, err, ErrChainValidation)
	})
}

// TestValidateChainNamesCertificateOutsideValidity checks that a chain with a
// certificate that has expired or is not yet valid names that certificate:
// the signing certificate, an intermediate CA or the trust anchor.
func TestValidateChainNamesCertificateOutsideValidity(t *testing.T) {
	now := time.Now()
	soon, later := now.Add(5*24*time.Hour), now.Add(20*24*time.Hour)
	checkAt := now.Add(6 * 24 * time.Hour)
	// issuedAfterCheck starts the leaf's validity after checkAt, as for a
	// freshly issued leaf that reaches an agent whose clock is behind.
	issued, issuedAfterCheck := now.Add(-time.Hour), checkAt.Add(time.Hour)

	for _, tc := range []struct {
		name                        string
		rootNotAfter, interNotAfter time.Time
		leafNotBefore, leafNotAfter time.Time
		// sendRoot adds the root to the delivered chain, which the spec
		// forbids but TLS full-chain habits produce.
		sendRoot    bool
		wantInError string
	}{
		{"signing certificate expired", later, later, issued, soon, false, `signing certificate "CN=test leaf"`},
		{"signing certificate not yet valid", later, later, issuedAfterCheck, later, false, `signing certificate "CN=test leaf"`},
		{"intermediate CA expired", later, soon, issued, later, false, `intermediate CA "CN=test intermediate"`},
		{"trust anchor expired", soon, later, issued, later, false, `trust anchor "CN=test root"`},
		{"trust anchor expired and also delivered", soon, later, issued, later, true, `trust anchor "CN=test root"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, rootKey, err := GenerateCA(AlgorithmECDSAP256SHA256, CertOptions{CommonName: "test root", NotAfter: tc.rootNotAfter})
			require.NoError(t, err)
			interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(t, err)
			inter := issueCert(t, &x509.Certificate{
				Subject:               pkix.Name{CommonName: "test intermediate"},
				NotAfter:              tc.interNotAfter,
				IsCA:                  true,
				BasicConstraintsValid: true,
				KeyUsage:              x509.KeyUsageCertSign,
			}, root, &interKey.PublicKey, rootKey)
			leaf, _, err := GenerateLeaf(AlgorithmECDSAP256SHA256, inter, interKey, CertOptions{
				CommonName: "test leaf", NotBefore: tc.leafNotBefore, NotAfter: tc.leafNotAfter, DNSNames: []string{testHost},
			})
			require.NoError(t, err)

			chain := ders(inter, leaf)
			if tc.sendRoot {
				chain = ders(root, inter, leaf)
			}
			_, err = ValidateChain(t.Context(), chain, rootPool(root), checkAt, testHost)
			assert.ErrorIs(t, err, ErrChainValidation)
			assert.ErrorContains(t, err, tc.wantInError)
		})
	}
}

func TestValidateChainTrustAnchorEKU(t *testing.T) {
	// An anchor restricted to code signing is fine.
	key, err := newKey(AlgorithmECDSAP256SHA256)
	require.NoError(t, err)
	codeSigningRoot := issueCert(t, &x509.Certificate{
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	}, nil, key.Public(), key)
	leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, codeSigningRoot, key)
	_, err = ValidateChain(t.Context(), ders(leaf), rootPool(codeSigningRoot), time.Now(), testHost)
	require.NoError(t, err)

	// One that could also anchor TLS is not, although crypto/x509 accepts it.
	tlsRoot, tlsKey := newServerAuthCA(t)
	leaf, _ = newTestLeaf(t, AlgorithmECDSAP256SHA256, tlsRoot, tlsKey)
	_, err = ValidateChain(t.Context(), ders(leaf), rootPool(tlsRoot), time.Now(), testHost)
	assert.ErrorIs(t, err, ErrChainValidation)
	assert.ErrorIs(t, err, ErrTrustAnchorServerAuth)
}

func TestValidateChainMultipleSANs(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, root, rootKey, "gateway.example.com", "origin.example.com")

	for _, host := range []string{"gateway.example.com", "origin.example.com"} {
		_, err := ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), host)
		assert.NoError(t, err, host)
	}
	_, err := ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), "other.example.com")
	assert.ErrorIs(t, err, ErrHostnameMismatch)
}

func TestValidateChainIPSAN(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	leaf, _, err := GenerateLeaf(AlgorithmECDSAP256SHA256, root, rootKey, CertOptions{
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	})
	require.NoError(t, err)

	_, err = ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), "127.0.0.1")
	assert.NoError(t, err)
	_, err = ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), "127.0.0.2")
	assert.ErrorIs(t, err, ErrHostnameMismatch)
}

func TestVerifiedCertificateValidAtAfterExpiry(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	leaf, _, err := GenerateLeaf(AlgorithmECDSAP256SHA256, root, rootKey, CertOptions{
		DNSNames: []string{testHost},
		NotAfter: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	vc, err := ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), testHost)
	require.NoError(t, err)
	assert.NoError(t, vc.ValidAt(time.Now()))
	assert.ErrorIs(t, vc.ValidAt(time.Now().Add(2*time.Hour)), ErrChainValidation)
}

func TestValidateChainRequiresExplicitCodeSigning(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	for name, tc := range map[string]struct {
		ekus []x509.ExtKeyUsage
		ok   bool
	}{
		"codeSigning":              {[]x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}, true},
		"codeSigning, serverAuth":  {[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageCodeSigning}, true},
		"codeSigning, any":         {[]x509.ExtKeyUsage{x509.ExtKeyUsageAny, x509.ExtKeyUsageCodeSigning}, true},
		"no EKU extension":         {nil, false},
		"anyExtendedKeyUsage only": {[]x509.ExtKeyUsage{x509.ExtKeyUsageAny}, false},
	} {
		t.Run(name, func(t *testing.T) {
			key, err := newKey(AlgorithmECDSAP256SHA256)
			require.NoError(t, err)
			leaf := issueCert(t, &x509.Certificate{
				KeyUsage:    x509.KeyUsageDigitalSignature,
				ExtKeyUsage: tc.ekus,
				DNSNames:    []string{testHost},
			}, root, key.Public(), rootKey)
			_, err = ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), testHost)
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, ErrChainValidation)
			assert.ErrorContains(t, err, "does not list id-kp-codeSigning")
		})
	}
}

// crypto/x509 checks EKU but not KeyUsage; a leaf whose KeyUsage extension
// does not permit digitalSignature must not verify payload signatures.
func TestValidateChainLeafKeyUsage(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	for name, tc := range map[string]struct {
		usage x509.KeyUsage
		extra []pkix.Extension
		ok    bool
	}{
		"no KeyUsage extension":             {0, nil, true},
		"digitalSignature":                  {x509.KeyUsageDigitalSignature, nil, true},
		"digitalSignature, keyEncipherment": {x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, nil, true},
		"keyEncipherment only":              {x509.KeyUsageKeyEncipherment, nil, false},
		"contentCommitment only":            {x509.KeyUsageContentCommitment, nil, false},
		// Present but with no bits set: crypto/x509 also parses it as 0.
		"empty KeyUsage extension": {0, []pkix.Extension{emptyKeyUsage}, false},
	} {
		t.Run(name, func(t *testing.T) {
			key, err := newKey(AlgorithmECDSAP256SHA256)
			require.NoError(t, err)
			leaf := issueCert(t, &x509.Certificate{
				KeyUsage:        tc.usage,
				ExtKeyUsage:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
				DNSNames:        []string{testHost},
				ExtraExtensions: tc.extra,
			}, root, key.Public(), rootKey)
			require.Equal(t, tc.usage, leaf.KeyUsage)
			_, err = ValidateChain(t.Context(), ders(leaf), rootPool(root), time.Now(), testHost)
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, ErrChainValidation)
			assert.ErrorContains(t, err, "does not permit digitalSignature")
		})
	}
}

// emptyKeyUsage is a KeyUsage extension with an empty bit string (DER 03 01
// 00), which RFC 5280 forbids but crypto/x509 parses and verifies.
var emptyKeyUsage = pkix.Extension{Id: oidKeyUsage, Critical: true, Value: []byte{0x03, 0x01, 0x00}}
