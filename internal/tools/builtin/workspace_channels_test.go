package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HL P2, PR 3: the Workspace tool's channels on open and op=channels.

var wsLinked = tools.WorkspacePolicyValue{Read: true, Write: true, Exec: true, Open: true, Link: true}

func linkFixture(t *testing.T, maxChannels int) *wsFixture {
	t.Helper()
	f := newWSFixture(t, lifecycle.Limits{})
	f.tool.Link = config.WorkspaceLinkConfig{Enabled: true, MaxChannels: maxChannels}
	return f
}

// declaredNames reads the channel names an answer reports.
func declaredNames(t *testing.T, res tools.Result) []string {
	t.Helper()
	var out struct {
		Channels map[string]store.WorkspaceChannel `json:"channels"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("answer %s: %v", res.Text, err)
	}
	if out.Channels == nil {
		return nil
	}
	names := make([]string, 0, len(out.Channels))
	for n := range out.Channels {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

const simChannels = `{"progress":{"from":"app","max_messages":1},"done":{"from":"app","wake":true},"control":{"from":"agent"}}`

func TestWorkspaceChannels_OpenDeclaresAndStatusReportsIt(t *testing.T) {
	f := linkFixture(t, 0)
	ctx := f.runCtx(t, "alice", "", wsLinked)
	res := f.mustOK(t, ctx, `{"op":"open","name":"sim","channels":`+simChannels+`}`)
	if got := declaredNames(t, res); !reflect.DeepEqual(got, []string{"control", "done", "progress"}) {
		t.Errorf("open answered channels %v", got)
	}
	r := f.row(t, ctx, "sim")
	if r.Channels == nil || len(*r.Channels) != 3 {
		t.Fatalf("stored channels %#v", r.Channels)
	}
	// Defaults are written into the stored value (B1).
	if p := (*r.Channels)["progress"]; p.MaxMessages != 1 || p.TTLSeconds == 0 || p.MaxBytes == 0 {
		t.Errorf("progress stored as %+v, want its defaults filled", p)
	}
	if got := declaredNames(t, f.mustOK(t, ctx, `{"op":"status","name":"sim"}`)); !reflect.DeepEqual(got, []string{"control", "done", "progress"}) {
		t.Errorf("status reports channels %v", got)
	}
	// A workspace that declared none reports none.
	f.mustOK(t, ctx, `{"op":"open","name":"plain"}`)
	if got := declaredNames(t, f.mustOK(t, ctx, `{"op":"status","name":"plain"}`)); got != nil {
		t.Errorf("status of a workspace with no declaration reports %v", got)
	}
}

// op=channels replaces the declaration and drops what it stops naming at
// once (ruling 12); a repeated open with channels replaces it too (ruling
// 11); {} declares none.
func TestWorkspaceChannels_OpChannelsAndARepeatedOpenReplace(t *testing.T) {
	f := linkFixture(t, 0)
	ctx := f.runCtx(t, "alice", "", wsLinked)
	f.mustOK(t, ctx, `{"op":"open","name":"sim","channels":`+simChannels+`}`)
	id := f.row(t, ctx, "sim").ID
	done := wsspec.StoredName(id, "done")
	if _, _, err := f.st.ChannelPublish(context.Background(), store.ChannelMessage{TenantID: "acme", Channel: done,
		Scope: store.MemoryScopeTenant, Payload: json.RawMessage(`{"ok":true}`)}, 0); err != nil {
		t.Fatal(err)
	}

	res := f.mustOK(t, ctx, `{"op":"channels","name":"sim","channels":{"progress":{"from":"app"}}}`)
	if got := declaredNames(t, res); !reflect.DeepEqual(got, []string{"progress"}) {
		t.Errorf("op=channels answered %v", got)
	}
	msgs, err := f.st.ChannelPeek(context.Background(), "acme", done, store.MemoryScopeTenant, "", "", 10)
	if err != nil || len(msgs) != 0 {
		t.Errorf("done after it was dropped from the declaration: %d messages, %v", len(msgs), err)
	}

	f.mustOK(t, ctx, `{"op":"open","name":"sim","channels":{"done":{"from":"app","wake":true}}}`)
	if r := f.row(t, ctx, "sim"); r.Channels == nil || len(*r.Channels) != 1 || (*r.Channels)["done"].From != store.WorkspaceChannelFromApp {
		t.Errorf("after a repeated open: %#v", r.Channels)
	}
	// An open without channels leaves the declaration alone.
	f.mustOK(t, ctx, `{"op":"open","name":"sim"}`)
	if r := f.row(t, ctx, "sim"); r.Channels == nil {
		t.Error("an open without channels cleared the declaration")
	}
	if got := declaredNames(t, f.mustOK(t, ctx, `{"op":"channels","name":"sim","channels":{}}`)); len(got) != 0 {
		t.Errorf("channels {} answered %v, want none", got)
	}
	if r := f.row(t, ctx, "sim"); r.Channels != nil {
		t.Errorf("after channels {}: %#v, want none", r.Channels)
	}
}

func TestWorkspaceChannels_RefusalsAndWhatTheyLeave(t *testing.T) {
	f := linkFixture(t, 2)
	ctx := f.runCtx(t, "alice", "", wsLinked)
	f.mustOK(t, ctx, `{"op":"open","name":"sim"}`)
	for _, c := range []struct{ in, class, detail string }{
		{`{"op":"channels","name":"sim"}`, "invalid_argument", "needs channels"},
		{`{"op":"channels","name":"sim","channels":{"_runtime":{"from":"app"}}}`, "invalid_argument", "_runtime"},
		{`{"op":"channels","name":"sim","channels":{"done":{"from":"both"}}}`, "invalid_argument", "done"},
		{`{"op":"channels","name":"sim","channels":{"a":{"from":"app"},"b":{"from":"app"},"c":{"from":"app"}}}`, "invalid_argument", "at most 2"},
		{`{"op":"channels","name":"none","channels":{}}`, "not_found", ""},
		{`{"op":"open","name":"bad","channels":{"X":{"from":"app"}}}`, "invalid_argument", "X"},
		{`{"op":"status","name":"sim","channels":{}}`, "invalid_argument", "does not take channels"},
	} {
		res := f.call(t, ctx, c.in)
		if refusalClass(res) != c.class || !strings.Contains(res.Text, c.detail) {
			t.Errorf("%s = %s, want %s naming %q", c.in, res.Text, c.class, c.detail)
		}
	}
	// _runtime is not counted against max_channels (ruling 13): two
	// declared fit a bound of two whatever else the runtime adds.
	f.mustOK(t, ctx, `{"op":"channels","name":"sim","channels":{"a":{"from":"app"},"b":{"from":"agent"}}}`)
	// A refused open placed nothing.
	if _, err := f.st.WorkspaceGetByName(context.Background(), "acme", tools.RunID(ctx), "bad"); err == nil {
		t.Error("an open refused for its channels made a workspace")
	}
}

// The grants: link_off while the operator's switch is off, not_granted
// without the agent's workspace.link, both for open with channels and for
// op=channels, and nothing is declared or opened.
func TestWorkspaceChannels_LinkOffAndNotGranted(t *testing.T) {
	f := newWSFixture(t, lifecycle.Limits{})
	unlinked := f.runCtx(t, "alice", "", wsFull)
	linked := f.runCtx(t, "alice", "", wsLinked)
	f.mustOK(t, unlinked, `{"op":"open","name":"sim"}`)
	f.mustOK(t, linked, `{"op":"open","name":"sim"}`)
	for _, c := range []struct {
		ctx   context.Context
		class string
	}{{linked, "link_off"}, {unlinked, "not_granted"}} {
		for _, in := range []string{
			`{"op":"open","name":"new","channels":{"done":{"from":"app"}}}`,
			`{"op":"open","name":"sim","channels":{"done":{"from":"app"}}}`,
			`{"op":"channels","name":"sim","channels":{"done":{"from":"app"}}}`,
		} {
			if got := refusalClass(f.call(t, c.ctx, in)); got != c.class {
				t.Errorf("%s = %q, want %s", in, got, c.class)
			}
		}
		if r := f.row(t, c.ctx, "sim"); r.Channels != nil {
			t.Errorf("a refused declaration was written: %#v", r.Channels)
		}
		if _, err := f.st.WorkspaceGetByName(context.Background(), "acme", tools.RunID(c.ctx), "new"); err == nil {
			t.Error("a refused open made a workspace")
		}
	}
	// With the switch on, the grant still decides.
	f.tool.Link = config.WorkspaceLinkConfig{Enabled: true}
	if got := refusalClass(f.call(t, unlinked, `{"op":"channels","name":"sim","channels":{}}`)); got != "not_granted" {
		t.Errorf("link on, no grant: %q, want not_granted", got)
	}
	f.mustOK(t, linked, `{"op":"channels","name":"sim","channels":{"done":{"from":"app"}}}`)
}

// Ruling 3: over the MCP server channels are refused as not_over_mcp, even
// with a grant that would allow them, and nothing is opened.
func TestWorkspaceChannels_RefusedOverMCP(t *testing.T) {
	f := linkFixture(t, 0)
	ctx := lifecycle.WithPrincipalOwner(context.Background(), lifecycle.PrincipalOwner("acme", "alice", "tok-1"))
	ctx = tools.WithRunPolicy(ctx, tools.RunPolicy{Tools: []string{"Workspace"}, Workspace: wsLinked})
	for _, in := range []string{
		`{"op":"open","name":"sim","channels":{"done":{"from":"app"}}}`,
		`{"op":"channels","name":"sim","channels":{"done":{"from":"app"}}}`,
	} {
		if got := refusalClass(f.call(t, ctx, in)); got != "not_over_mcp" {
			t.Errorf("%s over MCP = %q, want not_over_mcp", in, got)
		}
	}
	// Without the link grant (what a session holds) the answer is the same.
	plain := tools.WithRunPolicy(ctx, tools.RunPolicy{Tools: []string{"Workspace"}, Workspace: wsFull})
	if got := refusalClass(f.call(t, plain, `{"op":"open","name":"sim","channels":{}}`)); got != "not_over_mcp" {
		t.Errorf("open with channels over MCP, no link grant = %q, want not_over_mcp", got)
	}
	if n, _ := f.st.WorkspaceCountActiveByTenant(context.Background(), "acme"); n != 0 {
		t.Errorf("a refused open over MCP left %d workspaces", n)
	}
	// The MCP schema does not offer channels.
	schema, ok := WorkspaceMCPSchema()
	if !ok {
		t.Fatal("no MCP schema")
	}
	if strings.Contains(string(schema), `"channels"`) {
		t.Error("the MCP schema offers channels")
	}
}

// Ruling 4: a sub-agent whose grant (narrowed against its parent's) holds
// link may declare on a workspace it opens.
func TestWorkspaceChannels_ASubAgentMayDeclare(t *testing.T) {
	f := linkFixture(t, 0)
	parent := f.runCtx(t, "alice", "", wsLinked)
	child := f.runCtx(t, "alice", tools.RunID(parent), wsLinked)
	f.mustOK(t, child, `{"op":"open","name":"sim","channels":{"done":{"from":"app","wake":true}}}`)
	if r := f.row(t, child, "sim"); r.Channels == nil {
		t.Error("the sub-agent's declaration was not written")
	}
}

type casLosingStore struct{ store.Store }

func (casLosingStore) WorkspaceSetChannels(context.Context, string, string, *store.WorkspaceChannels, *store.WorkspaceChannels) (bool, error) {
	return false, nil
}

// An open whose declaration could not be written says the workspace is open
// and names it, so the model declares again instead of opening again.
func TestWorkspaceChannels_AFailedDeclarationSaysTheWorkspaceIsOpen(t *testing.T) {
	f := linkFixture(t, 0)
	f.tool.Manager = lifecycle.New(f.h.D, casLosingStore{f.st}, lifecycle.Limits{MaxPerRun: 4}, nil)
	ctx := f.runCtx(t, "alice", "", wsLinked)
	res := f.call(t, ctx, `{"op":"open","name":"sim","channels":{"done":{"from":"app"}}}`)
	r := f.row(t, ctx, "sim")
	if refusalClass(res) != "busy" || !strings.Contains(res.Text, `is open`) || !strings.Contains(res.Text, r.ID) || !strings.Contains(res.Text, "op=channels") {
		t.Errorf("answer = %s, want busy saying %s (%s) is open", res.Text, r.Name, r.ID)
	}
	if r.State != store.WorkspaceReady || r.Channels != nil {
		t.Errorf("the workspace = %s with channels %#v; want ready and none", r.State, r.Channels)
	}
}

// applyRecorder is a run's listener that records each Apply and answers
// what a real one would: the from: app channels it listens to, or Off.
type applyRecorder struct {
	runID, off string
	// fail is returned from Apply after the listens it made.
	fail    error
	applied []struct {
		ws   string
		decl store.WorkspaceChannels
	}
}

func (a *applyRecorder) RunID() string            { return a.runID }
func (a *applyRecorder) Refusal() string          { return "" }
func (a *applyRecorder) WorkspaceRefusal() string { return a.off }
func (a *applyRecorder) Listen(context.Context, tools.ChannelListenRequest) error {
	return nil
}
func (a *applyRecorder) Unlisten(context.Context, string) (bool, error) { return false, nil }
func (a *applyRecorder) Apply(_ context.Context, ws store.WorkspaceRow, decl store.WorkspaceChannels) (tools.ChannelApplied, error) {
	a.applied = append(a.applied, struct {
		ws   string
		decl store.WorkspaceChannels
	}{ws.Name, decl})
	if a.off != "" {
		return tools.ChannelApplied{Off: a.off}, nil
	}
	var out tools.ChannelApplied
	for name, ch := range decl {
		if ch.From == store.WorkspaceChannelFromApp {
			out.Listening = append(out.Listening, "@"+ws.Name+"/"+name)
		}
	}
	sort.Strings(out.Listening)
	if a.fail != nil {
		return tools.ChannelApplied{Listening: out.Listening[:1]}, a.fail
	}
	return out, nil
}

// answerListening reads an answer's listening fields.
func answerListening(t *testing.T, res tools.Result) (listening any, reason string) {
	t.Helper()
	var out struct {
		Listening any    `json:"listening"`
		Reason    string `json:"listening_reason"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("answer %s: %v", res.Text, err)
	}
	return out.Listening, out.Reason
}

// RFC HL B4: an open with channels and op=channels make the run listen to
// what the workspace now declares, through the run's own listener, and the
// answer says what it listens to. An open without channels leaves the
// listening alone.
func TestWorkspaceChannels_ADeclarationIsAppliedToTheRunsListening(t *testing.T) {
	f := linkFixture(t, 0)
	base := f.runCtx(t, "alice", "", wsLinked)
	l := &applyRecorder{runID: tools.RunID(base)}
	ctx := tools.WithChannelListener(base, l)

	res := f.mustOK(t, ctx, `{"op":"open","name":"sim","channels":`+simChannels+`}`)
	if len(l.applied) != 1 || l.applied[0].ws != "sim" || len(l.applied[0].decl) != 3 {
		t.Fatalf("after open: applied %+v, want sim's three channels", l.applied)
	}
	if got, _ := answerListening(t, res); !reflect.DeepEqual(got, []any{"@sim/done", "@sim/progress"}) {
		t.Errorf("open answered listening %v", got)
	}
	res = f.mustOK(t, ctx, `{"op":"channels","name":"sim","channels":{"progress":{"from":"app"}}}`)
	if len(l.applied) != 2 || len(l.applied[1].decl) != 1 {
		t.Fatalf("after op=channels: applied %+v", l.applied)
	}
	if got, _ := answerListening(t, res); !reflect.DeepEqual(got, []any{"@sim/progress"}) {
		t.Errorf("op=channels answered listening %v", got)
	}
	f.mustOK(t, ctx, `{"op":"channels","name":"sim","channels":{}}`)
	if len(l.applied) != 3 || len(l.applied[2].decl) != 0 {
		t.Fatalf("after channels {}: applied %+v, want an empty declaration applied", l.applied)
	}
	f.mustOK(t, ctx, `{"op":"open","name":"sim"}`)
	if len(l.applied) != 3 {
		t.Errorf("an open without channels applied: %+v", l.applied)
	}
}

// Ruling 4: a run that does not listen (stateful, both switches off) or a
// sub-agent (no listener of its own) still declares, and the answer says
// listening is off and why.
func TestWorkspaceChannels_TheAnswerSaysWhyARunDoesNotListen(t *testing.T) {
	f := linkFixture(t, 0)
	base := f.runCtx(t, "alice", "", wsLinked)
	stateful := tools.WithChannelListener(base, &applyRecorder{runID: tools.RunID(base), off: tools.ChannelListenStateful})
	got, reason := answerListening(t, f.mustOK(t, stateful, `{"op":"open","name":"sim","channels":`+simChannels+`}`))
	if got != "off" || reason != tools.ChannelListenStateful {
		t.Errorf("stateful: listening %v (%q), want off (stateful)", got, reason)
	}
	// A sub-agent's context carries its parent's listener; the parent's
	// listening is not the sub-agent's to change.
	parent := &applyRecorder{runID: tools.RunID(base)}
	child := tools.WithChannelListener(f.runCtx(t, "alice", tools.RunID(base), wsLinked), parent)
	got, reason = answerListening(t, f.mustOK(t, child, `{"op":"open","name":"sub","channels":{"done":{"from":"app","wake":true}}}`))
	if got != "off" || reason != tools.ChannelListenNotTopLevel {
		t.Errorf("sub-agent: listening %v (%q), want off (not_top_level)", got, reason)
	}
	if len(parent.applied) != 0 {
		t.Errorf("the sub-agent's declaration reached the parent's listener: %+v", parent.applied)
	}
}

// A listen that failed is reported with a fixed text, never the store's or
// the driver's error, and the declaration stands with what was listened to.
// The listen bound's own refusal is the one error named as it is.
func TestWorkspaceChannels_AFailedListenIsReportedWithoutItsDetail(t *testing.T) {
	f := linkFixture(t, 0)
	base := f.runCtx(t, "alice", "", wsLinked)
	l := &applyRecorder{runID: tools.RunID(base), fail: errors.New("@sim/progress: pq: connection to 10.0.0.7:5432 refused")}
	ctx := tools.WithChannelListener(base, l)
	res := f.mustOK(t, ctx, `{"op":"open","name":"sim","channels":`+simChannels+`}`)
	var out struct {
		Listening []string `json:"listening"`
		Error     string   `json:"listening_error"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.Listening, []string{"@sim/done"}) {
		t.Errorf("listening = %v, want the partial list", out.Listening)
	}
	if out.Error == "" || strings.Contains(out.Error, "pq") || strings.Contains(out.Error, "10.0.0.7") {
		t.Errorf("listening_error = %q, want a fixed text without the internal detail", out.Error)
	}
	if r := f.row(t, ctx, "sim"); r.Channels == nil || len(*r.Channels) != 3 {
		t.Errorf("the declaration was not kept: %#v", r.Channels)
	}

	l.fail = fmt.Errorf("@sim/done: %w", tools.ErrChannelListenLimit)
	res = f.mustOK(t, ctx, `{"op":"channels","name":"sim","channels":`+simChannels+`}`)
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Error, tools.ErrChannelListenLimit.Error()) {
		t.Errorf("listening_error = %q, want the listen bound's own text", out.Error)
	}
}

// movedStore reads every row by name as held by worker: the run's
// workspace as if it sat on another worker.
type movedStore struct {
	store.Store
	worker string
}

func (s movedStore) WorkspaceGetByName(ctx context.Context, tenantID, runID, name string) (store.WorkspaceRow, error) {
	r, err := s.Store.WorkspaceGetByName(ctx, tenantID, runID, name)
	r.WorkerID = s.worker
	return r, err
}

// A repeated open with channels on a workspace whose worker gives no link
// is refused no_link, and the answer does not send the model to
// op=channels, which would be refused the same way: it says to release and
// open again.
func TestWorkspaceChannels_ARepeatedOpenOnAWorkerWithoutTheLink(t *testing.T) {
	f := linkFixture(t, 0)
	ctx := f.runCtx(t, "alice", "", wsLinked)
	f.mustOK(t, ctx, `{"op":"open","name":"sim"}`)
	f.tool.Manager = lifecycle.New(f.h.D, movedStore{f.st, f.h.AttachBareWorker("nolink", nil)}, lifecycle.Limits{MaxPerRun: 4}, nil)
	res := f.call(t, ctx, `{"op":"open","name":"sim","channels":{"done":{"from":"app"}}}`)
	if refusalClass(res) != "no_link" || !strings.Contains(res.Text, "is open") || !strings.Contains(res.Text, "release") || strings.Contains(res.Text, "op=channels") {
		t.Errorf("answer = %s, want no_link saying it is open and to release it, not op=channels", res.Text)
	}
	if res := f.call(t, ctx, `{"op":"channels","name":"sim","channels":{"done":{"from":"app"}}}`); refusalClass(res) != "no_link" {
		t.Errorf("op=channels = %s, want no_link", res.Text)
	}
}
