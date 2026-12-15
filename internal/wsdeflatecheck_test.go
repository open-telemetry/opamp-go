package internal

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWSDeflateCheckRequiresCompleteStream(t *testing.T) {
	// Both messages begin with a non-final stored block containing "abc".
	block := []byte{0, 3, 0, 0xfc, 0xff, 'a', 'b', 'c'}
	truncated := []byte{0, 14, 0, 0xf1, 0xff, 'd'}
	for _, tc := range []struct {
		name  string
		end   []byte
		limit int64
		err   error
	}{
		{name: "valid", end: []byte{0}, limit: 3},
		{name: "valid final block", end: []byte{1, 1, 0, 0xfe, 0xff, 'd'}, limit: 4},
		{name: "truncated", end: truncated, limit: -1, err: io.ErrUnexpectedEOF},
		// Coder would decode "abcd" plus its four synthetic suffix bytes.
		{name: "truncated at Coder limit", end: truncated, limit: 8, err: io.ErrUnexpectedEOF},
		{name: "final block eats part of suffix", end: []byte{1, 7, 0, 0xf8, 0xff, 'd'}, limit: -1, err: io.ErrUnexpectedEOF},
		{name: "final block eats full suffix", end: []byte{1, 10, 0, 0xf5, 0xff, 'd'}, limit: -1, err: io.ErrUnexpectedEOF},
		{name: "nonfinal block eats empty block length", end: []byte{0, 5, 0, 0xfa, 0xff, 'd'}, limit: 8, err: io.ErrUnexpectedEOF},
		{name: "oversize", end: []byte{0}, limit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := newWSDeflateCheck(t.Context(), tc.limit)
			check.write(block[:3])
			check.write(block[3:])
			check.write(tc.end)
			require.ErrorIs(t, check.finish(), tc.err)
		})
	}
}

func TestWSDeflateCheckCancellationUnblocksValidation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	check := newWSDeflateCheck(ctx, -1)
	cancel()
	select {
	case <-check.done:
		require.ErrorIs(t, check.finish(), context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not unblock validation")
	}
}
