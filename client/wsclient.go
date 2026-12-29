package client

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/gorilla/websocket"

	dialer "github.com/elastic/proxy-connect-dialer-go"

	"github.com/open-telemetry/opamp-go/client/internal"
	"github.com/open-telemetry/opamp-go/client/types"
	sharedinternal "github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
)

const (
	defaultShutdownTimeout = 5 * time.Second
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

	// Websocket dialer and connection.
	dialer    websocket.Dialer
	conn      *websocket.Conn
	connMutex sync.RWMutex

	// The sender is responsible for sending portion of the OpAMP protocol.
	sender *internal.WSSender

	// Whether Callbacks.OnOtherAgentMessage is set, which SendRawMessage needs.
	hasOtherAgentCallback atomic.Bool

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
		common:              internal.NewClientCommon(logger, sender),
		sender:              sender,
		connShutdownTimeout: defaultShutdownTimeout,
	}
	return w
}

func (c *wsClient) Start(ctx context.Context, settings types.StartSettings) error {
	if err := c.common.PrepareStart(ctx, settings); err != nil {
		return err
	}
	c.sender.SetOnMessageSent(c.common.Callbacks.OnMessageSent)

	// Prepare connection settings.
	c.dialer = *websocket.DefaultDialer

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

	c.dialer.EnableCompression = settings.EnableCompression
	c.maxMessageSize = sharedinternal.ResolveMaxMessageSize(settings.MaxMessageSize)
	c.sender.SetMaxMessageSize(settings.MaxMessageSize)

	if settings.TLSConfig != nil {
		c.url.Scheme = "wss"
	}
	c.dialer.TLSClientConfig = settings.TLSConfig

	// Allow the caller to override how the underlying network connection is
	// established, e.g. to dial a Unix domain socket. PrepareStart rejects
	// combining this with ProxyURL, so this cannot clash with the
	// NetDialContext that useProxy installs.
	if settings.DialContext != nil {
		c.dialer.NetDialContext = settings.DialContext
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

	c.hasOtherAgentCallback.Store(settings.Callbacks.OnOtherAgentMessage != nil)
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

// SendRawMessage sends msg, a message of another agent, as it is on the client's
// connection. It is for a proxy that serves other agents over this connection; the Server's
// messages for them go to Callbacks.OnOtherAgentMessage. The client does not change msg or
// its own state.
//
// msg must carry the agent's instance uid, and the client must be started with
// Callbacks.OnOtherAgentMessage. Otherwise SendRawMessage returns an error, because the
// Server's reply would be processed as the client's own.
//
// msg is written by the goroutine that writes the client's own messages. On each
// connection, that goroutine starts after the client's first message. SendRawMessage
// returns when msg is taken for writing, or with ctx.Err() if ctx ends first. While the
// client is not connected, including after Stop, it waits. Like the client's own messages,
// msg can be lost if the connection drops; the Server then sees a gap in the agent's
// sequence numbers and asks the agent for its full state.
//
// msg is encoded after SendRawMessage returns, so the caller must not modify it afterwards.
// Do not call SendRawMessage from inside a callback: the client cannot connect, reconnect
// or stop until the callback returns, so the call can wait for ever. Send from another
// goroutine.
func (c *wsClient) SendRawMessage(ctx context.Context, msg *protobufs.AgentToServer) error {
	if len(msg.GetInstanceUid()) == 0 {
		return errors.New("SendRawMessage: msg has no instance uid")
	}
	if !c.hasOtherAgentCallback.Load() {
		return errors.New("SendRawMessage: the client is not started with Callbacks.OnOtherAgentMessage")
	}
	return c.sender.SendRaw(ctx, msg)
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
	conn, resp, err := c.dialer.DialContext(ctx, c.url.String(), c.getHeader())
	if err != nil {
		if resp != nil {
			duration := sharedinternal.ExtractRetryAfterHeader(resp)
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				if err := c.handleRedirect(ctx, resp); err != nil {
					return duration, err
				}
				redirecting = true
			} else {
				c.common.Logger.Errorf(ctx, "Server responded with status=%v", resp.Status)
			}
			return duration, err
		}
		return sharedinternal.OptionalDuration{Defined: false}, err
	}

	// Successfully connected.
	if c.maxMessageSize >= 0 {
		conn.SetReadLimit(c.maxMessageSize)
	}
	c.connMutex.Lock()
	c.conn = conn
	c.connMutex.Unlock()
	c.common.Callbacks.OnConnect(ctx)

	return sharedinternal.OptionalDuration{Defined: false}, nil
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
	defer c.conn.Close()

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

	// Create a cancellable context for background processors.
	senderCtx, stopSender := context.WithCancel(ctx)
	defer stopSender()

	// Connected successfully. Start the sender. This will also send the first
	// message.
	if err := c.sender.Start(senderCtx, c.conn); err != nil {
		c.common.Logger.Errorf(senderCtx, "Failed to send message after connection: %v", err)
		if !c.common.IsStopping() {
			c.common.Callbacks.OnDisconnect(ctx, err)
		}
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
		c.sender,
		&c.common.ClientSyncedState,
		c.common.PackagesStateProvider,
		&c.common.PackageSyncMutex,
		c.common.DownloadReporterInterval,
		payloadVerifier,
		c.url.String(),
		tofuEnroller,
	)

	// When the wsclient is closed, the context passed to runOneCycle will be canceled.
	// The receiver should keep running and processing messages
	// until it received a Close message from the server which means the server has no more messages.
	receiverCtx, stopReceiver := context.WithCancel(context.Background())
	defer stopReceiver()
	r.Start(receiverCtx, func() {
		c.scheduleAgentDisconnect()
		stopSender()
	})

	select {
	case <-c.sender.IsStopped():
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
			if !c.common.IsStopping() {
				// The sender failed on a broken connection, not because of Stop().
				c.common.Callbacks.OnDisconnect(ctx, err)
			}
			break
		}

		c.common.Logger.Debugf(ctx, "Waiting for receiver to stop.")
		var closeErr error
		select {
		case <-r.IsStopped():
			c.common.Logger.Debugf(ctx, "Receiver stopped.")
		case <-time.After(c.connShutdownTimeout):
			c.common.Logger.Debugf(ctx, "Timeout waiting for receiver to stop.")
			stopReceiver()
			<-r.IsStopped()
			closeErr = errCloseTimeout
		}
		res.attested = r.WasAttested()
		if !c.common.IsStopping() {
			// The sender stopped because of an UNAVAILABLE response, not because of Stop().
			if err := r.Err(); err != nil {
				closeErr = err
			}
			c.common.Callbacks.OnDisconnect(ctx, closeErr)
		}
	case <-r.IsStopped():
		stopSender()
		<-c.sender.IsStopped()
		res.attestationFailed = r.WasAttestationFailure()
		res.connectionFailed = r.WasConnectionError()
		res.attested = r.WasAttested()
		if !c.common.IsStopping() {
			c.common.Callbacks.OnDisconnect(ctx, r.Err())
		}
	}
	res.retryAfter = r.RetryAfter()
	res.unavailable = r.WasUnavailable()
	res.responded = r.WasUnavailableAfterResponse()
	return
}

// errCloseTimeout is reported by OnDisconnect when the client closed the
// connection and the server did not complete the close handshake in time.
var errCloseTimeout = errors.New("timeout waiting for the server to close the connection")

// cycleResult describes how a runOneCycle call ended.
type cycleResult struct {
	attestationFailed bool
	connectionFailed  bool
	attested          bool
	nextDelay         time.Duration // next interval of the retry sequence
	retryAfter        time.Duration // server-requested delay (RetryInfo), if any
	unavailable       bool          // UNAVAILABLE response without RetryInfo
	responded         bool          // a response preceded the UNAVAILABLE one
}

func (c *wsClient) runUntilStopped(ctx context.Context) {
	// Iterates until we detect that the client is stopping.
	sendFirstMessage := true

	// One backoff policy spans a retry sequence: dial failures, UNAVAILABLE
	// responses without RetryInfo and, with payload trust enabled, post-dial
	// failures advance the same curve. A productive or attested cycle ends
	// the sequence, unless the server answered UNAVAILABLE first.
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
		failed := res.attestationFailed || res.connectionFailed || res.unavailable
		productive := res.responded || (res.attested && !res.unavailable)
		if productive || !failed {
			// A server that responded or attested ends any earlier failure
			// streak. So does an exhausted policy, after its last interval.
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
			if res.unavailable {
				reason = "Server is unavailable"
			}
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

// useProxy sets the websocket dialer to use the passed proxy URL.
// If the proxy has no schema http is used.
// This method is not thread safe and must be called before c.dialer is used.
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
	c.dialer.Proxy = nil
	c.dialer.NetDialContext = nil
	c.dialer.NetDialTLSContext = nil

	switch strings.ToLower(proxyURL.Scheme) {
	case "http":
		// FIXME: dialer.NetDialContext is currently used as a work around instead of setting dialer.Proxy as gorilla/websockets does not have 1st class support for setting proxy connect headers
		// Once http://github.com/gorilla/websocket/issues/479 is complete, we should use dialer.Proxy, and dialer.ProxyConnectHeader
		if len(headers) > 0 {
			dialer, err := dialer.NewProxyConnectDialer(proxyURL, &net.Dialer{}, dialer.WithProxyConnectHeaders(headers))
			if err != nil {
				return err
			}
			c.dialer.NetDialContext = dialer.DialContext
			return nil
		}
		c.dialer.Proxy = http.ProxyURL(proxyURL) // No connect headers, use a regular proxy
	case "https":
		if len(headers) > 0 {
			dialer, err := dialer.NewProxyConnectDialer(proxyURL, &net.Dialer{}, dialer.WithTLS(cfg), dialer.WithProxyConnectHeaders(headers))
			if err != nil {
				return err
			}
			c.dialer.NetDialTLSContext = dialer.DialContext
			return nil
		}
		c.dialer.Proxy = http.ProxyURL(proxyURL) // No connect headers, use a regular proxy
	default: // catches socks5
		c.dialer.Proxy = http.ProxyURL(proxyURL)
	}
	return nil
}
