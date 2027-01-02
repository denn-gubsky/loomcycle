package store

import (
	"context"
	"time"
)

// The auth guard's detection records (RFC JB §4, §9): what wrong credentials
// were tried from where, which addresses are known or caught, the attacks and
// the alarms they raised. A source is a keyed hash of a client address and a
// fingerprint a keyed hash of a credential; neither value is ever stored. A
// zero time in a row means "none".

// AuthGuess is one wrong credential seen from one source at one target.
type AuthGuess struct {
	Target, Source, Fingerprint string
	At                          time.Time
}

// AuthGuessLimits bounds what AuthGuessRecord keeps, so guesses cannot fill
// the table: PerSource different credentials of one source at one target since
// SourceSince, and PerTarget rows of one target, the oldest dropped first.
type AuthGuessLimits struct {
	PerSource   int
	SourceSince time.Time
	PerTarget   int
}

// AuthSourceRow is what is known of one source.
type AuthSourceRow struct {
	Source string
	// KnownUntil: it signed in recently, so it is never caught.
	KnownUntil time.Time
	// CaughtAt / CaughtUntil: it tried too many different wrong credentials.
	CaughtAt, CaughtUntil time.Time
	// Target and Credentials are what it was caught at, and with how many
	// different credentials.
	Target      string
	Credentials int
	// RealAt is when a right credential came from it while it was caught.
	RealAt time.Time
}

// AuthAttackRow is one attack on one target. A target has at most one running.
type AuthAttackRow struct {
	ID, Target string
	StartedAt  time.Time
	// ActiveAt is the last time the guessing was above the rule.
	ActiveAt time.Time
	// EndedAt is zero while it runs.
	EndedAt time.Time
	Running bool
	// Surfaces are the interfaces it came through, sorted.
	Surfaces []string
	// Credentials and Sources are the most different ones seen in a window;
	// Guesses counts every wrong attempt while it ran.
	Credentials, Sources int
	Guesses              int64
	// WouldRefuse counts the attempts that `block` would have refused
	// unchecked, WouldRefuseRight those of them that held a right secret.
	WouldRefuse, WouldRefuseRight int64
}

// AuthAttackProgress is what a running attack did since the last write.
type AuthAttackProgress struct {
	// ActiveAt is zero when the guessing was below the rule.
	ActiveAt                               time.Time
	Surfaces                               []string
	Credentials, Sources                   int
	Guesses, WouldRefuse, WouldRefuseRight int64
}

// The kinds of alarm.
const (
	AuthAlarmAttackStarted  = "attack_started"
	AuthAlarmAttackEnded    = "attack_ended"
	AuthAlarmRealCredential = "caught_source_real_credential"
	// AuthAlarmTeamWalkStopped is no sign-in alarm: a subscribed team's
	// message was acknowledged without a result, because its walks kept
	// reaching their time limit. It is here because this is where the
	// operator is told of things; Target names the team and the channel.
	AuthAlarmTeamWalkStopped = "team_walk_stopped"
)

// AuthAlarmRow is one thing the operator is told about, once.
type AuthAlarmRow struct {
	ID, Kind string
	// AttackID is set for an attack's alarms, Source for a caught source's.
	AttackID, Source string
	Target           string
	// Account is a keyed hash of the login a right password was for.
	Account   string
	CreatedAt time.Time
	SeenAt    time.Time
	SeenBy    string
	// MailState is what became of its email: "" when none was wanted, else
	// one of the states below. MailAt is when that was, MailError why not.
	MailState, MailError string
	MailAt               time.Time
}

// The states of an alarm's email.
const (
	AuthAlarmMailPending = "pending"
	AuthAlarmMailSending = "sending"
	AuthAlarmMailSent    = "sent"
	AuthAlarmMailFailed  = "failed"
)

// AuthAlarmMailClaim says which alarms one email may take: pending ones made
// in (CreatedAfter, CreatedUntil], and those a sender took before StaleBefore
// and never finished. None when Max emails were taken after CountAfter, or
// Max less ForAttacks for an alarm that is not about an attack.
type AuthAlarmMailClaim struct {
	Now, CreatedAfter, CreatedUntil, StaleBefore, CountAfter time.Time
	Max, ForAttacks                                          int
}

// AuthGuardStore keeps the detection records. Several replicas write them at
// once; each "first one" answer is true on one replica only.
type AuthGuardStore interface {
	// AuthGuessRecord keeps guesses, one row per target, source and
	// credential; one seen again moves its time forward.
	AuthGuessRecord(ctx context.Context, guesses []AuthGuess, limits AuthGuessLimits) error
	// AuthGuessTally counts the different credentials and sources seen at
	// target after since.
	AuthGuessTally(ctx context.Context, target string, since time.Time) (credentials, sources int, err error)
	// AuthGuessSourceTally counts the different credentials source tried at
	// target after since, at any target when it is "".
	AuthGuessSourceTally(ctx context.Context, source, target string, since time.Time) (int, error)

	// AuthSourceGet returns source's row, the zero one when there is none.
	AuthSourceGet(ctx context.Context, source string) (AuthSourceRow, error)
	// AuthSourceKnow marks source known until then.
	AuthSourceKnow(ctx context.Context, source string, until time.Time) error
	// AuthSourceCatch marks row's source caught and reports whether this call
	// did it: false when it is known or already caught at row.CaughtAt. Past
	// max caught rows the oldest are dropped.
	AuthSourceCatch(ctx context.Context, row AuthSourceRow, max int) (bool, error)
	// AuthSourceReal records that a right credential came from a source that
	// is caught at alarm.CreatedAt, and writes alarm; false when it is not
	// caught, or this catch has an alarm for the same target and account. An
	// attacker's own account must not use up the alarm for somebody else's.
	AuthSourceReal(ctx context.Context, alarm AuthAlarmRow) (bool, error)
	// AuthSourceRelease ends a catch and marks the source known until then;
	// false when it is not caught at now.
	AuthSourceRelease(ctx context.Context, source string, now, knownUntil time.Time) (bool, error)
	// AuthSourceListCaught lists the sources caught at now, newest first.
	AuthSourceListCaught(ctx context.Context, now time.Time, limit int) ([]AuthSourceRow, error)

	// AuthAttackOpen starts an attack and writes its alarm; false when the
	// target already has one running.
	AuthAttackOpen(ctx context.Context, row AuthAttackRow, alarm AuthAlarmRow) (bool, error)
	// AuthAttackRunning returns target's running attack; false when none.
	AuthAttackRunning(ctx context.Context, target string) (AuthAttackRow, bool, error)
	// AuthAttackLastEnd is when target's latest ended attack ended, zero when
	// there is none.
	AuthAttackLastEnd(ctx context.Context, target string) (time.Time, error)
	// AuthAttackAdvance adds p to a running attack.
	AuthAttackAdvance(ctx context.Context, id string, p AuthAttackProgress) error
	// AuthAttackEndIdle ends every attack last active before idleBefore,
	// writes the alarm newAlarm makes of each, and returns them.
	AuthAttackEndIdle(ctx context.Context, idleBefore, now time.Time, newAlarm func(AuthAttackRow) AuthAlarmRow) ([]AuthAttackRow, error)
	// AuthAttackList lists attacks: running first, then newest first.
	AuthAttackList(ctx context.Context, limit int) ([]AuthAttackRow, error)

	// AuthAlarmList lists alarms, those nobody has seen first, then newest
	// first.
	AuthAlarmList(ctx context.Context, limit int) ([]AuthAlarmRow, error)
	// AuthAlarmRaise writes an alarm that belongs to no attack and no source.
	AuthAlarmRaise(ctx context.Context, alarm AuthAlarmRow) error
	// AuthAlarmSeen records who saw an alarm; false when it does not exist or
	// was seen before.
	AuthAlarmSeen(ctx context.Context, id, by string, at time.Time) (bool, error)
	// AuthAlarmMailClaim gives the email mailID the alarms claim names. Of two
	// replicas asking at once, one gets each alarm.
	AuthAlarmMailClaim(ctx context.Context, mailID string, claim AuthAlarmMailClaim) ([]AuthAlarmRow, error)
	// AuthAlarmMailDone records how the email mailID went.
	AuthAlarmMailDone(ctx context.Context, mailID, state, detail string, at time.Time) error

	// AuthGuardDeleteExpired removes guesses seen before guessesBefore,
	// sources neither known nor caught at now, and ended attacks and alarms
	// older than recordsBefore.
	AuthGuardDeleteExpired(ctx context.Context, now, guessesBefore, recordsBefore time.Time) (int, error)
}
