package signing

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// TOFUStore persists the trust anchor acquired by TOFU enrollment.
type TOFUStore interface {
	// Load returns the stored PEM anchor, or (nil, nil) if none is stored.
	// Stored data that cannot serve as an anchor, such as an empty file,
	// MUST be an error rather than "none stored": Save would then be a
	// no-op, and enrollment could never complete.
	Load() ([]byte, error)

	// Save persists pemBytes. It MUST be a no-op if an anchor is already
	// stored, so a valid anchor is never overwritten.
	Save(pemBytes []byte) error
}

// TOFUSaveChecker is an optional interface for a [TOFUStore].
// [FileTOFUStore] implements it.
//
// While no anchor is stored, [TOFUAnchor] calls CheckSave when the client
// starts. If it returns an error, Start fails. So a store that cannot save
// an anchor fails at startup, not at enrollment.
//
// A store that wraps another store must implement CheckSave too, or the
// check is skipped. Embedding *FileTOFUStore does this; embedding the
// TOFUStore interface does not.
type TOFUSaveChecker interface {
	// CheckSave returns an error if Save could not store an anchor.
	CheckSave() error
}

// ErrTOFUStoreSave wraps failures to persist the TOFU trust anchor.
var ErrTOFUStoreSave = errors.New("signing: save TOFU trust anchor")

// ErrTOFUAnchorFileEmpty is returned by [FileTOFUStore.Load] when the anchor
// file exists but has no content. Save never replaces an existing file, so
// it must be deleted before the Agent can enroll.
var ErrTOFUAnchorFileEmpty = errors.New("signing: TOFU trust anchor file exists but is empty")

// FileTOFUStore implements [TOFUStore] and [TOFUSaveChecker] with a single
// PEM file, created with 0o600 permissions on first Save. It is safe for
// concurrent use.
type FileTOFUStore struct {
	path string
}

var _ TOFUSaveChecker = (*FileTOFUStore)(nil)

// NewFileTOFUStore returns a FileTOFUStore at path, which need not exist yet.
func NewFileTOFUStore(path string) *FileTOFUStore {
	return &FileTOFUStore{path: path}
}

// Load reads the anchor, returning nil, nil if the file does not exist and
// [ErrTOFUAnchorFileEmpty] if it exists without content.
func (s *FileTOFUStore) Load() ([]byte, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("signing: load TOFU trust anchor: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%w: %s; delete it to re-enroll", ErrTOFUAnchorFileEmpty, s.path)
	}
	return data, nil
}

// Save writes pemBytes only if the file does not exist. It writes a temp
// file in the same directory and hard-links it into place; os.Link fails if
// the target exists, keeping Save write-once, and a crash mid-write can never
// leave a truncated anchor that would block future Saves.
func (s *FileTOFUStore) Save(pemBytes []byte) error {
	if _, err := os.Stat(s.path); err == nil {
		return nil // idempotent: already stored
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %v", ErrTOFUStoreSave, err)
	}

	tmpName, err := writeTempFile(filepath.Dir(s.path), pemBytes)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTOFUStoreSave, err)
	}
	// The temp name is redundant after a successful link, so always remove it.
	defer os.Remove(tmpName)

	if err := os.Link(tmpName, s.path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil // idempotent: another writer won the race
		}
		return fmt.Errorf("%w: %v", ErrTOFUStoreSave, err)
	}
	// Persist the new directory entry, or a crash could lose the anchor and
	// let the next start enroll a different one.
	if err := syncDir(filepath.Dir(s.path)); err != nil {
		return fmt.Errorf("%w: %v", ErrTOFUStoreSave, err)
	}
	return nil
}

// CheckSave returns an error if Save could not store an anchor, so a missing
// or unwritable directory fails at startup instead of at enrollment. It
// repeats the steps of Save with probe files that it removes: create and
// write a temp file in the anchor's directory, hard-link it to a second
// name, and sync the directory. TOFUAnchor calls it while no anchor is
// stored.
func (s *FileTOFUStore) CheckSave() error {
	if s.path == "" {
		return fmt.Errorf("%w: empty path", ErrTOFUStoreSave)
	}
	dir := filepath.Dir(s.path)
	probeName, err := writeTempFile(dir, []byte("probe"))
	if err != nil {
		return fmt.Errorf("%w: cannot save to %s: %w", ErrTOFUStoreSave, dir, err)
	}
	// Removal is best-effort, as in Save: a file that cannot be removed
	// right away does not stop an anchor from being saved.
	defer os.Remove(probeName)
	probeLinkName := probeName + ".link"
	if err := os.Link(probeName, probeLinkName); err != nil {
		return fmt.Errorf("%w: cannot save to %s: %w", ErrTOFUStoreSave, dir, err)
	}
	defer os.Remove(probeLinkName)
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("%w: cannot save to %s: %w", ErrTOFUStoreSave, dir, err)
	}
	return nil
}

// writeTempFile writes data to a new 0o600 temp file in dir, syncs and
// closes it, and returns its name. On error no file is left behind.
func writeTempFile(dir string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, ".tofu-*.tmp")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	err = tmp.Chmod(0o600)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// ErrInvalidTOFUAnchor is returned when a TOFU trust anchor is not a single
// self-signed CA certificate, without id-kp-serverAuth, in PEM form.
var ErrInvalidTOFUAnchor = errors.New("signing: invalid TOFU trust anchor")

// TOFUAnchorFromPEM parses a TOFU trust anchor: exactly one PEM block, a
// CERTIFICATE holding a self-signed CA that does not carry id-kp-serverAuth
// (see [ErrTrustAnchorServerAuth]); text around the block is ignored. It
// returns a Verifier that trusts only that certificate, and the certificate
// re-encoded as PEM, which is what should be persisted.
//
// The spec defines the anchor as one root CA certificate. A bundle would make
// every certificate in it a permanent trust anchor, and a leaf or
// intermediate would stop verifying once it rotated.
func TOFUAnchorFromPEM(pemBytes []byte) (*LocalVerifier, []byte, error) {
	block, rest := pem.Decode(pemBytes)
	if block == nil {
		return nil, nil, fmt.Errorf("%w: no PEM block", ErrInvalidTOFUAnchor)
	}
	if extra, _ := pem.Decode(rest); extra != nil {
		return nil, nil, fmt.Errorf("%w: more than one PEM block", ErrInvalidTOFUAnchor)
	}
	if block.Type != "CERTIFICATE" {
		return nil, nil, fmt.Errorf("%w: PEM block is %q, not CERTIFICATE", ErrInvalidTOFUAnchor, block.Type)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidTOFUAnchor, err)
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, nil, fmt.Errorf("%w: not a CA certificate", ErrInvalidTOFUAnchor)
	}
	if !isSelfSigned(cert) {
		return nil, nil, fmt.Errorf("%w: not self-signed, so not a root", ErrInvalidTOFUAnchor)
	}
	if hasServerAuth(cert) {
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalidTOFUAnchor, ErrTrustAnchorServerAuth)
	}
	v := newLocalVerifierFromAnchors([]*x509.Certificate{cert})
	return v, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), nil
}
