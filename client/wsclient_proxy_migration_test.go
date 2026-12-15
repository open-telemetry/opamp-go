package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWebSocketProxyDefaultPorts(t *testing.T) {
	tests := map[string]string{
		"http://proxy.example":      "proxy.example:80",
		"https://[::1]":             "[::1]:443",
		"http://proxy.example:8080": "proxy.example:8080",
	}
	for rawURL, expected := range tests {
		t.Run(rawURL, func(t *testing.T) {
			proxy, err := url.Parse(rawURL)
			require.NoError(t, err)
			stopped := errors.New("stop before opening a socket")
			dial, err := newDefaultProxyDial(proxy, func(_ context.Context, _, addr string) (net.Conn, error) {
				require.Equal(t, expected, addr)
				return nil, stopped
			})
			require.NoError(t, err)
			_, err = dial(context.Background(), "tcp", "example.test:80")
			require.ErrorIs(t, err, stopped)
		})
	}
}

func TestNewHTTPSProxyModesUseSeparateTLSSettings(t *testing.T) {
	for _, mode := range []string{"environment", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			proxy, connected := startTLSConnectProxy(t)
			proxyURL, err := url.Parse(proxy.URL)
			require.NoError(t, err)
			originTLS := &tls.Config{InsecureSkipVerify: true}
			client := NewWebSocket(nil)
			client.transport = newWSTransport()
			client.transport.TLSClientConfig = originTLS
			switch mode {
			case "environment":
				client.proxyFromEnvironment = func(*http.Request) (*url.URL, error) { return proxyURL, nil }
				client.useEnvironmentProxy()
			case "explicit":
				require.NoError(t, client.useProxy(proxy.URL, nil, originTLS))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, dialTargetKey{}, &url.URL{Scheme: "https", Host: "example.test:443"})
			conn, err := client.transport.DialContext(ctx, "tcp", "example.test:443")
			if conn != nil {
				_ = conn.Close()
			}
			require.ErrorContains(t, err, "certificate")
			require.False(t, connected.Load())
		})
	}
}

type proxyTestLogger struct {
	debug strings.Builder
}

func (l *proxyTestLogger) Debugf(_ context.Context, format string, args ...any) {
	_, _ = fmt.Fprintf(&l.debug, format, args...)
}

func (*proxyTestLogger) Errorf(context.Context, string, ...any) {}

func TestEnvironmentProxyLogOmitsUserinfo(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "end of test", http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	const token = "test-proxy-token"
	proxyURL.User = url.UserPassword(token, "")

	logger := &proxyTestLogger{}
	client := NewWebSocket(logger)
	client.transport = newWSTransport()
	client.proxyFromEnvironment = func(*http.Request) (*url.URL, error) { return proxyURL, nil }
	client.useEnvironmentProxy()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, dialTargetKey{}, &url.URL{Scheme: "http", Host: "example.test:80"})
	conn, err := client.transport.DialContext(ctx, "tcp", "example.test:80")
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err)
	require.Contains(t, logger.debug.String(), proxyURL.Host)
	require.NotContains(t, logger.debug.String(), token)
}
