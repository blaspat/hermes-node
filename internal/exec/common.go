package exec

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
)

// ErrClosed is returned by Run after Close has been called or the
// underlying shell process has exited. Callers can use errors.Is to
// distinguish "session is gone" from genuine command failures.
var ErrClosed = errors.New("shell: session is closed")

// DefaultMaxOutputBytes is the per-call stdout cap enforced at ingest
// time. Matches wire.MaxOutputBytes (10 MB) so the two layers of
// defense agree — the session caps at read time, and handler_exec.go
// caps again at egress.
const DefaultMaxOutputBytes = 10 * 1024 * 1024

// randomID returns n random bytes hex-encoded; used for session ids.
func randomID(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// cappedWriter collects output up to limit bytes, streaming flushed chunks
// to the chunk writer when one is configured. Bytes past the limit are
// dropped (the handler caps again at egress).
type cappedWriter struct {
	mu        sync.Mutex
	buf       strings.Builder
	limit     int
	total     int
	chunk     func(ctx context.Context, data []byte, more bool) error
	chunkSize int
	dropped   bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	n := len(p)
	if room := w.limit - w.total; room > 0 {
		if len(p) > room {
			w.dropped = true
			p = p[:room]
		}
		w.total += len(p)
		w.buf.Write(p)
	} else if len(p) > 0 {
		w.dropped = true
	}

	if w.chunk != nil && w.chunkSize > 0 && w.buf.Len() >= w.chunkSize {
		data := []byte(w.buf.String())
		w.buf.Reset()
		if err := w.chunk(context.Background(), data, true); err != nil {
			// Chunk write failed — stop streaming, keep collecting.
			w.chunk = nil
		}
	}
	return n, nil
}

func (w *cappedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
