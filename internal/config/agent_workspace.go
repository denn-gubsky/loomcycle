package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/toolchainname"
)

// agent_workspace.go — the per-agent `workspace:` grant (RFC GW). The tool it
// governs and the operator's `workspace:` block arrive in later phases; until
// then the grant is inert, and config load says so.

// AgentWorkspace is an agent's `workspace:` grant: which operations it may
// perform in a workspace, whether it may open workspaces of its own, and the
// least isolating engine it accepts.
//
// Absent (a nil pointer on AgentDef) grants nothing. A sub-agent holds the
// operations both it and its parent run hold, may open only when both may,
// and is held to the stricter engine requirement. Not per-run overridable.
// Authority, not content: not part of content_sha256.
//
// Only the keys built so far exist (P1's, P8's share, P4's egress, P9's
// expose, P6's templates, P12's durable, P13's roots, RFC HH's toolchains,
// RFC HL's link, RFC HM's surface, RFC HR's feed_tools and RFC IH's
// surface_share, surface_persist and surface_join). A key a later phase adds is refused as unknown, in yaml and
// in JSON, so no stored grant can name something that does nothing yet.
type AgentWorkspace struct {
	// Ops is a subset of read, write and exec.
	Ops []string `json:"ops,omitempty" yaml:"ops,omitempty"`
	// Open lets the agent open workspaces of its own.
	Open bool `json:"open,omitempty" yaml:"open,omitempty"`
	// Share lets the agent share a workspace it owns with another run of
	// the same user (RFC GW §5.2). It hands over only operations the agent
	// holds itself, and never commands.
	Share bool `json:"share,omitempty" yaml:"share,omitempty"`
	// Expose lets the agent publish a port of a workspace it owns to its
	// user (RFC GW §5.3, §7): model-written active content in front of a
	// person, so the grant to give sparingly. It needs workspace.expose on.
	Expose bool `json:"expose,omitempty" yaml:"expose,omitempty"`
	// Templates lets the agent save and delete workspace templates (RFC GW
	// §5.5); a tenant-scoped one also needs the tenant value in its
	// memory_scopes. Opening a workspace from a template needs only Open.
	Templates bool `json:"templates,omitempty" yaml:"templates,omitempty"`
	// Connect lets the agent send HTTP requests to the ports a peer
	// exposed, through a share made with connect (RFC GW §5.2, §7), and
	// hand connect over in a share of its own.
	Connect bool `json:"connect,omitempty" yaml:"connect,omitempty"`
	// Durable lets the agent open a durable workspace, kept past its run
	// under its user and a name (RFC GW §4.2, P12). It needs
	// workspace.durable on.
	Durable bool `json:"durable,omitempty" yaml:"durable,omitempty"`
	// Roots lets the agent open a workspace on a root: a folder of its
	// user's own machine, offered by that user's personal worker (RFC GW
	// §4.5, P13, owner ruling Q1). Such a workspace is the user's real
	// files, not a copy, so it is a grant of its own beside open.
	Roots bool `json:"roots,omitempty" yaml:"roots,omitempty"`
	// Link lets the agent declare channels on a workspace it opens, the
	// link its applications message it through (RFC HL §2, §6). It needs
	// workspace.link on. The application gets messaging only, and what
	// reaches the run is fenced and bounded by the declaration.
	Link bool `json:"link,omitempty" yaml:"link,omitempty"`
	// Surface lets the agent open a FluidUI surface on a workspace it owns
	// (RFC HM): a page the runtime's shell renders from the agent's UI
	// tree, whose events reach the run. Opening one also declares channels
	// and exposes a page, so it needs link and expose too, and
	// workspace.surface on.
	Surface bool `json:"surface,omitempty" yaml:"surface,omitempty"`
	// SurfaceShare lets the agent add members to a surface it opened, and
	// remove them (RFC IH §6.2): users and groups of its own tenant, who
	// each open the page with their own credential, as viewers or
	// participants. It needs workspace.surface.sharing on. A sub-agent
	// holds it only when its parent does. Authority, not content.
	SurfaceShare bool `json:"surface_share,omitempty" yaml:"surface_share,omitempty"`
	// SurfacePersist lets the agent keep a surface it opened on a durable
	// workspace past its run, and adopt the one a run of the same agent and
	// user left parked there (RFC IH §6.13). It needs surface and durable
	// too, and workspace.surface.persist on. A sub-agent holds it only when
	// its parent does. Authority, not content.
	SurfacePersist bool `json:"surface_persist,omitempty" yaml:"surface_persist,omitempty"`
	// SurfaceJoin lets the agent act as an agent member of a surface
	// another run opened (RFC IH §6.10, D13): one its user is a member of,
	// at no more than its user's role, or one whose owning agent added this
	// run. It reads with Surface op=state, waits with op=await and acts with
	// op=act, always as the agent (_agent:<run>), never as its user. It
	// needs no workspace of its own, so unlike every other key it grants
	// something without ops or open. It needs workspace.surface.sharing on.
	// A sub-agent holds it only when its parent does. Authority, not
	// content.
	SurfaceJoin bool `json:"surface_join,omitempty" yaml:"surface_join,omitempty"`
	// Egress names the routes (workspace.egress.routes, or a tenant's) a
	// workspace this agent opens may reach the network through (RFC GW
	// §6.3). A sub-agent holds only the names both it and its parent list.
	// Alone it grants nothing: it bounds workspaces the agent opens.
	Egress []string `json:"egress,omitempty" yaml:"egress,omitempty"`
	// Engine is the least isolating engine the agent accepts: "" (any),
	// "host" or "container".
	Engine string `json:"engine,omitempty" yaml:"engine,omitempty"`
	// Toolchains are required on every workspace the agent opens (RFC HH
	// §4, D6), added to what it asks for; with nothing asked they replace
	// the general workspace's python and node. Not on a root, which is the
	// user's own folder. A sub-agent is held to the union of its own and
	// its parent's. They only narrow placement, so they grant nothing.
	Toolchains []string `json:"toolchains,omitempty" yaml:"toolchains,omitempty"`
	// FeedTools names the MCP tools a surface of this agent may poll as a
	// feed (RFC HR §3.5, D16), each exactly, as mcp__<server>__<tool>. MCP
	// carries no binding read-only mark, so the author's list is the
	// authority: a feed calls its tool again and again, and only a tool safe
	// to repeat belongs here. A tool must also be one the agent holds. A
	// sub-agent holds only the names both it and its parent list. Alone it
	// grants nothing.
	FeedTools []string `json:"feed_tools,omitempty" yaml:"feed_tools,omitempty"`
}

// MaxFeedTools bounds workspace.feed_tools.
const MaxFeedTools = 64

// ValidFeedToolName reports whether s names one MCP tool exactly:
// mcp__<server>__<tool>, with no wildcard, both parts non-empty, at most 256
// bytes and no space or control character.
func ValidFeedToolName(s string) bool {
	rest, ok := strings.CutPrefix(s, "mcp__")
	if !ok || len(s) > 256 || strings.ContainsAny(s, "*?") {
		return false
	}
	server, tool, ok := strings.Cut(rest, "__")
	if !ok || server == "" || tool == "" {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f })
}

// The workspace operations an agent may be granted.
const (
	WorkspaceOpRead  = "read"
	WorkspaceOpWrite = "write"
	WorkspaceOpExec  = "exec"
)

// The engines an agent may require, from least to most isolating.
const (
	WorkspaceEngineHost      = "host"
	WorkspaceEngineContainer = "container"
)

// Grants reports whether the block grants anything: an operation or open.
// A block that grants nothing is no grant, whatever its engine says.
func (w *AgentWorkspace) Grants() bool {
	return w != nil && (len(w.Ops) > 0 || w.Open)
}

// LinkGranted reports whether the block grants link: declaring channels on
// a workspace, which the Channel tool then reaches with no allowlist.
func (w *AgentWorkspace) LinkGranted() bool {
	return w != nil && w.Link
}

// ownsWorkspaceChannels reports whether an agent can reach channels of its
// own workspaces with the Channel tool and no allowlist (RFC HL §2): it
// declares them, which takes the link grant, on a workspace its own run
// opened, which takes the Workspace tool and open. A link grant without
// either reaches no channel, so it must not hide an inert Channel grant.
func ownsWorkspaceChannels(w *AgentWorkspace, has func(string) bool) bool {
	return w.LinkGranted() && w.Open && has("Workspace")
}

// Clone copies the block, never aliasing its op list.
func (w *AgentWorkspace) Clone() *AgentWorkspace {
	if w == nil {
		return nil
	}
	out := *w
	if w.Ops != nil {
		out.Ops = append([]string{}, w.Ops...)
	}
	if w.Egress != nil {
		out.Egress = append([]string{}, w.Egress...)
	}
	if w.Toolchains != nil {
		out.Toolchains = append([]string{}, w.Toolchains...)
	}
	if w.FeedTools != nil {
		out.FeedTools = append([]string{}, w.FeedTools...)
	}
	return &out
}

// ValidateAgentWorkspace refuses a workspace grant holding an unknown or
// repeated operation, an unknown engine, an egress entry that is not a
// route name or is repeated, or a toolchain that is malformed, repeated or
// past toolchainname.Max, or a feed tool that names no one MCP tool exactly
// or is repeated. Whether a name is a route is not checked: a
// tenant's routes live in the store and come and go (workspaceEgressWarnings
// advises on the operator's at load). One function for every place a
// definition is authored — operator yaml, Markdown agents, the AgentDef
// overlay, register_agent — so a value refused at boot is not quietly kept by
// a runtime write.
func ValidateAgentWorkspace(w *AgentWorkspace) error {
	if w == nil {
		return nil
	}
	seen := map[string]bool{}
	for i, op := range w.Ops {
		switch op {
		case WorkspaceOpRead, WorkspaceOpWrite, WorkspaceOpExec:
		default:
			return fmt.Errorf("workspace.ops[%d]: unknown operation %q (want read, write or exec)", i, op)
		}
		if seen[op] {
			return fmt.Errorf("workspace.ops[%d]: %q is listed twice", i, op)
		}
		seen[op] = true
	}
	seenRoute := map[string]bool{}
	for i, name := range w.Egress {
		if !ValidEgressRouteName(name) {
			return fmt.Errorf("workspace.egress[%d]: %q is not a route name (a lowercase letter, then up to 62 lowercase letters, digits or -)", i, name)
		}
		if seenRoute[name] {
			return fmt.Errorf("workspace.egress[%d]: %q is listed twice", i, name)
		}
		seenRoute[name] = true
	}
	if len(w.Toolchains) > toolchainname.Max {
		return fmt.Errorf("workspace.toolchains: at most %d", toolchainname.Max)
	}
	seenTool := map[string]bool{}
	for i, name := range w.Toolchains {
		if !toolchainname.Valid(name) {
			return fmt.Errorf("workspace.toolchains[%d]: %q is not a toolchain name (a lowercase letter, then up to %d lowercase letters, digits, '.', '+', '_' or '-')", i, name, toolchainname.MaxLen-1)
		}
		if seenTool[name] {
			return fmt.Errorf("workspace.toolchains[%d]: %q is listed twice", i, name)
		}
		seenTool[name] = true
	}
	if len(w.FeedTools) > MaxFeedTools {
		return fmt.Errorf("workspace.feed_tools: at most %d", MaxFeedTools)
	}
	seenFeed := map[string]bool{}
	for i, name := range w.FeedTools {
		if !ValidFeedToolName(name) {
			return fmt.Errorf("workspace.feed_tools[%d]: %q is not one MCP tool, named exactly as mcp__<server>__<tool> (no wildcard)", i, name)
		}
		if seenFeed[name] {
			return fmt.Errorf("workspace.feed_tools[%d]: %q is listed twice", i, name)
		}
		seenFeed[name] = true
	}
	switch w.Engine {
	case "", WorkspaceEngineHost, WorkspaceEngineContainer:
	default:
		return fmt.Errorf("workspace.engine: %q is not one of host, container (or unset for any)", w.Engine)
	}
	return nil
}

func (w *AgentWorkspace) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "workspace", nil, reflect.TypeOf(*w)); err != nil {
		return err
	}
	type plain AgentWorkspace
	return n.Decode((*plain)(w))
}

// UnmarshalJSON is strict for the same reason as the yaml decoder: the
// AgentDef overlay and register_agent arrive as JSON, and a key a later phase
// adds must be refused rather than stored to grant nothing. A stored row a
// later version wrote with such a key therefore fails to read on this one:
// closed, never a grant read as narrower or wider than it was written.
func (w *AgentWorkspace) UnmarshalJSON(b []byte) error {
	type plain AgentWorkspace
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var p plain
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("workspace: %w", err)
	}
	*w = AgentWorkspace(p)
	return nil
}
