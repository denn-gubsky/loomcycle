package fluideffects

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// pair is a backplane of two replicas: what one publishes the other gets.
type pair struct {
	in    chan coord.Event
	other *pair
}

func newPair() (*pair, *pair) {
	a, b := &pair{in: make(chan coord.Event, 8)}, &pair{in: make(chan coord.Event, 8)}
	a.other, b.other = b, a
	return a, b
}

func (p *pair) Publish(_ context.Context, topic string, payload []byte) error {
	p.other.in <- coord.Event{Topic: topic, Payload: payload}
	return nil
}
func (p *pair) Subscribe(context.Context, string) (<-chan coord.Event, error) { return p.in, nil }
func (p *pair) Close() error                                                  { return nil }

func anyone(context.Context, fluid.Tree, Play) bool { return true }

func got(t *testing.T, p *Page) Play {
	t.Helper()
	select {
	case play := <-p.Plays:
		return play
	case <-time.After(5 * time.Second):
		t.Fatal("the page got nothing")
		return Play{}
	}
}

func TestHub_SendReachesTheSurfacesPagesOnly(t *testing.T) {
	h := NewHub()
	one, closeOne := h.Open("x", anyone)
	_, closeNo := h.Open("x", func(context.Context, fluid.Tree, Play) bool { return false })
	other, closeOther := h.Open("y", anyone)
	defer closeNo()
	defer closeOther()
	play := Play{Exposure: "x", Effects: []fluid.Effect{{Motion: "n", Attention: "pulse"}}}
	if n := h.Send(context.Background(), fluid.Tree{}, play); n != 1 {
		t.Errorf("%d pages took it, want 1", n)
	}
	if g := got(t, one); len(g.Effects) != 1 || g.Effects[0].Motion != "n" {
		t.Errorf("the page got %+v", g)
	}
	if len(other.Plays) != 0 {
		t.Error("another surface's page got it")
	}
	// A page that does not read is not waited for.
	n := 0
	for range waiting + 3 {
		n += h.Send(context.Background(), fluid.Tree{}, play)
	}
	if n != waiting {
		t.Errorf("a stuck page took %d, want %d", n, waiting)
	}
	closeOne()
	if n := h.Send(context.Background(), fluid.Tree{}, play); n != 0 {
		t.Errorf("a closed page took %d", n)
	}
	var none *Hub
	p, closeNone := none.Open("x", anyone)
	defer closeNone()
	if p.Plays != nil || none.Send(context.Background(), fluid.Tree{}, play) != 0 {
		t.Error("a nil hub sends nothing")
	}
}

func TestHub_ReachesTheOtherReplicasPages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b := newPair()
	here, there := NewHub(), NewHub()
	if err := here.Join(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := there.Join(ctx, b); err != nil {
		t.Fatal(err)
	}
	page, leave := there.Open("x", func(context.Context, fluid.Tree, Play) bool { t.Error("asked with no tree"); return false })
	defer leave()
	a.other.in <- coord.Event{Payload: []byte("not json")}
	n := here.Send(ctx, fluid.Tree{}, Play{Exposure: "x", To: []string{"owner"}, NotSubject: "ann", Effects: []fluid.Effect{{Motion: "n", Attention: "glow", DelayMS: 5}}})
	if n != 0 {
		t.Errorf("counted %d pages of another replica", n)
	}
	g := got(t, page)
	if len(g.To) != 1 || g.NotSubject != "ann" || len(g.Effects) != 1 || g.Effects[0].DelayMS != 5 {
		t.Errorf("the page got %+v", g)
	}
}
