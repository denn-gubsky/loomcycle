package http

import (
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/convert"
)

// The conversion pool's refused worker streams are counted by stream and
// reason, with the replica's labels.
func TestWriteConversionMetrics_ReportsRefusedStreams(t *testing.T) {
	var b strings.Builder
	writeConversionMetrics(&b, `{replica="r1"}`, convert.PoolStats{Workers: 1,
		Jobs:           map[string]uint64{"extract/ok": 2},
		StreamsRefused: map[string]uint64{"work/over_limit": 7, "attach/pending": 1}})
	out := b.String()
	for _, want := range []string{
		`loomcycle_conversion_jobs_total{kind="extract",outcome="ok",replica="r1"} 2`,
		`loomcycle_conversion_streams_refused_total{reason="over_limit",replica="r1",stream="work"} 7`,
		`loomcycle_conversion_streams_refused_total{reason="pending",replica="r1",stream="attach"} 1`,
		"# TYPE loomcycle_conversion_streams_refused_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
