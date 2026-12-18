package internal

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type recordingControlConn struct {
	net.Conn
	wire bytes.Buffer
}

func (c *recordingControlConn) Write(p []byte) (int, error) {
	return c.wire.Write(p)
}

type controlTestPipe struct {
	net.Conn
	writes chan byte
}

func (c controlTestPipe) Write(p []byte) (int, error) {
	c.writes <- p[0]
	return c.Conn.Write(p)
}

func TestWSServerControlWriterReturnsAfterItsOwnControl(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		defer local.Close()
		defer peer.Close()
		writes := make(chan byte, 2)
		w := newWSServerControlWriter(nil)
		w.wire = controlTestPipe{Conn: local, writes: writes}

		pongCtx, cancelPong := context.WithTimeout(t.Context(), time.Second)
		defer cancelPong()
		pong := make(chan error, 1)
		go func() { pong <- w.control(pongCtx, 10, nil) }()
		require.Equal(t, byte(0x8a), <-writes)

		pingCtx, cancelPing := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancelPing()
		ping := make(chan error, 1)
		go func() { ping <- w.Ping(pingCtx) }()
		synctest.Wait()

		var frame [2]byte
		_, err := io.ReadFull(peer, frame[:])
		require.NoError(t, err)
		require.Equal(t, [2]byte{0x8a, 0}, frame)
		require.Equal(t, byte(0x89), <-writes)

		// The peer has read the Pong. It won't read the Ping until after
		// the Pong caller's deadline.
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-pong:
			require.NoError(t, err)
		default:
			t.Error("the Pong caller is still waiting for the unrelated Ping")
		}

		_, err = io.ReadFull(peer, frame[:])
		require.NoError(t, err)
		require.Equal(t, [2]byte{0x89, 0}, frame)
		require.NoError(t, <-ping)
	})
}

func TestWSServerControlWriterInsertsPingBetweenFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire := &recordingControlConn{}
		w := newWSServerControlWriter(nil)
		w.wire = wire
		first := []byte{0x82, 3, 'a'}
		_, err := w.Write(first)
		require.NoError(t, err)

		pinged := make(chan error, 1)
		go func() { pinged <- w.Ping(t.Context()) }()
		synctest.Wait()
		require.Equal(t, first, wire.wire.Bytes())

		// The first frame ends inside this transport write.
		_, err = w.Write([]byte{'b', 'c', 0x82, 2, 'd'})
		require.NoError(t, err)
		require.NoError(t, <-pinged)
		require.Equal(t, []byte{0x82, 3, 'a', 'b', 'c', 0x89, 0, 0x82, 2, 'd'}, wire.wire.Bytes())

		_, err = w.Write([]byte{'e'})
		require.NoError(t, err)
		_, err = w.Write([]byte{0x88, 0})
		require.NoError(t, err)
		require.ErrorIs(t, w.Ping(t.Context()), net.ErrClosed)
	})
}
