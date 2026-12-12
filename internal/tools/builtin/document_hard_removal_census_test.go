package builtin

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// RFC HW Q11: only a caller's delete_document / delete_chunk soft-deletes; the
// runtime's own removals stay hard. A call the runtime makes itself must carry
// withHardRemoval, or it leaves a restorable copy nobody asked for. This census
// finds every such call in the package's production code: a direct
// deleteDocument / deleteChunk call outside the dispatch, and a delete op built as
// a map for execOp / Execute / dispatch.
func TestDocumentDelete_EveryRuntimeRemovalIsHard(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`\bd\.(deleteDocument|deleteChunk)\(`)
	opLit := regexp.MustCompile(`"op":\s*"delete_(document|chunk)"`)
	var bad []string
	found := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(src), "\n")
		for i, l := range lines {
			if !call.MatchString(l) && !opLit.MatchString(l) {
				continue
			}
			// The dispatch itself: the caller's own op.
			if strings.Contains(l, "return d.deleteDocument(ctx, key, mscope, in)") || strings.Contains(l, "return d.deleteChunk(ctx, key, mscope, in)") {
				continue
			}
			found++
			// A rollback's writes run under the rollback's own ctx, wrapped once
			// where the run is built (checked below).
			if strings.Contains(l, "r.write(") && f == "document_ontology_rollback.go" {
				if !strings.Contains(string(src), "ctx: withHardRemoval(ctx)") {
					bad = append(bad, f+": the rollback run's ctx is not withHardRemoval")
				}
				continue
			}
			window := strings.Join(lines[i:min(i+4, len(lines))], "\n")
			if !strings.Contains(window, "withHardRemoval(") {
				bad = append(bad, f+":"+strconv.Itoa(i+1)+": "+strings.TrimSpace(l))
			}
		}
	}
	if found < 7 {
		t.Fatalf("found only %d runtime delete calls: the scan is broken", found)
	}
	for _, b := range bad {
		t.Errorf("a runtime delete without withHardRemoval (it would soft-delete and leave a restorable copy):\n\t%s", b)
	}
}
