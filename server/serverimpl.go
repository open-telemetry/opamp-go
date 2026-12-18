package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
	serverTypes "github.com/open-telemetry/opamp-go/server/types"
)

var errAlreadyStarted = errors.New("already started")

const (
	// wsCloseFrameTimeout bounds the close frame write during Stop.
	wsCloseFrameTimeout = time.Second
	// defaultStoppedRetryAfter is used when Settings.StoppedRetryAfter is nil.
	defaultStoppedRetryAfter = 30 * time.Second

	defaultOpAMPPath      = "/v1/opamp"
	headerContentType     = "Content-Type"
	headerContentEncoding = "Content-Encoding"
	headerAcceptEncoding  = "Accept-Encoding"
	contentEncodingGzip   = "gzip"
	contentTypeProtobuf   = "application/x-protobuf"
)

type server struct {
	logger   types.Logger
	settings Settings

	// Upgrader to use to upgrade HTTP to WebSocket.
	wsUpgrader websocket.Upgrader

	// The listening HTTP Server after successful Start() call. Nil if Start()
	// is not called or was not successful.
	httpServer        *http.Server
	httpServerServeWg *sync.WaitGroup

	// gwPool is a gzip.Writer pool. This is intended to lower the amount of writers that are created when responding to HTTP requests.
	// For best results HTTP responses should also have a rate-limit of some sort.
	gwPool sync.Pool

	// The network address Server is listening on. Nil if not started.
	addr net.Addr

	// Open WebSocket connections. http.Server.Shutdown does not close hijacked
	// connections, so Stop closes these and waits for their handlers to return.
	wsConnsMu      sync.Mutex
	wsConns        map[*websocket.Conn]struct{}
	wsConnsStopped bool
	// Replaced when the server is attached again after Stop, so a Stop that
	// timed out while waiting cannot see Add on the WaitGroup it waits on.
	wsConnsWg *sync.WaitGroup
}

var _ OpAMPServer = (*server)(nil)

// innerHTTPHandler implements the http.Handler interface so it can be used by functions
// that require the type (like Middleware) without exposing ServeHTTP directly on server.
type innerHTTPHandler struct {
	httpHandlerFunc http.HandlerFunc
}

func (i innerHTTPHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	i.httpHandlerFunc(writer, request)
}

// New creates a new OpAMP Server.
func New(logger types.Logger) *server {
	if logger == nil {
		logger = &internal.NopLogger{}
	}

	return &server{
		logger:    logger,
		wsConns:   map[*websocket.Conn]struct{}{},
		wsConnsWg: &sync.WaitGroup{},
		gwPool: sync.Pool{
			New: func() any {
				return gzip.NewWriter(io.Discard)
			},
		},
	}
}

func (s *server) Attach(settings Settings) (HTTPHandlerFunc, ConnContext, error) {
	s.settings = settings
	s.settings.MaxMessageSize = internal.ResolveMaxMessageSize(settings.MaxMessageSize)
	s.settings.Callbacks.SetDefaults()
	s.wsUpgrader = websocket.Upgrader{
		EnableCompression: settings.EnableCompression,
	}
	s.wsConnsMu.Lock()
	if s.wsConnsStopped {
		// The new WaitGroup also counts the previous one, so the next Stop
		// waits for handlers that a timed-out Stop left running.
		prev := s.wsConnsWg
		s.wsConnsWg = &sync.WaitGroup{}
		s.wsConnsWg.Go(prev.Wait)
		s.wsConnsStopped = false
	}
	s.wsConnsMu.Unlock()
	return s.httpHandler, contextWithConn, nil
}

func (s *server) Start(settings StartSettings) error {
	if s.httpServer != nil {
		return errAlreadyStarted
	}

	_, _, err := s.Attach(settings.Settings)
	if err != nil {
		return err
	}

	// Prepare handling OpAMP incoming HTTP requests on the requests URL path.
	mux := http.NewServeMux()

	path := settings.ListenPath
	if path == "" {
		path = defaultOpAMPPath
	}

	handler := innerHTTPHandler{s.httpHandler}

	if settings.HTTPMiddleware != nil {
		mux.Handle(path, settings.HTTPMiddleware(handler))
	} else {
		mux.Handle(path, handler)
	}

	hs := &http.Server{
		Handler:     mux,
		Addr:        settings.ListenEndpoint,
		TLSConfig:   settings.TLSConfig,
		ConnContext: contextWithConn,
	}
	s.httpServer = hs
	httpServerServeWg := sync.WaitGroup{}
	httpServerServeWg.Add(1)
	s.httpServerServeWg = &httpServerServeWg

	listenAddr := s.httpServer.Addr

	// Start the HTTP Server in background.
	if hs.TLSConfig != nil {
		if listenAddr == "" {
			listenAddr = ":https"
		}
		err = s.startHttpServer(
			listenAddr,
			settings.Listener,
			func(l net.Listener) error {
				defer httpServerServeWg.Done()
				return hs.ServeTLS(l, "", "")
			},
		)
	} else {
		if listenAddr == "" {
			listenAddr = ":http"
		}
		err = s.startHttpServer(
			listenAddr,
			settings.Listener,
			func(l net.Listener) error {
				defer httpServerServeWg.Done()
				return hs.Serve(l)
			},
		)
	}
	return err
}

func (s *server) startHttpServer(listenAddr string, listener net.Listener, serveFunc func(l net.Listener) error) error {
	ln := listener
	if ln == nil {
		// No listener was provided, open a TCP listener on the listen address.
		var err error
		ln, err = net.Listen("tcp", listenAddr)
		if err != nil {
			return err
		}
	}
	s.addr = ln.Addr()

	// Begin serving connections in the background.
	go func() {
		err := serveFunc(ln)

		// ErrServerClosed is expected after successful Stop(), so we won't log that
		// particular error.
		if err != nil && err != http.ErrServerClosed {
			s.logger.Errorf(context.Background(), "Error running HTTP Server: %v", err)
		}
	}()

	return nil
}

func (s *server) Stop(ctx context.Context) error {
	var err error
	if s.httpServer != nil {
		defer func() { s.httpServer = nil }()
		// This stops accepting new connections and closes plain HTTP connections.
		err = s.httpServer.Shutdown(ctx)
		if err == nil {
			select {
			case <-ctx.Done():
				err = ctx.Err()
			default:
				s.httpServerServeWg.Wait()
			}
		}
	}
	// Close WebSockets even if Shutdown failed, or they stay open after Stop.
	return errors.Join(err, s.closeWSConnections(ctx))
}

// closeWSConnections closes all open WebSocket connections and waits until
// their handlers return. Connections upgraded after this are closed right away.
func (s *server) closeWSConnections(ctx context.Context) error {
	s.wsConnsMu.Lock()
	s.wsConnsStopped = true
	conns := make([]*websocket.Conn, 0, len(s.wsConns))
	for conn := range s.wsConns {
		conns = append(conns, conn)
	}
	wg := s.wsConnsWg
	s.wsConnsMu.Unlock()

	// Close outside the lock and concurrently: each close frame write can
	// block for up to wsCloseFrameTimeout on a slow peer, so a serial loop
	// would delay Stop past ctx. Closes still pending when ctx expires
	// finish in the background within wsCloseFrameTimeout.
	for _, conn := range conns {
		go closeWSConnection(conn)
	}

	// If ctx expires first, this goroutine exits once the handlers return.
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// closeWSConnection sends a close frame so the agent sees a normal close
// instead of 1006, then closes the connection.
func closeWSConnection(conn *websocket.Conn) {
	_ = conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseGoingAway, "server stopping"),
		time.Now().Add(wsCloseFrameTimeout))
	_ = conn.Close()
}

// stoppedRetryAfterHeader returns the Retry-After value for d, or "" if the
// header should be omitted. See Settings.StoppedRetryAfter.
func stoppedRetryAfterHeader(d *time.Duration) string {
	retryAfter := defaultStoppedRetryAfter
	if d != nil {
		retryAfter = *d
	}
	if retryAfter <= 0 {
		return ""
	}
	return strconv.FormatInt(int64(math.Ceil(retryAfter.Seconds())), 10)
}

func (s *server) wsStopped() bool {
	s.wsConnsMu.Lock()
	defer s.wsConnsMu.Unlock()
	return s.wsConnsStopped
}

// trackWSConnection registers conn so that Stop can close it. It returns nil
// if the server is stopped, in which case the caller must close conn.
// Otherwise the caller passes the returned WaitGroup to untrackWSConnection.
func (s *server) trackWSConnection(conn *websocket.Conn) *sync.WaitGroup {
	s.wsConnsMu.Lock()
	defer s.wsConnsMu.Unlock()
	if s.wsConnsStopped {
		return nil
	}
	s.wsConns[conn] = struct{}{}
	s.wsConnsWg.Add(1)
	return s.wsConnsWg
}

func (s *server) untrackWSConnection(conn *websocket.Conn, wg *sync.WaitGroup) {
	s.wsConnsMu.Lock()
	delete(s.wsConns, conn)
	s.wsConnsMu.Unlock()
	wg.Done()
}

func (s *server) Addr() net.Addr {
	return s.addr
}

func (s *server) httpHandler(w http.ResponseWriter, req *http.Request) {
	var connectionCallbacks serverTypes.ConnectionCallbacks
	resp := s.settings.Callbacks.OnConnecting(req)
	if !resp.Accept {
		// HTTP connection is not accepted. Set the response headers.
		for k, v := range resp.HTTPResponseHeader {
			w.Header().Set(k, v)
		}
		// And write the response status code.
		w.WriteHeader(resp.HTTPStatusCode)
		return
	}
	// use connection-specific handler provided by ConnectionResponse
	connectionCallbacks = resp.ConnectionCallbacks
	connectionCallbacks.SetDefaults()

	// HTTP connection is accepted. Check if it is a plain HTTP request.

	if req.Header.Get(headerContentType) == contentTypeProtobuf {
		// Yes, a plain HTTP request.
		s.handlePlainHTTPRequest(req, w, &connectionCallbacks)
		return
	}

	// No, it is a WebSocket. In Attach mode the embedding http.Server can
	// still route requests here after Stop. Refuse them before the upgrade so
	// the agent backs off instead of reconnecting right away.
	if s.wsStopped() {
		if v := stoppedRetryAfterHeader(s.settings.StoppedRetryAfter); v != "" {
			w.Header().Set("Retry-After", v)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	// Upgrade it. The handshake computes Sec-WebSocket-Accept with SHA-1 as RFC 6455 requires,
	// so run it outside strict FIPS 140-3 enforcement (GODEBUG=fips140=only) or it panics.
	var conn *websocket.Conn
	var err error
	internal.WithoutFIPSEnforcement(func() {
		conn, err = s.wsUpgrader.Upgrade(w, req, nil)
	})
	if err != nil {
		s.logger.Errorf(req.Context(), "Cannot upgrade HTTP connection to WebSocket: %v", err)
		return
	}

	// Stop can still run between the check above and here.
	wg := s.trackWSConnection(conn)
	if wg == nil {
		closeWSConnection(conn)
		return
	}

	// Return from this func to reduce memory usage.
	// Handle the connection on a separate goroutine.
	go func() {
		defer s.untrackWSConnection(conn, wg)
		s.handleWSConnection(req.Context(), conn, &connectionCallbacks)
	}()
}

func (s *server) handleWSConnection(reqCtx context.Context, wsConn *websocket.Conn, connectionCallbacks *serverTypes.ConnectionCallbacks) {
	if s.settings.MaxMessageSize >= 0 {
		wsConn.SetReadLimit(s.settings.MaxMessageSize)
	}
	agentConn := newWSConnection(wsConn, s.settings.MaxMessageSize, s.settings.PayloadSigner != nil)

	extendReadDeadline := func() {}
	if interval := s.settings.WebSocketPingInterval; interval > 0 {
		timeout, raised := wsKeepaliveTimeout(interval, s.settings.WebSocketPongTimeout)
		if raised {
			s.logger.Debugf(reqCtx, "WebSocketPongTimeout %v is below 2 * WebSocketPingInterval, using %v",
				s.settings.WebSocketPongTimeout, timeout)
		}
		stop := startWSKeepalive(wsConn, interval, timeout, func(err error) {
			s.logger.Errorf(context.Background(), "Cannot send a WebSocket ping, closing the connection: %v", err)
		})
		defer stop()
		extendReadDeadline = func() { _ = wsConn.SetReadDeadline(time.Now().Add(timeout)) }
	}

	defer func() {
		// Close the connection when all is done.
		defer func() {
			err := agentConn.Disconnect()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					s.logger.Debugf(context.Background(), "tried to close the WebSocket connection but it was already closed: %v", err)
				} else {
					s.logger.Errorf(context.Background(), "error closing the WebSocket connection: %v", err)
				}
			}
		}()

		connectionCallbacks.OnConnectionClose(agentConn)
	}()

	connectionCallbacks.OnConnected(reqCtx, agentConn)

	sentCustomCapabilities := false

	// Loop until fail to read from the WebSocket connection.
	for {
		msgContext := context.Background() // reqContext is cancelled when the ServerHTTP method is returned, for WebSockets connections this happens before this loop even starts.
		request := protobufs.AgentToServer{}

		// Refresh the deadline right before reading, so time spent processing the
		// previous message doesn't count against the peer.
		extendReadDeadline()

		// Block until the next message can be read.
		mt, msgBytes, err := wsConn.ReadMessage()
		isBreak, err := func() (bool, error) {
			if err != nil {
				if !websocket.IsUnexpectedCloseError(err, websocket.CloseNormalClosure) {
					// This is a normal closing of the WebSocket connection.
					s.logger.Debugf(msgContext, "Agent disconnected: %v", err)
					return true, err
				}
				s.logger.Errorf(msgContext, "Cannot read a message from WebSocket: %v", err)
				return true, err
			}
			if mt != websocket.BinaryMessage {
				err = fmt.Errorf("unexpected message type: %v, must be binary message", mt)
				s.logger.Errorf(msgContext, "Cannot process a message from WebSocket: %v", err)
				return false, err
			}

			// Decode WebSocket message as a Protobuf message.
			err = internal.DecodeWSMessage(msgBytes, &request)
			if err != nil {
				s.logger.Errorf(msgContext, "Cannot decode message from WebSocket: %v", err)
				return false, err
			}
			return false, nil
		}()
		if err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				connectionCallbacks.OnReadMessageError(agentConn, mt, msgBytes, err)
			}
			if isBreak {
				break
			}
			continue
		}

		// The first AgentToServer decides whether this connection is
		// attested: the Agent requires it and the server has a signer.
		if !agentConn.isNegotiated() {
			if s.settings.PayloadSigner != nil && agentRequiresAttestation(request.Capabilities) {
				tofu := agentRequestsTOFU(request.Capabilities)
				agentConn.enableSigning(newConnectionSigningState(msgContext, s.settings.PayloadSigner, tofu))
			}
			agentConn.markNegotiated()
		}

		response := connectionCallbacks.OnMessage(msgContext, agentConn, &request)
		if response == nil { // No send message when 'response' is empty
			continue
		}

		if len(response.InstanceUid) == 0 {
			response.InstanceUid = request.InstanceUid
		}
		if !sentCustomCapabilities {
			response.CustomCapabilities = &protobufs.CustomCapabilities{
				Capabilities: s.settings.CustomCapabilities,
			}
			sentCustomCapabilities = true
		}
		// Offers is advertised only to Agents that require attestation, as
		// the spec recommends.
		if agentConn.isAttested() {
			response.Capabilities = addOffersAttestationBit(response.Capabilities)
		}

		err = agentConn.Send(msgContext, response)
		if err != nil {
			// If we can read but not write to connection, we should break the loop to force a reconnect
			s.logger.Errorf(msgContext, "Cannot send message to WebSocket: %v", err)
			connectionCallbacks.OnMessageResponseError(agentConn, response, err)
			break
		}
	}
}

// wsKeepaliveTimeout returns the read timeout to use for the given ping interval.
// It is never shorter than two intervals, otherwise an idle but healthy agent would
// be cut off between pings. The bool is true when a configured value was raised.
func wsKeepaliveTimeout(interval, timeout time.Duration) (time.Duration, bool) {
	min := 2 * interval
	if timeout <= 0 {
		return min, false
	}
	if timeout < min {
		return min, true
	}
	return timeout, false
}

// startWSKeepalive makes the connection detect dead peers. It sends a ping every
// interval and requires some traffic (a message, ping or pong) from the peer within
// timeout, otherwise reads fail with a timeout and the connection is closed by the
// caller. If a ping can't be written, onPingError is called and the connection is
// closed, which also unblocks a Send that is stuck writing to the peer. The returned
// func stops the ping loop.
func startWSKeepalive(wsConn *websocket.Conn, interval, timeout time.Duration, onPingError func(error)) func() {
	extend := func() { _ = wsConn.SetReadDeadline(time.Now().Add(timeout)) }
	extend()
	wsConn.SetPongHandler(func(string) error {
		extend()
		return nil
	})
	// Same as the default ping handler, but also refreshes the read deadline.
	wsConn.SetPingHandler(func(appData string) error {
		extend()
		err := wsConn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil
		}
		return err
	})

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := wsConn.WriteControl(websocket.PingMessage, nil, time.Now().Add(timeout)); err != nil {
					// ErrCloseSent and net.ErrClosed mean the connection is already
					// being shut down, which isn't worth reporting.
					if !errors.Is(err, websocket.ErrCloseSent) && !errors.Is(err, net.ErrClosed) {
						onPingError(err)
					}
					_ = wsConn.Close()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

func readAllLimited(w http.ResponseWriter, r io.ReadCloser, limit int64, kind string) ([]byte, error) {
	if limit < 0 {
		return io.ReadAll(r)
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r, limit))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, &internal.SizeLimitError{
				Kind:  kind,
				Limit: maxBytesErr.Limit,
			}
		}
		return nil, err
	}
	return data, nil
}

func (s *server) readReqBody(req *http.Request, w http.ResponseWriter) ([]byte, error) {
	// Do not drain oversized requests after the limit is hit. net/http may drain
	// a small unread tail for keep-alive after the handler returns; otherwise the
	// connection is closed. Draining the entire body here would weaken
	// MaxMessageSize as a server-side resource bound.
	if req.Header.Get(headerContentEncoding) == contentEncodingGzip {
		r, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return readAllLimited(w, r, s.settings.MaxMessageSize, "request body")
	}
	return readAllLimited(w, req.Body, s.settings.MaxMessageSize, "request body")
}

func (s *server) compressGzip(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, _ := s.gwPool.Get().(*gzip.Writer)
	defer s.gwPool.Put(w)
	w.Reset(&buf)

	_, err := w.Write(data)
	if err != nil {
		return nil, err
	}
	err = w.Close()
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *server) handlePlainHTTPRequest(req *http.Request, w http.ResponseWriter, connectionCallbacks *serverTypes.ConnectionCallbacks) {
	bodyBytes, err := s.readReqBody(req, w)
	if err != nil {
		s.logger.Debugf(req.Context(), "Cannot read HTTP body: %v", err)
		var sizeErr *internal.SizeLimitError
		if errors.As(err, &sizeErr) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}

	// Decode the message as a Protobuf message.
	var request protobufs.AgentToServer
	err = proto.Unmarshal(bodyBytes, &request)
	if err != nil {
		s.logger.Debugf(req.Context(), "Cannot decode message from HTTP Body: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	agentConn := httpConnection{
		conn: connFromRequest(req),
	}

	connectionCallbacks.OnConnected(req.Context(), agentConn)

	defer func() {
		// Indicate via the callback that the OpAMP Connection is closed. From OpAMP
		// perspective the connection represented by this http request
		// is closed. It is not possible to send or receive more OpAMP messages
		// via this agentConn.
		connectionCallbacks.OnConnectionClose(agentConn)
	}()

	response := connectionCallbacks.OnMessage(req.Context(), agentConn, &request)

	isNoOp := response == nil
	if response == nil {
		response = &protobufs.ServerToAgent{}
	}

	// Set the InstanceUid if it is not set by the callback.
	if len(response.InstanceUid) == 0 {
		response.InstanceUid = request.InstanceUid
	}

	// Over HTTP every signed response carries the chain; the Agent ignores
	// it once pinned.
	var responseMessage proto.Message = response
	if s.settings.PayloadSigner != nil && agentRequiresAttestation(request.Capabilities) && isNoOp &&
		len(s.settings.CustomCapabilities) == 0 {
		// A no-op response is sent as an unsigned heartbeat (instance_uid
		// only). Custom capabilities make the response substantive, so it is
		// signed instead; the Offers bit adds nothing for an attested Agent.
		responseMessage = &protobufs.ServerToAgent{InstanceUid: response.InstanceUid}
	} else {
		// Return the CustomCapabilities
		// Note that unlike a WebSocket response, this is included in all HTTP responses.
		response.CustomCapabilities = &protobufs.CustomCapabilities{
			Capabilities: s.settings.CustomCapabilities,
		}

		// Offers is advertised only to Agents that require attestation, as
		// the spec recommends.
		if s.settings.PayloadSigner != nil && agentRequiresAttestation(request.Capabilities) {
			response.Capabilities = addOffersAttestationBit(response.Capabilities)
			tofu := agentRequestsTOFU(request.Capabilities)
			state := newConnectionSigningState(req.Context(), s.settings.PayloadSigner, tofu)
			envelope, sigErr := state.signOutgoing(req.Context(), response)
			if sigErr != nil {
				// A signer outage is transient: 503 makes clients retry
				// with their BackoffPolicy.
				s.logger.Errorf(req.Context(), "Cannot sign HTTP response: %v", sigErr)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			responseMessage = envelope
		}
	}

	// Marshal the response.
	bodyBytes, err = proto.Marshal(responseMessage)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if err := internal.CheckSizeLimit(int64(len(bodyBytes)), s.settings.MaxMessageSize, "response body"); err != nil {
		s.logger.Errorf(req.Context(), "Cannot send HTTP response: %v", err)
		connectionCallbacks.OnMessageResponseError(agentConn, response, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// Send the response.
	w.Header().Set(headerContentType, contentTypeProtobuf)
	if acceptsEncoding(req, contentEncodingGzip) {
		bodyBytes, err = s.compressGzip(bodyBytes)
		if err != nil {
			s.logger.Errorf(req.Context(), "Cannot compress response: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set(headerContentEncoding, contentEncodingGzip)
	}
	_, err = w.Write(bodyBytes)
	if err != nil {
		s.logger.Debugf(req.Context(), "Cannot send HTTP response: %v", err)
	}
}

// AcceptsEncoding reports whether `encoding` is explicitly allowed by
// the request's Accept-Encoding header.
//
// Behavior mostly follows RFC 7231 §5.3.4, except that the encoding must be explicitly listed with q>0
// or must have a wildcard "*" with q>0. Missing q params are treated as q=1 as per the RFC.
func acceptsEncoding(req *http.Request, encoding string) bool {
	encoding = strings.ToLower(strings.TrimSpace(encoding))
	encodingFound := false
	wildcardAllowed := false
	for _, headerVal := range req.Header.Values(headerAcceptEncoding) {
		for _, encodingVal := range strings.Split(headerVal, ",") {
			name, q := parseEncoding(encodingVal)
			if name == "" {
				continue
			}

			switch name {
			case "*":
				if q > 0 {
					wildcardAllowed = true
				}
			case encoding:
				encodingFound = true
				if q > 0 {
					return true // encoding is explicitly allowed
				}
			}
		}
	}
	if encodingFound {
		// Encoding has been found with q=0
		return false
	}
	return wildcardAllowed
}

// parseEncoding parses the parses an encoding value into a name and q value, discarding other params.
// For example: "gzip; level=5; q=0.5" should return gzip, 0.5.
// If no q value is passed, the default value of 1 is used
// If q is specified, but fails to parse or is invalid 0 is returned.
// If there is no name, an empty string and -1 is returned.
func parseEncoding(val string) (string, float64) {
	parts := strings.Split(val, ";")
	name := strings.ToLower(strings.TrimSpace(parts[0]))
	if name == "" {
		return "", -1
	}

	// Default qvalue is 1.0
	q := 1.0

	for _, p := range parts[1:] {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		kv := strings.SplitN(p, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])

		if k != "q" {
			continue
		}

		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			// Invalid q value: treat as 0 (disallowed token)
			return name, 0
		}
		if f < 0 || f > 1 {
			return name, 0
		}
		q = f
		break // use the 1st q val if multiple are specified
	}

	return name, q
}
