package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Pool manages MCP server connections — one Caller per server name, or, for a
// server that can tell callers apart, one per caller (see poolKey).
// Connections are spawned lazily on first use and re-spawned on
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
	// shares reports a server with one connection for everything
	// (SetShares); nil is none.
	shares func(tenant, name string) bool
	// listed is the tool list last fetched for a tenant to see, by a
	// discovery or on a shared connection; PeekTools answers from it. It
	// outlives the connection, until Evict.
	listed map[serverKey][]ToolDescriptor
	// maxCallerConns: see DefaultMaxCallerConns.
	maxCallerConns int
	closed         bool
}

// serverKey is a server name within a tenant ("" is the shared tenant).
type serverKey struct{ tenant, name string }

// poolKey is the cache key of one connection: an MCP session with whatever
// identity opened it.
//
// A server may bind that identity to every request on the session, whatever
// credential a request carries. So a server whose headers name a credential
// gets a connection per caller, and one more to list its tools: no call runs
// on a session another person, or a discovery, opened. Both are zero for a
// server that cannot tell callers apart (Pool.SetShares).
//
// A discovery asks with the tenant's stored credential, so no person's list is
// shown to the tenant on account of one. A per-run credential
// (${run.user_bearer}, ${run.credentials.<name>}) is the exception: a
// discovery made at a run's start sends that run's, and the tenant sees what
// it lists.
type poolKey struct {
	serverKey
	discovery bool
	caller    callerDigest
}

// callerDigest stands for everything that decides which credential a call
// resolves to. It is a digest because that includes secrets, and it is never
// logged. A credential's resolved value is not part of it: a refreshed OAuth
// token is the same caller.
type callerDigest [sha256.Size]byte

func callerOf(ctx context.Context) callerDigest {
	ident := tools.RunIdentity(ctx)
	user := ident.UserID
	if ident.NoUserScope() {
		user = ""
	}
	parts := []string{strconv.FormatBool(tools.HasRunIdentity(ctx)), user, tools.AgentName(ctx), ident.UserBearer}
	// Each variable-length section is preceded by its count, so no section
	// can spell another: a credentials map holding {"lend": p, c: n} is not a
	// lend from p to c (RFC IK review).
	parts = append(parts, strconv.Itoa(len(ident.UserCredentials)))
	for _, name := range slices.Sorted(maps.Keys(ident.UserCredentials)) {
		parts = append(parts, name, ident.UserCredentials[name])
	}
	// A lend (RFC IK) decides whose credential a lent name resolves to: two
	// children of one agent lent by different parents are different callers,
	// and so is a child lent nothing.
	if l := ident.CredentialLend; l != nil {
		parts = append(parts, "1", l.Parent, l.Child, strconv.Itoa(len(l.Names)))
		parts = append(parts, slices.Sorted(slices.Values(l.Names))...)
	} else {
		parts = append(parts, "0")
	}
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s", len(p), p) // the length keeps ("a","bc") and ("ab","c") apart
	}
	return callerDigest(h.Sum(nil))
}

const (
	// DefaultMaxCallerConns bounds a server's per-caller connections; past it
	// the one unused longest goes. Per server, so a busy one cannot push out
	// another's. A caller pushed out only makes another handshake.
	// SetMaxCallerConns changes it.
	DefaultMaxCallerConns = 64
	// callerConnIdle is how long an unused per-caller connection is kept.
	// Expired ones go when the pool next opens a connection.
	callerConnIdle = 30 * time.Minute
)

// entry is one connection's slot, in p.servers from the start of its
// handshake. The ready channel is closed exactly once, when init has finished
// (success or failure). Concurrent Get callers block on ready (with ctx)
// instead of holding p.mu across the network round-trip.
type entry struct {
	ready  chan struct{} // closed when every field but used is final
	caller Caller
	tools  []ToolDescriptor
	err    error // non-nil means init failed and the entry is unusable
	// retry: the outcome says nothing about the server, so a caller with time
	// left tries again. The slot was evicted during the handshake, or err is
	// the initiator's own cancellation or deadline.
	retry bool
	used  time.Time // last Get; under Pool.mu
}

// isReady reports whether init has finished.
func (e *entry) isReady() bool {
	select {
	case <-e.ready:
		return true
	default:
		return false
	}
}

var errPoolClosed = errors.New("mcp pool: closed")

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
		listed:   make(map[serverKey][]ToolDescriptor),
		build:    build,
		teardown: teardown,
		tenantOf: tenantOf,

		maxCallerConns: DefaultMaxCallerConns,
	}
}

// SetMaxCallerConns sets how many per-caller connections the pool keeps to one
// server; n <= 0 is DefaultMaxCallerConns. Call it at boot, before the pool
// serves calls.
func (p *Pool) SetMaxCallerConns(n int) {
	if n <= 0 {
		n = DefaultMaxCallerConns
	}
	p.mu.Lock()
	p.maxCallerConns = n
	p.mu.Unlock()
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

// SetShares installs which servers have one connection for every caller and
// for discovery: those that cannot tell one caller from another (a stdio
// child, or an HTTP server whose headers name no credential), where more would
// only cost handshakes or processes. Without it no server shares. Call it at
// boot, before the pool serves calls.
func (p *Pool) SetShares(fn func(tenant, name string) bool) {
	p.mu.Lock()
	p.shares = fn
	p.mu.Unlock()
}

// keyFor is the connection a request on ctx uses.
func (p *Pool) keyFor(ctx context.Context, name string) poolKey {
	key := poolKey{serverKey: serverKey{p.tenantFor(ctx), name}}
	p.mu.Lock()
	shares := p.shares
	p.mu.Unlock()
	switch {
	case shares != nil && shares(key.tenant, name):
	case tools.IsMCPDiscovery(ctx):
		key.discovery = true
	default:
		key.caller = callerOf(ctx)
	}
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

// errCallTimeout is a tool call the server did not answer within its
// call_timeout_seconds, while the caller itself was still waiting.
var errCallTimeout = errors.New("the MCP server did not answer in time")

// callTool calls server's tool within the server's own time limit. Passing it
// is errCallTimeout and leaves ctx as it was, so a run reads it as a failed
// call and goes on; the caller's own deadline or cancellation comes back as
// it did before.
//
// Whether the server did the work is unknown: it may still be running, and
// the error says so, since a model that retries would run it twice.
func (p *Pool) callTool(ctx context.Context, caller Caller, server, tool string, args json.RawMessage) (*CallToolResult, error) {
	limit := p.policyFor(ctx, server).CallTimeout
	if limit <= 0 {
		return CallTool(ctx, caller, tool, args)
	}
	cctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	res, err := CallTool(cctx, caller, tool, args)
	if err != nil && ctx.Err() == nil && cctx.Err() != nil {
		return nil, fmt.Errorf("tools/call %s: %w: no answer after %s (call_timeout_seconds); the server may still be working on the call", tool, errCallTimeout, limit)
	}
	return res, err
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
// callers for the same connection share one in-flight init; callers for
// different ones don't block each other.
//
// If a cached entry's Caller is no longer Healthy (e.g. the stdio child
// crashed), Get evicts it and re-initialises a fresh entry inline. The
// caller never sees a "permanently dead" slot.
//
// Which connection ctx uses: see poolKey.
func (p *Pool) Get(ctx context.Context, name string) (Caller, []ToolDescriptor, error) {
	for {
		key := p.keyFor(ctx, name)
		e, mine, err := p.claim(key)
		if err != nil {
			return nil, nil, err
		}
		if mine {
			// No lock is held during build/initialize/list; other callers wait
			// on e.ready.
			e.caller, e.tools, e.err = p.initEntry(ctx, key.tenant, name)
			p.finish(ctx, key, e)
		}
		select {
		case <-e.ready:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		switch {
		case e.retry && ctx.Err() == nil:
		case e.err != nil:
			return nil, nil, e.err
		case e.retry:
			return nil, nil, ctx.Err()
		case mine || e.caller.Healthy():
			return e.caller, e.tools, nil
		}
		// Retry, or it became unhealthy between ready and our check.
	}
}

// claim returns key's entry, or a new one the caller must initialise (mine).
func (p *Pool) claim(key poolKey) (e *entry, mine bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, false, errPoolClosed
	}
	e, ok := p.servers[key]
	if ok && e.isReady() && !e.caller.Healthy() {
		p.teardownEntry(p.dropLocked(key))
		// A replaced connection is when a list fetched at run start is
		// refreshed: the server may have restarted with other tools. A
		// call's dead session retires the discovery's too, which no call
		// waits on.
		if d, ok := p.servers[poolKey{serverKey: key.serverKey, discovery: true}]; ok && d.isReady() {
			p.teardownEntry(p.dropLocked(poolKey{serverKey: key.serverKey, discovery: true}))
		}
		ok = false
	}
	if !ok {
		e, mine = &entry{ready: make(chan struct{})}, true
		p.servers[key] = e
	}
	e.used = time.Now()
	return e, mine, nil
}

// finish publishes e's outcome. A failed entry leaves the map, so the next Get
// tries again. One evicted during its handshake, or opened while the server's
// definition changed how it is keyed, is torn down and retried instead.
func (p *Pool) finish(ctx context.Context, key poolKey, e *entry) {
	moved := p.keyFor(ctx, key.name) != key
	p.mu.Lock()
	current := p.servers[key] == e
	e.retry = moved || !current || (e.err != nil && ctx.Err() != nil)
	unusable := e.err != nil || e.retry
	switch {
	case unusable && current:
		delete(p.servers, key)
	case unusable:
	case key.caller == (callerDigest{}):
		p.listed[key.serverKey] = append([]ToolDescriptor{}, e.tools...) // never nil: the server was asked
	default:
		p.trimLocked(key, time.Now())
	}
	close(e.ready)
	p.mu.Unlock()
	if unusable {
		p.teardownEntry(e)
	}
}

// trimLocked drops the per-caller connections unused for callerConnIdle, and
// kept's server's least recently used ones past p.maxCallerConns. One still
// being opened is neither counted nor dropped. p.mu is held.
func (p *Pool) trimLocked(kept poolKey, now time.Time) {
	var same []poolKey
	for key, e := range p.servers {
		switch {
		case key == kept || key.caller == (callerDigest{}) || !e.isReady():
		case now.Sub(e.used) > callerConnIdle:
			p.teardownEntry(p.dropLocked(key))
		case key.serverKey == kept.serverKey:
			same = append(same, key)
		}
	}
	if over := len(same) + 1 - p.maxCallerConns; over > 0 {
		slices.SortFunc(same, func(a, b poolKey) int { return p.servers[a].used.Compare(p.servers[b].used) })
		for _, key := range same[:over] {
			p.teardownEntry(p.dropLocked(key))
		}
	}
}

// dropLocked forgets key's connection and returns it to tear down. One still
// being opened is nil: finish tears it down when it finds itself gone. p.mu is
// held.
func (p *Pool) dropLocked(key poolKey) *entry {
	e := p.servers[key]
	delete(p.servers, key)
	if !e.isReady() {
		return nil
	}
	return e
}

func (p *Pool) teardownEntry(e *entry) {
	if e != nil && e.caller != nil && p.teardown != nil {
		p.teardown(e.caller)
	}
}

// dropAll drops the connections and tool lists of every server match picks,
// and reports whether there was a connection. Teardown runs without the lock:
// stopping a stdio child can take a while.
func (p *Pool) dropAll(match func(serverKey) bool) bool {
	var dropped []*entry
	p.mu.Lock()
	for key := range p.servers {
		if match(key.serverKey) {
			dropped = append(dropped, p.dropLocked(key))
		}
	}
	maps.DeleteFunc(p.listed, func(s serverKey, _ []ToolDescriptor) bool { return match(s) })
	p.mu.Unlock()
	for _, e := range dropped {
		p.teardownEntry(e)
	}
	return len(dropped) > 0
}

// initTimeout bounds one handshake whatever its caller allows. An http client
// used to do that itself; with a long call_timeout_seconds it no longer does,
// and that setting is about tool calls.
const initTimeout = 5 * time.Minute

// initEntry runs build → Initialize → ListTools without any pool locks held.
// On failure the caller (Get) removes the half-built entry from the map.
func (p *Pool) initEntry(ctx context.Context, tenant, name string) (Caller, []ToolDescriptor, error) {
	ctx, cancel := context.WithTimeout(ctx, initTimeout)
	defer cancel()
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

// PeekTools returns the tool list last fetched for the tenant to see: by a
// discovery, or on a connection every caller shares. A list fetched on one
// caller's own connection is that caller's and is never returned. nil does not
// mean "no tools", it means "no list yet": ask again later.
//
// It answers also after the connection that fetched the list is gone, so a
// server listed at boot stays listed, until the next discovery replaces the
// list or Evict drops it.
//
// Read-only — never triggers handshake or eviction. Used by the
// Library introspection endpoint to enumerate static MCP servers'
// tool lists without forcing wire round-trips. Pass "" for static yaml
// servers (the shared tenant).
func (p *Pool) PeekTools(tenant, name string) []ToolDescriptor {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A copy: an append by the caller must not reach the pool's slice.
	return slices.Clone(p.listed[serverKey{tenant, name}])
}

// Close tears down all live connections, and one still being opened when its
// handshake ends. Idempotent; a Get after it fails.
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.dropAll(func(serverKey) bool { return true })
}

// Evict tears down the named server's connections — every caller's and the
// discovery's — and forgets its tool list. Used by the v0.9.x MCPServerDef
// substrate when a server is retired or replaced (a new version promoted) —
// a cached client must not keep serving against the old URL / bearer /
// transport metadata. One still being opened is torn down when its handshake
// ends, and whoever waits for it opens another.
//
// In-flight tool calls against an evicted entry continue to use the
// caller object they already hold; the underlying transport closes
// gracefully when those calls finish. A subsequent Get(name) triggers a
// fresh build() — which consults the dynamic registry for the up-to-date
// spec.
//
// RFC N: keyed by (tenant, name) — evicting tenant A's cached client for
// a name leaves tenant B's (same name, different URL) untouched. The
// substrate tool passes the def's own tenant (derived from RunIdentity)
// so eviction stays tenant-correct.
//
// Returns true if a connection was evicted.
func (p *Pool) Evict(tenant, name string) bool {
	return p.dropAll(func(s serverKey) bool { return s == serverKey{tenant, name} })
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

// CallReadsOnly implements tools.ReadOnlyCaller with the server's own word:
// readOnlyHint true, as sent. A tool with no hint is taken to write.
func (t *mcpTool) CallReadsOnly(json.RawMessage) bool {
	a := t.descriptor.Annotations
	return a != nil && a.ReadOnlyHint != nil && *a.ReadOnlyHint
}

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
	res, err := t.pool.callTool(ctx, caller, t.server, t.toolName, input)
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
	pol := t.pool.policyFor(ctx, t.server)
	return tools.Result{
		Text:           withUpstreamStructured(renderResult(ctx, t.server, t.toolName, input, res, pol), res.StructuredContent),
		IsError:        res.IsError,
		Images:         resultImages(res, pol),
		ImagesOptional: true, // the call is done; failing it would have it made again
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
