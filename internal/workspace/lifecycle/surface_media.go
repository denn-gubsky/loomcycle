package lifecycle

import (
	"context"
	"time"
)

// RFC IR §4.2: a pinned surface medium lives while a surface refers to it,
// and goes a grace after the last one does. The grace covers a medium put
// just before the tree naming it lands, and a write that lost its
// compare-and-set after pinning.
const (
	SurfaceMediaGrace = 24 * time.Hour
	// surfaceMediaStageGrace is how long a stage may go without a write
	// before its writer counts as dead. Far shorter than the media's: a live
	// writer touches its stage with every part, and a dead one's bytes are
	// held against the tenant's bound.
	surfaceMediaStageGrace = time.Hour
	// surfaceMediaBatch and surfaceMediaBatches bound one sweep's work; a
	// backlog larger than that is taken up by the next sweeps.
	surfaceMediaBatch   = 500
	surfaceMediaBatches = 4
)

// surfaceMediaCollector is the store's collection of unreferenced surface
// media. A store without it (a test's) collects nothing.
type surfaceMediaCollector interface {
	SurfaceMediaCollect(ctx context.Context, olderThan time.Time, limit int) (removed int, bytes int64, err error)
	SurfaceMediaStageCollect(ctx context.Context, olderThan time.Time, limit int) (removed int, bytes int64, err error)
}

// sweepSurfaceMedia removes the surface media no surface has referred to
// for SurfaceMediaGrace, and the stages nobody writes any more, every
// tenant's.
func (m *Manager) sweepSurfaceMedia(ctx context.Context) {
	c, ok := m.store.(surfaceMediaCollector)
	if !ok {
		return
	}
	if n, b, err := c.SurfaceMediaStageCollect(ctx, m.now().Add(-surfaceMediaStageGrace), surfaceMediaBatch); err != nil {
		m.log.Warn("cannot collect abandoned surface media stages", "err", err, "removed", n, "bytes", b)
	} else if n > 0 {
		m.log.Info("collected abandoned surface media stages", "removed", n, "bytes", b)
	}
	before := m.now().Add(-SurfaceMediaGrace)
	var removed int
	var freed int64
	for range surfaceMediaBatches {
		n, b, err := c.SurfaceMediaCollect(ctx, before, surfaceMediaBatch)
		if err != nil {
			m.log.Warn("cannot collect unreferenced surface media", "err", err, "removed", removed+n, "bytes", freed+b)
			return
		}
		removed += n
		freed += b
		if n < surfaceMediaBatch {
			break
		}
	}
	if removed > 0 {
		m.log.Info("collected unreferenced surface media", "removed", removed, "bytes", freed)
	}
}
