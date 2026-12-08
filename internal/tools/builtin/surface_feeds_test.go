package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluidfeed"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HR P2: the Surface tool's side of channel feeds — op=feeds and feeds
// on open, the read authority they are resolved with, and what they leave
// in the store for the runner.

type notified struct {
	mu   sync.Mutex
	keys []string
}

func (n *notified) Notify(key string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.keys = append(n.keys, key)
}

func (n *notified) has(key string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, k := range n.keys {
		if k == key {
			return true
		}
	}
	return false
}

// feedFixture is a surface fixture whose runs may read channel "scores"
// (user scope) and nothing else, though "secret" is declared too.
func feedFixture(t *testing.T) (*fluidFixture, *notified) {
	t.Helper()
	f := newFluidFixture(t)
	f.surface.Channels = &Channel{Store: f.st}
	n := &notified{}
	f.surface.Bus = n
	return f, n
}

func (f *fluidFixture) feedCtx(t *testing.T, user string) context.Context {
	t.Helper()
	ctx := f.runCtx(t, user, "", wsSurface)
	pol := tools.PolicyOf(ctx)
	pol.Channel = tools.ChannelPolicyValue{
		Subscribe: []string{"scores"},
		Channels: map[string]tools.ChannelDef{
			"scores": {Scope: "user"},
			"secret": {Scope: "tenant"},
		},
	}
	return tools.WithRunPolicy(ctx, pol)
}

func (f *fluidFixture) storedFeeds(t *testing.T, ctx context.Context, ws string) (fluid.StoredFeeds, bool) {
	t.Helper()
	_, e := f.storedTree(t, ctx, ws)
	if e.FluidFeeds == nil {
		return fluid.StoredFeeds{}, false
	}
	s, err := fluid.ParseStoredFeeds([]byte(*e.FluidFeeds))
	if err != nil {
		t.Fatal(err)
	}
	return s, true
}

const scoresFeed = `{"match": {"channel": "scores", "pick": {"home": "/home", "away": "/away"}, "into": "/match"}}`

func TestSurface_FeedsStoreTheChannelAsTheRunReadsIt(t *testing.T) {
	f, n := feedFixture(t)
	ctx := f.feedCtx(t, "alice")
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)

	out := f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+scoresFeed+`}`)
	if names, _ := json.Marshal(out["feeds"]); string(names) != `["match"]` {
		t.Fatalf("feeds answered %v", out)
	}
	s, ok := f.storedFeeds(t, ctx, "board")
	if !ok {
		t.Fatal("no feeds stored")
	}
	got := s.Feeds["match"]
	if got.Source != (fluid.FeedSource{Channel: "scores", Scope: "user", ScopeID: "alice"}) || got.Into != "/match" || got.Started {
		t.Fatalf("stored feed = %+v", got)
	}
	_, e := f.storedTree(t, ctx, "board")
	if !n.has(fluidfeed.ScanKey) || !n.has(fluidfeed.ChangedKey(e.ID)) {
		t.Fatalf("the runner was not woken: %v", n.keys)
	}
}

func TestSurface_FeedsRefusalsStoreNothing(t *testing.T) {
	f, _ := feedFixture(t)
	ctx := f.feedCtx(t, "alice")
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)

	for name, c := range map[string]struct{ feeds, class string }{
		"not granted":       {`{"a": {"channel": "secret", "pick": "/x", "into": "/x"}}`, "not_granted"},
		"undeclared":        {`{"a": {"channel": "nope", "pick": "/x", "into": "/x"}}`, "not_granted"},
		"workspace channel": {`{"a": {"channel": "@board/input", "pick": "/x", "into": "/x"}}`, "not_granted"},
		"stored ws name":    {`{"a": {"channel": "_ws/x/input", "pick": "/x", "into": "/x"}}`, "not_granted"},
		"route not held":    {`{"a": {"route": "weather", "every_s": 60, "pick": "/x", "into": "/x"}}`, "no_route"},
		"route too often":   {`{"a": {"route": "weather", "every_s": 5, "pick": "/x", "into": "/x"}}`, fluid.FeedCodeInvalid},
		"mcp no tool":       {`{"a": {"mcp": {}, "every_s": 60, "pick": "/x", "into": "/x"}}`, fluid.FeedCodeInvalid},
		"into _feeds":       {`{"a": {"channel": "scores", "pick": "/x", "into": "/_feeds/a"}}`, fluid.FeedCodeInvalid},
		"null":              {`null`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			res := f.surfaceCall(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+c.feeds+`}`)
			if !res.IsError || (c.class != "" && !strings.Contains(res.Text, c.class)) {
				t.Fatalf("feeds %s answered %s, want %s", c.feeds, res.Text, c.class)
			}
			if _, ok := f.storedFeeds(t, ctx, "board"); ok {
				t.Fatal("a refused feed set was stored")
			}
		})
	}

	f.surface.Channels = nil
	if res := f.surfaceCall(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+scoresFeed+`}`); !res.IsError || !strings.Contains(res.Text, "feeds_off") {
		t.Fatalf("feeds with no resolver answered %s", res.Text)
	}
}

// RFC HR P3: a route feed reaches only a route the surface's workspace was
// opened with, so it adds no way out the workspace did not have.
func TestSurface_RouteFeedsUseOnlyTheWorkspacesOwnRoutes(t *testing.T) {
	f, n := feedFixture(t)
	ctx := f.feedCtx(t, "alice")
	pol := tools.PolicyOf(ctx)
	pol.Workspace.Egress = []string{"weather", "crm"}
	ctx = tools.WithRunPolicy(ctx, pol)
	f.mustOK(t, ctx, `{"op":"open","name":"board","egress":["weather"]}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)

	// The agent holds crm too, but the workspace was not opened with it.
	if res := f.surfaceCall(t, ctx, `{"op":"feeds","workspace":"board","feeds":{"a": {"route": "crm", "every_s": 60, "pick": "/x", "into": "/x"}}}`); !res.IsError || !strings.Contains(res.Text, "no_route") {
		t.Fatalf("a route the workspace does not hold answered %s", res.Text)
	}
	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":{"kyiv": {"route": "weather", "path": "v1/forecast?latitude=50.45", "every_s": 300, "pick": "/t", "into": "/temp"}}}`)
	s, ok := f.storedFeeds(t, ctx, "board")
	if !ok {
		t.Fatal("no feeds stored")
	}
	k := s.Feeds["kyiv"]
	if k.Source != (fluid.FeedSource{Route: "weather"}) || k.Path != "v1/forecast?latitude=50.45" || k.EveryS != 300 || k.Started {
		t.Fatalf("stored = %+v", k)
	}
	_, e := f.storedTree(t, ctx, "board")
	if !n.has(fluidfeed.ChangedKey(e.ID)) {
		t.Fatal("the runner was not woken")
	}
}

func TestSurface_FeedsDeclaredAgainKeepTheirCursorAndAnEmptySetEndsThem(t *testing.T) {
	f, _ := feedFixture(t)
	ctx := f.feedCtx(t, "alice")
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)
	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":{
	  "match": {"channel": "scores", "pick": "/home", "into": "/home"},
	  "other": {"channel": "scores", "pick": "/away", "into": "/away"}}}`)

	// The runner has read both and written their status.
	_, e := f.storedTree(t, ctx, "board")
	s, _ := f.storedFeeds(t, ctx, "board")
	for _, name := range []string{"match", "other"} {
		fd := s.Feeds[name]
		fd.Started, fd.Cursor, fd.Fails = true, "cur_0", 2
		s.Feeds[name] = fd
	}
	read, _ := json.Marshal(s)
	text := string(read)
	if ok, err := f.st.WorkspaceExposureSetFeeds(context.Background(), "acme", e.ID, e.FluidFeeds, &text); err != nil || !ok {
		t.Fatal(err, ok)
	}
	d := fluid.Data{}
	for _, name := range []string{"match", "other"} {
		w, err := fluid.ApplyFeedMessage(d, name, s.Feeds[name].Feed, []byte(`{"home": 1, "away": 2}`), time.Now(), fluid.DataOptions{})
		if err != nil {
			t.Fatal(err)
		}
		d = w.Data
	}
	dtext, _ := json.Marshal(d)
	dt := string(dtext)
	if ok, err := f.st.WorkspaceExposureSetData(context.Background(), "acme", e.ID, nil, &dt); err != nil || !ok {
		t.Fatal(err, ok)
	}

	// match declared as it was keeps its place; other, changed, starts over.
	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":{
	  "match": {"pick": "/home", "into": "/home", "channel": "scores"},
	  "other": {"channel": "scores", "pick": "/away", "into": "/away2"}}}`)
	s, _ = f.storedFeeds(t, ctx, "board")
	if m := s.Feeds["match"]; !m.Started || m.Cursor != "cur_0" || m.Fails != 2 {
		t.Fatalf("an unchanged feed lost its place: %+v", m)
	}
	if o := s.Feeds["other"]; o.Started || o.Cursor != "" || o.Fails != 0 {
		t.Fatalf("a changed feed kept its place: %+v", o)
	}

	// Dropping a feed drops its status; its values stay.
	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":{"match": {"channel": "scores", "pick": "/home", "into": "/home"}}}`)
	vals := f.storedData(t, ctx, "board").Values
	status, _ := vals[fluid.FeedsKey].(map[string]any)
	if _, ok := status["other"]; ok || status["match"] == nil || vals["away"] == nil {
		t.Fatalf("after dropping other, values = %v", vals)
	}

	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":{}}`)
	if _, ok := f.storedFeeds(t, ctx, "board"); ok {
		t.Fatal("an empty set left feeds stored")
	}
	if vals := f.storedData(t, ctx, "board").Values; vals[fluid.FeedsKey] != nil || vals["home"] == nil {
		t.Fatalf("after removing every feed, values = %v", vals)
	}
}

func TestSurface_OpenTakesFeedsAndARefusedFeedOpensNothing(t *testing.T) {
	f, _ := feedFixture(t)
	ctx := f.feedCtx(t, "alice")
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)

	res := f.surfaceCall(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`,"feeds":{"a": {"channel": "secret", "pick": "/x", "into": "/x"}}}`)
	if !res.IsError || !strings.Contains(res.Text, "not_granted") {
		t.Fatalf("open with a refused feed answered %s", res.Text)
	}
	if live, _ := f.st.WorkspaceExposureListByWorkspace(context.Background(), "acme", f.row(t, ctx, "board").ID); len(live) != 0 {
		t.Fatalf("a refused open left %d pages", len(live))
	}

	out := f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`,"feeds":`+scoresFeed+`}`)
	if names, _ := json.Marshal(out["feeds"]); string(names) != `["match"]` {
		t.Fatalf("open answered %v", out)
	}
	if s, ok := f.storedFeeds(t, ctx, "board"); !ok || s.Feeds["match"].Source.ScopeID != "alice" {
		t.Fatalf("open stored feeds %+v", s)
	}

	// Closing the surface ends its feeds with it.
	f.surfaceOK(t, ctx, `{"op":"close","workspace":"board"}`)
	if fed, err := f.st.WorkspaceExposureListFed(context.Background()); err != nil || len(fed) != 0 {
		t.Fatalf("after close, surfaces with feeds = %v (%v)", fed, err)
	}
}
