package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Pool manages MCP server connections — at most one Caller per server name
// at a time. Connections are spawned lazily on first use and re-spawned on
// the next call after a crash. Concurrent in-flight calls multiplex over
// the shared connection (the underlying transport handles the JSON-RPC ID
// demuxing).
//
// The Pool is shared across sessions. RFC N: the client cache is keyed by
// (tenant, name), not name alone — two tenants registering the SAME name
// with DIFFERENT URLs must not share one cached Caller (the first-cached
// URL would otherwise be served to both, a cross-tenant leak the
// advertising filter alone does NOT close). The tenant is derived from the
// run ctx via tenantOf at Get time, so a static yaml server (shared) and a
// per-tenant dynamic registration of the same name get distinct slots.
// Per-server memory is still bounded: a name only spawns a child for the
// tenants that actually call it.
type Pool struct {
	mu      sync.Mutex
	servers map[poolKey]*entry
	// build resolves a (tenant, name) to a fresh Caller. The tenant lets
	// the callback dial the RIGHT tenant's URL via lookup.MCPServer.
	build    func(tenant, name string) (Caller, error)
	teardown func(c Caller) // Close hook for the concrete transport
	// tenantOf derives the authoritative tenant from the run ctx
	// (tools.RunIdentity(ctx).TenantID). Injected to avoid importing the
	// http auth package here (which would invert the dependency
	// direction). Nil-safe: a nil tenantOf treats every call as the
	// shared "" tenant (legacy single-tenant behaviour).
	tenantOf func(ctx context.Context) string
	// resultPolicy resolves how a (tenant, server)'s results are rendered;
	// nil renders every server's text as it came. Set at boot with
	// SetResultPolicy, read under mu.
	resultPolicy func(tenant, name string) ResultPolicy
	// discoveryShares reports a server whose discovery may use the
	// connection tool calls use (SetDiscoveryShares); nil is none.
	discoveryShares func(tenant, name string) bool
}

// poolKey is the RFC N composite cache key: a server name within a
// tenant. The shared/legacy tenant is the "" tenant key.
//
// discovery is the server's second connection, made to list its tools. An MCP
// server may bind the identity that opened a session to every request on it,
// and a discovery's identity (the tenant's credential, or none) is not a tool
// call's, so a call never runs on a session discovery opened, nor discovery on
// one a run opened — which also keeps one person's tool list out of what the
// tenant is shown.
type poolKey struct {
	tenant    string
	name      string
	discovery bool
}

// entry is one server slot. Once created it lives in p.servers until Pool.Close
// or until init failure removes it. The ready channel is closed exactly once,
// when init has finished (success or failure). Concurrent Get callers block
// on ready (with ctx) instead of holding p.mu across the network round-trip.
type entry struct {
	ready  chan struct{} // closed when caller/tools/initErr are final
	caller Caller
	tools  []ToolDescriptor
	err    error // non-nil means init failed and the entry is unusable
}

// NewPool creates a pool. build is called the first time a (tenant,
// server) is needed; it should resolve the tenant's spec, spawn the
// transport (e.g. stdio.Spawn / mcphttp.New) and return its Caller.
// teardown is called on Pool.Close for each live entry; pass a function
// that closes the underlying transport. tenantOf derives the authoritative
// tenant from the run ctx (RFC N); pass nil for legacy single-tenant
// keying ("" tenant for every call).
func NewPool(build func(tenant, name string) (Caller, error), teardown func(c Caller), tenantOf func(ctx context.Context) string) *Pool {
	return &Pool{
		servers:  make(map[poolKey]*entry),
		build:    build,
		teardown: teardown,
		tenantOf: tenantOf,
	}
}

// SetResultPolicy installs how each server's results are rendered (RFC FF
// binary_results). It is a resolver rather than a value captured at build
// because the setting is per (tenant, server) and comes from the same
// tenant-aware lookup the build callback dials through; resolving at each
// call keeps a promoted def's setting live without touching the cached
// client. Call it at boot, before the pool serves calls.
func (p *Pool) SetResultPolicy(fn func(tenant, name string) ResultPolicy) {
	p.mu.Lock()
	p.resultPolicy = fn
	p.mu.Unlock()
}

// SetDiscoveryShares installs which servers discover on the connection tool
// calls use: those that cannot tell one caller from another (a stdio child, or
// an HTTP server whose headers name no credential), where a second connection
// would only cost another handshake or process. Without it every server gets
// two. Call it at boot, before the pool serves calls.
func (p *Pool) SetDiscoveryShares(fn func(tenant, name string) bool) {
	p.mu.Lock()
	p.discoveryShares = fn
	p.mu.Unlock()
}

// keyFor is the connection a request on ctx uses.
func (p *Pool) keyFor(ctx context.Context, name string) poolKey {
	key := poolKey{tenant: p.tenantFor(ctx), name: name}
	if !tools.IsMCPDiscovery(ctx) {
		return key
	}
	p.mu.Lock()
	shares := p.discoveryShares
	p.mu.Unlock()
	key.discovery = shares == nil || !shares(key.tenant, name)
	return key
}

// policyFor is the result policy for a server in the run ctx's tenant.
func (p *Pool) policyFor(ctx context.Context, name string) ResultPolicy {
	p.mu.Lock()
	fn := p.resultPolicy
	p.mu.Unlock()
	if fn == nil {
		return ResultPolicy{}
	}
	return fn(p.tenantFor(ctx), name)
}

// tenantFor derives the cache tenant for a run ctx. Nil-safe.
func (p *Pool) tenantFor(ctx context.Context) string {
	if p.tenantOf == nil {
		return ""
	}
	return p.tenantOf(ctx)
}

// Get returns the Caller for a named server, spawning the connection on
// first use and performing the MCP handshake + tools/list. Concurrent Get
// callers for the same name share one in-flight init; concurrent Get
// callers for different names don't block each other.
//
// If a cached entry's Caller is no longer Healthy (e.g. the stdio child
// crashed), Get evicts it and re-initialises a fresh entry inline. The
// caller never sees a "permanently dead" slot.
//
// A discovery (tools.WithMCPDiscovery) gets a connection of its own; see
// poolKey.
func (p *Pool) Get(ctx context.Context, name string) (Caller, []ToolDescriptor, error) {
	key := p.keyFor(ctx, name)
	// Phase 1 (fast path): check the map under the lock. If the entry
	// exists, ready, and healthy, return immediately. If it exists but is
	// still initialising, wait on its ready channel without holding p.mu.
	// If it's ready but unhealthy, evict and fall through to a fresh init.
	p.mu.Lock()
	e, exists := p.servers[key]
	if exists {
		select {
		case <-e.ready:
			// Init finished. Check the result.
			if e.err == nil && e.caller != nil && e.caller.Healthy() {
				p.mu.Unlock()
				return e.caller, e.tools, nil
			}
			// Either init failed earlier or the caller is now unhealthy.
			// Evict so the rest of this function creates a fresh entry.
			if e.err == nil && e.caller != nil && p.teardown != nil {
				p.teardown(e.caller)
			}
			delete(p.servers, key)
			// A replaced connection is when a list fetched at run start is
			// refreshed: the server may have restarted with other tools. A
			// call's dead session retires the discovery's list too.
			p.dropDiscoveryLocked(key)
			exists = false
		default:
			// Still initialising — fall through to wait.
		}
	}
	if !exists {
		e = &entry{ready: make(chan struct{})}
		p.servers[key] = e
	}
	p.mu.Unlock()

	if exists {
		// Wait for the in-progress init.
		select {
		case <-e.ready:
			if e.err == nil && e.caller != nil && e.caller.Healthy() {
				return e.caller, e.tools, nil
			}
			if e.err != nil {
				return nil, nil, e.err
			}
			// Won the race in the most awkward way: it became unhealthy
			// between ready and our re-check. One retry resolves it.
			return p.Get(ctx, name)
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}

	// Phase 2: we created the entry; we're responsible for initialising it.
	// Drop the lock during build/initialize/list; other goroutines wait on
	// e.ready. On failure, remove the entry from the map so a retry can
	// re-attempt rather than seeing a permanently-dead slot.
	caller, descs, err := p.initEntry(ctx, key.tenant, name)
	if err != nil {
		p.mu.Lock()
		// Only remove if it's still our entry (paranoid against a Close
		// having already cleared the map).
		if cur, ok := p.servers[key]; ok && cur == e {
			delete(p.servers, key)
		}
		p.mu.Unlock()
		e.err = err
		close(e.ready)
		return nil, nil, err
	}
	e.caller = caller
	e.tools = descs
	close(e.ready)
	return caller, descs, nil
}

// dropDiscoveryLocked forgets the discovery connection beside call, unless it
// is still being made. p.mu is held.
func (p *Pool) dropDiscoveryLocked(call poolKey) {
	if call.discovery {
		return
	}
	key := poolKey{tenant: call.tenant, name: call.name, discovery: true}
	e, ok := p.servers[key]
	if !ok {
		return
	}
	select {
	case <-e.ready:
		delete(p.servers, key)
		if e.err == nil && e.caller != nil && p.teardown != nil {
			p.teardown(e.caller)
		}
	default:
	}
}

// initEntry runs build → Initialize → ListTools without any pool locks held.
// On failure the caller (Get) removes the half-built entry from the map.
func (p *Pool) initEntry(ctx context.Context, tenant, name string) (Caller, []ToolDescriptor, error) {
	caller, err := p.build(tenant, name)
	if err != nil {
		return nil, nil, connectError{fmt.Errorf("mcp pool: build %q: %w", name, err)}
	}
	if caller == nil {
		return nil, nil, fmt.Errorf("mcp pool: build %q returned nil caller without error", name)
	}
	if _, err := Initialize(ctx, caller, "loomcycle", "0.3"); err != nil {
		if p.teardown != nil {
			p.teardown(caller)
		}
		return nil, nil, fmt.Errorf("mcp pool: handshake %q: %w", name, err)
	}
	descs, err := ListTools(ctx, caller)
	if err != nil {
		if p.teardown != nil {
			p.teardown(caller)
		}
		return nil, nil, fmt.Errorf("mcp pool: tools/list %q: %w", name, err)
	}
	return caller, descs, nil
}

// GetWithRetry calls Get with exponential backoff on failure: 500ms,
// 1s, 2s, 4s, 8s, 16s capped (cumulative ~32s). Stops on first success
// or when ctx is done. Each retry log line names the attempt + the
// error so operators can see whether the wait is meaningful.
//
// Use case: chicken-and-egg start order. The MCP server lives behind a
// dependency that boots concurrently with loomcycle (e.g. a Next.js
// dev server compiling its `/api/mcp` route on first request). Without
// retry, a slow-starting peer means loomcycle marks the server "skipped"
// and the operator has to restart loomcycle after the peer is up.
//
// logger may be nil (silent); pass slog.Default() for production.
func (p *Pool) GetWithRetry(ctx context.Context, name string, logger *slog.Logger) (Caller, []ToolDescriptor, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	const initialDelay = 500 * time.Millisecond
	const maxDelay = 16 * time.Second
	delay := initialDelay
	attempt := 0
	var lastErr error
	for {
		attempt++
		caller, descs, err := p.Get(ctx, name)
		if err == nil {
			if attempt > 1 {
				logger.Info("mcp: handshake succeeded after retry", "server", name, "attempt", attempt)
			}
			return caller, descs, nil
		}
		lastErr = err
		// Done? Either ctx already cancelled before attempt, or it
		// cancelled DURING the Get above. Either way, stop retrying.
		if ctx.Err() != nil {
			return nil, nil, fmt.Errorf("mcp[%s]: gave up after %d attempt(s): %w", name, attempt, lastErr)
		}
		// A missing per-run credential is not a slow peer. This loop exists for
		// the chicken-and-egg start order — a dependency still booting — and
		// backs off up to 16s per attempt until the ctx dies. Spending that
		// budget on a condition classified NOT RETRYABLE is the exact failure
		// the classification exists to stop an agent doing, and it would be
		// worse here: this is loomcycle doing it to itself, on a shared pool,
		// while the run waits.
		if errors.Is(err, tools.ErrRunCredentialUnavailable) {
			return nil, nil, fmt.Errorf("mcp[%s]: %w", name, lastErr)
		}
		logger.Warn("mcp: handshake failed — retrying", "server", name, "attempt", attempt, "retry_in", delay, "err", err)
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("mcp[%s]: gave up after %d attempt(s): %w", name, attempt, lastErr)
		case <-time.After(delay):
		}
		if delay < maxDelay {
			delay *= 2
			if delay > maxDelay {
				delay = maxDelay
			}
		}
	}
}

// (Pool.Tools was removed in the RFC N follow-up: it enumerated EVERY
// server's tools with no tenant filter, a latent cross-tenant leak if ever
// wired into the per-run advertising path. Production tool advertising goes
// through the tenant-aware enumerate.go DynamicToolsForRun + lazy.go, both
// of which wrap via NewTool; nothing called Pool.Tools outside tests.)

// PeekTools returns a snapshot of the cached tools/list result for
// name. Returns nil when the entry is absent, still initialising, or
// init failed — none of those mean "no tools", they mean "no cached
// answer to surface." Callers should treat nil as "ask again later"
// rather than "this server has zero tools".
//
// Read-only — never triggers handshake or eviction. Used by the
// Library introspection endpoint to enumerate static MCP servers'
// tool lists without forcing wire round-trips. RFC N: keyed by
// (tenant, name); pass "" for static yaml servers (the shared tenant). The
// discovery's list is returned when there is one, else the one a call's
// connection fetched.
func (p *Pool) PeekTools(tenant, name string) []ToolDescriptor {
	p.mu.Lock()
	e, ok := p.servers[poolKey{tenant: tenant, name: name, discovery: true}]
	if !ok {
		e, ok = p.servers[poolKey{tenant: tenant, name: name}]
	}
	p.mu.Unlock()
	if !ok {
		return nil
	}
	select {
	case <-e.ready:
		if e.err != nil {
			return nil
		}
		// Defensive snapshot — descriptors are immutable post-init,
		// but returning the slice header directly would let a caller
		// mutate p's state by appending past cap.
		out := make([]ToolDescriptor, len(e.tools))
		copy(out, e.tools)
		return out
	default:
		return nil
	}
}

// Close tears down all live connections. Idempotent. Skips entries that
// are still initialising or that failed init (no caller to tear down).
func (p *Pool) Close() {
	p.mu.Lock()
	entries := p.servers
	p.servers = map[poolKey]*entry{}
	p.mu.Unlock()

	for _, e := range entries {
		select {
		case <-e.ready:
			if e.err == nil && p.teardown != nil {
				p.teardown(e.caller)
			}
		default:
			// Still initialising — leave it alone; the goroutine that
			// is initing it will close ready and observe the empty map
			// on next Tools() / Get(). Its caller (if any) will be torn
			// down when GC sees no remaining references.
		}
	}
}

// Evict tears down the named entry if one exists. Used by the v0.9.x
// MCPServerDef substrate when a server is retired or replaced (a new
// version promoted) — the cached client must not keep serving against
// the old URL / bearer / transport metadata.
//
// In-flight tool calls against the evicted entry continue to use the
// caller object they already hold; the underlying transport closes
// gracefully when those calls finish. A subsequent Get(name) finds the
// map empty and triggers a fresh build() — which consults the dynamic
// registry for the up-to-date spec.
//
// RFC N: keyed by (tenant, name) — evicting tenant A's cached client for
// a name leaves tenant B's (same name, different URL) untouched. The
// substrate tool passes the def's own tenant (derived from RunIdentity)
// so eviction stays tenant-correct.
//
// Both of the server's connections go, the discovery's too.
//
// Returns true if an entry was evicted (existed in the map).
func (p *Pool) Evict(tenant, name string) bool {
	discovery := p.evict(poolKey{tenant: tenant, name: name, discovery: true})
	return p.evict(poolKey{tenant: tenant, name: name}) || discovery
}

func (p *Pool) evict(key poolKey) bool {
	p.mu.Lock()
	e, exists := p.servers[key]
	if exists {
		delete(p.servers, key)
	}
	p.mu.Unlock()
	if !exists {
		return false
	}
	// Only tear down if init completed successfully — half-built entries
	// have their teardown handled by the initEntry failure path.
	select {
	case <-e.ready:
		if e.err == nil && e.caller != nil && p.teardown != nil {
			p.teardown(e.caller)
		}
	default:
		// Still initialising — leave it alone; the in-progress
		// initEntry will close ready and the next Get(name) finds the
		// map empty.
	}
	return true
}

// mcpTool wraps an MCP server-side tool descriptor as a loomcycle tools.Tool
// so the dispatcher can route to it the same way it routes to built-ins.
//
// Critically, the tool resolves its Caller via Pool.Get on every Execute —
// not via a captured pointer at registration time. That way, if the stdio
// child crashes and Pool.Get respawns it, this tool's next call uses the
// new caller automatically, with no re-registration step.
type mcpTool struct {
	server     string
	toolName   string
	descriptor ToolDescriptor
	pool       *Pool
	// operatorStatic is whether the operator's config declares server; only
	// such a server's name becomes a metric label (MetricLabel).
	operatorStatic bool
}

// NewTool wraps a single MCP tool descriptor as a tools.Tool. Operators
// that want per-server tools filtering can call this directly with
// the subset of descriptors they want to expose. Its server is taken as
// runtime-defined; NewStaticTool is the operator's own server's tool.
func NewTool(pool *Pool, server string, descriptor ToolDescriptor) tools.Tool {
	return &mcpTool{
		server:     server,
		toolName:   descriptor.Name,
		descriptor: descriptor,
		pool:       pool,
	}
}

// NewStaticTool is NewTool for a server the operator's config declares
// (yaml mcp_servers:), the one kind whose name labels the tool metrics.
func NewStaticTool(pool *Pool, server string, descriptor ToolDescriptor) tools.Tool {
	t := NewTool(pool, server, descriptor).(*mcpTool)
	t.operatorStatic = true
	return t
}

// MetricLabel is the tool's label on the tool metrics: mcp:<server> for the
// operator's own server, "mcp" for one a definition made.
func (t *mcpTool) MetricLabel() string {
	return lcotel.MCPToolMetricName(sanitiseServerName(t.server), t.operatorStatic)
}

// setMCPSpanError marks an MCP span failed. A server's error can quote the
// call's arguments, so a no-trace run's span gets only what failed.
func setMCPSpanError(ctx context.Context, span trace.Span, err error, what string) {
	if tools.RunIsNoTrace(ctx) {
		lcotel.SetSpanErrorMessage(span, what)
		return
	}
	lcotel.SetSpanError(span, err)
}

func (t *mcpTool) Name() string { return ToolName(t.server, t.toolName) }

// ToolName is the name a run knows server's tool by: mcp__<server>__<tool>,
// the server's name made safe for a tool name.
func ToolName(server, tool string) string {
	return "mcp__" + sanitiseServerName(server) + "__" + tool
}

func (t *mcpTool) Description() string { return t.descriptor.Description }

func (t *mcpTool) InputSchema() json.RawMessage {
	if len(t.descriptor.InputSchema) == 0 {
		return json.RawMessage(`{"type":"object"}`)
	}
	return t.descriptor.InputSchema
}

func (t *mcpTool) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	// v0.10.0 OTEL: nested loomcycle.mcp.call span under the outer
	// loomcycle.tool.call opened by the dispatcher. server + tool
	// attributes give operators a "which MCP request failed" view
	// without parsing tool names.
	ctx, span := lcotel.RecordMCPCall(ctx, t.server, t.toolName)
	defer span.End()

	caller, _, err := t.pool.Get(ctx, t.server)
	if err != nil {
		setMCPSpanError(ctx, span, err, "mcp server unavailable")
		// Pool spawn / handshake failed. ctx cancellation goes through as
		// a hard error; everything else as a recoverable IsError so the
		// model can see "MCP server unavailable" and decide what to do.
		if ctx.Err() != nil {
			return tools.Result{}, err
		}
		return classifiedMCPFailure(err), nil
	}
	res, err := CallTool(ctx, caller, t.toolName, input)
	if err != nil {
		setMCPSpanError(ctx, span, err, "mcp call failed")
		// Distinguish two failure modes:
		//   1. ctx cancellation — the run is going away; the model should
		//      not see a "tool failed, retry" message because the next
		//      iteration's provider call will also fail with ctx.Err and
		//      tear down the run. Surface as a hard error so the dispatcher
		//      reports it once instead of feeding a confusing tool_result
		//      back to the model.
		//   2. Genuine transport/protocol failure — IsError result so the
		//      model can self-correct (e.g. retry with different args).
		if ctx.Err() != nil {
			return tools.Result{}, err
		}
		return classifiedMCPFailure(err), nil
	}
	// The server answered; an isError answer is the model's to read, not a
	// failed call (see Dispatcher.Call).
	if res.IsError {
		lcotel.SetToolIsError(span)
	}
	return tools.Result{
		Text:    withUpstreamStructured(renderResult(ctx, t.server, t.toolName, input, res, t.pool.policyFor(ctx, t.server)), res.StructuredContent),
		IsError: res.IsError,
	}, nil
}

// classifiedMCPFailure turns an MCP call failure into a tool result, attaching
// a category when the runtime actually knows one.
//
// Only ONE condition is classified here, deliberately. A missing per-run
// credential is a fact about the RUN — it cannot be fixed by rewording the
// call, waiting, or trying a different argument, and an agent that treats it as
// a transport hiccup will burn its remaining turns on retries that cannot
// succeed. Everything else stays unclassified rather than being guessed at: a
// category invented for a failure nobody has reasoned about is worse than no
// category, because the agent acts on it.
func classifiedMCPFailure(err error) tools.Result {
	res := tools.Result{Text: err.Error(), IsError: true}
	if errors.Is(err, tools.ErrRunCredentialUnavailable) {
		res.Error = &tools.ErrorInfo{
			Category:  tools.CategoryBusiness,
			Retryable: false,
			Description: "This run does not carry the credential this server requires, so the call was refused rather than sent unauthenticated. " +
				"Retrying will not help and neither will changing the arguments — the run needs an operator to supply it. " +
				"Use another route if you have one, otherwise report what you were trying to do.",
		}
	}
	return res
}

// sanitiseServerName replaces characters that aren't valid in tool names —
// MCP server names allow hyphens, but tool names in our model dispatcher
// should be conservative. We replace `-` with `_` to match Claude Code's
// `mcp__brave-search__...` → it actually keeps hyphens in the segment, so
// we mirror that. Nothing to sanitise; helper is a no-op stub for now.
func sanitiseServerName(name string) string {
	return strings.ReplaceAll(name, " ", "_")
}

// withUpstreamStructured appends a peer server's structuredContent to the text
// the model sees. Until now it was dropped at decode, so a server that told us
// "transient, retryable, wait 5s" reached the model as the bare sentence
// "Service temporarily unavailable".
//
// It is surfaced as ATTRIBUTED DATA and nothing else. The categories in it are
// the peer's claim, not this runtime's finding, so they are never parsed into
// a tools.ErrorInfo and never drive a loomcycle-side decision — a mounted
// server must not be able to talk this runtime into retrying by labelling its
// own failures transient.
func withUpstreamStructured(text string, structured json.RawMessage) string {
	if len(structured) == 0 {
		return text
	}
	// Compact it so a pretty-printed payload does not spend the model's
	// context on indentation.
	var buf bytes.Buffer
	if err := json.Compact(&buf, structured); err != nil {
		return text // malformed: keep the text rather than forward garbage
	}
	if text == "" {
		return "server-reported details: " + buf.String()
	}
	return text + "\n\nserver-reported details: " + buf.String()
}
