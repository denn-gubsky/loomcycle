package sqlshared

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Auth guard detection records (RFC JB §9) for both stores. "No time" is the
// unix epoch in a NOT NULL column (outboundTimeArg), so a comparison needs no
// IS NULL branch. Every transaction writes before it reads, so SQLite takes
// its write lock at once.

// AuthGuessRecord implements store.AuthGuardStore. Guesses are written in key
// order, so two replicas recording never wait for each other's rows in a circle.
// The trim takes its locks in another order: it runs on its own, and a caller
// that loses to it may simply record again.
func AuthGuessRecord(ctx context.Context, db DB, guesses []store.AuthGuess, limits store.AuthGuessLimits) error {
	if len(guesses) == 0 {
		return nil
	}
	guesses = slices.Clone(guesses)
	slices.SortFunc(guesses, func(a, b store.AuthGuess) int {
		return cmp.Or(cmp.Compare(a.Target, b.Target), cmp.Compare(a.Source, b.Source),
			cmp.Compare(a.Fingerprint, b.Fingerprint), a.At.Compare(b.At))
	})
	var targets []string
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		targets = nil
		for _, g := range guesses {
			if len(targets) == 0 || targets[len(targets)-1] != g.Target {
				targets = append(targets, g.Target)
			}
			n, err := tx.Exec(ctx, `UPDATE auth_guard_guesses SET seen_at = ? WHERE target = ? AND source = ? AND fingerprint = ?`,
				d.TimeArg(g.At), g.Target, g.Source, g.Fingerprint)
			if err != nil {
				return err
			}
			if n > 0 {
				continue
			}
			var have int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM auth_guard_guesses WHERE target = ? AND source = ? AND seen_at > ?`,
				g.Target, g.Source, d.TimeArg(limits.SourceSince)).Scan(&have); err != nil {
				return err
			}
			if have >= limits.PerSource {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO auth_guard_guesses (target, source, fingerprint, seen_at) VALUES (?, ?, ?, ?)
				ON CONFLICT (target, source, fingerprint) DO NOTHING`, g.Target, g.Source, g.Fingerprint, d.TimeArg(g.At)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("auth guess record: %w", err)
	}
	for _, t := range targets {
		if _, err := db.Exec(ctx, `DELETE FROM auth_guard_guesses WHERE target = ? AND seen_at <=
			(SELECT seen_at FROM auth_guard_guesses WHERE target = ? ORDER BY seen_at DESC LIMIT 1 OFFSET ?)`,
			t, t, limits.PerTarget); err != nil {
			return fmt.Errorf("auth guess record: trim: %w", err)
		}
	}
	return nil
}

// AuthGuessTally implements store.AuthGuardStore.
func AuthGuessTally(ctx context.Context, q Querier, target string, since time.Time) (credentials, sources int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(DISTINCT fingerprint), COUNT(DISTINCT source) FROM auth_guard_guesses
		WHERE target = ? AND seen_at > ?`, target, q.Dialect().TimeArg(since)).Scan(&credentials, &sources)
	if err != nil {
		return 0, 0, fmt.Errorf("auth guess tally: %w", err)
	}
	return credentials, sources, nil
}

// AuthGuessSourceTally implements store.AuthGuardStore.
func AuthGuessSourceTally(ctx context.Context, q Querier, source, target string, since time.Time) (int, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT COUNT(DISTINCT fingerprint) FROM auth_guard_guesses
		WHERE source = ? AND (target = ? OR ? = '') AND seen_at > ?`, source, target, target, q.Dialect().TimeArg(since)).Scan(&n); err != nil {
		return 0, fmt.Errorf("auth guess source tally: %w", err)
	}
	return n, nil
}

const authSourceCols = `source, known_until, caught_at, caught_until, target, credentials, real_at`

func scanAuthSource(d Dialect, r Row) (store.AuthSourceRow, error) {
	var out store.AuthSourceRow
	if err := r.Scan(&out.Source, d.TimeDest(&out.KnownUntil), d.TimeDest(&out.CaughtAt), d.TimeDest(&out.CaughtUntil),
		&out.Target, &out.Credentials, d.TimeDest(&out.RealAt)); err != nil {
		return store.AuthSourceRow{}, err
	}
	for _, t := range []*time.Time{&out.KnownUntil, &out.CaughtAt, &out.CaughtUntil, &out.RealAt} {
		outboundUnzero(t)
	}
	return out, nil
}

// AuthSourceGet implements store.AuthGuardStore.
func AuthSourceGet(ctx context.Context, q Querier, source string) (store.AuthSourceRow, error) {
	row, err := scanAuthSource(q.Dialect(), q.QueryRow(ctx, `SELECT `+authSourceCols+` FROM auth_guard_sources WHERE source = ?`, source))
	if IsNoRows(err) {
		return store.AuthSourceRow{Source: source}, nil
	}
	if err != nil {
		return store.AuthSourceRow{}, fmt.Errorf("auth source get: %w", err)
	}
	return row, nil
}

// AuthSourceKnow implements store.AuthGuardStore.
func AuthSourceKnow(ctx context.Context, q Querier, source string, until time.Time) error {
	d := q.Dialect()
	none := d.TimeArg(outboundEpoch)
	if _, err := q.Exec(ctx, `INSERT INTO auth_guard_sources (`+authSourceCols+`) VALUES (?, ?, ?, ?, '', 0, ?)
		ON CONFLICT (source) DO UPDATE SET known_until = excluded.known_until`, source, d.TimeArg(until), none, none, none); err != nil {
		return fmt.Errorf("auth source know: %w", err)
	}
	return nil
}

// AuthSourceCatch implements store.AuthGuardStore.
func AuthSourceCatch(ctx context.Context, db DB, row store.AuthSourceRow, max int) (bool, error) {
	d := db.Dialect()
	none, at := d.TimeArg(outboundEpoch), d.TimeArg(row.CaughtAt)
	n, err := db.Exec(ctx, `INSERT INTO auth_guard_sources (`+authSourceCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (source) DO UPDATE SET caught_at = excluded.caught_at, caught_until = excluded.caught_until,
			target = excluded.target, credentials = excluded.credentials, real_at = excluded.real_at
		WHERE auth_guard_sources.known_until <= ? AND auth_guard_sources.caught_until <= ?`,
		row.Source, none, at, d.TimeArg(row.CaughtUntil), row.Target, row.Credentials, none, at, at)
	if err != nil {
		return false, fmt.Errorf("auth source catch: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	if _, err := db.Exec(ctx, `DELETE FROM auth_guard_sources WHERE known_until <= ? AND caught_at <=
		(SELECT caught_at FROM auth_guard_sources ORDER BY caught_at DESC LIMIT 1 OFFSET ?)`, at, max); err != nil {
		return true, fmt.Errorf("auth source catch: trim: %w", err)
	}
	return true, nil
}

// AuthSourceReal implements store.AuthGuardStore.
func AuthSourceReal(ctx context.Context, db DB, alarm store.AuthAlarmRow) (bool, error) {
	first := false
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		at := d.TimeArg(alarm.CreatedAt)
		n, err := tx.Exec(ctx, `UPDATE auth_guard_sources SET real_at = ? WHERE source = ? AND caught_until > ?`,
			at, alarm.Source, at)
		if err != nil || n == 0 {
			return err
		}
		// The update above holds the row, so two replicas ask in turn.
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM auth_guard_alarms WHERE kind = ? AND source = ? AND target = ? AND account = ?
			AND created_at >= (SELECT caught_at FROM auth_guard_sources WHERE source = ?)`,
			alarm.Kind, alarm.Source, alarm.Target, alarm.Account, alarm.Source).Scan(&n); err != nil || n > 0 {
			return err
		}
		first = true
		return insertAuthAlarm(ctx, tx, alarm)
	})
	if err != nil {
		return false, fmt.Errorf("auth source real: %w", err)
	}
	return first, nil
}

// AuthSourceRelease implements store.AuthGuardStore.
func AuthSourceRelease(ctx context.Context, q Querier, source string, now, knownUntil time.Time) (bool, error) {
	d := q.Dialect()
	n, err := q.Exec(ctx, `UPDATE auth_guard_sources SET caught_until = ?, known_until = ? WHERE source = ? AND caught_until > ?`,
		d.TimeArg(outboundEpoch), d.TimeArg(knownUntil), source, d.TimeArg(now))
	if err != nil {
		return false, fmt.Errorf("auth source release: %w", err)
	}
	return n > 0, nil
}

// AuthSourceListCaught implements store.AuthGuardStore.
func AuthSourceListCaught(ctx context.Context, q Querier, now time.Time, limit int) ([]store.AuthSourceRow, error) {
	out, err := authGuardRows(ctx, q, scanAuthSource, `SELECT `+authSourceCols+` FROM auth_guard_sources WHERE caught_until > ?
		ORDER BY caught_at DESC, source LIMIT ?`, q.Dialect().TimeArg(now), limit)
	if err != nil {
		return nil, fmt.Errorf("auth source list caught: %w", err)
	}
	return out, nil
}

const authAttackCols = `attack_id, target, running, started_at, active_at, ended_at, surfaces, credentials, sources, guesses,
	would_refuse, would_refuse_right`

func scanAuthAttack(d Dialect, r Row) (store.AuthAttackRow, error) {
	var out store.AuthAttackRow
	var running int
	var surfaces string
	if err := r.Scan(&out.ID, &out.Target, &running, d.TimeDest(&out.StartedAt), d.TimeDest(&out.ActiveAt), d.TimeDest(&out.EndedAt),
		&surfaces, &out.Credentials, &out.Sources, &out.Guesses, &out.WouldRefuse, &out.WouldRefuseRight); err != nil {
		return store.AuthAttackRow{}, err
	}
	out.Running = running == 1
	outboundUnzero(&out.EndedAt)
	if surfaces != "" {
		out.Surfaces = strings.Split(surfaces, ",")
	}
	return out, nil
}

// AuthAttackOpen implements store.AuthGuardStore. The partial unique index on
// a running target lets one replica in.
func AuthAttackOpen(ctx context.Context, db DB, row store.AuthAttackRow, alarm store.AuthAlarmRow) (bool, error) {
	opened := false
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		n, err := tx.Exec(ctx, `INSERT INTO auth_guard_attacks (`+authAttackCols+`) VALUES (?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (target) WHERE running = 1 DO NOTHING`,
			row.ID, row.Target, d.TimeArg(row.StartedAt), d.TimeArg(row.ActiveAt), d.TimeArg(outboundEpoch),
			strings.Join(row.Surfaces, ","), row.Credentials, row.Sources, row.Guesses, row.WouldRefuse, row.WouldRefuseRight)
		if err != nil || n == 0 {
			return err
		}
		opened = true
		return insertAuthAlarm(ctx, tx, alarm)
	})
	if err != nil {
		return false, fmt.Errorf("auth attack open: %w", err)
	}
	return opened, nil
}

// AuthAttackRunning implements store.AuthGuardStore.
func AuthAttackRunning(ctx context.Context, q Querier, target string) (store.AuthAttackRow, bool, error) {
	row, err := scanAuthAttack(q.Dialect(), q.QueryRow(ctx, `SELECT `+authAttackCols+` FROM auth_guard_attacks
		WHERE target = ? AND running = 1`, target))
	if IsNoRows(err) {
		return store.AuthAttackRow{}, false, nil
	}
	if err != nil {
		return store.AuthAttackRow{}, false, fmt.Errorf("auth attack running: %w", err)
	}
	return row, true, nil
}

// AuthAttackLastEnd implements store.AuthGuardStore.
func AuthAttackLastEnd(ctx context.Context, q Querier, target string) (time.Time, error) {
	var at time.Time
	err := q.QueryRow(ctx, `SELECT ended_at FROM auth_guard_attacks WHERE target = ? AND running = 0
		ORDER BY ended_at DESC LIMIT 1`, target).Scan(q.Dialect().TimeDest(&at))
	if IsNoRows(err) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("auth attack last end: %w", err)
	}
	return at, nil
}

// AuthAttackAdvance implements store.AuthGuardStore.
func AuthAttackAdvance(ctx context.Context, q Querier, id string, p store.AuthAttackProgress) error {
	active := outboundTimeArg(q.Dialect(), p.ActiveAt)
	if _, err := q.Exec(ctx, `UPDATE auth_guard_attacks SET
			active_at   = CASE WHEN active_at < ? THEN ? ELSE active_at END,
			credentials = CASE WHEN credentials < ? THEN ? ELSE credentials END,
			sources     = CASE WHEN sources < ? THEN ? ELSE sources END,
			surfaces = ?, guesses = guesses + ?, would_refuse = would_refuse + ?, would_refuse_right = would_refuse_right + ?
		WHERE attack_id = ? AND running = 1`,
		active, active, p.Credentials, p.Credentials, p.Sources, p.Sources,
		strings.Join(p.Surfaces, ","), p.Guesses, p.WouldRefuse, p.WouldRefuseRight, id); err != nil {
		return fmt.Errorf("auth attack advance: %w", err)
	}
	return nil
}

// AuthAttackEndIdle implements store.AuthGuardStore. The update returns the
// rows it changed, so of two replicas one gets each attack.
func AuthAttackEndIdle(ctx context.Context, db DB, idleBefore, now time.Time, newAlarm func(store.AuthAttackRow) store.AuthAlarmRow) ([]store.AuthAttackRow, error) {
	var ended []store.AuthAttackRow
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		var err error
		ended, err = authGuardRows(ctx, tx, scanAuthAttack, `UPDATE auth_guard_attacks SET running = 0, ended_at = ?
			WHERE running = 1 AND active_at < ? RETURNING `+authAttackCols, d.TimeArg(now), d.TimeArg(idleBefore))
		if err != nil {
			return err
		}
		for _, a := range ended {
			if err := insertAuthAlarm(ctx, tx, newAlarm(a)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("auth attack end idle: %w", err)
	}
	return ended, nil
}

// AuthAttackList implements store.AuthGuardStore.
func AuthAttackList(ctx context.Context, q Querier, limit int) ([]store.AuthAttackRow, error) {
	out, err := authGuardRows(ctx, q, scanAuthAttack, `SELECT `+authAttackCols+` FROM auth_guard_attacks
		ORDER BY running DESC, started_at DESC, attack_id LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("auth attack list: %w", err)
	}
	return out, nil
}

const authAlarmCols = `alarm_id, kind, attack_id, source, target, account, created_at, seen_at, seen_by, mail_state, mail_at, mail_error`

func scanAuthAlarm(d Dialect, r Row) (store.AuthAlarmRow, error) {
	var out store.AuthAlarmRow
	if err := r.Scan(&out.ID, &out.Kind, &out.AttackID, &out.Source, &out.Target, &out.Account, d.TimeDest(&out.CreatedAt),
		d.TimeDest(&out.SeenAt), &out.SeenBy, &out.MailState, d.TimeDest(&out.MailAt), &out.MailError); err != nil {
		return store.AuthAlarmRow{}, err
	}
	outboundUnzero(&out.SeenAt)
	outboundUnzero(&out.MailAt)
	return out, nil
}

func insertAuthAlarm(ctx context.Context, q Querier, a store.AuthAlarmRow) error {
	d := q.Dialect()
	_, err := q.Exec(ctx, `INSERT INTO auth_guard_alarms (`+authAlarmCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Kind, a.AttackID, a.Source, a.Target, a.Account, d.TimeArg(a.CreatedAt), outboundTimeArg(d, a.SeenAt), a.SeenBy,
		a.MailState, outboundTimeArg(d, a.MailAt), a.MailError)
	return err
}

// AuthAlarmRaise implements store.AuthGuardStore.
func AuthAlarmRaise(ctx context.Context, q Querier, alarm store.AuthAlarmRow) error {
	if err := insertAuthAlarm(ctx, q, alarm); err != nil {
		return fmt.Errorf("auth alarm raise: %w", err)
	}
	return nil
}

// AuthAlarmList implements store.AuthGuardStore.
func AuthAlarmList(ctx context.Context, q Querier, limit int) ([]store.AuthAlarmRow, error) {
	out, err := authGuardRows(ctx, q, scanAuthAlarm, `SELECT `+authAlarmCols+` FROM auth_guard_alarms
		ORDER BY CASE WHEN seen_at = ? THEN 0 ELSE 1 END, created_at DESC, alarm_id LIMIT ?`,
		q.Dialect().TimeArg(outboundEpoch), limit)
	if err != nil {
		return nil, fmt.Errorf("auth alarm list: %w", err)
	}
	return out, nil
}

// AuthAlarmSeen implements store.AuthGuardStore.
func AuthAlarmSeen(ctx context.Context, q Querier, id, by string, at time.Time) (bool, error) {
	d := q.Dialect()
	n, err := q.Exec(ctx, `UPDATE auth_guard_alarms SET seen_at = ?, seen_by = ? WHERE alarm_id = ? AND seen_at = ?`,
		d.TimeArg(at), by, id, d.TimeArg(outboundEpoch))
	if err != nil {
		return false, fmt.Errorf("auth alarm seen: %w", err)
	}
	return n > 0, nil
}

// AuthAlarmMailClaim implements store.AuthGuardStore. One statement, so each
// alarm goes to one email; replicas asking in the same instant may each
// take the last place under Max.
func AuthAlarmMailClaim(ctx context.Context, q Querier, mailID string, c store.AuthAlarmMailClaim) ([]store.AuthAlarmRow, error) {
	d := q.Dialect()
	out, err := authGuardRows(ctx, q, scanAuthAlarm, `UPDATE auth_guard_alarms SET mail_state = ?, mail_id = ?, mail_at = ?, mail_error = ''
		WHERE ((mail_state = ? AND created_at <= ?) OR (mail_state = ? AND mail_at <= ?)) AND created_at > ?
		AND (SELECT COUNT(DISTINCT m.mail_id) FROM auth_guard_alarms m WHERE m.mail_id <> '' AND m.mail_at > ?)
			< CASE WHEN kind IN (?, ?) THEN CAST(? AS INTEGER) ELSE CAST(? AS INTEGER) END
		RETURNING `+authAlarmCols,
		store.AuthAlarmMailSending, mailID, d.TimeArg(c.Now), store.AuthAlarmMailPending, d.TimeArg(c.CreatedUntil),
		store.AuthAlarmMailSending, d.TimeArg(c.StaleBefore), d.TimeArg(c.CreatedAfter), d.TimeArg(c.CountAfter),
		store.AuthAlarmRealCredential, store.AuthAlarmTeamWalkStopped, c.Max-c.ForAttacks, c.Max)
	if err != nil {
		return nil, fmt.Errorf("auth alarm mail claim: %w", err)
	}
	return out, nil
}

// AuthAlarmMailDone implements store.AuthGuardStore.
func AuthAlarmMailDone(ctx context.Context, q Querier, mailID, state, detail string, at time.Time) error {
	if _, err := q.Exec(ctx, `UPDATE auth_guard_alarms SET mail_state = ?, mail_error = ?, mail_at = ? WHERE mail_id = ?`,
		state, detail, q.Dialect().TimeArg(at), mailID); err != nil {
		return fmt.Errorf("auth alarm mail done: %w", err)
	}
	return nil
}

// AuthGuardDeleteExpired implements store.AuthGuardStore. An alarm of an
// attack that still runs stays however old it is.
func AuthGuardDeleteExpired(ctx context.Context, q Querier, now, guessesBefore, recordsBefore time.Time) (int, error) {
	d := q.Dialect()
	total := 0
	var errs []error
	for _, del := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM auth_guard_guesses WHERE seen_at < ?`, []any{d.TimeArg(guessesBefore)}},
		{`DELETE FROM auth_guard_sources WHERE known_until <= ? AND caught_until <= ?`, []any{d.TimeArg(now), d.TimeArg(now)}},
		{`DELETE FROM auth_guard_attacks WHERE running = 0 AND ended_at < ?`, []any{d.TimeArg(recordsBefore)}},
		{`DELETE FROM auth_guard_alarms WHERE created_at < ?
			AND attack_id NOT IN (SELECT attack_id FROM auth_guard_attacks WHERE running = 1)`, []any{d.TimeArg(recordsBefore)}},
	} {
		n, err := q.Exec(ctx, del.query, del.args...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		total += int(n)
	}
	if err := errors.Join(errs...); err != nil {
		return total, fmt.Errorf("auth guard delete expired: %w", err)
	}
	return total, nil
}

// authGuardRows collects a query's rows; never nil.
func authGuardRows[T any](ctx context.Context, q Querier, scan func(Dialect, Row) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		row, err := scan(q.Dialect(), rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
