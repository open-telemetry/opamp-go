package internal

import (
	"bytes"
	"net"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestWSServerPingWriterWaitsForFrameBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wire bytes.Buffer
		w := &wsServerPingWriter{wire: &wire}
		first := []byte{0x82, 3, 'a'}
		_, err := w.Write(first)
		require.NoError(t, err)

		pinged := make(chan error, 1)
		go func() { pinged <- w.ping(t.Context()) }()
		synctest.Wait()
		require.Equal(t, first, wire.Bytes())

		_, err = w.Write([]byte{'b', 'c'})
		require.NoError(t, err)
		require.NoError(t, <-pinged)
		require.Equal(t, []byte{0x82, 3, 'a', 'b', 'c', 0x89, 0}, wire.Bytes())

		_, err = w.Write([]byte{0x88, 0})
		require.NoError(t, err)
		require.ErrorIs(t, w.ping(t.Context()), net.ErrClosed)
	})
}
