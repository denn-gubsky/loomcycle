package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// synctools.go — the MCP side of a document sync binding to an MCP-backed
// remote (RFC IC 3.6, P5). A sync outside a run calls a mounted MCP server's
// tools as the binding's subject: the identity on ctx (tools.RunIdentity: the
// binding's tenant and subject, no agent), so stored credentials ($cred:,
// $oauth:) resolve for that subject, user over tenant, as for the subject's own
// runs.
//
// It differs from the FluidUI feed caller (feedtools.go) on purpose: a sync
// writes, so a tool's destructiveHint does not refuse it; which tools a sync
// may call at all is the adapter's fixed list, asked by the caller in the
// Document tool together with the access-control rules and the audit line.
// This side holds the server to one the tenant or the operator configured and
// the tool to one the operator's tools filter shows, and bounds what it reads.

// syncHandshakeTimeout bounds the handshake that finds a server's tools.
const syncHandshakeTimeout = 15 * time.Second

// SyncTools calls the MCP tools of a document sync binding's server.
type SyncTools struct {
	Pool    *Pool
	Cfg     *config.Config
	Dynamic *DynamicRegistry
}

// SyncResult is one call's answer: the tool's text blocks joined, and whether
// the tool answered an error. structuredContent is not read: the adapters this
// serves parse the text a tool documents.
type SyncResult struct {
	Text    string
	IsError bool
}

// ErrSyncResultTooLarge is a result over the caller's byte cap.
var ErrSyncResultTooLarge = errors.New("the MCP tool's answer is over the sync's byte cap")

// ErrSyncServerUnavailable is a server the binding's tenant has not
// configured, or a tool the server does not show it.
var ErrSyncServerUnavailable = errors.New("the MCP server or tool is not available to this tenant")

// Call calls server's tool with args as the identity on ctx and returns its
// text, at most maxBytes of it. A server the tenant does not have, a tool the
// operator's filter hides and a result over the cap are refused; nothing else
// about the tool is judged here.
func (s *SyncTools) Call(ctx context.Context, server, tool string, args json.RawMessage, maxBytes int) (SyncResult, error) {
	if s == nil || s.Pool == nil {
		return SyncResult{}, fmt.Errorf("%w: MCP is not set up on this server", ErrSyncServerUnavailable)
	}
	tenant := tools.RunIdentity(ctx).TenantID
	spec, configured := lookup.MCPServer(s.Cfg, lookupDynView{s.Dynamic}, tenant, server)
	if !configured {
		return SyncResult{}, fmt.Errorf("%w: no MCP server %q", ErrSyncServerUnavailable, server)
	}
	hctx, cancel := context.WithTimeout(ctx, syncHandshakeTimeout)
	_, descs, err := s.Pool.Get(hctx, server)
	cancel()
	if err != nil {
		return SyncResult{}, syncReachError(ctx, server, err)
	}
	found := false
	for _, d := range ApplyToolsFilter(descs, spec.Tools) {
		if d.Name == tool {
			found = true
			break
		}
	}
	if !found {
		return SyncResult{}, fmt.Errorf("%w: MCP server %q has no tool %q (or the operator's tools filter hides it)", ErrSyncServerUnavailable, server, tool)
	}
	caller, _, err := s.Pool.Get(ctx, server)
	if err != nil {
		return SyncResult{}, syncReachError(ctx, server, err)
	}
	res, err := s.Pool.callTool(ctx, caller, server, tool, args)
	if err != nil {
		return SyncResult{}, syncCallError(ctx, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if c.Type != "text" {
			continue
		}
		if b.Len()+len(c.Text) > maxBytes {
			return SyncResult{}, ErrSyncResultTooLarge
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(c.Text)
	}
	return SyncResult{Text: b.String(), IsError: res.IsError}, nil
}

// syncReachError is a failed handshake. A credential the subject does not
// hold is said as such (it is what needs_reauth means); any other failure only
// that the server could not be reached, since the error may quote its URL.
func syncReachError(ctx context.Context, server string, err error) error {
	switch {
	case errors.Is(err, tools.ErrRunCredentialUnavailable):
		return fmt.Errorf("MCP server %q needs a credential the binding's subject does not hold: %w", server, tools.ErrRunCredentialUnavailable)
	case ctx.Err() != nil:
		return fmt.Errorf("the call to MCP server %q was cancelled: %w", server, ctx.Err())
	}
	return fmt.Errorf("MCP server %q could not be reached", server)
}

// syncCallError is a failed call, its class only: the error may quote the
// call's arguments, which hold document text.
func syncCallError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, tools.ErrRunCredentialUnavailable):
		return fmt.Errorf("the MCP server needs a credential the binding's subject does not hold: %w", tools.ErrRunCredentialUnavailable)
	case errors.Is(err, errCallTimeout), errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
		return fmt.Errorf("the MCP tool did not answer in time: %w", context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("the MCP call was cancelled: %w", context.Canceled)
	}
	return errors.New("the call to the MCP server failed")
}
