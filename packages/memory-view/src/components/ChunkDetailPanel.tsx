import { useEffect, useRef, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import type { Formatters } from "@loomcycle/i18n/catalog";
import { useMvT } from "../i18n/text";
import type { ChunkDetail, DocEdge, FactEntity, MemoryScope } from "../types";
import { useMemoryData } from "../lib/dataLayer";
import { loadFactEdges } from "../lib/edgePages";
import { factActions, factVerdict, vouchNotice } from "../lib/factVerdict";

// ChunkDetailPanel — the fact/chunk inspector shared by the FactViewer and the
// SearchPanel (a document hit opens the same detail). Given a (scope, chunkId)
// it fetches the chunk body + entity block (get_chunk) AND the edges of its
// document (get_edges), then renders — minimalistically, per RFC BV — a LIST of
// the supersession chain + relations, NOT a graph canvas (that is loomboard's
// job, on this same package).
//
// The two time axes are surfaced separately and explicitly, because conflating
// them is the classic bi-temporal bug: WORLD time (valid_at → invalid_at, when
// the fact was true) is a different question from BELIEF time (created_at →
// expired_at, when the store believed it). `retired` keys on expired_at.
export interface ChunkDetailPanelProps {
  scope: MemoryScope;
  /** Browse-by-subject override; forwarded to get_chunk + get_edges. */
  scopeId?: string;
  /** The chunk (fact) to inspect. */
  chunkId: string;
  /** Navigate the detail to another chunk (a supersession/relation target). */
  onNavigate?: (chunkId: string) => void;
  /** Called after a verdict is recorded, so a list showing this fact can refresh —
   *  withholding one removes it from the default view. */
  onVerdictRecorded?: () => void;
  /** Called with the chunk once it is read — a host that only had the chunk id
   *  (a search hit) learns its document this way. */
  onLoaded?: (chunk: ChunkDetail) => void;
}

export default function ChunkDetailPanel({
  scope,
  scopeId,
  chunkId,
  onNavigate,
  onVerdictRecorded,
  onLoaded,
}: ChunkDetailPanelProps) {
  const data = useMemoryData();
  const t = useMvT();
  const fmt = useFormat();
  // Held in a ref so a host passing an inline callback does not re-fetch the
  // chunk on every render.
  const onLoadedRef = useRef(onLoaded);
  onLoadedRef.current = onLoaded;
  const [chunk, setChunk] = useState<ChunkDetail | null>(null);
  const [edges, setEdges] = useState<DocEdge[]>([]);
  // The edge load stopped before the end of the document's list (its page cap).
  const [edgesIncomplete, setEdgesIncomplete] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  // A verdict needs a stated ground — the server refuses one without a reason, and it
  // should: a withheld fact whose reason nobody recorded is indistinguishable from a bug.
  const [arming, setArming] = useState<null | { good: boolean }>(null);
  const [reason, setReason] = useState("");
  const [saving, setSaving] = useState(false);

  const judge = async (good: boolean) => {
    if (!reason.trim()) return;
    setSaving(true);
    try {
      await data.judgeFact(
        scope,
        chunkId,
        good ? "supported" : "unsupported",
        reason.trim(),
        scopeId ? { scopeId } : undefined,
      );
      setArming(null);
      setReason("");
      // Re-read rather than patching local state: the server owns the confidence the
      // word maps to and stamps who judged, so anything reconstructed here would be a
      // guess at what it decided.
      const c = await data.getChunk(scope, chunkId, scopeId ? { scopeId } : undefined);
      setChunk(c);
      onVerdictRecorded?.();
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setErr(null);
    (async () => {
      try {
        const c = await data.getChunk(scope, chunkId, scopeId ? { scopeId } : undefined);
        if (cancelled) return;
        setChunk(c);
        onLoadedRef.current?.(c);
        // get_edges is document-scoped — pass the fact's document_id, then the
        // render filters to the edges that actually touch this chunk. A missing
        // document_id (defensive) means no chain to show, not an error.
        if (c.document_id) {
          const e = await loadFactEdges(data, scope, c.document_id, scopeId ? { scopeId } : undefined);
          if (cancelled) return;
          setEdges(e.edges);
          setEdgesIncomplete(e.incomplete);
        } else {
          setEdges([]);
          setEdgesIncomplete(false);
        }
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      } finally {
        if (!cancelled) setLoading(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [data, scope, scopeId, chunkId]);

  if (err) return <div className="err memory-err">{err}</div>;
  if (!chunk) return <div className="empty">{loading ? t("common.loading") : t("chunk.none")}</div>;

  const ent = chunk.entity;
  // Supersession chain, split by direction. The backend records a supersede as
  // an edge (from_id = the REPLACEMENT, to_id = the RETIRED fact), so:
  //   from_id === this  → this fact REPLACED to_id  (what it supersedes)
  //   to_id   === this  → from_id REPLACED this     (what superseded it)
  const supersedes = edges
    .filter((e) => e.kind === "supersedes" && e.from_id === chunkId)
    .map((e) => ({ id: e.to_id, title: e.to_title, type: e.to_type }));
  const supersededBy = edges
    .filter((e) => e.kind === "supersedes" && e.to_id === chunkId)
    .map((e) => ({ id: e.from_id, title: e.from_title, type: e.from_type }));
  // Any non-supersedes edge touching this chunk → a plain relation. Pick the
  // OTHER endpoint relative to this chunk.
  const related = edges
    .filter((e) => e.kind !== "supersedes" && (e.from_id === chunkId || e.to_id === chunkId))
    .map((e) =>
      e.from_id === chunkId
        ? { id: e.to_id, title: e.to_title, type: e.to_type, kind: e.kind }
        : { id: e.from_id, title: e.from_title, type: e.from_type, kind: e.kind },
    );

  return (
    <div className="fact-detail">
      <div className="fact-detail-head">
        <h4>{chunk.title || <span className="meta">{t("common.untitled")}</span>}</h4>
        <div className="fact-badges">
          {chunk.type && <span className="fact-type-badge">{chunk.type}</span>}
          {chunk.status && <span className="fact-status-badge">{chunk.status}</span>}
          {ent && <ClassBadge entity={ent} />}
          {ent?.retired && <span className="fact-retired-badge">{t("badge.retired")}</span>}
        </div>
      </div>

      {ent && (
        <>
          {/* Two time axes, kept visually distinct so world time and belief time
              are never read as the same thing. */}
          <div className="fact-axes">
            <div className="fact-axis">
              <span className="fact-axis-label">{t("chunk.worldTime")}</span>
              <span className="fact-axis-range">
                {fmtNanos(fmt, ent.valid_at)} <span className="fact-axis-arrow">→</span>{" "}
                {ent.invalid_at !== undefined ? fmtNanos(fmt, ent.invalid_at) : <em>{t("chunk.stillTrue")}</em>}
              </span>
            </div>
            <div className="fact-axis">
              <span className="fact-axis-label">{t("chunk.beliefTime")}</span>
              <span className="fact-axis-range">
                {fmtNanos(fmt, ent.created_at)} <span className="fact-axis-arrow">→</span>{" "}
                {ent.expired_at !== undefined ? fmtNanos(fmt, ent.expired_at) : <em>{t("chunk.stillBelieved")}</em>}
              </span>
            </div>
          </div>

          <dl className="fact-provenance mv-meta-grid">
            {ent.confidence !== undefined && (
              <>
                <dt>{t("chunk.confidence")}</dt>
                <dd>{fmt.percent(ent.confidence, 0)}</dd>
              </>
            )}
            {ent.origin && (
              <>
                <dt>{t("chunk.origin")}</dt>
                <dd><code>{ent.origin}</code></dd>
              </>
            )}
            {ent.natural_key && (
              <>
                <dt>{t("chunk.naturalKey")}</dt>
                <dd><code>{ent.natural_key}</code></dd>
              </>
            )}
            {ent.run_id && (
              <>
                <dt>{t("chunk.run")}</dt>
                <dd><code>{ent.run_id}</code></dd>
              </>
            )}
            {ent.session_id && (
              <>
                <dt>{t("chunk.session")}</dt>
                <dd><code>{ent.session_id}</code></dd>
              </>
            )}
          </dl>
        </>
      )}

      {(supersededBy.length > 0 || supersedes.length > 0) && (
        <div className="fact-chain">
          <div className="fact-chain-title">{t("chunk.chain")}</div>
          {supersededBy.length > 0 && (
            <EdgeList label={t("chunk.supersededBy")} refs={supersededBy} onNavigate={onNavigate} />
          )}
          {supersedes.length > 0 && (
            <EdgeList label={t("chunk.supersedes")} refs={supersedes} onNavigate={onNavigate} />
          )}
        </div>
      )}

      {related.length > 0 && (
        <div className="fact-chain">
          <div className="fact-chain-title">{t("chunk.related")}</div>
          <EdgeList refs={related} onNavigate={onNavigate} withKind />
        </div>
      )}

      {edgesIncomplete && (
        <div className="meta fact-edges-incomplete">
          {t("chunk.edgesIncomplete")}
        </div>
      )}

      <VerdictBlock
        entity={chunk.entity}
        arming={arming}
        reason={reason}
        saving={saving}
        onArm={(good) => {
          setArming({ good });
          setReason("");
        }}
        onReason={setReason}
        onCancel={() => setArming(null)}
        onSave={judge}
      />

      <div className="fact-body-label">{t("chunk.body")}</div>
      <pre className="fact-body">{chunk.body || ""}</pre>
    </div>
  );
}

// VerdictBlock — the evidence a fact was drawn from, whatever verdict it carries, and
// the two controls that let a person overrule the judge (RFC CC).
//
// THE SPAN IS SHOWN, NOT TUCKED AWAY. It is the thing the claim is checked against; a
// panel that hides it invites judging a claim on how plausible it reads, which is the
// failure the whole verified-writes line exists to prevent. A fact with no span says so
// in place of the quote — that fact can never be verified by anyone, which is a
// different state from merely unjudged.
function VerdictBlock({
  entity,
  arming,
  reason,
  saving,
  onArm,
  onReason,
  onCancel,
  onSave,
}: {
  entity?: FactEntity;
  arming: null | { good: boolean };
  reason: string;
  saving: boolean;
  onArm: (good: boolean) => void;
  onReason: (s: string) => void;
  onCancel: () => void;
  onSave: (good: boolean) => void;
}) {
  const t = useMvT();
  if (!entity) return null;
  const v = factVerdict(entity);
  const a = factActions(v);
  return (
    <div className="fact-verdict" data-state={v.state}>
      <div className="fact-verdict-head">
        <span className="fact-body-label">{t("verdict.evidence")}</span>
        <span className={"fact-verdict-badge fact-verdict-" + v.state}>{t(`verdict.state.${v.state}`)}</span>
      </div>
      {entity.source_quote ? (
        <blockquote className="fact-span">{entity.source_quote}</blockquote>
      ) : (
        <div className="fact-span fact-span-missing">
          {t("verdict.noSpan")}
        </div>
      )}
      {v.reason && (
        <div className="fact-verdict-reason">
          {v.byOperator
            ? t("verdict.saidOperator", { reason: v.reason })
            : v.judgedBy
              ? t("verdict.saidBy", { who: v.judgedBy, reason: v.reason })
              : t("verdict.saidEarlier", { reason: v.reason })}
        </div>
      )}
      <div className="fact-verdict-actions">
        {a.canMarkWrong && (
          <button type="button" disabled={saving} onClick={() => onArm(false)}>
            {t("verdict.markWrong")}
          </button>
        )}
        {a.canMarkGood && (
          <button type="button" disabled={saving} onClick={() => onArm(true)}>
            {v.state === "withheld" ? t("verdict.restore") : t("verdict.markGood")}
          </button>
        )}
      </div>
      {arming && vouchNotice(entity, t) && <div className="fact-verdict-vouch">{vouchNotice(entity, t)}</div>}
      {arming && (
        <div className="fact-verdict-form">
          <input
            autoFocus
            value={reason}
            placeholder={arming.good ? t("verdict.whyRight") : t("verdict.whyWrong")}
            onChange={(e) => onReason(e.target.value)}
          />
          <button type="button" disabled={saving || !reason.trim()} onClick={() => onSave(arming.good)}>
            {t("verdict.save")}
          </button>
          <button type="button" onClick={onCancel}>
            {t("verdict.cancel")}
          </button>
        </div>
      )}
    </div>
  );
}

// ClassBadge — "evidential" facts are pinned SOURCES (retention-exempt); mark
// them distinctly from machine-"derived" ones.
function ClassBadge({ entity }: { entity: FactEntity }) {
  const t = useMvT();
  if (!entity.class) return null;
  const isSource = entity.class === "evidential";
  return (
    <span
      className={"fact-class-badge" + (isSource ? " fact-class-source" : "")}
      title={isSource ? t("chunk.classSourceTitle") : t("chunk.classDerivedTitle")}
    >
      {/* A class this build does not know is shown as the server named it. */}
      {isSource ? t("badge.source") : entity.class === "derived" ? t("facts.class.derived") : entity.class}
    </span>
  );
}

interface EdgeRef {
  id: string;
  title?: string;
  type?: string;
  kind?: string;
}

// EdgeList renders a clickable list of edge targets. Clicking navigates the
// detail to that chunk id (a retired target may not be in the current list, so
// navigation re-points the panel rather than selecting a row).
function EdgeList({
  label,
  refs,
  onNavigate,
  withKind,
}: {
  label?: string;
  refs: EdgeRef[];
  onNavigate?: (chunkId: string) => void;
  withKind?: boolean;
}) {
  return (
    <div className="fact-edge-group">
      {label && <span className="fact-edge-label">{label}</span>}
      <ul className="fact-edge-list">
        {refs.map((r) => (
          <li key={(r.kind ?? "") + r.id}>
            <button
              type="button"
              className="fact-edge-btn"
              onClick={() => onNavigate?.(r.id)}
              disabled={!onNavigate}
              title={r.id}
            >
              {withKind && r.kind && <span className="fact-edge-kind">{r.kind}</span>}
              <span className="fact-edge-target">{r.title || r.id}</span>
              {r.type && <span className="fact-edge-type">{r.type}</span>}
            </button>
          </li>
        ))}
      </ul>
    </div>
  );
}

// fmtNanos formats a unix-NANOSECOND timestamp as a date and time in the
// page's locale. Nanos → ms is a safe double divide (ms since epoch is well
// under 2^53). Undefined → em dash.
function fmtNanos(fmt: Formatters, n?: number): string {
  if (n === undefined) return "—";
  return fmt.dateTime(n / 1e6);
}
