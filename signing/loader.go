package signing

import (
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
)

// ErrLoadCAFile wraps failures to read or parse the operator-supplied
// trust anchor PEM file.
var ErrLoadCAFile = errors.New("signing: load CA file")

// ErrTrustAnchorNotCA is returned when a payload trust anchor is not a CA
// certificate. The spec defines the anchor as a root CA; a signing leaf would
// verify only until it rotates.
var ErrTrustAnchorNotCA = errors.New("signing: trust anchor is not a CA certificate (basicConstraints CA:TRUE not set)")

// ErrParsePrivateKey wraps failures to decode a PEM-encoded private key.
var ErrParsePrivateKey = errors.New("signing: parse private key")

// VerifierFromFile constructs a LocalVerifier trusting the PEM certificates
// in the file at caPath. Non-CERTIFICATE blocks are ignored. A certificate
// that is not a CA fails with [ErrTrustAnchorNotCA], and one carrying
// id-kp-serverAuth with [ErrTrustAnchorServerAuth].
func VerifierFromFile(caPath string) (*LocalVerifier, error) {
	if caPath == "" {
		return nil, fmt.Errorf("%w: empty path", ErrLoadCAFile)
	}
	data, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrLoadCAFile, err)
	}
	anchors, err := parseTrustAnchors(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrLoadCAFile, caPath, err)
	}
	if len(anchors) == 0 {
		return nil, fmt.Errorf("%w: no valid PEM certificates in %s", ErrLoadCAFile, caPath)
	}
	return newLocalVerifierFromAnchors(anchors), nil
}

// VerifierFromPEM constructs a LocalVerifier trusting the PEM certificates
// in pemBytes. A certificate that is not a CA fails with
// [ErrTrustAnchorNotCA], and one carrying id-kp-serverAuth with
// [ErrTrustAnchorServerAuth].
func VerifierFromPEM(pemBytes []byte) (*LocalVerifier, error) {
	if len(pemBytes) == 0 {
		return nil, fmt.Errorf("%w: empty PEM bytes", ErrLoadCAFile)
	}
	anchors, err := parseTrustAnchors(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLoadCAFile, err)
	}
	if len(anchors) == 0 {
		return nil, fmt.Errorf("%w: no valid PEM certificates in supplied bytes", ErrLoadCAFile)
	}
	return newLocalVerifierFromAnchors(anchors), nil
}

// parseTrustAnchors returns the certificates in pemBytes. It fails with
// ErrTrustAnchorNotCA if one is not a CA, and with ErrTrustAnchorServerAuth
// if one carries id-kp-serverAuth, so the anchor fails at load rather than
// on a later connection. Certificates that do not parse are skipped.
func parseTrustAnchors(pemBytes []byte) ([]*x509.Certificate, error) {
	var anchors []*x509.Certificate
	for _, der := range pemCertificates(pemBytes) {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			continue
		}
		if !cert.BasicConstraintsValid || !cert.IsCA {
			return nil, fmt.Errorf("%w: %s", ErrTrustAnchorNotCA, certificateName(cert))
		}
		if hasServerAuth(cert) {
			return nil, fmt.Errorf("%w: %s", ErrTrustAnchorServerAuth, certificateName(cert))
		}
		anchors = append(anchors, cert)
	}
	return anchors, nil
}

// LocalSignerFromFiles constructs a LocalSigner from a PEM private key
// (PKCS#8, EC, or PKCS#1) at keyPath and a PEM chain (intermediates first,
// leaf last, root excluded) at chainPath.
func LocalSignerFromFiles(keyPath, chainPath string) (*LocalSigner, error) {
	if keyPath == "" {
		return nil, errors.New("signing: empty key path")
	}
	if chainPath == "" {
		return nil, errors.New("signing: empty chain path")
	}

	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("signing: read key: %w", err)
	}
	chainBytes, err := os.ReadFile(chainPath)
	if err != nil {
		return nil, fmt.Errorf("signing: read chain: %w", err)
	}

	key, err := parsePrivateKeyPEM(keyBytes)
	if err != nil {
		return nil, err
	}

	chain, err := parseCertChainPEM(chainBytes)
	if err != nil {
		return nil, err
	}
	return NewLocalSigner(key, chain)
}

func parsePrivateKeyPEM(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%w: no PEM block found", ErrParsePrivateKey)
	}
	// PKCS#8 covers RSA, ECDSA, and Ed25519; PKCS#1 and EC are legacy forms.
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		s, ok := k.(crypto.Signer)
		if !ok {
			return nil, fmt.Errorf("%w: PKCS#8 key type %T does not implement crypto.Signer", ErrParsePrivateKey, k)
		}
		return s, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	return nil, fmt.Errorf("%w: tried PKCS#8, PKCS#1, EC — none matched", ErrParsePrivateKey)
}

func parseCertChainPEM(data []byte) ([]*x509.Certificate, error) {
	var chain []*x509.Certificate
	for _, der := range pemCertificates(data) {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("signing: parse certificate in chain: %w", err)
		}
		chain = append(chain, cert)
	}
	return chain, nil
}

// pemCertificates returns the DER bytes of every CERTIFICATE block in data,
// in order. Other PEM block types are skipped.
func pemCertificates(data []byte) [][]byte {
	var ders [][]byte
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return ders
		}
		if block.Type == "CERTIFICATE" {
			ders = append(ders, block.Bytes)
		}
	}
}
