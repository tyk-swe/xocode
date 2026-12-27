package acp

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestBoundedTerminalBufferEmptyAndBelowLimit(t *testing.T) {
	buf := newBoundedTerminalBuffer(16)

	n, err := buf.Write(nil)
	if err != nil || n != 0 {
		t.Fatalf("Write(nil) = (%d, %v), want (0, nil)", n, err)
	}
	n, err = buf.Write([]byte{})
	if err != nil || n != 0 {
		t.Fatalf("Write(empty) = (%d, %v), want (0, nil)", n, err)
	}
	if out, truncated := buf.snapshot(); out != "" || truncated {
		t.Fatalf("empty snapshot() = (%q, %v), want (%q, false)", out, truncated, "")
	}

	raw := []byte{0x80, 'a', 'b', 'c'}
	n, err = buf.Write(raw)
	if err != nil || n != len(raw) {
		t.Fatalf("Write(raw) = (%d, %v), want (%d, nil)", n, err, len(raw))
	}
	if out, truncated := buf.snapshot(); out != string(raw) || truncated {
		t.Fatalf("untruncated snapshot() = (%x, %v), want (%x, false)", out, truncated, raw)
	}

	tail := []byte("0123456789ab")
	n, err = buf.Write(tail)
	if err != nil || n != len(tail) {
		t.Fatalf("Write(tail) = (%d, %v), want (%d, nil)", n, err, len(tail))
	}
	want := string(raw) + string(tail)
	if out, truncated := buf.snapshot(); out != want || truncated {
		t.Fatalf("exact-sum snapshot() = (%x, %v), want (%x, false)", out, truncated, want)
	}
}

func TestBoundedTerminalBufferExactAndOversizedWrites(t *testing.T) {
	t.Run("exact limit single write", func(t *testing.T) {
		buf := newBoundedTerminalBuffer(8)
		n, err := buf.Write([]byte("abcdefgh"))
		if err != nil || n != 8 {
			t.Fatalf("Write = (%d, %v), want (8, nil)", n, err)
		}
		if out, truncated := buf.snapshot(); out != "abcdefgh" || !truncated {
			t.Fatalf("snapshot() = (%q, %v), want (%q, true)", out, truncated, "abcdefgh")
		}
	})

	t.Run("oversized single write", func(t *testing.T) {
		buf := newBoundedTerminalBuffer(8)
		n, err := buf.Write([]byte("0123456789abcdefghij"))
		if err != nil || n != 20 {
			t.Fatalf("Write = (%d, %v), want (20, nil)", n, err)
		}
		if out, truncated := buf.snapshot(); out != "cdefghij" || !truncated {
			t.Fatalf("snapshot() = (%q, %v), want (%q, true)", out, truncated, "cdefghij")
		}
	})

	t.Run("oversized write after wrapped writes", func(t *testing.T) {
		buf := newBoundedTerminalBuffer(6)
		_, _ = buf.Write([]byte("1234"))
		_, _ = buf.Write([]byte("5678"))
		_, _ = buf.Write([]byte("abcdefghij"))
		if out, truncated := buf.snapshot(); out != "efghij" || !truncated {
			t.Fatalf("snapshot() = (%q, %v), want (%q, true)", out, truncated, "efghij")
		}
		_, _ = buf.Write([]byte("KL"))
		if out, truncated := buf.snapshot(); out != "ghijKL" || !truncated {
			t.Fatalf("snapshot() after follow-up = (%q, %v), want (%q, true)", out, truncated, "ghijKL")
		}
	})

	t.Run("non-positive limit clamps to 1", func(t *testing.T) {
		buf := newBoundedTerminalBuffer(0)
		_, _ = buf.Write([]byte("xy"))
		if out, truncated := buf.snapshot(); out != "y" || !truncated {
			t.Fatalf("snapshot() = (%q, %v), want (%q, true)", out, truncated, "y")
		}
	})
}

func TestBoundedTerminalBufferMultiWrapRingWrites(t *testing.T) {
	buf := newBoundedTerminalBuffer(10)
	chunks := []string{
		"abc",
		"def",
		"ghijk",
		"lmn",
		"op",
		"qrstuv",
		"wxyz",
		"012345678",
		"9",
	}

	var all strings.Builder
	for i, chunk := range chunks {
		n, err := buf.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("chunk %d Write(%q) = (%d, %v), want (%d, nil)", i, chunk, n, err, len(chunk))
		}
		all.WriteString(chunk)

		full := all.String()
		wantTruncated := len(full) > 10
		wantOut := full
		if len(wantOut) > 10 {
			wantOut = wantOut[len(wantOut)-10:]
		}
		gotOut, gotTruncated := buf.snapshot()
		if gotOut != wantOut || gotTruncated != wantTruncated {
			t.Fatalf("after chunk %d (%q): snapshot() = (%q, %v), want (%q, %v)", i, chunk, gotOut, gotTruncated, wantOut, wantTruncated)
		}
	}
}

func TestBoundedTerminalBufferSplitUTF8AtTruncationBoundary(t *testing.T) {
	t.Run("oversized write splits 4-byte rune", func(t *testing.T) {
		buf := newBoundedTerminalBuffer(5)
		_, _ = buf.Write([]byte("a🚀bc"))
		out, truncated := buf.snapshot()
		if !truncated {
			t.Fatalf("truncated = false, want true")
		}
		if out != "bc" {
			t.Fatalf("snapshot() = %q, want %q", out, "bc")
		}
		if !utf8.ValidString(out) {
			t.Fatalf("snapshot() = %q is not valid UTF-8", out)
		}
	})

	t.Run("wrapped write splits 4-byte rune", func(t *testing.T) {
		buf := newBoundedTerminalBuffer(5)
		_, _ = buf.Write([]byte("a🚀"))
		_, _ = buf.Write([]byte("bc"))
		out, truncated := buf.snapshot()
		if !truncated {
			t.Fatalf("truncated = false, want true")
		}
		if out != "bc" {
			t.Fatalf("snapshot() = %q, want %q", out, "bc")
		}
		if !utf8.ValidString(out) {
			t.Fatalf("snapshot() = %q is not valid UTF-8", out)
		}

		_, _ = buf.Write([]byte("de"))
		out, truncated = buf.snapshot()
		if !truncated || out != "bcde" {
			t.Fatalf("snapshot() after overwrite = (%q, %v), want (%q, true)", out, truncated, "bcde")
		}
	})

	t.Run("only continuation bytes remaining", func(t *testing.T) {
		buf := newBoundedTerminalBuffer(2)
		_, _ = buf.Write([]byte("🚀"))
		out, truncated := buf.snapshot()
		if !truncated || out != "" {
			t.Fatalf("snapshot() = (%q, %v), want (%q, true)", out, truncated, "")
		}
	})
}

func TestBoundedTerminalBufferConcurrentWriteAndSnapshot(t *testing.T) {
	const limit = 256
	buf := newBoundedTerminalBuffer(limit)

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := fmt.Appendf(nil, "worker-%d-line-🚀\n", id)
			for range 200 {
				if _, err := buf.Write(payload); err != nil {
					t.Errorf("Write error: %v", err)
					return
				}
			}
		}(g)
	}

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				out, truncated := buf.snapshot()
				if len(out) > limit {
					t.Errorf("snapshot length %d exceeds limit %d", len(out), limit)
					return
				}
				if truncated && !utf8.ValidString(out) {
					t.Errorf("truncated snapshot is not valid UTF-8: %q", out)
					return
				}
			}
		}()
	}

	wg.Wait()

	out, truncated := buf.snapshot()
	if !truncated {
		t.Fatalf("final truncated = false, want true")
	}
	if len(out) == 0 || len(out) > limit {
		t.Fatalf("final snapshot length = %d, want in (0, %d]", len(out), limit)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("final snapshot is not valid UTF-8")
	}
}

func BenchmarkBoundedTerminalBufferWrite(b *testing.B) {
	const (
		totalBytes = 16 << 20
		chunkBytes = 4 << 10
		chunks     = totalBytes / chunkBytes
	)
	chunk := bytes.Repeat([]byte("a"), chunkBytes)

	b.ReportAllocs()
	b.SetBytes(totalBytes)
	b.ResetTimer()

	for range b.N {
		buf := newBoundedTerminalBuffer(DefaultMaxTerminalOutputBytes)
		for range chunks {
			if _, err := buf.Write(chunk); err != nil {
				b.Fatalf("Write: %v", err)
			}
		}
	}
}
