package internal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWSMessageReaderChecksDecodedSizeAtEOF(t *testing.T) {
	// This compressed "Hello" message ends with a BFINAL block, as in RFC 7692
	// section 7.2.3.4. The inflater can report the last decoded byte and EOF
	// in the same read.
	frame := []byte{0xc2, 8, 0xf3, 0x48, 0xcd, 0xc9, 0xc9, 0x07, 0, 0}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := NewHijackRecorder(w)
		conn, err := websocket.Accept(recorder, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionNoContextTakeover,
		})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, _ = recorder.Conn().Write(frame)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		name  string
		limit int64
	}{
		{"over limit", 4},
		{"at limit", 5},
		{"unlimited", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, srv.URL, &websocket.DialOptions{
				CompressionMode: websocket.CompressionNoContextTakeover,
			})
			require.NoError(t, err)
			defer conn.CloseNow()
			conn.SetReadLimit(WSReadLimit(tc.limit))

			reader := NewWSMessageReader(tc.limit)
			mt, got, err := reader.ReadMessage(ctx, conn)
			assert.Equal(t, websocket.MessageBinary, mt)
			assert.Equal(t, "Hello", string(got))
			if tc.limit == 4 {
				var limitErr *SizeLimitError
				require.ErrorAs(t, err, &limitErr)
				assert.Equal(t, tc.limit, limitErr.Limit)
				return
			}
			require.NoError(t, err)
		})
	}
}
