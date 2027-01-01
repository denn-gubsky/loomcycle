package teamgraph

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
)

// teamContent is the closed set of content-identifying fields hashed into a
// TeamDef's content_sha256. It is a WHITELIST: a Definition field is out of the
// hash unless it is listed here, which is what keeps presentation out for free.
// Excluded deliberately: the COLOR scheme and the canvas LAYOUT (presentation —
// recolouring or dragging a node must not fork a def's identity) and
// identity/tenant (operational), mirroring how `skills:` and tenant_id are
// excluded from AgentDef's hash, so two tenants forking the same workflow share
// a hash.
//
// Handler fields ride States and ARE hashed — including SystemPrompt and
// InputTemplate, so editing a node's role or its prompt forks the definition,
// which is the intended behaviour. Both carry omitempty, so a definition that
// omits them marshals byte-identically to one written before they existed and
// every recorded content_sha256 stays valid.
//
// DO NOT reorder these fields: json.Marshal emits them in declaration order and
// the resulting bytes are the hash input, so reordering would break every
// existing content_sha256.
type teamContent struct {
	Name          string       `json:"name"`
	Entry         string       `json:"entry"`
	MaxIterations int          `json:"max_iterations,omitempty"`
	States        []State      `json:"states"`
	Transitions   []Transition `json:"transitions"`
	// Channels is the team's channel ACL, and it IS content — unlike Colors and
	// Layout. It is AUTHORITY, and authority that can change without changing
	// the definition's identity is not auditable: a verify against a recorded
	// hash would pass while the workflow had quietly gained a channel.
	//
	// Added LAST, with omitempty, for the reason the comment above gives: a
	// definition that omits it marshals byte-identically to one written before
	// the field existed, so every recorded content_sha256 stays valid.
	Channels *TeamChannels `json:"channels,omitempty"`
	// Hooks are the walk's own — content, like a state's hooks (which ride in
	// States). omitempty for the same reason as Channels: a team without them
	// keeps its recorded hash.
	Hooks hooks.EventHooks `json:"hooks,omitempty"`
	// Vars is the team's declared variables and their defaults — content: a
	// changed default changes what every walk starts with. Last and omitempty,
	// like the two above, so a team that declares none keeps its recorded hash.
	// encoding/json writes a map's keys sorted, so the bytes do not depend on
	// the order they were authored in.
	Vars map[string]string `json:"vars,omitempty"`
	// Local is the team's own agents, skills, channels, schedules and
	// webhooks — content: a changed local agent or skill changes what the team
	// runs, a changed channel where it reads and writes, a changed schedule
	// when it is woken, a changed webhook who may wake it from outside. Last
	// and omitempty, like the three above, so a team that declares none keeps
	// its recorded hash (Sign passes nil for an empty block); within it,
	// skills, channels, schedules and webhooks are omitempty too, so a team
	// declaring only agents keeps the hash it had before any of them existed.
	// Each agent, channel and webhook body is already canonical JSON and a
	// skill or schedule is a typed struct (see Local), so the bytes do not
	// depend on key order or whitespace.
	Local *Local `json:"local,omitempty"`
	// WalkLimit is the walk group the team counts in. Last and omitempty, like
	// the ones above, so a team without one keeps its recorded hash.
	WalkLimit *WalkLimit `json:"walk_limit,omitempty"`
}

// Sign returns "sha256:" + the lowercase-hex SHA-256 of a TeamDef's canonical
// content (name + graph, minus colours). Deterministic: equal content → equal
// hash. Mirrors skills.Sign / agents.Sign.
func Sign(name string, d Definition) string {
	buf, err := json.Marshal(teamContent{
		Name:          name,
		Entry:         d.Entry,
		MaxIterations: d.MaxIterations,
		States:        d.States,
		Transitions:   d.Transitions,
		Channels:      d.Channels,
		Hooks:         d.Hooks,
		Vars:          d.Vars,
		Local:         localContent(d.Local),
		WalkLimit:     d.WalkLimit,
	})
	if err != nil {
		buf = []byte("{}")
	}
	sum := sha256.Sum256(buf)
	return "sha256:" + hex.EncodeToString(sum[:])
}
