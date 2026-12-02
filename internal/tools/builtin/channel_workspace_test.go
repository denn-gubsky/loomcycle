package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// wsChannelFixture is channelFixture with run r1 holding a ready workspace "sim"
// (id ws_1) that declares progress and done (from: app, done waking) and
// control (from: agent, with a schema and a small max_bytes); a ready "plain"
// with no declaration; a released "gone"; and run r2 holding "theirs".
func wsChannelFixture(t *testing.T) (*Channel, context.Context) {
	tool, ctx := wsChannelFixtureNoRun(t)
	return tool, tools.WithRunID(ctx, "r1")
}

// wsChannelFixtureNoRun is wsChannelFixture called from outside any run.
func wsChannelFixtureNoRun(t *testing.T) (*Channel, context.Context) {
	t.Helper()
	tool, ctx, cleanup := channelFixture(t)
	t.Cleanup(cleanup)
	decl := store.WorkspaceChannels{
		"progress": {From: store.WorkspaceChannelFromApp, MaxMessages: 1, TTLSeconds: 60, MaxPerMinute: 60, MaxBytes: 1024},
		"done":     {From: store.WorkspaceChannelFromApp, Wake: true, MaxMessages: 10, TTLSeconds: 60, MaxPerMinute: 60, MaxBytes: 1024},
		"control": {From: store.WorkspaceChannelFromAgent, MaxMessages: 2, TTLSeconds: 60, MaxPerMinute: 60, MaxBytes: 64,
			Schema: json.RawMessage(`{"type":"object","required":["stop"],"properties":{"stop":{"type":"boolean"}}}`)},
	}
	for _, row := range []store.WorkspaceRow{
		{ID: "ws_1", Name: "sim", OwnerRunID: "r1", State: store.WorkspaceReady, Channels: &decl},
		{ID: "ws_p", Name: "plain", OwnerRunID: "r1", State: store.WorkspaceReady},
		{ID: "ws_g", Name: "gone", OwnerRunID: "r1", State: store.WorkspaceReleasing, Channels: &decl},
		{ID: "ws_2", Name: "theirs", OwnerRunID: "r2", State: store.WorkspaceReady, Channels: &decl},
	} {
		row.UserID, row.WorkerID, row.Engine, row.RootRunID = "alice", "wk1", "host", row.OwnerRunID
		if _, err := tool.Store.WorkspaceCreate(context.Background(), row); err != nil {
			t.Fatal(err)
		}
	}
	return tool, ctx
}

func wantWSRefusal(t *testing.T, res tools.Result, code string) {
	t.Helper()
	if !res.IsError || !strings.Contains(res.Text, "("+code+")") {
		t.Fatalf("result = %s, want a refusal naming (%s)", res.Text, code)
	}
}

// The agent publishes only on a from: agent channel, and reads only a from:
// app channel and _runtime; every op refuses the other direction by name.
func TestChannelWorkspace_EachOpChecksTheDirection(t *testing.T) {
	tool, ctx := wsChannelFixture(t)
	for _, in := range []string{
		`{"op":"publish","channel":"@sim/done","value":{}}`,
		`{"op":"publish","channel":"@sim/_runtime","value":{}}`,
		`{"op":"broadcast","channels":["@sim/progress"],"value":{}}`,
		`{"op":"subscribe","channel":"@sim/control"}`,
		`{"op":"peek","channel":"@sim/control"}`,
		`{"op":"ack","channel":"@sim/control","cursor":"cur_0"}`,
		`{"op":"await","channels":["@sim/control"]}`,
	} {
		t.Run(in, func(t *testing.T) { wantWSRefusal(t, execChannel(t, tool, ctx, in), wsChannelWrongDirection) })
	}
	for _, in := range []string{
		`{"op":"publish","channel":"@sim/control","value":{"stop":true}}`,
		`{"op":"subscribe","channel":"@sim/progress"}`,
		`{"op":"subscribe","channel":"@sim/_runtime"}`,
		`{"op":"peek","channel":"@sim/done"}`,
		`{"op":"await","channels":["@sim/done","@sim/_runtime"]}`,
	} {
		t.Run(in, func(t *testing.T) {
			if res := execChannel(t, tool, ctx, in); res.IsError {
				t.Fatalf("result = %s", res.Text)
			}
		})
	}
}

// Only the run that opened a workspace resolves its channels: another
// run's workspace reads exactly as one that does not exist, and so does
// every workspace to a call from outside any run.
func TestChannelWorkspace_AnotherRunsWorkspaceIsRefused(t *testing.T) {
	tool, ctx := wsChannelFixture(t)
	mine := execChannel(t, tool, ctx, `{"op":"peek","channel":"@nosuch/done"}`)
	wantWSRefusal(t, mine, wsChannelNoWorkspace)
	theirs := execChannel(t, tool, ctx, `{"op":"peek","channel":"@theirs/done"}`)
	wantWSRefusal(t, theirs, wsChannelNoWorkspace)
	if strings.ReplaceAll(theirs.Text, "theirs", "X") != strings.ReplaceAll(mine.Text, "nosuch", "X") {
		t.Errorf("another run's workspace reads unlike a missing one:\n%s\n%s", theirs.Text, mine.Text)
	}
	// r2 itself resolves it.
	if res := execChannel(t, tool, tools.WithRunID(ctx, "r2"), `{"op":"peek","channel":"@theirs/done"}`); res.IsError {
		t.Fatalf("the owner run: %s", res.Text)
	}
	tool, noRun := wsChannelFixtureNoRun(t)
	wantWSRefusal(t, execChannel(t, tool, noRun, `{"op":"peek","channel":"@sim/done"}`), wsChannelNoWorkspace)
}

// A released workspace's channels, an undeclared channel and a workspace
// with no declaration (whose _runtime does not exist either) resolve to
// nothing; a malformed "@" name is a validation error.
func TestChannelWorkspace_ReleasedAndUndeclaredAreRefused(t *testing.T) {
	tool, ctx := wsChannelFixture(t)
	for in, code := range map[string]string{
		`{"op":"peek","channel":"@gone/done"}`:              wsChannelNoWorkspace,
		`{"op":"peek","channel":"@sim/nope"}`:               wsChannelNotDeclared,
		`{"op":"peek","channel":"@plain/done"}`:             wsChannelNotDeclared,
		`{"op":"peek","channel":"@plain/_runtime"}`:         wsChannelNotDeclared,
		`{"op":"publish","channel":"@sim/nope","value":{}}`: wsChannelNotDeclared,
	} {
		wantWSRefusal(t, execChannel(t, tool, ctx, in), code)
	}
	for _, name := range []string{"@sim", "@sim/", "@/done", "@sim/Bad", "@sim/a/b"} {
		res := execChannel(t, tool, ctx, `{"op":"peek","channel":"`+name+`"}`)
		if !res.IsError || !strings.Contains(res.Text, "not a workspace channel name") {
			t.Errorf("%s: %s", name, res.Text)
		}
	}
}

// The agent's publish lands under _ws/<id>/<name> in the tenant scope with
// the declaration's max_messages, and is checked against the channel's
// max_bytes, schema and ttl_s, but not its max_per_minute (ruling 8).
func TestChannelWorkspace_PublishIsCheckedAndStoredUnderTheWorkspace(t *testing.T) {
	tool, ctx := wsChannelFixture(t)
	for _, in := range []string{
		`{"op":"publish","channel":"@sim/control","value":{"stop":"yes"}}`,
		`{"op":"publish","channel":"@sim/control","value":{"other":true}}`,
		`{"op":"publish","channel":"@sim/control","value":{"stop":true,"pad":"` + strings.Repeat("x", 80) + `"}}`,
		`{"op":"publish","channel":"@sim/control","value":{"stop":true},"ttl":61}`,
		`{"op":"publish","channel":"@sim/control","value":{"stop":true},"ttl":-1}`,
		`{"op":"broadcast","channels":["@sim/control"],"value":{"stop":1}}`,
	} {
		if res := execChannel(t, tool, ctx, in); !res.IsError {
			t.Errorf("%s: published, want a refusal", in)
		}
	}
	for i := 0; i < 3; i++ { // max_messages 2 keeps the newest two
		if res := execChannel(t, tool, ctx, `{"op":"publish","channel":"@sim/control","value":{"stop":true}}`); res.IsError {
			t.Fatalf("publish %d: %s", i, res.Text)
		}
	}
	msgs, err := tool.Store.ChannelPeek(context.Background(), "", wsspec.StoredName("ws_1", "control"), store.MemoryScopeTenant, "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].PublishedByUserID != "alice" || msgs[0].ExpiresAt.IsZero() {
		t.Fatalf("stored = %+v, want two messages by alice with an expiry", msgs)
	}
}

// What the workspace's application published, the agent reads through its
// "@" name.
func TestChannelWorkspace_SubscribeReadsTheApplicationsMessages(t *testing.T) {
	tool, ctx := wsChannelFixture(t)
	if _, _, err := tool.Store.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: wsspec.StoredName("ws_1", "progress"), Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(`{"pct":40}`), PublishedByUserID: wsspec.PublisherApp,
	}, 1); err != nil {
		t.Fatal(err)
	}
	res := execChannel(t, tool, ctx, `{"op":"subscribe","channel":"@sim/progress"}`)
	if res.IsError || !strings.Contains(res.Text, `"pct":40`) || !strings.Contains(res.Text, `"channel":"@sim/progress"`) {
		t.Fatalf("subscribe = %s", res.Text)
	}
}

// listen on an "@" channel needs no allowlist and is refused only by the
// workspace switch; its direction is checked like a read.
func TestChannelWorkspace_ListenHandsTheListenerTheWorkspaceChannel(t *testing.T) {
	tool, base := wsChannelFixture(t)
	l := &fakeListener{runID: "r1", refusal: tools.ChannelListenOff}
	ctx := tools.WithChannelListener(base, l)
	res := execChannel(t, tool, ctx, `{"op":"listen","channel":"@sim/done","wake":true,"from":"oldest"}`)
	if res.IsError {
		t.Fatalf("listen: %s", res.Text)
	}
	want := tools.ChannelListenRequest{Name: "@sim/done", Stored: "_ws/ws_1/done", Scope: "tenant", Wake: true, From: "oldest"}
	if len(l.got) != 1 || l.got[0] != want {
		t.Fatalf("listener got %+v, want %+v", l.got, want)
	}
	wantWSRefusal(t, execChannel(t, tool, ctx, `{"op":"listen","channel":"@sim/control"}`), wsChannelWrongDirection)
	// Only workspace.link on: an ordinary channel stays listen_off.
	wantWSRefusal(t, execChannel(t, tool, tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Channel.Listen = []string{"findings"} }),
		`{"op":"listen","channel":"findings"}`), tools.ChannelListenOff)

	l.wsRefusal = tools.ChannelListenOff
	wantWSRefusal(t, execChannel(t, tool, ctx, `{"op":"listen","channel":"@sim/done"}`), tools.ChannelListenOff)
	l.wsRefusal = tools.ChannelListenStateful
	wantWSRefusal(t, execChannel(t, tool, ctx, `{"op":"unlisten","channel":"@sim/done"}`), tools.ChannelListenStateful)
}

// list_channels names the run's own workspace channels, with _runtime for
// each workspace that declares channels, and nothing of another run's.
func TestChannelWorkspace_ListChannelsListsTheRunsWorkspaceChannels(t *testing.T) {
	tool, ctx := wsChannelFixture(t)
	res := execChannel(t, tool, ctx, `{"op":"list_channels"}`)
	var out struct {
		Workspace []map[string]any `json:"workspace"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range out.Workspace {
		names = append(names, e["channel"].(string))
	}
	if got, want := strings.Join(names, ","), "@sim/control,@sim/done,@sim/progress,@sim/_runtime"; got != want {
		t.Fatalf("workspace channels = %s, want %s", got, want)
	}
	if res := execChannel(t, tool, tools.WithRunID(ctx, "r3"), `{"op":"list_channels"}`); strings.Contains(res.Text, "workspace") {
		t.Errorf("a run with no workspace listed some: %s", res.Text)
	}
}

// A workspace's channel holds nothing for a release.
func TestChannelWorkspace_ReleaseIsRefused(t *testing.T) {
	tool, ctx := wsChannelFixture(t)
	if res := execChannel(t, tool, ctx, `{"op":"release","channel":"@sim/control"}`); !res.IsError {
		t.Fatalf("release = %s", res.Text)
	}
}

// A resume resolves each "@" listen again: once the declaration drops a
// channel, or the workspace is released, it no longer resolves.
func TestResolveListen_ReadsTheWorkspaceRowEachTime(t *testing.T) {
	tool, ctx := wsChannelFixture(t)
	stored, scope, scopeID, err := ResolveListen(ctx, tool.Store, "@sim/done")
	if err != nil || stored != "_ws/ws_1/done" || scope != store.MemoryScopeTenant || scopeID != "" {
		t.Fatalf("ResolveListen = %q %q %q %v", stored, scope, scopeID, err)
	}
	row, err := tool.Store.WorkspaceGet(context.Background(), "", "ws_1")
	if err != nil {
		t.Fatal(err)
	}
	dropped := store.WorkspaceChannels{"progress": (*row.Channels)["progress"]}
	if ok, err := tool.Store.WorkspaceSetChannels(context.Background(), "", "ws_1", row.Channels, &dropped); err != nil || !ok {
		t.Fatalf("set channels: %v %v", ok, err)
	}
	if _, _, _, err := ResolveListen(ctx, tool.Store, "@sim/done"); err == nil || !strings.Contains(err.Error(), wsChannelNotDeclared) {
		t.Fatalf("after the drop: err = %v, want %s", err, wsChannelNotDeclared)
	}
	if ok, err := tool.Store.WorkspaceSetState(context.Background(), "", "ws_1", store.WorkspaceReady, store.WorkspaceReleasing); err != nil || !ok {
		t.Fatalf("release: %v %v", ok, err)
	}
	if _, _, _, err := ResolveListen(ctx, tool.Store, "@sim/progress"); err == nil || !strings.Contains(err.Error(), wsChannelNoWorkspace) {
		t.Fatalf("after the release: err = %v, want %s", err, wsChannelNoWorkspace)
	}
}
