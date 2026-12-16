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
	"github.com/denn-gubsky/loomcycle/internal/docremote/gdocs/gdocstest"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// RFC IC P5 (Google Docs): a document bound to a Google Doc, synced through a
// fake Google Docs MCP server behind the real MCP pool and the core's sync
// caller. The fake answers read_doc and update_doc from an in-memory doc
// (gdocstest) that applies batchUpdate as measured on 2026-12-16: atomic,
// refused whole on a stale writeControl.requiredRevisionId, the merge hazard
// modelled. No call reaches Google.

type fakeGDocs struct {
	mu    sync.Mutex
	doc   *gdocstest.Doc
	calls []string
	who   []tools.RunIdentityValue
	// afterRead runs once, after the next read_doc: another writer.
	afterRead func(g *gdocstest.Doc)
}

const fakeGDocsTools = `{"tools":[
 {"name":"read_doc","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},
 {"name":"update_doc","inputSchema":{"type":"object"},"annotations":{"destructiveHint":true}},
 {"name":"trash_file","inputSchema":{"type":"object"},"annotations":{"destructiveHint":true}}]}`

func (f *fakeGDocs) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case "initialize":
		return json.RawMessage(`{"protocolVersion":"` + mcp.ProtocolVersion + `","serverInfo":{"name":"gdocs","version":"1"},"capabilities":{}}`), nil
	case "tools/list":
		return json.RawMessage(fakeGDocsTools), nil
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
	doc := f.doc
	var hook func(*gdocstest.Doc)
	f.mu.Unlock()
	var text string
	isErr := false
	switch p.Name {
	case "read_doc":
		var a struct {
			DocumentID string `json:"documentId"`
		}
		_ = json.Unmarshal(p.Arguments, &a)
		if a.DocumentID != doc.ID {
			text, isErr = "Requested entity was not found.", true
			break
		}
		text = doc.Get()
		f.mu.Lock()
		hook, f.afterRead = f.afterRead, nil
		f.mu.Unlock()
	case "update_doc":
		text, isErr = doc.BatchUpdate(p.Arguments)
	default:
		text, isErr = "unknown tool", true
	}
	if hook != nil {
		hook(doc)
	}
	res, _ := json.Marshal(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr})
	return res, nil
}

func (f *fakeGDocs) Notify(context.Context, string, any) error { return nil }
func (f *fakeGDocs) Healthy() bool                             { return true }

func (f *fakeGDocs) toolCalls(name string) int {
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

// gdocsTestDoc is a fake Google Doc id.
const gdocsTestDoc = "fake-gdoc-id-0000000001"

type gdocsEnv struct {
	d    *Document
	ctx  context.Context
	f    *fakeGDocs
	g    *gdocstest.Doc
	sink *recordingSink
}

// newGDocsEnv is a Google Doc titled "Shared notes" with an H1 Intro (a
// paragraph) and an H1 Usage (a list).
func newGDocsEnv(t *testing.T) *gdocsEnv {
	t.Helper()
	d, ctx, _ := documentFixture(t)
	g := gdocstest.New(gdocsTestDoc, "Shared notes")
	g.Heading(1, "Intro")
	g.Para(gdocstest.Run{Text: "Hello "}, gdocstest.Run{Text: "world", Style: gdocstest.Style{Bold: true}}, gdocstest.Run{Text: "."})
	g.Heading(1, "Usage")
	g.Bullet(0, false, "run it")
	f := &fakeGDocs{doc: g}
	pool := mcp.NewPool(func(_, name string) (mcp.Caller, error) {
		if name != "gdocs" {
			return nil, errors.New("no such server")
		}
		return f, nil
	}, nil, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	d.Cfg = &config.Config{
		MCPServers: map[string]config.MCPServer{"gdocs": {Transport: "http", URL: "https://mcp.example.com/gdocs"}},
		DocumentSources: map[string]config.DocumentSource{
			"gd": {Kind: config.DocumentSourceKindGoogleDocs, Config: config.DocumentSourceConfig{MCPServer: "gdocs"}},
		},
	}
	d.SyncMCP = &mcp.SyncTools{Pool: pool, Cfg: d.Cfg, Dynamic: mcp.NewDynamicRegistry()}
	sink := &recordingSink{}
	d.Audit = sink
	return &gdocsEnv{d: d, ctx: ctx, f: f, g: g, sink: sink}
}

func (e *gdocsEnv) do(t *testing.T, ctx context.Context, body string) map[string]any {
	t.Helper()
	out, res := docExec(t, e.d, ctx, body)
	if res.IsError {
		t.Fatalf("%s: %s", body, res.Text)
	}
	return out
}

func (e *gdocsEnv) bind(t *testing.T, ctx context.Context, direction, rule string) string {
	t.Helper()
	docID := syncNewDoc(t, e.d, ctx, "Guide", "/kb/guide")
	e.do(t, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"gd","remote_ref":"https://docs.google.com/document/d/%s/edit","direction":%q,"conflict_rule":%q}`,
		docID, gdocsTestDoc, direction, rule))
	return docID
}

func (e *gdocsEnv) sync(t *testing.T, docID, direction string) map[string]any {
	t.Helper()
	return e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":%q}`, docID, direction))
}

func (e *gdocsEnv) exportClean(t *testing.T, docID string) string {
	t.Helper()
	out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"export_md","scope":"user","document_id":%q,"include_metadata":false}`, docID))
	return asStr(out["markdown"])
}

func (e *gdocsEnv) setBody(t *testing.T, docID, title, body string) {
	t.Helper()
	(&gitSyncEnv{d: e.d, ctx: e.ctx}).setBody(t, docID, title, body)
}

func (e *gdocsEnv) mcpAudit(tool, outcome string) int {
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

// paraText is the text of the doc's paragraphs, one per line.
func (e *gdocsEnv) paraText() string {
	var b strings.Builder
	for _, p := range e.g.Paragraphs() {
		b.WriteString(p.Text + "\n")
	}
	return b.String()
}

// ---- security ----

// The sync calls the server's tools as the binding's subject, under the
// subject's rules for invoke on mcp:<server>/<tool>: a rule that denies
// update_doc refuses the push before any write reaches the server, and the
// refusal is audited.
func TestDocumentSyncGDocs_TheSubjectsMCPRulesGateEachCall(t *testing.T) {
	e := newGDocsEnv(t)
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: "u1", Class: "member"},
		Bindings: []authz.Binding{{ACL: "acl", SubjectKind: authz.SubjectTenant}},
		ACLs: map[string]authz.ACLVersion{"acl": {ACL: authz.ACL{Name: "acl", Rules: []authz.Rule{
			{Effect: authz.Allow, Actions: []string{"read", "write", "delete", "link", "browse", "sync"}, Resources: []string{"document:*"}},
			{Effect: authz.Allow, Actions: []string{"invoke"}, Resources: []string{"mcp:gdocs/*"}},
			{Effect: authz.Deny, Actions: []string{"invoke"}, Resources: []string{"mcp:gdocs/update_doc"}},
		}}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := userDocCtx(e.ctx, eff)
	docID := e.bind(t, ctx, "push", "local")
	e.do(t, ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"pull"}`, docID))
	e.setBody(t, docID, "Usage", "- run it now")
	_, res := docExec(t, e.d, ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "may not invoke mcp:gdocs/update_doc") {
		t.Fatalf("push the subject may not make = %s", res.Text)
	}
	if e.f.toolCalls("update_doc") != 0 {
		t.Fatal("a refused write reached the server")
	}
	if e.mcpAudit("update_doc", syncMCPOutcomeRefused) != 1 {
		t.Errorf("the refused call was not audited: %+v", e.sink.evs)
	}
	// And a rule denying the read refuses the pull before the server is reached.
	eff2, _ := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: "u1", Class: "member"},
		Bindings: []authz.Binding{{ACL: "acl", SubjectKind: authz.SubjectTenant}},
		ACLs: map[string]authz.ACLVersion{"acl": {ACL: authz.ACL{Name: "acl", Rules: []authz.Rule{
			{Effect: authz.Allow, Actions: []string{"read", "write", "delete", "link", "browse", "sync"}, Resources: []string{"document:*"}},
			{Effect: authz.Deny, Actions: []string{"invoke"}, Resources: []string{"mcp:gdocs/read_doc"}},
		}}}}, Now: time.Now()})
	reads := e.f.toolCalls("read_doc")
	_, res = docExec(t, e.d, userDocCtx(e.ctx, eff2), fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"pull"}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "may not invoke mcp:gdocs/read_doc") || e.f.toolCalls("read_doc") != reads {
		t.Fatalf("pull with no invoke right = %s (reads %d -> %d)", res.Text, reads, e.f.toolCalls("read_doc"))
	}
}

// Only the adapter's two tools are reachable: any other (a Drive tool the
// same server offers) is refused before the server is reached, whatever the
// rules allow.
func TestDocumentSyncGDocs_OnlyReadDocAndUpdateDocAreCalled(t *testing.T) {
	e := newGDocsEnv(t)
	if len(gdocsSyncTools) != 2 || !gdocsSyncTools["read_doc"] || !gdocsSyncTools["update_doc"] {
		t.Fatalf("declared tools = %v, want read_doc and update_doc only", gdocsSyncTools)
	}
	c := &syncMCPCaller{d: e.d, b: syncBinding{TenantID: "tnt", Subject: "u1", Kind: config.DocumentSourceKindGoogleDocs},
		server: "gdocs", declared: gdocsSyncTools, target: "document:user:x"}
	_, err := c.call(e.ctx, "trash_file", map[string]any{"fileId": gdocsTestDoc})
	if !errors.Is(err, errSyncMCPRefused) {
		t.Fatalf("call of an undeclared tool = %v", err)
	}
	if e.f.toolCalls("trash_file") != 0 {
		t.Fatal("an undeclared tool reached the server")
	}
	if e.mcpAudit("trash_file", syncMCPOutcomeRefused) != 1 {
		t.Error("the refusal was not audited")
	}
}

// set_remote takes a Google Doc id or docs.google.com URL, never anything
// else, and a google_docs source binds documents one by one, not folders.
func TestDocumentSyncGDocs_SetRemoteTakesADocIDOrURLOnly(t *testing.T) {
	e := newGDocsEnv(t)
	docID := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")
	for _, ref := range []string{"../etc", "https://evil.example.com/document/d/" + gdocsTestDoc, "a b", "https://docs.google.com/spreadsheets/d/" + gdocsTestDoc} {
		_, res := docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"gd","remote_ref":%q}`, docID, ref))
		if !res.IsError {
			t.Errorf("remote_ref %q was taken", ref)
		}
	}
	_, res := docExec(t, e.d, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb","source":"gd","remote_ref":"abc"}`)
	if !res.IsError || !strings.Contains(res.Text, "git source only") {
		t.Errorf("folder binding to a google_docs source = %s", res.Text)
	}
}

// ---- the sync ----

// A first pull makes the document's parts from the doc's sections, a level
// below the title, takes the doc's opening text and its title, and calls the
// server as the binding's subject.
func TestDocumentSyncGDocs_FirstPullTakesSectionsAndTheTitle(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "pull", "local")
	out := e.sync(t, docID, "pull")
	if out["state"] != syncStateInSync || out["created"] != float64(2) || out["remote_revision"] != e.g.Revision() {
		t.Fatalf("first pull = %v", out)
	}
	got := e.exportClean(t, docID)
	for _, want := range []string{"# Shared notes", "## Intro\n\nHello **world**.", "## Usage\n\n- run it"} {
		if !strings.Contains(got, want) {
			t.Fatalf("after the first pull the document is %q, want %q in it", got, want)
		}
	}
	for _, w := range e.f.who {
		if w.TenantID != "tnt" || w.UserID != "u1" || w.AgentID != "" {
			t.Fatalf("a call went as %+v, want the binding's subject tnt/u1 and no agent", w)
		}
	}
	if e.mcpAudit("read_doc", "ok") != 1 {
		t.Errorf("the read was not audited once: %+v", e.sink.evs)
	}
}

// A push rewrites only the section that changed here, under the revision it
// read, and every heading keeps its headingId. The next sync in both
// directions finds the sides in step and writes nothing.
func TestDocumentSyncGDocs_PushRewritesOnlyTheChangedSectionAndKeepsHeadingIDs(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "both", "local")
	e.sync(t, docID, "pull")
	before := e.g.Paragraphs()

	e.setBody(t, docID, "Usage", "- run it\n- then __check__ it")
	out := e.sync(t, docID, "push")
	if out["state"] != syncStateInSync || out["written"] != true || out["outgoing"] != float64(1) {
		t.Fatalf("push = %v", out)
	}
	after := e.g.Paragraphs()
	if after[0].HeadingID != before[0].HeadingID || after[2].HeadingID != before[2].HeadingID || after[1].Text != "Hello world." {
		t.Fatalf("paragraphs after the push = %+v, before %+v", after, before)
	}
	if after[3].Text != "run it" || after[4].Text != "then check it" || after[4].ListID == "" || len(after[4].Styles) != 1 || after[4].Styles[0] != "b:check" {
		t.Fatalf("written list = %+v", after[3:])
	}
	again := e.sync(t, docID, "both")
	if again["state"] != syncStateInSync || again["written"] == true || again["outgoing"] != nil {
		t.Fatalf("sync after the push = %v, want in_sync and nothing written", again)
	}
}

// Both directions merge by section: a change made only there comes here, one
// made only here goes there, and a section changed on both sides keeps this
// side's text (rule local) on both, with a conflict record.
func TestDocumentSyncGDocs_BothMergesBySectionAndFilesAConflict(t *testing.T) {
	e := newGDocsEnv(t)
	e.g.Heading(2, "Details")
	e.g.Text("Deep text.")
	docID := e.bind(t, e.ctx, "both", "local")
	e.sync(t, docID, "both")

	e.g.ReplaceText("Hello world.", "Hello there.")
	e.g.ReplaceText("Deep text.", "Deep text, theirs.")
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
	if txt := e.paraText(); !strings.Contains(txt, "run it twice\n") || !strings.Contains(txt, "Deep text, ours.\n") {
		t.Fatalf("doc after both = %q", txt)
	}
}

// update_doc is guarded by the revision read: another writer between the read
// and the write gets the batch refused whole, and a sync in both directions
// reads again and retries; the other writer's change is merged, not lost.
func TestDocumentSyncGDocs_AStaleRevisionIsRefusedAndBothRetriesFromAFreshRead(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "both", "local")
	e.sync(t, docID, "both")
	e.setBody(t, docID, "Usage", "- run it now")
	e.f.mu.Lock()
	e.f.afterRead = func(g *gdocstest.Doc) { g.ReplaceText("Hello world.", "Hello from them.") }
	e.f.mu.Unlock()
	writes := e.g.Requests["insertText"]

	out := e.sync(t, docID, "both")
	// The first sync reads once; this one reads, is refused, reads again,
	// writes and reads back.
	if e.f.toolCalls("read_doc") != 4 || e.f.toolCalls("update_doc") != 2 {
		t.Fatalf("the sync did not read again after the refusal (reads %d, updates %d)", e.f.toolCalls("read_doc"), e.f.toolCalls("update_doc"))
	}
	if out["state"] != syncStateInSync || out["written"] != true {
		t.Fatalf("both after a concurrent edit = %v", out)
	}
	txt := e.paraText()
	if !strings.Contains(txt, "Hello from them.\n") || !strings.Contains(txt, "run it now\n") {
		t.Fatalf("doc = %q, want their change kept and ours written", txt)
	}
	if !strings.Contains(e.exportClean(t, docID), "Hello from them.") {
		t.Fatal("their change did not come here")
	}
	if e.g.Requests["insertText"] == writes {
		t.Fatal("nothing was written")
	}
}

// A one-way push that loses the race to another writer is refused whole; the
// fresh read then finds the other writer's change, and the push stops at
// remote_ahead (pull first), writing nothing over it.
func TestDocumentSyncGDocs_APushThatLosesTheRaceWritesNothingOverTheOtherChange(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "push", "local")
	e.sync(t, docID, "pull")
	e.setBody(t, docID, "Usage", "- run it now")
	e.f.mu.Lock()
	e.f.afterRead = func(g *gdocstest.Doc) { g.ReplaceText("Hello world.", "Hello from them.") }
	e.f.mu.Unlock()
	out := e.sync(t, docID, "push")
	if out["state"] != syncStateRemoteAhead || out["written"] == true || e.f.toolCalls("update_doc") != 1 {
		t.Fatalf("push under a racing writer = %v (updates %d)", out, e.f.toolCalls("update_doc"))
	}
	if txt := e.paraText(); !strings.Contains(txt, "Hello from them.\n") || strings.Contains(txt, "run it now") {
		t.Fatalf("doc = %q", txt)
	}
}

// A suggestion is not content: a doc whose only change is a pending
// suggestion is in step, nothing comes here and nothing is written there.
func TestDocumentSyncGDocs_ASuggestionAloneIsNoChange(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "both", "local")
	e.sync(t, docID, "both")
	before := e.exportClean(t, docID)
	e.g.Suggest("Hello ", "dear ")
	out := e.sync(t, docID, "both")
	if out["state"] != syncStateInSync || out["written"] == true || out["updated"] != float64(0) {
		t.Fatalf("sync after a suggestion = %v", out)
	}
	if e.exportClean(t, docID) != before {
		t.Fatal("a suggestion changed the document")
	}
}

// The merge hazard: a section's body rewritten in the doc never swallows the
// next heading; the heading after it keeps its style and headingId, and reads
// back as its own section.
func TestDocumentSyncGDocs_ABodyRewriteKeepsTheNextHeading(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "push", "local")
	e.sync(t, docID, "pull")
	usageID := e.g.Paragraphs()[2].HeadingID
	e.setBody(t, docID, "Intro", "First line.\n\n> quoted\n\n```\ncode\n```")
	out := e.sync(t, docID, "push")
	if out["state"] != syncStateInSync || out["written"] != true {
		t.Fatalf("push = %v", out)
	}
	var usage *gdocstest.Paragraph
	for _, p := range e.g.Paragraphs() {
		if p.Text == "Usage" {
			p := p
			usage = &p
		}
		if p.Text != "Intro" && p.Text != "Usage" && p.Named != "NORMAL_TEXT" {
			t.Fatalf("a body paragraph took a heading's style: %+v", p)
		}
	}
	if usage == nil || usage.HeadingID != usageID || usage.Named != "HEADING_1" {
		t.Fatalf("Usage heading after the push = %+v, want HEADING_1 %s", usage, usageID)
	}
}

// What the writer cannot render (a table, an image) is a refused part: the
// sync fails naming it, nothing is written there, and the binding records the
// failure. A section the doc holds a table in is pulled, but never written over.
func TestDocumentSyncGDocs_APartItCannotRenderIsRefusedByName(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "push", "local")
	e.sync(t, docID, "pull")
	e.setBody(t, docID, "Usage", "| a | b |\n| --- | --- |\n| 1 | 2 |")
	rev := e.g.Revision()
	_, res := docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID))
	if !res.IsError || !strings.Contains(res.Text, `"Usage" (a table)`) {
		t.Fatalf("push of a table = %s", res.Text)
	}
	if e.f.toolCalls("update_doc") != 0 || e.g.Revision() != rev {
		t.Fatal("a refused part reached the doc")
	}
	b := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID))
	if b["last_outcome"] != syncOutcomeFailed {
		t.Fatalf("binding = %v, want last_outcome failed", b)
	}
}

// The doc's title comes here; a title changed here stays here, and is never
// taken for a rename there by the next sync.
func TestDocumentSyncGDocs_TheTitleIsPulledAndARenameHereStaysHere(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "both", "local")
	e.sync(t, docID, "both")
	root := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, docID))
	rootID := asStr(root["root_chunk_id"])
	ch := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, rootID))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"title":"Our name","revision":%v}`, rootID, ch["revision"]))
	for i := 0; i < 2; i++ {
		out := e.sync(t, docID, "both")
		if out["state"] != syncStateInSync || out["written"] == true {
			t.Fatalf("sync %d after a rename here = %v", i, out)
		}
		if got := e.exportClean(t, docID); !strings.HasPrefix(got, "# Our name") {
			t.Fatalf("sync %d undid the rename here: %q", i, got)
		}
	}
	// Renamed there too: both sides renamed, so the rule (local) keeps ours and
	// files a conflict on the head.
	e.g.Title = "Their name"
	out := e.sync(t, docID, "both")
	if ids, _ := out["conflict_ids"].([]any); len(ids) != 1 || !strings.HasPrefix(e.exportClean(t, docID), "# Our name") {
		t.Fatalf("both renamed = %v, %q", out, e.exportClean(t, docID))
	}

	// A rename only there comes here.
	e2 := newGDocsEnv(t)
	doc2 := e2.bind(t, e2.ctx, "both", "local")
	e2.sync(t, doc2, "both")
	e2.g.Title = "Their name"
	if out := e2.sync(t, doc2, "both"); out["state"] != syncStateInSync {
		t.Fatalf("sync after a rename there = %v", out)
	}
	if got := e2.exportClean(t, doc2); !strings.HasPrefix(got, "# Their name") {
		t.Fatalf("a rename there did not come here: %q", got)
	}
}

// A held conflict is resolved by taking a side: the chosen text is written to
// the side that lacks it, and the next sync finds the part agreed.
func TestDocumentSyncGDocs_ResolveConflictWritesTheChosenTextToTheDoc(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "both", "hold")
	e.sync(t, docID, "both")
	e.g.ReplaceText("run it", "run it theirs")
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
	if !strings.Contains(e.paraText(), "run it ours\n") {
		t.Fatalf("doc = %q", e.paraText())
	}
	if again := e.sync(t, docID, "both"); again["state"] != syncStateInSync || again["written"] == true {
		t.Fatalf("sync after resolving = %v", again)
	}
}

// A part added here is inserted in the doc before the section it follows here,
// at its siblings' level; nothing removed here is removed there.
func TestDocumentSyncGDocs_PushInsertsANewPartAndRemovesNothing(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "push", "local")
	e.sync(t, docID, "pull")
	introID, _ := (&gitSyncEnv{d: e.d, ctx: e.ctx}).partID(t, docID, "Intro")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"after_id":%q,"title":"Setup","body":"Install it."}`, docID, introID))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, introID))
	out := e.sync(t, docID, "push")
	if out["written"] != true || out["state"] != syncStateDiverged {
		t.Fatalf("push = %v", out)
	}
	txt := e.paraText()
	setup, usage := strings.Index(txt, "Setup\nInstall it.\n"), strings.Index(txt, "Usage\n")
	if setup < 0 || usage < 0 || setup > usage || !strings.Contains(txt, "Intro\n") {
		t.Fatalf("doc = %q, want Setup before Usage and Intro kept", txt)
	}
	for _, p := range e.g.Paragraphs() {
		if p.Text == "Setup" && p.Named != "HEADING_1" {
			t.Fatalf("Setup = %+v, want HEADING_1 like its siblings", p)
		}
	}
}

// A doc gone (or no longer readable) leaves the binding remote_gone and writes
// nothing here.
func TestDocumentSyncGDocs_ADocGoneLeavesRemoteGone(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "pull", "local")
	e.sync(t, docID, "pull")
	e.f.mu.Lock()
	e.f.doc = gdocstest.New("another-doc-id-000", "x")
	e.f.mu.Unlock()
	out := e.sync(t, docID, "pull")
	if out["state"] != syncStateRemoteGone || out["written"] == true {
		t.Fatalf("pull of a gone doc = %v", out)
	}
	if !strings.Contains(e.exportClean(t, docID), "Hello **world**.") {
		t.Fatal("a gone doc changed the document")
	}
}

// diff_remote reads, writes nothing on either side, and reports the outgoing
// part.
func TestDocumentSyncGDocs_DiffRemoteWritesNothing(t *testing.T) {
	e := newGDocsEnv(t)
	docID := e.bind(t, e.ctx, "push", "local")
	e.sync(t, docID, "pull")
	e.setBody(t, docID, "Usage", "- changed here")
	rev := e.g.Revision()
	out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"diff_remote","scope":"user","id":%q,"direction":"push"}`, docID))
	if out["dry_run"] != true || out["outgoing"] != float64(1) || e.g.Revision() != rev || e.f.toolCalls("update_doc") != 0 {
		t.Fatalf("diff_remote = %v", out)
	}
}
