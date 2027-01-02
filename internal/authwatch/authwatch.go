// Package authwatch finds guessing that is spread over many addresses (RFC JB
// §4). The limit in internal/authguard stops one address; an attacker with
// thousands of them stays under it on each.
//
// A Detector is told of every finished sign-in attempt. It hashes the address
// and the credential, queues the result and returns, so a sign-in never waits
// for it. Once a second the queue is written to the store and the rules are
// asked over what every replica wrote there. Whatever only one replica may do
// (start an attack, raise its alarm) is decided by the store's answer.
//
// It refuses nothing. In `observe` it records what `block` would have refused.
package authwatch

import (
	"context"
	"crypto/rand"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The rules (RFC JB §4.1, §4.2). First guesses, fixed in code until `observe`
// data says otherwise.
const (
	// Window is what the fast rule and the count of one address look back on.
	Window = 15 * time.Minute
	// An attack: this many different wrong credentials from this many
	// addresses in Window...
	attackCredentials = 100
	attackSources     = 10
	// ...or, for a patient one, this many in slowWindow.
	slowWindow      = 24 * time.Hour
	slowCredentials = 1000
	slowSources     = 50
	// An address is caught at this many different wrong credentials, or at
	// fewer while its target is under attack.
	caughtAt         = 10
	caughtAtInAttack = 3
	// CaughtFor is how long a catch lasts, KnownFor how long a sign-in keeps
	// an address from being caught.
	CaughtFor = 24 * time.Hour
	KnownFor  = 7 * 24 * time.Hour
	// quiet ends an attack: this long with the guessing below the rule. Below
	// means neither the fast rule nor activeCredentials different ones in
	// quiet, which is the slow rule's own rate.
	quiet = 30 * time.Minute
	// They must come from activeSources addresses, or one address could keep an
	// attack going for ever below its own limit.
	activeCredentials = 20
	activeSources     = 5
	// unknownBudget is how many guesses `block` would check per Window from
	// all unknown addresses together during an attack. Counted by this
	// process alone, as an estimate.
	unknownBudget = 300
	// Retention is how long ended attacks and alarms are kept.
	Retention = 30 * 24 * time.Hour
)

// Bounds, so that a flood costs a fixed amount.
const (
	queueMax = 4096
	batchMax = 512
	// guessesPerSource and guessesPerTarget bound the guesses kept, caughtMax
	// the caught addresses. Above them an attack's figures are lower bounds.
	guessesPerSource = 20
	guessesPerTarget = 20000
	caughtMax        = 10000
	// memoryMax bounds each in-process map.
	memoryMax = 16384
	// acceptedEvery is how often one address's sign-ins are looked at.
	acceptedEvery = time.Hour
	// catchLogsPerMinute bounds the log lines and audit records of catches; an
	// attacker with many addresses causes as many. The metric counts them all.
	catchLogsPerMinute = 100
	storeTimeout       = 20 * time.Second
)

// Options are what a Detector needs from the server.
type Options struct {
	// Store returns the store as it is now.
	Store func() store.AuthGuardStore
	// Enabled reports whether to look for attacks at all.
	Enabled func() bool
	// SourceKey and Fingerprint are keyed hashes of an address and of a
	// credential tried at a target.
	SourceKey   func(addr string) string
	Fingerprint func(target, credential string) string
	Audit       func(audit.Event)
	// Mailer emails the alarms; nil when nothing can.
	Mailer *Mailer
	// Now is time.Now when nil.
	Now func() time.Time
}

// Detector implements authguard.Watcher.
type Detector struct {
	opt   Options
	queue chan event

	dropped, started, ended, caught, real atomic.Uint64

	mu sync.Mutex
	// looked is when each address's sign-ins were last looked at; the bool of
	// the key is whether the credential was one that can be guessed.
	looked map[lookedKey]time.Time
	// addrs turns the source of a recent guess back into its address, for the
	// operator. It is only ever in memory.
	addrs map[string]string

	// flushing serialises Flush; budgets and warned belong to it.
	flushing sync.Mutex
	budgets  map[string]budget
	warned   time.Time
	catchLog budget
}

type lookedKey struct {
	addr, target, account string
	guessable             bool
}

type budget struct {
	end time.Time
	n   int
}

type event struct {
	surface              authguard.Surface
	target, source, addr string
	fingerprint, account string
	result               authguard.Result
	unguessable          bool
	at                   time.Time
}

// New builds a Detector; Run makes it work.
func New(opt Options) *Detector {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Detector{opt: opt, queue: make(chan event, queueMax), looked: map[lookedKey]time.Time{},
		addrs: map[string]string{}, budgets: map[string]budget{}}
}

// Saw implements authguard.Watcher.
func (d *Detector) Saw(s authguard.Sighting) {
	if !d.opt.Enabled() {
		return
	}
	now := d.opt.Now()
	ev := event{surface: s.Surface, target: s.Target, addr: s.Source, result: s.Result, unguessable: s.Unguessable, at: now}
	key := lookedKey{addr: s.Source, target: s.Target, account: s.Account, guessable: !s.Unguessable}
	if s.Result == authguard.Wrong {
		// A wrong minted token is a stale one, from a client and not from
		// somebody who guesses.
		if s.Unguessable || s.Credential == "" {
			return
		}
		ev.fingerprint = d.opt.Fingerprint(s.Target, s.Credential)
	} else if s.Result == authguard.Accepted && d.lookedAt(key, now) {
		return
	}
	ev.source = d.opt.SourceKey(s.Source)
	if s.Result != authguard.Wrong && s.Account != "" {
		ev.account = d.opt.Fingerprint(s.Target, "account\x00"+s.Account)
	}
	select {
	case d.queue <- ev:
	default:
		d.dropped.Add(1)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.Result == authguard.Wrong {
		if _, ok := d.addrs[ev.source]; !ok && len(d.addrs) >= memoryMax {
			clear(d.addrs)
		}
		d.addrs[ev.source] = s.Source
		return
	}
	// A password whose second factor is owed makes nothing known, so the next
	// one is looked at too: its address may be caught by then.
	if s.Result != authguard.Accepted {
		return
	}
	if len(d.looked) >= memoryMax {
		clear(d.looked)
	}
	d.looked[key] = now
}

func (d *Detector) lookedAt(k lookedKey, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.looked[k]
	return ok && now.Sub(at) < acceptedEvery
}

// Address is the address of a source this process saw guess, "" when it did
// not or has forgotten.
func (d *Detector) Address(source string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.addrs[source]
}

// Counts are this process's totals, for metrics.
type Counts struct{ Dropped, Started, Ended, Caught, RealCredential uint64 }

func (d *Detector) Counts() Counts {
	return Counts{Dropped: d.dropped.Load(), Started: d.started.Load(), Ended: d.ended.Load(), Caught: d.caught.Load(), RealCredential: d.real.Load()}
}

// Run writes and judges what was seen until ctx ends.
func (d *Detector) Run(ctx context.Context) {
	flush, end := time.NewTicker(time.Second), time.NewTicker(time.Minute)
	defer flush.Stop()
	defer end.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			d.Flush(ctx)
		case <-end.C:
			d.EndQuiet(ctx)
		}
	}
}

// Flush writes and judges everything queued when it is called.
func (d *Detector) Flush(ctx context.Context) {
	d.flushing.Lock()
	defer d.flushing.Unlock()
	for left := len(d.queue); left > 0; {
		batch := make([]event, 0, min(left, batchMax))
		for len(batch) < cap(batch) {
			batch = append(batch, <-d.queue)
		}
		left -= len(batch)
		before := d.started.Load() + d.real.Load()
		bctx, cancel := context.WithTimeout(ctx, storeTimeout)
		err := d.judge(bctx, batch)
		cancel()
		if d.started.Load()+d.real.Load() != before {
			d.mail()
		}
		if err != nil {
			d.warn(ctx, err)
			// The sign-ins of this batch may not have been written: look at
			// the next ones.
			d.mu.Lock()
			clear(d.looked)
			d.mu.Unlock()
		}
	}
}

// warn logs a store failure, at most once a minute. What was seen is lost;
// the limit on one address does not depend on it.
func (d *Detector) warn(ctx context.Context, err error) {
	if now := d.opt.Now(); now.Sub(d.warned) >= time.Minute {
		d.warned = now
		slog.WarnContext(ctx, "auth guard: looking for attacks failed", "err", err)
	}
}

func (d *Detector) judge(ctx context.Context, batch []event) error {
	st, now := d.opt.Store(), d.opt.Now()
	var guesses []store.AuthGuess
	for _, ev := range batch {
		if ev.result == authguard.Wrong {
			guesses = append(guesses, store.AuthGuess{Target: ev.target, Source: ev.source, Fingerprint: ev.fingerprint, At: ev.at})
		}
	}
	limits := store.AuthGuessLimits{PerSource: guessesPerSource, SourceSince: now.Add(-Window), PerTarget: guessesPerTarget}
	if err := st.AuthGuessRecord(ctx, guesses, limits); err != nil {
		// Once more: Postgres may have ended it to break a deadlock with
		// another replica's trim. Writing a guess twice changes nothing.
		if err = st.AuthGuessRecord(ctx, guesses, limits); err != nil {
			return err
		}
	}
	attacks := map[string]store.AuthAttackRow{}
	for _, target := range targetsOf(batch) {
		a, running, err := d.judgeTarget(ctx, st, target, batch, now)
		if err != nil {
			return err
		}
		if running {
			attacks[target] = a
		}
	}
	// A right credential matters to an attack in a second without a wrong one.
	asked := targetsOf(batch)
	for _, ev := range batch {
		if ev.result == authguard.Wrong || ev.unguessable || slices.Contains(asked, ev.target) {
			continue
		}
		asked = append(asked, ev.target)
		a, running, err := st.AuthAttackRunning(ctx, ev.target)
		if err != nil {
			return err
		}
		if running {
			attacks[ev.target] = a
		}
	}
	return d.judgeSources(ctx, st, batch, attacks, now)
}

// targetsOf is the targets with a wrong credential in batch, sorted.
func targetsOf(batch []event) []string {
	var out []string
	for _, ev := range batch {
		if ev.result == authguard.Wrong {
			out = append(out, ev.target)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// judgeTarget starts an attack on target when a rule says so, or adds batch
// to the one that runs.
func (d *Detector) judgeTarget(ctx context.Context, st store.AuthGuardStore, target string, batch []event, now time.Time) (store.AuthAttackRow, bool, error) {
	none := store.AuthAttackRow{}
	run, running, err := st.AuthAttackRunning(ctx, target)
	if err != nil {
		return none, false, err
	}
	surfaces, wrong := run.Surfaces, int64(0)
	for _, ev := range batch {
		if ev.target == target && ev.result == authguard.Wrong {
			wrong++
			surfaces = append(surfaces, string(ev.surface))
		}
	}
	slices.Sort(surfaces)
	surfaces = slices.Compact(surfaces)
	if running {
		p := store.AuthAttackProgress{Surfaces: surfaces, Guesses: wrong}
		creds, sources, err := st.AuthGuessTally(ctx, target, now.Add(-quiet))
		if err != nil {
			return none, false, err
		}
		if creds >= activeCredentials && sources >= activeSources {
			p.ActiveAt = now
		}
		if p.Credentials, p.Sources, err = st.AuthGuessTally(ctx, target, later(run.StartedAt.Add(-Window), now.Add(-slowWindow))); err != nil {
			return none, false, err
		}
		run.Surfaces = surfaces
		return run, true, st.AuthAttackAdvance(ctx, run.ID, p)
	}
	// What an ended attack left behind must not start the next one.
	last, err := st.AuthAttackLastEnd(ctx, target)
	if err != nil {
		return none, false, err
	}
	creds, sources, err := st.AuthGuessTally(ctx, target, later(last, now.Add(-Window)))
	if err != nil {
		return none, false, err
	}
	if creds < attackCredentials || sources < attackSources {
		if creds, sources, err = st.AuthGuessTally(ctx, target, later(last, now.Add(-slowWindow))); err != nil {
			return none, false, err
		}
		if creds < slowCredentials || sources < slowSources {
			return none, false, nil
		}
	}
	a := store.AuthAttackRow{ID: "atk_" + rand.Text(), Target: target, StartedAt: now, ActiveAt: now, Running: true,
		Surfaces: surfaces, Credentials: creds, Sources: sources, Guesses: int64(creds)}
	opened, err := st.AuthAttackOpen(ctx, a, d.alarm(store.AuthAlarmRow{Kind: store.AuthAlarmAttackStarted,
		AttackID: a.ID, Target: target, CreatedAt: now}))
	if err != nil {
		return none, false, err
	}
	if !opened {
		// Another replica did, a moment ago.
		return st.AuthAttackRunning(ctx, target)
	}
	d.started.Add(1)
	d.report(ctx, "auth guard: attack started; nothing more is refused in observe mode", attackEvent("auth_attack_started", a))
	return a, true, nil
}

// judgeSources catches the addresses of batch that tried too much, and looks
// at the right credentials in it.
func (d *Detector) judgeSources(ctx context.Context, st store.AuthGuardStore, batch []event, attacks map[string]store.AuthAttackRow, now time.Time) error {
	bySource := map[string][]event{}
	var order []string
	for _, ev := range batch {
		if bySource[ev.source] == nil {
			order = append(order, ev.source)
		}
		bySource[ev.source] = append(bySource[ev.source], ev)
	}
	would := map[string]store.AuthAttackProgress{}
	for _, source := range order {
		evs := bySource[source]
		row, err := st.AuthSourceGet(ctx, source)
		if err != nil {
			return err
		}
		known, caught := row.KnownUntil.After(now), row.CaughtUntil.After(now)
		// What `block` would do is judged by what was known before this batch: it
		// would have refused a new address its first right sign-in too.
		for _, ev := range evs {
			if _, attacked := attacks[ev.target]; !attacked || known || ev.unguessable {
				continue
			}
			if caught || d.overBudget(ev.target, now) {
				p := would[ev.target]
				p.WouldRefuse++
				if ev.result != authguard.Wrong {
					p.WouldRefuseRight++
				}
				would[ev.target] = p
			}
		}
		// A sign-in ahead of the guesses made the address known before them.
		// One that comes after them may be the guess that hit.
		if !known && !caught && evs[0].result == authguard.Accepted {
			if err := st.AuthSourceKnow(ctx, source, now.Add(KnownFor)); err != nil {
				return err
			}
			known = true
		}
		if !known && !caught {
			if caught, err = d.catch(ctx, st, source, evs, attacks, now); err != nil {
				return err
			}
		}
		if err := d.judgeRight(ctx, st, source, evs, known, caught, now); err != nil {
			return err
		}
	}
	for target, p := range would {
		p.Surfaces = attacks[target].Surfaces
		if err := st.AuthAttackAdvance(ctx, attacks[target].ID, p); err != nil {
			return err
		}
	}
	return nil
}

// catch marks source caught when it tried enough different credentials, and
// reports whether it now is.
func (d *Detector) catch(ctx context.Context, st store.AuthGuardStore, source string, evs []event, attacks map[string]store.AuthAttackRow, now time.Time) (bool, error) {
	at, tries := event{}, map[string]event{}
	for _, ev := range evs {
		if ev.result != authguard.Wrong {
			continue
		}
		at = ev
		if _, attacked := attacks[ev.target]; attacked {
			tries[ev.target] = ev
		}
	}
	if at.target == "" {
		return false, nil
	}
	n, err := st.AuthGuessSourceTally(ctx, source, "", now.Add(-Window))
	if err != nil {
		return false, err
	}
	if n < caughtAt {
		// Fewer are enough at a target under attack.
		at = event{}
		for target, ev := range tries {
			if n, err = st.AuthGuessSourceTally(ctx, source, target, now.Add(-Window)); err != nil {
				return false, err
			}
			if n >= caughtAtInAttack {
				at = ev
				break
			}
		}
		if at.target == "" {
			return false, nil
		}
	}
	first, err := st.AuthSourceCatch(ctx, store.AuthSourceRow{Source: source, CaughtAt: now, CaughtUntil: now.Add(CaughtFor),
		Target: at.target, Credentials: n}, caughtMax)
	if first {
		d.caught.Add(1)
	}
	if first && d.mayLogCatch(now) {
		d.report(ctx, "auth guard: address caught; nothing more is refused in observe mode", audit.Event{Action: "auth_source_caught",
			SourceAddr: at.addr, AuthTarget: at.target, AuthSurfaces: []string{string(at.surface)}, AuthCredentials: n})
	}
	// The catch may stand although dropping older ones failed.
	return first || err == nil, err
}

func (d *Detector) mayLogCatch(now time.Time) bool {
	if !d.catchLog.end.After(now) {
		d.catchLog = budget{end: now.Add(time.Minute)}
	}
	d.catchLog.n++
	return d.catchLog.n <= catchLogsPerMinute
}

// judgeRight looks at the right credentials of evs. From a caught address a
// secret that can be guessed has probably leaked or been found; from any
// other, a sign-in makes the address known.
func (d *Detector) judgeRight(ctx context.Context, st store.AuthGuardStore, source string, evs []event, known, caught bool, now time.Time) error {
	for _, ev := range evs {
		switch {
		case ev.result == authguard.Wrong:
		case caught && !ev.unguessable:
			first, err := st.AuthSourceReal(ctx, d.alarm(store.AuthAlarmRow{Kind: store.AuthAlarmRealCredential,
				Source: source, Target: ev.target, Account: ev.account, CreatedAt: now}))
			if err != nil {
				return err
			}
			if first {
				d.real.Add(1)
				d.report(ctx, "auth guard: a right secret came from a caught address; unless its owner mistyped it first, change it", audit.Event{
					Action: "auth_caught_source_real_credential", SourceAddr: ev.addr, AuthTarget: ev.target, AuthSurfaces: []string{string(ev.surface)}})
			}
		case ev.result == authguard.Accepted && !caught:
			if err := st.AuthSourceKnow(ctx, source, now.Add(KnownFor)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *Detector) overBudget(target string, now time.Time) bool {
	b := d.budgets[target]
	if !b.end.After(now) {
		b = budget{end: now.Add(Window)}
	}
	b.n++
	d.budgets[target] = b
	return b.n > unknownBudget
}

// EndQuiet ends the attacks whose guessing stopped.
func (d *Detector) EndQuiet(ctx context.Context) {
	now := d.opt.Now()
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	ended, err := d.opt.Store().AuthAttackEndIdle(ctx, now.Add(-quiet), now, func(a store.AuthAttackRow) store.AuthAlarmRow {
		return d.alarm(store.AuthAlarmRow{Kind: store.AuthAlarmAttackEnded, AttackID: a.ID, Target: a.Target, CreatedAt: now})
	})
	if err != nil {
		slog.WarnContext(ctx, "auth guard: ending quiet attacks failed", "err", err)
		return
	}
	for _, a := range ended {
		d.ended.Add(1)
		d.report(ctx, "auth guard: attack ended", attackEvent("auth_attack_ended", a))
	}
	if len(ended) > 0 {
		d.mail()
	}
}

func attackEvent(action string, a store.AuthAttackRow) audit.Event {
	return audit.Event{Action: action, AuthRecordID: a.ID, AuthTarget: a.Target, AuthSurfaces: a.Surfaces,
		AuthCredentials: a.Credentials, AuthSources: a.Sources, AuthGuesses: a.Guesses}
}

// report logs ev and writes it to the audit trail.
func (d *Detector) report(ctx context.Context, msg string, ev audit.Event) {
	slog.WarnContext(ctx, msg, "action", ev.Action, "target", ev.AuthTarget, "surfaces", ev.AuthSurfaces, "attack", ev.AuthRecordID,
		"source", ev.SourceAddr, "credentials", ev.AuthCredentials, "sources", ev.AuthSources, "guesses", ev.AuthGuesses)
	d.opt.Audit(ev)
}

// TeamWalkStopped raises the alarm that a subscribed team's messages were
// acknowledged without a result. It is no sign-in alarm and is raised in every
// mode; only its way to the operator is shared. The caller logs and audits it.
func (d *Detector) TeamWalkStopped(ctx context.Context, target string) error {
	if err := d.opt.Store().AuthAlarmRaise(ctx, d.alarm(store.AuthAlarmRow{Kind: store.AuthAlarmTeamWalkStopped,
		Target: target, CreatedAt: d.opt.Now()})); err != nil {
		return err
	}
	d.mail()
	return nil
}

// alarm completes a new alarm: its id, and whether it is to be emailed.
func (d *Detector) alarm(a store.AuthAlarmRow) store.AuthAlarmRow {
	a.ID = "alm_" + rand.Text()
	if d.opt.Mailer != nil {
		if _, ok := d.opt.Mailer.opt.Server(); ok {
			a.MailState = store.AuthAlarmMailPending
		}
	}
	return a
}

// mail has the alarms recorded so far emailed. It is called when a batch is
// done, so that the email can name the addresses caught in it.
func (d *Detector) mail() {
	if d.opt.Mailer != nil {
		d.opt.Mailer.Kick()
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
