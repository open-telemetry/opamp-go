package signing

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/asn1"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Sentinel errors for chain validation and signature verification.
var (
	// ErrEmptyChain is returned for an empty chain; at least the leaf is required.
	ErrEmptyChain = errors.New("signing: empty certificate chain")

	// ErrParseCertificate wraps a failure to parse a chain entry.
	ErrParseCertificate = errors.New("signing: parse certificate")

	// ErrChainValidation wraps a path-validation failure (expired, unknown
	// issuer, missing EKU, ...), preserving the x509 reason.
	ErrChainValidation = errors.New("signing: chain validation")

	// ErrSignatureMismatch is returned when a signature does not verify.
	ErrSignatureMismatch = errors.New("signing: signature does not verify")

	// ErrServerNameRequired is returned for an empty dnsName: crypto/x509
	// would silently skip the SAN check, so validation fails closed.
	ErrServerNameRequired = errors.New("signing: server hostname required for chain validation")

	// ErrHostnameMismatch is returned when the leaf's SANs do not cover dnsName.
	ErrHostnameMismatch = errors.New("signing: leaf certificate not valid for server hostname")

	// ErrTrustAnchorServerAuth is returned when a payload trust anchor carries
	// the id-kp-serverAuth EKU, which the spec forbids so that a TLS CA cannot
	// double as one.
	ErrTrustAnchorServerAuth = errors.New("signing: trust anchor carries id-kp-serverAuth")
)

// VerifiedCertificate is a chain that has passed [ValidateChain]. Its fields
// are unexported, so it can only come from validation, and it is the only
// type [Verifier.Verify] accepts: a signature is never checked against an
// unvalidated chain. It retains what is needed to re-check validity at
// time of use ([VerifiedCertificate.ValidAt]).
type VerifiedCertificate struct {
	leaf    *x509.Certificate
	chain   []*x509.Certificate // ordered intermediates first, leaf last
	roots   *x509.CertPool
	dnsName string
}

// Leaf returns the validated leaf certificate. Callers MUST treat it as read-only.
func (c *VerifiedCertificate) Leaf() *x509.Certificate { return c.leaf }

// ValidAt re-runs path validation as of now, failing if the chain is no
// longer valid (for example, a certificate expired). Verifiers MUST call it
// when they rely on the chain.
func (c *VerifiedCertificate) ValidAt(now time.Time) error {
	_, err := verifyParsedChain(c.chain, c.roots, now, c.dnsName)
	return err
}

// ValidateChain performs RFC 5280 path validation of chainDER against roots.
//
// chainDER is ordered intermediates first, leaf last, as in
// trust_chain_response; the root is supplied via roots and MUST NOT appear
// in it. The leaf MUST list the id-kp-codeSigning EKU explicitly, so TLS
// server certificates cannot be repurposed; a leaf without the extension, or
// with only anyExtendedKeyUsage, is rejected, as is one whose KeyUsage does
// not permit digitalSignature. Its SANs (dNSName or iPAddress) must match
// dnsName, which MUST be non-empty. The root ending the path
// MUST NOT carry id-kp-serverAuth (ErrTrustAnchorServerAuth). Other RFC
// 5280 checks are enforced by crypto/x509. Revocation is not checked; the
// spec relies on short-lived signing certificates instead.
func ValidateChain(_ context.Context, chainDER [][]byte, roots *x509.CertPool, now time.Time, dnsName string) (*VerifiedCertificate, error) {
	if len(chainDER) == 0 {
		return nil, ErrEmptyChain
	}
	if roots == nil {
		return nil, fmt.Errorf("%w: nil trust anchor pool", ErrChainValidation)
	}
	if dnsName == "" {
		return nil, ErrServerNameRequired
	}

	certs := make([]*x509.Certificate, 0, len(chainDER))
	for i, der := range chainDER {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("%w: chain[%d]: %v", ErrParseCertificate, i, err)
		}
		certs = append(certs, cert)
	}

	leaf, err := verifyParsedChain(certs, roots, now, dnsName)
	if err != nil {
		return nil, err
	}
	return &VerifiedCertificate{leaf: leaf, chain: certs, roots: roots, dnsName: dnsName}, nil
}

// isSelfSigned reports whether cert is signed by its own key, i.e. a root.
func isSelfSigned(cert *x509.Certificate) bool {
	return bytes.Equal(cert.RawIssuer, cert.RawSubject) &&
		cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil
}

// hasServerAuth reports whether cert carries the id-kp-serverAuth EKU.
func hasServerAuth(cert *x509.Certificate) bool {
	return slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
}

// listsCodeSigning reports whether cert's EKU explicitly lists
// id-kp-codeSigning, as the spec requires of the signing leaf. crypto/x509
// also accepts a certificate without the extension, or with only
// anyExtendedKeyUsage, for code signing.
func listsCodeSigning(cert *x509.Certificate) bool {
	return slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageCodeSigning)
}

// oidKeyUsage identifies the KeyUsage extension (RFC 5280, section 4.2.1.3).
var oidKeyUsage = asn1.ObjectIdentifier{2, 5, 29, 15}

// permitsDigitalSignature reports whether cert's KeyUsage allows verifying
// signatures (RFC 5280, section 4.2.1.3). Only a certificate without the
// extension is unrestricted: crypto/x509 also reports an empty one as 0, and
// does not check KeyUsage itself.
func permitsDigitalSignature(cert *x509.Certificate) bool {
	if cert.KeyUsage != 0 {
		return cert.KeyUsage&x509.KeyUsageDigitalSignature != 0
	}
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(oidKeyUsage) {
			return false
		}
	}
	return true
}

// verifyParsedChain validates a parsed chain (intermediates first, leaf
// last) and returns the leaf.
func verifyParsedChain(certs []*x509.Certificate, roots *x509.CertPool, now time.Time, dnsName string) (*x509.Certificate, error) {
	leaf := certs[len(certs)-1]

	intermediates := x509.NewCertPool()
	for i := 0; i < len(certs)-1; i++ {
		intermediates.AddCert(certs[i])
	}

	opts := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		DNSName:       dnsName,
	}

	chains, err := leaf.Verify(opts)
	if err != nil {
		var hostErr x509.HostnameError
		if errors.As(err, &hostErr) {
			return nil, fmt.Errorf("%w: %v", ErrHostnameMismatch, err)
		}
		var invalidErr x509.CertificateInvalidError
		if errors.As(err, &invalidErr) && invalidErr.Reason == x509.Expired && invalidErr.Cert != nil {
			return nil, fmt.Errorf("%w: %s %q: %v", ErrChainValidation, chainRole(invalidErr.Cert, certs), certificateName(invalidErr.Cert), err)
		}
		return nil, fmt.Errorf("%w: %v", ErrChainValidation, err)
	}
	if !listsCodeSigning(leaf) {
		return nil, fmt.Errorf("%w: signing leaf does not list id-kp-codeSigning", ErrChainValidation)
	}
	if !permitsDigitalSignature(leaf) {
		return nil, fmt.Errorf("%w: signing leaf KeyUsage does not permit digitalSignature", ErrChainValidation)
	}

	// Accept only a path that ends at a root without id-kp-serverAuth.
	for _, chain := range chains {
		if !hasServerAuth(chain[len(chain)-1]) {
			return leaf, nil
		}
	}
	anchor := chains[0][len(chains[0])-1]
	return nil, fmt.Errorf("%w: %w: %s", ErrChainValidation, ErrTrustAnchorServerAuth, anchor.Subject)
}

// chainRole names cert's place in a chain whose delivered certificates are
// certs (intermediates first, leaf last): the trust anchor, which is
// self-signed even when the server also delivers it, the signing
// certificate, or an intermediate CA.
func chainRole(cert *x509.Certificate, certs []*x509.Certificate) string {
	if isSelfSigned(cert) {
		return "trust anchor"
	}
	for i, c := range certs {
		if c.Equal(cert) {
			if i == len(certs)-1 {
				return "signing certificate"
			}
			return "intermediate CA"
		}
	}
	return "trust anchor"
}

// certificateName returns cert's Subject, or its serial number when the
// Subject is empty, so an error can always name the certificate.
func certificateName(cert *x509.Certificate) string {
	if name := cert.Subject.String(); name != "" {
		return name
	}
	return "serial " + cert.SerialNumber.String()
}
