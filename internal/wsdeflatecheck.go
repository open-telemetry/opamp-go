package internal

import (
	"compress/flate"
	"context"
	"io"
	"math"
	"strings"
	"sync"
)

// Reset to an empty reader before pooling so an idle inflater does not hold a
// connection's pipe. A reader without ReadByte lets flate retain its buffer.
var emptyWSDeflateSource = io.MultiReader()

var wsDeflateReaderPool = sync.Pool{
	New: func() any { return flate.NewReader(emptyWSDeflateSource) },
}

// wsDeflateCheck independently checks one no-context-takeover message. The
// pipe lets the frame reader feed compressed bytes without saving the message.
type wsDeflateCheck struct {
	input *io.PipeWriter
	done  chan struct{}
	err   error // Read only after done is closed.
}

func newWSDeflateCheck(ctx context.Context, maxMessageSize int64) *wsDeflateCheck {
	compressed, input := io.Pipe()
	check := &wsDeflateCheck{input: input, done: make(chan struct{})}
	stop := context.AfterFunc(ctx, func() {
		_ = input.CloseWithError(context.Cause(ctx))
	})

	go func() {
		defer close(check.done)
		defer compressed.Close()
		defer stop()

		// Restore the permessage-deflate suffix and add a final empty block.
		// A stream ending before it can consume that block must report an
		// error, unless it already ended cleanly with its own final block.
		const tail = "\x00\x00\xff\xff\x01\x00\x00\xff\xff"
		suffix := strings.NewReader(tail)
		decoder := wsDeflateReaderPool.Get().(io.ReadCloser)
		resetter := decoder.(flate.Resetter)
		_ = resetter.Reset(io.MultiReader(compressed, suffix), nil)
		defer func() {
			_ = decoder.Close()
			_ = resetter.Reset(emptyWSDeflateSource, nil)
			wsDeflateReaderPool.Put(decoder)
		}()

		var decoded io.Reader = decoder
		limit := ResolveMaxMessageSize(maxMessageSize)
		if limit >= 0 && limit < math.MaxInt64 {
			decoded = io.LimitReader(decoder, limit+1)
		}
		n, err := io.Copy(io.Discard, decoded)
		if limit >= 0 && n > limit {
			// Leave oversize wire data to Coder's existing size limit.
			if suffix.Len() == len(tail) {
				return
			}
			// A malformed block can decode our extra suffix bytes as payload.
			// Coder uses a shorter suffix and might not see the same overage.
			// Once the suffix has started, no more peer bytes can be read.
			if err == nil {
				_, err = io.Copy(io.Discard, decoder)
			}
		}
		check.err = err
	}()
	return check
}

func (c *wsDeflateCheck) write(p []byte) {
	// Validation may already be done. Its result is reported by finish.
	_, _ = c.input.Write(p)
}

func (c *wsDeflateCheck) finish() error {
	_ = c.input.Close()
	<-c.done
	return c.err
}

func (c *wsDeflateCheck) abort() {
	_ = c.input.CloseWithError(context.Canceled)
}
