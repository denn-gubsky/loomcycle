package builtin

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// F-10: raw query_chunks sql= ran under the runtime's statement timeout (30 s by
// default) on a SQLite scope's one connection, so a runaway statement stalled
// every Document op of the scope for that long. The raw escape hatch is cut at
// rawQueryChunksTimeout (5 s). The fixture sets no statement timeout of its
// own, so only that limit can stop the statement; the test's own 20 s deadline
// is the backstop that tells a slow cut from none.
func TestQueryChunks_RawSQLIsCutAtItsOwnShortTimeout(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	if _, res := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"x"}`); res.IsError {
		t.Fatalf("create_document: %s", res.Text)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start := time.Now()
	_, res := docExec(t, d, cctx, `{"op":"query_chunks","scope":"user","sql":"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT count(*) FROM c"}`)
	elapsed := time.Since(start)
	if !res.IsError {
		t.Fatalf("a runaway raw statement returned: %s", res.Text)
	}
	if !strings.Contains(res.Text, "limit") {
		t.Errorf("the refusal does not say the statement hit its limit: %s", res.Text)
	}
	// LOOMCYCLE_TEST_SKIP_TIMING=1 (set by CI on pull requests, where a loaded
	// shared runner makes wall-clock bounds flaky) checks the refusal only: its
	// text above already tells the 5 s cut from the test's own 20 s deadline.
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
		t.Log("elapsed time not checked: LOOMCYCLE_TEST_SKIP_TIMING is set")
		return
	}
	if elapsed > rawQueryChunksTimeout+3*time.Second {
		t.Fatalf("the raw statement ran %v, want it cut near %v: %s", elapsed, rawQueryChunksTimeout, res.Text)
	}
}
