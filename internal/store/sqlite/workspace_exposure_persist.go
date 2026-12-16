package sqlite

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC IH P4a persistent-surface queries live in internal/store/sqlshared.
// A write that reads first runs under BEGIN IMMEDIATE (memberTx), as a
// member write does.

func (s *Store) WorkspaceExposureSetPersist(ctx context.Context, tenantID, id string, from, to *string, maxPerUser int) (bool, error) {
	return sqlshared.WorkspaceExposureSetPersistWith(ctx, tenantID, id, from, to, maxPerUser, s.memberTx(ctx))
}

func (s *Store) WorkspaceExposurePark(ctx context.Context, tenantID, id, runID, persist string, at time.Time) (bool, error) {
	return sqlshared.WorkspaceExposurePark(ctx, s.shared(), tenantID, id, runID, persist, at)
}

func (s *Store) WorkspaceExposureAdopt(ctx context.Context, tenantID, id, runID string, feedsFrom *string, at time.Time) (bool, error) {
	return sqlshared.WorkspaceExposureAdopt(ctx, s.shared(), tenantID, id, runID, feedsFrom, at)
}

func (s *Store) WorkspaceExposureListParked(ctx context.Context) ([]store.WorkspaceExposure, error) {
	return sqlshared.WorkspaceExposureListParked(ctx, s.shared())
}

func (s *Store) WorkspaceExposureListLiveBrief(ctx context.Context) ([]store.WorkspaceExposure, error) {
	return sqlshared.WorkspaceExposureListLiveBrief(ctx, s.shared())
}

func (s *Store) WorkspaceExposureAssetsPut(ctx context.Context, tenantID, id string, assets []store.WorkspaceExposureAsset) error {
	return sqlshared.WorkspaceExposureAssetsPutWith(ctx, tenantID, id, assets, s.memberTx(ctx))
}

func (s *Store) WorkspaceExposureAssetGet(ctx context.Context, tenantID, id, path string) (store.WorkspaceExposureAsset, error) {
	return sqlshared.WorkspaceExposureAssetGet(ctx, s.shared(), tenantID, id, path)
}

func (s *Store) ChannelDropWorkspaceChannels(ctx context.Context, tenantID, prefix string, names []string, keep bool) (int, error) {
	return sqlshared.ChannelDropWorkspaceChannels(ctx, s.shared(), tenantID, prefix, names, keep)
}

func (s *Store) UserLastDeletedAt(ctx context.Context, tenantID, subject string) (time.Time, bool, error) {
	return sqlshared.UserLastDeletedAt(ctx, s.shared(), tenantID, subject)
}

func (s *Store) UserDeletionMarks(ctx context.Context, tenantID, subject string) (int, error) {
	return sqlshared.UserDeletionMarks(ctx, s.shared(), tenantID, subject)
}

func (s *Store) WorkspaceExposureSetPresenceEvents(ctx context.Context, tenantID, id string, on bool) (bool, error) {
	return sqlshared.WorkspaceExposureSetPresenceEvents(ctx, s.shared(), tenantID, id, on)
}

func (s *Store) WorkspaceExposurePresenceNote(ctx context.Context, tenantID, id, subject, stream, role string, at, staleBefore, forgetBefore time.Time) error {
	return sqlshared.WorkspaceExposurePresenceNote(ctx, s.shared(), tenantID, id, subject, stream, role, at, staleBefore, forgetBefore)
}

func (s *Store) WorkspaceExposurePresenceLeave(ctx context.Context, tenantID, id, subject, stream, role string, at time.Time) error {
	return sqlshared.WorkspaceExposurePresenceLeave(ctx, s.shared(), tenantID, id, subject, stream, role, at)
}

func (s *Store) WorkspaceExposurePresenceList(ctx context.Context, tenantID, id string, since time.Time) ([]store.WorkspaceExposurePresence, error) {
	return sqlshared.WorkspaceExposurePresenceList(ctx, s.shared(), tenantID, id, since)
}

func (s *Store) WorkspaceExposurePresenceCountSubject(ctx context.Context, tenantID, subject string) (int, error) {
	return sqlshared.WorkspaceExposurePresenceCountSubject(ctx, s.shared(), tenantID, subject)
}

func (s *Store) WorkspaceExposurePresenceDeleteSubject(ctx context.Context, tenantID, subject string) (int, error) {
	return sqlshared.WorkspaceExposurePresenceDeleteSubject(ctx, s.shared(), tenantID, subject)
}

func (s *Store) WorkspaceExposurePresenceDrop(ctx context.Context, tenantID, id, subject, stream string) error {
	return sqlshared.WorkspaceExposurePresenceDrop(ctx, s.shared(), tenantID, id, subject, stream)
}
