package zipdir

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// crafted is an archive of nothing but a directory: held headers, declared as
// declared, after prefix bytes the end record does not know of.
func crafted(held, declared int, prefix string) []byte {
	h := make([]byte, headerLen)
	binary.LittleEndian.PutUint32(h, headerSig)
	dir := bytes.Repeat(h, held)
	end := make([]byte, endLen)
	binary.LittleEndian.PutUint32(end, endSig)
	binary.LittleEndian.PutUint16(end[8:], uint16(declared))
	binary.LittleEndian.PutUint16(end[10:], uint16(declared))
	binary.LittleEndian.PutUint32(end[12:], uint32(len(dir)))
	return append(append([]byte(prefix), dir...), end...)
}

// zip64 puts a zip64 record and locator before arc's end record, which then
// holds the values that send a reader to them.
func zip64(arc []byte, records uint64) []byte {
	i := len(arc) - endLen
	out := append([]byte(nil), arc[:i]...)
	rec := make([]byte, end64Len)
	binary.LittleEndian.PutUint32(rec, end64Sig)
	binary.LittleEndian.PutUint64(rec[4:], end64Len-12)
	binary.LittleEndian.PutUint64(rec[24:], records)
	binary.LittleEndian.PutUint64(rec[32:], records)
	binary.LittleEndian.PutUint64(rec[40:], uint64(binary.LittleEndian.Uint32(arc[i+12:])))
	binary.LittleEndian.PutUint64(rec[48:], uint64(binary.LittleEndian.Uint32(arc[i+16:])))
	loc := make([]byte, locator64Len)
	binary.LittleEndian.PutUint32(loc, locator64Sig)
	binary.LittleEndian.PutUint64(loc[8:], uint64(i))
	binary.LittleEndian.PutUint32(loc[16:], 1)
	end := append([]byte(nil), arc[i:]...)
	for _, at := range []int{8, 10, 12, 14, 16, 18} {
		binary.LittleEndian.PutUint16(end[at:], 0xFFFF)
	}
	return append(append(append(out, rec...), loc...), end...)
}

func exceeds(arc []byte, limit int) bool {
	return Exceeds(bytes.NewReader(arc), int64(len(arc)), limit)
}

// Each archive here is one zip.NewReader loads in full, so a walk that
// missed its directory would let it through.
func TestExceeds_CountsWhatTheReaderWouldLoad(t *testing.T) {
	const held = 100 + 65536
	// A directory at the declared offset, which the reader prefers, behind a
	// short one where the end record's own position puts it.
	short := crafted(0, 0, "")
	binary.LittleEndian.PutUint32(short[12:], 0)
	atOffset := append(crafted(held, 100, "")[:held*headerLen], "gap"...)
	atOffset = append(atOffset, short...)
	binary.LittleEndian.PutUint16(atOffset[len(atOffset)-endLen+10:], 100)

	commented := crafted(held, 100, "")
	binary.LittleEndian.PutUint16(commented[len(commented)-2:], 2000)
	commented = append(commented, strings.Repeat("c", 2000)...)

	for name, arc := range map[string][]byte{
		"plain":              crafted(held, 100, ""),
		"prefix":             crafted(held, 100, "#!/bin/sh\n"),
		"comment":            commented,
		"trailing bytes":     append(crafted(held, 100, ""), "tail"...),
		"zip64":              zip64(crafted(held, 100, ""), 100),
		"zip64 after prefix": zip64(crafted(held, 100, "#!/bin/sh\n"), 100),
		"at the offset":      atOffset,
	} {
		t.Run(name, func(t *testing.T) {
			zr, err := zip.NewReader(bytes.NewReader(arc), int64(len(arc)))
			if err != nil || len(zr.File) != held {
				t.Fatalf("the fixture is not one the reader loads: %v", err)
			}
			if !exceeds(arc, held-1) {
				t.Error("an archive over the limit passed")
			}
			if exceeds(arc, held) {
				t.Error("an archive at the limit was refused")
			}
		})
	}
}

func TestExceeds_DeclaredCountAloneIsEnough(t *testing.T) {
	if !exceeds(crafted(1, 65534, ""), 1000) {
		t.Error("a declared count over the limit passed")
	}
	if !exceeds(zip64(crafted(1, 1, ""), 1<<40), 1000) {
		t.Error("a zip64 count over the limit passed")
	}
}

func TestExceeds_HonestArchivesPass(t *testing.T) {
	// 70,000 entries is past the 16-bit count, so archive/zip writes zip64.
	for _, n := range []int{0, 1, 70000} {
		var buf bytes.Buffer
		buf.WriteString("stub")
		zw := zip.NewWriter(&buf)
		zw.SetOffset(4)
		for i := range n {
			if _, err := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("d/%d.txt", i), Comment: "note"}); err != nil {
				t.Fatal(err)
			}
		}
		_ = zw.SetComment("an archive's comment")
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if exceeds(buf.Bytes(), n) {
			t.Errorf("%d entries refused at a limit of %d", n, n)
		}
		if n > 0 && !exceeds(buf.Bytes(), n-1) {
			t.Errorf("%d entries passed a limit of %d", n, n-1)
		}
	}
}

func TestExceeds_WalkKeepsNothing(t *testing.T) {
	arc := crafted(100+2*65536, 100, "")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	over := exceeds(arc, 100_000)
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; !over || got > 1<<20 {
		t.Errorf("over = %v, %d bytes allocated, want at most 1 MiB", over, got)
	}
}

// FuzzExceeds holds the walk to archive/zip's own: whatever the bytes, an
// archive the reader loads past the limit is one Exceeds reports.
func FuzzExceeds(f *testing.F) {
	for _, arc := range [][]byte{
		nil, crafted(0, 0, ""), crafted(3, 3, ""), crafted(3, 3, "stub"),
		zip64(crafted(3, 3, ""), 3), zip64(crafted(3, 3, "stub"), 3),
	} {
		f.Add(arc)
	}
	f.Fuzz(func(t *testing.T, arc []byte) {
		const limit = 2
		over := exceeds(arc, limit)
		zr, err := zip.NewReader(bytes.NewReader(arc), int64(len(arc)))
		if zr == nil && err != nil {
			return
		}
		if len(zr.File) > limit && !over {
			t.Fatalf("the reader loads %d entries, over the limit of %d", len(zr.File), limit)
		}
	})
}
