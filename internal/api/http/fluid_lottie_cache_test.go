package http

import (
	"fmt"
	"testing"
)

func TestLottieCache_KeepsTheLastFilesChecked(t *testing.T) {
	var c lottieCache
	file := func(w int) []byte {
		return fmt.Appendf(nil, `{"v":"5.7.0","fr":30,"ip":0,"op":60,"w":%d,"h":50,"layers":[]}`, w)
	}
	first := c.check(file(1))
	if len(first) == 0 {
		t.Fatal("a good file is refused")
	}
	if again := c.check(file(1)); &again[0] != &first[0] {
		t.Error("a file just checked is checked again")
	}
	if c.check([]byte("{}")) != nil || c.check([]byte("{}")) != nil {
		t.Error("a refused file is served")
	}
	for w := range 200 {
		c.check(file(w + 2))
	}
	for i := range c {
		if n := len(c[i].kept); n != 4 {
			t.Errorf("part %d keeps %d files, want 4", i, n)
		}
	}
	var last [4][32]byte
	for i := range c {
		last[i] = c[i].kept[3].raw
	}
	if c.check(nil) != nil {
		t.Error("no file is served")
	}
	for i := range c {
		if c[i].kept[3].raw != last[i] {
			t.Error("a missing file takes a place")
		}
	}
}
