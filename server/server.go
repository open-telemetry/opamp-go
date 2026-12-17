package server

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"github.com/open-telemetry/opamp-go/server/types"
	"github.com/open-telemetry/opamp-go/signing"
)

// Settings contains the settings for attaching an OpAMP Server.
type Settings struct {
	// Callbacks that the Server will call after successful Attach/Start.
	Callbacks types.Callbacks

	// EnableCompression can be set to true to enable the compression. Note that for WebSocket transport
	// the compression is only effectively enabled if the client also supports compression.
	// The data will be compressed in both directions.
	EnableCompression bool

	// MaxMessageSize is the maximum size in bytes of OpAMP transport messages
	// that the server sends or receives. For HTTP this applies to the complete
	// request or response body before compression and after decompression. For
	// WebSocket this applies to the complete OpAMP WebSocket message, including
	// header and data, before compression and after decompression.
	// If zero, the default limit of 64 MiB is used. If negative, no limit is applied.
	MaxMessageSize int64

	// Defines the custom capabilities of the Server. Each capability is a reverse FQDN with
	// optional version information that uniquely identifies the custom capability and
	// should match a capability specified in a supported CustomMessage.
	//
	// See
	// https://github.com/open-telemetry/opamp-spec/blob/main/specification.md#customcapabilities
	// for more details.
	CustomCapabilities []string

	// StoppedRetryAfter is the Retry-After value of the 503 response that the
	// Server sends to WebSocket requests arriving after Stop, for example while
	// an embedding http.Server is still draining. Lower values let agents
	// reconnect sooner, e.g. to another server instance during a rolling deploy.
	// The header carries whole seconds, so a positive value is rounded up to the
	// next second. If zero or negative, the 503 response has no Retry-After
	// header and agents use their own backoff. If nil, 30 seconds is used.
	StoppedRetryAfter *time.Duration

	// PayloadSigner, when non-nil, enables Message Attestation: on
	// connections whose Agent requires payload trust verification, the
	// Server advertises OffersPayloadTrustVerification and sends every
	// ServerToAgent signed, in a SignedServerToAgent envelope. Other
	// connections, and all connections when nil, keep the standard wire
	// format.
	//
	// Whether a connection is attested is unknown until its first
	// AgentToServer is processed, so until then Send on a WebSocket
	// connection returns ErrSendBeforeNegotiated, for every Agent, including
	// those that never request attestation. Push messages from OnMessage
	// rather than OnConnected. On an attested connection, a pushed message
	// must set InstanceUid (ErrInstanceUidRequired): Agents reject signed
	// messages addressed to another instance. Replies to AgentToServer take
	// it from the request.
	//
	// Signing runs inline, and sends on a connection are serialized, so
	// signer latency (for example of a remote or KMS signer) adds to every
	// send on that connection. On WebSocket, replies to AgentToServer
	// messages are signed in the connection's read loop with a background
	// context: a slow signature also delays reading the next message, and
	// only the signer's own timeout bounds it.
	PayloadSigner signing.Signer

	// WebSocketPingInterval, if greater than zero, makes the Server send a WebSocket
	// ping control frame to every connected Agent at this interval, so that broken
	// connections (for example behind a load balancer) are detected and closed.
	// If zero, no pings are sent and no read deadline is applied (default).
	WebSocketPingInterval time.Duration

	// WebSocketPongTimeout is how long the Server waits for any message or pong from
	// the Agent before it considers the connection dead and closes it. It only applies
	// when WebSocketPingInterval is set. If zero, or lower than 2 * WebSocketPingInterval,
	// 2 * WebSocketPingInterval is used, so an idle Agent isn't cut off between pings.
	WebSocketPongTimeout time.Duration
}

// StartSettings contains the settings for starting an OpAMP Server.
type StartSettings struct {
	Settings

	// ListenEndpoint specifies the endpoint to listen on, e.g. "127.0.0.1:4320"
	// Ignored if Listener is set.
	ListenEndpoint string

	// Listener, if set, is used to accept connections instead of opening a TCP
	// listener on ListenEndpoint. This allows serving OpAMP over an arbitrary
	// net.Listener, e.g. a filesystem-path Unix domain socket created with
	// net.Listen("unix", path). When set, ListenEndpoint is ignored. The server
	// closes the Listener when Stop() is called (via http.Server.Shutdown); the
	// caller only needs to close it if Start() returns an error.
	Listener net.Listener

	// ListenPath specifies the URL path on which to accept the OpAMP connections
	// If this is empty string then Start() will use the default "/v1/opamp" path.
	ListenPath string

	// Server's TLS configuration.
	TLSConfig *tls.Config

	// HTTPMiddleware specifies middleware for HTTP messages received by the server.
	// Note that the function will be called once for websockets upon connecting and will
	// be called for every HTTP request. This function is optional to set.
	HTTPMiddleware func(handler http.Handler) http.Handler
}

type HTTPHandlerFunc func(http.ResponseWriter, *http.Request)

type ConnContext func(ctx context.Context, c net.Conn) context.Context

// OpAMPServer is an interface representing the server side of the OpAMP protocol.
type OpAMPServer interface {
	// Attach prepares the OpAMP Server to begin handling requests from an existing
	// http.Server. The returned HTTPHandlerFunc and ConnContext should be added as a
	// handler and ConnContext respectively to the desired http.Server by the caller
	// and the http.Server should be started by the caller after that. The ConnContext
	// is only used for plain http connections.
	// For example:
	//   handler, connContext, _ := Server.Attach()
	//   mux := http.NewServeMux()
	//   mux.HandleFunc("/opamp", handler)
	//   httpSrv := &http.Server{Handler:mux,Addr:"127.0.0.1:4320", ConnContext: connContext}
	//   httpSrv.ListenAndServe()
	Attach(settings Settings) (HTTPHandlerFunc, ConnContext, error)

	// Start an OpAMP Server and begin accepting connections. Starts its own http.Server
	// using provided settings. This should block until the http.Server is ready to
	// accept connections.
	Start(settings StartSettings) error

	// Stop accepting new connections and close all current connections.
	// This operation should block until both the server socket and all
	// connections have been closed.
	Stop(ctx context.Context) error

	// Addr returns the network address Server is listening on. Nil if not started.
	// Typically used to fetch the port when ListenEndpoint's port is specified as 0 to
	// allocate an ephemeral port.
	Addr() net.Addr
}
