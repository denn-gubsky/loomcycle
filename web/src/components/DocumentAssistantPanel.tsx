import { useCallback } from "react";
import { type ChunkDetail, type ChunkRow, type DocScope } from "../api";
import { buildChunkTree, type ChunkNode } from "./DocumentChunkTree";
import AgentAssistantPanel from "./AgentAssistantPanel";
import { useKnowledgeT } from "../i18n/knowledge";

// DocumentAssistantPanel is the RFC AM Phase 3 Document Assistant: instead of a
// manual structural-editing UI, the operator types instructions and a
// `doc/manager` agent performs the Document ops (semantic import, move, link,
// delete). The run itself is AgentAssistantPanel's; this wrapper supplies the
// agent and the document's context.
//
// The first instruction is prefixed with a `[context]` block carrying the
// document OUTLINE (every chunk's title/type/status/id) + the SELECTED chunk's
// full content (title/fields/body), so the agent is grounded from turn one
// instead of having to blind-probe. Each steer keeps a lighter preamble with the
// live selection's current content. The run's user_id is the principal's
// subject, so the agent's Document tool (scope=user) operates on the same
// documents the viewer shows. onChanged fires at each turn boundary to refresh;
// onStopped fires when the run reaches a terminal state so the viewer closes the
// panel.

const ASSISTANT_AGENT = "doc/manager";
// The bundle that registers it, named in the hint when it is missing.
const ASSISTANT_BUNDLE = "bundles/document-agent";
// Cap the injected outline so a huge document can't blow up the first prompt.
const MAX_OUTLINE_CHUNKS = 200;

export interface DocumentAssistantPanelProps {
  documentId: string;
  scope: DocScope;
  selectedChunkId?: string;
  // The viewer's already-loaded structure + selected-chunk content, injected as
  // start context so the agent reads the document + selected chunk on turn one.
  chunks: ChunkRow[];
  selectedChunk: ChunkDetail | null;
  onChanged: () => void;
  // Called when the run stops (completed/cancelled/failed) so the viewer can
  // close the panel; `error` is set only on failure (so it isn't lost on close).
  onStopped: (error?: string) => void;
}

// outlineText renders the chunk hierarchy as an indented, body-less list
// (title + id + type/status), marking the selected chunk. Bounded by
// MAX_OUTLINE_CHUNKS so a large document degrades to "… use query_chunks".
function outlineText(chunks: ChunkRow[], selectedId?: string): string {
  const roots = buildChunkTree(chunks);
  const lines: string[] = [];
  let truncated = false;
  const walk = (n: ChunkNode, depth: number) => {
    if (lines.length >= MAX_OUTLINE_CHUNKS) {
      truncated = true;
      return;
    }
    const r = n.row;
    const meta = [r.type, r.status].filter(Boolean).join("/");
    const sel = r.id === selectedId ? "  ← selected" : "";
    lines.push(`${"  ".repeat(depth)}- ${r.title || "(untitled)"} [${r.id}${meta ? " " + meta : ""}]${sel}`);
    n.children.forEach((c) => walk(c, depth + 1));
  };
  roots.forEach((n) => walk(n, 0));
  if (truncated) lines.push(`  … (${chunks.length} chunks total — use Document op=query_chunks for the rest)`);
  return lines.join("\n");
}

// selectedBlock renders one chunk's full content for the agent to act on.
function selectedBlock(c: ChunkDetail): string {
  const meta = [c.type && `type=${c.type}`, c.status && `status=${c.status}`, `rev=${c.revision}`]
    .filter(Boolean)
    .join(" ");
  const fields = c.fields ? `\nfields: ${JSON.stringify(c.fields)}` : "";
  return `selected chunk [${c.id}] ${meta}\ntitle: ${c.title}${fields}\nbody:\n${c.body || "(empty)"}`;
}

export default function DocumentAssistantPanel({
  documentId,
  scope,
  selectedChunkId,
  chunks,
  selectedChunk,
  onChanged,
  onStopped,
}: DocumentAssistantPanelProps) {
  const tr = useKnowledgeT();

  // contextPreamble grounds the agent in the live document state. On the FIRST
  // turn it includes the full outline + selected-chunk content; later turns keep
  // a lighter block (the selected chunk's current content) — the agent already
  // has the outline and re-reads via query_chunks as it works.
  const contextPreamble = useCallback(
    (first: boolean) => {
      const id = selectedChunkId;
      const lines = [`[context] document_id=${documentId} scope=${scope}${id ? ` selected_chunk_id=${id}` : ""}`];
      if (first && chunks.length > 0) {
        lines.push("", "document outline (titles only — get_chunk for any body):", outlineText(chunks, id));
      }
      if (selectedChunk && selectedChunk.id === id) {
        lines.push("", selectedBlock(selectedChunk));
      }
      lines.push("[/context]");
      return lines.join("\n");
    },
    [documentId, scope, selectedChunkId, chunks, selectedChunk],
  );

  const metadata = useCallback(
    () => ({ document_id: documentId, scope, selected_chunk_id: selectedChunkId || "" }),
    [documentId, scope, selectedChunkId],
  );

  return (
    <AgentAssistantPanel
      agent={ASSISTANT_AGENT}
      bundle={ASSISTANT_BUNDLE}
      buildContext={contextPreamble}
      metadata={metadata}
      placeholder={tr("knowledge.assistant.placeholder")}
      onChanged={onChanged}
      onStopped={onStopped}
    />
  );
}
