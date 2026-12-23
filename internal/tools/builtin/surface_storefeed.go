package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Feeds from the core's own store (RFC IR §4.10): a document's chunk, or a
// read-only SQL Memory query.

// prepareStoreFeed reads a document or a sql feed's source once with the
// run's own authority, its hooks included, so a feed is stored only for what
// the run may read, and records whose authority later reads take.
func (s *Surface) prepareStoreFeed(ctx context.Context, name string, f fluid.Feed) (fluid.FeedSource, tools.Result, bool) {
	fail := func(res tools.Result) (fluid.FeedSource, tools.Result, bool) {
		res.Text = fmt.Sprintf("feed %s: %s", name, res.Text)
		return fluid.FeedSource{}, res, false
	}
	var src fluid.FeedSource
	if d := f.Document; d != nil {
		ref := feedChunk(d)
		if res, ok := checkRefGrant(ctx, ref, false, "Surface", "Write the text with op=data"); !ok {
			return fail(res)
		}
		if s.Docs == nil {
			return fail(workspaceRefusal("feeds_off", "documents are not available on this runtime"))
		}
		if _, _, res, ok := (refStores{Docs: s.Docs}).readChunk(ctx, ref); !ok {
			return fail(res)
		}
		src = feedToolSource(ctx, "Document")
		src.Scope = d.Scope
	} else {
		res, refusal, ok := s.query(ctx, fluid.RowSource{Scope: f.SQL.Scope, Query: f.SQL.Query})
		if !ok {
			return fail(refusal)
		}
		if _, err := rowObjects(res, min(len(res.Rows), fluid.MaxTableRows)); err != nil {
			return fail(workspaceRefusal("rows_unreadable", err.Error()))
		}
		src = feedToolSource(ctx, "Memory")
		src.Scope = f.SQL.Scope
	}
	src.Isolated = tools.RunIdentity(ctx).Isolated
	return src, tools.Result{}, true
}

func feedChunk(d *fluid.FeedDocument) dataRef {
	return dataRef{raw: "the feed's chunk", kind: refDocument, scope: d.Scope, chunkID: d.ChunkID}
}

// feedReadKey marks a sql feed's read for the SQL audit, which files it as a
// feed's and not as a request of the person's.
type feedReadKey struct{}

// ReadFeed reads a document or a sql feed's source outside a run, as the run
// that declared it: the surface's tenant and user, the feed's agent, the one
// scope it was declared on, held to eff, the caller's access-control rules
// as they stand now (fluidfeed.Authority made ctx and eff). A document's answer
// is the chunk as get_chunk returns it, a query's {rows, more}. The error
// goes into the surface's data, so it says no more than what failed.
func (s *Surface) ReadFeed(ctx context.Context, exp store.WorkspaceExposure, f fluid.StoredFeed, eff *authz.Effective) ([]byte, error) {
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: exp.TenantID, UserID: exp.UserID, Isolated: f.Source.Isolated})
	ctx = tools.WithAgentName(ctx, f.Source.Agent)
	scopes := []string{f.Source.Scope}
	ctx = tools.WithRunPolicy(ctx, tools.NarrowPolicyByACL(ctx, tools.RunPolicy{
		Tools:  []string{f.Source.Tool},
		Memory: tools.MemoryPolicyValue{AllowedScopes: scopes},
		SqlMem: tools.SqlMemPolicyValue{AllowedScopes: scopes},
	}, eff))
	if f.Document != nil {
		if s.Docs == nil {
			return nil, errors.New("documents are not available on this server")
		}
		in, _ := json.Marshal(map[string]string{"op": "get_chunk", "scope": f.Document.Scope, "id": f.Document.ChunkID})
		res, err := s.Docs.Execute(ctx, in)
		if err != nil || ctx.Err() != nil || res.IsError && res.Error != nil && res.Error.Category == tools.CategoryTransient {
			return nil, errors.New("the document's chunk could not be read now; tried again at the next interval")
		}
		if res.IsError {
			return nil, errors.New("the document's chunk could not be read: it is gone, or the caller may no longer read it")
		}
		return []byte(res.Text), nil
	}
	if s.Memory == nil || f.SQL == nil {
		return nil, errors.New("SQL Memory is not available on this server")
	}
	res, failure := s.Memory.SQLQuery(context.WithValue(ctx, feedReadKey{}, true), f.SQL.Scope, f.SQL.Query, nil)
	if failure != nil {
		return nil, fmt.Errorf("the query failed (%s)", failure.Code)
	}
	n := min(len(res.Rows), fluid.MaxTableRows)
	rows, err := rowObjects(res, n)
	if err != nil {
		return nil, errors.New("the query's columns changed: two have one name")
	}
	return json.Marshal(map[string]any{"rows": rows, "more": res.Truncated || len(res.Rows) > n})
}
