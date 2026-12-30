package http

import (
	"context"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// Stands in for the seam the fix adds, so its tests compile on today's code.
// Removed by the fix.
type runTailTiming struct {
	base, max time.Duration
	now       func() time.Time
}

func defaultRunTailTiming() runTailTiming { return runTailTiming{} }

func (s *Server) withRunStreamReauth(r *http.Request) context.Context { return r.Context() }

func (s *Server) tailRunEvents(ctx context.Context, runID string, fromSeq int64, visit func(providers.Event) error, _ runTailTiming) error {
	return s.streamRunEvents(ctx, runID, fromSeq, visit)
}
