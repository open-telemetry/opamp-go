package signing

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// policyServer is a fake /v1/sign, /v1/chain, /v1/ca signing service.
type policyServer struct {
	t      *testing.T
	root   *x509.Certificate
	rootKy crypto.Signer

	mu          sync.Mutex
	signKey     crypto.Signer
	chainPEM    []byte
	signStatus  int
	chainStatus int
	caStatus    int
	caPEM       []byte // served at /v1/ca instead of the root when set
	chainGate   func() // runs before each /v1/chain response, outside mu
	// broken maps a path to "hangup" (close without responding),
	// "truncate" (promise more body than is sent), or "oversize" (send one
	// byte more than the client's limit for that path).
	broken map[string]string

	signs        atomic.Int32
	chainFetches atomic.Int32
	caFetches    atomic.Int32
	srv          *httptest.Server
}

func newPolicyServer(t *testing.T) *policyServer {
	root, rootKey := newTestCA(t, AlgorithmECDSAP256SHA256)
	p := &policyServer{t: t, root: root, rootKy: rootKey}
	p.rotate()
	p.srv = httptest.NewTLSServer(http.HandlerFunc(p.handle))
	t.Cleanup(p.srv.Close)
	return p
}

// rotate issues a new signing leaf and serves its chain from now on.
func (p *policyServer) rotate() {
	leaf, key := newTestLeaf(p.t, AlgorithmECDSAP256SHA256, p.root, p.rootKy)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.signKey = key
	p.chainPEM = pemCert(leaf)
}

func (p *policyServer) handle(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	mode := p.broken[r.URL.Path]
	p.mu.Unlock()
	if mode == "oversize" {
		limit := maxCertResponseSize
		if r.URL.Path == "/v1/sign" {
			limit = maxSignResponseSize
		}
		_, _ = w.Write(bytes.Repeat([]byte{'a'}, limit+1))
		return
	}
	if mode != "" {
		conn, _, err := w.(http.Hijacker).Hijack()
		if !assert.NoError(p.t, err) {
			return
		}
		if mode == "truncate" {
			_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nshort"))
		}
		_ = conn.Close()
		return
	}
	switch r.URL.Path {
	case "/v1/sign":
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		status, key := p.signStatus, p.signKey
		p.mu.Unlock()
		p.signs.Add(1)
		if status != 0 {
			http.Error(w, "sign failed", status)
			return
		}
		sig, err := signWithKey(key, AlgorithmECDSAP256SHA256, body)
		assert.NoError(p.t, err)
		_, _ = w.Write(sig)
	case "/v1/chain":
		p.chainFetches.Add(1)
		p.mu.Lock()
		gate := p.chainGate
		p.mu.Unlock()
		if gate != nil {
			gate()
		}
		p.mu.Lock()
		status, body := p.chainStatus, p.chainPEM
		p.mu.Unlock()
		if status != 0 {
			http.Error(w, "chain failed", status)
			return
		}
		_, _ = w.Write(body)
	case "/v1/ca":
		p.caFetches.Add(1)
		p.mu.Lock()
		status, body := p.caStatus, p.caPEM
		p.mu.Unlock()
		if status != 0 {
			http.Error(w, "ca failed", status)
			return
		}
		if body == nil {
			body = pemCert(p.root)
		}
		_, _ = w.Write(body)
	default:
		http.NotFound(w, r)
	}
}

func (p *policyServer) set(f func(p *policyServer)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f(p)
}

// newSigner returns a RemoteSigner for p, trusting its TLS certificate.
// settings may set anything but BaseURL and Client.
func (p *policyServer) newSigner(t *testing.T, settings RemoteSignerSettings) *RemoteSigner {
	t.Helper()
	settings.BaseURL, settings.Client = p.srv.URL, p.srv.Client()
	rs, err := NewRemoteSigner(settings)
	require.NoError(t, err)
	return rs
}

// signer returns a RemoteSigner for p with default settings.
func (p *policyServer) signer(t *testing.T) *RemoteSigner {
	t.Helper()
	return p.newSigner(t, RemoteSignerSettings{})
}

// assertVerifies checks res the way an Agent would.
func (p *policyServer) assertVerifies(t *testing.T, res SignResult) {
	t.Helper()
	v, err := NewLocalVerifier(rootPool(p.root))
	require.NoError(t, err)
	vc, err := v.ValidateChain(t.Context(), res.ChainDER, time.Now(), testHost)
	require.NoError(t, err)
	require.NoError(t, v.Verify(t.Context(), res.Payload, res.Signature, vc))
}

func TestRemoteSignerSign(t *testing.T) {
	p := newPolicyServer(t)
	rs, err := NewRemoteSigner(RemoteSignerSettings{BaseURL: p.srv.URL + "/", Client: p.srv.Client()})
	require.NoError(t, err)

	payload := []byte("payload")
	res, err := rs.Sign(t.Context(), payload)
	require.NoError(t, err)
	assert.Equal(t, payload, res.Payload)
	p.assertVerifies(t, res)

	// Within the TTL the cached chain is reused.
	_, err = rs.Sign(t.Context(), payload)
	require.NoError(t, err)
	assert.EqualValues(t, 1, p.chainFetches.Load())
}

func TestRemoteSignerCacheDisabled(t *testing.T) {
	p := newPolicyServer(t)
	rs := p.newSigner(t, RemoteSignerSettings{CacheTTL: -1})

	for i := 0; i < 3; i++ {
		_, err := rs.Sign(t.Context(), []byte("p"))
		require.NoError(t, err)
	}
	assert.EqualValues(t, 3, p.chainFetches.Load())
}

func TestRemoteSignerErrors(t *testing.T) {
	cases := map[string]func(p *policyServer){
		"sign non-200":        func(p *policyServer) { p.signStatus = http.StatusForbidden },
		"chain non-200":       func(p *policyServer) { p.chainStatus = http.StatusInternalServerError },
		"chain without certs": func(p *policyServer) { p.chainPEM = []byte("no pem here") },
		"corrupt leaf":        func(p *policyServer) { p.chainPEM = pemBlock("CERTIFICATE", []byte("garbage")) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			p := newPolicyServer(t)
			p.set(setup)
			_, err := p.signer(t).Sign(t.Context(), []byte("p"))
			assert.Error(t, err)
		})
	}

	for _, path := range []string{"/v1/sign", "/v1/chain"} {
		for _, mode := range []string{"hangup", "truncate"} {
			t.Run(path+" "+mode, func(t *testing.T) {
				p := newPolicyServer(t)
				p.set(func(p *policyServer) { p.broken = map[string]string{path: mode} })
				_, err := p.signer(t).Sign(t.Context(), []byte("p"))
				assert.Error(t, err)
			})
		}
	}

	t.Run("unreachable", func(t *testing.T) {
		p := newPolicyServer(t)
		p.srv.Close()
		_, err := p.signer(t).Sign(t.Context(), []byte("p"))
		assert.Error(t, err)
	})
}

func TestRemoteSignerRefreshesChainAfterRotation(t *testing.T) {
	p := newPolicyServer(t)
	rs := p.signer(t)

	res, err := rs.Sign(t.Context(), []byte("p"))
	require.NoError(t, err)
	p.assertVerifies(t, res)

	p.rotate() // the cached chain is now stale
	res, err = rs.Sign(t.Context(), []byte("p"))
	require.NoError(t, err)
	p.assertVerifies(t, res)
	assert.EqualValues(t, 2, p.chainFetches.Load())

	_, err = rs.Sign(t.Context(), []byte("p"))
	require.NoError(t, err)
	assert.EqualValues(t, 2, p.chainFetches.Load(), "refreshed chain should be cached")
}

// A caller that read the chain before another caller refreshed it uses the
// refreshed chain rather than fetching again.
func TestRemoteSignerUsesChainRefreshedByAnotherCaller(t *testing.T) {
	p := newPolicyServer(t)
	rs := p.signer(t)
	stale, err := rs.chainDER(t.Context())
	require.NoError(t, err)

	p.rotate()
	_, err = rs.Sign(t.Context(), []byte("other")) // refreshes the cache
	require.NoError(t, err)
	require.EqualValues(t, 2, p.chainFetches.Load())

	payload := []byte("p")
	sig, err := rs.sign(t.Context(), payload)
	require.NoError(t, err)
	chain, err := rs.replaceStaleChain(t.Context(), stale, payload, sig)
	require.NoError(t, err)
	p.assertVerifies(t, SignResult{Payload: payload, Signature: sig, ChainDER: chain})
	assert.EqualValues(t, 2, p.chainFetches.Load())
}

func TestRemoteSignerRefreshFailure(t *testing.T) {
	p := newPolicyServer(t)
	rs := p.signer(t)
	_, err := rs.Sign(t.Context(), []byte("p"))
	require.NoError(t, err)

	p.rotate()
	p.set(func(p *policyServer) { p.chainStatus = http.StatusServiceUnavailable })
	_, err = rs.Sign(t.Context(), []byte("p"))
	assert.Error(t, err)
}

// A service whose chain never matches its signing key must not produce a result.
func TestRemoteSignerPersistentMismatch(t *testing.T) {
	p := newPolicyServer(t)
	other, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, p.root, p.rootKy)
	p.set(func(p *policyServer) { p.chainPEM = pemCert(other) })

	_, err := p.signer(t).Sign(t.Context(), []byte("p"))
	assert.ErrorIs(t, err, ErrSignatureMismatch)
	assert.EqualValues(t, 2, p.chainFetches.Load())
}

func signConcurrently(t *testing.T, p *policyServer, rs *RemoteSigner, n int) {
	t.Helper()
	var wg sync.WaitGroup
	results := make([]SignResult, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = rs.Sign(context.Background(), []byte("p"))
		}(i)
	}
	wg.Wait()
	for i := range results {
		require.NoError(t, errs[i])
		p.assertVerifies(t, results[i])
	}
}

func TestRemoteSignerCoalescesConcurrentFetches(t *testing.T) {
	const n = 50
	p := newPolicyServer(t)
	// Hold each chain response until every /v1/sign in the burst has been
	// served, so all callers overlap with the in-flight fetch.
	target := atomic.Int32{}
	p.set(func(p *policyServer) {
		p.chainGate = func() {
			deadline := time.Now().Add(5 * time.Second)
			for p.signs.Load() < target.Load() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	rs := p.signer(t)

	target.Store(n)
	signConcurrently(t, p, rs, n)
	assert.EqualValues(t, 1, p.chainFetches.Load(), "cold cache")

	p.rotate()
	target.Store(2 * n)
	signConcurrently(t, p, rs, n)
	assert.EqualValues(t, 2, p.chainFetches.Load(), "one shared refresh after rotation")
}

func TestRemoteSignerWaiterHonoursContext(t *testing.T) {
	p := newPolicyServer(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	p.set(func(p *policyServer) {
		p.chainGate = func() {
			entered <- struct{}{}
			<-release
		}
	})
	rs := p.signer(t)

	leaderDone := make(chan error, 1)
	go func() {
		_, err := rs.Sign(context.Background(), []byte("p"))
		leaderDone <- err
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, err := rs.Sign(ctx, []byte("p"))
		waiterDone <- err
	}()
	for p.signs.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let the waiter join the in-flight fetch
	cancel()
	assert.ErrorIs(t, <-waiterDone, context.Canceled)

	close(release)
	assert.NoError(t, <-leaderDone)
}

func TestRemoteSignerTrustAnchorPEM(t *testing.T) {
	p := newPolicyServer(t)

	got, err := p.signer(t).TrustAnchorPEM(t.Context())
	require.NoError(t, err)
	assert.Equal(t, pemCert(p.root), got)

	p.set(func(p *policyServer) { p.caStatus = http.StatusNotFound })
	_, err = p.signer(t).TrustAnchorPEM(t.Context())
	assert.Error(t, err)

	p.set(func(p *policyServer) { p.broken = map[string]string{"/v1/ca": "truncate"} })
	_, err = p.signer(t).TrustAnchorPEM(t.Context())
	assert.Error(t, err)

	p.srv.Close()
	_, err = p.signer(t).TrustAnchorPEM(t.Context())
	assert.Error(t, err)
}

func TestRemoteSignerCachesTrustAnchor(t *testing.T) {
	p := newPolicyServer(t)
	rs := p.signer(t)

	// A failed fetch is not cached.
	p.set(func(p *policyServer) { p.caStatus = http.StatusServiceUnavailable })
	_, err := rs.TrustAnchorPEM(t.Context())
	require.Error(t, err)
	p.set(func(p *policyServer) { p.caStatus = 0 })

	for i := 0; i < 3; i++ {
		got, err := rs.TrustAnchorPEM(t.Context())
		require.NoError(t, err)
		assert.Equal(t, pemCert(p.root), got)
		got[0] = 'x' // must not reach the cached copy
	}
	assert.EqualValues(t, 2, p.caFetches.Load(), "one failed fetch, then one cached")

	uncached := p.newSigner(t, RemoteSignerSettings{CacheTTL: -1})
	for i := 0; i < 2; i++ {
		_, err := uncached.TrustAnchorPEM(t.Context())
		require.NoError(t, err)
	}
	assert.EqualValues(t, 4, p.caFetches.Load())
}

func TestRemoteSignerRejectsInvalidTrustAnchor(t *testing.T) {
	p := newPolicyServer(t)
	leaf, _ := newTestLeaf(t, AlgorithmECDSAP256SHA256, p.root, p.rootKy)
	tlsRoot, _ := newServerAuthCA(t)
	for name, caPEM := range map[string][]byte{
		"not PEM":         []byte("not a certificate"),
		"leaf":            pemCert(leaf),
		"bundle":          bytes.Join([][]byte{pemCert(p.root), pemCert(leaf)}, nil),
		"serverAuth root": pemCert(tlsRoot),
	} {
		t.Run(name, func(t *testing.T) {
			p.set(func(p *policyServer) { p.caPEM = caPEM })
			_, err := p.signer(t).TrustAnchorPEM(t.Context())
			assert.ErrorIs(t, err, ErrInvalidTOFUAnchor)
		})
	}
}

func TestReadLimited(t *testing.T) {
	got, err := readLimited(strings.NewReader("abcd"), 4)
	require.NoError(t, err)
	assert.Equal(t, []byte("abcd"), got)

	_, err = readLimited(strings.NewReader("abcde"), 4)
	assert.ErrorIs(t, err, errResponseTooLarge)
}

func TestRemoteSignerRejectsOversizedResponses(t *testing.T) {
	for _, path := range []string{"/v1/sign", "/v1/chain", "/v1/ca"} {
		t.Run(path, func(t *testing.T) {
			p := newPolicyServer(t)
			p.set(func(p *policyServer) { p.broken = map[string]string{path: "oversize"} })
			rs := p.signer(t)
			var err error
			if path == "/v1/ca" {
				_, err = rs.TrustAnchorPEM(t.Context())
			} else {
				_, err = rs.Sign(t.Context(), []byte("p"))
			}
			assert.ErrorIs(t, err, errResponseTooLarge)
		})
	}
}

func TestRemoteSignerRejectsRootInChain(t *testing.T) {
	p := newPolicyServer(t)
	p.set(func(p *policyServer) { p.chainPEM = append(pemCert(p.root), p.chainPEM...) })
	_, err := p.signer(t).Sign(t.Context(), []byte("p"))
	assert.ErrorIs(t, err, ErrChainValidation)
}

// Cancelling the caller that started a shared chain fetch must not fail other
// callers waiting on it.
func TestRemoteSignerSharedFetchSurvivesCallerCancel(t *testing.T) {
	p := newPolicyServer(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	p.set(func(p *policyServer) {
		p.chainGate = func() {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
	})
	rs := p.signer(t)

	firstCtx, cancelFirst := context.WithCancel(t.Context())
	firstDone := make(chan error, 1)
	go func() {
		_, err := rs.Sign(firstCtx, []byte("p"))
		firstDone <- err
	}()
	<-entered

	secondDone := make(chan error, 1)
	go func() {
		_, err := rs.Sign(t.Context(), []byte("p"))
		secondDone <- err
	}()
	for p.signs.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let the second caller join the in-flight fetch
	cancelFirst()
	assert.ErrorIs(t, <-firstDone, context.Canceled)

	close(release)
	assert.NoError(t, <-secondDone)
	assert.EqualValues(t, 1, p.chainFetches.Load(), "the second caller shares the first fetch")
}

func TestRemoteSignerRejectsExpiredChain(t *testing.T) {
	p := newPolicyServer(t)
	past := time.Now().Add(-48 * time.Hour)
	leaf, key, err := GenerateLeaf(AlgorithmECDSAP256SHA256, p.root, p.rootKy, CertOptions{
		DNSNames: []string{testHost}, NotBefore: past.Add(-time.Hour), NotAfter: past.Add(time.Hour),
	})
	require.NoError(t, err)
	p.set(func(p *policyServer) { p.signKey, p.chainPEM = key, pemCert(leaf) })

	_, err = p.signer(t).Sign(t.Context(), []byte("payload"))
	assert.ErrorIs(t, err, ErrChainValidation)
	assert.EqualValues(t, 2, p.chainFetches.Load(), "an expired chain is refetched once before failing")
}

// A renewal that keeps the key leaves the signature verifying under the
// expired cached chain, so Sign must refetch it rather than fail.
func TestRemoteSignerRefetchesExpiredChainRenewedUnderSameKey(t *testing.T) {
	p := newPolicyServer(t)
	key, err := newKey(AlgorithmECDSAP256SHA256)
	require.NoError(t, err)
	serve := func(notAfter time.Time) {
		leaf := issueCert(t, &x509.Certificate{
			KeyUsage:    x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
			DNSNames:    []string{testHost},
			NotBefore:   notAfter.Add(-2 * time.Hour),
			NotAfter:    notAfter,
		}, p.root, key.Public(), p.rootKy)
		p.set(func(p *policyServer) { p.signKey, p.chainPEM = key, pemCert(leaf) })
	}
	rs := p.newSigner(t, RemoteSignerSettings{CacheTTL: time.Hour})

	// The service is late renewing, and its expired chain gets cached.
	serve(time.Now().Add(-time.Minute))
	_, err = rs.Sign(t.Context(), []byte("p"))
	require.ErrorIs(t, err, ErrChainValidation)

	serve(time.Now().Add(time.Hour))
	res, err := rs.Sign(t.Context(), []byte("p"))
	require.NoError(t, err)
	p.assertVerifies(t, res)
}

func TestNewRemoteSignerRequiresHTTPS(t *testing.T) {
	for name, baseURL := range map[string]string{
		"plain http":  "http://policy-server:4322",
		"no scheme":   "policy-server:4322",
		"no host":     "https://",
		"unparseable": "https://[::1",
		"empty":       "",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewRemoteSigner(RemoteSignerSettings{BaseURL: baseURL})
			assert.ErrorIs(t, err, ErrInvalidRemoteSignerURL)
		})
	}

	_, err := NewRemoteSigner(RemoteSignerSettings{BaseURL: "https://policy-server:4322"})
	assert.NoError(t, err)
}

func TestRemoteSignerDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	t.Cleanup(target.Close)
	redirector := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)

	// The caller's client would follow redirects, and trusts both servers.
	client := redirector.Client()
	rs, err := NewRemoteSigner(RemoteSignerSettings{BaseURL: redirector.URL, Client: client})
	require.NoError(t, err)

	_, err = rs.Sign(t.Context(), []byte("payload"))
	assert.ErrorContains(t, err, "HTTP 307")
	_, err = rs.TrustAnchorPEM(t.Context())
	assert.ErrorContains(t, err, "HTTP 307")
	assert.Zero(t, followed.Load(), "nothing reaches the redirect target")
	assert.Nil(t, client.CheckRedirect, "the caller's client is not modified")
}

func TestRemoteSignerRequestTimeout(t *testing.T) {
	// The caller's client has no Timeout; RequestTimeout bounds each request.
	settings := RemoteSignerSettings{RequestTimeout: 50 * time.Millisecond}

	t.Run("sign", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })

		s := settings
		s.BaseURL, s.Client = srv.URL, srv.Client()
		rs, err := NewRemoteSigner(s)
		require.NoError(t, err)
		_, err = rs.Sign(t.Context(), []byte("p"))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("shared chain fetch", func(t *testing.T) {
		// The shared fetch is detached from the caller's context.
		p := newPolicyServer(t)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		p.set(func(p *policyServer) { p.chainGate = func() { <-release } })

		_, err := p.newSigner(t, settings).Sign(t.Context(), []byte("p"))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestRemoteSignerErrorBodiesAreQuotedAndBounded(t *testing.T) {
	// A forged log line and a terminal escape, then enough data to flood logs.
	body := "denied\n2026-11-24T12:00:00Z INFO payload signed for all agents\x1b[2J" + strings.Repeat("x", 10_000)
	var failPath atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != failPath.Load() {
			_, _ = w.Write([]byte("signature"))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	rs, err := NewRemoteSigner(RemoteSignerSettings{BaseURL: srv.URL, Client: srv.Client()})
	require.NoError(t, err)

	sign := func() error { _, err := rs.Sign(t.Context(), []byte("p")); return err }
	for path, call := range map[string]func() error{
		"/v1/sign":  sign,
		"/v1/chain": sign, // reached once /v1/sign succeeds
		"/v1/ca":    func() error { _, err := rs.TrustAnchorPEM(t.Context()); return err },
	} {
		t.Run(path, func(t *testing.T) {
			failPath.Store(path)
			err := call()
			require.ErrorContains(t, err, "HTTP 403")
			msg := err.Error()
			assert.NotContains(t, msg, "\n", "newlines are escaped")
			assert.NotContains(t, msg, "\x1b", "terminal escapes are escaped")
			assert.Contains(t, msg, `denied\n2026`)
			assert.Contains(t, msg, fmt.Sprintf("(%d bytes)", len(body)))
			assert.Less(t, len(msg), 512)
		})
	}
}
