// Package zipdir bounds a ZIP archive's directory before archive/zip loads
// it. zip.NewReader makes a zip.File for every directory header it finds and
// does not stop at the count the archive declares: it reads until something
// that is not a header, then compares the two counts modulo 65536 only. So
// neither the declared count nor a check of len(zr.File) afterwards bounds
// what a crafted archive makes it allocate.
//
// The package imports only the standard library.
package zipdir

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"math"
)

const (
	endLen       = 22 // end of central directory record, without its comment
	locator64Len = 20 // zip64 end of central directory locator
	end64Len     = 56 // zip64 end of central directory record
	headerLen    = 46 // directory header, without name, extra and comment
	// endWindow is how far from the end archive/zip looks for the end record.
	endWindow = 65 * 1024

	endSig       = 0x06054b50
	locator64Sig = 0x07064b50
	end64Sig     = 0x06064b50
	headerSig    = 0x02014b50
)

// Exceeds reports whether the archive in r declares, or holds, more than
// limit directory entries. It walks the headers from where zip.NewReader would
// start, keeps none of them, and stops at the first past limit.
//
// An archive it cannot make sense of is not over the limit: zip.NewReader
// finds the directory by the same rules, so it refuses that archive before it
// loads an entry, and says what is wrong.
func Exceeds(r io.ReaderAt, size int64, limit int) bool {
	d, ok := findDirectory(r, size)
	if !ok {
		return false
	}
	if d.records > uint64(limit) {
		return true
	}
	for _, start := range d.starts {
		if walkExceeds(r, start, size, limit) {
			return true
		}
	}
	return false
}

// directory is what an archive's end record says of its directory.
type directory struct {
	records uint64
	// starts are the offsets archive/zip may read the directory from: where
	// the end record puts it counting back from itself, which allows for
	// bytes before the archive (a self-extractor's stub), and the declared
	// offset as it is, which archive/zip prefers when a header is there.
	// Both are walked, so its choice between them need not be copied here.
	starts []int64
}

// findDirectory follows archive/zip's readDirectoryEnd. A difference from it
// would let an archive show one directory here and load another.
func findDirectory(r io.ReaderAt, size int64) (directory, bool) {
	tail := make([]byte, max(min(size, endWindow), 0))
	if !readAt(r, tail, size-int64(len(tail))) {
		return directory{}, false
	}
	i := len(tail) - endLen
	for i >= 0 && binary.LittleEndian.Uint32(tail[i:]) != endSig {
		i--
	}
	if i < 0 || i+endLen+int(binary.LittleEndian.Uint16(tail[i+20:])) > len(tail) {
		return directory{}, false
	}
	endOff := size - int64(len(tail)) + int64(i)
	records := uint64(binary.LittleEndian.Uint16(tail[i+10:]))
	dirSize := uint64(binary.LittleEndian.Uint32(tail[i+12:]))
	dirOff := uint64(binary.LittleEndian.Uint32(tail[i+16:]))

	// Any one of the three at its maximum sends the reader to the zip64
	// record, if there is a locator for one.
	if records == math.MaxUint16 || dirSize == math.MaxUint32 || dirOff == math.MaxUint32 {
		if off, ok := find64(r, endOff); ok {
			rec := make([]byte, end64Len)
			if !readAt(r, rec, off) || binary.LittleEndian.Uint32(rec) != end64Sig {
				return directory{}, false
			}
			endOff = off
			records = binary.LittleEndian.Uint64(rec[32:])
			dirSize = binary.LittleEndian.Uint64(rec[40:])
			dirOff = binary.LittleEndian.Uint64(rec[48:])
		}
	}
	d := directory{records: records}
	if dirSize > math.MaxInt64 || dirOff > math.MaxInt64 {
		return d, true
	}
	start := endOff - int64(dirSize)
	if start < 0 || start >= size {
		return d, true
	}
	d.starts = append(d.starts, start)
	if int64(dirOff) < start {
		d.starts = append(d.starts, int64(dirOff))
	}
	return d, true
}

// find64 reads the zip64 locator before the end record at endOff. ok is false
// when there is none, and the 32-bit values stand.
func find64(r io.ReaderAt, endOff int64) (off int64, ok bool) {
	loc := make([]byte, locator64Len)
	if endOff < locator64Len || !readAt(r, loc, endOff-locator64Len) {
		return 0, false
	}
	if binary.LittleEndian.Uint32(loc) != locator64Sig ||
		binary.LittleEndian.Uint32(loc[4:]) != 0 || // the disk the record is on
		binary.LittleEndian.Uint32(loc[16:]) != 1 { // disks in all
		return 0, false
	}
	off = int64(binary.LittleEndian.Uint64(loc[8:]))
	return off, off >= 0
}

// walkExceeds reports whether more than limit whole directory headers follow
// one another from start.
func walkExceeds(r io.ReaderAt, start, size int64, limit int) bool {
	br := bufio.NewReaderSize(io.NewSectionReader(r, start, size-start), 32*1024)
	for n := 0; ; {
		h, err := br.Peek(headerLen)
		if err != nil || binary.LittleEndian.Uint32(h) != headerSig {
			return false
		}
		whole := headerLen + int(binary.LittleEndian.Uint16(h[28:])) + // name
			int(binary.LittleEndian.Uint16(h[30:])) + // extra
			int(binary.LittleEndian.Uint16(h[32:])) // comment
		if _, err := br.Discard(whole); err != nil {
			return false
		}
		if n++; n > limit {
			return true
		}
	}
}

// readAt fills b from off; an io.EOF beside a full read is no failure.
func readAt(r io.ReaderAt, b []byte, off int64) bool {
	n, err := r.ReadAt(b, off)
	return n == len(b) && (err == nil || errors.Is(err, io.EOF))
}
