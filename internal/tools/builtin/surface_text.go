package builtin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// maxTextsPerCommand bounds the chunks one command reads for its texts; a
// chunk named twice is read once.
const maxTextsPerCommand = 32

// pin reads what next, the tree a command makes from cur, takes from the
// store: its media (pinMedia) and its texts.
func (s *Surface) pin(ctx context.Context, tenantID string, cur, next fluid.Tree) (tools.Result, bool) {
	if refusal, ok := s.pinTexts(ctx, cur, next); !ok {
		return refusal, false
	}
	return s.pinMedia(ctx, tenantID, cur, next)
}

// pinTexts fills, in place, the texts next takes from a document's chunk
// (RFC IR §4.10), read with the run's own authority. A source with the
// revision the core wrote keeps the text cur shows for it, as pinned media
// do (Q3); one sent without a revision, with one cur does not hold or with
// another text is read afresh, so a text or a revision the agent wrote
// beside a source is never shown as the document's.
func (s *Surface) pinTexts(ctx context.Context, cur, next fluid.Tree) (tools.Result, bool) {
	sites, write := fluid.EditTexts(next)
	if len(sites) == 0 {
		return tools.Result{}, true
	}
	shown := map[fluid.TextSource]map[string]bool{}
	before, _ := fluid.EditTexts(cur)
	for _, site := range before {
		if site.Source.Revision == 0 {
			continue
		}
		if shown[site.Source] == nil {
			shown[site.Source] = map[string]bool{}
		}
		if text, ok := site.Text(); ok {
			shown[site.Source][text] = true
		}
	}
	type chunk struct {
		body     json.RawMessage
		revision int
	}
	read := map[fluid.TextSource]chunk{}
	total, most := 0, s.limits().TreeBytes()
	for _, site := range sites {
		if text, ok := site.Text(); ok && shown[site.Source][text] {
			continue
		}
		src := site.Source
		src.Revision = 0
		c, ok := read[src]
		if !ok {
			if len(read) >= maxTextsPerCommand {
				return workspaceRefusal("text_too_many", fmt.Sprintf("one command reads at most %d chunks; send the rest in a later patch", maxTextsPerCommand)), false
			}
			body, revision, refusal, ok := s.readText(ctx, site.Node, src)
			if !ok {
				return refusal, false
			}
			raw, err := json.Marshal(body)
			if err != nil {
				return workspaceRefusal("invalid_tree", err.Error()), false
			}
			c = chunk{body: raw, revision: revision}
			read[src] = c
		}
		// Counted before the tree is built: a small command may name one
		// long chunk in many nodes.
		if total += len(c.body); total > most {
			return workspaceRefusal("invalid_tree", fmt.Sprintf("node %q: the texts read from documents take over %d bytes, the most a tree may hold", site.Node, most)), false
		}
		if err := site.Set(c.body, c.revision); err != nil {
			return workspaceRefusal("invalid_tree", err.Error()), false
		}
	}
	if len(read) == 0 {
		return tools.Result{}, true
	}
	if err := write(); err != nil {
		return workspaceRefusal("invalid_tree", err.Error()), false
	}
	// The bodies count in the tree's bounds.
	if err := fluid.CheckTree(next.Root, s.limits()); err != nil {
		return workspaceRefusal("invalid_tree", err.Error()), false
	}
	return tools.Result{}, true
}

// readText is the body and revision of the chunk src names, read as the
// Document tool's get_chunk reads it for this run: its grant, its hooks, the
// document's rules.
func (s *Surface) readText(ctx context.Context, node string, src fluid.TextSource) (body string, revision int, refusal tools.Result, ok bool) {
	ref := dataRef{raw: "document:" + src.Scope + "/" + src.ChunkID, kind: refDocument, scope: src.Scope, chunkID: src.ChunkID}
	if res, ok := checkRefGrant(ctx, ref, false, "Surface", "Send the text itself"); !ok {
		return "", 0, res, false
	}
	if s.Docs == nil {
		return "", 0, workspaceRefusal("text_unavailable", "documents are not available on this runtime"), false
	}
	body, revision, refusal, ok = (refStores{Docs: s.Docs}).readChunk(ctx, ref)
	if !ok {
		refusal.Text = fmt.Sprintf("node %q: %s", node, refusal.Text)
	}
	if ok && (body == "" || revision < 1) {
		return "", 0, workspaceRefusal("text_empty", fmt.Sprintf("node %q: chunk %s has no text of its own; name the chunk that holds it (a section's text may be in its children)", node, src.ChunkID)), false
	}
	return body, revision, refusal, ok
}
