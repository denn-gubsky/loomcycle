package pause

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// pauseBackplaneEvent is the wire payload published on `loomcycle.pause` when
// a replica pauses or resumes the cluster. A receiver reads the row whichever
// it says; Op stays for replicas on a version that acts on it.
type pauseBackplaneEvent struct {
	Op string `json:"op"` // "pause" | "resume"
}

const (
	// defaultPollInterval bounds how long a lost backplane message goes
	// unnoticed. Runs do not call State(): a parked one waits for the resume
	// channel and a running one for the pause channel, so without this poll a
	// replica with no other traffic would never repair either.
	defaultPollInterval = 3 * time.Second
	rowReadTimeout      = 2 * time.Second
	rowWriteTimeout     = 5 * time.Second
)

// errChangedElsewhere: the row was changed by another replica since this one
// last read it, so this replica's write did not happen.
var errChangedElsewhere = errors.New("another replica changed the pause state at the same time")

// clusterRow is the cluster's pause-state row; coord.RuntimeStateStore.
type clusterRow interface {
	// Get reads the state and the version of the row holding it.
	Get(ctx context.Context) (state string, changedAt time.Time, err error)
	// Swap writes the state if the row is still version seen.
	Swap(ctx context.Context, seen time.Time, state string, pausedRuns int) (changedAt time.Time, swapped bool, err error)
}

// SetRuntimeStateStore installs the cluster-wide pause-state row and how long
// State() serves without asking it again. Called once from main.go inside the
// cluster-mode init block, before SubscribeBackplane. Single-replica
// deployments never call it: nothing is read, written or published.
func (m *Manager) SetRuntimeStateStore(row clusterRow, cacheTTL time.Duration) {
	if cacheTTL <= 0 {
		cacheTTL = time.Second
	}
	m.cacheTTL.Store(int64(cacheTTL))
	m.row.Store(&row)
}

// SetBackplane installs the cluster-mode signal bus. When set, Pause/Resume
// publish on `loomcycle.pause` so the other replicas read the row at once.
// Called once from main.go.
func (m *Manager) SetBackplane(bp coord.Backplane) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bp = bp
}

// SubscribeBackplane starts what keeps this replica on the cluster's state: a
// goroutine that reads the row on every message on `loomcycle.pause`, and one
// that reads it every few seconds, for the messages that never arrive (the
// backplane drops them while its LISTEN connection is down). Both exit with
// ctx.
func (m *Manager) SubscribeBackplane(ctx context.Context, bp coord.Backplane) error {
	ch, err := bp.Subscribe(ctx, "loomcycle.pause")
	if err != nil {
		return fmt.Errorf("pause: subscribe to loomcycle.pause: %w", err)
	}
	safego.Go(ctx, "pause.backplane_listener", func() {
		for evt := range ch {
			// One bad event must not end the listener, or the process.
			safego.Run(ctx, "pause.backplane_event", func() { m.onBackplaneEvent(evt) })
		}
	})
	if m.row.Load() != nil {
		safego.Go(ctx, "pause.poll_row_loop", func() { m.pollRow(ctx) })
	}
	return nil
}

func (m *Manager) onBackplaneEvent(evt coord.Event) {
	if evt.Resync {
		m.refreshLogged()
		return
	}
	var p pauseBackplaneEvent
	if err := json.Unmarshal(evt.Payload, &p); err != nil {
		slog.Warn("pause: malformed backplane event", "err", err)
		return
	}
	if p.Op != "pause" && p.Op != "resume" {
		slog.Warn("pause: unknown backplane op", "op", p.Op)
		return
	}
	m.refreshLogged()
}

func (m *Manager) pollRow(ctx context.Context) {
	tick := time.NewTicker(m.pollEvery)
	defer tick.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		safego.Run(ctx, "pause.poll_row", func() {
			err := m.refresh(false)
			// Once per outage, not every few seconds of it.
			if err != nil && !failing {
				slog.Warn("pause: could not read the cluster's pause state; retrying", "every", m.pollEvery.String(), "err", err)
			}
			failing = err != nil
		})
	}
}

// refresh reads the cluster's row and applies it here. Unless force is set, a
// row asked for within the cache TTL is not asked for again. A no-op without a
// cluster.
func (m *Manager) refresh(force bool) error {
	row := m.row.Load()
	if row == nil || (!force && m.checkedRecently()) {
		return nil
	}
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	if !force && m.checkedRecently() {
		return nil // another caller asked while this one waited
	}
	writes := m.writeCount()
	ctx, cancel := context.WithTimeout(context.Background(), rowReadTimeout)
	defer cancel()
	state, changedAt, err := (*row).Get(ctx)
	// Marked on a failure too, so callers do not queue up behind a dead store
	// each waiting out the timeout in turn.
	m.checkedAt.Store(time.Now().UnixNano())
	if err != nil {
		return err
	}
	m.applyRow(writes, parseRuntimeState(state), changedAt)
	return nil
}

func (m *Manager) checkedRecently() bool {
	at := m.checkedAt.Load()
	return at != 0 && time.Since(time.Unix(0, at)) < time.Duration(m.cacheTTL.Load())
}

func (m *Manager) refreshLogged() {
	if err := m.refresh(true); err != nil {
		slog.Warn("pause: could not read the cluster's pause state", "err", err)
	}
}

func (m *Manager) writeCount() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

// applyRow applies a row read when this replica had made writes writes. A read
// that overlapped one of them may hold the row from before it, and is dropped;
// so is the version already applied.
func (m *Manager) applyRow(writes uint64, state RuntimeState, changedAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shutdown.Load() || m.changing || writes != m.writes || changedAt.Equal(m.rowAt) {
		return
	}
	m.rowAt = changedAt
	if from := loadState(&m.state); from != state {
		m.transitionLocked(state)
		slog.Info("pause: applied the cluster's pause state", "from", from.String(), "to", state.String())
	}
}

// change moves the runtime to target: the cluster's row first (when there is
// one), then apply on this replica. may is asked, under mu, whether the change
// is allowed; apply runs under mu once the row is written. When may refuses,
// or the row cannot be written, nothing has changed here. A write that timed
// out may still have landed; the next read of the row finds out.
func (m *Manager) change(target RuntimeState, pausedRuns int, may func() error, apply func()) error {
	seen, err := m.startChange(target, may)
	if err != nil {
		return err
	}
	defer m.endChange()
	var at time.Time
	if row := m.row.Load(); row != nil {
		// Not the caller's ctx: a client that hangs up mid-write would leave
		// the row written and this replica unaware of it.
		ctx, cancel := context.WithTimeout(context.Background(), rowWriteTimeout)
		defer cancel()
		var swapped bool
		at, swapped, err = (*row).Swap(ctx, seen, target.String(), pausedRuns)
		if err != nil {
			return fmt.Errorf("write the cluster's pause state: %w", err)
		}
		if !swapped {
			return errChangedElsewhere
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rowAt = at
	apply()
	return nil
}

func (m *Manager) startChange(target RuntimeState, may func() error) (seen time.Time, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := may(); err != nil {
		return time.Time{}, err
	}
	if m.changing {
		// Another call here is mid-change to or from the same pause.
		if target == StateRunning {
			return time.Time{}, ErrNotPaused
		}
		return time.Time{}, ErrAlreadyPausing
	}
	m.changing = true
	return m.rowAt, nil
}

func (m *Manager) endChange() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.changing = false
	m.writes++
}

// transitionLocked is the only thing that changes the state and its two
// channels, so they always agree: pauseCh is closed exactly while the runtime
// is not running, and resumeCh is closed once, by the change back. Moving to
// the state it is in does nothing. Caller holds mu.
func (m *Manager) transitionLocked(target RuntimeState) {
	from := loadState(&m.state)
	if from == target {
		return
	}
	m.state.Store(int32(target))
	switch {
	case target == StateRunning:
		// A fresh signal for the next pause; whoever holds the closed one
		// falls through on its next check.
		m.pauseCh = make(chan struct{})
		close(m.resumeCh)
		m.resumeCh = make(chan struct{})
		m.recordDone = recordRunPauses(m.recordDone, m.recorder, m.recorded, m.pausedAt, time.Now())
		m.pausedAt, m.recorded = time.Time{}, nil
	case from == StateRunning:
		m.pausedAt = time.Now()
		close(m.pauseCh)
		m.recorded = m.liveRunIDs()
		m.recordDone = recordRunPauses(m.recordDone, m.recorder, m.recorded, m.pausedAt, time.Time{})
	}
}

// announce tells the other replicas to read the row. One that misses it reads
// the row on its own within defaultPollInterval.
func (m *Manager) announce(op string) {
	m.mu.Lock()
	bp := m.bp
	m.mu.Unlock()
	if bp == nil {
		return
	}
	payload, _ := json.Marshal(pauseBackplaneEvent{Op: op})
	if err := bp.Publish(context.Background(), "loomcycle.pause", payload); err != nil {
		slog.Warn("pause: backplane publish failed", "op", op, "err", err)
	}
}

// parseRuntimeState converts the wire string form (stored in the
// runtime_state.state column) back to a RuntimeState. Defaults to
// StateRunning on unknown input — the safest fallback for an
// out-of-band schema drift.
func parseRuntimeState(s string) RuntimeState {
	switch s {
	case "running":
		return StateRunning
	case "pausing":
		return StatePausing
	case "paused":
		return StatePaused
	default:
		return StateRunning
	}
}
