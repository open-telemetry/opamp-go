package internal

import (
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
)

// Restore the permessage-deflate suffix and add a final empty block.
const wsDeflateTail = "\x00\x00\xff\xff\x01\x00\x00\xff\xff"

// Reset to an empty reader before pooling so an idle inflater does not hold a
// connection's pipe. A reader without ReadByte lets flate retain its buffer.
var emptyWSDeflateSource = io.MultiReader()

var wsDeflateReaderPool = sync.Pool{
	New: func() any { return flate.NewReader(emptyWSDeflateSource) },
}

// wsDeflateCheck checks one no-context-takeover message. Feeding both decoders
// through pipes avoids retaining the compressed message.
type wsDeflateCheck struct {
	wire     *io.PipeWriter
	withTail *io.PipeWriter
	done     chan struct{}
	err      error // Read only after done is closed.
}

func newWSDeflateCheck(ctx context.Context, maxMessageSize int64) *wsDeflateCheck {
	wire, wireInput := io.Pipe()
	compressed, tailInput := io.Pipe()
	check := &wsDeflateCheck{wire: wireInput, withTail: tailInput, done: make(chan struct{})}
	stop := context.AfterFunc(ctx, func() {
		check.closeInputs(context.Cause(ctx))
	})
	limit := ResolveMaxMessageSize(maxMessageSize)
	finished := make(chan wsDeflateResult, 1)
	go func() {
		defer compressed.Close()
		finished <- readWSDeflate(io.MultiReader(compressed, strings.NewReader(wsDeflateTail)), limit)
	}()
	go func() {
		defer close(check.done)
		defer stop()
		raw := readWSDeflate(wire, limit)
		// The raw decoder can stop early. Unblock the frame reader before
		// waiting for the other decoder.
		_ = wire.Close()
		oversize := limit >= 0 && raw.size > limit
		if oversize || !errors.Is(raw.err, io.ErrUnexpectedEOF) {
			_ = tailInput.CloseWithError(context.Canceled)
			<-finished
			// Coder enforces the limit when the wire alone exceeds it.
			if !oversize {
				check.err = raw.err
			}
			return
		}

		check.err = checkWSDeflateTail(raw, <-finished)
	}()
	return check
}

// checkWSDeflateInline borrows a complete compressed frame from the current
// transport read. Both comparisons run without pipes or worker goroutines.
func checkWSDeflateInline(ctx context.Context, payload []byte, maxMessageSize int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	limit := ResolveMaxMessageSize(maxMessageSize)
	// Like the streaming check, use a source without ReadByte so the pooled
	// inflater retains its reusable input buffer on reset.
	raw := readWSDeflate(io.MultiReader(bytes.NewReader(payload)), limit)
	if limit >= 0 && raw.size > limit {
		return nil // Coder enforces the limit for wire-produced output.
	}
	if !errors.Is(raw.err, io.ErrUnexpectedEOF) {
		return raw.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	strict := readWSDeflate(io.MultiReader(bytes.NewReader(payload), strings.NewReader(wsDeflateTail)), limit)
	return checkWSDeflateTail(raw, strict)
}

func checkWSDeflateTail(raw, strict wsDeflateResult) error {
	// A valid sync-flushed message needs the synthetic tail to finish, but
	// that tail must not contribute any decoded payload.
	if strict.err == nil && strict.size != raw.size {
		return io.ErrUnexpectedEOF
	}
	return strict.err
}

type wsDeflateResult struct {
	size int64
	err  error
}

func readWSDeflate(source io.Reader, limit int64) wsDeflateResult {
	decoder := wsDeflateReaderPool.Get().(io.ReadCloser)
	resetter := decoder.(flate.Resetter)
	_ = resetter.Reset(source, nil)
	defer func() {
		_ = decoder.Close()
		_ = resetter.Reset(emptyWSDeflateSource, nil)
		wsDeflateReaderPool.Put(decoder)
	}()
	var decoded io.Reader = decoder
	if limit >= 0 && limit < math.MaxInt64 {
		decoded = io.LimitReader(decoder, limit+1)
	}
	n, err := io.Copy(io.Discard, decoded)
	return wsDeflateResult{size: n, err: err}
}

func (c *wsDeflateCheck) write(p []byte) {
	// Either decoder can stop early. Feed the other one if it is still active.
	_, _ = c.wire.Write(p)
	_, _ = c.withTail.Write(p)
}

func (c *wsDeflateCheck) finish() error {
	c.closeInputs(nil)
	<-c.done
	return c.err
}

func (c *wsDeflateCheck) abort() {
	c.closeInputs(context.Canceled)
}

func (c *wsDeflateCheck) closeInputs(err error) {
	_ = c.wire.CloseWithError(err)
	_ = c.withTail.CloseWithError(err)
}
