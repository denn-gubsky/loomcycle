package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/channellisten"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// The transcript rows of RFC HL §1. Store-only: the live stream and a
// re-attach show the channel_delivery events instead.
const (
	// rowChannelListen records a listen, so a resumed run listens again.
	rowChannelListen = "channel_listen"
	// rowChannelUnlisten records an unlisten.
	rowChannelUnlisten = "channel_unlisten"
	// rowChannelInput records a delivery the run took, replayed as the same
	// fenced turn.
	rowChannelInput = "channel_input"
)

// channelListenRow is a channel_listen row: what the run listens to and the
// scope identity it reads under.
type channelListenRow struct {
	Channel  string `json:"channel"`
	Stored   string `json:"stored"`
	TenantID string `json:"tenant_id,omitempty"`
	Scope    string `json:"scope"`
	ScopeID  string `json:"scope_id,omitempty"`
	Wake     bool   `json:"wake,omitempty"`
}

// channelInputRow is a channel_input row: one delivery as the run took it.
type channelInputRow struct {
	Channel string `json:"channel"`
	// Stored is the name the channel is stored under: the replayed turn
	// names the sentinel publishers only on a workspace's own channel, as
	// the live one did. Absent on a row from before it: named as stored.
	Stored string `json:"stored,omitempty"`
	Wake   bool   `json:"wake,omitempty"`
	// RunUser is the run's user when the delivery was taken, so a replayed
	// turn names a surface's people as the live one did. Absent on a row
	// from before it.
	RunUser  string                 `json:"run_user,omitempty"`
	Messages []channelInputRowEntry `json:"messages"`
}

type channelInputRowEntry struct {
	ID        string `json:"id"`
	Publisher string `json:"publisher,omitempty"`
	Payload   string `json:"payload"`
	// Role is the role a person of a shared surface held when the core
	// published the message (RFC IH §6.6), so a replayed turn names them
	// as the live one did. Absent elsewhere.
	Role string `json:"role,omitempty"`
	// ActingFor is the user an agent member of a shared surface acted for
	// (RFC IH §6.10), recorded as the live turn named it. Absent elsewhere.
	ActingFor string `json:"acting_for,omitempty"`
}

func (r channelInputRow) batch() *steer.ChannelBatch {
	b := &steer.ChannelBatch{Channel: r.Channel, Stored: r.Stored, Wake: r.Wake, RunUser: r.RunUser, Messages: make([]steer.ChannelItem, 0, len(r.Messages))}
	for _, m := range r.Messages {
		b.Messages = append(b.Messages, steer.ChannelItem{ID: m.ID, Publisher: m.Publisher, Payload: m.Payload, Role: m.Role, ActingFor: m.ActingFor})
	}
	return b
}

// runListener is a top-level run's tools.ChannelListener: the Channel tool's
// listen and unlisten reach the run's pump through it, and the loop's
// OnChannel and ChannelBacklog are its.
type runListener struct {
	s                *Server
	runID            string
	tenantID, userID string
	// refusal is why the run may not listen to an ordinary channel, and
	// wsRefusal why not to its own workspaces' channels. The pump runs
	// when either is "" (RFC HL P2 ruling 1): with only workspace.link on,
	// the run listens to its own "@" channels and nothing else.
	refusal          string
	wsRefusal        string
	pump             *channellisten.Pump // nil when both refusals are set
	emit             func(providers.Event)
	mu               sync.Mutex
	listened         map[string]channelListenRow
	runCtx           context.Context
	stopOnce         sync.Once
	startedListening bool
	// pumpDone is closed once the pump's goroutine has returned. The pump
	// lives as long as runCtx, not until stop: a caller that must know the
	// store is no longer read for the run (a test closing its store) cancels
	// runCtx and waits on it. Nil when there is no pump.
	pumpDone chan struct{}
	// ceiling is the run's wake count since its operator's last turn, shared
	// by channel and child-end wakes (RFC IA). Never nil on a listener.
	ceiling *wakeCeiling
}

// newRunListener makes a top-level run's listener. With both
// channel_listen and workspace.link off, or for a stateful run, it refuses
// every listen and starts no pump. With only workspace.link on, it listens
// to the run's own workspace channels and refuses every other.
func (s *Server) newRunListener(runCtx context.Context, runID, tenantID, userID string, stateful bool, emit func(providers.Event)) *runListener {
	l := &runListener{s: s, runID: runID, tenantID: tenantID, userID: userID, emit: emit, runCtx: runCtx, listened: map[string]channelListenRow{},
		ceiling: newWakeCeiling(runID, tenantID)}
	conf := s.cfg()
	if conf == nil || s.store == nil || s.steerReg == nil {
		l.refusal, l.wsRefusal = tools.ChannelListenOff, tools.ChannelListenOff
		return l
	}
	// A switch that is off is named before a stateful run, as in P1: the
	// refusal says what an operator would have to change first.
	l.refusal = listenRefusal(conf.ChannelListen.Enabled, stateful)
	l.wsRefusal = listenRefusal(conf.ChannelListen.Enabled || conf.Workspace.Link.Enabled, stateful)
	if l.wsRefusal != "" {
		return l
	}
	cl := conf.ChannelListen.Resolved()
	var bus channellisten.Bus
	if s.channelBus != nil { // a nil *channels.Bus must not become a non-nil interface
		bus = s.channelBus
	}
	l.pump = channellisten.New(channellisten.Options{
		RunID: runID, UserID: userID, Store: s.store, Bus: bus,
		Offer: func(m steer.Message) bool {
			delivered, found, closed := s.steerReg.PushLocal(runID, m)
			return delivered && found && !closed
		},
		Parked:            func() bool { return s.steerReg.IsParked(runID) },
		Paused:            s.runtimePaused,
		MaxPerRun:         cl.MaxPerRun,
		MaxWakesPerMinute: cl.MaxWakesPerMinute,
		// H-N1: a program cannot drive the run past
		// config.ChannelListenMaxWakesPerOwnerTurn turns while its operator is
		// away — channel and child-end wakes together (RFC IA), so the count
		// lives on the listener, not in the pump.
		OwnerWakes:  l.ceiling,
		WakeAllowed: s.wakeBudgetCheck(tenantID, userID),
		OnWake:      func(ch channellisten.Channel, n int) { s.recordChannelWake(runID, tenantID, ch.Name, n) },
	})
	l.pumpDone = make(chan struct{})
	safego.Go(runCtx, "channellisten.pump", func() {
		defer close(l.pumpDone)
		l.pump.Run(runCtx)
	})
	return l
}

// listenRefusal is why a run may not listen under a switch: off, then a
// stateful run, else none.
func listenRefusal(on, stateful bool) string {
	switch {
	case !on:
		return tools.ChannelListenOff
	case stateful:
		return tools.ChannelListenStateful
	}
	return ""
}

// wakeBudgetCheck refuses a wake while (tenant, user) is over a hard token
// budget (RFC HL §6, RFC AW): a wake is a model call.
func (s *Server) wakeBudgetCheck(tenantID, userID string) func() error {
	if s.limits == nil {
		return nil
	}
	return func() error {
		if dec := s.limits.Check(tenantID, userID); !dec.Allowed {
			return errors.New(dec.Refusal.Message)
		}
		return nil
	}
}

// recordChannelWake audits a wake (RFC HL §6): the run, the channel and how
// many messages it brought. Best effort: the wake has happened.
func (s *Server) recordChannelWake(runID, tenantID, channel string, n int) {
	slog.Info("channel listen: a channel woke a run", "run_id", runID, "tenant", tenantID, "channel", channel, "messages", n)
	if s.tokenAudit == nil {
		return
	}
	if err := s.tokenAudit.Record(audit.Event{Action: "channel_wake", TargetTenant: tenantID, TargetName: "channel:" + channel,
		ChannelWakeRunID: runID, ChannelWakeMessages: n}); err != nil {
		slog.Warn("audit: channel_wake not recorded", "run_id", runID, "err", err)
	}
}

func (l *runListener) RunID() string            { return l.runID }
func (l *runListener) Refusal() string          { return l.refusal }
func (l *runListener) WorkspaceRefusal() string { return l.wsRefusal }

// refusalFor is why the run may not listen to the channel stored as stored.
func (l *runListener) refusalFor(stored string) string {
	if isWorkspaceStored(stored) {
		return l.wsRefusal
	}
	return l.refusal
}

// isWorkspaceStored reports whether stored is a workspace's own channel.
func isWorkspaceStored(stored string) bool {
	return strings.HasPrefix(stored, wsspec.ChannelPrefix)
}

func (l *runListener) Listen(ctx context.Context, req tools.ChannelListenRequest) error {
	if r := l.refusalFor(req.Stored); l.pump == nil || r != "" {
		return fmt.Errorf("channel listen refused (%s)", r)
	}
	if id, _, ok := wsspec.Split(req.Stored); ok {
		l.pruneWorkspaces(ctx, id)
	}
	return l.listen(ctx, req)
}

// listen is Listen without the refusal check and the prune.
func (l *runListener) listen(ctx context.Context, req tools.ChannelListenRequest) error {
	row := channelListenRow{Channel: req.Name, Stored: req.Stored, TenantID: req.TenantID, Scope: req.Scope, ScopeID: req.ScopeID, Wake: req.Wake}
	from := channellisten.FromNow
	if req.From == "oldest" {
		from = channellisten.FromOldest
	}
	if err := l.pump.Listen(ctx, row.pumpChannel(), from); err != nil {
		if errors.Is(err, channellisten.ErrLimit) {
			return tools.ErrChannelListenLimit
		}
		return err
	}
	l.mu.Lock()
	l.startedListening = true
	l.mu.Unlock()
	// The row is what a resume listens again from: a listen it does not hold
	// would end silently at the next resume, so it is undone instead.
	if err := l.appendRow(ctx, rowChannelListen, row); err != nil {
		l.pump.Unlisten(req.Name)
		return fmt.Errorf("channel listen: record the listen: %w", err)
	}
	l.mu.Lock()
	l.listened[req.Name] = row
	l.mu.Unlock()
	return nil
}

func (l *runListener) Unlisten(ctx context.Context, name string) (bool, error) {
	if l.pump == nil {
		return false, fmt.Errorf("channel listen refused (%s)", l.wsRefusal)
	}
	was := l.pump.Unlisten(name)
	l.mu.Lock()
	delete(l.listened, name)
	l.mu.Unlock()
	if was {
		_ = l.appendRow(ctx, rowChannelUnlisten, map[string]string{"channel": name})
	}
	return was, nil
}

// Apply is tools.ChannelListener's: the run listens to what workspace ws
// declares (RFC HL B4). The channel_listen and channel_unlisten rows it
// writes are the ordinary ones, so a resume listens again to exactly what
// the last Apply left, re-resolving each "@" name against the row then.
func (l *runListener) Apply(ctx context.Context, ws store.WorkspaceRow, decl store.WorkspaceChannels) (tools.ChannelApplied, error) {
	if l.wsRefusal != "" || l.pump == nil {
		return tools.ChannelApplied{Off: l.wsRefusal}, nil
	}
	tenantID := tools.RunIdentity(ctx).TenantID
	if ws.ID == "" || ws.Name == "" || ws.OwnerRunID != l.runID || ws.TenantID != tenantID {
		return tools.ChannelApplied{}, errors.New("channel listen: apply a declaration only to the run's own workspace")
	}
	l.pruneWorkspaces(ctx, ws.ID)
	prefix := wsspec.RefPrefix + ws.Name + "/"
	want := map[string]tools.ChannelListenRequest{}
	add := func(name string, wake bool) {
		want[prefix+name] = tools.ChannelListenRequest{Name: prefix + name, Stored: wsspec.StoredName(ws.ID, name),
			TenantID: tenantID, Scope: string(store.MemoryScopeTenant), Wake: wake, From: channellisten.FromOldest}
	}
	for name, ch := range decl {
		if ch.From == store.WorkspaceChannelFromApp && (ch.Listen == nil || *ch.Listen) {
			add(name, ch.Wake)
		}
	}
	// The runtime's notices exist only beside a declaration (RFC HL B14).
	if len(decl) > 0 {
		add(wsspec.RuntimeChannel, true)
	}

	l.mu.Lock()
	var drop []string
	for name, row := range l.listened {
		if _, keep := want[name]; !keep && strings.HasPrefix(name, prefix) {
			drop = append(drop, name)
		}
		// Listening again to what is listened to already, as it is, would
		// only write another row.
		if req, ok := want[name]; ok && row.Stored == req.Stored && row.Wake == req.Wake && row.TenantID == req.TenantID {
			delete(want, name)
		}
	}
	l.mu.Unlock()
	sort.Strings(drop)
	var errs []error
	for _, name := range drop {
		if _, err := l.Unlisten(ctx, name); err != nil {
			errs = append(errs, err)
		}
	}
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := l.listen(ctx, want[name]); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	var out tools.ChannelApplied
	l.mu.Lock()
	for name := range l.listened {
		if strings.HasPrefix(name, prefix) {
			out.Listening = append(out.Listening, name)
		}
	}
	l.mu.Unlock()
	sort.Strings(out.Listening)
	return out, errors.Join(errs...)
}

// pruneWorkspaces unlistens the run's listens of every workspace other than
// keepID that no longer resolves for the run: its row gone, not ready, or
// not the run's. A workspace's channels do not count against
// channel_listen.max_per_run, so this is what bounds them: each listen of a
// workspace channel first drops the dead workspaces' listens, and what is
// left is at most workspace.max_per_run workspaces of max_channels+1
// channels each. A store fault keeps that workspace's listens until the
// next prune; listening to a dead channel costs reads, never a delivery.
func (l *runListener) pruneWorkspaces(ctx context.Context, keepID string) {
	l.mu.Lock()
	byID := map[string][]string{}
	for name, row := range l.listened {
		if id, _, ok := wsspec.Split(row.Stored); ok && id != keepID {
			byID[id] = append(byID[id], name)
		}
	}
	l.mu.Unlock()
	if len(byID) == 0 {
		return
	}
	tenantID := tools.RunIdentity(ctx).TenantID
	for id, names := range byID {
		row, err := l.s.store.WorkspaceGet(ctx, tenantID, id)
		var nf *store.ErrNotFound
		switch {
		case errors.As(err, &nf):
		case err != nil:
			slog.Warn("channel listen: read a workspace to prune its listens", "run_id", l.runID, "workspace", id, "err", err)
			continue
		case row.State == store.WorkspaceReady && row.OwnerRunID == l.runID:
			continue
		}
		sort.Strings(names)
		for _, name := range names {
			if _, err := l.Unlisten(ctx, name); err != nil {
				slog.Warn("channel listen: unlisten a released workspace's channel", "run_id", l.runID, "channel", name, "err", err)
			}
		}
	}
}

// resume listens again, from the stored cursors, to what the run's
// transcript says it listened to and may listen to still. ctx is the resumed
// run's loop context: each channel is resolved again against its policy,
// identity and isolation, and one that no longer resolves, or now resolves
// to another channel, is not listened to again.
func (l *runListener) resume(ctx context.Context, rows []channelListenRow) {
	if l.pump == nil {
		if len(rows) > 0 {
			slog.Warn("channel listen: a resumed run no longer listens", "run_id", l.runID, "reason", l.refusal, "channels", len(rows))
		}
		return
	}
	for _, row := range rows {
		if r := l.refusalFor(row.Stored); r != "" {
			slog.Warn("channel listen: a resumed run no longer listens to this channel", "run_id", l.runID, "channel", row.Channel, "reason", r)
			continue
		}
		stored, scope, scopeID, err := builtin.ResolveListen(ctx, l.s.store, row.Channel)
		if err == nil && (stored != row.Stored || string(scope) != row.Scope || scopeID != row.ScopeID || row.TenantID != tools.RunIdentity(ctx).TenantID) {
			err = errors.New("the channel resolves to another one now")
		}
		if err != nil {
			slog.Warn("channel listen: a resumed run may no longer listen", "run_id", l.runID, "channel", row.Channel, "err", err)
			continue
		}
		if err := l.pump.Listen(ctx, row.pumpChannel(), channellisten.FromStored); err != nil {
			slog.Warn("channel listen: a resumed run could not listen again", "run_id", l.runID, "channel", row.Channel, "err", err)
			continue
		}
		l.mu.Lock()
		l.listened[row.Channel] = row
		l.startedListening = true
		l.mu.Unlock()
	}
}

func (r channelListenRow) pumpChannel() channellisten.Channel {
	return channellisten.Channel{Name: r.Channel, Stored: r.Stored, TenantID: r.TenantID, Scope: store.MemoryScope(r.Scope), ScopeID: r.ScopeID, Wake: r.Wake}
}

func (l *runListener) appendRow(ctx context.Context, typ string, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := l.s.store.AppendEvent(context.WithoutCancel(ctx), l.runID, typ, payload); err != nil {
		slog.Error("store: AppendEvent failed", "run_id", l.runID, "type", typ, "err", err)
		return err
	}
	return nil
}

// onChannel records a delivery the loop took: the channel_input row the
// transcript replays, then one channel_delivery event per message, marked as
// a listener's. The loop settles the delivery after this returns, so the
// cursor moves only once the row is written; when it is not, the error
// refuses the delivery and the batch is offered again.
func (l *runListener) onChannel(m steer.Message) error {
	b := m.Channel
	if b == nil {
		return errors.New("channel listen: a delivery with no batch")
	}
	row := channelInputRow{Channel: b.Channel, Stored: b.Stored, Wake: b.Wake, RunUser: b.RunUser, Messages: make([]channelInputRowEntry, 0, len(b.Messages))}
	for _, it := range b.Messages {
		row.Messages = append(row.Messages, channelInputRowEntry{ID: it.ID, Publisher: it.Publisher, Payload: it.Payload, Role: it.Role, ActingFor: it.ActingFor})
	}
	if err := l.appendRow(l.runCtx, rowChannelInput, row); err != nil {
		return err
	}
	l.mu.Lock()
	ch := l.listened[b.Channel]
	l.mu.Unlock()
	for _, it := range b.Messages {
		l.emit(providers.Event{Type: providers.EventChannelDelivery, Channel: &providers.ChannelEventInfo{
			Channel: b.Channel, MessageID: it.ID, Scope: ch.Scope, ScopeID: ch.ScopeID,
			PayloadBytes: len(it.Payload), PayloadPreview: previewOf(it.Payload), Cursor: it.ID,
			Listener: true, Wake: b.Wake,
			Publisher: deliveryPublisher(it.Publisher), PublisherKind: wsspec.PublisherKind(b.Stored, it.Publisher), PublisherRole: it.Role, ActingFor: it.ActingFor,
			Payload: deliveryPayload(it.Payload),
		}})
	}
	return nil
}

// onChannelOrNil and backlogOrNil are the loop hooks of a run that may have
// no listener (a resumed sub-run): nil then, so the loop refuses a delivery
// it could not record.
// withOwnerTurn is onSteer, which the loop calls at each operator turn, with
// the run's wake ceiling reset and the pump told of the turn first: it lifts
// the wake ceiling (H-N1) for channel and child-end wakes alike. onSteer
// itself when the run has no listener.
func (l *runListener) withOwnerTurn(onSteer func(steer.Message)) func(steer.Message) {
	if l == nil {
		return onSteer
	}
	return func(m steer.Message) {
		l.ceiling.ownerTurn()
		if l.pump != nil {
			l.pump.OwnerTurn()
		}
		if onSteer != nil {
			onSteer(m)
		}
	}
}

func (l *runListener) onChannelOrNil() func(steer.Message) error {
	if l == nil {
		return nil
	}
	return l.onChannel
}

func (l *runListener) backlogOrNil() func(context.Context) []steer.Message {
	if l == nil {
		return nil
	}
	return l.backlog
}

func (l *runListener) stopIfAny() {
	if l != nil {
		l.stop()
	}
}

// deliveryPublisher is the publisher a listener's delivery names: the
// person's own id for a message the core published for them or for a
// custom component on their page (the kind, person or component, tells the
// two apart), the stored id otherwise.
func deliveryPublisher(p string) string {
	if person, ok := wsspec.PersonOf(p); ok {
		return person
	}
	if person, ok := wsspec.ComponentOf(p); ok {
		return person
	}
	return p
}

// deliveryPayload is a listener delivery's whole payload, when it is JSON
// of at most providers.MaxDeliveryPayloadBytes (RFC HL Amendment 1, G41);
// nil otherwise, and the event carries the preview alone.
func deliveryPayload(s string) json.RawMessage {
	if s == "" || len(s) > providers.MaxDeliveryPayloadBytes || !json.Valid([]byte(s)) {
		return nil
	}
	return json.RawMessage(s)
}

// previewOf is the first 200 characters of a payload, as subscribe's events
// carry.
func previewOf(s string) string {
	r := []rune(s)
	if len(r) <= 200 {
		return s
	}
	return string(r[:200]) + "…"
}

// backlog is the loop's ChannelBacklog.
func (l *runListener) backlog(ctx context.Context) []steer.Message {
	if l.pump == nil {
		return nil
	}
	return l.pump.Backlog(ctx)
}

// stop removes the run's cursors once it has ended. A run that has not
// ended (paused, to be resumed here or elsewhere) keeps them; the channel
// sweeper removes those of a run that ended without coming here.
func (l *runListener) stop() {
	l.stopOnce.Do(func() {
		l.mu.Lock()
		did := l.startedListening
		l.mu.Unlock()
		if !did || l.s.store == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		run, err := l.s.store.GetRun(ctx, l.runID)
		if err != nil || !store.IsTerminalRunStatus(run.Status) {
			return
		}
		if _, err := l.s.store.ChannelDeleteSubscriber(ctx, store.ChannelRunSubscriber(l.runID)); err != nil {
			slog.Warn("channel listen: the ended run's cursors stay for the sweeper", "run_id", l.runID, "err", err)
		}
	})
}

// listenRowsOf reads what a run's transcript says it listens to now: every
// channel_listen row not followed by an unlisten of the same channel.
func listenRowsOf(events []store.Event) []channelListenRow {
	var order []string
	active := map[string]channelListenRow{}
	for _, ev := range events {
		switch ev.Type {
		case rowChannelListen:
			var r channelListenRow
			if json.Unmarshal(ev.Payload, &r) != nil || r.Channel == "" {
				continue
			}
			if _, ok := active[r.Channel]; !ok {
				order = append(order, r.Channel)
			}
			active[r.Channel] = r
		case rowChannelUnlisten:
			var r struct {
				Channel string `json:"channel"`
			}
			if json.Unmarshal(ev.Payload, &r) == nil {
				delete(active, r.Channel)
			}
		}
	}
	out := make([]channelListenRow, 0, len(active))
	for _, name := range order {
		if r, ok := active[name]; ok {
			out = append(out, r)
			delete(active, name)
		}
	}
	return out
}
