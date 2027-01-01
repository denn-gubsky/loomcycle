package fsops

import (
	"io"
	"io/fs"
	"math"
)

// ReadWhole reads f from its start to its end when it holds at most maxBytes,
// and leaves closing it to the caller. A size over maxBytes is the refusal:
// the file holds at least that many bytes, and data is nil.
//
// A file whose stated size is over maxBytes is refused unread. That size is
// only what the file said then: it may grow before it is read, and some
// filesystems (procfs) state 0 for a file with content, so the read has the
// same limit.
func ReadWhole(f fs.File, maxBytes int64) (data []byte, size int64, err error) {
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if info.Size() > maxBytes {
		return nil, info.Size(), nil
	}
	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++ // one byte more tells a longer file from one at the limit
	}
	data, err = io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, 0, err
	}
	if size = int64(len(data)); size > maxBytes {
		return nil, size, nil
	}
	return data, size, nil
}
