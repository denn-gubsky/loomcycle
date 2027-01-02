package coord

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// memBackplane is an in-process Backplane for unit-testing the coordinator
// round-trip without a Postgres fixture. Publish fans a copy to every current
// subscriber of the topic (non-blocking; the 64-deep buffers never fill in a
// test).
type memBackplane struct {
	mu   sync.Mutex
	subs map[string][]chan Event
}

func newMemBackplane() *memBackplane { return &memBackplane{subs: map[string][]chan Event{}} }

func (b *memBackplane) Publish(_ context.Context, topic string, payload []byte) error {
	b.mu.Lock()
	chans := append([]chan Event(nil), b.subs[topic]...)
	b.mu.Unlock()
	for _, ch := range chans {
		select {
		case ch <- Event{Topic: topic, Payload: payload}:
		default:
		}
	}
	return nil
}

func (b *memBackplane) Subscribe(_ context.Context, topic string) (<-chan Event, error) {
	ch := make(chan Event, 64)
	b.mu.Lock()
	b.subs[topic] = append(b.subs[topic], ch)
	b.mu.Unlock()
	return ch, nil
}

func (b *memBackplane) Close() error { return nil }

type stubSteerRunStore struct{ runs map[string]store.Run } // keyed by run_id

func (s *stubSteerRunStore) GetRun(_ context.Context, runID string) (store.Run, error) {
	r, ok := s.runs[runID]
	if !ok {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: runID}
	}
	return r, nil
}

type stubLiveness struct {
	alive bool
	err   error
}

func (s stubLiveness) IsReplicaAlive(context.Context, string, time.Duration) (bool, error) {
	return s.alive, s.err
}

func newSteerCoord(t *testing.T, bp Backplane, replicaID string, runs map[string]store.Run, alive bool) *SteerCoordinator {
	t.Helper()
	c, err := NewSteerCoordinator(SteerCoordinatorConfig{
		Backplane:    bp,
		ReplicaID:    replicaID,
		Store:        &stubSteerRunStore{runs: runs},
		ReplicaStore: stubLiveness{alive: alive},
		AckTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSteerCoordinator: %v", err)
	}
	return c
}

func TestSteerCoordinator_NotFound_ReturnsMiss(t *testing.T) {
	c := newSteerCoord(t, newMemBackplane(), "replica-A", map[string]store.Run{}, true)
	delivered, found, err := c.PushRemote(context.Background(), "ghost", steer.Message{Text: "x"})
	if err != nil || delivered || found {
		t.Errorf("PushRemote(unknown) = (%v,%v,%v), want (false,false,nil)", delivered, found, err)
	}
}

func TestSteerCoordinator_SelfOwned_ReturnsMiss(t *testing.T) {
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunRunning, ReplicaID: "replica-A"}}
	c := newSteerCoord(t, newMemBackplane(), "replica-A", runs, true)
	delivered, found, _ := c.PushRemote(context.Background(), "run-1", steer.Message{Text: "x"})
	if delivered || found {
		t.Errorf("self-owned run = (%v,%v), want (false,false) — local registry missed ⇒ run ended", delivered, found)
	}
}

func TestSteerCoordinator_Terminal_ReturnsMiss(t *testing.T) {
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunCompleted, ReplicaID: "replica-B"}}
	c := newSteerCoord(t, newMemBackplane(), "replica-A", runs, true)
	delivered, found, _ := c.PushRemote(context.Background(), "run-1", steer.Message{Text: "x"})
	if delivered || found {
		t.Errorf("terminal run = (%v,%v), want (false,false)", delivered, found)
	}
}

func TestSteerCoordinator_DeadOwner_ReturnsMiss(t *testing.T) {
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunRunning, ReplicaID: "replica-B"}}
	c := newSteerCoord(t, newMemBackplane(), "replica-A", runs, false /* dead */)
	delivered, found, _ := c.PushRemote(context.Background(), "run-1", steer.Message{Text: "x"})
	if delivered || found {
		t.Errorf("dead-owner run = (%v,%v), want (false,false)", delivered, found)
	}
}

// The full cross-replica round-trip: originator (A) PushRemote → owner (B)
// RunSteerSubscriber delivers to B's local registry + acks → A's ack subscriber
// routes the ack back → PushRemote returns delivered.
func TestSteerCoordinator_DeliversToRemoteOwner(t *testing.T) {
	bp := newMemBackplane()
	const owner = "replica-B"
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunRunning, ReplicaID: owner}}

	a := newSteerCoord(t, bp, "replica-A", runs, true) // originator
	b := newSteerCoord(t, bp, owner, runs, true)       // owner

	ownerReg := steer.NewRegistry(4)
	q, dereg := ownerReg.Register(steer.Entry{RunID: "run-1"})
	defer dereg()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.RunSteerSubscriber(ctx, ownerReg) // owner side
	go a.RunSteerAckSubscriber(ctx)        // originator side
	time.Sleep(30 * time.Millisecond)      // let both Subscribe calls register

	delivered, found, err := a.PushRemote(context.Background(), "run-1", steer.Message{Text: "focus"})
	if err != nil {
		t.Fatalf("PushRemote: %v", err)
	}
	if !found || !delivered {
		t.Fatalf("PushRemote = (delivered=%v, found=%v), want (true,true)", delivered, found)
	}
	select {
	case m := <-q:
		if m.Text != "focus" {
			t.Errorf("owner queue got %q, want focus", m.Text)
		}
	case <-time.After(time.Second):
		t.Fatal("owner registry never received the steered message")
	}
}

func TestSteerCoordinator_ValidatesConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  SteerCoordinatorConfig
		want string
	}{
		{"nil backplane", SteerCoordinatorConfig{}, "backplane"},
		{"nil store", SteerCoordinatorConfig{Backplane: newMemBackplane()}, "store"},
		{"nil replica store", SteerCoordinatorConfig{Backplane: newMemBackplane(), Store: &stubSteerRunStore{}}, "replica store"},
	}
	for _, tc := range cases {
		if _, err := NewSteerCoordinator(tc.cfg); err == nil {
			t.Errorf("%s: want error mentioning %q, got nil", tc.name, tc.want)
		}
	}
}

// A control message crosses replicas as the control it is. The payload used
// to carry only Text, so a compaction pushed to a run owned elsewhere reached
// its loop as an ordinary operator turn — the summary appended as a user
// message instead of replacing the history.
func TestSteerCoordinator_CarriesTheMessageKind(t *testing.T) {
	bp := newMemBackplane()
	const owner = "replica-B"
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunRunning, ReplicaID: owner}}
	a := newSteerCoord(t, bp, "replica-A", runs, true)
	b := newSteerCoord(t, bp, owner, runs, true)
	ownerReg := steer.NewRegistry(4)
	q, dereg := ownerReg.Register(steer.Entry{RunID: "run-1"})
	defer dereg()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.RunSteerSubscriber(ctx, ownerReg)
	go a.RunSteerAckSubscriber(ctx)
	time.Sleep(30 * time.Millisecond)

	sent := steer.Message{Kind: steer.KindCompact, Text: "summary", KeepN: 3, KeepFirst: true, Round: 2, Source: "api", SentBy: "alice", SentByTenant: "acme"}
	if delivered, found, err := a.PushRemote(context.Background(), "run-1", sent); err != nil || !found || !delivered {
		t.Fatalf("PushRemote = (%v, %v, %v)", delivered, found, err)
	}
	select {
	case m := <-q:
		if m.Kind != sent.Kind || m.Text != sent.Text || m.KeepN != sent.KeepN || m.KeepFirst != sent.KeepFirst || m.Round != sent.Round || m.Source != sent.Source ||
			m.SentBy != sent.SentBy || m.SentByTenant != sent.SentByTenant {
			t.Errorf("owner got %+v, want %+v", m, sent)
		}
	case <-time.After(time.Second):
		t.Fatal("owner registry never received the message")
	}
}

// A turn given as blocks crosses replicas with its blocks (RFC HE): without
// them an untrusted-block steered into a run owned elsewhere would reach its
// loop as the fenced text alone, read as the person's words.
func TestSteerCoordinator_CarriesTheContentBlocks(t *testing.T) {
	bp := newMemBackplane()
	const owner = "replica-B"
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunRunning, ReplicaID: owner}}
	a := newSteerCoord(t, bp, "replica-A", runs, true)
	b := newSteerCoord(t, bp, owner, runs, true)
	ownerReg := steer.NewRegistry(4)
	q, dereg := ownerReg.Register(steer.Entry{RunID: "run-1"})
	defer dereg()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.RunSteerSubscriber(ctx, ownerReg)
	go a.RunSteerAckSubscriber(ctx)
	time.Sleep(30 * time.Millisecond)

	blocks := []steer.Block{{Type: "trusted-text", Text: "check this"}, {Type: "untrusted-block", Kind: "attached_file", Text: "{}"}}
	if delivered, found, err := a.PushRemote(context.Background(), "run-1", steer.Message{Text: "fenced", Content: blocks}); err != nil || !found || !delivered {
		t.Fatalf("PushRemote = (%v, %v, %v)", delivered, found, err)
	}
	select {
	case m := <-q:
		if len(m.Content) != 2 || m.Content[0] != blocks[0] || m.Content[1] != blocks[1] || m.Text != "fenced" {
			t.Errorf("owner got %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("owner registry never received the message")
	}
}

// The suggestion flags of an operator turn cross replicas (RFC IS): without
// them a taken suggestion steered into a run owned elsewhere counts as unused,
// and a turn that asked for no suggestion gets one.
func TestSteerCoordinator_CarriesTheSuggestionFlags(t *testing.T) {
	bp := newMemBackplane()
	const owner = "replica-B"
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunRunning, ReplicaID: owner}}
	a := newSteerCoord(t, bp, "replica-A", runs, true)
	b := newSteerCoord(t, bp, owner, runs, true)
	ownerReg := steer.NewRegistry(4)
	q, dereg := ownerReg.Register(steer.Entry{RunID: "run-1"})
	defer dereg()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.RunSteerSubscriber(ctx, ownerReg)
	go a.RunSteerAckSubscriber(ctx)
	time.Sleep(30 * time.Millisecond)

	if delivered, found, err := a.PushRemote(context.Background(), "run-1", steer.Message{Text: "go on", SuggestionUsed: true, SkipSuggestion: true}); err != nil || !found || !delivered {
		t.Fatalf("PushRemote = (%v, %v, %v)", delivered, found, err)
	}
	select {
	case m := <-q:
		if !m.SuggestionUsed || !m.SkipSuggestion || m.Text != "go on" {
			t.Errorf("owner got %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("owner registry never received the message")
	}
}

// A run that is finishing on its owner has closed its queue. The owner says so
// in its ack, and the sender answers not-in-flight at once — what it answers
// for a run that has ended — instead of waiting out the ack timeout and
// reporting the message reached but not delivered.
func TestSteerCoordinator_AClosedQueueOnTheOwnerReadsAsNotFound(t *testing.T) {
	bp := newMemBackplane()
	const owner = "replica-B"
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunRunning, ReplicaID: owner}}
	a := newSteerCoord(t, bp, "replica-A", runs, true)
	b := newSteerCoord(t, bp, owner, runs, true)

	ownerReg := steer.NewRegistry(4)
	q, dereg := ownerReg.Register(steer.Entry{RunID: "run-1"})
	defer dereg()
	if !ownerReg.CloseIfEmpty("run-1") {
		t.Fatal("CloseIfEmpty = false on an empty queue")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.RunSteerSubscriber(ctx, ownerReg)
	go a.RunSteerAckSubscriber(ctx)
	time.Sleep(30 * time.Millisecond) // let both Subscribe calls register

	start := time.Now()
	delivered, found, err := a.PushRemote(context.Background(), "run-1", steer.Message{Text: "late"})
	if err != nil || delivered || found {
		t.Errorf("PushRemote to a closed queue = (delivered=%v, found=%v, %v), want (false, false, nil)", delivered, found, err)
	}
	if waited := time.Since(start); waited >= time.Second {
		t.Errorf("PushRemote took %v — it waited for an ack the owner never sent", waited)
	}
	if len(q) != 0 {
		t.Errorf("the closed queue holds %d message(s), want none", len(q))
	}
}

// A channel delivery is never routed to another replica (RFC HL P1, B3): its
// Settle stays behind, so the owner could not say whether the run took it.
// PushRemote refuses it before anything is published, and an owner that
// receives one anyway drops it rather than hand it to the run.
func TestSteerCoordinator_AChannelDeliveryIsNotRouted(t *testing.T) {
	bp := newMemBackplane()
	const owner = "replica-B"
	runs := map[string]store.Run{"run-1": {ID: "run-1", Status: store.RunRunning, ReplicaID: owner}}
	a := newSteerCoord(t, bp, "replica-A", runs, true)
	b := newSteerCoord(t, bp, owner, runs, true)
	ownerReg := steer.NewRegistry(4)
	q, dereg := ownerReg.Register(steer.Entry{RunID: "run-1"})
	defer dereg()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.RunSteerSubscriber(ctx, ownerReg)
	go a.RunSteerAckSubscriber(ctx)
	time.Sleep(30 * time.Millisecond)

	settled := false
	m := steer.Message{Kind: steer.KindChannel, Channel: &steer.ChannelBatch{Channel: "news"},
		Settle: func(bool) { settled = true }}
	delivered, found, err := a.PushRemote(context.Background(), "run-1", m)
	if !errors.Is(err, ErrChannelDeliveryNotRouted) || delivered || found {
		t.Fatalf("PushRemote = (%v, %v, %v), want a refusal", delivered, found, err)
	}
	if settled {
		t.Error("a refused delivery was settled; the deliverer keeps it")
	}

	forged, _ := json.Marshal(steerEventPayload{RunID: "run-1", Kind: steer.KindChannel, Text: "x", FromReplica: "replica-A"})
	if err := bp.Publish(ctx, topicSteer, forged); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-q:
		t.Fatalf("the owner's run received %+v from the backplane", got)
	case <-time.After(200 * time.Millisecond):
	}
}
