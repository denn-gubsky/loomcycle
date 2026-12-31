// Package fluideffects carries one-off effects (RFC IR §11) to the pages that
// have a surface open: those an agent sends with Surface op=effect, and those
// of a person's gesture marked share. Nothing is stored. A page that is not
// open, or that is behind, misses them.
package fluideffects

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

const (
	topic          = "loomcycle.surface_effect"
	publishTimeout = 5 * time.Second
	// askTimeout bounds what one Send spends asking who may be sent a play,
	// which may read a directory.
	askTimeout = 2 * time.Second
	// waiting is how many plays a page may be behind; more are dropped.
	waiting = 8
)

// Play is one list of effects for a surface's pages.
type Play struct {
	Exposure string         `json:"exposure"`
	Effects  []fluid.Effect `json:"effects"`
	// To narrows the people, in visible_to's names; none is everyone.
	To []string `json:"to,omitempty"`
	// NotSubject is the person whose own page has played it already.
	NotSubject string `json:"not_subject,omitempty"`
	// Chained says a lottie node's complete started it: the animations it
	// plays send no complete of their own, or two people's pages could go on
	// starting each other's for ever.
	Chained bool `json:"chained,omitempty"`
}

// Page is one open page.
type Page struct {
	// Plays are what the page is to play. Its reader holds each to what the
	// person sees again: the tree may have moved since.
	Plays <-chan Play

	in  chan Play
	may May
}

// May says whether a page's person may be sent a play, given the surface's
// tree. It is called on the sender's goroutine, with the sender's context.
type May func(context.Context, fluid.Tree, Play) bool

// Hub knows the pages open on this replica.
type Hub struct {
	mu    sync.Mutex
	pages map[string]map[*Page]struct{}
	bp    coord.Backplane
}

// NewHub is a hub with no page.
func NewHub() *Hub { return &Hub{pages: map[string]map[*Page]struct{}{}} }

// Open adds a page of exposure until close is called. A nil hub (a
// runtime without surfaces) sends nothing.
func (h *Hub) Open(exposure string, may May) (p *Page, close func()) {
	if h == nil {
		return &Page{}, func() {}
	}
	in := make(chan Play, waiting)
	p = &Page{Plays: in, in: in, may: may}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pages[exposure] == nil {
		h.pages[exposure] = map[*Page]struct{}{}
	}
	h.pages[exposure][p] = struct{}{}
	return p, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.pages[exposure], p)
		if len(h.pages[exposure]) == 0 {
			delete(h.pages, exposure)
		}
	}
}

// Send gives p to the surface's pages, t being its tree, and says how many
// pages of this replica took it. Pages open on other replicas get it too and
// are not counted.
func (h *Hub) Send(ctx context.Context, t fluid.Tree, p Play) int {
	if h == nil {
		return 0
	}
	ask, done := context.WithTimeout(ctx, askTimeout)
	n := h.local(p, func(pg *Page) bool { return pg.may(ask, t, p) })
	done()
	h.mu.Lock()
	bp := h.bp
	h.mu.Unlock()
	if bp == nil {
		return n
	}
	b, err := json.Marshal(p)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
		defer cancel()
		err = bp.Publish(ctx, topic, b)
	}
	if err != nil {
		slog.WarnContext(ctx, "fluid surface: effects did not reach the other replicas", "exposure_id", p.Exposure, "err", err)
	}
	return n
}

func (h *Hub) local(p Play, may func(*Page) bool) int {
	h.mu.Lock()
	pages := make([]*Page, 0, len(h.pages[p.Exposure]))
	for pg := range h.pages[p.Exposure] {
		pages = append(pages, pg)
	}
	h.mu.Unlock()
	n := 0
	for _, pg := range pages {
		if !may(pg) {
			continue
		}
		select {
		case pg.in <- p:
			n++
		default:
		}
	}
	return n
}

// Join shares plays with the other replicas over bp until ctx ends.
func (h *Hub) Join(ctx context.Context, bp coord.Backplane) error {
	ch, err := bp.Subscribe(ctx, topic)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.bp = bp
	h.mu.Unlock()
	safego.Go(ctx, "fluid.effects_listener", func() {
		for evt := range ch {
			if evt.Resync {
				continue // an effect is of its moment: a lost one is not played late
			}
			var p Play
			if err := json.Unmarshal(evt.Payload, &p); err != nil {
				slog.WarnContext(ctx, "fluid surface: malformed effects from another replica", "err", err)
				continue
			}
			safego.Run(ctx, "fluid.effects_listener", func() { h.local(p, func(*Page) bool { return true }) })
		}
	})
	return nil
}
