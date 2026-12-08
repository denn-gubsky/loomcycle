package http

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A merge dedup folds a dropped near-duplicate's key and text into the hit that
// survives it (merged_from). On the off-run search a read-denied document's chunk
// must not ride into a readable hit that way.

// dedupRestrictedMarker appears only in the read-denied document's text.
const dedupRestrictedMarker = "zqrestrictedmarker"

// cosineHitStore answers the vector leg as the real stores do: rows ordered by
// cosine similarity to the query, Score the cosine, Vector the stored embedding
// (store.MemorySearchEntry.Vector — without it dedup compares nothing). It has no
// full-text index, so the vector order is the whole ranking.
type cosineHitStore struct{ *idFilterStore }

func (c *cosineHitStore) SupportsFullText() bool { return false }

func (c *cosineHitStore) MemoryEmbedSearch(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID string,
	f store.MemorySearchFilter, q []float32, topK int) ([]store.MemorySearchEntry, error) {
	rows, err := c.idFilterStore.MemoryEmbedSearch(ctx, tenantID, scope, scopeID, f, q, 0)
	c.mu.Lock()
	for i := range rows {
		rows[i].Vector = c.embeds[tenantID+"|"+string(scope)+"|"+scopeID+"|"+rows[i].Key].Vector
		rows[i].Score = cosine(q, rows[i].Vector)
	}
	c.mu.Unlock()
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Score > rows[j].Score })
	if topK > 0 && len(rows) > topK {
		rows = rows[:topK]
	}
	return rows, err
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// newDedupACLServer files, in tenant A's tenant scope, a readable /kb/open/notes
// and a /kb/restricted/plan. The query embeds to [1,0,0,0]: the readable chunk
// sits on it and ranks first, the restricted one is 0.96 cosine-similar to it,
// so a merge dedup folds the restricted chunk into the readable hit.
func newDedupACLServer(t *testing.T) (s *Server, readable, restricted string) {
	t.Helper()
	s, fs, mgr := docFilterServer(t)
	s.store = &cosineHitStore{fs}
	d := &builtin.Document{Store: fs, SqlMem: mgr, Bus: channels.NewBus()}
	ctx := tools.WithAgentName(context.Background(), "doc-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", TenantID: "A"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}}
	})
	exec := func(in map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(in)
		res, err := d.Execute(ctx, b)
		if err != nil || res.IsError {
			t.Fatalf("Document %v: %v %s", in["op"], err, res.Text)
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(res.Text), &out)
		return out
	}
	seed := func(path, body string, vec []float32) string {
		t.Helper()
		doc := exec(map[string]any{"op": "create_document", "scope": "tenant", "title": "Doc " + path, "path": path})
		chunk := exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": doc["document_id"],
			"title": "Clause", "body": body})
		id, _ := chunk["id"].(string)
		if err := fs.MemoryEmbedSet(context.Background(), "A", store.MemoryScopeTenant, "", "doc.chunk:"+id,
			store.MemoryEmbedding{Provider: "test", Model: "stub", Dimension: 4, Vector: vec}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	readable = seed("/kb/open/notes", "supplier audit clause", []float32{1, 0, 0, 0})
	restricted = seed("/kb/restricted/plan", "supplier audit clause "+dedupRestrictedMarker, []float32{0.96, 0.28, 0, 0})
	return s, readable, restricted
}

func dedupACLMember(t *testing.T, deny string) auth.Principal {
	t.Helper()
	rules := []authz.Rule{{Effect: authz.Allow, Actions: []string{"read", "write"}, Resources: []string{"document:*", "memory:*", "sqlmem:*"}}}
	if deny != "" {
		rules = append(rules, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{deny}})
	}
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "A", ID: "bob"},
		Bindings: []authz.Binding{{ACL: "a", SubjectKind: authz.SubjectTenant}},
		ACLs:     map[string]authz.ACLVersion{"a": {ACL: authz.ACL{Name: "a", Rules: rules}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return auth.Principal{TenantID: "A", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate}, Effective: eff}
}

const dedupACLSearchBody = `{"query":"audit","scope":"tenant","top_k":10,"dedup":{"enabled":true,"threshold":0.9,"mode":"merge"}}`

// TestMemorySearchEndpoint_MergeDedupCarriesNoACLDeniedText — the denied chunk's
// text and key appear nowhere in the response, and the readable hit is kept; a
// caller nothing denies gets the restricted chunk folded into the readable hit.
func TestMemorySearchEndpoint_MergeDedupCarriesNoACLDeniedText(t *testing.T) {
	s, readable, restricted := newDedupACLServer(t)

	code, _, raw := searchAs(t, s, dedupACLMember(t, ""), dedupACLSearchBody)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, raw)
	}
	if !bytes.Contains(raw, []byte("merged_from")) || !bytes.Contains(raw, []byte(dedupRestrictedMarker)) {
		t.Fatalf("the restricted chunk was not merged into the readable hit for an unrestricted caller: %s", raw)
	}

	for name, deny := range map[string]string{
		"denied the restricted tree": "document:tenant:/kb/restricted/**",
		"denied every document":      "document:*",
	} {
		code, out, raw := searchAs(t, s, dedupACLMember(t, deny), dedupACLSearchBody)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", name, code, raw)
		}
		if bytes.Contains(raw, []byte(dedupRestrictedMarker)) || bytes.Contains(raw, []byte(restricted)) {
			t.Errorf("%s: a read-denied document's text or key came back: %s", name, raw)
		}
		if deny != "document:*" && !entryKeys(out)["doc.chunk:"+readable] {
			t.Errorf("%s: the readable hit is missing: %s", name, raw)
		}
	}
}
