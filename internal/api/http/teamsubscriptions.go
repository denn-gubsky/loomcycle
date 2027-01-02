package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// Armed subscriptions: a promoted team whose ENTRY state is a Starter runs on
// its own when its source channel has work.
//
// WHY A SWEEP AND NOT A LONG-LIVED SUBSCRIBER. The design called for arming on
// promote and disarming on retire, and warned that "an armed subscription for a
// retired workflow is a silent resource leak". A sweep removes the leak by
// removing the state: there is nothing armed to forget to disarm. Each tick
// asks the store which teams are promoted, so retiring one — or deleting it, or
// promoting a version whose entry is no longer a Starter — stops it being
// driven, with no lifecycle to get wrong and nothing to reconcile after a
// crash. The verification the design asked for still holds, and two of its
// three items become free: killing the replica that was driving a team means
// the next tick elsewhere picks it up, because picking it up is all there ever
// was.
//
// WHAT IT COSTS, stated plainly: this is the one part of the runtime that
// starts agent runs with no human in the loop. That is why it is default-OFF
// behind LOOMCYCLE_TEAM_SUBSCRIPTIONS, why it holds a per-team lock across the
// whole walk rather than just the decision to start one, and why it peeks
// before it walks — an idle team must cost a query, not a run.

// teamSubscription is one promoted team the sweep may drive.
type teamSubscription struct {
	DefID    string
	TenantID string
	Name     string
	Source   string // the entry Starter's source channel
	// Promoter is the confinement captured when the team was promoted, which
	// its walks run under; nil = promoted before the capture existed.
	Promoter *store.TeamDefPromoter
	// PromotedAt is when that was.
	PromotedAt time.Time
}

// SweepTeamSubscriptions runs one tick: drive every promoted team whose entry
// state is a Starter and whose source has messages waiting. The walks run side
// by side, within the bounds of subscriptionDrives.
//
// Returns once the walks it started have ended, with their number, for the
// caller's log. A walk may take hours, so the caller starts the next tick
// without waiting: a team an earlier sweep still drives is passed over.
//
// An error is returned only for a failure that stopped the sweep itself — a
// single team failing is logged and the sweep continues, because one broken
// workflow must not stop every other one from running.
func (s *Server) SweepTeamSubscriptions(ctx context.Context) (started int, err error) {
	if s.store == nil {
		return 0, nil
	}
	// A sweep has no principal: compat, stamped as every surface stamps its
	// requests. A definition's owner, when it has one, is compiled per team
	// and stamps that tenant's mode over this (subscriptionOwnerCtx).
	ctx = authz.WithMode(ctx, authz.ModeCompat)
	var (
		walks   sync.WaitGroup
		counted atomic.Int64
	)
	err = s.startSubscriptionDrives(ctx, &walks, &counted)
	walks.Wait()
	return int(counted.Load()), err
}

// startSubscriptionDrives looks for teams with work and starts a goroutine for
// each, which waits its turn and then walks the team.
func (s *Server) startSubscriptionDrives(ctx context.Context, walks *sync.WaitGroup, started *atomic.Int64) error {
	if !s.subDrives.listing.TryLock() {
		return nil // the last tick is still looking
	}
	defer s.subDrives.listing.Unlock()
	subs, err := s.listTeamSubscriptions(ctx)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if !s.subBackoff.ready(sub.DefID) {
			continue // failing; not yet time to try again
		}
		// Looked at before the team takes its turn, so an idle team never
		// waits for one. driveTeamSubscription looks again under the lock.
		has, err := s.sourceHasWork(ctx, sub)
		if err != nil {
			// Logged, not returned: a team whose channel is undeclared or
			// whose def stopped parsing must not silence the rest.
			slog.Warn("team-subscriptions: subscription failed", "tenant", sub.TenantID, "team", sub.Name, "err", err)
			continue
		}
		if !has || !s.subDrives.claim(sub) {
			continue
		}
		walks.Add(1)
		safego.Go(ctx, "team_subscriptions.drive", func() {
			defer walks.Done()
			defer s.subDrives.done(sub)
			ran, err := s.driveInTurn(ctx, sub)
			if err != nil {
				slog.Warn("team-subscriptions: subscription failed", "tenant", sub.TenantID, "team", sub.Name, "err", err)
			} else if ran {
				started.Add(1)
			}
		})
	}
	return nil
}

// driveInTurn drives one team once there is a place for its walk. The wait may
// be long, so a team retired, re-versioned or promoted by somebody else
// meanwhile is left to the next tick, which reads it afresh.
func (s *Server) driveInTurn(ctx context.Context, sub teamSubscription) (bool, error) {
	release, ok := s.subDrives.place(ctx, sub.TenantID)
	if !ok {
		return false, nil // shutting down
	}
	defer release()
	now, err := s.store.TeamDefGetActive(ctx, sub.TenantID, sub.Name)
	var gone *store.ErrNotFound
	if errors.As(err, &gone) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the active version: %w", err)
	}
	if now.DefID != sub.DefID || now.Retired || !reflect.DeepEqual(now.ActivePromoter, sub.Promoter) {
		return false, nil
	}
	return s.driveTeamSubscription(ctx, sub)
}

// listTeamSubscriptions enumerates the promoted teams that are driveable.
//
// The enumeration IS the arming. A team appears here because its active pointer
// names a live version whose entry is a Starter — so promote arms it, retire
// and delete disarm it, and promoting a version with a different entry changes
// what is driven, all without a single piece of runtime state.
func (s *Server) listTeamSubscriptions(ctx context.Context) ([]teamSubscription, error) {
	names, err := s.store.TeamDefListNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("list teams: %w", err)
	}
	var out []teamSubscription
	for _, n := range names {
		// No active pointer = nothing promoted. A retired active version is
		// NOT driven: soft-retire is how an operator takes a workflow out of
		// service, and it would be a poor take-out-of-service that kept
		// running it.
		if n.ActiveDefID == "" || n.ActiveRetired {
			continue
		}
		row, err := s.store.TeamDefGet(ctx, n.ActiveDefID)
		if err != nil {
			slog.Warn("team-subscriptions: read active def failed", "tenant", n.TenantID, "team", n.Name, "err", err)
			continue
		}
		def, err := teamgraph.Parse(row.Definition)
		if err != nil {
			slog.Warn("team-subscriptions: parse failed", "tenant", n.TenantID, "team", n.Name, "err", err)
			continue
		}
		entry, ok := teamgraph.StateByID(def, def.Entry)
		if !ok || entry.Handler.Kind != teamgraph.HandlerStarter || entry.Handler.Source == nil {
			continue // not a subscriber — an ordinary team runs when asked
		}
		// A Starter that reads a DOCUMENT cannot be armed: there is no
		// channel to wake on and no cursor to say what is new, so driving it
		// would re-walk the same document every tick. It runs when asked.
		// Nor can one that reads the walk's INPUT: there is no source to
		// sweep at all — the input is whatever the caller runs it with.
		if entry.Handler.Source.IsDocument() || entry.Handler.Source.IsInput() {
			continue
		}
		// Nor one that reads a channel of the team's OWN: nothing outside a
		// walk of the team writes to it, so there is never work to find before
		// a walk runs — and it runs when asked.
		if _, isLocal := teamgraph.LocalRef(entry.Handler.Source.Channel); isLocal {
			continue
		}
		out = append(out, teamSubscription{
			DefID: row.DefID, TenantID: row.TenantID, Name: row.Name,
			Source:   entry.Handler.Source.Channel,
			Promoter: n.ActivePromoter, PromotedAt: n.ActivePromotedAt,
		})
	}
	// Deterministic order so a log reads the same way twice and a test can
	// assert on it.
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantID != out[j].TenantID {
			return out[i].TenantID < out[j].TenantID
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// driveTeamSubscription runs one team's walk if its source has work, under the
// team's own advisory lock so exactly one replica drives it at a time.
//
// Reports whether a walk was started. Not started is the common case and is not
// an error: most ticks find an empty channel.
func (s *Server) driveTeamSubscription(ctx context.Context, sub teamSubscription) (bool, error) {
	if !s.subBackoff.ready(sub.DefID) {
		return false, nil // failing; not yet time to try again
	}
	started := false
	run := func(c context.Context) error {
		has, err := s.sourceHasWork(c, sub)
		if err != nil || !has {
			return err
		}
		started = true
		slog.Info("team-subscriptions: starting a walk", "tenant", sub.TenantID, "team", sub.Name)
		return s.runSubscribedTeam(c, sub)
	}
	// No cluster coordinator = single process; drive it directly. A
	// single-replica deployment must not need Postgres to run its workflows.
	if s.advisoryLock == nil {
		return started, run(ctx)
	}
	// TryRun holds the lock for the whole of run — the peek AND the walk — so
	// a second replica (or this replica's next tick) cannot start a concurrent
	// walk over the same source. A lost race returns (false, nil): another
	// replica has it, which is the expected case and not worth logging.
	if _, err := s.advisoryLock.TryRun(ctx, coord.TeamSubscriptionLockKey(sub.DefID), run); err != nil {
		return started, err
	}
	return started, nil
}

// sourceHasWork peeks the entry Starter's source after its committed cursor.
// A peek, not a read: the walk itself moves the cursor, and a sweep that
// consumed would eat the very message it was starting the walk for. From the
// committed cursor, not the oldest message: acked messages are done, and
// counting them as work re-walked the team on every tick.
func (s *Server) sourceHasWork(ctx context.Context, sub teamSubscription) (bool, error) {
	def, ok := s.ResolveChannelScope(ctx, sub.TenantID, sub.Source)
	if !ok {
		return false, fmt.Errorf("source channel %q is not declared", sub.Source)
	}
	scope, scopeID, err := subscriptionScope(def.Scope, sub.Source)
	if err != nil {
		return false, err
	}
	from, err := s.store.ChannelCommittedCursor(ctx, sub.TenantID, sub.Source, scope, scopeID)
	if err != nil {
		return false, fmt.Errorf("cursor %q: %w", sub.Source, err)
	}
	msgs, err := s.store.ChannelPeek(ctx, sub.TenantID, sub.Source, scope, scopeID, from, 1)
	if err != nil {
		return false, fmt.Errorf("peek %q: %w", sub.Source, err)
	}
	return len(msgs) > 0, nil
}

// subscriptionScope resolves where a subscribed team reads from.
//
// A sweep has no user and no agent, so it can drive only a channel whose
// declared scope needs neither. That is a REFUSAL rather than a guess: an
// agent- or user-scoped channel has a separate queue per agent or per user, and
// picking one would silently drive a single arbitrary queue while every other
// one accumulated unread — a workflow that looks like it is running and is
// quietly ignoring most of its work.
//
// tenant and global both work: a tenant-scoped source reads under the team's
// own tenant (the store's tenant column isolates it), and a global one reads
// the team's tenant's layer of it merged with the operator's (heartbeats,
// an operator's schedules) — see store.ChannelReadTenants.
func subscriptionScope(declared, channel string) (store.MemoryScope, string, error) {
	switch declared {
	case "global":
		return store.MemoryScopeGlobal, "", nil
	case "tenant":
		return store.MemoryScopeTenant, "", nil
	case "agent", "user":
		return "", "", fmt.Errorf(
			"source channel %q is scope=%s, which has a separate queue per %s — "+
				"a subscribed team has no %s to read as. Declare the source scope: tenant or global",
			channel, declared, declared, declared)
	default:
		return "", "", fmt.Errorf("source channel %q has unknown scope %q", channel, declared)
	}
}

// subscriptionCtx stamps the identity a subscribed walk runs under.
//
// THE TEAM'S OWN TENANT, never an admin. op=run resolves a def_id under the
// caller's tenant and folds a mismatch into an opaque not-found — so a sweep
// running under the empty tenant cannot even see the team it is trying to
// drive. (It could not, until this existed: every drive failed `def_id … not
// found`, which is also exactly the refusal a cross-tenant caller gets, so the
// message was telling the truth.) Taking the tenant from the def ROW keeps the
// authority model intact: it is the authoritative owner, not something the
// sweep chose.
//
// The user is `_system`, the same attribution internal publishes carry, so a
// run started by nobody is not attributed to somebody.
//
// AS CONFINED AS ITS PROMOTER. Nobody is on ctx, so nothing else can restrict
// the walk: without this every subscription walk could spend the operator's
// provider key and ran outside any isolation, whoever armed it — a restricted
// run publishing to a subscribed channel set off an unrestricted one. The bits
// go on the run identity, where admission reads a calling run's bits, so the
// walk and every member it spawns carry them exactly as a manual walk does.
//
// A team promoted before the capture existed has none, and runs ISOLATED — fail
// closed — until it is promoted again. Its operator-key restriction follows the
// deployment gate, as every run's does: with the gate off nobody is denied the
// key, and a re-promote would capture exactly that, so gate-off stays
// byte-identical. Warned once per team per process, not per walk: a sweep ticks
// far too often for a per-walk line.
func (s *Server) subscriptionCtx(ctx context.Context, sub teamSubscription) context.Context {
	promoter := store.TeamDefPromoter{OperatorKeyRestricted: s.cfg().Env.OperatorKeyRestriction, Isolated: true}
	if sub.Promoter != nil {
		promoter = *sub.Promoter
	} else if s.subUncaptured.first(sub.TenantID + "\x00" + sub.Name) {
		slog.Warn("team-subscriptions: the team was promoted before its promoter's confinement was recorded, "+
			"so its walks run isolated (and denied the operator's provider key while LOOMCYCLE_OPERATOR_KEY_RESTRICTION is on). "+
			"Promote the team again (TeamDef op=promote) to run it with its promoter's access.", "tenant", sub.TenantID, "team", sub.Name)
	}
	return tools.WithRunIdentity(ctx, tools.RunIdentityValue{
		TenantID:              sub.TenantID,
		UserID:                channels.SystemPublisherUserID,
		AgentID:               "team:" + sub.Name,
		OperatorKeyRestricted: promoter.OperatorKeyRestricted,
		Isolated:              promoter.Isolated,
		// The system user is no person, so there is no user whose own
		// credentials the walk may use: whatever the promoter could do, the
		// walk's members resolve $cred: for their agent and tenant only.
		CredentialsNoUserScope: true,
	})
}

// subscriptionOwnerCtx binds a subscribed walk by its promoter's access-control
// set (RFC EY), as a `delivery: team` schedule or webhook binds its walk by its
// definition's owner: the promoter's CURRENT set compiled, `run team:<name>`
// asked for it, and the set put on the walk's run policy, from where every
// member is narrowed by it, asked `spawn agent:` for it, and records it as
// acl_origin for a resume (triggerWalkOwnerCtx). Without it the walk's members
// ran on their agents' full grants, so anyone bound to a deny who could
// promote a subscribed team could have a walk do what the deny withholds.
//
// A deny is an *errACLDenied and an unreadable set ErrACLUnavailable; both are
// audited, and neither starts a walk. Nor does a promoter whose account is
// disabled or gone, or cannot be read (TriggerAuthorRemoved), as for a
// schedule's author: somebody else promotes the team to take it over.
//
// The transport is left unstamped: a sweep arrives on none of authz.Transports,
// so a rule conditioned on a transport does not hold for it.
//
// No owner, as for a trigger with none: a pointer never captured runs isolated
// (subscriptionCtx); one captured with no subject (open mode) runs as before;
// and one promoted before the owner was recorded runs as before too — as a
// schedule written before its acl_owner existed fires as before — warned once
// per team, because promoting it again is the fix and only the operator can.
func (s *Server) subscriptionOwnerCtx(ctx context.Context, sub teamSubscription) (context.Context, error) {
	p := sub.Promoter
	if p == nil {
		return ctx, nil
	}
	if p.ACLOwnerUnrecorded {
		if s.aclResolver != nil && s.subUncaptured.first(sub.TenantID+"\x00"+sub.Name+"\x00acl_owner") {
			slog.Warn("team-subscriptions: the team was promoted before its promoter was recorded, "+
				"so no access-control rules bind its walks. Promote the team again (TeamDef op=promote) "+
				"to bind them by the promoter's rules.", "tenant", sub.TenantID, "team", sub.Name)
		}
		return ctx, nil
	}
	removed, err := s.TriggerAuthorRemoved(ctx, p.ACLOwner, sub.PromotedAt)
	if err != nil {
		return ctx, fmt.Errorf("the account of the team's promoter could not be read: %w", err)
	}
	if removed != "" {
		return ctx, fmt.Errorf("the account of the team's promoter can no longer start anything (%s); promote the team again as another operator to take it over", removed)
	}
	return s.triggerWalkOwnerCtx(ctx, p.ACLOwner, nil, sub.Name)
}

// warnOnce reports true the first time it sees a key. The zero value works,
// for the same reason subscriptionBackoff's does.
type warnOnce struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (w *warnOnce) first(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen[key] {
		return false
	}
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	w.seen[key] = true
	return true
}

// backoff decides whether a team that FAILED recently may be driven again yet,
// and records the outcome.
//
// An autonomous driver needs this and a human-triggered run does not. A walk
// that fails does not ack its source — `after_results` is at-least-once by
// design, so the batch redelivers — which under a person means "they see the
// error and fix it", and under a sweep means the same wave every tick forever.
// A poison message would burn tokens at tick rate until someone noticed.
//
// Exponential, capped, and reset by any success. In-memory and per-replica on
// purpose: another replica may retry sooner, which is right — a failure local
// to one process must not take a workflow out of service cluster-wide.
//
// The ZERO VALUE works. A Server assembled without a constructor — every test
// fixture in this package does that — would otherwise carry a nil backoff and
// silently lose the protection, which is the worst way to lose it. The maps are
// built on first use under the lock.
type subscriptionBackoff struct {
	mu    sync.Mutex
	until map[string]time.Time
	fails map[string]int

	// now is time.Now when nil; a test sets it while no sweep runs.
	now func() time.Time
}

func (b *subscriptionBackoff) clock() time.Time {
	if b.now == nil {
		return time.Now()
	}
	return b.now()
}

// maxSubscriptionBackoff caps the delay. Long enough that a broken workflow is
// cheap, short enough that a fixed one recovers without a restart.
const maxSubscriptionBackoff = 10 * time.Minute

func (b *subscriptionBackoff) ready(defID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.clock().Before(b.until[defID]) // a nil map reads as the zero Time
}

func (b *subscriptionBackoff) record(defID string, walkErr error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if walkErr == nil {
		delete(b.until, defID)
		delete(b.fails, defID)
		return
	}
	if b.until == nil {
		b.until, b.fails = map[string]time.Time{}, map[string]int{}
	}
	b.fails[defID]++
	d := time.Duration(1<<min(b.fails[defID], 10)) * time.Second
	if d > maxSubscriptionBackoff {
		d = maxSubscriptionBackoff
	}
	b.until[defID] = b.clock().Add(d)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// promotedByPerson reports whether a caller with a credential of its own, an
// operator or a member outside any run, put the team in service. That caller
// decided that messages on the channel set off its members, so they hold their
// own definitions' grants, as when the same caller starts the team by hand.
//
// Everything else is no: a run's promote (its text may come from the web, and
// a run gains nothing it does not hold), a promote with no subject on ctx (open
// mode, the server writing a yaml team), and one whose promoter was not fully
// recorded, whose access-control rules could not bind the walk either.
func (sub teamSubscription) promotedByPerson() bool {
	switch sub.Promoter.Holder().Class {
	case store.DefPromoterOperator, store.DefPromoterMember:
		return true
	}
	return false
}

type ctxKeyUngrantedWalk struct{}

// withUngrantedWalk marks the start of a subscribed walk no person answers for.
func withUngrantedWalk(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyUngrantedWalk{}, true)
}

// isUngrantedWalk reports whether the walk starting under ctx leaves its
// members without the grants a starting run would have to hold.
func isUngrantedWalk(ctx context.Context) bool {
	on, _ := ctx.Value(ctxKeyUngrantedWalk{}).(bool)
	return on
}

// runSubscribedTeam starts the walk through the same op=run an operator uses,
// so a subscribed run and a manual one take ONE code path — admission, the
// breakpoint set, the run row and its finish are all identical, and a bug fixed
// in one is fixed in both.
func (s *Server) runSubscribedTeam(ctx context.Context, sub teamSubscription) error {
	// Never queued in a walk group: the message waits on its channel, which is a
	// queue already, until the walk can start.
	input, err := json.Marshal(map[string]any{"op": "run", "def_id": sub.DefID, "admission": "reject"})
	if err != nil {
		return err
	}
	// Under the sweep's ctx on purpose (RFC ES F1): the walk runs inside an
	// advisory lock that pins a pool connection until it returns, so a walk
	// that outlived a shutdown would hold the pool's close until the SIGKILL.
	// A shutdown cancels it; its source is not acked, so the next sweep runs
	// it again.
	if !sub.promotedByPerson() {
		ctx = withUngrantedWalk(ctx)
	}
	walkCtx, err := s.subscriptionOwnerCtx(s.subscriptionCtx(ctx, sub), sub)
	if err != nil {
		// A deny, or a set that cannot be read: no walk, the source is not
		// acked, and the backoff keeps a standing deny from being asked at
		// tick rate. A binding lifted (or a store back) is picked up on the
		// next try.
		s.subBackoff.record(sub.DefID, err)
		return err
	}
	// The walk returns once the member runs it waits for have ended, so its
	// place, its team and the lock are still held while those wind down. Others
	// may outlive it: a member's resident and background children are cancelled
	// but not waited for, and a walk a member started detached runs on.
	walkCtx, stopLimit := s.subDrives.limitWalk(walkCtx, sub)
	defer stopLimit()
	batch := &subscribedBatch{source: sub.Source}
	res, err := s.TeamDef(context.WithValue(walkCtx, ctxKeySubscribedBatch{}, batch), input)
	if (err != nil || res.IsError) && errors.Is(context.Cause(walkCtx), errSubscribedWalkTooOld) {
		s.countWalkLimit(walkCtx, sub, batch)
	}
	if err != nil {
		s.subBackoff.record(sub.DefID, err)
		return err
	}
	if res.IsError && builtin.WalkRefusalCode(res.Text) == builtin.WalkLimitCode {
		return nil // no failure, so no backoff: the next sweep asks again
	}
	if res.IsError {
		// A failed walk does NOT ack its source, so without a backoff the same
		// message drives the same failure on the very next tick.
		s.subBackoff.record(sub.DefID, fmt.Errorf("%s", res.Text))
		// The walk ran and failed — the workflow's own outcome, not a sweep
		// fault, and already recorded on its run. Logged so an operator
		// watching the sweep sees it without reading the runs list.
		slog.Warn("team-subscriptions: walk failed (backing off)", "tenant", sub.TenantID, "team", sub.Name, "result", res.Text)
		return nil
	}
	s.subBackoff.record(sub.DefID, nil)
	return nil
}
