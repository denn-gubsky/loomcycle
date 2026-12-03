import { useState } from "react";
import type { DocEdge } from "../types";
import { isProposed, kindText, type ReviewT } from "../lib/statement";
import { useExT } from "../i18n/text";
import ChunkTarget from "./ChunkTarget";
import MermaidDiagram from "./Mermaid";
import { StatementMeta, StatementReview, type StatementRuling } from "./Statement";

// CrossReferences renders the RFC BN P4 cross-reference surface for a document:
//   - a References list for the SELECTED chunk (its outgoing + incoming edges),
//     each target clickable: a same-document one selects in place, a
//     cross-document one (↗) opens that document at the chunk.
//   - a collapsible whole-document relationship GRAPH (a Mermaid flowchart of the
//     document's edges), capped to the first N with a "show all" expand so a
//     heavily cross-linked document doesn't render an unreadable diagram. Its
//     nodes follow the same rule as the list.
// Fed by the paged get_edges load (all edges touching the document); renders
// nothing when the document has no edges. Since RFC FN each edge is a statement: a row
// also shows its status / method / verdict / validity / evidence, and a proposed
// one gets Accept / Reject when the host passes onRuleStatement.
export interface CrossReferencesProps {
  edges: DocEdge[];
  documentId: string;
  selectedId?: string;
  onSelectChunk: (id: string) => void;
  // Opens ANOTHER document at a chunk. Omitted → cross-document targets are
  // labels only.
  onOpenDocument?: (documentId: string, chunkId: string, title?: string) => void;
  // Rules on a proposed statement, then refetches the edges. Omitted → proposals
  // are shown but not reviewable here.
  onRuleStatement?: StatementRuling;
  // The edge list stopped before the end (the load's page cap): both the list
  // and the graph may be missing links, so the panel says so.
  incomplete?: boolean;
}

// GRAPH_CAP is the default number of edges the relationship graph draws before
// requiring an explicit "show all" (keeps a big graph readable + cheap).
const GRAPH_CAP = 24;

export default function CrossReferences({
  edges,
  documentId,
  selectedId,
  onSelectChunk,
  onOpenDocument,
  onRuleStatement,
  incomplete,
}: CrossReferencesProps) {
  const t = useExT();
  const [showGraph, setShowGraph] = useState(false);
  const [showAll, setShowAll] = useState(false);

  if (edges.length === 0) return null;

  const refs = selectedId
    ? edges.filter((e) => e.from_id === selectedId || e.to_id === selectedId)
    : [];
  const graphEdges = showAll ? edges : edges.slice(0, GRAPH_CAP);
  const graphDef = buildGraph(graphEdges, t);
  const followNode = (node: string) => {
    const hit = graphEndpoint(graphEdges, node);
    if (!hit) return;
    if (!hit.documentId || hit.documentId === documentId) onSelectChunk(hit.id);
    else onOpenDocument?.(hit.documentId, hit.id, hit.title);
  };

  return (
    <div className="doc-refs">
      {incomplete && (
        <p className="doc-refs-incomplete">{t("refs.incomplete", { count: edges.length })}</p>
      )}
      {selectedId && (
        <div className="doc-refs-list-wrap">
          <h4>{t("refs.heading")}</h4>
          {refs.length === 0 ? (
            <p className="doc-refs-empty">{t("refs.empty")}</p>
          ) : (
            <ul className="doc-refs-list">
              {refs.map((e, i) => (
                <RefRow
                  key={`${e.from_id}-${e.to_id}-${e.kind}-${i}`}
                  edge={e}
                  selectedId={selectedId}
                  documentId={documentId}
                  onSelectChunk={onSelectChunk}
                  onOpenDocument={onOpenDocument}
                  onRuleStatement={onRuleStatement}
                />
              ))}
            </ul>
          )}
        </div>
      )}

      <div className="doc-graph">
        <button type="button" className="doc-graph-toggle" onClick={() => setShowGraph((s) => !s)}>
          {showGraph ? "▼" : "▶"} {t("refs.graph", { count: edges.length })}
        </button>
        {showGraph && (
          <>
            <MermaidDiagram code={graphDef} onNodeClick={followNode} />
            {edges.length > GRAPH_CAP && (
              <button type="button" className="doc-graph-more" onClick={() => setShowAll((s) => !s)}>
                {showAll ? t("refs.showTop", { count: GRAPH_CAP }) : t("refs.showAll", { count: edges.length })}
              </button>
            )}
          </>
        )}
      </div>
    </div>
  );
}

export function RefRow({
  edge,
  selectedId,
  documentId,
  onSelectChunk,
  onOpenDocument,
  onRuleStatement,
}: {
  edge: DocEdge;
  selectedId: string;
  documentId: string;
  onSelectChunk: (id: string) => void;
  onOpenDocument?: (documentId: string, chunkId: string, title?: string) => void;
  onRuleStatement?: StatementRuling;
}) {
  const t = useExT();
  const outgoing = edge.from_id === selectedId;
  const otherId = outgoing ? edge.to_id : edge.from_id;
  const otherTitle = outgoing ? edge.to_title : edge.from_title;
  const otherDoc = outgoing ? edge.to_document_id : edge.from_document_id;
  return (
    <li className="doc-ref">
      <span className="doc-ref-kind">{kindText(edge.kind, t)}</span>
      <span className="doc-ref-arrow" aria-hidden>
        {outgoing ? "→" : "←"}
      </span>
      <ChunkTarget
        id={otherId}
        title={otherTitle}
        targetDocumentId={otherDoc}
        documentId={documentId}
        onSelectChunk={onSelectChunk}
        onOpenDocument={onOpenDocument}
      />
      <StatementMeta statement={edge} />
      {onRuleStatement && isProposed(edge) && (
        <StatementReview id={edge.id!} onRule={onRuleStatement} />
      )}
    </li>
  );
}

// buildGraph renders the document's edges as a Mermaid left-to-right flowchart.
// Node ids are the chunk ids (prefixed + stripped to mermaid-safe chars); labels
// are the endpoint titles, sanitized of mermaid metacharacters and truncated.
// Mermaid dedups nodes by id, so re-declaring a node's label across edges is fine.
// A statement that does not hold yet (proposed) is drawn dotted. An edge's label
// is its kind as a reader sees it (`t`, English without one).
export function buildGraph(edges: DocEdge[], t?: ReviewT): string {
  const lines = ["graph LR"];
  for (const e of edges) {
    const from = `${nodeId(e.from_id)}["${label(e.from_title, e.from_id)}"]`;
    const to = `${nodeId(e.to_id)}["${label(e.to_title, e.to_id)}"]`;
    const kind = kindText(e.kind || "link", t).replace(/[|"]/g, " ");
    const arrow = e.status === "proposed" ? "-.->" : "-->";
    lines.push(`  ${from} ${arrow}|${kind}| ${to}`);
  }
  return lines.join("\n");
}

// graphEndpoint maps a drawn node back to the chunk it stands for, with the
// document that chunk lives in — what a click on the node needs to follow it.
export function graphEndpoint(
  edges: DocEdge[],
  node: string,
): { id: string; documentId?: string; title?: string } | undefined {
  for (const e of edges) {
    if (nodeId(e.from_id) === node) {
      return { id: e.from_id, documentId: e.from_document_id, title: e.from_title };
    }
    if (nodeId(e.to_id) === node) {
      return { id: e.to_id, documentId: e.to_document_id, title: e.to_title };
    }
  }
  return undefined;
}

export function nodeId(id: string): string {
  return "n" + id.replace(/[^a-zA-Z0-9]/g, "");
}

function label(title: string | undefined, id: string): string {
  const base = (title ?? "").replace(/["[\]{}|<>]/g, " ").replace(/\s+/g, " ").trim();
  const text = base || id.slice(0, 6);
  return text.length > 30 ? text.slice(0, 29) + "…" : text;
}
