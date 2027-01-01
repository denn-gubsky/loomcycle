package fsops

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writtenAfterStat is a file another writer replaces the content of right
// after its size is taken. It counts what is then read of it.
type writtenAfterStat struct {
	*os.File
	write func()
	read  int64
}

func (w *writtenAfterStat) Stat() (fs.FileInfo, error) {
	fi, err := w.File.Stat()
	w.write()
	return fi, err
}

func (w *writtenAfterStat) Read(p []byte) (int, error) {
	n, err := w.File.Read(p)
	w.read += int64(n)
	return n, err
}

func TestReadWhole_BoundsTheReadNotOnlyTheStatedSize(t *testing.T) {
	const limit = 100
	for _, c := range []struct {
		name           string
		stated, held   int
		maxBytes, size int64
		read           int64
	}{
		{"at the limit", limit, limit, limit, limit, limit},
		{"stated over the limit", limit + 1, limit + 1, limit, limit + 1, 0},
		{"grown far over", 10, 1 << 20, limit, limit + 1, limit + 1},
		{"grown one byte over", 10, limit + 1, limit, limit + 1, limit + 1},
		{"grown to the limit", 10, limit, limit, limit, limit},
		{"stated empty", 0, 1 << 20, limit, limit + 1, limit + 1},
		{"no limit", 10, 20, math.MaxInt64, 20, 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "f")
			writeFile(t, p, strings.Repeat("x", c.stated))
			f, err := os.Open(p)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			w := &writtenAfterStat{File: f, write: func() { writeFile(t, p, strings.Repeat("x", c.held)) }}
			data, size, err := ReadWhole(w, c.maxBytes)
			if err != nil || size != c.size {
				t.Fatalf("size = %d, %v; want %d", size, err, c.size)
			}
			if w.read != c.read {
				t.Errorf("%d bytes read, want %d", w.read, c.read)
			}
			if over := size > c.maxBytes; over != (data == nil) || !over && len(data) != c.held {
				t.Errorf("over = %v with %d bytes returned", over, len(data))
			}
		})
	}
}
