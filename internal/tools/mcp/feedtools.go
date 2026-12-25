package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// feedtools.go — the MCP side of a FluidUI mcp feed (RFC HR §3.5, P4). A
// surface may name a tool of a registered MCP server that the core calls on
// an interval and picks values from. The tool is found as a run finds it:
// the server resolved for the run's tenant (tenant-dynamic, then static
// yaml, then shared dynamic), the operator's per-server tools filter
// applied. The call goes as the run's tenant, user and agent, so stored
// credentials ($cred:, $oauth:) resolve as for the run's own calls; the
// run's literal bearer and per-run credentials never reach a feed (RFC HR
// D20), and a server that needs them answers a feed error.

// MaxFeedResultBytes bounds what an mcp feed reads of a tool's result (RFC
// HR D9).
const MaxFeedResultBytes = 1 << 20

// feedHandshakeTimeout bounds the handshake that finds a server's tools.
const feedHandshakeTimeout = 10 * time.Second

// FeedTools finds and calls the MCP tools of mcp feeds.
type FeedTools struct {
	Pool    *Pool
	Cfg     *config.Config
	Dynamic *DynamicRegistry
}

// FeedError is why an mcp feed's call brought nothing: one line, safe to
// write into a surface's data model and to show its agent. It never holds a
// credential or the call's arguments.
type FeedError struct{ Line string }

func (e *FeedError) Error() string { return e.Line }

func feedErrorf(format string, a ...any) error {
	return &FeedError{Line: fmt.Sprintf(format, a...)}
}

// Describe is server's tool as the server lists it to the tenant of ctx's
// run, after the operator's tools filter. Every error is a *FeedError.
func (f *FeedTools) Describe(ctx context.Context, server, tool string) (ToolDescriptor, error) {
	tenant := tools.RunIdentity(ctx).TenantID
	spec, configured := lookup.MCPServer(f.Cfg, lookupDynView{f.Dynamic}, tenant, server)
	if !configured {
		return ToolDescriptor{}, feedErrorf("MCP server %q is not available to this run", server)
	}
	hctx, cancel := context.WithTimeout(ctx, feedHandshakeTimeout)
	defer cancel()
	_, descs, err := f.Pool.Get(hctx, server)
	if err != nil {
		return ToolDescriptor{}, feedReachError(ctx, server, err)
	}
	for _, d := range ApplyToolsFilter(descs, spec.Tools) {
		if d.Name == tool {
			return d, nil
		}
	}
	return ToolDescriptor{}, feedErrorf("MCP server %q has no tool %q (or the operator's tools filter hides it)", server, tool)
}

// Call calls server's tool with args for an mcp feed and returns what it
// produced as JSON: its structuredContent, else its first text block when
// that is JSON. The tool is found again first (Describe), so a tool the
// server has since marked destructive, or the operator has since filtered
// out, is not called. Every error is a *FeedError.
func (f *FeedTools) Call(ctx context.Context, server, tool string, args json.RawMessage) ([]byte, error) {
	d, err := f.Describe(ctx, server, tool)
	if err != nil {
		return nil, err
	}
	if d.DeclaresDestructive() {
		return nil, feedErrorf("MCP server %q now declares %s destructive (destructiveHint); the feed no longer calls it", server, tool)
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	caller, _, err := f.Pool.Get(ctx, server)
	if err != nil {
		return nil, feedReachError(ctx, server, err)
	}
	res, err := f.Pool.callTool(ctx, caller, server, tool, args)
	if err != nil {
		return nil, feedCallError(ctx, err)
	}
	if res.IsError {
		return nil, feedErrorf("the tool answered an error")
	}
	if b := bytes.TrimSpace(res.StructuredContent); len(b) > 0 && !bytes.Equal(b, []byte("null")) {
		return feedJSON(b)
	}
	for _, c := range res.Content {
		if c.Type != "text" {
			continue
		}
		return feedJSON([]byte(c.Text))
	}
	return nil, feedErrorf("the tool answered no structured content and no text")
}

// feedJSON bounds a result and holds it to JSON.
func feedJSON(b []byte) ([]byte, error) {
	if len(b) > MaxFeedResultBytes {
		return nil, feedErrorf("the tool's result is over %d bytes", MaxFeedResultBytes)
	}
	if !json.Valid(b) {
		return nil, feedErrorf("the tool's result is not JSON")
	}
	return b, nil
}

// feedReachError is a failed handshake as a feed's status line: a server
// whose handshake needs a credential a feed does not carry says so (RFC HR
// D20); any other failure only that the server could not be reached.
func feedReachError(ctx context.Context, server string, err error) error {
	switch {
	case errors.Is(err, tools.ErrRunCredentialUnavailable):
		return feedCallError(ctx, err)
	case ctx.Err() != nil:
		return feedErrorf("the call was cancelled")
	}
	return feedErrorf("MCP server %q could not be reached", server)
}

// feedCallError is a failed call as a feed's status line. A credential the
// run cannot lend a feed is said as such: the error is written for the
// model and names only headers and credential names. Any other error may
// quote the server's URL or the call's arguments, so only its class is kept.
func feedCallError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, tools.ErrRunCredentialUnavailable):
		return feedErrorf("the server needs a credential a feed does not carry (a feed calls with stored credentials only, never the run's own bearer): %v", err)
	case errors.Is(err, errCallTimeout), errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
		return feedErrorf("the tool did not answer in time")
	case errors.Is(err, context.Canceled):
		return feedErrorf("the call was cancelled")
	}
	return feedErrorf("the call to the MCP server failed")
}
