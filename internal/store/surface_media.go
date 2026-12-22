package store

import (
	"context"
	"fmt"
	"time"
)

// SurfaceMediaStore persists the surface media store (RFC IR): the pictures,
// video and audio a FluidUI surface pins from a tenant's documents, volumes or
// run inbox, held once per tenant under the SHA-256 of their (checked,
// metadata-stripped) bytes, so a page loads them by hash without the run's
// authority. Every read takes the tenant and matches it in the query: no hash
// answers for another tenant's media.
//
// A media row lives while some exposure (a surface) refers to it; one nobody
// refers to is removed by SurfaceMediaCollect once it is older than a grace,
// so a picture stored just before the tree naming it lands is not collected
// in between.
type SurfaceMediaStore interface {
	// SurfaceMediaPut stores m for m.TenantID unless the tenant already holds
	// m.SHA256, and returns the stored row (without its bytes). m.SHA256 must
	// be the lower-hex SHA-256 of m.Data and m.Size its length. A put of a hash
	// the tenant holds adds nothing, is never refused on the bound and restarts
	// the row's grace (CreatedAt is set to now), so a re-pinned picture is not
	// collected under the surface about to name it. A new row that would take
	// the tenant's stored bytes over maxTenantBytes is refused with
	// *ErrSurfaceMediaQuota and nothing is written. Puts of one tenant are
	// serialised on the bound, so two cannot both pass it.
	SurfaceMediaPut(ctx context.Context, m SurfaceMedia, maxTenantBytes int64) (SurfaceMedia, error)
	// SurfaceMediaGet is tenantID's media sha256, bytes included;
	// *ErrNotFound when it is missing or another tenant's. One held in parts
	// (a committed stage) is refused rather than read whole: read it with
	// OpenSurfaceMedia.
	SurfaceMediaGet(ctx context.Context, tenantID, sha256 string) (SurfaceMedia, error)
	// SurfaceMediaMissing is the shas tenantID does not hold, in the order
	// given, each once; none when it holds them all. It reads no bytes.
	SurfaceMediaMissing(ctx context.Context, tenantID string, shas []string) ([]string, error)
	// SurfaceMediaUsage is the bytes of media tenantID stores.
	SurfaceMediaUsage(ctx context.Context, tenantID string) (int64, error)
	// SurfaceMediaSetRefs replaces the media exposureID of tenantID refers to
	// with shas, in one transaction. Every hash must be media the tenant
	// holds, else *ErrNotFound (Kind "surface_media") and the old set stays.
	// An empty shas drops the exposure's refs.
	SurfaceMediaSetRefs(ctx context.Context, tenantID, exposureID string, shas []string) error
	// WorkspaceExposureSetTreeMedia is WorkspaceExposureSetTree with the
	// exposure's refs replaced by shas in the same transaction. A lost
	// compare-and-set writes neither; an unheld hash refuses both.
	WorkspaceExposureSetTreeMedia(ctx context.Context, tenantID, id string, from, to *string, shas []string) (bool, error)
	// SurfaceMediaDropRefs drops every ref of exposureID of tenantID; the
	// media stay until SurfaceMediaCollect removes the ones left unreferenced.
	SurfaceMediaDropRefs(ctx context.Context, tenantID, exposureID string) error
	// SurfaceMediaCollect removes, across tenants, at most limit media that no
	// exposure refers to and whose CreatedAt is before olderThan, each with
	// its tenant's usage lowered in one transaction. One that fails does not
	// keep the rest; the counts are of what went, also beside an error.
	SurfaceMediaCollect(ctx context.Context, olderThan time.Time, limit int) (removed int, bytes int64, err error)
	// SurfaceMediaOfSubject is the media subject's own surfaces (exposures
	// whose user is subject) refer to in tenantID: only, those no other
	// user's surface refers to, and shared, those another's does too. An
	// erasure reads it before it closes the subject's surfaces.
	SurfaceMediaOfSubject(ctx context.Context, tenantID, subject string) (only, shared []string, err error)
	// SurfaceMediaRelease removes those of shas in tenantID that nothing
	// refers to now, whatever their age, and lowers the usage: an erasure's
	// step once the subject's surfaces are closed. A hash a surface still
	// refers to is kept.
	SurfaceMediaRelease(ctx context.Context, tenantID string, shas []string) (removed int, bytes int64, err error)

	// SurfaceMediaStat is SurfaceMediaGet without the bytes, for any media.
	SurfaceMediaStat(ctx context.Context, tenantID, sha256 string) (SurfaceMedia, error)
	// SurfaceMediaPart is part idx of tenantID's media: SurfaceMediaPartSize
	// bytes, the last part what is left. It reads any media, held in parts
	// or not.
	SurfaceMediaPart(ctx context.Context, tenantID, sha256 string, idx int) ([]byte, error)

	// A file whose hash is known only at its end, or too large for one
	// value, is staged (NewSurfaceMediaStage wraps these).
	//
	// SurfaceMediaStageOpen reserves size bytes against maxTenantBytes
	// (*ErrSurfaceMediaQuota past it) and returns the new stage's id. The
	// bytes count in the tenant's usage from here on. Unlike SurfaceMediaPut
	// it can refuse bytes the tenant already holds: their hash is not known
	// yet, so the copy needs its room until the commit drops it.
	SurfaceMediaStageOpen(ctx context.Context, tenantID string, size, maxTenantBytes int64) (id string, err error)
	// SurfaceMediaStagePut writes part idx, whole, replacing what it held.
	// *ErrNotFound for a stage that is gone, another tenant's or sealed.
	SurfaceMediaStagePut(ctx context.Context, tenantID, id string, idx int, data []byte) error
	// SurfaceMediaStagePart reads part idx back.
	SurfaceMediaStagePart(ctx context.Context, tenantID, id string, idx int) ([]byte, error)
	// SurfaceMediaStageCommit seals the stage against further writes, hashes
	// its parts and stores them as m.TenantID's media under that hash with
	// m's type and facts (its SHA256, Size and Data are not read). Where the
	// tenant holds the hash already the copy is dropped, its reservation
	// given back, and the held row's grace restarted. A stage with a part
	// missing is refused and stays, sealed, for a drop.
	SurfaceMediaStageCommit(ctx context.Context, id string, m SurfaceMedia) (SurfaceMedia, error)
	// SurfaceMediaStageDrop abandons a stage and gives its bytes back; one
	// that is gone is no error.
	SurfaceMediaStageDrop(ctx context.Context, tenantID, id string) error
	// SurfaceMediaStageCollect drops, across tenants, at most limit stages
	// nothing was written to since olderThan: a writer that died.
	SurfaceMediaStageCollect(ctx context.Context, olderThan time.Time, limit int) (removed int, bytes int64, err error)
}

// SurfaceMedia is one stored media file of a tenant, named by the SHA-256
// (lower hex) of Data. MediaType is the type its signature showed (image/png,
// video/mp4, ...). Width and Height are 0 for audio; Frames is 1 for a still
// picture and 0 when the format does not say. DurationMS is a video's or a
// sound's length, 0 for a picture.
type SurfaceMedia struct {
	TenantID  string `json:"tenant_id,omitempty"`
	SHA256    string `json:"sha256"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Frames    int    `json:"frames,omitempty"`
	// DurationMS is only stored by a stage's commit.
	DurationMS int64     `json:"duration_ms,omitempty"`
	Data       []byte    `json:"-"`
	CreatedAt  time.Time `json:"created_at"`
}

// ErrSurfaceMediaQuota refuses a media put that would take a tenant's stored
// surface media over its bound.
type ErrSurfaceMediaQuota struct {
	Used, Adding, Limit int64
}

func (e *ErrSurfaceMediaQuota) Error() string {
	return fmt.Sprintf("surface media over the tenant's bound: %d bytes stored, %d new, at most %d", e.Used, e.Adding, e.Limit)
}
