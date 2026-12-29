package codejs

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/dop251/goja"
)

// source is an agent's code and where its program is cached.
type source struct {
	name, text, hash string
	byName           bool      // from the filesystem: cached by name as well
	cached           *compiled // nil: not compiled yet
}

// compiled is one agent's parsed JS program plus the content hash of its
// source. The hash is the provider.code_hash OTEL attribute (Decision 9) and
// the AgentDef lineage field — it is what lets an operator answer "which code
// version produced this run" without versioning the JS files separately.
type compiled struct {
	prog *goja.Program
	hash string // sha256 hex of the index.js source bytes
}

// compiler resolves, reads, hashes, and parse-compiles a code-agent's JS —
// either an inline body (substrate code_body, RFC J) or the filesystem
// agent_code/<name>/index.js fallback. CompileBody parses without executing,
// so a syntactically broken source is caught here (at AgentDef load via Cache,
// and again — cached — at first Call) rather than at first scheduled fire.
//
// The cache is keyed by the source's CONTENT HASH, not the agent name. This is
// what makes inline code correct under versioning: a new AgentDef version
// shipping new JS under the same name produces a different hash → compiles
// fresh, never serving the prior version's program. (As a side effect the old
// by-name "edit-without-restart-not-picked-up" sharp edge no longer applies to
// distinct bytes; identical bytes still hit cache by design.)
type compiler struct {
	root string

	mu sync.RWMutex
	// cache is the inline path's program cache, keyed by sha256 hex of the
	// source bytes — version-correct (a new code_body under the same name is
	// a new key, never serving the prior program).
	cache map[string]*compiled
	// fsCache is the filesystem path's program cache, keyed by AGENT NAME.
	// A code-agent run is a SEQUENCE of Provider.Call turns (replay model);
	// keying the FS path by name lets turns 2..N skip both the os.ReadFile
	// and the re-hash that an unconditional content-hash lookup would repeat
	// every turn. Bounded by the agent roster (not by authorship churn).
	// Editing index.js needs a process restart — the documented sharp edge.
	fsCache map[string]*compiled
}

func newCompiler(root string) *compiler {
	return &compiler{
		root:    root,
		cache:   make(map[string]*compiled),
		fsCache: make(map[string]*compiled),
	}
}

// agentFile is the resolved path of an agent's entrypoint. Exposed (not just
// inlined) so the load error names the exact path the operator must create.
func (c *compiler) agentFile(name string) string {
	return filepath.Join(c.root, name, "index.js")
}

// load is find and compile in one, for the check at start: the operator's own
// files, before the server runs anything.
func (c *compiler) load(name string) (*compiled, error) {
	src, err := c.find(name, "")
	if err != nil {
		return nil, err
	}
	return c.compile(src)
}

// find returns an agent's code: the inline body when there is one, else its
// file, read on the first request and served from the cache thereafter. It does
// not compile, which takes a slot (see Provider.runTurn). Errors are fail-loud:
//   - the file is missing  → "code-agent <name>: no index.js at <path>"
//   - the file won't parse  → the goja SyntaxError, wrapped with the path (compile)
//
// Both are surfaced at AgentDef load time (so a broken code-agent fails the
// load, not the first fire) AND defended again here for the direct-Call path.
func (c *compiler) find(name, inline string) (*source, error) {
	if inline != "" {
		// Unlike a file this is hashed on every turn rather than cached by name:
		// a code_body is versioned (a new AgentDef version ships new bytes under
		// the same name), so a by-name cache would serve a stale program.
		return c.sourceOf(name, inline, false), nil
	}
	// By-name cache check FIRST so replay turns 2..N skip the disk read +
	// hash entirely (the per-turn regression a content-hash-only lookup
	// would introduce). Only valid names are ever stored, so an invalid
	// name simply misses and falls through to the checks below.
	c.mu.RLock()
	if got, ok := c.fsCache[name]; ok {
		c.mu.RUnlock()
		return &source{name: name, hash: got.hash, cached: got}, nil
	}
	c.mu.RUnlock()

	if name == "" {
		return nil, fmt.Errorf("code-agent: empty agent name (no RunMeta on ctx?)")
	}
	// Host-side containment floor (correct depth — rejects regardless of how
	// the name reached us). The agent name becomes a path under CodeRoot and
	// MAY be `/`-grouped (doc/manager → agent_code/doc/manager/index.js, the RFC
	// BA agent-grouping convention), so an interior `/` is allowed — but a `..`
	// segment, a backslash, or an absolute/empty-segment name could
	// filepath.Join-collapse out of CodeRoot and read an arbitrary index.js
	// anywhere on disk. agents.ValidateName already forbids these at create/fork
	// + config-load, but this floor holds even if a caller forgets: reject the
	// escapes per-segment AND assert the resolved path stays under CodeRoot.
	if strings.ContainsRune(name, '\\') || name == "." || name == ".." {
		return nil, fmt.Errorf("code-agent %q: invalid agent name (must not contain a backslash or be \".\"/\"..\")", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("code-agent %q: invalid agent name (empty, \".\", or \"..\" path segment)", name)
		}
	}
	// A ".." anywhere is refused too. agents.ValidateName already limits a
	// segment to A-Z a-z 0-9 _ -, so no valid name contains one; the check
	// is written in the form static analysis recognises as a traversal
	// guard, so the per-segment check above is not its only witness.
	if strings.Contains(name, "..") {
		return nil, fmt.Errorf("code-agent %q: invalid agent name (contains \"..\")", name)
	}
	path := c.agentFile(name)
	// Defence in depth: the joined+cleaned entrypoint must remain under CodeRoot.
	if absRoot, rerr := filepath.Abs(c.root); rerr == nil {
		absPath, aerr := filepath.Abs(path)
		if aerr != nil || !strings.HasPrefix(absPath, absRoot+string(os.PathSeparator)) {
			return nil, fmt.Errorf("code-agent %q: resolved path escapes CodeRoot", name)
		}
	}
	// #nosec G304 -- the agent name is checked for ".." above and the path is confined to CodeRoot
	src, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Hint at the inline path: a fork of a filesystem code-agent
			// lands under a new name whose index.js does not exist —
			// supply a code_body in the fork overlay instead.
			return nil, fmt.Errorf("code-agent %q: no index.js at %s (a substrate-authored or forked code agent must supply an inline code_body)", name, path)
		}
		return nil, fmt.Errorf("code-agent %q: reading %s: %w", name, path, err)
	}
	return c.sourceOf(name, string(src), true), nil
}

// sourceOf names a text by its hash and looks its program up.
func (c *compiler) sourceOf(name, text string, byName bool) *source {
	sum := sha256.Sum256([]byte(text))
	src := &source{name: name, text: text, hash: hex.EncodeToString(sum[:]), byName: byName}
	if !byName {
		c.mu.RLock()
		src.cached = c.cache[src.hash]
		c.mu.RUnlock()
	}
	return src
}

// compile returns the program of src, compiling it once. Two agents with the
// same bytes share it. CompileBody parses without executing; the sandbox
// (sandbox.go) removes eval/Function regardless.
func (c *compiler) compile(src *source) (*compiled, error) {
	if src.cached != nil {
		return src.cached, nil
	}
	c.mu.RLock()
	got := c.cache[src.hash]
	c.mu.RUnlock()
	if got == nil {
		prog, err := CompileBody(src.name, src.text)
		if err != nil {
			return nil, fmt.Errorf("code-agent %q: parse: %w", src.name, err)
		}
		got = &compiled{prog: prog, hash: src.hash}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Re-check under the write lock: a concurrent caller may have won.
	if existing := c.cache[src.hash]; existing != nil {
		got = existing
	}
	c.cache[src.hash] = got
	if src.byName {
		c.fsCache[src.name] = got
	}
	return got, nil
}
