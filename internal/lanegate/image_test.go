package lanegate

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// fakeImages is an image driver whose call the test holds open.
type fakeImages struct {
	started chan struct{}
	gate    chan struct{}
}

func newFakeImages() *fakeImages {
	return &fakeImages{started: make(chan struct{}, 32), gate: make(chan struct{})}
}

func (f *fakeImages) GenerateImage(ctx context.Context, _ providers.ImageRequest) (providers.ImageResponse, error) {
	f.started <- struct{}{}
	select {
	case <-f.gate:
		return providers.ImageResponse{}, nil
	case <-ctx.Done():
		return providers.ImageResponse{}, ctx.Err()
	}
}

func askImage(g providers.ImageGenerator) <-chan error {
	ch := make(chan error, 1)
	go func() {
		_, err := g.GenerateImage(context.Background(), providers.ImageRequest{Model: "m"})
		ch <- err
	}()
	return ch
}

func TestImageGenerator_WaitsForItsLaneAndGivesTheSlotBack(t *testing.T) {
	sched := kindLane(config.ModelKindImageGenerator, concurrency.LaneConfig{MaxConcurrent: 1})
	f := newFakeImages()
	g := WrapImageGenerator("p", f, sched, 0)
	first := askImage(g)
	<-f.started
	second := askImage(g)
	waitKind(t, sched, config.ModelKindImageGenerator, "one waiting", func(s concurrency.LaneStats) bool { return s.Queued == 1 })
	close(f.gate)
	if err := errors.Join(recv(t, "the first call", first), recv(t, "the second call", second)); err != nil {
		t.Fatal(err)
	}
}

func TestImageGenerator_WithNoLaneTheFloorBoundsIt(t *testing.T) {
	f := newFakeImages()
	g := WrapImageGenerator("p", f, nil, 0)
	var calls []<-chan error
	for range FloorCap + 2 {
		calls = append(calls, askImage(g))
	}
	for range FloorCap {
		<-f.started
	}
	select {
	case <-f.started:
		t.Errorf("more than %d calls in flight", FloorCap)
	case <-time.After(50 * time.Millisecond):
	}
	close(f.gate)
	for _, c := range calls {
		if err := recv(t, "a call", c); err != nil {
			t.Error(err)
		}
	}
}

// TestImageGenerator_TheWaitIsNotTheCallsTime — a call queued for longer than
// the timeout still gets its whole time once it has a slot.
func TestImageGenerator_TheWaitIsNotTheCallsTime(t *testing.T) {
	sched := kindLane(config.ModelKindImageGenerator, concurrency.LaneConfig{MaxConcurrent: 1})
	slow := newFakeImages()
	first := askImage(WrapImageGenerator("p", slow, sched, 0))
	<-slow.started
	quick := newFakeImages()
	close(quick.gate)
	queued := askImage(WrapImageGenerator("p", quick, sched, 40*time.Millisecond))
	waitKind(t, sched, config.ModelKindImageGenerator, "one waiting", func(s concurrency.LaneStats) bool { return s.Queued == 1 })
	time.Sleep(80 * time.Millisecond)
	close(slow.gate)
	if err := errors.Join(recv(t, "the first call", first), recv(t, "the queued call", queued)); err != nil {
		t.Fatalf("the queue wait was counted: %v", err)
	}
	stuck := askImage(WrapImageGenerator("p", newFakeImages(), sched, 40*time.Millisecond))
	if err := recv(t, "the call with no answer", stuck); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the timeout", err)
	}
}

// fakeSounds is fakeImages for sounds.
type fakeSounds struct{ *fakeImages }

func (f fakeSounds) GenerateAudio(ctx context.Context, _ providers.GenerateAudioRequest) (providers.GenerateAudioResponse, error) {
	_, err := f.GenerateImage(ctx, providers.ImageRequest{})
	return providers.GenerateAudioResponse{}, err
}

func TestAudioGenerator_TakesItsOwnLaneAndHasADeadline(t *testing.T) {
	sched := kindLane(config.ModelKindAudioGenerator, concurrency.LaneConfig{MaxConcurrent: 1})
	f := newFakeImages()
	g := WrapAudioGenerator("p", fakeSounds{f}, sched, 200*time.Millisecond)
	ask := func() <-chan error {
		ch := make(chan error, 1)
		go func() {
			_, err := g.GenerateAudio(context.Background(), providers.GenerateAudioRequest{Model: "m"})
			ch <- err
		}()
		return ch
	}
	first := ask()
	<-f.started
	second := ask()
	waitKind(t, sched, config.ModelKindAudioGenerator, "one waiting", func(s concurrency.LaneStats) bool { return s.Queued == 1 })
	// The first ends at its deadline and gives the slot back.
	if err := recv(t, "the first call", first); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the first call: %v", err)
	}
	<-f.started
	close(f.gate)
	if err := recv(t, "the second call", second); err != nil {
		t.Errorf("the second call: %v", err)
	}
}
