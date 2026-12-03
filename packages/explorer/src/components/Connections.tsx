import { useEffect, useState } from "react";
import type {
  Backlink,
  BrowseScope,
  DocScope,
  RelatedChunk,
  UnlinkedMention,
} from "../types";
import { useFormat } from "@loomcycle/i18n";
import { useExplorerData } from "../lib/dataLayer";
import { kindText } from "../lib/statement";
import { useExT } from "../i18n/text";
import type { ReviewPanel } from "../lib/bulkReview";
import ChunkTarget from "./ChunkTarget";
import ProposalReview from "./ProposalReview";
import { StatementMeta } from "./Statement";

// Connections is the RFC BS per-chunk connection surface, a collapsible companion
// to CrossReferences. It shows three lists for the SELECTED chunk, each fetched
// lazily (only once the section is expanded, and refetched when the selection
// changes while open — collapsed keeps the viewer quiet):
//   - Backlinks         — chunks that link TO this one ("what links here").
//   - Related           — semantic neighbours (vector similarity). REFUSES with no
//                          embedder configured → a muted note, not an error.
//   - Unlinked mentions — chunks that name this one but don't link it (candidates).
// Every target is clickable: a same-document one selects in place (onSelectChunk),
// a cross-document one (↗) opens that document at the chunk (onOpenDocument) —
// the same rule CrossReferences uses, through the same ChunkTarget.
//
// With `review` (RFC FS), the panel also lists the document's own proposals —
// whichever chunk is selected — with row selection and bulk Accept / Reject.
// The host passes it only when its data layer can rule in bulk.
export type ConnectionsReview = ReviewPanel;

export interface ConnectionsProps {
  documentId: string;
  selectedId?: string;
  scope: DocScope;
  browse?: BrowseScope;
  onSelectChunk: (id: string) => void;
  onOpenDocument?: (documentId: string, chunkId: string, title?: string) => void;
  // Bumped by the host when the document's edges changed (an operator ruled on a
  // proposal) so an open panel refetches its backlinks.
  refreshKey?: number;
  review?: ConnectionsReview;
}

const RELATED_LIMIT = 8;
const MENTIONS_LIMIT = 20;

// isEmbedderError recognizes the `related` op's refusal when the deployment has no
// embedder/vector backend, so the UI can say "not configured" rather than surface
// a raw error — related is a best-effort enhancement, never load-bearing.
function isEmbedderError(msg: string): boolean {
  return /embedder|embedding|vector|semantic|not configured/i.test(msg);
}

export default function Connections({
  documentId,
  selectedId,
  scope,
  browse,
  onSelectChunk,
  onOpenDocument,
  refreshKey,
  review,
}: ConnectionsProps) {
  const data = useExplorerData();
  const t = useExT();
  const format = useFormat();
  const [open, setOpen] = useState(false);
  const [loading, setLoading] = useState(false);
  const [loadedId, setLoadedId] = useState<string | undefined>(undefined);
  const [backlinks, setBacklinks] = useState<Backlink[]>([]);
  const [related, setRelated] = useState<RelatedChunk[]>([]);
  // The related op's refusal: no embedder (shown in the reader's words), or the
  // runtime's own text.
  const [relatedNote, setRelatedNote] = useState<{ notConfigured: true } | { text: string } | null>(null);
  const [mentions, setMentions] = useState<UnlinkedMention[]>([]);
  const [mentionsTruncated, setMentionsTruncated] = useState(false);

  // Fetch only while expanded AND a chunk is selected; the three reads are
  // independent (allSettled) so a `related` refusal never blanks backlinks/
  // mentions. Cancelled on unmount / re-selection so a stale resolution can't
  // clobber the newer one.
  useEffect(() => {
    if (!open || !selectedId) return;
    const id = selectedId;
    let cancelled = false;
    setLoading(true);
    Promise.allSettled([
      data.documentBacklinks(id, scope, browse),
      data.documentRelated(id, scope, browse, RELATED_LIMIT),
      data.documentUnlinkedMentions(id, scope, browse, MENTIONS_LIMIT),
    ]).then(([b, r, m]) => {
      if (cancelled) return;
      setBacklinks(b.status === "fulfilled" ? b.value.backlinks ?? [] : []);
      if (r.status === "fulfilled") {
        setRelated(r.value.related ?? []);
        setRelatedNote(null);
      } else {
        setRelated([]);
        const msg = r.reason instanceof Error ? r.reason.message : String(r.reason);
        setRelatedNote(isEmbedderError(msg) ? { notConfigured: true } : { text: msg });
      }
      if (m.status === "fulfilled") {
        setMentions(m.value.unlinked_mentions ?? []);
        setMentionsTruncated(!!m.value.truncated);
      } else {
        setMentions([]);
        setMentionsTruncated(false);
      }
      setLoadedId(id);
      setLoading(false);
    });
    return () => {
      cancelled = true;
    };
  }, [data, open, selectedId, scope, browse, refreshKey]);

  // The three lists differ only in which fields name the far chunk.
  const target = (id: string, title?: string, targetDocumentId?: string) => (
    <ChunkTarget
      id={id}
      title={title}
      targetDocumentId={targetDocumentId}
      documentId={documentId}
      onSelectChunk={onSelectChunk}
      onOpenDocument={onOpenDocument}
    />
  );
  // Data is current only when it was fetched for THIS selection and no fetch is in
  // flight — otherwise show "loading…" (this also covers the first frame after
  // expanding, before the effect sets loading, so no stale "none" flashes).
  const ready = !!(open && selectedId && !loading && loadedId === selectedId);

  return (
    <div className="doc-conn">
      <button
        type="button"
        className="doc-conn-toggle"
        onClick={() => setOpen((o) => !o)}
      >
        {open ? "▼" : "▶"} {t("connections.title")}
      </button>
      {open && (
        <div className="doc-conn-body">
          {review && (
            <ProposalReview
              documentId={documentId}
              proposals={review.proposals}
              incomplete={review.incomplete}
              scope={review.scope}
              browse={browse}
              onChanged={review.onChanged}
              onSelectChunk={onSelectChunk}
              onOpenDocument={onOpenDocument}
            />
          )}
          {!selectedId ? (
            <p className="doc-conn-empty">{t("connections.selectChunk")}</p>
          ) : !ready ? (
            <p className="doc-conn-empty">{t("connections.loading")}</p>
          ) : (
            <>
              <div className="doc-conn-group">
                <h5>{t("connections.backlinks")}</h5>
                {backlinks.length === 0 ? (
                  <p className="doc-conn-empty">{t("connections.none")}</p>
                ) : (
                  <ul className="doc-conn-list">
                    {backlinks.map((e, i) => (
                      <li className="doc-conn-row" key={`${e.from_id}-${e.kind}-${i}`}>
                        {target(e.from_id, e.from_title, e.from_document_id)}
                        <span className="doc-ref-kind">{kindText(e.kind, t)}</span>
                        {e.auto && (
                          <span className="doc-conn-auto" title={t("connections.autoTitle")}>
                            {t("connections.auto")}
                          </span>
                        )}
                        <StatementMeta statement={e} />
                      </li>
                    ))}
                  </ul>
                )}
              </div>

              <div className="doc-conn-group">
                <h5>{t("connections.related")}</h5>
                {relatedNote ? (
                  <p className="doc-conn-empty">
                    {"text" in relatedNote ? relatedNote.text : t("connections.relatedNotConfigured")}
                  </p>
                ) : related.length === 0 ? (
                  <p className="doc-conn-empty">{t("connections.none")}</p>
                ) : (
                  <ul className="doc-conn-list">
                    {related.map((r, i) => (
                      <li className="doc-conn-row" key={`${r.chunk_id}-${i}`}>
                        {target(r.chunk_id, r.title, r.document_id)}
                        <span className="doc-conn-score" title={t("connections.scoreTitle")}>
                          {format.number(r.score, { minimumFractionDigits: 2, maximumFractionDigits: 2 })}
                        </span>
                      </li>
                    ))}
                  </ul>
                )}
              </div>

              <div className="doc-conn-group">
                <h5>{t("connections.mentions")}</h5>
                {mentions.length === 0 ? (
                  <p className="doc-conn-empty">{t("connections.none")}</p>
                ) : (
                  <ul className="doc-conn-list">
                    {mentions.map((m, i) => (
                      <li className="doc-conn-row" key={`${m.chunk_id}-${i}`}>
                        {target(m.chunk_id, m.title, m.document_id)}
                      </li>
                    ))}
                    {mentionsTruncated && (
                      <li className="doc-conn-more" aria-hidden>
                        {t("connections.more")}
                      </li>
                    )}
                  </ul>
                )}
              </div>
            </>
          )}
        </div>
      )}
    </div>
  );
}
