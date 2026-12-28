package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// RFC IC P5: a document bound to a Skybits doc, synced through a fake Skybits
// MCP server behind the real MCP pool and the core's sync caller
// (mcp.SyncTools). The fake keeps a doc as sections, each its own HTML after a
// `<!-- @nodeId -->` marker, and answers read_document, document_history and
// edit_document as the live server did in P0 and P5's probes: an edit batch is
// atomic, an exact replace that finds no match rolls it back.

type fakeSection struct{ id, raw string }

type fakeSkybits struct {
	mu       sync.Mutex
	docID    string
	pre      string
	secs     []fakeSection
	revision int64
	nextID   int
	calls    []string
	// who is the run identity each tools/call came with.
	who []tools.RunIdentityValue
	// block answers every edit as the account's settings would refuse it.
	block bool
	// goneText, when set, is read_document's error for a doc id it does not hold.
	goneText string
	// afterRead runs once, after the next read_document: another writer.
	afterRead func(f *fakeSkybits)
}

func newFakeSkybits(docID string, secs ...string) *fakeSkybits {
	f := &fakeSkybits{docID: docID, revision: 1}
	for _, raw := range secs {
		f.secs = append(f.secs, fakeSection{id: f.newID(), raw: raw})
	}
	return f
}

func (f *fakeSkybits) newID() string {
	f.nextID++
	return fmt.Sprintf("node%04d", f.nextID)
}

func (f *fakeSkybits) html() string {
	var parts []string
	if f.pre != "" {
		parts = append(parts, f.pre)
	}
	for _, s := range f.secs {
		parts = append(parts, "<!-- @"+s.id+" -->\n"+s.raw)
	}
	return strings.Join(parts, "\n\n")
}

// edit changes the opening text or one section as another Skybits user would.
func (f *fakeSkybits) edit(t *testing.T, from, to string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(f.pre, from) {
		f.pre = strings.Replace(f.pre, from, to, 1)
		f.revision++
		return
	}
	for i, s := range f.secs {
		if strings.Contains(s.raw, from) {
			f.secs[i].raw = strings.Replace(s.raw, from, to, 1)
			f.revision++
			return
		}
	}
	t.Fatalf("fake skybits: nothing holds %q", from)
}

func (f *fakeSkybits) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.secs {
		out = append(out, s.id)
	}
	return out
}

func (f *fakeSkybits) toolCalls(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == name {
			n++
		}
	}
	return n
}

const fakeSkybitsTools = `{"tools":[
 {"name":"read_document","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},
 {"name":"document_history","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},
 {"name":"edit_document","inputSchema":{"type":"object"},"annotations":{"destructiveHint":true}},
 {"name":"trash_documents","inputSchema":{"type":"object"},"annotations":{"destructiveHint":true}}]}`

func (f *fakeSkybits) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case "initialize":
		return json.RawMessage(`{"protocolVersion":"` + mcp.ProtocolVersion + `","serverInfo":{"name":"skybits","version":"1"},"capabilities":{}}`), nil
	case "tools/list":
		return json.RawMessage(fakeSkybitsTools), nil
	case "tools/call":
	default:
		return nil, errors.New("unknown method " + method)
	}
	b, _ := json.Marshal(params)
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	_ = json.Unmarshal(b, &p)
	f.mu.Lock()
	f.calls = append(f.calls, p.Name)
	f.who = append(f.who, tools.RunIdentity(ctx))
	var text string
	isErr := false
	var hook func(*fakeSkybits)
	switch p.Name {
	case "read_document":
		var a struct {
			DocURL string `json:"doc_url"`
		}
		_ = json.Unmarshal(p.Arguments, &a)
		if f.goneText != "" && a.DocURL != f.docID {
			text, isErr = f.goneText, true
			break
		}
		out, _ := json.Marshal(map[string]any{"html": f.html(), "revision": f.revision})
		text = string(out)
		hook, f.afterRead = f.afterRead, nil
	case "document_history":
		var a struct {
			DocURL string `json:"doc_url"`
		}
		_ = json.Unmarshal(p.Arguments, &a)
		if f.goneText != "" && a.DocURL != f.docID {
			text, isErr = f.goneText, true
			break
		}
		out, _ := json.Marshal(map[string]any{"entries": []map[string]any{{"revision": f.revision}}})
		text = string(out)
	case "edit_document":
		text, isErr = f.applyEdit(p.Arguments)
	default:
		text, isErr = "unknown tool", true
	}
	f.mu.Unlock()
	if hook != nil {
		hook(f)
	}
	res, _ := json.Marshal(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr})
	return res, nil
}

func (f *fakeSkybits) Notify(context.Context, string, any) error { return nil }
func (f *fakeSkybits) Healthy() bool                             { return true }

// applyEdit applies a batch atomically: on any failure nothing changes.
func (f *fakeSkybits) applyEdit(args json.RawMessage) (string, bool) {
	if f.block {
		return "op[0]: Blocked by setting action.edit_document (Allowed with: review, direct). No changes were applied.", true
	}
	var in struct {
		DocURL     string `json:"doc_url"`
		Operations []struct {
			Op      string `json:"op"`
			Scope   string `json:"scope"`
			Exact   bool   `json:"exact"`
			Pattern string `json:"pattern"`
			Replace string `json:"replace"`
			Content string `json:"content"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.DocURL != f.docID {
		return "bad request", true
	}
	pre, secs := f.pre, append([]fakeSection(nil), f.secs...)
	find := func(id string) int {
		for i, s := range secs {
			if s.id == id {
				return i
			}
		}
		return -1
	}
	for i, op := range in.Operations {
		fail := func(why string) (string, bool) {
			return fmt.Sprintf("op[%d] %s: error — %s\nNo changes were applied — the batch is atomic. Fix the errors and retry the whole batch.", i, op.Op, why), true
		}
		switch op.Op {
		case "replace":
			if !op.Exact {
				return fail("this fake only takes exact replaces")
			}
			if op.Scope == "" {
				if strings.Count(pre, op.Pattern) != 1 {
					return fail("no match found")
				}
				pre = strings.Replace(pre, op.Pattern, op.Replace, 1)
				continue
			}
			at := find(op.Scope)
			if at < 0 {
				return fail("no section " + op.Scope)
			}
			if strings.Count(secs[at].raw, op.Pattern) != 1 {
				return fail("no match found")
			}
			secs[at].raw = strings.Replace(secs[at].raw, op.Pattern, op.Replace, 1)
		case "insert_before", "insert_after":
			if !strings.HasPrefix(op.Content, "<h") {
				if op.Op != "insert_before" || op.Scope != "" {
					return fail("this fake inserts text only at the document start")
				}
				pre = strings.TrimSpace(op.Content + "\n" + pre)
				continue
			}
			s := fakeSection{id: f.newID(), raw: op.Content}
			switch {
			case op.Scope == "" && op.Op == "insert_after":
				secs = append(secs, s)
			case op.Scope == "":
				secs = append([]fakeSection{s}, secs...)
			default:
				at := find(op.Scope)
				if at < 0 {
					return fail("no section " + op.Scope)
				}
				if op.Op == "insert_after" {
					at++
				}
				secs = append(secs[:at], append([]fakeSection{s}, secs[at:]...)...)
			}
		default:
			return fail("this fake does not take " + op.Op)
		}
	}
	f.pre, f.secs = pre, secs
	f.revision++
	return fmt.Sprintf("Recorded as revision %d.", f.revision), false
}

type skybitsEnv struct {
	d    *Document
	ctx  context.Context
	f    *fakeSkybits
	sink *recordingSink
}

const skybitsTestDoc = "f948b718-0000-4000-8000-000000000001"

func newSkybitsEnv(t *testing.T, secs ...string) *skybitsEnv {
	t.Helper()
	d, ctx, _ := documentFixture(t)
	f := newFakeSkybits(skybitsTestDoc, secs...)
	pool := mcp.NewPool(func(_, name string) (mcp.Caller, error) {
		if name != "skybits" {
			return nil, errors.New("no such server")
		}
		return f, nil
	}, nil, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	d.Cfg = &config.Config{
		MCPServers: map[string]config.MCPServer{"skybits": {Transport: "http", URL: "https://mcp.example.com/skybits"}},
		DocumentSources: map[string]config.DocumentSource{
			"sb": {Kind: config.DocumentSourceKindSkybits, Config: config.DocumentSourceConfig{MCPServer: "skybits"}},
		},
	}
	d.SyncMCP = &mcp.SyncTools{Pool: pool, Cfg: d.Cfg, Dynamic: mcp.NewDynamicRegistry()}
	sink := &recordingSink{}
	d.Audit = sink
	return &skybitsEnv{d: d, ctx: ctx, f: f, sink: sink}
}

func (e *skybitsEnv) do(t *testing.T, ctx context.Context, body string) map[string]any {
	t.Helper()
	out, res := docExec(t, e.d, ctx, body)
	if res.IsError {
		t.Fatalf("%s: %s", body, res.Text)
	}
	return out
}

func (e *skybitsEnv) bind(t *testing.T, ctx context.Context, title, path, direction, rule string) string {
	t.Helper()
	docID := syncNewDoc(t, e.d, ctx, title, path)
	e.do(t, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"sb","remote_ref":"https://skybits.ai/documents/%s","direction":%q,"conflict_rule":%q}`,
		docID, skybitsTestDoc, direction, rule))
	return docID
}

func (e *skybitsEnv) sync(t *testing.T, docID, direction string) map[string]any {
	t.Helper()
	return e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":%q}`, docID, direction))
}

func (e *skybitsEnv) exportClean(t *testing.T, docID string) string {
	t.Helper()
	out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"export_md","scope":"user","document_id":%q,"include_metadata":false}`, docID))
	return asStr(out["markdown"])
}

func (e *skybitsEnv) setBody(t *testing.T, docID, title, body string) {
	t.Helper()
	g := &gitSyncEnv{d: e.d, ctx: e.ctx}
	g.setBody(t, docID, title, body)
}

func (e *skybitsEnv) mcpAudit(tool, outcome string) int {
	e.sink.mu.Lock()
	defer e.sink.mu.Unlock()
	n := 0
	for _, ev := range e.sink.evs {
		if ev.Action == "document_sync_mcp" && ev.DocSyncMCPTool == tool && ev.DocSyncMCPOutcome == outcome {
			n++
		}
	}
	return n
}

const (
	sbIntro = "<h1>Intro</h1>\n<p>Hello <strong>world</strong>.</p>"
	sbUsage = "<h1>Usage</h1>\n<ul>\n<li>run it</li>\n</ul>"
	sbDeep  = "<h2>Details</h2>\n<p>Deep text.</p>"
)

// A first pull makes the document's parts from the doc's sections, each a
// level below the title, with the doc's HTML read as Markdown.
func TestDocumentSyncSkybits_FirstPullTakesTheDocsSectionsAsParts(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, sbDeep, sbUsage)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "pull", "local")
	out := e.sync(t, docID, "pull")
	if out["state"] != syncStateInSync || out["created"] != float64(3) || out["remote_revision"] != "1" {
		t.Fatalf("first pull = %v", out)
	}
	got := e.exportClean(t, docID)
	for _, want := range []string{"## Intro\n\nHello **world**.", "### Details\n\nDeep text.", "## Usage\n\n- run it"} {
		if !strings.Contains(got, want) {
			t.Fatalf("after the first pull the document is %q, want %q in it", got, want)
		}
	}
	if e.mcpAudit("read_document", "ok") != 1 {
		t.Errorf("the read was not audited once: %+v", e.sink.evs)
	}
	// The server is called as the binding's subject, never as the agent.
	for _, w := range e.f.who {
		if w.TenantID != "tnt" || w.UserID != "u1" || w.AgentID != "" {
			t.Fatalf("a call went as %+v, want the binding's subject tnt/u1 and no agent", w)
		}
	}
}

// A push writes only the section that changed here, as an exact replace of the
// section's HTML as read: the other sections and every nodeId stay. The next
// sync finds both sides where it left them through the change cursor alone.
func TestDocumentSyncSkybits_PushReplacesOnlyTheChangedSectionAndKeepsNodeIDs(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, sbUsage)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "both", "local")
	e.sync(t, docID, "pull")
	before := e.f.ids()

	e.setBody(t, docID, "Usage", "- run it\n- then __check__ it")
	out := e.sync(t, docID, "push")
	if out["state"] != syncStateInSync || out["written"] != true || out["outgoing"] != float64(1) {
		t.Fatalf("push = %v", out)
	}
	if got := e.f.ids(); strings.Join(got, ",") != strings.Join(before, ",") {
		t.Fatalf("nodeIds = %v, want %v kept", got, before)
	}
	if e.f.secs[0].raw != sbIntro {
		t.Errorf("an unchanged section was rewritten: %q", e.f.secs[0].raw)
	}
	if want := "<h1>Usage</h1>\n<ul>\n<li>run it</li>\n<li>then <strong>check</strong> it</li>\n</ul>"; e.f.secs[1].raw != want {
		t.Errorf("written section = %q, want %q", e.f.secs[1].raw, want)
	}

	reads := e.f.toolCalls("read_document")
	again := e.sync(t, docID, "both")
	if again["state"] != syncStateInSync || again["written"] == true {
		t.Fatalf("sync after the push = %v, want in_sync and nothing written", again)
	}
	if e.f.toolCalls("read_document") != reads {
		t.Errorf("a sync with nothing changed read the doc again (the change cursor was not used)")
	}
}

// Both directions merge by section: a change made only there comes here, one
// made only here goes there, and a section changed on both sides differently
// keeps this side's text (rule local) on both, with a conflict record.
func TestDocumentSyncSkybits_BothMergesBySectionAndFilesAConflict(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, sbUsage, sbDeep)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "both", "local")
	e.sync(t, docID, "both")

	e.f.edit(t, "Hello <strong>world</strong>.", "Hello there.")
	e.f.edit(t, "Deep text.", "Deep text, theirs.")
	e.setBody(t, docID, "Usage", "- run it twice")
	e.setBody(t, docID, "Details", "Deep text, ours.")

	out := e.sync(t, docID, "both")
	if out["state"] != syncStateInSync || out["updated"] != float64(1) {
		t.Fatalf("both = %v", out)
	}
	if ids, _ := out["conflict_ids"].([]any); len(ids) != 1 {
		t.Fatalf("conflict records = %v, want one", out["conflict_ids"])
	}
	got := e.exportClean(t, docID)
	if !strings.Contains(got, "## Intro\n\nHello there.") || !strings.Contains(got, "Deep text, ours.") {
		t.Fatalf("document after both = %q", got)
	}
	if !strings.Contains(e.f.html(), "<li>run it twice</li>") || !strings.Contains(e.f.html(), "<p>Deep text, ours.</p>") {
		t.Fatalf("doc after both = %q", e.f.html())
	}
}

// A part added here is inserted in the doc before the section it precedes, at
// its siblings' level; nothing removed here is removed there.
func TestDocumentSyncSkybits_PushInsertsANewPartBeforeTheNextSectionAndRemovesNothing(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, sbUsage)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "push", "local")
	e.sync(t, docID, "pull")
	introID, _ := (&gitSyncEnv{d: e.d, ctx: e.ctx}).partID(t, docID, "Intro")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"after_id":%q,"title":"Setup","body":"Install it."}`, docID, introID))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, introID))

	out := e.sync(t, docID, "push")
	if out["written"] != true {
		t.Fatalf("push = %v", out)
	}
	html := e.f.html()
	setup := strings.Index(html, "<h1>Setup</h1>\n<p>Install it.</p>")
	usage := strings.Index(html, "<h1>Usage</h1>")
	if setup < 0 || usage < 0 || setup > usage {
		t.Fatalf("doc = %q, want Setup inserted as h1 before Usage", html)
	}
	if !strings.Contains(html, "<h1>Intro</h1>") {
		t.Errorf("a part removed here was removed from the doc: %q", html)
	}
	if out["state"] != syncStateDiverged {
		t.Errorf("state = %v, want diverged (the doc keeps a part removed here)", out["state"])
	}
}

// Skybits has no revision check on writes: the exact replace is the check. A
// section another writer changed between the read and the write fails the
// whole batch, nothing is written, and the sync starts again from a fresh read.
func TestDocumentSyncSkybits_AnEditBetweenReadAndWriteRollsTheBatchBackAndRetries(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, sbUsage)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "both", "local")
	e.sync(t, docID, "both")
	e.setBody(t, docID, "Usage", "- run it now")
	e.f.mu.Lock()
	e.f.afterRead = func(f *fakeSkybits) { f.edit(t, "run it", "run it later") }
	e.f.mu.Unlock()

	out := e.sync(t, docID, "both")
	if e.f.toolCalls("read_document") < 3 {
		t.Fatalf("the sync did not read again after the batch was refused (reads: %d)", e.f.toolCalls("read_document"))
	}
	if ids, _ := out["conflict_ids"].([]any); len(ids) != 1 || out["state"] != syncStateInSync {
		t.Fatalf("both after a concurrent edit = %v, want the clash recorded and settled by the rule", out)
	}
	if !strings.Contains(e.f.html(), "<li>run it now</li>") {
		t.Fatalf("doc = %q, want this side's text (rule local)", e.f.html())
	}
}

// An edit the account's settings block is the outcome needs_review: nothing is
// counted as written, the base stays, and the next sync tries again.
func TestDocumentSyncSkybits_AnEditTheAccountBlocksLeavesNeedsReview(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, sbUsage)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "push", "local")
	e.sync(t, docID, "pull")
	e.setBody(t, docID, "Usage", "- run it now")
	e.f.block = true
	out := e.sync(t, docID, "push")
	if out["state"] != syncStateNeedsReview || out["written"] == true {
		t.Fatalf("blocked push = %v", out)
	}
	if b := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID)); b["state"] != syncStateNeedsReview {
		t.Fatalf("binding = %v", b)
	}
	e.f.block = false
	if out := e.sync(t, docID, "push"); out["state"] != syncStateInSync || out["written"] != true {
		t.Fatalf("push once allowed = %v", out)
	}
}

// The sync calls the server's tools as the binding's subject, under the
// subject's rules for invoke on mcp:<server>/<tool>: a rule that denies the
// edit tool refuses the push before any edit reaches the server, and the
// refusal is audited.
func TestDocumentSyncSkybits_TheSubjectsMCPRulesGateEachCall(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, sbUsage)
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: "u1", Class: "member"},
		Bindings: []authz.Binding{{ACL: "acl", SubjectKind: authz.SubjectTenant}},
		ACLs: map[string]authz.ACLVersion{"acl": {ACL: authz.ACL{Name: "acl", Rules: []authz.Rule{
			{Effect: authz.Allow, Actions: []string{"read", "write", "delete", "link", "browse", "sync"}, Resources: []string{"document:*"}},
			{Effect: authz.Allow, Actions: []string{"invoke"}, Resources: []string{"mcp:skybits/*"}},
			{Effect: authz.Deny, Actions: []string{"invoke"}, Resources: []string{"mcp:skybits/edit_document"}},
		}}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := userDocCtx(e.ctx, eff)
	docID := e.bind(t, ctx, "Guide", "/kb/guide", "push", "local")
	e.do(t, ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"pull"}`, docID))
	e.setBody(t, docID, "Usage", "- run it now")
	_, res := docExec(t, e.d, ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "may not invoke mcp:skybits/edit_document") {
		t.Fatalf("push the subject may not make = %s", res.Text)
	}
	if e.f.toolCalls("edit_document") != 0 {
		t.Fatal("a refused edit reached the server")
	}
	if e.mcpAudit("edit_document", syncMCPOutcomeRefused) != 1 {
		t.Errorf("the refused call was not audited: %+v", e.sink.evs)
	}
}

// Only the adapter's tools are reachable: any other tool is refused before
// the server is reached, whatever the server offers and whatever the rules
// allow.
func TestDocumentSyncSkybits_OnlyTheAdaptersToolsAreCalled(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro)
	c := &syncMCPCaller{d: e.d, b: syncBinding{TenantID: "tnt", Subject: "u1", Kind: config.DocumentSourceKindSkybits},
		server: "skybits", declared: skybitsSyncTools, target: "document:user:x"}
	_, err := c.call(e.ctx, "trash_documents", map[string]any{"doc_url": skybitsTestDoc})
	if !errors.Is(err, errSyncMCPRefused) {
		t.Fatalf("call of an undeclared tool = %v", err)
	}
	if e.f.toolCalls("trash_documents") != 0 {
		t.Fatal("an undeclared tool reached the server")
	}
	if e.mcpAudit("trash_documents", syncMCPOutcomeRefused) != 1 {
		t.Error("the refusal was not audited")
	}
}

// A server the binding's tenant has not mounted is not reached; the sync says
// so and leaves the binding in error.
func TestDocumentSyncSkybits_AServerTheTenantHasNotIsRefused(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "pull", "local")
	e.d.Cfg.MCPServers = nil
	_, res := docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "not available to this tenant") {
		t.Fatalf("sync through an unmounted server = %s", res.Text)
	}
	if len(e.f.calls) != 0 {
		t.Errorf("the server was called: %v", e.f.calls)
	}
}

// set_remote takes a Skybits doc id or URL, never anything else, and a
// Skybits source binds documents one by one, not folders.
func TestDocumentSyncSkybits_SetRemoteTakesADocIDOrURLOnly(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro)
	docID := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")
	for _, ref := range []string{"../etc", "https://skybits.ai/spaces/x", "a b"} {
		_, res := docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"sb","remote_ref":%q}`, docID, ref))
		if !res.IsError {
			t.Errorf("remote_ref %q was taken", ref)
		}
	}
	_, res := docExec(t, e.d, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb","source":"sb","remote_ref":"abc"}`)
	if !res.IsError || !strings.Contains(res.Text, "git source only") {
		t.Errorf("folder binding to a skybits source = %s", res.Text)
	}
}

// A held conflict is resolved by taking a side: the chosen text is written to
// the side that lacks it, by an exact replace of the section there, and the
// next sync finds the part agreed.
func TestDocumentSyncSkybits_ResolveConflictWritesTheChosenTextToTheDoc(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, sbUsage)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "both", "hold")
	e.sync(t, docID, "both")
	e.f.edit(t, "run it", "run it theirs")
	e.setBody(t, docID, "Usage", "- run it ours")
	out := e.sync(t, docID, "both")
	ids, _ := out["conflict_ids"].([]any)
	if out["state"] != syncStateConflicts || len(ids) != 1 {
		t.Fatalf("held both = %v", out)
	}
	res := e.do(t, e.ctx, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"local"}`, docID, asStr(ids[0])))
	if res["written_remote"] != true || res["written_local"] != false {
		t.Fatalf("resolve = %v", res)
	}
	if !strings.Contains(e.f.html(), "<li>run it ours</li>") {
		t.Fatalf("doc = %q", e.f.html())
	}
	if again := e.sync(t, docID, "both"); again["state"] != syncStateInSync || again["written"] == true {
		t.Fatalf("sync after resolving = %v", again)
	}
}

// A first push (no base) writes over the sections whose heading path is a part
// here and inserts the rest: no section is doubled and none is removed.
func TestDocumentSyncSkybits_FirstPushWritesOverMatchingSectionsWithoutDoubling(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro, "<h1>Theirs only</h1>\n<p>kept</p>")
	docID := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"import_md","scope":"user","document_id":%q,"markdown":"## Intro\n\nOurs.\n\n## Extra\n\nNew here.\n"}`, docID))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"sb","remote_ref":%q,"direction":"push"}`, docID, skybitsTestDoc))
	out := e.sync(t, docID, "push")
	if out["written"] != true {
		t.Fatalf("first push = %v", out)
	}
	html := e.f.html()
	if strings.Count(html, "<h1>Intro</h1>") != 1 || !strings.Contains(html, "<h1>Intro</h1>\n<p>Ours.</p>") {
		t.Fatalf("doc = %q, want Intro written over once", html)
	}
	if !strings.Contains(html, "<h1>Extra</h1>") || !strings.Contains(html, "<h1>Theirs only</h1>") {
		t.Fatalf("doc = %q, want Extra added and Theirs only kept", html)
	}
}

// A doc gone from Skybits leaves the binding remote_gone and writes nothing
// here; the document's source is not marked removed.
func TestDocumentSyncSkybits_ADocGoneFromSkybitsLeavesRemoteGone(t *testing.T) {
	e := newSkybitsEnv(t, sbIntro)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "pull", "local")
	e.sync(t, docID, "pull")
	e.f.mu.Lock()
	e.f.docID = "another"
	e.f.mu.Unlock()
	e.f.goneText = "Document not found."
	out := e.sync(t, docID, "pull")
	if out["state"] != syncStateRemoteGone || out["written"] == true || out["source_marked_removed"] == true {
		t.Fatalf("pull of a gone doc = %v", out)
	}
	if !strings.Contains(e.exportClean(t, docID), "Hello **world**.") {
		t.Fatal("a gone doc changed the document")
	}
}
