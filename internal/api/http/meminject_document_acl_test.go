package http

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// Prompt assembly expands memory placeholders by reading the run's user scope,
// where document chunk bodies (and the facts a consolidator homes in them) share
// the keyspace. A caller whose access-control set denies reading a document must
// not get that document's text injected into the prompt, whichever placeholder
// reaches it and whichever run path assembles the prompt.

// injectRestrictedMarker appears only in the read-denied document's text.
const injectRestrictedMarker = "zqinjectmarker"

// injectACLStore answers the memory search legs as the real stores do: it
// applies the filter's key and provenance constraints (the vector double does
// not), fills each hit's Origin from its provenance row, and serves a full-text
// leg (every query word present in the value). Ranking order is the vector
// double's; it is not what these tests assert.
type injectACLStore struct{ *idFilterStore }

func (s *injectACLStore) passes(ctx context.Context, tenant string, scope store.MemoryScope, scopeID string,
	f store.MemorySearchFilter, e *store.MemorySearchEntry) bool {
	key := e.Key
	if prov, err := s.MemoryProvenanceGet(ctx, tenant, scope, scopeID, key); err == nil {
		e.Origin = prov.Origin
	}
	fact := store.IsFactOrigin(e.Origin)
	switch {
	case f.KeyPrefix != "" && !strings.HasPrefix(key, f.KeyPrefix),
		f.ExcludeKeyPrefix != "" && strings.HasPrefix(key, f.ExcludeKeyPrefix),
		f.ExcludeTracePrefix != "" && strings.HasPrefix(key, f.ExcludeTracePrefix),
		f.ExcludeUnitPrefix != "" && strings.HasPrefix(key, f.ExcludeUnitPrefix),
		f.ExcludeDocumentPrefix != "" && strings.HasPrefix(key, f.ExcludeDocumentPrefix) && !fact,
		f.Provenance == store.ProvenanceRequired && !fact,
		f.Provenance == store.ProvenanceAbsent && fact:
		return false
	}
	return true
}

func (s *injectACLStore) MemoryEmbedSearch(ctx context.Context, tenant string, scope store.MemoryScope, scopeID string,
	f store.MemorySearchFilter, q []float32, topK int) ([]store.MemorySearchEntry, error) {
	rows, err := s.idFilterStore.MemoryEmbedSearch(ctx, tenant, scope, scopeID, f, q, 0)
	out := rows[:0]
	for i := range rows {
		if s.passes(ctx, tenant, scope, scopeID, f, &rows[i]) {
			out = append(out, rows[i])
		}
	}
	if topK > 0 && len(out) > topK {
		out = out[:topK]
	}
	return out, err
}

func (s *injectACLStore) MemoryFullTextSearch(ctx context.Context, tenant string, scope store.MemoryScope, scopeID string,
	f store.MemorySearchFilter, query string, topK int) ([]store.MemorySearchEntry, error) {
	entries, _, err := s.MemoryList(ctx, tenant, scope, scopeID, "", 0)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	words := strings.Fields(strings.ToLower(query))
	var out []store.MemorySearchEntry
	for _, e := range entries {
		text := strings.ToLower(string(e.Value))
		all := len(words) > 0
		for _, w := range words {
			all = all && strings.Contains(text, w)
		}
		row := store.MemorySearchEntry{MemoryEntry: e, Score: 1}
		if all && s.passes(ctx, tenant, scope, scopeID, f, &row) {
			out = append(out, row)
		}
	}
	if topK > 0 && len(out) > topK {
		out = out[:topK]
	}
	return out, nil
}

// injectACLFixture files, in tenant A's user scope for alice, a readable
// /kb/open/notes and two restricted documents whose chunks carry the marker,
// homes a consolidated fact in one restricted chunk, and adds a plain note. Everything matches
// the query "supplier audit". Returns the restricted chunk id.
func injectACLFixture(t *testing.T) (*Server, string) {
	t.Helper()
	s, fs, mgr := docFilterServer(t)
	st := &injectACLStore{fs}
	s.store = st
	d := &builtin.Document{Store: st, SqlMem: mgr, Bus: channels.NewBus()}
	ctx := tools.WithAgentName(context.Background(), "doc-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", TenantID: "A"})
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
	embed := func(key string) {
		t.Helper()
		if err := st.MemoryEmbedSet(context.Background(), "A", store.MemoryScopeUser, "alice", key,
			store.MemoryEmbedding{Provider: "test", Model: "stub", Dimension: 4, Vector: []float32{1, 0, 0, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	seed := func(path, body string) string {
		t.Helper()
		doc := exec(map[string]any{"op": "create_document", "scope": "user", "title": "Doc " + path, "path": path})
		chunk := exec(map[string]any{"op": "create_chunk", "scope": "user", "document_id": doc["document_id"],
			"parent_id": doc["root_chunk_id"], "title": "Clause", "body": body})
		id, _ := chunk["id"].(string)
		if id == "" {
			t.Fatalf("create_chunk returned no id: %+v", chunk)
		}
		embed("doc.chunk:" + id)
		return id
	}
	seed("/kb/open/notes", "supplier audit clause readable")
	restricted := seed("/kb/restricted/plan", "supplier audit clause "+injectRestrictedMarker)
	// A second restricted document left as plain prose, for {{document:…}}: the
	// fact homed below replaces the first one's chunk body row.
	seed("/kb/restricted/brief", "supplier audit brief "+injectRestrictedMarker)
	// The restricted chunk's body row is made a consolidated fact — a doc.chunk:
	// row with provenance, which recalled_context's facts source returns. The
	// readable one stays a plain chunk, so the restricted fact is what recall finds.
	v, _ := json.Marshal("supplier audit fact " + injectRestrictedMarker)
	if err := st.MemorySetProvenance(context.Background(), "A", store.MemoryScopeUser, "alice", "doc.chunk:"+restricted, v, 0,
		store.MemoryProvenance{Origin: "consolidator", Class: "decision"}); err != nil {
		t.Fatal(err)
	}
	if err := st.MemorySet(context.Background(), "A", store.MemoryScopeUser, "alice", "notes/n1",
		json.RawMessage(`"supplier audit note readable"`), 0); err != nil {
		t.Fatal(err)
	}
	embed("notes/n1")
	return s, restricted
}

// injectACLSet is alice's compiled set: read/write on documents and memory, and
// when deny is set, a read deny on it.
func injectACLSet(t *testing.T, deny string) *authz.Effective {
	t.Helper()
	rules := []authz.Rule{{Effect: authz.Allow, Actions: []string{"read", "write"}, Resources: []string{"document:*", "memory:*", "sqlmem:*"}}}
	if deny != "" {
		rules = append(rules, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{deny}})
	}
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "A", ID: "alice"},
		Bindings: []authz.Binding{{ACL: "a", SubjectKind: authz.SubjectTenant}},
		ACLs:     map[string]authz.ACLVersion{"a": {ACL: authz.ACL{Name: "a", Rules: rules}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return eff
}

// injectPaths are the ways a run's prompt assembly receives its set: an HTTP
// run (the principal is on ctx too), a sub-agent (the parent's policy is on
// ctx), and a trigger-fired run or a resume (the set rides only on memInject).
func injectPaths(eff *authz.Effective) map[string]context.Context {
	base := authz.WithMode(context.Background(), authz.ModeCompat)
	return map[string]context.Context{
		"http run": auth.WithPrincipal(base, auth.Principal{TenantID: "A", Subject: "alice",
			Scopes: []string{auth.ScopeRunsCreate}, Effective: eff}),
		"sub-agent":         tools.UpdateRunPolicy(base, func(p *tools.RunPolicy) { p.ACL = eff }),
		"trigger or resume": base,
	}
}

// injectPrompts are the placeholders that can reach a document's text.
func injectPrompts(restricted string) map[string]config.AgentDef {
	op := func(p string) config.AgentDef { return config.AgentDef{SystemPrompt: p, OperatorAuthored: true} }
	return map[string]config.AgentDef{
		"search_request":   op("Context: {{memory:search_request}}"),
		"recalled_context": op("Context: {{memory:recalled_context}}"),
		"memory:search":    op("Context: {{memory:search:supplier audit}}"),
		"memory:key":       op("Context: {{memory:key:doc.chunk:" + restricted + "}}"),
		"document":         op("Context: {{document:/kb/restricted/brief#Clause}}"),
	}
}

func injectFor(s *Server, ctx context.Context, def config.AgentDef, eff *authz.Effective) string {
	got, _ := s.applyMemoryInjection(ctx, def, memInject{
		Tenant: "A", UserID: "alice", AgentName: "a", InitialInput: "supplier audit", ACL: eff,
	})
	return got.SystemPrompt
}

// TestMemoryInjection_ACLDeniedDocumentTextIsNotInjected — on every run path and
// for every placeholder that can reach document text, a read-denied document's
// text is absent from the assembled prompt, while the readable rows beside it
// still render.
func TestMemoryInjection_ACLDeniedDocumentTextIsNotInjected(t *testing.T) {
	s, restricted := injectACLFixture(t)
	for _, deny := range []string{"document:user:/kb/restricted/**", "document:*"} {
		eff := injectACLSet(t, deny)
		for path, ctx := range injectPaths(eff) {
			for name, def := range injectPrompts(restricted) {
				got := injectFor(s, ctx, def, eff)
				if strings.Contains(got, injectRestrictedMarker) {
					t.Errorf("deny %s, %s, %s: a read-denied document's text was injected:\n%s", deny, path, name, got)
				}
			}
			// The note beside the denied rows still renders.
			for _, name := range []string{"search_request", "recalled_context", "memory:search"} {
				if got := injectFor(s, ctx, injectPrompts(restricted)[name], eff); !strings.Contains(got, "supplier audit note readable") {
					t.Errorf("deny %s, %s, %s: the readable note is missing:\n%s", deny, path, name, got)
				}
			}
		}
	}
}

// TestMemoryInjection_CallerWithoutDenyStillSeesDocumentText — a caller whose
// set denies nothing, and a run with no set at all, get the document text they
// got before.
func TestMemoryInjection_CallerWithoutDenyStillSeesDocumentText(t *testing.T) {
	s, restricted := injectACLFixture(t)
	for setName, eff := range map[string]*authz.Effective{"no deny": injectACLSet(t, ""), "no set": nil} {
		for path, ctx := range injectPaths(eff) {
			for name, def := range injectPrompts(restricted) {
				if got := injectFor(s, ctx, def, eff); !strings.Contains(got, injectRestrictedMarker) {
					t.Errorf("%s, %s, %s: the document text is missing:\n%s", setName, path, name, got)
				}
			}
		}
	}
}

// TestMemoryInjection_ShadowModeDenyStillInjects — shadow mode records a
// divergence and enforces nothing, here as everywhere else.
func TestMemoryInjection_ShadowModeDenyStillInjects(t *testing.T) {
	s, restricted := injectACLFixture(t)
	eff := injectACLSet(t, "document:user:/kb/restricted/**")
	ctx := authz.WithMode(context.Background(), authz.ModeShadow)
	for name, def := range injectPrompts(restricted) {
		if got := injectFor(s, ctx, def, eff); !strings.Contains(got, injectRestrictedMarker) {
			t.Errorf("%s: shadow mode withheld the document text:\n%s", name, got)
		}
	}
}

// TestMemoryInjection_ACLCheckWithoutDocumentsWithholdsDocumentRows — with no
// SQL Memory to say which document a row belongs to, a caller whose set limits
// reading gets no document row injected (fail closed), and the run's prompt is
// still assembled with the rest.
func TestMemoryInjection_ACLCheckWithoutDocumentsWithholdsDocumentRows(t *testing.T) {
	s, restricted := injectACLFixture(t)
	s.sqlMem = nil
	eff := injectACLSet(t, "document:user:/kb/restricted/**")
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	for _, name := range []string{"search_request", "recalled_context", "memory:search", "memory:key"} {
		got := injectFor(s, ctx, injectPrompts(restricted)[name], eff)
		if strings.Contains(got, injectRestrictedMarker) || strings.Contains(got, "clause readable") {
			t.Errorf("%s: a document row was injected with no way to check it:\n%s", name, got)
		}
		if name != "memory:key" && !strings.Contains(got, "supplier audit note readable") {
			t.Errorf("%s: the note is missing:\n%s", name, got)
		}
	}
}

// TestSubAgentCallerSegment_ACLDeniedDocumentTextIsNotInjected — a team node's
// operator-authored system segment expands {{memory:search:…}} for the child,
// under the parent's set.
func TestSubAgentCallerSegment_ACLDeniedDocumentTextIsNotInjected(t *testing.T) {
	s, _ := injectACLFixture(t)
	eff := injectACLSet(t, "document:user:/kb/restricted/**")
	for path, ctx := range injectPaths(eff) {
		sys, _ := s.composeCallerText(ctx, memInject{Tenant: "A", UserID: "alice", AgentName: "a", ACL: eff},
			nil, nil, "Context: {{memory:search:supplier audit}}", "go", true, false)
		if strings.Contains(sys, injectRestrictedMarker) {
			t.Errorf("%s: a read-denied document's text was injected into the caller segment:\n%s", path, sys)
		}
		if !strings.Contains(sys, "supplier audit note readable") {
			t.Errorf("%s: the readable note is missing:\n%s", path, sys)
		}
	}
}
