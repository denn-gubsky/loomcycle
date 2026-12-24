package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// Surface is the FluidUI tool (RFC HM §3, Amendment 2): it opens a page the
// runtime draws from the agent's UI tree, changes the tree with render and
// patch, and reads what the person's inputs hold. What the person does
// reaches the run as workspace channel messages (RFC HL), published by the
// core as the person's: a waking event on <workspace>/events, any other on
// <workspace>/input.
//
// A surface is an exposure of the workspace that the core serves whole: the
// page from the binary, the tree from the store (D7), the person's events
// into the workspace's three declared channels (events, input, state). The
// tool is the only writer of the tree; nothing runs in the workspace.
type Surface struct {
	// Workspace is the Workspace tool, whose manager and link settings the
	// surface's workspace is reached through.
	Workspace *Workspace
	// Store keeps the tree on the exposure and reads the state channel.
	Store SurfaceStore
	// Config is workspace.surface, resolved.
	Config config.WorkspaceSurfaceConfig
	// Channels resolves the channel a feed reads with the run's authority
	// (RFC HR §3.4); nil refuses feeds.
	Channels SurfaceFeedChannels
	// Bus wakes the feed runner when a surface's feeds change; nil leaves
	// it to its next scan.
	Bus SurfaceWaker
	// FeedTools reaches the MCP tools an mcp feed calls (RFC HR §3.5); nil
	// refuses mcp feeds.
	FeedTools SurfaceFeedTools

	// Snapshotter draws a snapshot (RFC IE §4.2); nil is the workspace
	// manager. Tests stand in for it.
	Snapshotter SurfaceSnapshotter

	// Actor checks and publishes an agent member's act through the core's
	// intake (RFC IH §6.10): the HTTP server. nil refuses op=act.
	Actor SurfaceAgentActor

	// Effects plays op=effect on the surface's open pages (RFC IR §11); nil
	// reaches none.
	Effects SurfaceEffects

	// Docs reads a document's image asset for a tree that names one, and
	// Media keeps what is pinned (RFC IR §4.2). nil Media refuses store
	// sources.
	Docs  *Document
	Media SurfaceMediaStore
	// Memory runs the query a table takes its rows from (RFC IR §4.10).
	Memory *Memory

	// awaitPoll and awaitRecheck are op=await's read and admission
	// intervals; zero is the defaults. Tests shorten them.
	awaitPoll, awaitRecheck time.Duration

	// posts bounds each surface's posts from its workspace's programs
	// (RFC HR §3.6), on this replica.
	posts postRate
	// postNow is the clock of posts; nil is time.Now. Tests hold it still.
	postNow func() time.Time
	// plays bounds each surface's op=effect, on this replica.
	plays postRate
	// shots bounds each run's snapshots (RFC IE §4.7), on this replica.
	shots shotRate
	// awaits bounds each run's concurrent op=await (RFC IH §6.10), on this
	// replica.
	awaits awaitSlots
}

// SurfaceEffects plays effects on a surface's open pages and says how many
// took them.
type SurfaceEffects interface {
	Send(ctx context.Context, t fluid.Tree, p fluideffects.Play) int
}

// SurfaceStore is what the Surface tool reads and writes in the store.
type SurfaceStore interface {
	WorkspaceExposureListByWorkspace(ctx context.Context, tenantID, workspaceID string) ([]store.WorkspaceExposure, error)
	WorkspaceExposurePresenceList(ctx context.Context, tenantID, id string, since time.Time) ([]store.WorkspaceExposurePresence, error)
	WorkspaceExposureSetTree(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
	WorkspaceExposureSetData(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
	WorkspaceExposureSetFeeds(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
	WorkspaceExposureSetDesign(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
	ChannelPeek(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, error)
}

func (s *Surface) Name() string { return "Surface" }

func (s *Surface) Description() string {
	return "Show the person a FluidUI surface: a page the runtime draws from your UI tree, which you change while they use it. " +
		"op=open starts one on a workspace you opened (a tree to show at once is optional); render replaces the tree, patch changes it, " +
		"data changes the surface's data model without resending the tree, " +
		"feeds sets where the core keeps it filled from with no turn of yours (a channel's messages: from webhooks, schedules, other agents; a route of the workspace or an MCP tool your author listed as a feed tool, polled while the page is open), " +
		"state reads what the person's inputs hold and their device (host: color_scheme, locale, width, height, reduced_motion, visible), and with with_data the data model, close ends it. " +
		"The page's look is a design system you choose: designs lists the built-ins (loom, paper, slate, bloom, mono, clear) and their themes; " +
		"open and render take design {system, overrides?, theme?, blend_host?}, op=design replaces it and op=theme switches only the theme (auto follows the person's light or dark), " +
		"each without resending the tree; values are typed tokens checked by the runtime, and a colour pair under readable contrast is refused. " +
		"A node is {id, type, ...props, children?, on?, bind?, from?}; from maps a prop to a JSON Pointer into the data model, so the page redraws it when the data changes " +
		"(live-data types stat, gauge, clock, chart, table and map; a chart's series and a map's trail name their points by pointer; open and render take an initial data object); " +
		"on maps a gesture to {event, wake, then?, exclusive?, claim?, effects?, share?}, then being patch ops the runtime applies at once when the event fires; on a shared surface, visible_to on a node shows it only to some people, exclusive refuses a gesture on a node changed since the person saw it, and claim lets only the first person take it. What the person does reaches you as messages on <workspace>/events (wake: true, " +
		"which brings you back while you wait) and <workspace>/input (the rest, delivered with your next turn); only values your tree " +
		"leaves room for get through. effect draws the eye to a node, or plays a sound or lottie node, once on the open pages. snapshot draws the surface as stored in a headless browser and returns its picture and what the page noticed (clipped text, overflow, a picture that did not load), changing nothing. " +
		"Help topic Surface for the node types, and for custom components (type x-<name>, drawn by your file components/<name>.js)."
}

func (s *Surface) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"op":             {"type": "string", "enum": ["open","render","patch","data","feeds","state","close","design","theme","designs","snapshot","share","unshare","persist","adopt","act","await","effect"]},
			"workspace":      {"type": "string", "description": "The workspace (open it first with Workspace op=open). Every op but designs, act and await needs it, and state without surface."},
			"surface":        {"type": "string", "description": "state, act, await: the exposure id of a surface another run opened, which you join as an agent member (workspace.surface_join): one your user is a member of, or one whose agent added your run. You act as an agent for your user, never as them, at no more than their role."},
			"node":           {"type": "string", "description": "act: the node you act on, by id, as op=state with surface shows it."},
			"value":          {"description": "act: the value the gesture sends, as a person's would (a choice's value, an input's text)."},
			"seen_rev":       {"type": "integer", "description": "act: the revision you read the node at (op=state's rev); a node marked exclusive changed since is refused."},
			"after_view":     {"type": "string", "description": "await: the view op=state or op=await with surface last answered; return once what you see differs from it (default: what you see now). A change hidden from you never differs."},
			"effects":        {"type": "array", "items": {"type": "object"}, "description": "effect: 1 to 8 of {motion: <node id>, attention: pulse|shake|glow, delay_ms?} or {sound: <id of a sound node>, volume?, delay_ms?} or {lottie: <id of a lottie node>, segment?, loop?, speed?, delay_ms?} or {lottie, stop: true}, played once now on the pages open on the surface; nothing is stored. Answers delivered, how many pages took them."},
			"to":             {"type": "array", "items": {"type": "string"}, "description": "effect: only these people's pages, named as in visible_to (owner, participants, viewers, user:<id>, group:<id>); default everyone who sees the nodes."},
			"timeout_s":      {"type": "integer", "description": "await: how long to wait, at most 600 seconds (default 60)."},
			"as":             {"type": "object", "description": "snapshot: draw what one person sees on a shared surface: {role: owner|participant|viewer} or {member: <user id>} (a user who holds a role on it); nodes whose visible_to leaves them out are not drawn."},
			"presence_events": {"type": "boolean", "description": "open, share: also tell you on <workspace>/input, with no wake, when a member comes or goes (at most once a minute each); false stops it. op=state with_members says who is here either way."},
			"title":          {"type": "string", "description": "open: the page's title, one line."},
			"kind":           {"type": "string", "enum": ["page","panel"], "description": "open: a page (the default) or a panel beside the chat."},
			"idle_timeout_s": {"type": "integer", "description": "open: the page's own idle timeout."},
			"tree":           {"type": "object", "description": "open, render: the UI tree's root node. snapshot: draw this tree instead of the surface as stored; nothing of it is stored, and the workspace need show no surface."},
			"ops":            {"type": "array", "items": {"type": "object"}, "description": "patch: [{op: replace|update|insert|remove, id, node?, props?, parent?, index?}]. data: [{op: set|append|remove, path, value?, max?}], path a JSON Pointer such as /weather/kyiv/temp; append adds to an array and keeps its newest max (at most 1000); all apply or none."},
			"base_rev":       {"type": "integer", "description": "patch: the tree's revision the patch was written against; data: the data model's revision. Refused when it has moved on."},
			"data":           {"type": "object", "description": "open, render: the data model's values, which nodes bind to with from. A render without data keeps the data as it is. snapshot, with tree: the values the given tree draws with."},
			"with_data":      {"type": "boolean", "description": "state, await: also return the data model, fenced as untrusted."},
			"feeds":          {"type": "object", "description": "open, feeds: names to feeds the core runs, replacing the set ({} removes them). A feed is {channel, pick, into, append?, stale_after_s?, replay?}: each message on the channel (one you may read) has pick (a pointer, or names to pointers) read from it and written at into; append {from, into, max} adds {t, v} to an array. Or {route, path, every_s, pick, into, append?, stale_after_s?}: a GET of path under a route the workspace holds, JSON only, every every_s seconds (at least 10) while the page is open. Or {mcp: {server, tool, args?}, every_s, pick, into, ...}: a tool your definition lists in workspace.feed_tools, called with args every every_s seconds while the page is open; its structured content (or its text as JSON) is what pick reads. Or {document: {scope, chunk_id}, every_s, pick, into, ...}: a chunk as Document op=get_chunk answers it (pick /body). Or {sql: {scope, query}, every_s, pick, into, ...}: a read-only SQL Memory query, answering {rows: [{column: value}], more} (pick /rows). The status of each is at /_feeds/<name>."},
			"transition":     {"description": "render, patch: morph (default), fade, slide or none, or {kind, ms}."},
			"design":         {"type": "object", "description": "open, render, design: {system, overrides?, theme?, blend_host?}. system is a built-in (op=designs lists them); overrides is a partial design merged over it (type, space, shape, motion, density, components, themes; a new theme needs a scheme); theme is one of its themes or auto (the default follows the person's light or dark); blend_host keeps the client's own colours and fonts. A render without design keeps the design. snapshot, with tree: the design the given tree draws in."},
			"theme":          {"type": "string", "description": "theme: a theme of the surface's design, or auto. snapshot: draw in this theme without changing the surface."},
			"width":          {"type": "integer", "description": "snapshot: the viewport's width in CSS pixels, at most 1920 (default 1280)."},
			"height":         {"type": "integer", "description": "snapshot: the viewport's height in CSS pixels, at most 1080 (default 800)."},
			"scale":          {"type": "integer", "enum": [1, 2], "description": "snapshot: the device pixel ratio (default 1)."},
			"full_height":    {"type": "boolean", "description": "snapshot: draw the whole page, up to the operator's max_height_px, instead of one viewport."},
			"color_scheme":   {"type": "string", "enum": ["light","dark"], "description": "snapshot: what an auto theme resolves against (default light)."},
			"locale":         {"type": "string", "description": "snapshot: the host locale to draw with (default the person's last, else en)."},
			"to_model":       {"type": "boolean", "description": "snapshot: return the picture to you (default true); false returns only its size, hash and notices."},
			"store":          {"type": "object", "description": "snapshot: {document: {scope, chunk_id}} also writes the final picture, full size, as that chunk's image asset, as Document op=set_asset from this run would (the Document grant, scope, rules, size cap and hooks apply). A refused store fails the store, not the picture: the result carries store_error."},
			"actions":        {"type": "array", "items": {"type": "object"}, "description": "snapshot: up to 20 steps taken on the page before the picture, as a person would: {tap: node}, {type: {node, text}}, {clear: node}, {select: {node, value}} (an option of a choices node), {key: Enter|Tab|Escape|ArrowUp|ArrowDown|ArrowLeft|ArrowRight|Space}, {wait_ms: n} (at most 2000), {shot: true} (a picture now too, at most 4). Nothing is published: the result returns the events the page would have sent, checked as the runtime checks them."},
			"base_design_rev": {"type": "integer", "description": "design, theme: the design's revision the change was made against. Refused when it has moved on."},
			"name":           {"type": "string", "description": "designs: one built-in system to return whole, to read before overriding it. act: the event the node's on entry names, as its gesture sends it."},
			"members":        {"type": "array", "items": {"type": "object"}, "description": "share: users and groups of your user's tenant to add, each {kind: user|group|run, id, role: viewer|participant, expires_at?}; a viewer sees the page, a participant also acts on it, and each opens it with their own sign-in; a run (a live run of your tenant by its run id, or a sub-agent you spawned by its agent_id) joins as an agent member that acts through Surface op=act and ends with either run. unshare: the entries to remove, each {kind, id}. Needs workspace.surface_share."},
			"with_feeds":     {"type": "boolean", "description": "share: share a surface that has feeds anyway; its members then see what the feeds fetch with your user's credentials. Refused unless the operator allows it."},
			"all":            {"type": "boolean", "description": "unshare: remove every member."},
			"with_members":   {"type": "boolean", "description": "state: also return the surface's members, and each named user's own input and device, fenced as untrusted; and people: who has the page open now or had it lately (present, last_seen), by subject."},
			"persist":        {"type": "boolean", "description": "open: keep the surface past this run, on a durable workspace: at the run's end it parks, served to its people as last drawn, until a later run of this agent and user opens the workspace and adopts it. Needs workspace.surface_persist and durable."},
			"on_event":       {"type": "string", "enum": ["queue", "start"], "description": "open with persist, persist: what a person's event does while the surface is parked; queue (the default) keeps it for the run that adopts it; start also starts one run of this agent as your user, with a fixed prompt to open the workspace and adopt it (one at a time, a few an hour, within your user's budget; a viewer never starts one)."},
			"off":            {"type": "boolean", "description": "persist: take persistence back; the surface then closes with this run."}
		},
		"required": ["op"]
	}`)
}

type surfaceInput struct {
	Op           string          `json:"op"`
	Workspace    string          `json:"workspace"`
	Title        string          `json:"title"`
	Kind         string          `json:"kind"`
	IdleTimeoutS int             `json:"idle_timeout_s"`
	Tree         json.RawMessage `json:"tree"`
	Ops          json.RawMessage `json:"ops"`
	BaseRev      *int            `json:"base_rev"`
	Transition   json.RawMessage `json:"transition"`
	Data         json.RawMessage `json:"data"`
	WithData     bool            `json:"with_data"`
	Feeds        json.RawMessage `json:"feeds"`
	// Design, Theme, BaseDesignRev and Name are RFC HM Amendment 4's.
	Design        json.RawMessage `json:"design"`
	Theme         string          `json:"theme"`
	BaseDesignRev *int            `json:"base_design_rev"`
	Name          string          `json:"name"`
	// Width, Height, Scale, FullHeight, ColorScheme, Locale and ToModel are
	// a snapshot's (RFC IE §4.1); Theme is its too.
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Scale       int    `json:"scale"`
	FullHeight  bool   `json:"full_height"`
	ColorScheme string `json:"color_scheme"`
	Locale      string `json:"locale"`
	ToModel     *bool  `json:"to_model"`
	// Actions are a snapshot's steps on the page (RFC IE §4.9).
	Actions json.RawMessage `json:"actions"`
	// Store names the Document chunk a snapshot's picture is written to
	// (RFC IE §4.5).
	Store json.RawMessage `json:"store"`
	// Members, WithFeeds, All and WithMembers are RFC IH's: share and
	// unshare a surface, and read its members with op=state.
	Members     json.RawMessage `json:"members"`
	WithFeeds   bool            `json:"with_feeds"`
	All         bool            `json:"all"`
	WithMembers bool            `json:"with_members"`
	// Persist, OnEvent and Off are RFC IH §6.13's: a surface that outlives
	// its run.
	Persist bool   `json:"persist"`
	OnEvent string `json:"on_event"`
	Off     bool   `json:"off"`
	// Surface, Node, Value, SeenRev, AfterView and TimeoutS are an agent
	// member's (RFC IH §6.10): the surface it joins, and its act and wait.
	Surface   string          `json:"surface"`
	Node      string          `json:"node"`
	Value     json.RawMessage `json:"value"`
	SeenRev   *int            `json:"seen_rev"`
	AfterView string          `json:"after_view"`
	TimeoutS  *int            `json:"timeout_s"`
	// As is a snapshot's person (RFC IH D18); PresenceEvents open's and
	// share's opt-in to presence notices (§6.8).
	As             json.RawMessage `json:"as"`
	PresenceEvents *bool           `json:"presence_events"`
	// Effects and To are op=effect's (RFC IR §11).
	Effects json.RawMessage `json:"effects"`
	To      []string        `json:"to"`
}

// surfaceOpArgs lists the arguments each op takes beside op and workspace.
var surfaceOpArgs = map[string][]string{
	"open":   {"title", "kind", "idle_timeout_s", "tree", "transition", "data", "feeds", "design", "persist", "on_event", "presence_events"},
	"render": {"tree", "transition", "data", "design"},
	"patch":  {"ops", "base_rev", "transition"},
	"data":   {"ops", "base_rev"},
	"feeds":  {"feeds"},
	"state":  {"with_data", "with_members", "surface"},
	"close":  nil,
	// RFC IH: other people of the user's tenant as the surface's members.
	"share":   {"members", "with_feeds", "presence_events"},
	"unshare": {"members", "all"},
	// RFC IH §6.13: a surface that outlives its run, and its adoption.
	"persist": {"on_event", "off"},
	"adopt":   nil,
	// RFC IH §6.10: an agent member of a surface another run opened.
	"act":   {"surface", "node", "name", "value", "seen_rev"},
	"await": {"surface", "after_view", "timeout_s", "with_data"},
	// RFC IR §11: effects played once on the open pages.
	"effect": {"effects", "to"},
	// RFC HM Amendment 4: a design and its theme, and the built-ins.
	"design":  {"design", "base_design_rev"},
	"theme":   {"theme", "base_design_rev"},
	"designs": {"name"},
	// RFC IE: a picture of the surface, drawn in the workspace's browser.
	// tree, data and design draw a tree the call gives (§4.10).
	"snapshot": {"width", "height", "scale", "full_height", "theme", "color_scheme", "locale", "to_model", "actions", "store", "tree", "data", "design", "as"},
}

func decodeSurfaceInput(raw json.RawMessage) (surfaceInput, error) {
	var in surfaceInput
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid input: %v", err)
	}
	takes, ok := surfaceOpArgs[in.Op]
	if !ok {
		return in, fmt.Errorf("op must be open, render, patch, data, feeds, state, close, design, theme, designs, snapshot, share, unshare, persist, adopt, act, await or effect")
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	for k := range fields {
		if k == "op" || k == "workspace" {
			continue
		}
		found := false
		for _, t := range takes {
			found = found || t == k
		}
		if !found {
			return in, fmt.Errorf("%s does not take %s", in.Op, k)
		}
	}
	return in, checkSurfaceTarget(in)
}

func (s *Surface) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	in, err := decodeSurfaceInput(raw)
	if err != nil {
		return workspaceRefusal("invalid_argument", err.Error()), nil
	}
	pol := tools.PolicyOf(ctx).Workspace
	if agentMemberOp(in) {
		// An agent member of a surface another run opened (RFC IH §6.10):
		// its own grant, workspace.surface_join, and one gate.
		return s.agentOp(ctx, pol, in), nil
	}
	if !pol.Surface {
		return workspaceRefusal("not_granted", "this agent's workspace grant does not allow surfaces (workspace.surface)"), nil
	}
	if !s.Config.Enabled {
		return workspaceRefusal("surface_off", "this runtime does not let agents open surfaces (workspace.surface.enabled is off)"), nil
	}
	// The designs are the binary's and the run tenant's stored ones: listing
	// them needs no workspace and no surface.
	if in.Op == "designs" {
		return s.designs(ctx, in.Name), nil
	}
	if s.Workspace == nil || s.Workspace.Manager == nil {
		return workspaceRefusal("workspaces_off", "this runtime serves no workspaces (workspace.mode is off)"), nil
	}
	if tools.RunID(ctx) == "" {
		return workspaceRefusal("no_run", "a surface belongs to a run, and this call has none"), nil
	}
	ident := tools.RunIdentity(ctx)
	owner := lifecycle.Owner{TenantID: ident.TenantID, UserID: ident.UserID, RunID: tools.RunID(ctx), AgentID: ident.AgentID, RootRunID: ident.RootRunID,
		// In a run, its own operator-key bit was computed under the gate at
		// its start; the gate here governs only a principal's side.
		Starter: tools.SurfaceStarter(ctx, false)}
	if _, _, shared := lifecycle.SplitShared(in.Workspace); shared {
		return workspaceRefusal("not_granted", "a surface opens on a workspace of your own run, not a shared one"), nil
	}
	row, err := s.Workspace.Manager.Get(ctx, owner, in.Workspace)
	if err != nil {
		return workspaceError(err, in.Workspace), nil
	}
	if in.Op == "open" {
		return s.open(ctx, owner, pol, row, in), nil
	}
	if in.Op == "adopt" {
		return s.adopt(ctx, owner, pol, row), nil
	}
	if in.Op == "snapshot" && len(in.Tree) > 0 {
		// A tree given as data (RFC IE §4.10): the workspace need show no
		// surface, and its own is not read. The switch is read first: the
		// given tree's pictures are pinned, which a refused snapshot must
		// not leave behind.
		if !s.Config.Snapshot.Enabled {
			return workspaceRefusal("snapshot_off", "this runtime does not let agents take snapshots of surfaces (workspace.surface.snapshot.enabled is off)"), nil
		}
		src, refusal, ok := s.givenSnapshotSource(ctx, in)
		if !ok {
			return refusal, nil
		}
		return s.snapshot(ctx, owner, row, src, in), nil
	}
	if in.Op == "snapshot" && (len(in.Data) > 0 || len(in.Design) > 0) {
		return workspaceRefusal("invalid_argument", "snapshot takes data and design only with tree; to draw the surface as stored, give none of them"), nil
	}
	cur, exp, refusal, ok := s.current(ctx, row)
	if !ok {
		return refusal, nil
	}
	switch in.Op {
	case "render", "patch":
		return s.change(ctx, row, exp, cur, in), nil
	case "data":
		return s.data(ctx, row, exp, in), nil
	case "feeds":
		return s.feeds(ctx, row, exp, in.Feeds), nil
	case "state":
		out := s.state(ctx, row, exp, cur, in.WithData)
		if in.WithMembers && !out.IsError {
			return s.withMembers(ctx, row, exp, out), nil
		}
		return out, nil
	case "effect":
		return s.effect(ctx, row, exp, cur, in), nil
	case "share":
		return s.share(ctx, owner, pol, row, exp, in), nil
	case "unshare":
		return s.unshare(ctx, owner, row, exp, in), nil
	case "persist":
		return s.persist(ctx, owner, pol, row, exp, in), nil
	case "design":
		return s.design(ctx, row, exp, in), nil
	case "theme":
		return s.theme(ctx, row, exp, in), nil
	case "snapshot":
		src, refusal, ok := storedSnapshotSource(exp, cur)
		if !ok {
			return refusal, nil
		}
		return s.snapshot(ctx, owner, row, src, in), nil
	default:
		return s.close(ctx, owner, row, exp), nil
	}
}

func (s *Surface) limits() fluid.Limits {
	return fluid.Limits{MaxNodes: s.Config.MaxNodes, MaxTreeBytes: s.Config.MaxTreeBytes}
}

// surfacePort is the port a surface's exposure records. The core serves the
// surface itself and never dials it (RFC HM Amendment 2); a workspace may
// not expose a server of its own on it while it shows a surface.
const surfacePort = 8790

// surfaceChannels is the declaration a surface adds to its workspace's: the
// channels the core publishes the person's events and input on.
func surfaceChannels() map[string]store.WorkspaceChannel { return workspacelink.SurfaceChannels() }

// liveSurface is the workspace's live exposure that shows a surface.
func (s *Surface) liveSurface(ctx context.Context, row store.WorkspaceRow) (store.WorkspaceExposure, bool, error) {
	live, err := s.Store.WorkspaceExposureListByWorkspace(ctx, row.TenantID, row.ID)
	if err != nil {
		return store.WorkspaceExposure{}, false, err
	}
	for _, e := range live {
		if e.FluidTree != nil {
			return e, true, nil
		}
	}
	return store.WorkspaceExposure{}, false, nil
}

// current reads the surface the workspace shows, and its tree.
func (s *Surface) current(ctx context.Context, row store.WorkspaceRow) (fluid.Tree, store.WorkspaceExposure, tools.Result, bool) {
	exp, ok, err := s.liveSurface(ctx, row)
	if err != nil {
		return fluid.Tree{}, exp, workspaceError(err, row.Name), false
	}
	if !ok {
		return fluid.Tree{}, exp, workspaceRefusal("not_found", fmt.Sprintf("workspace %q shows no surface: open one first", row.Name)), false
	}
	if exp.Parked() {
		// A run of the user that opened the durable workspace, but has not
		// adopted its parked surface (or may not: another agent's), neither
		// changes nor closes it (RFC IH §6.13.3).
		return fluid.Tree{}, exp, persistRefusal(lifecycle.ErrSurfaceParked, row.Name), false
	}
	tree, err := fluid.ParseTree([]byte(*exp.FluidTree))
	if err != nil {
		return fluid.Tree{}, exp, workspaceRefusal("internal", "the surface's stored tree is unreadable: "+err.Error()), false
	}
	return tree, exp, tools.Result{}, true
}

// open starts a surface on the run's own workspace: its channels declared
// beside the workspace's own, its page exposed, the first tree stored.
func (s *Surface) open(ctx context.Context, owner lifecycle.Owner, pol tools.WorkspacePolicyValue, row store.WorkspaceRow, in surfaceInput) tools.Result {
	var missing []string
	if !pol.Link {
		missing = append(missing, "link")
	}
	if !pol.Expose {
		missing = append(missing, "expose")
	}
	if len(missing) > 0 {
		return workspaceRefusal("not_granted", "opening a surface declares channels and exposes its page; this agent's workspace grant lacks "+strings.Join(missing, ", "))
	}
	if !s.Workspace.Link.Enabled {
		return workspaceRefusal("link_off", "a surface talks to you through workspace channels, and workspace.link.enabled is off")
	}
	if !s.Workspace.Manager.ExposeEnabled() {
		return workspaceRefusal("expose_off", "a surface is a page shown to your user, and workspace.expose.enabled is off")
	}
	port := surfacePort
	if cur, ok, err := s.liveSurface(ctx, row); err != nil {
		return workspaceError(err, row.Name)
	} else if ok && cur.Parked() {
		return workspaceRefusal("exists", fmt.Sprintf("workspace %q keeps a parked surface: adopt it with op=adopt (a run of the agent that kept it), or let its owner close it", row.Name))
	} else if ok {
		return workspaceRefusal("exists", fmt.Sprintf("workspace %q shows a surface already: render or patch it, or close it first", row.Name))
	}
	if refusal, ok := s.checkPersistOpen(owner, pol, row, in); !ok {
		return refusal
	}
	if in.PresenceEvents != nil && *in.PresenceEvents && !s.Workspace.Manager.SharingLimits().Enabled {
		return workspaceRefusal("sharing_off", lifecycle.ErrSharingOff.Error())
	}
	// The first tree is checked before anything starts.
	first, rows := fluid.Tree{}, storeRows{}
	if len(in.Tree) > 0 {
		_, next, refusal, ok := s.command(fluid.Tree{}, fluid.KindRender, in.Tree, nil, nil, in.Transition)
		if !ok {
			return refusal
		}
		if refusal, ok := s.pin(ctx, row.TenantID, fluid.Tree{}, next); !ok {
			return refusal
		}
		if rows, refusal, ok = s.readRows(ctx, fluid.Tree{}, next, fluid.Data{}); !ok {
			return refusal
		}
		first = next
	}
	var data *fluid.Data
	if len(in.Data) > 0 || len(rows.ops) > 0 {
		d, refusal, ok := s.nextData(fluid.Data{}, in.Data, rows)
		if !ok {
			return refusal
		}
		data = &d
	}
	var design *fluid.DesignState
	if len(in.Design) > 0 {
		d, refusal, ok := s.newDesign(ctx, in.Design)
		if !ok {
			return refusal
		}
		design = &d
	}
	if err := fluid.CheckThemeSwitches(first, design); err != nil {
		return designRefusal(err)
	}
	var feeds map[string]fluid.StoredFeed
	if len(in.Feeds) > 0 {
		f, refusal, ok := s.prepareFeeds(ctx, row, in.Feeds)
		if !ok {
			return refusal
		}
		feeds = f
	}
	// A name the workspace declares itself is refused before anything
	// starts, so no rollback has the workspace's own channel to keep.
	if refusal, ok := surfaceConflict(row); !ok {
		return refusal
	}
	// The page and its tree come first, the channels after: the link
	// refuses a program on a surface's channels from the moment the
	// exposure holds a tree, so no channel of the surface is ever declared
	// without that refusal standing.
	e, err := s.Workspace.Manager.Expose(ctx, owner, row.Name, port, in.Title, in.Kind, in.IdleTimeoutS)
	if err != nil {
		return s.exposeRefusal(err, row.Name, port)
	}
	stored, _ := json.Marshal(first)
	text := string(stored)
	if ok, err := s.setTree(ctx, row.TenantID, e.ID, nil, fluid.Tree{}, first, text); err != nil || !ok {
		s.withdraw(ctx, owner, row, e.ID, &text)
		return workspaceRefusal("internal", "the surface's tree could not be kept")
	}
	dataRev := 0
	if data != nil {
		stored, _ := json.Marshal(*data)
		dtext := string(stored)
		if ok, err := s.Store.WorkspaceExposureSetData(ctx, row.TenantID, e.ID, nil, &dtext); err != nil || !ok {
			s.withdraw(ctx, owner, row, e.ID, &text)
			return workspaceRefusal("internal", "the surface's data could not be kept")
		}
		dataRev = data.Rev
	}
	if len(feeds) > 0 {
		if _, refusal, ok := s.writeFeeds(ctx, row, e, feeds); !ok {
			s.withdraw(ctx, owner, row, e.ID, &text)
			return refusal
		}
	}
	designRev := 0
	if design != nil {
		stored, _ := json.Marshal(*design)
		dtext := string(stored)
		if ok, err := s.Store.WorkspaceExposureSetDesign(ctx, row.TenantID, e.ID, nil, &dtext); err != nil || !ok {
			s.withdraw(ctx, owner, row, e.ID, &text)
			return workspaceRefusal("internal", "the surface's design could not be kept")
		}
		designRev = design.Rev
	}
	row, refusal, ok := s.declare(ctx, row)
	if !ok {
		s.withdraw(ctx, owner, row, e.ID, &text)
		return refusal
	}
	onEvent := ""
	if in.Persist {
		e.FluidTree = &text
		kept, err := s.Workspace.Manager.PersistSurface(ctx, owner, row, e, tools.AgentName(ctx), in.OnEvent, false)
		if err != nil {
			// The channels are declared by now: the page closes with its
			// tree still set, so its close drops them first, never leaving
			// them declared with no tree behind them (withdraw clears the
			// tree first, for a refusal before the declaration).
			if _, uerr := s.Workspace.Manager.Unexpose(ctx, owner, row.Name, port); uerr != nil {
				slog.WarnContext(ctx, "surface: cannot close a refused persistent surface's page", "exposure_id", e.ID, "err", uerr)
			}
			return persistRefusal(err, row.Name)
		}
		rec, _ := store.ParsePersist(kept.Persist)
		onEvent = rec.OnEvent
	}
	ev := surfaceOpened(row.Name, e.ID, e.Title, e.Kind, s.Workspace.Manager.ExposureIdleTimeout(e))
	ev.Surface.Fluid = fluid.Version
	tools.EventEmitter(ctx)(ev)
	out := map[string]any{"workspace": row.Name, "exposure_id": e.ID, "base_path": lifecycle.ExposurePrefix(e.ID), "rev": first.Rev, "data_rev": dataRev}
	if design != nil {
		out["design_rev"], out["theme"] = designRev, design.Theme
	}
	if rows.read != nil {
		out["rows"] = rows.read
	}
	if len(feeds) > 0 {
		out["feeds"] = feedNames(feeds)
		s.wakeFeeds(e.ID)
	}
	if in.Persist {
		out["persist"], out["on_event"] = true, onEvent
	}
	if in.PresenceEvents != nil && *in.PresenceEvents {
		// The page is open by now: a flag that could not be kept is said,
		// not a reason to close it (RFC IH §6.8: presence is a hint).
		_, ok := s.setPresenceEvents(ctx, row, e, true)
		out["presence_events"] = ok
	}
	s.Workspace.declared(ctx, row, out)
	return workspaceOK(out)
}

// withdraw undoes a refused open: the page's tree is cleared first, so its
// close is a plain page's and drops no channel by a surface's name (any
// such name declared is the workspace's own, not this surface's). A tree
// that cannot be cleared still closes: the page must not stay half open.
func (s *Surface) withdraw(ctx context.Context, owner lifecycle.Owner, row store.WorkspaceRow, id string, tree *string) {
	if _, err := s.Store.WorkspaceExposureSetTree(ctx, row.TenantID, id, tree, nil); err != nil {
		slog.WarnContext(ctx, "surface: cannot clear a refused surface's tree", "exposure_id", id, "err", err)
	}
	if _, err := s.Workspace.Manager.Unexpose(ctx, owner, row.Name, surfacePort); err != nil {
		slog.WarnContext(ctx, "surface: cannot close a refused surface's page", "exposure_id", id, "err", err)
	}
}

// surfaceConflict refuses a workspace that declares a channel of its own
// under one of a surface's names: it is not overwritten.
func surfaceConflict(row store.WorkspaceRow) (tools.Result, bool) {
	if row.Channels == nil {
		return tools.Result{}, true
	}
	for _, name := range fluid.Channels {
		if _, taken := (*row.Channels)[name]; taken {
			return workspaceRefusal("conflict", fmt.Sprintf("workspace %q declares a channel %q of its own, which a surface uses: rename it with Workspace op=channels", row.Name, name)), false
		}
	}
	return tools.Result{}, true
}

// declare adds the surface's channels to the workspace's declaration. A
// channel the workspace declares itself under one of those names is a
// conflict, not overwritten.
func (s *Surface) declare(ctx context.Context, row store.WorkspaceRow) (store.WorkspaceRow, tools.Result, bool) {
	if refusal, ok := surfaceConflict(row); !ok {
		return row, refusal, false
	}
	decl := store.WorkspaceChannels{}
	if row.Channels != nil {
		for k, v := range *row.Channels {
			decl[k] = v
		}
	}
	for name, ch := range surfaceChannels() {
		decl[name] = ch
	}
	raw, _ := json.Marshal(decl)
	parsed, refusal, ok := s.Workspace.parseChannels(raw)
	if !ok {
		return row, refusal, false
	}
	next, err := s.Workspace.Manager.SetChannels(ctx, row, parsed)
	if err != nil {
		return row, workspaceError(err, row.Name), false
	}
	return next, tools.Result{}, true
}

func (s *Surface) exposeRefusal(err error, name string, port int) tools.Result {
	switch {
	case errors.Is(err, lifecycle.ErrExposeOff):
		return workspaceRefusal("expose_off", err.Error())
	case errors.Is(err, lifecycle.ErrExposureLimit):
		return workspaceRefusal("limit", err.Error())
	case errors.Is(err, lifecycle.ErrPortExposed):
		return workspaceRefusal("exists", fmt.Sprintf("workspace %q exposes port %d, which a surface uses: unexpose it first", name, port))
	case errors.Is(err, lifecycle.ErrExposeArgument):
		return workspaceRefusal("invalid_argument", err.Error())
	}
	return workspaceError(err, name)
}

// command builds and checks a render or a patch against cur, and returns it
// stamped with the revision it makes, with the tree after it.
func (s *Surface) command(cur fluid.Tree, kind string, tree, ops json.RawMessage, baseRev *int, transition json.RawMessage) (fluid.Command, fluid.Tree, tools.Result, bool) {
	body := map[string]any{"fluid": fluid.Version, "kind": kind}
	switch kind {
	case fluid.KindRender:
		if len(tree) == 0 {
			return fluid.Command{}, cur, workspaceRefusal("invalid_argument", "render needs tree"), false
		}
		body["tree"] = tree
	case fluid.KindPatch:
		if len(ops) == 0 {
			return fluid.Command{}, cur, workspaceRefusal("invalid_argument", "patch needs ops"), false
		}
		body["ops"] = ops
		if baseRev != nil {
			body["base_rev"] = *baseRev
		}
	}
	if len(transition) > 0 {
		body["transition"] = transition
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return fluid.Command{}, cur, workspaceRefusal("invalid_argument", err.Error()), false
	}
	c, err := fluid.ParseCommand(raw)
	if err != nil {
		return fluid.Command{}, cur, workspaceRefusal("invalid_tree", err.Error()), false
	}
	next, err := fluid.Apply(cur, c, s.limits())
	if err != nil {
		return fluid.Command{}, cur, workspaceRefusal("invalid_tree", err.Error()), false
	}
	c.Rev = next.Rev
	return c, next, tools.Result{}, true
}

// change is render and patch: the tree checked and stored by
// compare-and-set. The page follows the stored tree (RFC HM Amendment 2).
//
// A render with data replaces the data model as well (RFC HR §3.1); one
// without leaves it as it is, so values written by op=data survive a new
// layout. The data is checked before the tree is written, so a refused data
// object writes nothing; the tree is written first, so a tree that lost its
// compare-and-set leaves the data as it was too.
func (s *Surface) change(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, cur fluid.Tree, in surfaceInput) tools.Result {
	_, next, refusal, ok := s.command(cur, in.Op, in.Tree, in.Ops, in.BaseRev, in.Transition)
	if !ok {
		return refusal
	}
	if refusal, ok := s.pin(ctx, row.TenantID, cur, next); !ok {
		return refusal
	}
	var kept fluid.Data // what the command leaves of the data
	if len(in.Data) == 0 {
		if kept, refusal, ok = readData(exp); !ok {
			return refusal
		}
	}
	rows, refusal, ok := s.readRows(ctx, cur, next, kept)
	if !ok {
		return refusal
	}
	if len(in.Data) > 0 || len(rows.ops) > 0 {
		if refusal, ok := s.checkRowsFit(exp, in.Data, rows); !ok {
			return refusal
		}
	}
	var design *fluid.DesignState
	if len(in.Design) > 0 {
		d, refusal, ok := s.newDesign(ctx, in.Design)
		if !ok {
			return refusal
		}
		design = &d
	}
	// A theme switch is held to the design the page will draw: the one
	// this command sets, else the stored one (RFC HM Amendment 4, §A4.5).
	drawn := design
	if drawn == nil {
		cur, refusal, ok := readDesign(exp)
		if !ok {
			return refusal
		}
		drawn = cur
	}
	if err := fluid.CheckThemeSwitches(next, drawn); err != nil {
		return designRefusal(err)
	}
	stored, _ := json.Marshal(next)
	text := string(stored)
	if ok, err := s.setTree(ctx, row.TenantID, exp.ID, exp.FluidTree, cur, next, text); err != nil {
		return workspaceError(err, row.Name)
	} else if !ok {
		return workspaceRefusal("conflict", "the surface's tree changed while this command was made: read it again and retry")
	}
	out := map[string]any{"workspace": row.Name, "rev": next.Rev}
	if len(in.Data) > 0 || len(rows.ops) > 0 {
		d, refusal, ok := s.writeData(ctx, row, exp, func(cur fluid.Data) (fluid.Data, tools.Result, bool) {
			still, refusal, ok := s.currentRows(ctx, row, exp.ID, rows)
			if !ok {
				return fluid.Data{}, refusal, false
			}
			return s.nextData(cur, in.Data, still)
		})
		if !ok {
			// The tree is already stored: say so, or the agent would take
			// the whole render as refused and patch against the old rev.
			class, detail := refusalParts(refusal)
			return workspaceRefusal(class, fmt.Sprintf("%s (the tree was rendered at rev %d; the data was not written: send it, and a table's src without read_at, again)", detail, next.Rev))
		}
		out["data_rev"] = d.Rev
		if rows.read != nil {
			out["rows"] = rows.read
		}
	}
	if design != nil {
		d, refusal, ok := s.replaceDesign(ctx, row, exp, *design, nil)
		if !ok {
			class, detail := refusalParts(refusal)
			return workspaceRefusal(class, fmt.Sprintf("%s (the tree was rendered at rev %d; the design was not written)", detail, next.Rev))
		}
		out["design_rev"], out["theme"] = d.Rev, d.Theme
	}
	return workspaceOK(out)
}

// surfaceDataAttempts bounds how often a data write re-reads the surface and
// applies again after losing its compare-and-set (RFC HR, Storage: a losing
// writer re-reads and applies its ops again). Today the agent is the only
// writer, so a loss is a parallel call of its own; the feeds of a later
// phase make it routine.
const surfaceDataAttempts = 4

func (s *Surface) dataOptions(baseRev *int) fluid.DataOptions {
	return fluid.DataOptions{MaxBytes: s.Config.MaxDataBytes, BaseRev: baseRev}
}

// maxDataBytes is the data model's bound as the fluid package holds it.
func (s *Surface) maxDataBytes() int {
	switch b := s.Config.MaxDataBytes; {
	case b <= 0:
		return fluid.DefaultMaxDataBytes
	case b > fluid.MaxMaxDataBytes:
		return fluid.MaxMaxDataBytes
	default:
		return b
	}
}

// newData is the data model an open or a render sets: values at the
// revision after curRev's, so the page sees a replacement as a change even
// when the values are the same.
func (s *Surface) newData(values json.RawMessage, curRev int) (fluid.Data, tools.Result, bool) {
	d, err := fluid.NewData(values, s.dataOptions(nil))
	if err != nil {
		return fluid.Data{}, dataRefusal(err), false
	}
	if curRev > 0 {
		// NewData checked the size at revision 1; a higher one is longer by
		// its digits, so the bound is checked again.
		d.Rev = curRev + 1
		if b, _ := json.Marshal(d); len(b) > s.maxDataBytes() {
			return fluid.Data{}, workspaceRefusal(fluid.DataCodeTooLarge, fmt.Sprintf("the data would be %d bytes, over %d", len(b), s.maxDataBytes())), false
		}
	}
	return d, tools.Result{}, true
}

// dataRefusal answers a data write the fluid package refused under its own
// code (stale_rev, too_large, reserved_path, invalid_pointer, ...), so the
// agent can tell a stale base_rev, worth a re-read, from a write that can
// never apply.
func dataRefusal(err error) tools.Result {
	code := fluid.DataErrorCode(err)
	if code == "" {
		code = "invalid_data"
	}
	return workspaceRefusal(code, strings.TrimPrefix(err.Error(), fluid.ErrInvalid.Error()+": "))
}

// readData is the exposure's data model; none stored is the empty model at
// revision 0.
func readData(exp store.WorkspaceExposure) (fluid.Data, tools.Result, bool) {
	var raw []byte
	if exp.FluidData != nil {
		raw = []byte(*exp.FluidData)
	}
	d, err := fluid.ParseData(raw)
	if err != nil {
		return fluid.Data{}, workspaceRefusal("internal", "the surface's stored data is unreadable: "+err.Error()), false
	}
	return d, tools.Result{}, true
}

// writeData stores what next makes of the surface's current data model, by
// compare-and-set on the text it read. A write that lost re-reads the
// surface and applies again, up to surfaceDataAttempts times, so no writer
// drops another's values; a base_rev then fails as stale_rev.
func (s *Surface) writeData(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, next func(fluid.Data) (fluid.Data, tools.Result, bool)) (fluid.Data, tools.Result, bool) {
	for attempt := 1; ; attempt++ {
		cur, refusal, ok := readData(exp)
		if !ok {
			return fluid.Data{}, refusal, false
		}
		d, refusal, ok := next(cur)
		if !ok {
			return fluid.Data{}, refusal, false
		}
		stored, _ := json.Marshal(d)
		text := string(stored)
		won, err := s.Store.WorkspaceExposureSetData(ctx, row.TenantID, exp.ID, exp.FluidData, &text)
		if err != nil {
			return fluid.Data{}, workspaceError(err, row.Name), false
		}
		if won {
			return d, tools.Result{}, true
		}
		if attempt >= surfaceDataAttempts {
			return fluid.Data{}, workspaceRefusal("conflict", "the surface's data kept changing while this write was made: retry"), false
		}
		again, live, err := s.liveSurface(ctx, row)
		if err != nil {
			return fluid.Data{}, workspaceError(err, row.Name), false
		}
		if !live || again.ID != exp.ID {
			return fluid.Data{}, workspaceRefusal("not_found", fmt.Sprintf("workspace %q no longer shows the surface this write was made for", row.Name)), false
		}
		exp = again
	}
}

// data is op=data: the ops applied to the data model in order, all or none,
// one revision up. The tree and its revision are untouched (RFC HR D5).
func (s *Surface) data(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, in surfaceInput) tools.Result {
	if len(in.Ops) == 0 {
		return workspaceRefusal("invalid_argument", "data needs ops")
	}
	ops, err := fluid.ParseDataOps(in.Ops)
	if err != nil {
		return dataRefusal(err)
	}
	opt := s.dataOptions(in.BaseRev)
	d, refusal, ok := s.writeData(ctx, row, exp, func(cur fluid.Data) (fluid.Data, tools.Result, bool) {
		next, err := fluid.ApplyDataOps(cur, ops, opt)
		if err != nil {
			return fluid.Data{}, dataRefusal(err), false
		}
		return next, tools.Result{}, true
	})
	if !ok {
		return refusal
	}
	return workspaceOK(map[string]any{"workspace": row.Name, "data_rev": d.Rev})
}

// surfaceDataKind is the kind state's data model is fenced under: the loop's
// generic untrusted one, as RFC HR §7 names it.
const surfaceDataKind = "untrusted"

// fencedData is the data model as the model may read it (RFC HR §7, D10).
// Its values are whoever wrote them (later a feed's upstream, a webhook's
// body, a workspace program), so they come as one block escaped as the loop
// escapes an untrusted-block (fence.EscapeUntrusted): nothing in them can
// close it or open a tag of its own.
func fencedData(d fluid.Data) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// The fence does the escaping, every spelling of "<" included; json's
	// own < would only make the values harder to read.
	enc.SetEscapeHTML(false)
	_ = enc.Encode(d.Values)
	body := fence.EscapeUntrusted(strings.TrimSuffix(b.String(), "\n"))
	return fmt.Sprintf("<%s>\n%s\n</%s>", surfaceDataKind, body, surfaceDataKind)
}

// state reads what the surface's page shows and holds: the revision it
// last applied, the person's bound input, and the host context. The data
// model comes only with withData (RFC HR D10): its values never enter the
// context unasked, and then only fenced.
func (s *Surface) state(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, cur fluid.Tree, withData bool) tools.Result {
	out := map[string]any{"workspace": row.Name, "rev": cur.Rev, "shown_rev": nil, "local": map[string]any{}}
	var host *fluid.Host
	msgs, err := s.Store.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, fluid.ChannelState), store.MemoryScopeTenant, "", "", 50)
	if err != nil {
		return workspaceError(err, row.Name)
	}
	if n := len(msgs); n > 0 {
		var st fluid.State
		if json.Unmarshal(msgs[n-1].Payload, &st) == nil {
			out["shown_rev"] = st.Rev
			if st.Local != nil {
				out["local"] = st.Local
			}
			if st.Host != nil {
				out["host"] = st.Host
				host = st.Host
			}
		}
	}
	design, refusal, ok := readDesign(exp)
	if !ok {
		return refusal
	}
	if b := designState(design, host); b != nil {
		out["design"] = b
	}
	if e, ok := s.lastError(ctx, row, exp); ok {
		out["last_error"] = e
	}
	if withData {
		d, refusal, ok := readData(exp)
		if !ok {
			return refusal
		}
		out["data_rev"] = d.Rev
		out["data"] = fencedData(d)
	}
	return workspaceOK(out)
}

// lastError is the surface's last render error (RFC IE §4.6), as the page
// reported it: its revision, when, and its text fenced as untrusted, since
// it is built from the agent's tree and the person's browser. None when
// this surface's pages reported none, or the record cannot be read.
func (s *Surface) lastError(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure) (map[string]any, bool) {
	msgs, err := s.Store.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, wsspec.SurfaceErrorChannel), store.MemoryScopeTenant, "", "", 1)
	if err != nil {
		slog.WarnContext(ctx, "surface: cannot read the last render error", "workspace", row.ID, "err", err)
		return nil, false
	}
	rec, ok := workspacelink.LastSurfaceError(msgs, exp.ID)
	if !ok {
		return nil, false
	}
	msg := fmt.Sprintf("<%s>\n%s\n</%s>", surfaceDataKind, fence.EscapeUntrusted(rec.Message), surfaceDataKind)
	return map[string]any{"rev": rec.Rev, "at": rec.At, "message": msg}, true
}

// close ends the surface: its page closed (the stream tells an open page),
// its channels dropped from the workspace's declaration. The unexpose drops
// them, as every path that ends a surface's page does.
//
// A persistent surface closes for good (reason closed, RFC IH §6.13.5): it
// does not park.
func (s *Surface) close(ctx context.Context, owner lifecycle.Owner, row store.WorkspaceRow, exp store.WorkspaceExposure) tools.Result {
	closeIt := func() error {
		_, err := s.Workspace.Manager.Unexpose(ctx, owner, row.Name, exp.Port)
		return err
	}
	if exp.IsPersistent() {
		closeIt = func() error { return s.Workspace.Manager.CloseOwnSurface(ctx, owner, row.Name, exp.ID) }
	}
	if err := closeIt(); err != nil {
		return workspaceError(err, row.Name)
	}
	out := map[string]any{"workspace": row.Name, "closed": true}
	if row.Channels == nil {
		return workspaceOK(out)
	}
	// The surface is closed: a re-read that fails only leaves the
	// declaration out of the answer.
	next, err := s.Workspace.Manager.Get(ctx, owner, row.Name)
	if err != nil {
		slog.WarnContext(ctx, "surface: cannot read a workspace after its surface closed", "workspace", row.ID, "err", err)
		return workspaceOK(out)
	}
	s.Workspace.declared(ctx, next, out)
	return workspaceOK(out)
}
