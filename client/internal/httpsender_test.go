package internal

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/internal/utils"
	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/internal/testhelpers"
	"github.com/open-telemetry/opamp-go/protobufs"
)

func newTestHTTPSender() *HTTPSender {
	sender := NewHTTPSender(&sharedinternal.NopLogger{})
	sender.SetHTTPClient(utils.NewHttpClient())
	return sender
}

func TestHTTPSenderRetryForStatusTooManyRequests(t *testing.T) {
	var connectionAttempts int64
	srv := StartMockServer(t)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		attempt := atomic.AddInt64(&connectionAttempts, 1)
		// Return a Retry-After header with a value of 1 second for first attempt.
		if attempt == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	url := "http://" + srv.Endpoint
	sender := newTestHTTPSender()
	sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.AgentDescription = &protobufs.AgentDescription{
			IdentifyingAttributes: []*protobufs.KeyValue{{
				Key: "service.name",
				Value: &protobufs.AnyValue{
					Value: &protobufs.AnyValue_StringValue{StringValue: "test-service"},
				},
			}},
		}
	})
	sender.callbacks = types.Callbacks{
		OnConnect: func(ctx context.Context) {
		},
		OnConnectFailed: func(ctx context.Context, _ error) {
		},
	}
	sender.url = url
	start := time.Now()
	resp, err := sender.sendRequestWithRetries(ctx)
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, time.Since(start) > time.Second)
	cancel()
	srv.Close()
}

func TestHTTPSenderRetryForStatusUnauthorized(t *testing.T) {
	var connectionAttempts int64
	var onConnectFailedCount int64
	srv := StartMockServer(t)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		attempt := atomic.AddInt64(&connectionAttempts, 1)
		if attempt <= 2 {
			w.WriteHeader(http.StatusUnauthorized)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	url := "http://" + srv.Endpoint
	sender := newTestHTTPSender()
	sender.SetRetryStatusCodes([]int{
		http.StatusTooManyRequests,
		http.StatusServiceUnavailable,
		http.StatusUnauthorized,
	})
	sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.AgentDescription = &protobufs.AgentDescription{
			IdentifyingAttributes: []*protobufs.KeyValue{{
				Key: "service.name",
				Value: &protobufs.AnyValue{
					Value: &protobufs.AnyValue_StringValue{StringValue: "test-service"},
				},
			}},
		}
	})
	sender.callbacks = types.Callbacks{
		OnConnect: func(ctx context.Context) {
		},
		OnConnectFailed: func(ctx context.Context, _ error) {
			atomic.AddInt64(&onConnectFailedCount, 1)
		},
	}
	sender.url = url
	resp, err := sender.sendRequestWithRetries(ctx)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.GreaterOrEqual(t, atomic.LoadInt64(&connectionAttempts), int64(3))
	assert.GreaterOrEqual(t, atomic.LoadInt64(&onConnectFailedCount), int64(2))
	cancel()
	srv.Close()
}

func TestHTTPSenderUnauthorizedNotRetryableByDefault(t *testing.T) {
	var connectionAttempts int64
	srv := StartMockServer(t)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&connectionAttempts, 1)
		w.WriteHeader(http.StatusUnauthorized)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	url := "http://" + srv.Endpoint
	sender := newTestHTTPSender()
	sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.AgentDescription = &protobufs.AgentDescription{
			IdentifyingAttributes: []*protobufs.KeyValue{{
				Key: "service.name",
				Value: &protobufs.AnyValue{
					Value: &protobufs.AnyValue_StringValue{StringValue: "test-service"},
				},
			}},
		}
	})
	sender.callbacks = types.Callbacks{
		OnConnect:       func(ctx context.Context) {},
		OnConnectFailed: func(ctx context.Context, _ error) {},
	}
	sender.url = url
	resp, err := sender.sendRequestWithRetries(ctx)
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.Equal(t, int64(1), atomic.LoadInt64(&connectionAttempts))
	srv.Close()
}

func TestHTTPSenderSetHeartbeatInterval(t *testing.T) {
	sender := newTestHTTPSender()

	// Default interval should be 30s as per OpAMP Specification
	assert.Equal(t, (30 * time.Second).Milliseconds(), sender.pollingIntervalMs.Load())

	// zero is invalid for http sender
	assert.Error(t, sender.SetHeartbeatInterval(0))
	assert.Equal(t, (30 * time.Second).Milliseconds(), sender.pollingIntervalMs.Load())

	// negative interval is invalid for http sender
	assert.Error(t, sender.SetHeartbeatInterval(-1))
	assert.Equal(t, (30 * time.Second).Milliseconds(), sender.pollingIntervalMs.Load())

	// zero should be valid for http sender
	expected := 10 * time.Second
	assert.NoError(t, sender.SetHeartbeatInterval(expected))
	assert.Equal(t, expected.Milliseconds(), sender.pollingIntervalMs.Load())
}

func TestAddTLSConfig(t *testing.T) {
	certificate, err := GenerateCertificate()
	assert.NoError(t, err)

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{certificate},
	}

	// Custom RoundTripper for testing non-*http.Transport case
	type customTransport struct {
		http.RoundTripper
	}

	tests := []struct {
		name              string
		existingTransport http.RoundTripper
		tlsConfig         *tls.Config
		wantErr           bool
		validateFunc      func(*testing.T, *HTTPSender)
	}{
		{
			name:              "nil TLS config",
			existingTransport: nil,
			tlsConfig:         nil,
			validateFunc: func(t *testing.T, sender *HTTPSender) {
				assert.Nil(t, sender.client.Transport, "transport should remain nil when config is nil")
			},
		},
		{
			name: "nil TLS config with existing transport",
			existingTransport: &http.Transport{
				MaxResponseHeaderBytes: 4096,
			},
			tlsConfig: nil,
			validateFunc: func(t *testing.T, sender *HTTPSender) {
				transport, ok := sender.client.Transport.(*http.Transport)
				assert.True(t, ok, "transport should remain *http.Transport")
				assert.Equal(t, int64(4096), transport.MaxResponseHeaderBytes)
			},
		},
		{
			name:              "valid TLS config with nil existing transport",
			existingTransport: nil,
			tlsConfig:         tlsConfig,
			validateFunc: func(t *testing.T, sender *HTTPSender) {
				transport, ok := sender.client.Transport.(*http.Transport)
				assert.True(t, ok, "transport should be *http.Transport")
				assert.NotNil(t, transport.TLSClientConfig)
				assert.Equal(t, tlsConfig, transport.TLSClientConfig)
			},
		},
		{
			name: "preserve existing transport settings",
			existingTransport: &http.Transport{
				MaxResponseHeaderBytes: 1024,
				MaxIdleConns:           100,
				IdleConnTimeout:        90 * time.Second,
			},
			tlsConfig: tlsConfig,
			validateFunc: func(t *testing.T, sender *HTTPSender) {
				transport, ok := sender.client.Transport.(*http.Transport)
				assert.True(t, ok, "transport should be *http.Transport")
				assert.NotNil(t, transport.TLSClientConfig)
				assert.Equal(t, tlsConfig, transport.TLSClientConfig)
				// Verify existing settings were preserved
				assert.Equal(t, int64(1024), transport.MaxResponseHeaderBytes)
				assert.Equal(t, 100, transport.MaxIdleConns)
				assert.Equal(t, 90*time.Second, transport.IdleConnTimeout)
			},
		},
		{
			name:              "non-*http.Transport",
			existingTransport: &customTransport{},
			tlsConfig:         tlsConfig,
			wantErr:           true,
			validateFunc: func(t *testing.T, sender *HTTPSender) {
				_, ok := sender.client.Transport.(*customTransport)
				assert.True(t, ok, "custom transport should be left untouched on error")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sender := newTestHTTPSender()
			sender.client.Transport = tc.existingTransport

			err := sender.AddTLSConfig(tc.tlsConfig)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			tc.validateFunc(t, sender)
		})
	}
}

func GenerateCertificate() (tls.Certificate, error) {
	certPem := []byte(`-----BEGIN CERTIFICATE-----
MIIBhTCCASugAwIBAgIQIRi6zePL6mKjOipn+dNuaTAKBggqhkjOPQQDAjASMRAw
DgYDVQQKEwdBY21lIENvMB4XDTE3MTAyMDE5NDMwNloXDTE4MTAyMDE5NDMwNlow
EjEQMA4GA1UEChMHQWNtZSBDbzBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABD0d
7VNhbWvZLWPuj/RtHFjvtJBEwOkhbN/BnnE8rnZR8+sbwnc/KhCk3FhnpHZnQz7B
5aETbbIgmuvewdjvSBSjYzBhMA4GA1UdDwEB/wQEAwICpDATBgNVHSUEDDAKBggr
BgEFBQcDATAPBgNVHRMBAf8EBTADAQH/MCkGA1UdEQQiMCCCDmxvY2FsaG9zdDo1
NDUzgg4xMjcuMC4wLjE6NTQ1MzAKBggqhkjOPQQDAgNIADBFAiEA2zpJEPQyz6/l
Wf86aX6PepsntZv2GYlA5UpabfT2EZICICpJ5h/iI+i341gBmLiAFQOyTDT+/wQc
6MF9+Yw1Yy0t
-----END CERTIFICATE-----`)

	keyPem := []byte(`-----BEGIN EC PRIVATE KEY-----
MHcCAQEEIIrYSSNQFaA2Hwf1duRSxKtLYX5CB04fSeQ6tF1aY/PuoAoGCCqGSM49
AwEHoUQDQgAEPR3tU2Fta9ktY+6P9G0cWO+0kETA6SFs38GecTyudlHz6xvCdz8q
EKTcWGekdmdDPsHloRNtsiCa697B2O9IFA==
-----END EC PRIVATE KEY-----`)

	cert, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		return tls.Certificate{}, err
	}

	return cert, nil
}

func TestHTTPSenderRetryForFailedRequests(t *testing.T) {
	srv, m := newMockServer(t)
	address := testhelpers.GetAvailableLocalAddress()
	var connectionAttempts int64

	var buf []byte
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		attempt := atomic.AddInt64(&connectionAttempts, 1)
		if attempt == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("server doesn't support hijacking")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		} else {
			buf, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	url := "http://" + address
	sender := newTestHTTPSender()
	sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.AgentDescription = &protobufs.AgentDescription{
			IdentifyingAttributes: []*protobufs.KeyValue{{
				Key: "service.name",
				Value: &protobufs.AnyValue{
					Value: &protobufs.AnyValue_StringValue{StringValue: "test-service"},
				},
			}},
		}
	})
	sender.callbacks = types.Callbacks{
		OnConnect: func(ctx context.Context) {
		},
		OnConnectFailed: func(ctx context.Context, _ error) {
		},
	}
	sender.url = url
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		sender.sendRequestWithRetries(ctx)
		wg.Done()
	}()
	go func() {
		l, err := net.Listen("tcp", address)
		assert.NoError(t, err)
		ts := httptest.NewUnstartedServer(m)
		ts.Listener.Close()
		ts.Listener = l
		ts.Start()
		srv.srv = ts
		wg.Done()
	}()
	wg.Wait()
	assert.True(t, len(buf) > 0)
	assert.Contains(t, string(buf), "test-service")
	cancel()
	srv.Close()
}

func TestHTTPSenderRequestBodySizeLimit(t *testing.T) {
	var calls atomic.Int64
	srv := StartMockServer(t)
	t.Cleanup(srv.Close)
	srv.SetOnRequest(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	sender := setupTestSender(t, "http://"+srv.Endpoint)
	sender.SetMaxMessageSize(1)

	resp, err := sender.sendRequestWithRetries(context.Background())
	assert.Nil(t, resp)
	assert.ErrorContains(t, err, "request body too large")
	assert.Equal(t, int64(0), calls.Load(), "oversized request must fail before sending")
}

func TestHTTPSenderResponseBodySizeLimit(t *testing.T) {
	tests := []struct {
		name string
		read func(*HTTPSender, *http.Response) error
	}{
		{
			name: "read",
			read: func(sender *HTTPSender, resp *http.Response) error {
				_, err := sender.readResponseBody(resp)
				return err
			},
		},
		{
			name: "discard",
			read: func(sender *HTTPSender, resp *http.Response) error {
				return sender.discardResponseBody(resp)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sender := NewHTTPSender(&sharedinternal.NopLogger{})
			sender.SetMaxMessageSize(1)
			resp := &http.Response{
				Header: http.Header{},
				Body:   io.NopCloser(strings.NewReader("xx")),
			}

			err := tc.read(sender, resp)
			assert.ErrorContains(t, err, "response body too large")
		})
	}
}

func TestHTTPSenderGzipResponseBody(t *testing.T) {
	tests := []struct {
		name      string
		body      io.ReadCloser
		limit     int64
		read      func(*HTTPSender, *http.Response) ([]byte, error)
		want      []byte
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:  "read within limit",
			body:  gzipBody(t, "ok"),
			limit: 2,
			read: func(sender *HTTPSender, resp *http.Response) ([]byte, error) {
				return sender.readResponseBody(resp)
			},
			want:      []byte("ok"),
			assertErr: assert.NoError,
		},
		{
			name:  "read exceeds limit after decompression",
			body:  gzipBody(t, "toolarge"),
			limit: 2,
			read: func(sender *HTTPSender, resp *http.Response) ([]byte, error) {
				return sender.readResponseBody(resp)
			},
			assertErr: assert.Error,
		},
		{
			name:  "discard within limit",
			body:  gzipBody(t, "ok"),
			limit: 2,
			read: func(sender *HTTPSender, resp *http.Response) ([]byte, error) {
				return nil, sender.discardResponseBody(resp)
			},
			assertErr: assert.NoError,
		},
		{
			name:  "discard exceeds limit after decompression",
			body:  gzipBody(t, "toolarge"),
			limit: 2,
			read: func(sender *HTTPSender, resp *http.Response) ([]byte, error) {
				return nil, sender.discardResponseBody(resp)
			},
			assertErr: assert.Error,
		},
		{
			name:  "read invalid gzip",
			body:  io.NopCloser(strings.NewReader("not gzip")),
			limit: 2,
			read: func(sender *HTTPSender, resp *http.Response) ([]byte, error) {
				return sender.readResponseBody(resp)
			},
			assertErr: assert.Error,
		},
		{
			name:  "discard invalid gzip",
			body:  io.NopCloser(strings.NewReader("not gzip")),
			limit: 2,
			read: func(sender *HTTPSender, resp *http.Response) ([]byte, error) {
				return nil, sender.discardResponseBody(resp)
			},
			assertErr: assert.Error,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sender := NewHTTPSender(&sharedinternal.NopLogger{})
			sender.SetMaxMessageSize(tc.limit)
			resp := &http.Response{
				Header: http.Header{headerContentEncoding: []string{encodingTypeGZip}},
				Body:   tc.body,
			}

			got, err := tc.read(sender, resp)
			tc.assertErr(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestHTTPSenderResponseBodySizeLimitFromServer(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{
			name:   "retryable response",
			status: http.StatusServiceUnavailable,
		},
		{
			name:   "non-retryable response",
			status: http.StatusBadRequest,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			srv := StartMockServer(t)
			t.Cleanup(srv.Close)
			srv.SetOnRequest(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("too large body"))
			})

			sender := newTestHTTPSender()
			sender.SetMaxMessageSize(10)
			sender.url = "http://" + srv.Endpoint
			sender.callbacks.SetDefaults()
			sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
				msg.SequenceNum = 1
			})

			resp, err := sender.sendRequestWithRetries(context.Background())
			assert.Nil(t, resp)
			assert.ErrorContains(t, err, "response body too large")
			assert.Equal(t, int64(1), calls.Load(), "oversized response body must not be retried")
		})
	}
}

func gzipBody(t *testing.T, body string) io.ReadCloser {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return io.NopCloser(bytes.NewReader(buf.Bytes()))
}

func TestRequestInstanceUidFlagReset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	sender := newTestHTTPSender()
	sender.callbacks = types.Callbacks{}
	sender.callbacks.SetDefaults()

	// Set the RequestInstanceUid flag on the tracked state to request the server for a new ID to use.
	clientSyncedState := &ClientSyncedState{}
	clientSyncedState.SetFlags(protobufs.AgentToServerFlags_AgentToServerFlags_RequestInstanceUid)
	capabilities := protobufs.AgentCapabilities_AgentCapabilities_Unspecified
	clientSyncedState.SetCapabilities(&capabilities)
	sender.receiveProcessor = newReceivedProcessor(&sharedinternal.NopLogger{}, sender.callbacks, sender, clientSyncedState, nil, new(sync.Mutex), time.Second)

	// If we process a message with a nil AgentIdentification, or an incorrect NewInstanceUid.
	sender.receiveProcessor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			AgentIdentification: nil,
		})
	sender.receiveProcessor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			AgentIdentification: &protobufs.AgentIdentification{NewInstanceUid: []byte("foo")},
		})

	// Then the RequestInstanceUid flag stays intact.
	assert.Equal(t, sender.receiveProcessor.clientSyncedState.flags, protobufs.AgentToServerFlags_AgentToServerFlags_RequestInstanceUid)

	// If we process a message that contains a non-nil AgentIdentification that contains a NewInstanceUid.
	sender.receiveProcessor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			AgentIdentification: &protobufs.AgentIdentification{NewInstanceUid: []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}},
		})

	// Then the flag is reset so we don't request a new instance uid yet again.
	assert.Equal(t, sender.receiveProcessor.clientSyncedState.flags, protobufs.AgentToServerFlags_AgentToServerFlags_Unspecified)
	cancel()
}

func TestPackageUpdatesInParallel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	localPackageState := NewInMemPackagesStore()
	sender := newTestHTTPSender()
	blockSyncCh := make(chan struct{})
	doneCh := make([]<-chan struct{}, 0)

	// Use `ch` to simulate blocking behavior on the second call to Sync().
	// This will allow both Sync() calls to be called in parallel; we will
	// first make sure that both are inflight before manually releasing the
	// channel so that both go through in sequence.
	localPackageState.onAllPackagesHash = func() {
		if localPackageState.lastReportedStatuses != nil {
			<-blockSyncCh
		}
	}

	var messages atomic.Int32
	var mux sync.Mutex
	callbacks := types.Callbacks{}
	callbacks.SetDefaults()
	callbacks.OnMessage = func(ctx context.Context, msg *types.MessageData) {
		err := msg.PackageSyncer.Sync(ctx)
		assert.NoError(t, err)
		messages.Add(1)
		doneCh = append(doneCh, msg.PackageSyncer.Done())
	}
	sender.callbacks = callbacks

	clientSyncedState := &ClientSyncedState{}
	capabilities := protobufs.AgentCapabilities_AgentCapabilities_AcceptsPackages
	clientSyncedState.SetCapabilities(&capabilities)
	sender.receiveProcessor = newReceivedProcessor(&sharedinternal.NopLogger{}, sender.callbacks, sender, clientSyncedState, localPackageState, &mux, time.Second)

	sender.receiveProcessor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			PackagesAvailable: &protobufs.PackagesAvailable{
				Packages: map[string]*protobufs.PackageAvailable{
					"package1": {
						Type:    protobufs.PackageType_PackageType_TopLevel,
						Version: "1.0.0",
						File: &protobufs.DownloadableFile{
							DownloadUrl: "foo",
							ContentHash: []byte{4, 5},
						},
						Hash: []byte{1, 2, 3},
					},
				},
				AllPackagesHash: []byte{1, 2, 3, 4, 5},
			},
		})
	sender.receiveProcessor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			PackagesAvailable: &protobufs.PackagesAvailable{
				Packages: map[string]*protobufs.PackageAvailable{
					"package22": {
						Type:    protobufs.PackageType_PackageType_TopLevel,
						Version: "1.0.0",
						File: &protobufs.DownloadableFile{
							DownloadUrl: "bar",
							ContentHash: []byte{4, 5},
						},
						Hash: []byte{1, 2, 3},
					},
				},
				AllPackagesHash: []byte{1, 2, 3, 4, 5},
			},
		})

	// Make sure that both Sync calls have gone through _before_ releasing the first one.
	// This means that they're both called in parallel, and that the race
	// detector would always report a race condition, but proper locking makes
	// sure that's not the case.
	assert.Eventually(t, func() bool {
		return messages.Load() == 2
	}, 2*time.Second, 100*time.Millisecond, "both messages must have been processed successfully")

	// Release the second Sync call so it can continue and wait for both of them to complete.
	blockSyncCh <- struct{}{}
	<-doneCh[0]
	<-doneCh[1]

	cancel()
}

func TestPackageUpdatesWithError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sender := newTestHTTPSender()

	// We'll pass in a nil PackageStateProvider to force the Sync call to return with an error.
	localPackageState := types.PackagesStateProvider(nil)
	var messages atomic.Int32
	var mux sync.Mutex

	callbacks := types.Callbacks{}
	callbacks.SetDefaults()
	callbacks.OnMessage = func(ctx context.Context, msg *types.MessageData) {
		// Make sure the call to Sync will return an error due to a nil PackageStateProvider
		err := msg.PackageSyncer.Sync(ctx)
		assert.Error(t, err)
		messages.Add(1)
	}
	sender.callbacks = callbacks

	clientSyncedState := &ClientSyncedState{}
	capabilities := protobufs.AgentCapabilities_AgentCapabilities_AcceptsPackages
	clientSyncedState.SetCapabilities(&capabilities)

	sender.receiveProcessor = newReceivedProcessor(&sharedinternal.NopLogger{}, sender.callbacks, sender, clientSyncedState, localPackageState, &mux, time.Second)

	// Send two messages in parallel.
	sender.receiveProcessor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			PackagesAvailable: &protobufs.PackagesAvailable{},
		})
	sender.receiveProcessor.ProcessReceivedMessage(ctx,
		&protobufs.ServerToAgent{
			PackagesAvailable: &protobufs.PackagesAvailable{},
		})

	// Make sure that even though the call to Sync errored out early, the lock
	// was still released properly for both messages to be processed.
	assert.Eventually(t, func() bool {
		return messages.Load() == 2
	}, 5*time.Second, 100*time.Millisecond, "both messages must have been processed successfully")

	cancel()
}

func TestHTTPSenderSetProxy(t *testing.T) {
	tests := []struct {
		name string
		url  string
		err  error
	}{{
		name: "http proxy",
		url:  "http://proxy.internal:8080",
		err:  nil,
	}, {
		name: "socks5 proxy",
		url:  "socks5://proxy.internal:8080",
		err:  nil,
	}, {
		name: "no schema",
		url:  "proxy.internal:8080",
		err:  nil,
	}, {
		name: "empty url",
		url:  "",
		err:  url.InvalidHostError(""),
	}, {
		name: "invalid url",
		url:  "this is not valid",
		err:  url.InvalidHostError("this is not valid"),
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sender := newTestHTTPSender()
			err := sender.SetProxy(tc.url, nil)
			if tc.err != nil {
				assert.ErrorAs(t, err, &tc.err)
			} else {
				assert.NoError(t, err)
			}
		})
	}

	t.Run("old transport settings are preserved", func(t *testing.T) {
		sender := &HTTPSender{
			client: &http.Client{
				Transport: &http.Transport{
					MaxResponseHeaderBytes: 1024,
				},
			},
		}
		err := sender.SetProxy("https://proxy.internal:8080", nil)
		assert.NoError(t, err)
		transport, ok := sender.client.Transport.(*http.Transport)
		if !ok {
			t.Logf("Transport: %v", sender.client.Transport)
			t.Fatalf("Unable to coorce as *http.Transport detected type: %T", sender.client.Transport)
		}
		assert.NotNil(t, transport.Proxy)
		assert.Equal(t, int64(1024), transport.MaxResponseHeaderBytes)
	})

	t.Run("test https proxy", func(t *testing.T) {
		var connected atomic.Bool
		// HTTPS Connect proxy, no auth required
		proxyServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			t.Logf("Request: %+v", req)
			if req.Method != http.MethodConnect {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			connected.Store(true)

			targetConn, err := net.DialTimeout("tcp", req.Host, 10*time.Second)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer targetConn.Close()

			hijacker, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			clientConn, _, err := hijacker.Hijack()
			if err != nil {
				t.Logf("Hijack error: %v", err)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			clientConn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
			defer clientConn.Close()

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, err := io.Copy(targetConn, clientConn)
				assert.NoError(t, err, "proxy encountered an error copying to destination")
			}()
			go func() {
				defer wg.Done()
				_, err := io.Copy(clientConn, targetConn)
				assert.NoError(t, err, "proxy encountered an error copying to client")
			}()
			wg.Wait()
		}))
		t.Cleanup(proxyServer.Close)

		srv := StartTLSMockServer(t)
		t.Cleanup(srv.Close)
		srv.SetOnRequest(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		sender := newTestHTTPSender()
		sender.client = proxyServer.Client()
		err := sender.SetProxy(proxyServer.URL, http.Header{"test-header": []string{"test-value"}})
		assert.NoError(t, err)

		t.Logf("Proxy URL: %s", proxyServer.URL)

		sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
			msg.AgentDescription = &protobufs.AgentDescription{
				IdentifyingAttributes: []*protobufs.KeyValue{{
					Key: "service.name",
					Value: &protobufs.AnyValue{
						Value: &protobufs.AnyValue_StringValue{StringValue: "test-service"},
					},
				}},
			}
		})
		sender.callbacks = types.Callbacks{
			OnConnect: func(_ context.Context) {
			},
			OnConnectFailed: func(_ context.Context, err error) {
				t.Logf("sender failed to connect: %v", err)
			},
		}
		sender.url = "https://" + srv.Endpoint

		resp, err := sender.sendRequestWithRetries(context.Background())
		assert.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.True(t, connected.Load(), "test request did not use proxy")
	})
}

func TestHTTPSenderClosesBody(t *testing.T) {
	tests := []struct {
		name           string
		statusCode     int
		shouldRetry    bool
		eventualStatus int
	}{
		{
			name:           "Retryable_StatusTooManyRequests",
			statusCode:     http.StatusTooManyRequests,
			shouldRetry:    true,
			eventualStatus: http.StatusOK,
		},
		{
			name:           "Retryable_StatusServiceUnavailable",
			statusCode:     http.StatusServiceUnavailable,
			shouldRetry:    true,
			eventualStatus: http.StatusOK,
		},
		{
			name:           "NonRetryable_StatusBadRequest",
			statusCode:     http.StatusBadRequest,
			shouldRetry:    false,
			eventualStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var connectionAttempts int64
			bodyClosed := &atomic.Bool{}

			srv := StartMockServer(t)
			t.Cleanup(srv.Close)

			srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
				attempt := atomic.AddInt64(&connectionAttempts, 1)
				if tt.shouldRetry && attempt == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(tt.statusCode)
					w.Write([]byte("retry"))
				} else {
					w.WriteHeader(tt.eventualStatus)
					w.Write([]byte("test"))
				}
			})

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			sender := setupTestSender(t, "http://"+srv.Endpoint)
			sender.callbacks = types.Callbacks{
				OnConnect: func(ctx context.Context) {
				},
				OnConnectFailed: func(ctx context.Context, _ error) {
				},
			}

			originalTransport := sender.client.Transport
			sender.client.Transport = &bodyTrackingTransport{
				transport: originalTransport,
				closed:    bodyClosed,
			}

			_, err := sender.sendRequestWithRetries(ctx)

			assert.Equal(t, tt.shouldRetry, err == nil)
			assert.True(t, bodyClosed.Load(), "response body should have been closed")
		})
	}
}

// bodyTrackingTransport wraps http.Transport to track response body closures
type bodyTrackingTransport struct {
	transport http.RoundTripper
	closed    *atomic.Bool
}

func (t *bodyTrackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.transport == nil {
		t.transport = http.DefaultTransport
	}

	resp, err := t.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	if resp.Body != nil {
		originalBody := resp.Body
		resp.Body = &closeTrackingBodyWrapper{
			ReadCloser: originalBody,
			closed:     t.closed,
		}
	}

	return resp, nil
}

type closeTrackingBodyWrapper struct {
	io.ReadCloser
	closed *atomic.Bool
}

func (b *closeTrackingBodyWrapper) Close() error {
	b.closed.Store(true)
	return b.ReadCloser.Close()
}

// setupTestSender creates a test HTTPSender with a standard message.
func setupTestSender(_ *testing.T, url string) *HTTPSender {
	sender := newTestHTTPSender()
	sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.AgentDescription = &protobufs.AgentDescription{
			IdentifyingAttributes: []*protobufs.KeyValue{{
				Key: "service.name",
				Value: &protobufs.AnyValue{
					Value: &protobufs.AnyValue_StringValue{StringValue: "test-service"},
				},
			}},
		}
	})
	sender.url = url
	return sender
}

// mockBackoffPolicy is a BackoffPolicy that returns a fixed interval and records
// call count. Used in tests.
type mockBackoffPolicy struct {
	interval time.Duration
	calls    atomic.Int64
}

func (p *mockBackoffPolicy) NextBackOff() time.Duration {
	p.calls.Add(1)
	return p.interval
}

// TestHTTPSenderUsesBackoffPolicy verifies that a custom BackoffPolicy is
// consulted before every request attempt, including retries.
func TestHTTPSenderUsesBackoffPolicy(t *testing.T) {
	policy := &mockBackoffPolicy{interval: 0}

	var requestCount atomic.Int64
	srv := StartMockServer(t)
	t.Cleanup(srv.Close)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		// Fail the first request to trigger one retry.
		if requestCount.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	})

	sender := setupTestSender(t, "http://"+srv.Endpoint)
	sender.SetBackoffPolicy(func() types.BackoffPolicy { return policy })
	sender.callbacks.SetDefaults()

	resp, err := sender.sendRequestWithRetries(context.Background())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	// Policy is called before each attempt: once before the 503 and once before the 200.
	assert.GreaterOrEqual(t, policy.calls.Load(), int64(2))
}

// TestHTTPSenderBackoffPolicyNegativeInterval verifies that a BackoffPolicy
// returning a negative value terminates the retry loop with an error instead of
// retrying.
func TestHTTPSenderBackoffPolicyNegativeInterval(t *testing.T) {
	policy := &mockBackoffPolicy{interval: -1}

	srv := StartMockServer(t)
	t.Cleanup(srv.Close)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		// Always return 503 so the loop would keep retrying if not for the
		// negative backoff.
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	sender := setupTestSender(t, "http://"+srv.Endpoint)
	sender.SetBackoffPolicy(func() types.BackoffPolicy { return policy })
	sender.callbacks.SetDefaults()

	_, err := sender.sendRequestWithRetries(context.Background())
	// The loop must exit immediately with an error because the policy returned a
	// negative interval.
	require.Error(t, err)
	assert.EqualError(t, err, "invalid backoff policy time")
	assert.Equal(t, int64(1), policy.calls.Load())
}

// TestHTTPSenderCenkaltiBackoffWithCustomValues verifies that a cenkalti/backoff
// *ExponentialBackOff configured with custom values satisfies BackoffPolicy and
// that the custom intervals are actually respected during retries.
func TestHTTPSenderCenkaltiBackoffWithCustomValues(t *testing.T) {
	const initialInterval = 50 * time.Millisecond
	b := backoff.NewExponentialBackOff(
		backoff.WithInitialInterval(initialInterval),
		backoff.WithRandomizationFactor(0), // deterministic intervals for assertions
		backoff.WithMultiplier(2.0),
		backoff.WithMaxInterval(500*time.Millisecond),
		backoff.WithMaxElapsedTime(0), // retry indefinitely
	)

	var requestCount atomic.Int64
	srv := StartMockServer(t)
	t.Cleanup(srv.Close)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		if requestCount.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	})

	sender := setupTestSender(t, "http://"+srv.Endpoint)
	sender.SetBackoffPolicy(func() types.BackoffPolicy { return b })
	sender.callbacks.SetDefaults()

	start := time.Now()
	resp, err := sender.sendRequestWithRetries(context.Background())
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int64(2), requestCount.Load())
	// The retry waited for at least the configured initial interval.
	assert.GreaterOrEqual(t, elapsed, initialInterval)
}

// TestHTTPSenderBackoffPolicyFuncFreshPerSequence verifies that the
// BackoffPolicyFunc is invoked once per request sequence, so each sequence gets
// a fresh policy instance rather than reusing an already advanced one.
func TestHTTPSenderBackoffPolicyFuncFreshPerSequence(t *testing.T) {
	var mu sync.Mutex
	var policies []*mockBackoffPolicy
	factory := func() types.BackoffPolicy {
		mu.Lock()
		defer mu.Unlock()
		p := &mockBackoffPolicy{interval: 0}
		policies = append(policies, p)
		return p
	}

	var requestCount atomic.Int64
	srv := StartMockServer(t)
	t.Cleanup(srv.Close)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		// Fail the first attempt of each sequence to force one retry, then succeed.
		if requestCount.Add(1)%2 == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	})

	sender := setupTestSender(t, "http://"+srv.Endpoint)
	sender.SetBackoffPolicy(factory)
	sender.callbacks.SetDefaults()

	// Run two independent request sequences. prepareRequest consumes the pending
	// message, so queue a fresh one before each sequence.
	for range 2 {
		sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
			msg.AgentDescription = &protobufs.AgentDescription{
				IdentifyingAttributes: []*protobufs.KeyValue{{
					Key: "service.name",
					Value: &protobufs.AnyValue{
						Value: &protobufs.AnyValue_StringValue{StringValue: "test-service"},
					},
				}},
			}
		})
		resp, err := sender.sendRequestWithRetries(context.Background())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	// The func must have been called once per sequence.
	require.Len(t, policies, 2, "backoffFunc must be invoked once per request sequence")
	// Each sequence must use a distinct, freshly created policy instance.
	assert.NotSame(t, policies[0], policies[1], "each sequence must use a distinct policy instance")
	// Each fresh policy must have been consulted during its own sequence.
	assert.GreaterOrEqual(t, policies[0].calls.Load(), int64(1))
	assert.GreaterOrEqual(t, policies[1].calls.Load(), int64(1))
}

func TestHTTPSenderOpAMPInstanceUIDHeader(t *testing.T) {
	// Create instance UID
	uidBytes := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	uid, err := uuid.FromBytes(uidBytes)
	require.NoError(t, err)

	srv := StartMockServer(t)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		// Verify that request header contains the correct OpAMP Instance UID
		assert.EqualValues(t, r.Header.Get(headerOpAMPInstanceUID), uid.String())
		w.WriteHeader(http.StatusOK)
	})
	url := "http://" + srv.Endpoint
	sender := newTestHTTPSender()

	// Make sure requests contain the Instance UID. Header value will be populated
	// from the msg.InstanceUid field.
	sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.InstanceUid = uidBytes
	})
	sender.callbacks = types.Callbacks{
		OnConnect: func(ctx context.Context) {},
	}

	// Make a request and wait for response.
	sender.url = url
	resp, err := sender.sendRequestWithRetries(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	srv.Close()
}

// TestHTTPSenderHeaderFuncInvokedOnRetry verifies that HeaderFunc is invoked
// for every HTTP request that is actually sent, including retries, so that
// time-sensitive headers (for example short-lived auth tokens) are refreshed
// per attempt instead of reusing the values from the first attempt.
func TestHTTPSenderHeaderFuncInvokedOnRetry(t *testing.T) {
	uidBytes := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	uid, err := uuid.FromBytes(uidBytes)
	require.NoError(t, err)

	var headerFuncCalls atomic.Int64
	headerFunc := func(h http.Header) http.Header {
		// Embed the call count in the header so the server can observe
		// whether each attempt carried a freshly generated value.
		h.Set("Authorization", fmt.Sprintf("Bearer token-%d", headerFuncCalls.Add(1)))
		return h
	}

	var (
		attempts     atomic.Int64
		mu           sync.Mutex
		authHeaders  []string
		uidHeaders   []string
		totalAttempt = int64(3)
	)
	srv := StartMockServer(t)
	t.Cleanup(srv.Close)
	srv.SetOnRequest(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		uidHeaders = append(uidHeaders, r.Header.Get(headerOpAMPInstanceUID))
		mu.Unlock()
		// Fail with a retryable status until the last attempt.
		if attempts.Add(1) < totalAttempt {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	sender := newTestHTTPSender()
	sender.SetRequestHeader(nil, headerFunc)
	sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.InstanceUid = uidBytes
	})
	sender.callbacks = types.Callbacks{
		OnConnect:       func(ctx context.Context) {},
		OnConnectFailed: func(ctx context.Context, _ error) {},
	}
	sender.url = "http://" + srv.Endpoint

	resp, err := sender.sendRequestWithRetries(t.Context())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Equal(t, totalAttempt, attempts.Load())
	require.Equal(t, totalAttempt, headerFuncCalls.Load(), "HeaderFunc must be invoked once per attempt")

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"Bearer token-1", "Bearer token-2", "Bearer token-3"}, authHeaders)
	require.Equal(t, []string{uid.String(), uid.String(), uid.String()}, uidHeaders)
}
