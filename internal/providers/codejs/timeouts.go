package codejs

import (
	"time"

	"github.com/dlclark/regexp2"

	"github.com/denn-gubsky/loomcycle/internal/providers/codeslots"
)

const (
	// maxStretch bounds the JavaScript between two tool calls. It holds however
	// large the run's budget is, for the sake of matchTimeout. A turn replays the
	// stretches before the new one, and each has this long again.
	maxStretch = 5 * time.Minute

	// matchTimeout ends a match of goja's backtracking regular-expression
	// engine, so an abandoned one frees its core. goja reports a match that
	// timed out as "no match", which a body would act on, so it must end only
	// after the turn was interrupted and abandoned: later than maxStretch.
	matchTimeout = maxStretch + codeslots.Grace + 3*time.Second
)

// This writes another package's global, the one place that does. The engine
// reads its default when goja compiles a pattern, and goja offers no way to pass
// a timeout in. It is set at start, before any pattern is compiled, and never
// again; nothing else in the process uses the engine.
func init() { regexp2.DefaultMatchTimeout = matchTimeout }
