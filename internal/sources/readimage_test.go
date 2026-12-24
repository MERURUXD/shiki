package sources

import (
	"bytes"
	"strings"
	"testing"
)

// TestReadImage checks that the expected size only sizes the buffer: the
// bytes read and the limit are the reader's, whatever size claims.
func TestReadImage(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("x", 3000)
	for _, size := range []int64{-1, 0, 10, 3000, 5000, maxImage + 1, 1 << 40} {
		got, err := readImage(strings.NewReader(body), size)
		if err != nil || string(got) != body {
			t.Errorf("size %d: read %d bytes, %v", size, len(got), err)
		}
	}
	big := bytes.NewReader(make([]byte, maxImage+100))
	if got, err := readImage(big, maxImage); err != nil || len(got) != maxImage+1 {
		t.Errorf("over the limit: read %d bytes, %v", len(got), err)
	}
}
