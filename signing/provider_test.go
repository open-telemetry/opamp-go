package signing

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeTOFUStore struct {
	stored  []byte
	loadErr error
	saveErr error
	saves   int
}

func (f *fakeTOFUStore) Load() ([]byte, error) { return f.stored, f.loadErr }
func (f *fakeTOFUStore) Save(b []byte) error {
	f.saves++
	if f.saveErr != nil {
		return f.saveErr
	}
	if f.stored == nil {
		f.stored = b
	}
	return nil
}

func TestFixedAnchor(t *testing.T) {
	root, _ := newTestCA(t, AlgorithmECDSAP256SHA256)
	v, err := NewLocalVerifier(rootPool(root))
	require.NoError(t, err)

	p := FixedAnchor(v)
	got, err := p.Verifier()
	require.NoError(t, err)
	assert.Same(t, v, got)
	_, isEnroller := p.(TOFUEnroller)
	assert.False(t, isEnroller)
}

func TestTOFUAnchorVerifier(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, root, rootKey)

	v, err := TOFUAnchor(&fakeTOFUStore{}).Verifier()
	require.NoError(t, err)
	assert.Nil(t, v)

	boom := errors.New("boom")
	_, err = TOFUAnchor(&fakeTOFUStore{loadErr: boom}).Verifier()
	assert.ErrorIs(t, err, boom)

	v, err = TOFUAnchor(&fakeTOFUStore{stored: []byte("garbage")}).Verifier()
	assert.ErrorIs(t, err, ErrInvalidTOFUAnchor)
	assert.ErrorContains(t, err, "stored TOFU trust anchor is unusable")
	assert.Nil(t, v)

	// A second CA appended to the stored anchor is rejected, not trusted.
	other, _ := newTestCA(t, AlgorithmECDSAP256SHA256)
	v, err = TOFUAnchor(&fakeTOFUStore{stored: append(pemCert(root), pemCert(other)...)}).Verifier()
	assert.ErrorIs(t, err, ErrInvalidTOFUAnchor)
	assert.Nil(t, v)

	// An existing but empty anchor file fails instead of reading as "not enrolled".
	emptyPath := filepath.Join(t.TempDir(), "anchor.pem")
	require.NoError(t, os.WriteFile(emptyPath, nil, 0o600))
	v, err = TOFUAnchor(NewFileTOFUStore(emptyPath)).Verifier()
	assert.ErrorIs(t, err, ErrTOFUAnchorFileEmpty)
	assert.Nil(t, v)

	v, err = TOFUAnchor(&fakeTOFUStore{stored: pemCert(root)}).Verifier()
	require.NoError(t, err)
	_, err = v.ValidateChain(t.Context(), ders(leaf), time.Now(), testHost)
	assert.NoError(t, err)
}

// embeddingStore wraps a FileTOFUStore by embedding it, as callers that add
// their own checks around Load or Save do.
type embeddingStore struct {
	*FileTOFUStore
}

func TestTOFUAnchorVerifierChecksSaveWhileNotEnrolled(t *testing.T) {
	anchorPath := filepath.Join(t.TempDir(), "missing-dir", "anchor.pem")

	_, err := TOFUAnchor(NewFileTOFUStore(anchorPath)).Verifier()
	assert.ErrorIs(t, err, ErrTOFUStoreSave)
	assert.ErrorIs(t, err, os.ErrNotExist)

	_, err = TOFUAnchor(embeddingStore{NewFileTOFUStore(anchorPath)}).Verifier()
	assert.ErrorIs(t, err, ErrTOFUStoreSave)
}

// A stored anchor in a read-only directory, such as a pre-provisioned
// Kubernetes Secret, loads: the directory is probed only while none is stored.
func TestTOFUAnchorVerifierSkipsSaveCheckWhenEnrolled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions do not prevent writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	root, _ := newTestCA(t, AlgorithmECDSAP256SHA256)
	dir := t.TempDir()
	anchorPath := filepath.Join(dir, "anchor.pem")
	require.NoError(t, os.WriteFile(anchorPath, pemCert(root), 0o600))
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	v, err := TOFUAnchor(NewFileTOFUStore(anchorPath)).Verifier()
	require.NoError(t, err)
	assert.NotNil(t, v)
}

func TestTOFUAnchorEnroll(t *testing.T) {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, root, rootKey)

	store := NewFileTOFUStore(filepath.Join(t.TempDir(), "anchor.pem"))
	p := TOFUAnchor(store)
	enroller, ok := p.(TOFUEnroller)
	require.True(t, ok)

	v, err := enroller.Enroll(append([]byte("root CA\n"), pemCert(root)...))
	require.NoError(t, err)
	stored, err := store.Load()
	require.NoError(t, err)
	assert.Equal(t, pemCert(root), stored, "only the certificate is stored")
	_, err = v.ValidateChain(t.Context(), ders(leaf), time.Now(), testHost)
	require.NoError(t, err)

	// A later startup loads the enrolled anchor.
	v, err = p.Verifier()
	require.NoError(t, err)
	require.NotNil(t, v)
}

// Once an anchor is stored, enrolling a different one must not grant it trust.
func TestTOFUAnchorEnrollReturnsStoredAnchor(t *testing.T) {
	anchorA, keyA := newTestCA(t, AlgorithmECDSAP256SHA256)
	anchorB, keyB := newTestCA(t, AlgorithmECDSAP256SHA256)
	leafA, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, anchorA, keyA)
	leafB, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, anchorB, keyB)

	store := &fakeTOFUStore{stored: pemCert(anchorA)}
	v, err := TOFUAnchor(store).(TOFUEnroller).Enroll(pemCert(anchorB))
	require.NoError(t, err)
	assert.Equal(t, pemCert(anchorA), store.stored)

	_, err = v.ValidateChain(t.Context(), ders(leafA), time.Now(), testHost)
	assert.NoError(t, err)
	_, err = v.ValidateChain(t.Context(), ders(leafB), time.Now(), testHost)
	assert.ErrorIs(t, err, ErrChainValidation)
}

func TestTOFUAnchorEnrollErrors(t *testing.T) {
	root, _ := newTestCA(t, AlgorithmECDSAP256SHA256)
	boom := errors.New("boom")

	store := &fakeTOFUStore{}
	_, err := TOFUAnchor(store).(TOFUEnroller).Enroll([]byte("garbage"))
	assert.ErrorIs(t, err, ErrInvalidTOFUAnchor)
	other, _ := newTestCA(t, AlgorithmECDSAP256SHA256)
	_, err = TOFUAnchor(store).(TOFUEnroller).Enroll(append(pemCert(root), pemCert(other)...))
	assert.ErrorIs(t, err, ErrInvalidTOFUAnchor)
	assert.Zero(t, store.saves, "an invalid anchor must not be saved")

	_, err = TOFUAnchor(&fakeTOFUStore{saveErr: boom}).(TOFUEnroller).Enroll(pemCert(root))
	assert.ErrorIs(t, err, boom)

	_, err = TOFUAnchor(&fakeTOFUStore{loadErr: boom}).(TOFUEnroller).Enroll(pemCert(root))
	assert.ErrorIs(t, err, boom)

	// The stored anchor, not the offered one, must be usable.
	_, err = TOFUAnchor(&fakeTOFUStore{stored: []byte("corrupt")}).(TOFUEnroller).Enroll(pemCert(root))
	assert.ErrorIs(t, err, ErrInvalidTOFUAnchor)
	assert.ErrorContains(t, err, "stored TOFU trust anchor is unusable")

	// An empty anchor file is never replaced, so enrollment reports it.
	emptyPath := filepath.Join(t.TempDir(), "anchor.pem")
	require.NoError(t, os.WriteFile(emptyPath, nil, 0o600))
	_, err = TOFUAnchor(NewFileTOFUStore(emptyPath)).(TOFUEnroller).Enroll(pemCert(root))
	assert.ErrorIs(t, err, ErrTOFUAnchorFileEmpty)
}
