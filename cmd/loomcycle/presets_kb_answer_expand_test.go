package main

import (
	"strings"
	"testing"
)

// RFC HC P3c: section expansion. A hit that is a subsection is read as its
// parent section, the parent's own text and then its children's. Off in the
// shipped CONFIG; a measurement arm's copy turns it on.

// expandOn turns P3c on in kb/answer's CONFIG, as the arm's copy does. It
// fails the test when the shipped default is not the one it replaces.
func expandOn(t *testing.T) func(string) string {
	return func(code string) string {
		const off = "expand: false,"
		if strings.Count(code, off) != 1 {
			t.Fatalf("kb/answer's CONFIG must hold %q exactly once", off)
		}
		return strings.Replace(code, off, "expand: true,", 1)
	}
}

// expandFake: chunk 1 and chunk 2 are subsections of section 20, which sits
// under the document's root (chunk 30); chunk 3 is a top-level section under
// the same root. The search returns 1, 2, 3.
func expandFake(reply string) *answerFake {
	f := answerFakeOf(3, reply)
	root, sec := answerChunk(30), answerChunk(20)
	f.bodies[root] = "The whole guide."
	f.bodies[sec] = "Eligibility."
	f.docTitles[answerDocOf(sec)] = "Guide 0"
	f.parents = map[string]string{
		answerChunk(1): sec, answerChunk(2): sec,
		sec:            root, answerChunk(3): root,
	}
	return f
}

func TestKbAnswer_ExpandIsOffInTheShippedConfig(t *testing.T) {
	f := expandFake("ANSWER: Yes\nSOURCES: S1")
	runAnswer(t, f, answerTrusted("Can I apply?"))
	for _, c := range f.docCalls {
		if c["op"] == "query_chunks" {
			t.Fatalf("the shipped kb/answer listed children: %v", c)
		}
	}
	blk := readBlock(t, f)
	if strings.Contains(blk, answerChunk(20)) || !strings.Contains(blk, "S1 | "+answerChunk(1)+" |") {
		t.Errorf("with expand off the hits are read as they are; block:\n%s", blk)
	}
}

// TestKbAnswer_ExpandReadsTheParentSectionOnceWithItsChildren: chunk 1 brings
// section 20 with both children's text, chunk 2 then adds nothing (its parent
// is held), and chunk 3, whose parent is the document's root, is read as it
// is. A citation of the expanded row links the parent section.
func TestKbAnswer_ExpandReadsTheParentSectionOnceWithItsChildren(t *testing.T) {
	f := expandFake("ANSWER: Yes\nSOURCES: S1")
	out := runAnswerCode(t, f, answerTrusted("Can I apply?"), expandOn(t))
	blk := readBlock(t, f)
	want := "S1 | " + answerChunk(20) + " | Guide 0 > Section 20 | Eligibility. Section 01: The text of section 1. Section 02: The text of section 2."
	if !strings.Contains(blk, want+"\n") {
		t.Errorf("block lacks the expanded row %q:\n%s", want, blk)
	}
	if !strings.Contains(blk, "S2 | "+answerChunk(3)+" | ") || strings.Contains(blk, "S3 |") {
		t.Errorf("chunk 2 must add nothing and chunk 3 stay itself as S2; block:\n%s", blk)
	}
	if strings.Contains(blk, "The whole guide.") {
		t.Errorf("a top-level section must not expand to the document's root; block:\n%s", blk)
	}
	if got := answerFirst(t, out); got[0] != "found" || got[1] != "2" {
		t.Errorf("FIRST = %v, want found over 2 sections", got)
	}
	if !strings.Contains(out, "(loom:chunk/"+answerChunk(20)+"?scope=tenant)") {
		t.Errorf("S1 must link the parent section:\n%s", out)
	}
}

// TestKbAnswer_ExpandKeepsTheHitWhenItsParentCannotBeRead: a failed read of
// the parent is no reason to lose the hit.
func TestKbAnswer_ExpandKeepsTheHitWhenItsParentCannotBeRead(t *testing.T) {
	f := expandFake("ANSWER: Yes\nSOURCES: S1")
	delete(f.bodies, answerChunk(20))
	runAnswerCode(t, f, answerTrusted("Can I apply?"), expandOn(t))
	blk := readBlock(t, f)
	for _, n := range []int{1, 2, 3} {
		if !strings.Contains(blk, " | "+answerChunk(n)+" | ") {
			t.Errorf("chunk %d must be read as it is when its parent cannot be; block:\n%s", n, blk)
		}
	}
}
