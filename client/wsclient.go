package client

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/coder/websocket"

	dialer "github.com/elastic/proxy-connect-dialer-go"

	"github.com/open-telemetry/opamp-go/client/internal"
	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
)

const (
	defaultShutdownTimeout = 5 * time.Second

	// defaultHandshakeTimeout bounds the WebSocket opening handshake.
	defaultHandshakeTimeout = 45 * time.Second
)

var _ OpAMPClient = (*wsClient)(nil)

// wsClient is an OpAMP Client implementation for WebSocket transport.
// See specification: https://github.com/open-telemetry/opamp-spec/blob/main/specification.md#websocket-transport
type wsClient struct {
	common internal.ClientCommon

	// OpAMP Server URL.
	url *url.URL

	// HTTP request headers to use when connecting to OpAMP Server.
	getHeader func() http.Header

	// HTTP transport and options used to dial the WebSocket, and the
	// resulting connection.
	transport        *http.Transport
	dialOptions      websocket.DialOptions
	conn             *websocket.Conn
	connTransport    net.Conn
	sendClose        func() error
	checkCompression func(uint64) error
	connMutex        sync.RWMutex

	// proxyFromEnvironment selects the proxy when ProxyURL is not set.
	// This field is currently only modified during testing.
	proxyFromEnvironment func(*http.Request) (*url.URL, error)

	// The sender is responsible for sending portion of the OpAMP protocol.
	sender *internal.WSSender

	// Max size of received OpAMP WebSocket messages after decompression.
	maxMessageSize int64

	// last non-nil internal error that was encountered in the conn retry loop,
	// currently used only for testing.
	lastInternalErr atomic.Pointer[error]

	// Network connection timeout used for the WebSocket closing handshake.
	// This field is currently only modified during testing.
	connShutdownTimeout time.Duration

	// responseChain is used for the "via" argument in CheckRedirect.
	// It is appended to with every redirect followed, and zeroed on a successful
	// connection. responseChain should only be referred to by the goroutine that
	// runs tryConnectOnce and its synchronous callees.
	responseChain []*http.Response

	// backoffPolicy returns a fresh policy controlling the delay between
	// connection retry attempts for each connect sequence.
	backoffPolicy types.BackoffPolicyFunc
}

// NewWebSocket creates a new OpAMP Client that uses WebSocket transport.
func NewWebSocket(logger types.Logger) *wsClient {
	if logger == nil {
		logger = &sharedinternal.NopLogger{}
	}

	sender := internal.NewSender(logger)
	w := &wsClient{
		common:               internal.NewClientCommon(logger, sender),
		sender:               sender,
		connShutdownTimeout:  defaultShutdownTimeout,
		proxyFromEnvironment: http.ProxyFromEnvironment,
	}
	return w
}

func (c *wsClient) Start(ctx context.Context, settings types.StartSettings) error {
	if err := c.common.PrepareStart(ctx, settings); err != nil {
		return err
	}

	// Prepare connection settings.
	c.transport = newWSTransport()

	if settings.ProxyURL != "" {
		if err := c.useProxy(settings.ProxyURL, settings.ProxyHeaders, settings.TLSConfig); err != nil {
			return err
		}
	}

	var err error
	c.url, err = url.Parse(settings.OpAMPServerURL)
	if err != nil {
		return err
	}

	c.maxMessageSize = sharedinternal.ResolveMaxMessageSize(settings.MaxMessageSize)
	c.sender.SetMaxMessageSize(settings.MaxMessageSize)

	if settings.TLSConfig != nil {
		c.url.Scheme = "wss"
		// The WebSocket upgrade uses HTTP/1.1. Preserve that ALPN offer
		// when the caller configured it.
		tlsConfig := settings.TLSConfig.Clone()
		tlsConfig.NextProtos = nil
		if slices.Contains(settings.TLSConfig.NextProtos, "http/1.1") {
			tlsConfig.NextProtos = []string{"http/1.1"}
		}
		c.transport.TLSClientConfig = tlsConfig
	}

	// Allow the caller to override how the underlying network connection is
	// established, e.g. to dial a Unix domain socket. PrepareStart rejects
	// combining this with ProxyURL, so this cannot clash with the
	// DialContext that useProxy installs.
	if settings.DialContext != nil {
		c.transport.DialContext = settings.DialContext
	}
	if settings.ProxyURL == "" {
		c.useEnvironmentProxy()
	}
	c.transport.DialContext = dialWithTimeout(c.transport.DialContext, defaultHandshakeTimeout)

	c.dialOptions = websocket.DialOptions{
		HTTPClient: &http.Client{
			Transport: wsOpeningTransport{c.transport},
			// Handle redirects in tryConnectOnce so CheckRedirect is consulted
			// and the new location is used for subsequent connection attempts.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if settings.EnableCompression {
		c.dialOptions.CompressionMode = websocket.CompressionNoContextTakeover
	}

	headerFunc := settings.HeaderFunc
	if headerFunc == nil {
		headerFunc = func(h http.Header) http.Header {
			return h
		}
	}

	baseHeader := settings.Header
	if baseHeader == nil {
		baseHeader = http.Header{}
	}

	c.getHeader = func() http.Header {
		return headerFunc(baseHeader.Clone())
	}

	c.backoffPolicy = settings.BackoffPolicy

	c.common.StartConnectAndRun(c.runUntilStopped)

	return nil
}

func (c *wsClient) Stop(ctx context.Context) error {
	c.scheduleAgentDisconnect()
	return c.common.Stop(ctx)
}

func (c *wsClient) scheduleAgentDisconnect() {
	// AgentDisconnect MUST be set in the last AgentToServer message sent from the Client to the Server.
	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.AgentDisconnect = &protobufs.AgentDisconnect{}
		},
	)
	c.sender.ScheduleSend()
}

func (c *wsClient) AgentDescription() *protobufs.AgentDescription {
	return c.common.AgentDescription()
}

func (c *wsClient) SetAgentDescription(descr *protobufs.AgentDescription) error {
	return c.common.SetAgentDescription(descr)
}

func (c *wsClient) RequestConnectionSettings(request *protobufs.ConnectionSettingsRequest) error {
	return c.common.RequestConnectionSettings(request)
}

func (c *wsClient) SetHealth(health *protobufs.ComponentHealth) error {
	return c.common.SetHealth(health)
}

func (c *wsClient) UpdateEffectiveConfig(ctx context.Context) error {
	return c.common.UpdateEffectiveConfig(ctx)
}

func (c *wsClient) SetRemoteConfigStatus(status *protobufs.RemoteConfigStatus) error {
	return c.common.SetRemoteConfigStatus(status)
}

// SetConnectionSettingsStatus sets the current ConnectionSettingsStatus and sends
// it to the Server. Must be called after processing connection settings offers to
// report APPLIED or FAILED status.
func (c *wsClient) SetConnectionSettingsStatus(status *protobufs.ConnectionSettingsStatus) error {
	return c.common.SetConnectionSettingsStatus(status)
}

func (c *wsClient) SetPackageStatuses(statuses *protobufs.PackageStatuses) error {
	return c.common.SetPackageStatuses(statuses)
}

func (c *wsClient) SetCustomCapabilities(customCapabilities *protobufs.CustomCapabilities) error {
	return c.common.SetCustomCapabilities(customCapabilities)
}

func (c *wsClient) SetFlags(flags protobufs.AgentToServerFlags) {
	c.common.SetFlags(flags)
}

func (c *wsClient) SendCustomMessage(message *protobufs.CustomMessage) (messageSendingChannel chan struct{}, err error) {
	return c.common.SendCustomMessage(message)
}

// SetAvailableComponents implements OpAMPClient.SetAvailableComponents
func (c *wsClient) SetAvailableComponents(components *protobufs.AvailableComponents) error {
	return c.common.SetAvailableComponents(components)
}

// SetCapabilities implements OpAMPClient.
func (c *wsClient) SetCapabilities(capabilities *protobufs.AgentCapabilities) error {
	return c.common.SetCapabilities(capabilities)
}

func viaReq(resps []*http.Response) []*http.Request {
	reqs := make([]*http.Request, 0, len(resps))
	for _, resp := range resps {
		reqs = append(reqs, resp.Request)
	}
	return reqs
}

// handleRedirect checks a failed websocket upgrade response for a 3xx response
// and a Location header. If found, it sets the URL to the location found in the
// header so that it is tried on the next retry, instead of the current URL.
func (c *wsClient) handleRedirect(ctx context.Context, resp *http.Response) error {
	// append to the responseChain so that subsequent redirects will have access
	c.responseChain = append(c.responseChain, resp)

	// very liberal handling of 3xx that largely ignores HTTP semantics
	redirect, err := resp.Location()
	if err != nil {
		c.common.Logger.Errorf(ctx, "%d redirect, but no valid location: %s", resp.StatusCode, err)
		return err
	}

	// It's slightly tricky to make CheckRedirect work. The WS HTTP request is
	// formed within the websocket library. To work around that, copy the
	// previous request, available in the response, and set the URL to the new
	// location. It should then result in the same URL that the websocket
	// library will form.
	nextRequest := resp.Request.Clone(ctx)
	nextRequest.URL = redirect

	// if CheckRedirect results in an error, it gets returned, terminating
	// redirection. As with stdlib, the error is wrapped in url.Error.
	if c.common.Callbacks.CheckRedirect != nil {
		if err := c.common.Callbacks.CheckRedirect(nextRequest, viaReq(c.responseChain), c.responseChain); err != nil {
			return &url.Error{
				Op:  "Get",
				URL: nextRequest.URL.String(),
				Err: err,
			}
		}
	}

	// rewrite the scheme for the sake of tolerance
	if redirect.Scheme == "http" {
		redirect.Scheme = "ws"
	} else if redirect.Scheme == "https" {
		redirect.Scheme = "wss"
	}
	c.common.Logger.Debugf(ctx, "%d redirect to %s", resp.StatusCode, redirect)

	// Set the URL to the redirect, so that it connects to it on the
	// next cycle.
	c.url = redirect

	return nil
}

// Try to connect once. Returns an error if connection fails and optional retryAfter
// duration to indicate to the caller to retry after the specified time as instructed
// by the Server.
func (c *wsClient) tryConnectOnce(ctx context.Context) (retryAfter sharedinternal.OptionalDuration, err error) {
	var resp *http.Response
	var redirecting bool
	defer func() {
		if err != nil && !redirecting {
			c.responseChain = nil
			if !c.common.IsStopping() {
				c.common.Callbacks.OnConnectFailed(ctx, err)
			}
		}
	}()
	dialOptions := c.dialOptions
	dialOptions.HTTPHeader = c.getHeader()
	if c.url.User != nil {
		return sharedinternal.OptionalDuration{}, errors.New("websocket: user name and password are not allowed in websocket URL")
	}
	dialOptions.HTTPHeader, dialOptions.Subprotocols = websocketSubprotocols(dialOptions.HTTPHeader)
	// The HTTP client ignores a Host entry in the header map. Honor it, as
	// gorilla/websocket did, e.g. for virtual hosting behind an IP address.
	dialOptions.Host = dialOptions.HTTPHeader.Get("Host")

	// Capture the close writer for this upgrade without changing the shared
	// HTTP client or discarding its transport and redirect policy.
	baseClient := dialOptions.HTTPClient
	if baseClient == nil {
		baseClient = http.DefaultClient
	}
	httpClient := *baseClient
	transport := httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	var sendClose func() error
	var checkCompression func(uint64) error
	httpClient.Transport = sharedinternal.WSUpgradeTransport{
		RoundTripper: transport,
		OnUpgrade: func(closeFrame func() error, checkMessage func(uint64) error) {
			sendClose, checkCompression = closeFrame, checkMessage
		},
		ValidateCompression: dialOptions.CompressionMode == websocket.CompressionNoContextTakeover,
		MaxMessageSize:      c.maxMessageSize,
	}
	dialOptions.HTTPClient = &httpClient

	dialCtx, cancelDial := context.WithTimeout(ctx, defaultHandshakeTimeout)
	defer cancelDial()
	dialCtx = context.WithValue(dialCtx, dialTargetKey{}, handshakeURL(c.url))
	opening := &wsOpeningAttempt{}
	dialCtx = context.WithValue(dialCtx, wsOpeningAttemptKey{}, opening)
	openingClosed := make(chan struct{})
	stopOpeningWatch := context.AfterFunc(dialCtx, func() {
		opening.close()
		close(openingClosed)
	})
	conn, resp, err := websocket.Dial(dialCtx, c.url.String(), &dialOptions)
	if !stopOpeningWatch() {
		<-openingClosed
	}
	if ctxErr := dialCtx.Err(); ctxErr != nil {
		if conn != nil {
			_ = conn.CloseNow()
		}
		err = ctxErr
	}
	if err != nil {
		if !c.common.IsStopping() {
			c.common.Callbacks.OnConnectFailed(ctx, err)
		}
		if resp != nil {
			duration := sharedinternal.ExtractRetryAfterHeader(resp)
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				redirecting = true
				if err := c.handleRedirect(ctx, resp); err != nil {
					return duration, err
				}
			} else {
				c.common.Logger.Errorf(ctx, "Server responded with status=%v", resp.Status)
			}
			return duration, err
		}
		return sharedinternal.OptionalDuration{Defined: false}, err
	}

	// Successfully connected.
	conn.SetReadLimit(sharedinternal.WSReadLimit(c.maxMessageSize))
	c.connMutex.Lock()
	c.conn = conn
	c.sendClose = sendClose
	c.checkCompression = checkCompression
	c.connTransport = opening.socket
	c.connMutex.Unlock()
	c.common.Callbacks.OnConnect(ctx)

	return sharedinternal.OptionalDuration{Defined: false}, nil
}

// websocketSubprotocols transfers an offer from Header or HeaderFunc to the
// dialer options so it can also validate the server's selection.
func websocketSubprotocols(header http.Header) (http.Header, []string) {
	var protocols []string
	for name, values := range header {
		if !strings.EqualFold(name, "Sec-WebSocket-Protocol") {
			continue
		}
		for _, value := range values {
			for token := range strings.SplitSeq(value, ",") {
				if token = strings.TrimSpace(token); token != "" {
					protocols = append(protocols, token)
				}
			}
		}
	}
	if len(protocols) == 0 {
		return header, nil
	}
	header = header.Clone()
	for name := range header {
		if strings.EqualFold(name, "Sec-WebSocket-Protocol") {
			delete(header, name)
		}
	}
	return header, protocols
}

// newBackoffPolicy returns a fresh policy for a retry sequence.
func (c *wsClient) newBackoffPolicy() types.BackoffPolicy {
	if c.backoffPolicy != nil {
		return c.backoffPolicy()
	}
	b := backoff.NewExponentialBackOff()
	b.MaxElapsedTime = 0
	return b
}

// ensureConnected retries until connected, waiting delay first and bpolicy's
// intervals between failures. On success it returns the next interval it
// already drew from bpolicy. If the policy runs out, it still waits the
// interval already scheduled, then returns an error; it also returns an error
// if ctx is cancelled.
func (c *wsClient) ensureConnected(ctx context.Context, bpolicy types.BackoffPolicy, delay time.Duration) (time.Duration, error) {
	interval := delay

	for {
		next := bpolicy.NextBackOff()
		timer := time.NewTimer(interval)
		interval = next

		select {
		case <-timer.C:
			{
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				if next < 0 {
					// Honor the scheduled delay before ending the sequence.
					err := errors.New("invalid backoff policy time")
					c.lastInternalErr.Store(&err)
					return 0, err
				}
				if retryAfter, err := c.tryConnectOnce(ctx); err != nil {
					c.lastInternalErr.Store(&err)
					if errors.Is(err, context.Canceled) {
						c.common.Logger.Debugf(ctx, "Client is stopped, will not try anymore.")
						return 0, err
					} else {
						c.common.Logger.Errorf(ctx, "Connection failed (%v), will retry.", err)
					}
					// Retry again a bit later.

					if retryAfter.Defined && retryAfter.Duration > interval {
						// If the Server suggested connecting later than our interval
						// then honour Server's request, otherwise wait at least
						// as much as we calculated.
						interval = retryAfter.Duration
					}

					continue
				}
				// Connected successfully.
				return interval, nil
			}

		case <-ctx.Done():
			c.common.Logger.Debugf(ctx, "Client is stopped, will not try anymore.")
			timer.Stop()
			return 0, ctx.Err()
		}
	}
}

// runOneCycle performs the following actions:
//  1. connect (try until succeeds).
//  2. send first status report or the next message if sendFirstMessage is false.
//  3. start the sender to wait for scheduled messages and send them to the server.
//  4. start the receiver to receive and process messages until an error happens.
//  5. wait until both the sender and receiver are stopped.
//
// runOneCycle will close the connection it created before it return.
//
// When Stop() is called (ctx is cancelled, isStopping is set), wsClient will shutdown gracefully:
//  1. sender will be cancelled by the ctx, send the close message to server and return the error via sender.Err().
//  2. runOneCycle will handle that error and wait for the close message from server until timeout.
//
// The returned cycleResult says how the cycle ended, for reconnect backoff.
func (c *wsClient) runOneCycle(ctx context.Context, sendFirstMessage bool, bpolicy types.BackoffPolicy, delay time.Duration) (res cycleResult) {
	next, err := c.ensureConnected(ctx, bpolicy, delay)
	if err != nil {
		// Can't connect, so can't move forward: we are being stopped, or the
		// backoff policy ran out.
		return
	}
	res.nextDelay = next
	// Close the underlying connection.
	defer c.conn.CloseNow()

	if c.common.IsStopping() {
		return
	}

	if sendFirstMessage {
		// Prepare the first status report with full agent state.
		err := c.common.PrepareFirstMessage(ctx)
		if err != nil {
			c.common.Logger.Errorf(ctx, "cannot prepare the first message:%v", err)
			return
		}
	} else {
		// Send the next message even if it is empty
		c.sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {})
	}

	// Keep the receiver live when the sender is canceled so it can process
	// queued messages and the peer's Close during the shutdown grace period.
	senderCtx, stopSender := context.WithCancel(ctx)
	defer stopSender()
	receiverCtx, stopReceiver := context.WithCancel(context.Background())
	defer stopReceiver()

	// Use a single grace period for pending writes and the closing handshake.
	// Close the underlying socket at its deadline to interrupt blocked reads
	// and writes, including a peer that stops sending partway through a frame.
	socket := c.connTransport
	shutdownDone := make(chan struct{})
	shutdownTimedOut := make(chan struct{})
	stopShutdownWatch := context.AfterFunc(senderCtx, func() {
		timer := time.NewTimer(c.connShutdownTimeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			// Classify a read interrupted by the local timeout as cancellation.
			stopReceiver()
			if socket != nil {
				_ = socket.Close()
			}
			close(shutdownTimedOut)
		case <-shutdownDone:
		}
	})
	defer func() {
		stopShutdownWatch()
		close(shutdownDone)
	}()

	// Connected successfully. Start the sender. This will also send the first
	// message.
	if err := c.sender.Start(senderCtx, c.conn, c.sendClose); err != nil {
		c.common.Logger.Errorf(senderCtx, "Failed to send message after connection: %v", err)
		// We could not send the report, the only thing we can do is start over.
		res.connectionFailed = c.common.PayloadTrustEnabled()
		return
	}
	// First status report sent. Now loop to receive and process messages.
	payloadVerifier, tofuEnroller := c.common.PayloadTrust()
	r := internal.NewWSReceiver(
		c.common.Logger,
		c.common.Callbacks,
		c.conn,
		c.maxMessageSize,
		c.sender,
		&c.common.ClientSyncedState,
		c.common.PackagesStateProvider,
		&c.common.PackageSyncMutex,
		c.common.DownloadReporterInterval,
		payloadVerifier,
		c.url.String(),
		tofuEnroller,
	)
	r.SetCompressionCheck(c.checkCompression)

	r.Start(receiverCtx, func() {
		c.scheduleAgentDisconnect()
		stopSender()
	})

	select {
	case <-c.sender.IsStopped():
		stopSender()
		// sender will send close message to initiate the close handshake
		if err := c.sender.StoppingErr(); err != nil {
			c.common.Logger.Debugf(ctx, "Error stopping the sender: %v", err)

			// The sender saw the broken connection before the receiver.
			if c.common.PayloadTrustEnabled() {
				res.connectionFailed = true
			}

			stopReceiver()
			<-r.IsStopped()
			res.attested = r.WasAttested()
			break
		}

		c.common.Logger.Debugf(ctx, "Waiting for receiver to stop.")
		select {
		case <-r.IsStopped():
			c.common.Logger.Debugf(ctx, "Receiver stopped.")
		case <-shutdownTimedOut:
			c.common.Logger.Debugf(ctx, "Timeout waiting for receiver to stop.")
			<-r.IsStopped()
		}
		res.attested = r.WasAttested()
	case <-r.IsStopped():
		stopSender()
		<-c.sender.IsStopped()
		res.attestationFailed = r.WasAttestationFailure()
		res.connectionFailed = r.WasConnectionError()
		res.attested = r.WasAttested()
	}
	res.retryAfter = r.RetryAfter()
	return
}

// cycleResult describes how a runOneCycle call ended.
type cycleResult struct {
	attestationFailed bool
	connectionFailed  bool
	attested          bool
	nextDelay         time.Duration // next interval of the retry sequence
	retryAfter        time.Duration // server-requested delay (RetryInfo), if any
}

func (c *wsClient) runUntilStopped(ctx context.Context) {
	// Iterates until we detect that the client is stopping.
	sendFirstMessage := true

	// One backoff policy spans a retry sequence: dial failures and, with
	// payload trust enabled, post-dial failures advance the same curve. A
	// productive or attested cycle ends the sequence.
	var bpolicy types.BackoffPolicy
	var delay time.Duration

	for {
		if c.common.IsStopping() {
			return
		}
		if bpolicy == nil {
			bpolicy = c.newBackoffPolicy()
		}

		res := c.runOneCycle(ctx, sendFirstMessage, bpolicy, delay)
		failed := res.attestationFailed || res.connectionFailed
		if res.attested || !failed {
			// A server that attested ends any earlier failure streak. So
			// does an exhausted policy, after its last interval.
			bpolicy, delay = nil, 0
		}
		if failed {
			if bpolicy == nil {
				bpolicy = c.newBackoffPolicy()
				delay = bpolicy.NextBackOff()
			} else {
				delay = res.nextDelay
			}
			reason := "Connection closed abnormally"
			if res.attestationFailed {
				reason = "Payload trust verification failed"
			}
			if delay < 0 {
				// The policy is exhausted: end the sequence and retry now.
				bpolicy, delay = nil, 0
				c.common.Logger.Errorf(ctx, "%s, will retry now.", reason)
			} else {
				c.common.Logger.Errorf(ctx, "%s, will retry in %v.", reason, delay)
			}
		}
		if res.retryAfter > delay {
			// Honor a server's throttling request (RetryInfo).
			delay = res.retryAfter
		}

		sendFirstMessage = false
	}
}

// newWSTransport returns the HTTP transport used for the WebSocket opening
// handshake. It does not derive from http.DefaultTransport: an application may
// have replaced that with a RoundTripper of another type, or set dial hooks on
// it that would bypass the client's proxy and TLS settings. The settings
// disable HTTP/2 and keep each HTTP handshake on its own connection.
func newWSTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   defaultHandshakeTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		// A non-nil, empty map disables HTTP/2.
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
}

// dialWithTimeout returns a dial function that calls dial, or a default
// net.Dialer if dial is nil, with a context that times out after timeout.
//
// Register the socket for the opening handshake and its closing watchdog.
func dialWithTimeout(dial func(ctx context.Context, network, addr string) (net.Conn, error), timeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := dial(ctx, network, addr)
		if err == nil && conn != nil {
			if err := recordWSOpeningSocket(ctx, conn); err != nil {
				return nil, err
			}
		}
		return conn, err
	}
}

// dialTargetKey is the context key under which tryConnectOnce passes the URL
// of the opening handshake, as returned by handshakeURL, to the transport's
// DialContext.
type dialTargetKey struct{}

// handshakeURL returns u with a ws or wss scheme replaced by http or https,
// the URL that the opening handshake is sent to.
func handshakeURL(u *url.URL) *url.URL {
	h := *u
	switch strings.ToLower(h.Scheme) {
	case "ws":
		h.Scheme = "http"
	case "wss":
		h.Scheme = "https"
	}
	return &h
}

// isConnectProxy reports whether connections are tunneled through the proxy
// with a CONNECT request.
func isConnectProxy(proxyURL *url.URL) bool {
	return strings.EqualFold(proxyURL.Scheme, "http") || strings.EqualFold(proxyURL.Scheme, "https")
}

// dialContextFunc adapts a dial function to the dialer interfaces of
// github.com/elastic/proxy-connect-dialer-go.
type dialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialContextFunc) Dial(network, addr string) (net.Conn, error) {
	return f(context.Background(), network, addr)
}

func (f dialContextFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

// newProxyConnectDial returns a dial function that connects through the HTTP
// or HTTPS proxy at proxyURL with a CONNECT request, reaching the proxy with
// forward.
//
// The proxy dialer uses its context only to connect to the proxy, so the
// connection to the proxy gets the context's deadline, as with
// gorilla/websocket, until the tunnel is established: a proxy that accepts the
// connection but never answers cannot block the dial forever.
func newProxyConnectDial(proxyURL *url.URL, forward dialContextFunc, opts ...dialer.Option) (dialContextFunc, error) {
	withDeadline := dialContextFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := forward(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if err := recordWSOpeningSocket(ctx, conn); err != nil {
			return nil, err
		}
		if deadline, ok := ctx.Deadline(); ok {
			if err := conn.SetDeadline(deadline); err != nil {
				_ = conn.Close()
				return nil, err
			}
		}
		return conn, nil
	})
	proxyDialer, err := dialer.NewProxyConnectDialer(proxyURL, withDeadline, opts...)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := proxyDialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		// The tunnel is established; the opening handshake and the WebSocket
		// connection set their own deadlines.
		if err := conn.SetDeadline(time.Time{}); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}, nil
}

// newDefaultProxyDial uses standard proxy ports and preserves Gorilla's URL
// authentication for environment proxies and explicit proxies without custom
// CONNECT headers. For HTTPS the dialer uses the proxy hostname and system roots.
func newDefaultProxyDial(proxyURL *url.URL, forward dialContextFunc) (dialContextFunc, error) {
	proxy := *proxyURL
	if proxy.Port() == "" {
		port := "80"
		if strings.EqualFold(proxy.Scheme, "https") {
			port = "443"
		}
		proxy.Host = net.JoinHostPort(proxy.Hostname(), port)
	}
	var opts []dialer.Option
	if user := proxy.User; user != nil {
		proxy.User = nil
		if password, ok := user.Password(); ok {
			credentials := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + password))
			opts = append(opts, dialer.WithProxyConnectHeaders(http.Header{
				"Proxy-Authorization": []string{"Basic " + credentials},
			}))
		}
	}
	return newProxyConnectDial(&proxy, forward, opts...)
}

// useEnvironmentProxy makes the transport use the proxy that
// c.proxyFromEnvironment selects for each connection attempt, as
// gorilla/websocket did. As with an explicit ProxyURL, HTTP and HTTPS proxies
// are always used through a CONNECT tunnel: for ws:// URLs the HTTP transport
// would otherwise send the opening handshake to the proxy as a regular
// request, which proxies that only allow CONNECT reject. Other proxies, such
// as SOCKS5, are left to the transport.
//
// This method is not thread safe and must be called before c.transport is used.
func (c *wsClient) useEnvironmentProxy() {
	proxyFunc := c.proxyFromEnvironment
	c.transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if target, ok := req.Context().Value(dialTargetKey{}).(*url.URL); ok {
			// NewClientConn supplies a synthetic request without the target
			// port. Proxy selection must honor the original URL and NO_PROXY.
			proxyRequest := *req
			proxyRequest.URL = target
			req = &proxyRequest
		}
		proxyURL, err := proxyFunc(req)
		if err != nil || proxyURL == nil || isConnectProxy(proxyURL) {
			// A CONNECT proxy is used by DialContext instead.
			return nil, err
		}
		return proxyURL, nil
	}

	var forward dialContextFunc = c.transport.DialContext
	if forward == nil {
		forward = (&net.Dialer{}).DialContext
	}
	c.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		target, _ := ctx.Value(dialTargetKey{}).(*url.URL)
		if target == nil {
			return forward(ctx, network, addr)
		}
		proxyURL, err := proxyFunc(&http.Request{URL: target})
		if err != nil {
			return nil, err
		}
		if proxyURL == nil || !isConnectProxy(proxyURL) {
			return forward(ctx, network, addr)
		}
		c.common.Logger.Debugf(ctx, "Connecting to %s through proxy %s://%s", addr, proxyURL.Scheme, proxyURL.Host)
		proxyDial, err := newDefaultProxyDial(proxyURL, forward)
		if err != nil {
			return nil, err
		}
		return proxyDial(ctx, network, addr)
	}
}

// useProxy sets the websocket transport to use the passed proxy URL.
// If the proxy has no schema http is used.
// This method is not thread safe and must be called before c.transport is used.
func (c *wsClient) useProxy(proxy string, headers http.Header, cfg *tls.Config) error {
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

	// Clear previous settings
	c.transport.Proxy = nil
	c.transport.DialContext = nil

	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https":
		// Always tunnel through the proxy with a CONNECT request, also for
		// plain ws:// URLs, which the HTTP transport would otherwise send to
		// the proxy as a regular request. The transport performs the TLS
		// handshake with the Server over the tunnel for wss:// URLs.
		var proxyDial dialContextFunc
		forward := (&net.Dialer{}).DialContext
		if len(headers) == 0 {
			proxyDial, err = newDefaultProxyDial(proxyURL, forward)
		} else {
			opts := []dialer.Option{dialer.WithProxyConnectHeaders(headers)}
			if strings.EqualFold(proxyURL.Scheme, "https") {
				// Explicit HTTPS proxies with custom headers historically use
				// the configured TLS settings for the proxy connection.
				opts = append(opts, dialer.WithTLS(cfg))
			}
			proxyDial, err = newProxyConnectDial(proxyURL, forward, opts...)
		}
		if err != nil {
			return err
		}
		c.transport.DialContext = proxyDial
	default: // catches socks5
		c.transport.Proxy = http.ProxyURL(proxyURL)
	}
	return nil
}
