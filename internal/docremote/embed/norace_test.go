//go:build !race

// Not under the race detector: each is one goroutine working through a large
// input, which costs five to fifteen times as much there. CI runs them plain
// (scripts/ci/race-excluded-tests.sh).

package embed

import (
	"os"
	"strings"
	"testing"
	"time"
)

// The remote decides how long body is, so the work grows with its size only.
func TestRestore_IsLinearInTheRemotesText(t *testing.T) {
	body := strings.Repeat("`c` !\\[\\[/a\\]\\] ", 400_000) // 6.8 MB
	local := strings.Repeat("![[/a]] ", 2_000)
	start := time.Now()
	got := Restore(body, local, esc)
	took := time.Since(start)
	if n := strings.Count(got, "![[/a]]"); n != 2_000 {
		t.Errorf("Restore gave back %d embeds, want the 2000 held", n)
	}
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && took > 30*time.Second {
		t.Errorf("Restore took %s", took)
	}
}
