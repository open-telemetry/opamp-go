package internal

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/signing"
)

const (
	OpAMPPlainHTTPMethod     = "POST"
	defaultPollingIntervalMs = 30 * 1000 // default interval is 30 seconds.
)

const (
	headerContentEncoding = "Content-Encoding"
	encodingTypeGZip      = "gzip"
)

type requestWrapper struct {
	*http.Request

	bodyReader func() io.ReadCloser
	// instanceUID is the value of the OpAMP instance UID header, if any.
	// Headers are (re)built for every attempt in attemptRequest, so the
	// UID has to be kept outside of http.Request.Header.
	instanceUID string
}

func bodyReader(buf []byte) func() io.ReadCloser {
	return func() io.ReadCloser {
		return io.NopCloser(bytes.NewReader(buf))
	}
}

func (r *requestWrapper) rewind(ctx context.Context) {
	r.Body = r.bodyReader()
	r.Request = r.Request.WithContext(ctx)
}

// HTTPSender allows scheduling messages to send. Once run, it will loop through
// a request/response cycle for each message to send and will process all received
// responses using a receivedProcessor. If there are no pending messages to send
// the HTTPSender will wait for the configured polling interval.
type HTTPSender struct {
	SenderCommon

	url                string
	logger             types.Logger
	client             *http.Client
	callbacks          types.Callbacks
	pollingIntervalMs  atomic.Int64
	compressionEnabled bool
	maxMessageSize     int64

	// Headers to send with all requests.
	getHeader func() http.Header

	// Processor to handle received messages.
	receiveProcessor receivedProcessor

	// attestation, when non-nil, verifies inbound responses.
	attestation *attestationState

	// backoffPolicy returns a fresh policy controlling the delay between
	// request retry attempts for each request sequence.
	backoffPolicy types.BackoffPolicyFunc

	// HTTP response status codes that trigger a retry with backoff.
	retryStatusCodes []int
}

// defaultRetryStatusCodes returns the HTTP response status codes that the
// plain-HTTP transport retries by default.
func defaultRetryStatusCodes() []int {
	return []int{http.StatusTooManyRequests, http.StatusServiceUnavailable}
}

// NewHTTPSender creates a new Sender that uses HTTP to send messages
// with default settings.
func NewHTTPSender(logger types.Logger) *HTTPSender {
	h := &HTTPSender{
		SenderCommon:     NewSenderCommon(),
		logger:           logger,
		retryStatusCodes: defaultRetryStatusCodes(),
	}
	h.pollingIntervalMs.Store(defaultPollingIntervalMs)
	h.maxMessageSize = internal.DefaultMaxMessageSize
	// initialize the headers with no additional headers
	h.SetRequestHeader(nil, nil)
	return h
}

// SetHTTPClient sets the HTTP client used to send OpAMP requests.
// It must be called before Run, SetProxy, SetDialContext, or AddTLSConfig.
func (h *HTTPSender) SetHTTPClient(client *http.Client) {
	h.client = client
}

// SetRetryStatusCodes overrides the HTTP response status codes that trigger a
// retry with backoff. A nil argument restores the library defaults; a non-nil
// argument (including an empty slice) fully replaces them.
// Not thread-safe with concurrent Run.
func (h *HTTPSender) SetRetryStatusCodes(codes []int) {
	if codes == nil {
		h.retryStatusCodes = defaultRetryStatusCodes()
		return
	}
	h.retryStatusCodes = codes
}

// SetProxy will force each request to use passed proxy and use the passed headers when making a CONNECT request to the proxy.
// If the proxy has no schema http is used.
// This method is not thread safe and must be called before h.client is used.
func (h *HTTPSender) SetProxy(proxy string, headers http.Header) error {
	proxyURL, err := url.Parse(proxy)
	if err != nil || proxyURL.Scheme == "" || proxyURL.Host == "" { // error or bad URL - try to use http as scheme to resolve
		proxyURL, err = url.Parse("http://" + proxy)
		if err != nil {
			return err
		}
	}
	if proxyURL.Hostname() == "" {
		return url.InvalidHostError(proxy)
	}

	proxyTransport, err := h.cloneTransport()
	if err != nil {
		return err
	}
	proxyTransport.Proxy = http.ProxyURL(proxyURL)
	proxyTransport.ProxyConnectHeader = headers
	h.client.Transport = proxyTransport
	return nil
}

// SetDialContext overrides how the underlying network connection is established,
// e.g. to dial a Unix domain socket.
// This method is not thread safe and must be called before h.client is used.
func (h *HTTPSender) SetDialContext(dialContext func(ctx context.Context, network, addr string) (net.Conn, error)) error {
	if dialContext == nil {
		return nil
	}
	transport, err := h.cloneTransport()
	if err != nil {
		return err
	}
	transport.DialContext = dialContext
	h.client.Transport = transport
	return nil
}

// cloneTransport returns a copy of the client's transport suitable for modification,
// or a fresh transport if none is set. It returns an error if the transport is not
// an *http.Transport, since its settings could not be preserved.
func (h *HTTPSender) cloneTransport() (*http.Transport, error) {
	if h.client.Transport == nil {
		return &http.Transport{}, nil
	}
	transport, ok := h.client.Transport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("unable to coerce client transport as *http.Transport detected type is: %T", h.client.Transport)
	}
	return transport.Clone(), nil
}

// Run starts the processing loop that will perform the HTTP request/response.
// When there are no more messages to send Run will suspend until either there is
// a new message to send or the polling interval elapses.
// Should not be called concurrently with itself. Can be called concurrently with
// modifying NextMessage().
// Run continues until ctx is cancelled.
func (h *HTTPSender) Run(
	ctx context.Context,
	serverURL string,
	callbacks types.Callbacks,
	clientSyncedState *ClientSyncedState,
	packagesStateProvider types.PackagesStateProvider,
	packageSyncMutex *sync.Mutex,
	reporterInterval time.Duration,
	payloadVerifier signing.Verifier,
	tofuEnroller signing.TOFUEnroller,
) {
	h.url = serverURL
	h.callbacks = callbacks
	h.receiveProcessor = newReceivedProcessor(h.logger, callbacks, h, clientSyncedState, packagesStateProvider, packageSyncMutex, reporterInterval)
	if payloadVerifier != nil || tofuEnroller != nil {
		var serverName string
		if parsed, err := url.Parse(h.url); err == nil {
			serverName = parsed.Hostname()
		}
		h.attestation = newAttestationState(payloadVerifier, serverName, tofuEnroller, h.NextMessage().InstanceUid)
	}

	// we need to detect if the redirect was ever set, if not, we want default behaviour
	if callbacks.CheckRedirect != nil {
		h.client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			// viaResp only non-nil for ws client
			return callbacks.CheckRedirect(req, via, nil)
		}
	}

	// Back off after attestation failures rather than retrying at the
	// polling rate against a server that fails verification. A failure streak
	// uses one policy from the configured BackoffPolicy; a successful round
	// trip, or an exhausted policy, ends it.
	var attestBackoff types.BackoffPolicy

	for {
		pollingTimer := time.NewTimer(time.Millisecond * time.Duration(h.pollingIntervalMs.Load()))
		select {
		case <-h.hasPendingMessage:
			// Have something to send. Stop the polling timer and send what we have.
			pollingTimer.Stop()
			if attestationFailed := h.makeOneRequestRoundtrip(ctx); attestationFailed {
				if attestBackoff == nil {
					attestBackoff = h.newBackoffPolicy()
				}
				interval := attestBackoff.NextBackOff()
				if interval < 0 {
					attestBackoff = nil
					h.logger.Errorf(ctx, "Payload trust verification failed, will retry at the polling interval.")
					continue
				}
				h.logger.Errorf(ctx, "Payload trust verification failed, will retry in %v.", interval)
				timer := time.NewTimer(interval)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
			} else {
				attestBackoff = nil
			}

		case <-pollingTimer.C:
			// Polling interval has passed. Force a status update.
			h.NextMessage().Update(func(msg *protobufs.AgentToServer) {})
			// This will make hasPendingMessage channel readable, so we will enter
			// the case above on the next iteration of the loop.
			h.ScheduleSend()

		case <-ctx.Done():
			return
		}
	}
}

// SetRequestHeader sets additional HTTP headers to send with all future requests.
// Should not be called concurrently with any other method.
func (h *HTTPSender) SetRequestHeader(baseHeaders http.Header, headerFunc func(http.Header) http.Header) {
	if baseHeaders == nil {
		baseHeaders = http.Header{}
	}

	if headerFunc == nil {
		headerFunc = func(h http.Header) http.Header {
			return h
		}
	}

	h.getHeader = func() http.Header {
		requestHeader := headerFunc(baseHeaders.Clone())
		requestHeader.Set(headerContentType, contentTypeProtobuf)
		if h.compressionEnabled {
			requestHeader.Set(headerContentEncoding, encodingTypeGZip)
		}

		return requestHeader
	}
}

// makeOneRequestRoundtrip sends a request and receives a response.
// It will retry the request if the server responds with too many
// requests or unavailable status. It returns true if the response failed
// attestation.
func (h *HTTPSender) makeOneRequestRoundtrip(ctx context.Context) bool {
	resp, err := h.sendRequestWithRetries(ctx)
	if err != nil {
		h.logger.Errorf(ctx, "%v", err)
		return false
	}
	if resp == nil {
		// No request was sent and nothing to receive.
		return false
	}
	return h.receiveResponse(ctx, resp)
}

// requestResult represents the outcome of a single HTTP request attempt.
type requestResult struct {
	resp     *http.Response
	err      error
	retry    bool
	interval time.Duration
}

func (h *HTTPSender) sendRequestWithRetries(ctx context.Context) (*http.Response, error) {
	req, err := h.prepareRequest(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			h.logger.Debugf(ctx, "Client is stopped, will not try anymore.")
		} else {
			h.logger.Errorf(ctx, "Failed prepare request (%v), will not try anymore.", err)
		}
		return nil, err
	}
	if req == nil {
		// Nothing to send.
		return nil, nil
	}

	// Repeatedly try requests with a backoff strategy.
	bpolicy := h.newBackoffPolicy()

	interval := time.Duration(0)

	for {
		timer := time.NewTimer(interval)
		next := bpolicy.NextBackOff()
		if next < 0 {
			return nil, errors.New("invalid backoff policy time")
		}
		interval = next

		select {
		case <-timer.C:
			result := h.attemptRequest(ctx, req, interval)

			if !result.retry {
				return result.resp, result.err
			}

			// Update interval if retry was requested with a specific interval.
			if result.interval > 0 {
				interval = result.interval
			}

			// Log and notify about the retryable failure.
			h.logger.Errorf(ctx, "Failed to do HTTP request (%v), will retry", result.err)
			h.callbacks.OnConnectFailed(ctx, result.err)

		case <-ctx.Done():
			h.logger.Debugf(ctx, "Client is stopped, will not try anymore.")
			return nil, ctx.Err()
		}
	}
}

// attemptRequest performs a single HTTP request attempt and returns a result indicating
// whether to retry or return.
func (h *HTTPSender) attemptRequest(ctx context.Context, req *requestWrapper, currentInterval time.Duration) requestResult {
	req.rewind(ctx)
	// Rebuild the headers for every attempt so that HeaderFunc is invoked per
	// request actually sent, allowing time-sensitive values such as short-lived
	// auth tokens to be refreshed on retries.
	req.Header = h.getHeader()
	if req.instanceUID != "" {
		req.Header.Set(headerOpAMPInstanceUID, req.instanceUID)
	}

	resp, err := h.client.Do(req.Request)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			h.logger.Debugf(ctx, "Client is stopped, will not try anymore.")
			return requestResult{resp: nil, err: err, retry: false}
		}
		// other errors are retryable.
		return requestResult{resp: nil, err: err, retry: true}
	}

	// Handle HTTP response status codes.
	if resp.StatusCode == http.StatusOK {
		h.callbacks.OnConnect(ctx)
		return requestResult{resp: resp, err: nil, retry: false}
	}

	if h.isRetryableStatus(resp.StatusCode) {
		retryInterval := recalculateInterval(currentInterval, resp)
		if err := h.discardResponseBody(resp); err != nil {
			return requestResult{resp: nil, err: err, retry: false}
		}
		return requestResult{
			resp:     nil,
			err:      fmt.Errorf("server response code=%d", resp.StatusCode),
			retry:    true,
			interval: retryInterval,
		}
	}

	if err := h.discardResponseBody(resp); err != nil {
		return requestResult{resp: nil, err: err, retry: false}
	}
	return requestResult{
		resp:  nil,
		err:   fmt.Errorf("invalid response from server: %d", resp.StatusCode),
		retry: false,
	}
}

func (h *HTTPSender) isRetryableStatus(code int) bool {
	for _, c := range h.retryStatusCodes {
		if c == code {
			return true
		}
	}
	return false
}

func recalculateInterval(interval time.Duration, resp *http.Response) time.Duration {
	retryAfter := internal.ExtractRetryAfterHeader(resp)
	if retryAfter.Defined && retryAfter.Duration > interval {
		// If the Server suggested connecting later than our interval
		// then honour Server's request, otherwise wait at least
		// as much as we calculated.
		interval = retryAfter.Duration
	}
	return interval
}

func (h *HTTPSender) prepareRequest(ctx context.Context) (*requestWrapper, error) {
	msgToSend := h.nextMessage.PopPending()
	if msgToSend == nil || proto.Equal(msgToSend, &protobufs.AgentToServer{}) {
		// There is no pending message or the message is empty.
		// Nothing to send.
		return nil, nil
	}

	data, err := proto.Marshal(msgToSend)
	if err != nil {
		return nil, err
	}

	if err := internal.CheckSizeLimit(int64(len(data)), h.maxMessageSize, "request body"); err != nil {
		return nil, err
	}

	r, err := http.NewRequestWithContext(ctx, OpAMPPlainHTTPMethod, h.url, nil)
	if err != nil {
		return nil, err
	}
	req := requestWrapper{Request: r}

	if h.compressionEnabled {
		var buf bytes.Buffer
		g := gzip.NewWriter(&buf)
		if _, err = g.Write(data); err != nil {
			h.logger.Errorf(ctx, "Failed to compress message: %v", err)
			return nil, err
		}
		if err = g.Close(); err != nil {
			h.logger.Errorf(ctx, "Failed to close the writer: %v", err)
			return nil, err
		}
		req.bodyReader = bodyReader(buf.Bytes())
	} else {
		req.bodyReader = bodyReader(data)
	}
	// Set GetBody so the standard library can replay the body when following
	// 307/308 redirects (which preserve the request method).
	r.GetBody = func() (io.ReadCloser, error) { return req.bodyReader(), nil }

	if msgToSend.InstanceUid != nil {
		uid, err := uuid.FromBytes(msgToSend.InstanceUid)
		if err != nil {
			return nil, err
		}
		req.instanceUID = uid.String()
	}

	return &req, nil
}

func (h *HTTPSender) responseBodyReader(resp *http.Response) (io.Reader, func(), error) {
	closeBody := func() {
		_ = resp.Body.Close()
	}
	if resp.Header.Get(headerContentEncoding) != encodingTypeGZip {
		return resp.Body, closeBody, nil
	}

	gzipReader, err := gzip.NewReader(resp.Body)
	if err != nil {
		closeBody()
		return nil, func() {}, err
	}
	return gzipReader, func() {
		_ = gzipReader.Close()
		_ = resp.Body.Close()
	}, nil
}

func (h *HTTPSender) readResponseBody(resp *http.Response) ([]byte, error) {
	body, closeBody, err := h.responseBodyReader(resp)
	if err != nil {
		return nil, err
	}
	defer closeBody()

	// Do not drain oversized responses after the limit is hit. Reading to EOF
	// would preserve HTTP/1 keep-alive, but would also let a peer force
	// unbounded network and decompression work after MaxMessageSize is exceeded.
	return internal.ReadAllLimited(body, h.maxMessageSize, "response body")
}

func (h *HTTPSender) discardResponseBody(resp *http.Response) error {
	body, closeBody, err := h.responseBodyReader(resp)
	if err != nil {
		return err
	}
	defer closeBody()

	return internal.CopyDiscardLimited(body, h.maxMessageSize, "response body")
}

// receiveResponse processes a server response, returning true if it failed
// attestation.
func (h *HTTPSender) receiveResponse(ctx context.Context, resp *http.Response) bool {
	msgBytes, err := h.readResponseBody(resp)
	if err != nil {
		h.logger.Errorf(ctx, "cannot read response body: %v", err)
		return false
	}

	// Match SANs against the host that served this response: http.Client
	// follows redirects, and resp.Request is the final request sent.
	if h.attestation != nil && resp.Request != nil && resp.Request.URL != nil {
		h.attestation.SetServerName(resp.Request.URL.Hostname())
	}

	var response protobufs.ServerToAgent
	if err := unwrapServerToAgent(ctx, h.attestation, msgBytes, &response); err != nil {
		// There is no connection to terminate: drop the response and
		// Reset, so the next poll redoes the trust-chain handshake.
		if h.attestation != nil && isAttestationFailure(err) {
			h.logger.Errorf(ctx, "Payload trust verification failed; resetting attestation state: %v", err)
			h.attestation.Reset()
			return true
		}
		h.logger.Errorf(ctx, "cannot unmarshal response: %v", err)
		return false
	}

	h.receiveProcessor.ProcessReceivedMessage(ctx, &response)
	return false
}

func (h *HTTPSender) SetHeartbeatInterval(duration time.Duration) error {
	if duration <= 0 {
		return errors.New("heartbeat interval for httpclient must be greater than zero")
	}

	if duration != 0 {
		h.SetPollingInterval(duration)
	}

	return nil
}

// SetPollingInterval sets the interval between polling. Has effect starting from the
// next polling cycle.
func (h *HTTPSender) SetPollingInterval(duration time.Duration) {
	h.pollingIntervalMs.Store(duration.Milliseconds())
}

// EnableCompression enables compression for the sender.
// Should not be called concurrently with Run.
func (h *HTTPSender) EnableCompression() {
	h.compressionEnabled = true
}

// newBackoffPolicy returns a fresh policy for a retry sequence.
func (h *HTTPSender) newBackoffPolicy() types.BackoffPolicy {
	if h.backoffPolicy != nil {
		return h.backoffPolicy()
	}
	b := backoff.NewExponentialBackOff()
	b.MaxElapsedTime = 0
	return b
}

// SetBackoffPolicy sets the factory that produces a fresh backoff policy for
// each retry sequence: request retries and attestation failure streaks.
func (h *HTTPSender) SetBackoffPolicy(p types.BackoffPolicyFunc) {
	h.backoffPolicy = p
}

func (h *HTTPSender) SetMaxMessageSize(maxMessageSize int64) {
	h.maxMessageSize = internal.ResolveMaxMessageSize(maxMessageSize)
}

// AddTLSConfig sets the TLS configuration on the client's transport.
// This method is not thread safe and must be called before h.client is used.
func (h *HTTPSender) AddTLSConfig(config *tls.Config) error {
	if config == nil {
		return nil
	}
	tlsTransport, err := h.cloneTransport()
	if err != nil {
		return err
	}
	tlsTransport.TLSClientConfig = config
	h.client.Transport = tlsTransport
	return nil
}
