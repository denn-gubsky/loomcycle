//go:build !race

// Not under the race detector: each is one goroutine working through a large
// input, which costs five to fifteen times as much there. CI runs them plain
// (scripts/ci/race-excluded-tests.sh).

package render

import (
	"context"
	"strings"
	"testing"
)

func TestWriteDOCX_StopsAtTheOutputCap(t *testing.T) {
	b := NewBuilder("x")
	pic := b.Image("image/png", tinyPNG, "p")
	d, _ := b.Finish()
	// Incompressible text: past MaxOutput even compressed.
	var sb strings.Builder
	seed := uint32(1)
	for sb.Len() < MaxOutput*5/4 {
		seed = seed*1664525 + 1013904223
		sb.WriteByte(byte('!' + seed>>24%90))
	}
	d.Blocks = []Node{pic, {Kind: KindParagraph, Children: []Node{{Kind: KindText, Text: sb.String()}}}}
	w := &countingDiscard{}
	if err := Write(context.Background(), w, d, FormatDOCX, Options{}); err == nil || w.n > MaxOutput {
		t.Fatalf("err = %v after %d bytes", err, w.n)
	}
}

func TestWriteEPUB_StopsAtTheOutputCap(t *testing.T) {
	w := &countingDiscard{}
	if err := Write(context.Background(), w, incompressibleDoc(t), FormatEPUB, Options{}); err == nil || w.n > MaxOutput {
		t.Fatalf("err = %v after %d bytes", err, w.n)
	}
}

func TestWriteODT_StopsAtTheOutputCap(t *testing.T) {
	d := incompressibleDoc(t)
	w := &countingDiscard{}
	if err := Write(context.Background(), w, d, FormatODT, Options{}); err == nil || w.n > MaxOutput {
		t.Fatalf("err = %v after %d bytes", err, w.n)
	}
}
