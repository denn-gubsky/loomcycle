package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"time"
)

// SurfaceMediaPartSize is the size of every part of a medium but its last.
const SurfaceMediaPartSize = 1 << 20

// SurfaceMediaPartLen is the length of part idx of a medium of size bytes, 0
// when it has no such part.
func SurfaceMediaPartLen(size int64, idx int) int {
	if idx < 0 || int64(idx) > math.MaxInt64/SurfaceMediaPartSize {
		return 0
	}
	return int(max(0, min(size-int64(idx)*SurfaceMediaPartSize, SurfaceMediaPartSize)))
}

// surfaceMediaParts reads a medium's bytes part by part, keeping the last one
// read, so a small sequential read does not fetch a part each time. Not safe
// for concurrent use.
type surfaceMediaParts struct {
	size int64
	part func(idx int) ([]byte, error)
	idx  int
	data []byte // part idx, nil when none is kept
}

func (p *surfaceMediaParts) load(idx int) ([]byte, error) {
	if p.data != nil && p.idx == idx {
		return p.data, nil
	}
	p.data = nil
	data, err := p.part(idx)
	if err != nil {
		return nil, err
	}
	if len(data) != SurfaceMediaPartLen(p.size, idx) {
		return nil, io.ErrUnexpectedEOF
	}
	p.idx, p.data = idx, data
	return data, nil
}

// ReadAt implements io.ReaderAt.
func (p *surfaceMediaParts) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("surface media: negative offset")
	}
	n := 0
	for n < len(b) {
		if off >= p.size {
			return n, io.EOF
		}
		data, err := p.load(int(off / SurfaceMediaPartSize))
		if err != nil {
			return n, err
		}
		c := copy(b[n:], data[off%SurfaceMediaPartSize:])
		n += c
		off += int64(c)
	}
	return n, nil
}

// OpenSurfaceMedia reads m, a row SurfaceMediaStat returned, holding one part
// in memory at a time. It serves ranges (http.ServeContent). ctx bounds every
// read; one reader is for one goroutine.
func OpenSurfaceMedia(ctx context.Context, s SurfaceMediaStore, m SurfaceMedia) *io.SectionReader {
	return io.NewSectionReader(&surfaceMediaParts{size: m.Size, part: func(idx int) ([]byte, error) {
		return s.SurfaceMediaPart(ctx, m.TenantID, m.SHA256, idx)
	}}, 0, m.Size)
}

// SurfaceMediaStage is a medium being written: filled from a source, read
// back and changed in place while it is checked, then committed or dropped.
// Not safe for concurrent use.
type SurfaceMediaStage struct {
	surfaceMediaParts
	s      SurfaceMediaStore
	ctx    context.Context
	tenant string
	id     string
}

// NewSurfaceMediaStage opens a stage of exactly size bytes for tenantID,
// reserving them against maxTenantBytes (*ErrSurfaceMediaQuota past it). The
// caller ends it with Commit or Drop.
func NewSurfaceMediaStage(ctx context.Context, s SurfaceMediaStore, tenantID string, size, maxTenantBytes int64) (*SurfaceMediaStage, error) {
	id, err := s.SurfaceMediaStageOpen(ctx, tenantID, size, maxTenantBytes)
	if err != nil {
		return nil, err
	}
	st := &SurfaceMediaStage{s: s, ctx: ctx, tenant: tenantID, id: id}
	st.size = size
	st.part = func(idx int) ([]byte, error) { return s.SurfaceMediaStagePart(ctx, tenantID, id, idx) }
	return st, nil
}

// Size is the stage's length in bytes.
func (st *SurfaceMediaStage) Size() int64 { return st.size }

// Fill writes the stage from r, which must hold exactly its size: a source
// that grew or shrank since it was measured is refused.
func (st *SurfaceMediaStage) Fill(r io.Reader) error {
	st.data = nil
	buf := make([]byte, SurfaceMediaPartSize)
	for idx := 0; ; idx++ {
		n := SurfaceMediaPartLen(st.size, idx)
		if n == 0 {
			break
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("surface media: the source ended before its %d bytes", st.size)
			}
			return err
		}
		if err := st.s.SurfaceMediaStagePut(st.ctx, st.tenant, st.id, idx, buf[:n]); err != nil {
			return err
		}
	}
	switch _, err := io.ReadFull(r, buf[:1]); {
	case err == nil:
		return fmt.Errorf("surface media: the source is longer than its %d bytes", st.size)
	case errors.Is(err, io.EOF):
		return nil
	default:
		return err
	}
}

// WriteAt implements io.WriterAt over the filled stage; it never lengthens
// it.
func (st *SurfaceMediaStage) WriteAt(b []byte, off int64) (int, error) {
	if off < 0 || off > st.size || int64(len(b)) > st.size-off {
		return 0, errors.New("surface media: write outside the stage")
	}
	n := 0
	for n < len(b) {
		idx := int(off / SurfaceMediaPartSize)
		data, err := st.load(idx)
		if err != nil {
			return n, err
		}
		c := copy(data[off%SurfaceMediaPartSize:], b[n:])
		if err := st.s.SurfaceMediaStagePut(st.ctx, st.tenant, st.id, idx, data); err != nil {
			st.data = nil // the kept part no longer matches the store
			return n, err
		}
		n += c
		off += int64(c)
	}
	return n, nil
}

// Commit makes the stage the tenant's medium, with m's type and facts, under
// the hash of its bytes, and returns the row.
func (st *SurfaceMediaStage) Commit(m SurfaceMedia) (SurfaceMedia, error) {
	m.TenantID = st.tenant
	return st.s.SurfaceMediaStageCommit(st.ctx, st.id, m)
}

// Drop abandons the stage and gives its bytes back, also when the stage's
// own context is over. After a Commit it does nothing.
func (st *SurfaceMediaStage) Drop() error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(st.ctx), 30*time.Second)
	defer cancel()
	return st.s.SurfaceMediaStageDrop(ctx, st.tenant, st.id)
}
