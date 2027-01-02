package postgres

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// Auth guard detection records (RFC JB) — the shared-dialect implementation
// (sqlshared/auth_guard.go).

func (s *Store) AuthGuessRecord(ctx context.Context, guesses []store.AuthGuess, limits store.AuthGuessLimits) error {
	return sqlshared.AuthGuessRecord(ctx, s.shared(), guesses, limits)
}

func (s *Store) AuthGuessTally(ctx context.Context, target string, since time.Time) (credentials, sources int, err error) {
	return sqlshared.AuthGuessTally(ctx, s.shared(), target, since)
}

func (s *Store) AuthGuessSourceTally(ctx context.Context, source, target string, since time.Time) (int, error) {
	return sqlshared.AuthGuessSourceTally(ctx, s.shared(), source, target, since)
}

func (s *Store) AuthSourceGet(ctx context.Context, source string) (store.AuthSourceRow, error) {
	return sqlshared.AuthSourceGet(ctx, s.shared(), source)
}

func (s *Store) AuthSourceKnow(ctx context.Context, source string, until time.Time) error {
	return sqlshared.AuthSourceKnow(ctx, s.shared(), source, until)
}

func (s *Store) AuthSourceCatch(ctx context.Context, row store.AuthSourceRow, max int) (bool, error) {
	return sqlshared.AuthSourceCatch(ctx, s.shared(), row, max)
}

func (s *Store) AuthSourceReal(ctx context.Context, alarm store.AuthAlarmRow) (bool, error) {
	return sqlshared.AuthSourceReal(ctx, s.shared(), alarm)
}

func (s *Store) AuthSourceRelease(ctx context.Context, source string, now, knownUntil time.Time) (bool, error) {
	return sqlshared.AuthSourceRelease(ctx, s.shared(), source, now, knownUntil)
}

func (s *Store) AuthSourceListCaught(ctx context.Context, now time.Time, limit int) ([]store.AuthSourceRow, error) {
	return sqlshared.AuthSourceListCaught(ctx, s.shared(), now, limit)
}

func (s *Store) AuthAttackOpen(ctx context.Context, row store.AuthAttackRow, alarm store.AuthAlarmRow) (bool, error) {
	return sqlshared.AuthAttackOpen(ctx, s.shared(), row, alarm)
}

func (s *Store) AuthAttackRunning(ctx context.Context, target string) (store.AuthAttackRow, bool, error) {
	return sqlshared.AuthAttackRunning(ctx, s.shared(), target)
}

func (s *Store) AuthAttackLastEnd(ctx context.Context, target string) (time.Time, error) {
	return sqlshared.AuthAttackLastEnd(ctx, s.shared(), target)
}

func (s *Store) AuthAttackAdvance(ctx context.Context, id string, p store.AuthAttackProgress) error {
	return sqlshared.AuthAttackAdvance(ctx, s.shared(), id, p)
}

func (s *Store) AuthAttackEndIdle(ctx context.Context, idleBefore, now time.Time, newAlarm func(store.AuthAttackRow) store.AuthAlarmRow) ([]store.AuthAttackRow, error) {
	return sqlshared.AuthAttackEndIdle(ctx, s.shared(), idleBefore, now, newAlarm)
}

func (s *Store) AuthAttackList(ctx context.Context, limit int) ([]store.AuthAttackRow, error) {
	return sqlshared.AuthAttackList(ctx, s.shared(), limit)
}

func (s *Store) AuthAlarmList(ctx context.Context, limit int) ([]store.AuthAlarmRow, error) {
	return sqlshared.AuthAlarmList(ctx, s.shared(), limit)
}

func (s *Store) AuthAlarmRaise(ctx context.Context, alarm store.AuthAlarmRow) error {
	return sqlshared.AuthAlarmRaise(ctx, s.shared(), alarm)
}

func (s *Store) AuthAlarmSeen(ctx context.Context, id, by string, at time.Time) (bool, error) {
	return sqlshared.AuthAlarmSeen(ctx, s.shared(), id, by, at)
}

func (s *Store) AuthAlarmMailClaim(ctx context.Context, mailID string, claim store.AuthAlarmMailClaim) ([]store.AuthAlarmRow, error) {
	return sqlshared.AuthAlarmMailClaim(ctx, s.shared(), mailID, claim)
}

func (s *Store) AuthAlarmMailDone(ctx context.Context, mailID, state, detail string, at time.Time) error {
	return sqlshared.AuthAlarmMailDone(ctx, s.shared(), mailID, state, detail, at)
}

func (s *Store) AuthGuardDeleteExpired(ctx context.Context, now, guessesBefore, recordsBefore time.Time) (int, error) {
	return sqlshared.AuthGuardDeleteExpired(ctx, s.shared(), now, guessesBefore, recordsBefore)
}
