package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
)

// A workspace program posts its surface's data (RFC HR §3.6, D13).
//
// A program in the session sends POST http://egress/_surface/<exposure_id>/data
// with the ops op=data takes. It comes up the same way as a request for a
// route: the worker knows the workspace by the socket or port the request
// arrived on, never by the request, and the dispatcher reads that
// workspace's row and holds it to the worker and to the ready state before
// it calls ProgramPost. ProgramPost then accepts the post only for a live
// surface of that same workspace, so a program reaches no other page,
// whatever id it names. Nothing leaves the runtime: the post is answered from
// the store.
//
// What it writes is the program's, so it is held to what the agent's own
// writes are: the same ops, the same bounds, never under /_feeds, and fenced
// as untrusted whenever the model reads the data (§7).

const (
	// surfacePostsPerSecond bounds a surface's posts (RFC HR §3.6): its
	// bucket refills at this rate and holds as many.
	surfacePostsPerSecond = 10
	// surfacePostSlack is what a post's body may hold past the data model's
	// bound: the ops' own keys and paths around the values.
	surfacePostSlack = 16 << 10
	// maxSurfaceBuckets bounds the surfaces whose post rate this replica
	// keeps; past it, buckets idle for a second are dropped, which forgets
	// nothing a full bucket would not grant anyway.
	maxSurfaceBuckets = 4096
)

// surfacePost is the body of a post: op=data's ops, and its base_rev.
type surfacePost struct {
	Ops     json.RawMessage `json:"ops"`
	BaseRev *int            `json:"base_rev,omitempty"`
}

// ProgramPost answers one post a workspace program sent to its surface's
// data: the dispatcher's surface function. row is the posting workspace, as
// the store holds it. Every answer is JSON: {"data_rev": n} on a write, or
// op=data's own refusal ({"error": code, "detail": ...}) under an HTTP
// status that says the same.
func (s *Surface) ProgramPost(ctx context.Context, row store.WorkspaceRow, req egress.Request) (*egress.Response, error) {
	if !s.Config.Enabled {
		return postAnswer(http.StatusForbidden, workspaceRefusal("surface_off", "this runtime does not show surfaces (workspace.surface.enabled is off)").Text), nil
	}
	id, ok := surfacePostTarget(req.Path)
	if !ok {
		return postAnswer(http.StatusNotFound, workspaceRefusal("not_found", "a surface's data is posted to http://egress/_surface/<exposure_id>/data").Text), nil
	}
	if req.Method != http.MethodPost {
		resp := postAnswer(http.StatusMethodNotAllowed, workspaceRefusal("invalid_argument", "a surface's data takes POST").Text)
		resp.Header.Set("Allow", http.MethodPost)
		return resp, nil
	}
	if !jsonContent(req.Header.Get("Content-Type")) {
		return postAnswer(http.StatusUnsupportedMediaType, workspaceRefusal("invalid_argument", "a post's body is JSON: send Content-Type: application/json").Text), nil
	}
	exp, found, err := s.postTarget(ctx, row, id)
	if err != nil {
		return postAnswer(http.StatusServiceUnavailable, workspaceRefusal("unavailable", "the surface cannot be read; try again").Text), nil
	}
	if !found {
		// The same answer for an id of another workspace's surface, a page
		// that is no surface, a closed one and none at all: a program
		// learns nothing of pages not its own workspace's.
		return postAnswer(http.StatusNotFound, workspaceRefusal("not_found", fmt.Sprintf("workspace %q shows no surface %q", row.Name, id)).Text), nil
	}
	if !s.posts.take(exp.ID, s.postTime()) {
		resp := postAnswer(http.StatusTooManyRequests, workspaceRefusal("rate_limited", fmt.Sprintf("a surface takes at most %d posts a second", surfacePostsPerSecond)).Text)
		resp.Header.Set("Retry-After", "1")
		return resp, nil
	}
	body, refusal, ok := s.readPost(req)
	if !ok {
		return refusal, nil
	}
	if len(body.Ops) == 0 {
		return postAnswer(http.StatusBadRequest, workspaceRefusal("invalid_argument", `a post needs "ops"`).Text), nil
	}
	ops, err := fluid.ParseDataOps(body.Ops)
	if err != nil {
		return postRefusal(dataRefusal(err)), nil
	}
	opt := s.dataOptions(body.BaseRev)
	d, res, ok := s.writeData(ctx, row, exp, func(cur fluid.Data) (fluid.Data, tools.Result, bool) {
		next, err := fluid.ApplyDataOps(cur, ops, opt)
		if err != nil {
			return fluid.Data{}, dataRefusal(err), false
		}
		return next, tools.Result{}, true
	})
	if !ok {
		return postRefusal(res), nil
	}
	out, _ := json.Marshal(map[string]int{"data_rev": d.Rev})
	return postAnswer(http.StatusOK, string(out)), nil
}

// surfacePostTarget is the exposure id a post's path names: <id>/data, with
// no query and nothing more.
func surfacePostTarget(path string) (string, bool) {
	id, rest, ok := strings.Cut(path, "/")
	if !ok || rest != "data" || id == "" || len(id) > 64 {
		return "", false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", false
		}
	}
	return id, true
}

// postTarget is the live surface of row's workspace whose id is id. Only that
// workspace's exposures are read, so an id of another's is simply not found.
func (s *Surface) postTarget(ctx context.Context, row store.WorkspaceRow, id string) (store.WorkspaceExposure, bool, error) {
	if s.Store == nil {
		return store.WorkspaceExposure{}, false, nil
	}
	live, err := s.Store.WorkspaceExposureListByWorkspace(ctx, row.TenantID, row.ID)
	if err != nil {
		return store.WorkspaceExposure{}, false, err
	}
	for _, e := range live {
		if e.ID == id && e.FluidTree != nil && e.WorkspaceID == row.ID && e.TenantID == row.TenantID {
			return e, true, nil
		}
	}
	return store.WorkspaceExposure{}, false, nil
}

// readPost reads and decodes a post's body, bounded by the data model's own
// bound and a little over: a body past it could never apply.
func (s *Surface) readPost(req egress.Request) (surfacePost, *egress.Response, bool) {
	if req.Body == nil {
		return surfacePost{}, postAnswer(http.StatusBadRequest, workspaceRefusal("invalid_argument", `a post's body is {"ops": [...]}`).Text), false
	}
	limit := s.maxDataBytes() + surfacePostSlack
	raw, err := io.ReadAll(io.LimitReader(req.Body, int64(limit)+1))
	if err != nil {
		return surfacePost{}, postAnswer(http.StatusBadRequest, workspaceRefusal("invalid_argument", "the post's body could not be read").Text), false
	}
	if len(raw) > limit {
		return surfacePost{}, postAnswer(http.StatusRequestEntityTooLarge, workspaceRefusal(fluid.DataCodeTooLarge, fmt.Sprintf("a post's body may be at most %d bytes", limit)).Text), false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p surfacePost
	if err := dec.Decode(&p); err != nil || dec.More() {
		return surfacePost{}, postAnswer(http.StatusBadRequest, workspaceRefusal("invalid_argument", `a post's body is {"ops": [...], "base_rev"?: n}`).Text), false
	}
	return p, nil, true
}

// jsonContent reports whether a Content-Type names JSON (application/json or
// a +json type).
func jsonContent(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && (mt == "application/json" || strings.HasPrefix(mt, "application/") && strings.HasSuffix(mt, "+json"))
}

// postRefusal answers a refusal of op=data's under the HTTP status its code
// means.
func postRefusal(res tools.Result) *egress.Response {
	code, _ := refusalParts(res)
	st := http.StatusBadRequest
	switch code {
	case fluid.DataCodeStaleRev, "conflict":
		st = http.StatusConflict
	case fluid.DataCodeTooLarge:
		st = http.StatusRequestEntityTooLarge
	case "not_found":
		st = http.StatusNotFound
	case "internal":
		st = http.StatusInternalServerError
	}
	if !res.IsError {
		st = http.StatusInternalServerError
	}
	return postAnswer(st, res.Text)
}

// postAnswer is a JSON answer of status.
func postAnswer(status int, body string) *egress.Response {
	b := []byte(body + "\n")
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", fmt.Sprint(len(b)))
	h.Set("Cache-Control", "no-store")
	return &egress.Response{Status: status, Header: h, Body: io.NopCloser(bytes.NewReader(b))}
}

// postTime is now for the post buckets.
func (s *Surface) postTime() time.Time {
	if s.postNow != nil {
		return s.postNow()
	}
	return time.Now()
}

// postRate is each surface's post bucket on this replica. A surface's feeds
// run on one replica, but its programs' posts may come through any the
// worker is attached to, so a surface may take up to the rate on each:
// enough to stop a runaway loop, which is what the bound is for.
type postRate struct {
	mu      sync.Mutex
	buckets map[string]*postBucket
}

type postBucket struct {
	tokens float64
	at     time.Time
}

// take spends one of id's posts at now, and reports whether there was one.
func (r *postRate) take(id string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buckets == nil {
		r.buckets = map[string]*postBucket{}
	}
	b := r.buckets[id]
	if b == nil {
		if len(r.buckets) >= maxSurfaceBuckets {
			for k, v := range r.buckets {
				if now.Sub(v.at) >= time.Second {
					delete(r.buckets, k)
				}
			}
		}
		b = &postBucket{tokens: surfacePostsPerSecond, at: now}
		r.buckets[id] = b
	}
	if el := now.Sub(b.at).Seconds(); el > 0 {
		// Not min: a test file of this package declares its own, on ints.
		b.tokens += el * surfacePostsPerSecond
		if b.tokens > surfacePostsPerSecond {
			b.tokens = surfacePostsPerSecond
		}
	}
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
