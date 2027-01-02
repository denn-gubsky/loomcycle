package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// SteerCoordinator implements steer.ClusterSteerer via the v0.12.0 Backplane —
// the cross-replica twin of CancelCoordinator, for operator mid-run steering
// (POST /v1/runs/{run_id}/input). One instance per replica, wired in main.go's
// cluster block. When the local steer registry misses (the run isn't on this
// replica), the registry delegates to PushRemote which:
//
//  1. Looks up the run row by run_id for its owning replica_id.
//  2. Short-circuits: unknown run / terminal run / unstamped / self-owned /
//     dead owner all return "not reachably-live" (the handler serves 404).
//  3. Publishes a `loomcycle.steer` event {run_id, text, source, from_replica}.
//  4. Waits on a per-run ack channel for up to AckTimeout. On ack: returns the
//     owner's delivered bool. On timeout: returns found=true, delivered=false
//     (the operator sees "not delivered" and can retry).
//
// Two long-lived subscriber goroutines carry the wire side: RunSteerSubscriber
// (owning side: dispatches incoming steers to the LOCAL registry and acks) and
// RunSteerAckSubscriber (originator side: routes acks to in-flight PushRemote
// waiters). Keyed by run_id (steering targets one run), unlike cancel's
// agent_id.
type SteerCoordinator struct {
	bp         Backplane
	replicaID  string
	store      steerRunStore
	replicas   ReplicaLiveness
	ackTimeout time.Duration

	mu sync.Mutex
	// ackSubs fans one ack out to every concurrent PushRemote waiter for the
	// same run_id (same per-caller-channel pattern as CancelCoordinator).
	ackSubs map[string][]chan steerAckPayload
}

// SteerCoordinatorConfig is the constructor input.
type SteerCoordinatorConfig struct {
	Backplane    Backplane
	ReplicaID    string
	Store        steerRunStore
	ReplicaStore ReplicaLiveness
	// AckTimeout caps how long PushRemote waits for the owning replica's ack.
	// Default 5s if zero.
	AckTimeout time.Duration
}

// steerRunStore is the narrow store surface PushRemote needs. *storepostgres.Store
// satisfies it implicitly. Run lookup is by run_id (steering's key).
type steerRunStore interface {
	GetRun(ctx context.Context, runID string) (store.Run, error)
}

// ReplicaLiveness is the owner-liveness probe PushRemote needs. *ReplicaStore
// satisfies it; declared as an interface so the unit test can stub it without
// a Postgres fixture.
type ReplicaLiveness interface {
	IsReplicaAlive(ctx context.Context, replicaID string, threshold time.Duration) (bool, error)
}

const (
	topicSteer    = "loomcycle.steer"
	topicSteerAck = "loomcycle.steer.ack"
)

func NewSteerCoordinator(cfg SteerCoordinatorConfig) (*SteerCoordinator, error) {
	if cfg.Backplane == nil {
		return nil, errors.New("coord: backplane is required")
	}
	if cfg.Store == nil {
		return nil, errors.New("coord: store is required")
	}
	if cfg.ReplicaStore == nil {
		return nil, errors.New("coord: replica store is required")
	}
	if err := ValidateReplicaID(cfg.ReplicaID); err != nil {
		return nil, err
	}
	timeout := cfg.AckTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &SteerCoordinator{
		bp:         cfg.Backplane,
		replicaID:  cfg.ReplicaID,
		store:      cfg.Store,
		replicas:   cfg.ReplicaStore,
		ackTimeout: timeout,
		ackSubs:    make(map[string][]chan steerAckPayload),
	}, nil
}

// ErrChannelDeliveryNotRouted is PushRemote's refusal of a channel delivery:
// one is offered only to a run on the replica that reads the channel for it.
var ErrChannelDeliveryNotRouted = errors.New("coord: a channel delivery is not routed to another replica")

type steerEventPayload struct {
	RunID       string `json:"run_id"`
	Text        string `json:"text"`
	Source      string `json:"source,omitempty"`
	FromReplica string `json:"from_replica"`
	// The control fields of steer.Message. Without them a control pushed to a
	// run owned elsewhere arrives as a plain operator turn.
	Kind      string `json:"kind,omitempty"`
	KeepN     int    `json:"keep_n,omitempty"`
	KeepFirst bool   `json:"keep_first,omitempty"`
	Round     int    `json:"round,omitempty"`
	// Who sent it. An owner that predates the fields records no author.
	SentBy       string `json:"sent_by,omitempty"`
	SentByTenant string `json:"sent_by_tenant,omitempty"`
	// Content is a turn given as content blocks; without it an untrusted
	// block steered into a run owned elsewhere would arrive as trusted text.
	Content []steer.Block `json:"content,omitempty"`
	// The suggestion flags of an operator turn (RFC IS); without them a turn
	// steered into a run owned elsewhere would count its taken suggestion as
	// unused.
	SuggestionUsed bool `json:"suggestion_used,omitempty"`
	SkipSuggestion bool `json:"skip_suggestion,omitempty"`
}

type steerAckPayload struct {
	RunID     string `json:"run_id"`
	ByReplica string `json:"by_replica"`
	Delivered bool   `json:"delivered"`
	// Closed: the owner has the run, but it is finishing and has closed its
	// queue, so the sender answers as it would for a run that has ended. An
	// owner that predates the field never sets it, and its acks read as before.
	Closed bool `json:"closed,omitempty"`
}

// PushRemote satisfies steer.ClusterSteerer. found=false ⇒ the handler serves
// a 404 (no reachably-live run). found=true ⇒ the run was reached; delivered
// reports whether the owner's per-run buffer accepted it.
func (c *SteerCoordinator) PushRemote(ctx context.Context, runID string, m steer.Message) (bool, bool, error) {
	if m.IsChannel() {
		// Its Settle stays behind on this replica, so the owner could never
		// say whether the run took it (RFC HL P1, B3).
		return false, false, ErrChannelDeliveryNotRouted
	}
	run, err := c.store.GetRun(ctx, runID)
	if err != nil {
		var notFound *store.ErrNotFound
		if errors.As(err, &notFound) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("get run: %w", err)
	}
	// Only a running run is steerable. Terminal / unstamped / self-owned all
	// mean "not reachably-live here" → 404 (the local registry already missed,
	// so a self-owned row means the run ended).
	if run.Status != store.RunRunning && run.Status != store.RunStatus("") {
		return false, false, nil
	}
	if run.ReplicaID == "" || run.ReplicaID == c.replicaID {
		return false, false, nil
	}
	if alive, err := c.replicas.IsReplicaAlive(ctx, run.ReplicaID, StaleReplicaThreshold); err != nil {
		// Probe failure: proceed with the broadcast — a real steer may still
		// land if the owner responds.
		slog.Warn("coord: steer IsReplicaAlive probe failed (proceeding)", "replica", run.ReplicaID, "err", err)
	} else if !alive {
		return false, false, nil
	}

	// Live remote owner: broadcast + wait for ack. Each PushRemote gets its own
	// buffered channel; RunSteerAckSubscriber fans out to every waiter.
	ackCh := make(chan steerAckPayload, 1)
	c.mu.Lock()
	c.ackSubs[runID] = append(c.ackSubs[runID], ackCh)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		slice := c.ackSubs[runID]
		for i, ch := range slice {
			if ch == ackCh {
				slice = append(slice[:i], slice[i+1:]...)
				break
			}
		}
		if len(slice) == 0 {
			delete(c.ackSubs, runID)
		} else {
			c.ackSubs[runID] = slice
		}
		c.mu.Unlock()
	}()

	payload, _ := json.Marshal(steerEventPayload{
		RunID:          runID,
		Text:           m.Text,
		Source:         m.Source,
		FromReplica:    c.replicaID,
		Kind:           m.Kind,
		KeepN:          m.KeepN,
		KeepFirst:      m.KeepFirst,
		Round:          m.Round,
		SentBy:         m.SentBy,
		SentByTenant:   m.SentByTenant,
		Content:        m.Content,
		SuggestionUsed: m.SuggestionUsed,
		SkipSuggestion: m.SkipSuggestion,
	})
	if err := c.bp.Publish(ctx, topicSteer, payload); err != nil {
		return false, false, fmt.Errorf("publish steer: %w", err)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), c.ackTimeout)
	defer waitCancel()
	select {
	case ack := <-ackCh:
		if ack.Closed {
			return false, false, nil
		}
		return ack.Delivered, true, nil
	case <-waitCtx.Done():
		// Owner didn't ack in time. The run row says running on a live remote
		// replica, so report reached-but-not-delivered (operator can retry)
		// rather than a hard error or a misleading 404.
		return false, true, nil
	}
}

// RunSteerSubscriber is the owning-side listener. Started once per replica.
// Reads `loomcycle.steer`, dispatches to the LOCAL registry, and acks when the
// run is owned here.
//
// CRITICAL: uses PushLocal (never the cluster-delegating Push) so a local miss
// doesn't re-broadcast the event we just received (the CancelLocal lesson —
// avoids a broadcast storm). On local miss we skip silently; the owning
// replica's own subscriber handles it.
func (c *SteerCoordinator) RunSteerSubscriber(ctx context.Context, reg *steer.Registry) {
	ch, err := c.bp.Subscribe(ctx, topicSteer)
	if err != nil {
		slog.Error("coord: RunSteerSubscriber subscribe failed", "err", err)
		return
	}
	for evt := range ch {
		if evt.Resync {
			continue // a request that was lost ends at its sender's ack timeout
		}
		var p steerEventPayload
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			slog.Warn("coord: malformed steer event", "err", err)
			continue
		}
		if p.Kind == steer.KindChannel {
			// No replica sends one (PushRemote refuses it), and one that
			// arrived would have no Settle to answer: never a run's input.
			slog.Warn("coord: dropped a channel delivery from the backplane", "run_id", p.RunID, "from_replica", p.FromReplica)
			continue
		}
		delivered, found, closed := reg.PushLocal(p.RunID, steer.Message{
			Text: p.Text, Source: p.Source, Kind: p.Kind, KeepN: p.KeepN, KeepFirst: p.KeepFirst, Round: p.Round, Content: p.Content,
			SuggestionUsed: p.SuggestionUsed, SkipSuggestion: p.SkipSuggestion, SentBy: p.SentBy, SentByTenant: p.SentByTenant,
			// The owner's clock: the loop compares it with when its park began.
			EnqueuedAt: time.Now(),
		})
		if !found {
			continue // not our run; the owner's subscriber will ack
		}
		ack, _ := json.Marshal(steerAckPayload{RunID: p.RunID, ByReplica: c.replicaID, Delivered: delivered, Closed: closed})
		if err := c.bp.Publish(ctx, topicSteerAck, ack); err != nil {
			slog.Warn("coord: publish steer ack failed", "run_id", p.RunID, "err", err)
		}
	}
}

// RunSteerAckSubscriber is the originator-side ack fan-in. Started once per
// replica. Routes each ack to the matching in-flight PushRemote waiter(s).
func (c *SteerCoordinator) RunSteerAckSubscriber(ctx context.Context) {
	ch, err := c.bp.Subscribe(ctx, topicSteerAck)
	if err != nil {
		slog.Error("coord: RunSteerAckSubscriber subscribe failed", "err", err)
		return
	}
	for evt := range ch {
		if evt.Resync {
			continue // a waiter whose ack was lost ends at its timeout
		}
		var ack steerAckPayload
		if err := json.Unmarshal(evt.Payload, &ack); err != nil {
			slog.Warn("coord: malformed steer ack", "err", err)
			continue
		}
		c.mu.Lock()
		waiters := c.ackSubs[ack.RunID]
		snapshot := make([]chan steerAckPayload, len(waiters))
		copy(snapshot, waiters)
		c.mu.Unlock()
		for _, w := range snapshot {
			select {
			case w <- ack:
			default:
			}
		}
	}
}

// Compile-time check that we satisfy the steer package's interface.
var _ steer.ClusterSteerer = (*SteerCoordinator)(nil)
