package authz

import (
	"fmt"
	"sort"
	"strings"
)

// CatalogVersion is stamped on every stored ACL. A rule whose type or verb a
// later catalog dropped is refused at read, never read as "no rule", and the
// doctor names it (RFC EY §4).
const CatalogVersion = 1

// TypeSpec describes one resource type of the closed catalog: the verbs a
// rule may name on it and the shape of a selector.
//
// A selector is `<type>:<name>`. The name's shape is one of:
//   - a plain `/`-segmented glob (Scopes empty): `agent:chat/*`;
//   - a scoped name (Scopes set, Sep set): `<scope><Sep><glob>`, where scope
//     is one of Scopes or `*`, and the glob may be omitted to mean every
//     instance of that scope: `memory:tenant`, `document:tenant:/kb/**`,
//     `def:agent/chat/*`;
//   - an enum (Scopes set, Sep zero): exactly one of Scopes or `*`:
//     `run:own`, `gateway:chat`.
type TypeSpec struct {
	Name   string
	Verbs  []string
	Scopes []string
	Sep    byte
}

// enumType is a type whose selector is one of a fixed set of values.
func enumType(name string, values []string, verbs ...string) TypeSpec {
	return TypeSpec{Name: name, Verbs: verbs, Scopes: values}
}

// scopedType is a type whose selector is `<scope><sep><glob>`.
func scopedType(name string, sep byte, scopes []string, verbs ...string) TypeSpec {
	return TypeSpec{Name: name, Verbs: verbs, Scopes: scopes, Sep: sep}
}

// globType is a type whose selector is a plain `/`-segmented glob.
func globType(name string, verbs ...string) TypeSpec {
	return TypeSpec{Name: name, Verbs: verbs}
}

var (
	memoryScopes     = []string{"user", "agent", "tenant", "global"}
	sqlScopes        = []string{"user", "agent", "tenant"}
	documentScopes   = []string{"agent", "user", "tenant"}
	historyScopes    = []string{"self", "user", "tenant", "global"}
	credentialScopes = []string{"tenant", "user", "agent"}
	cryptoScopes     = []string{"tenant", "user", "agent"}
	evaluationScopes = []string{"self", "siblings", "descendants", "any"}
	runScopes        = []string{"own", "tenant"}
	// inbox_put is not a model call: it is the run owner's file put (RFC HE
	// F1), named here because an off-run surface a confined token may be
	// granted is modelled as a gateway kind (RunPlaneGranting). So is
	// volume_files (RFC HS D7), a volume file's download, though its route
	// asks read volume:<name>: the kind is what lets a token's class key
	// carry the grant (aclres.splitClassKey).
	gatewayKinds   = []string{"chat", "embeddings", "decide", "speech", "transcription", "inbox_put", "volume_files"}
	principalKinds = []string{"user", "group", "token", "scim"}
	runtimeAreas   = []string{"pause", "snapshot", "limits", "retention", "erasure", "usage", "routing", "events", "audit", "config", "tenants", "metrics", "telemetry"}
	// defFamilies are the definition families a rule may name under `def:`.
	// `acl` and `group` are the RFC EY families themselves, so authoring an
	// ACL is an ACL decision like any other.
	defFamilies = []string{"agent", "skill", "team", "mcpserver", "schedule", "webhook", "volume", "a2a", "a2aserver", "hook", "credential", "memorybackend", "documentsource", "acl", "group", "client", "egressroute", "outboundwebhook", "design", "font"}
)

// catalog is the closed set (RFC EY §3.3, owner decision D8: every primitive
// a principal can reach has a type here). Adding a type or a verb is a code
// change; TestCatalog_* pins the shape, and the enforcement table
// (enforced.go) classifies every pair: asked by a named site, or refused at
// write until one asks it. TestACLCatalog_EveryPairIsEnforcedSomewhere and
// the transports' censuses hold the table to the code.
var catalog = []TypeSpec{
	globType("agent", "run", "read", "spawn", "steer", "cancel", "review"),
	globType("volume", "read", "write", "provision", "mount"),
	globType("tool", "invoke"),
	globType("skill", "invoke", "read", "author"),
	globType("mcp", "invoke", "read"),
	globType("mcp-tool", "invoke"),
	globType("a2a", "invoke", "expose", "author"),
	globType("client", "invoke"),
	globType("localapi", "invoke"),
	globType("search", "use"),
	scopedType("memory", ':', memoryScopes, "read", "write", "recall", "browse"),
	// define is CREATE/ALTER/DROP, apart from write's INSERT/UPDATE/DELETE
	// (RFC HN §3.3): a tenant's schema is its operator's to change.
	scopedType("sqlmem", ':', sqlScopes, "read", "write", "define"),
	// propose files a relation for review without changing anything live (RFC FN
	// propose_statement), so every baseline grants it wherever it grants read.
	// review rules on proposed relations in bulk (RFC FS): held by grant on a
	// path, never implied by another verb, and in no member baseline.
	// sync binds a document to an outside copy and moves changes across (RFC IC
	// 3.8): set_remote, sync, unbind and resolve_conflict ask it beside write, so
	// a rule can let a member edit a document and still keep it from a remote.
	scopedType("document", ':', documentScopes, "read", "write", "delete", "link", "browse", "propose", "review", "sync"),
	enumType("history", historyScopes, "read"),
	globType("channel", "publish", "subscribe", "ack", "await", "broadcast", "manage"),
	scopedType("def", '/', defFamilies, "author", "retire", "read", "manage"),
	globType("team", "run", "read", "cancel", "author"),
	// place stores a credential in a named user's or agent's scope from the
	// operator plane (RFC ID part B): held by grant, never implied by manage,
	// and in no member baseline (manage there covers the caller's own only).
	scopedType("credential", ':', credentialScopes, "use", "manage", "place"),
	enumType("crypto", cryptoScopes, "use", "manage"),
	globType("model", "use"),
	globType("tier", "use"),
	enumType("gateway", gatewayKinds, "use"),
	enumType("evaluation", evaluationScopes, "submit", "read"),
	globType("interruption", "raise", "resolve"),
	enumType("run", runScopes, "read", "delete", "steer", "cancel", "compact", "retune", "review"),
	scopedType("principal", ':', principalKinds, "read", "manage", "mint"),
	enumType("runtime", runtimeAreas, "read", "manage"),
	globType("transport", "use"),
	// git is RFC FB's network authority (fetch / push per remote host and
	// path); the Git tool's local ops are `tool:Git`.
	globType("git", "fetch", "push"),
	// surface is a FluidUI surface shared with a member (RFC IH D5): view
	// opens its page, act posts on it, the selector the opening agent's
	// name. Asked of the member at the share and at each admission: a
	// ceiling over the owner's grant, which can only narrow it.
	globType("surface", "view", "act"),
	// walk is a team walk somebody else started, named by one of its labels:
	// walk:<label>/<value> (RFC JQ). read shows its row and its runs' rows
	// without their content, open what was said in them too. Held by grant, in no member baseline, and never a
	// permission to act on a run.
	globType("walk", "read", "open"),
}

var catalogByName = func() map[string]TypeSpec {
	m := make(map[string]TypeSpec, len(catalog))
	for _, t := range catalog {
		if _, dup := m[t.Name]; dup {
			panic("authz: duplicate catalog type " + t.Name)
		}
		m[t.Name] = t
	}
	return m
}()

// Types returns every catalog type name, sorted.
func Types() []string {
	out := make([]string, 0, len(catalogByName))
	for name := range catalogByName {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// TypeSpecOf returns the spec of a catalog type.
func TypeSpecOf(name string) (TypeSpec, bool) {
	t, ok := catalogByName[name]
	return t, ok
}

// ValidVerb reports whether verb is one of typ's verbs.
func ValidVerb(typ, verb string) bool {
	t, ok := catalogByName[typ]
	if !ok {
		return false
	}
	for _, v := range t.Verbs {
		if v == verb {
			return true
		}
	}
	return false
}

// validSelectorScope reports whether scope is one of t's scopes (or `*`).
func (t TypeSpec) validSelectorScope(scope string) bool {
	if scope == "*" {
		return true
	}
	for _, s := range t.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// isEnum reports whether t's selector is an enum (scopes, no glob part).
func (t TypeSpec) isEnum() bool { return len(t.Scopes) > 0 && t.Sep == 0 }

// isScoped reports whether t's selector is `<scope><sep><glob>`.
func (t TypeSpec) isScoped() bool { return len(t.Scopes) > 0 && t.Sep != 0 }

// SplitSelector splits `type:name` into its two halves. The name may itself
// contain `:` (a scoped selector), so only the first `:` splits.
func SplitSelector(sel string) (typ, name string, err error) {
	i := strings.IndexByte(sel, ':')
	if i <= 0 {
		return "", "", fmt.Errorf("selector %q: want <type>:<name>", sel)
	}
	typ, name = sel[:i], sel[i+1:]
	if _, ok := catalogByName[typ]; !ok {
		return "", "", fmt.Errorf("selector %q: %q is not a catalog type", sel, typ)
	}
	return typ, name, nil
}
