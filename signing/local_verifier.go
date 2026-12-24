package signing

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNilRoots is returned by NewLocalVerifier when roots is nil.
var ErrNilRoots = errors.New("signing: nil trust anchor pool")

// ErrNoValidTrustAnchor is returned by [LocalVerifier.CheckTrustAnchorValidity]
// when no trust anchor certificate is valid at the checked time.
var ErrNoValidTrustAnchor = errors.New("signing: no trust anchor certificate is valid")

// LocalVerifier is the in-process reference implementation of [Verifier],
// backed by a trust anchor pool. It is safe for concurrent use.
type LocalVerifier struct {
	roots *x509.CertPool
	// anchors are the certificates in roots, when known: set by the
	// loaders in this package, nil for NewLocalVerifier.
	anchors []*x509.Certificate
}

// NewLocalVerifier constructs a LocalVerifier over roots. The pool MUST be
// operator-managed and supplied out of band, never installed or modified by
// an OpAMP message.
func NewLocalVerifier(roots *x509.CertPool) (*LocalVerifier, error) {
	if roots == nil {
		return nil, ErrNilRoots
	}
	return &LocalVerifier{roots: roots}, nil
}

// newLocalVerifierFromAnchors constructs a LocalVerifier trusting anchors,
// which it keeps for [LocalVerifier.CheckTrustAnchorValidity].
func newLocalVerifierFromAnchors(anchors []*x509.Certificate) *LocalVerifier {
	pool := x509.NewCertPool()
	for _, cert := range anchors {
		pool.AddCert(cert)
	}
	return &LocalVerifier{roots: pool, anchors: anchors}
}

// CheckTrustAnchorValidity returns [ErrNoValidTrustAnchor], naming each
// anchor certificate and its validity period, if none of them is valid at
// now; every chain would then fail validation. It returns nil if one is
// valid, or if v was built by NewLocalVerifier, whose certificates are not
// known.
func (v *LocalVerifier) CheckTrustAnchorValidity(now time.Time) error {
	if len(v.anchors) == 0 {
		return nil
	}
	periods := make([]string, 0, len(v.anchors))
	for _, cert := range v.anchors {
		if !now.Before(cert.NotBefore) && !now.After(cert.NotAfter) {
			return nil
		}
		periods = append(periods, fmt.Sprintf("%q valid from %s to %s",
			certificateName(cert), cert.NotBefore.UTC().Format(time.RFC3339), cert.NotAfter.UTC().Format(time.RFC3339)))
	}
	return fmt.Errorf("%w at %s: %s", ErrNoValidTrustAnchor,
		now.UTC().Format(time.RFC3339), strings.Join(periods, "; "))
}

// ValidateChain implements [Verifier] using the package-level [ValidateChain].
func (v *LocalVerifier) ValidateChain(ctx context.Context, chainDER [][]byte, now time.Time, dnsName string) (*VerifiedCertificate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ValidateChain(ctx, chainDER, v.roots, now, dnsName)
}

// Verify implements [Verifier]. It returns ErrChainValidation if cert is no
// longer valid, ErrUnsupportedAlgorithm for an unsupported leaf key, and
// ErrSignatureMismatch if the signature does not verify.
func (v *LocalVerifier) Verify(ctx context.Context, payload, signature []byte, cert *VerifiedCertificate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cert == nil {
		return errors.New("signing: nil verified certificate")
	}
	if len(signature) == 0 {
		return errors.New("signing: empty signature")
	}
	if err := cert.ValidAt(time.Now()); err != nil {
		return err
	}
	return verifyWithCert(cert.Leaf(), payload, signature)
}
