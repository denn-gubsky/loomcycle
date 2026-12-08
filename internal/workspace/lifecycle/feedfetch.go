package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
)

// feedfetch.go — a FluidUI route feed's request (RFC HR §3.3, P3). The core
// polls a route the surface's workspace holds and writes what it picks into
// the surface's data model. The request goes through Egress, the same gate a
// session's request does: the workspace's own grant, the path kept under the
// route's URL, the credential added by the core, netguard at dial, the audit
// line and the per-workspace rate and byte limits. A feed adds no way out.

// MaxFeedAnswerBytes bounds the answer a route feed reads (RFC HR D9).
const MaxFeedAnswerBytes = 1 << 20

// FeedError is why a route feed's request brought nothing: one line, safe to
// write into the surface's data model and to show the agent. It never holds
// a credential, a header or the request's query.
type FeedError struct{ Line string }

func (e *FeedError) Error() string { return e.Line }

func feedErrorf(format string, a ...any) error {
	return &FeedError{Line: fmt.Sprintf(format, a...)}
}

// FeedFetch GETs path under route for the surface of workspace workspaceID
// and returns the answer, which must be JSON. Every failure is a *FeedError.
// The workspace's row is read again for each request, so a route the
// workspace no longer holds, or a workspace released, ends the fetch.
func (m *Manager) FeedFetch(ctx context.Context, tenantID, workspaceID, route, path string) ([]byte, error) {
	row, err := m.store.WorkspaceGet(ctx, tenantID, workspaceID)
	if err != nil {
		return nil, feedErrorf("the surface's workspace cannot be read")
	}
	resp, err := m.Egress(ctx, row, egress.Request{
		Route:  route,
		Method: http.MethodGet,
		Path:   path,
		Header: http.Header{"Accept": {"application/json"}},
	})
	if err != nil {
		return nil, feedRequestError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.Status < 200 || resp.Status > 299 {
		return nil, feedErrorf("upstream answered %d", resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); !jsonMediaType(ct) {
		return nil, feedErrorf("the answer is not JSON (%s)", mediaTypeOf(ct))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxFeedAnswerBytes+1))
	switch {
	case errors.Is(err, egress.ErrByteBudget):
		return nil, feedErrorf("route %q: this workspace's byte budget for the route is spent", route)
	case err != nil:
		return nil, feedRequestError(ctx, err)
	case len(b) > MaxFeedAnswerBytes:
		return nil, feedErrorf("the answer is over %d bytes", MaxFeedAnswerBytes)
	}
	return b, nil
}

// feedRequestError is a failed request as a feed's status line. A refusal's
// reason is written to be shown; any other error may hold the URL with its
// query, so only its class is kept.
func feedRequestError(ctx context.Context, err error) error {
	var ref *egress.Refusal
	switch {
	case errors.As(err, &ref):
		return feedErrorf("%s", ref.Reason)
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
		return feedErrorf("the upstream did not answer in time")
	case errors.Is(err, context.Canceled):
		return feedErrorf("the request was cancelled")
	}
	return feedErrorf("the upstream could not be reached")
}

// jsonMediaType reports whether a Content-Type is JSON: application/json or
// any type ending in +json.
func jsonMediaType(ct string) bool {
	mt := mediaTypeOf(ct)
	return mt == "application/json" || strings.HasSuffix(mt, "+json")
}

// mediaTypeOf is a Content-Type's media type, lowercased, without its
// parameters; "none" for none.
func mediaTypeOf(ct string) string {
	if strings.TrimSpace(ct) == "" {
		return "none"
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return "unreadable"
	}
	return mt
}
