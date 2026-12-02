package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

type fakeListener struct {
	runID, refusal string
	wsRefusal      string
	limit          bool
	got            []tools.ChannelListenRequest
	unlistened     []string
}

func (f *fakeListener) RunID() string            { return f.runID }
func (f *fakeListener) Refusal() string          { return f.refusal }
func (f *fakeListener) WorkspaceRefusal() string { return f.wsRefusal }
func (f *fakeListener) Listen(_ context.Context, r tools.ChannelListenRequest) error {
	if f.limit {
		return tools.ErrChannelListenLimit
	}
	f.got = append(f.got, r)
	return nil
}
func (f *fakeListener) Apply(context.Context, store.WorkspaceRow, store.WorkspaceChannels) (tools.ChannelApplied, error) {
	return tools.ChannelApplied{}, nil
}
func (f *fakeListener) Unlisten(_ context.Context, name string) (bool, error) {
	f.unlistened = append(f.unlistened, name)
	return name == "findings", nil
}

// listenCtx is the fixture's run, with id r1, a listener of its own and the
// listen allowlist.
func listenCtx(ctx context.Context, l *fakeListener) context.Context {
	ctx = tools.WithRunID(ctx, "r1")
	ctx = tools.WithChannelListener(ctx, l)
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Channel.Listen = []string{"findings", "alerts"} })
}

func execChannel(t *testing.T, tool *Channel, ctx context.Context, in string) tools.Result {
	t.Helper()
	res, err := tool.Execute(ctx, json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// RFC HL: listen resolves the channel as subscribe does, against the listen
// allowlist, and hands the run's listener what it reads under.
func TestChannelListen_HandsTheRunsListenerTheResolvedChannel(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	l := &fakeListener{runID: "r1"}
	res := execChannel(t, tool, listenCtx(ctx, l), `{"op":"listen","channel":"findings","wake":true}`)
	if res.IsError {
		t.Fatalf("listen: %s", res.Text)
	}
	want := tools.ChannelListenRequest{Name: "findings", Stored: "findings", Scope: "agent", ScopeID: "researcher", Wake: true, From: "now"}
	if len(l.got) != 1 || l.got[0] != want {
		t.Fatalf("listener got %+v, want %+v", l.got, want)
	}
	if out := decodeResult(t, res.Text); out["listening"] != true || out["wake"] != true || out["from"] != "now" {
		t.Errorf("result = %v", out)
	}
}

// Subscribing is not listening: a channel outside channels.listen is refused.
func TestChannelListen_NeedsTheListenAllowlist(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	l := &fakeListener{runID: "r1"}
	ctx = listenCtx(ctx, l)
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Channel.Listen = nil })
	res := execChannel(t, tool, ctx, `{"op":"listen","channel":"findings"}`)
	if !res.IsError || !strings.Contains(res.Text, "channels.listen") || len(l.got) != 0 {
		t.Fatalf("listen without the allowlist: %s (listener got %v)", res.Text, l.got)
	}
}

// Each refusal names its code, and none reaches the listener.
func TestChannelListen_Refusals(t *testing.T) {
	tool, base, cleanup := channelFixture(t)
	defer cleanup()
	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, *fakeListener)
		in   string
		want string
	}{
		{"no listener (the MCP plane)", func() (context.Context, *fakeListener) {
			return tools.WithRunID(base, "r1"), &fakeListener{}
		}, `{"op":"listen","channel":"findings"}`, "not_top_level"},
		{"a sub-agent under its parent's listener", func() (context.Context, *fakeListener) {
			l := &fakeListener{runID: "r1"}
			return tools.WithRunID(listenCtx(base, l), "child"), l
		}, `{"op":"listen","channel":"findings"}`, "not_top_level"},
		{"the switch is off", func() (context.Context, *fakeListener) {
			l := &fakeListener{runID: "r1", refusal: tools.ChannelListenOff}
			return listenCtx(base, l), l
		}, `{"op":"listen","channel":"findings"}`, "listen_off"},
		{"a stateful run", func() (context.Context, *fakeListener) {
			l := &fakeListener{runID: "r1", refusal: tools.ChannelListenStateful}
			return listenCtx(base, l), l
		}, `{"op":"listen","channel":"findings"}`, "stateful"},
		{"over max_per_run", func() (context.Context, *fakeListener) {
			l := &fakeListener{runID: "r1", limit: true}
			return listenCtx(base, l), l
		}, `{"op":"listen","channel":"findings"}`, "limit"},
		{"a bad from", func() (context.Context, *fakeListener) {
			l := &fakeListener{runID: "r1"}
			return listenCtx(base, l), l
		}, `{"op":"listen","channel":"findings","from":"yesterday"}`, "from"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, l := tc.ctx()
			res := execChannel(t, tool, ctx, tc.in)
			if !res.IsError || !strings.Contains(res.Text, tc.want) {
				t.Fatalf("result = %s, want a refusal naming %q", res.Text, tc.want)
			}
			if len(l.got) != 0 {
				t.Errorf("the listener was reached: %v", l.got)
			}
		})
	}
}

func TestChannelUnlisten_ReachesTheRunsListener(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	l := &fakeListener{runID: "r1"}
	res := execChannel(t, tool, listenCtx(ctx, l), `{"op":"unlisten","channel":"findings"}`)
	if res.IsError {
		t.Fatalf("unlisten: %s", res.Text)
	}
	if out := decodeResult(t, res.Text); out["listening"] != false || out["was_listening"] != true || len(l.unlistened) != 1 {
		t.Errorf("result = %v, listener unlistened %v", out, l.unlistened)
	}
	if res := execChannel(t, tool, tools.WithRunID(ctx, "r1"), `{"op":"unlisten","channel":"findings"}`); !res.IsError || !strings.Contains(res.Text, "not_top_level") {
		t.Errorf("unlisten with no listener: %s", res.Text)
	}
}
