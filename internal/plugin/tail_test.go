package plugin

import (
	"bytes"
	"testing"
)

func TestTailBounds(t *testing.T) {
	t.Parallel()
	const limit = 4 << 10
	tail := &tail{max: limit}
	diagnostic := append(bytes.Repeat([]byte("old\n"), limit), bytes.Repeat([]byte("new\n"), limit/4)...)
	if n, err := tail.Write(diagnostic); n != len(diagnostic) || err != nil {
		t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(diagnostic))
	}
	if got := tail.String(); got != string(diagnostic[len(diagnostic)-limit:]) {
		t.Fatalf("oversized write retained the wrong suffix (%d bytes)", len(got))
	}
	tail.reset()
	if got := cap(tail.buf); got > limit {
		t.Fatalf("capacity after reset = %d; want at most %d", got, limit)
	}
}

func TestTailDiagnostics(t *testing.T) {
	t.Parallel()
	tail := &tail{max: 8}
	for _, step := range []struct{ write, want string }{
		{"", ""},
		{"abc", "abc"},
		{"defgh", "abcdefgh"},
		{"ij", "cdefghij"},
		{"klmnop", "ijklmnop"},
		{"!", "jklmnop!"},
		{"prefix-QRSTUVWX", "QRSTUVWX"},
		{"yz", "STUVWXyz"},
		{"12345678", "12345678"},
	} {
		if n, err := tail.Write([]byte(step.write)); n != len(step.write) || err != nil {
			t.Fatalf("Write(%q) = %d, %v; want %d, nil", step.write, n, err, len(step.write))
		}
		if got := tail.String(); got != step.want {
			t.Fatalf("after writing %q: got %q; want %q", step.write, got, step.want)
		}
	}
	tail.Write([]byte("!"))
	tail.reset()
	if got := tail.String(); got != "" {
		t.Fatalf("String after reset = %q; want empty", got)
	}
	tail.Write([]byte("next"))
	if got := tail.String(); got != "next" {
		t.Fatalf("String after reuse = %q; want next", got)
	}
}
