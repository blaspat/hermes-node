package exec

import (
	"context"
	"strings"
	"testing"
)

// cappedWriter is the output sink for the Windows (PowerShell) session.
// It runs on every platform's test suite because the logic is pure: cap
// enforcement plus optional intermediate-chunk streaming.
func TestCappedWriterCapAndChunks(t *testing.T) {
	var got []string
	w := &cappedWriter{
		limit:     10,
		chunkSize: 4,
		chunk: func(_ context.Context, data []byte, more bool) error {
			if !more {
				t.Fatalf("streamed chunks must be intermediate (more=true)")
			}
			got = append(got, string(data))
			return nil
		},
	}

	n, err := w.Write([]byte("abcdefgh")) // crosses chunkSize → flush
	if err != nil || n != 8 {
		t.Fatalf("Write = (%d, %v), want (8, nil)", n, err)
	}
	if n, _ := w.Write([]byte("ijkl")); n != 4 {
		t.Fatalf("Write short count = %d, want 4", n)
	}
	// Third write is entirely past the cap: accepted, dropped.
	if n, _ := w.Write([]byte("mnop")); n != 4 {
		t.Fatalf("Write past cap count = %d, want 4 (bytes accepted, then dropped)", n)
	}

	if got := strings.Join(got, ""); got != "abcdefgh" {
		t.Fatalf("streamed %q, want abcdefgh (8 bytes flushed at chunkSize)", got)
	}
	if w.String() != "ij" {
		t.Fatalf("retained %q, want ij (tail below chunkSize)", w.String())
	}
	if total := len(strings.Join(got, "")) + len(w.String()); total != 10 {
		t.Fatalf("streamed+retained = %d bytes, want 10 (cap)", total)
	}
	if !w.dropped {
		t.Fatal("dropped = false, want true after exceeding cap")
	}
}

func TestCappedWriterNoChunkWriter(t *testing.T) {
	w := &cappedWriter{limit: 5}
	_, _ = w.Write([]byte("abc"))
	_, _ = w.Write([]byte("def"))
	if w.String() != "abcde" {
		t.Fatalf("String() = %q, want abcde", w.String())
	}
}
