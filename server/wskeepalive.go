package server

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"time"
)

type wsKeepalive struct {
	conn     net.Conn
	interval time.Duration
	timeout  time.Duration
	ping     func(context.Context) error
}

// wsKeepaliveTimeout returns at least two ping intervals so an idle but healthy
// agent can answer. The bool reports whether a configured timeout was raised.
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

func (k *wsKeepalive) extendReadDeadline() {
	_ = k.conn.SetReadDeadline(time.Now().Add(k.timeout))
}

func (k *wsKeepalive) start(onPingError func(error)) context.CancelFunc {
	k.extendReadDeadline()
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		ticker := time.NewTicker(k.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, cancel := context.WithTimeout(ctx, k.timeout)
				// A stalled application write can also hold up a Ping. Closing
				// the transport releases both writes even if a reader is busy.
				abort := context.AfterFunc(pingCtx, func() { closeWSTransport(k.conn) })
				err := k.ping(pingCtx)
				abort()
				cancel()
				if err != nil {
					if !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
						onPingError(err)
						closeWSTransport(k.conn)
					}
					return
				}
			}
		}
	}()
	return stop
}

// closeWSTransport closes the socket directly, so TLS close_notify cannot add
// time to a shutdown or keepalive timeout.
func closeWSTransport(conn net.Conn) {
	for {
		tlsConn, ok := conn.(*tls.Conn)
		if !ok {
			_ = conn.Close()
			return
		}
		conn = tlsConn.NetConn()
	}
}
