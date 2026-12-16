import { useEffect, useMemo, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import { taxonomyDocumentTitles, type ClusterEditAction } from "../api";
import { useKnowledgeT } from "../i18n/knowledge";
import type { DraftCluster, TaxonomyDraft } from "../lib/taxonomyDraft";

// The taxonomy studio's draft tree (RFC HU P6): the draft's clusters nested by
// level, each with its figures, its member documents when expanded, and the
// edits cluster_edit takes — rename inline, merge selected siblings, move by drag
// or by a menu (for the keyboard), split by k. Every edit goes to the page's
// onEdit, which runs it and reloads the draft.

const MEMBERS_SHOWN = 50;
const TOP = "__top__";

export interface TaxonomyStudioTreeProps {
  draft: TaxonomyDraft;
  selectedClusters: string[];
  selectedDocuments: string[];
  onToggleCluster: (id: string) => void;
  onToggleDocument: (id: string) => void;
  busy: boolean;
  onEdit: (edit: ClusterEditAction) => void;
}

// subtree lists a cluster and every cluster under it: a move may not go there.
function subtree(c: DraftCluster): Set<string> {
  const out = new Set<string>();
  const walk = (n: DraftCluster) => {
    out.add(n.id);
    n.children.forEach(walk);
  };
  walk(c);
  return out;
}

export default function TaxonomyStudioTree({
  draft,
  selectedClusters,
  selectedDocuments,
  onToggleCluster,
  onToggleDocument,
  busy,
  onEdit,
}: TaxonomyStudioTreeProps) {
  const t = useKnowledgeT();
  const fmt = useFormat();
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [renaming, setRenaming] = useState<{ id: string; name: string } | null>(null);
  const [splitK, setSplitK] = useState<Record<string, number>>({});
  const [titles, setTitles] = useState<Record<string, string>>({});
  const [loadingMembers, setLoadingMembers] = useState<Set<string>>(new Set());
  const [mergeTarget, setMergeTarget] = useState("");
  const all = useMemo(() => [...draft.byId.values()], [draft]);

  // Merge takes clusters of one level; the target is one of them.
  const selected = selectedClusters.map((id) => draft.byId.get(id)).filter((c): c is DraftCluster => !!c);
  const mergeable = selected.length >= 2 && selected.every((c) => c.level === selected[0].level);
  const target = selected.find((c) => c.id === mergeTarget) ?? selected[0];

  // Fetch the titles of an expanded cluster's first members once.
  const loadTitles = (c: DraftCluster) => {
    const missing = c.members.slice(0, MEMBERS_SHOWN).filter((id) => !(id in titles));
    if (missing.length === 0) return;
    setLoadingMembers((s) => new Set(s).add(c.id));
    taxonomyDocumentTitles(missing)
      .then((got) => setTitles((prev) => ({ ...prev, ...Object.fromEntries(missing.map((id) => [id, got[id] ?? ""])) })))
      .catch(() => setTitles((prev) => ({ ...prev, ...Object.fromEntries(missing.map((id) => [id, ""])) })))
      .finally(() =>
        setLoadingMembers((s) => {
          const n = new Set(s);
          n.delete(c.id);
          return n;
        }),
      );
  };

  // A reloaded draft may have lost an expanded cluster (merged away); drop it.
  useEffect(() => {
    setExpanded((s) => new Set([...s].filter((id) => draft.byId.has(id))));
  }, [draft]);

  const toggleExpand = (c: DraftCluster) => {
    const opening = !expanded.has(c.id);
    setExpanded((s) => {
      const n = new Set(s);
      if (opening) n.add(c.id);
      else n.delete(c.id);
      return n;
    });
    if (opening) loadTitles(c);
  };

  const move = (c: DraftCluster, value: string) => {
    if (!value) return;
    onEdit({ action: "move", id: c.id, new_parent_id: value === TOP ? "" : value });
  };

  const name = (c: DraftCluster) => c.title || t("knowledge.studio.untitled");

  const row = (c: DraftCluster) => {
    const own = subtree(c);
    const targets = all.filter((o) => !own.has(o.id) && o.id !== c.parentId && o.level < 3);
    const open = expanded.has(c.id);
    const top = c.overlap.find((o) => o.concepts.length > 0);
    const k = splitK[c.id] ?? 2;
    return (
      <li key={c.id} className="taxonomy-studio-node" data-cluster={c.id}>
        <div
          className={`taxonomy-studio-row${selectedClusters.includes(c.id) ? " selected" : ""}`}
          draggable={!busy}
          onDragStart={(e) => e.dataTransfer.setData("text/plain", c.id)}
          onDragOver={(e) => e.preventDefault()}
          onDrop={(e) => {
            e.preventDefault();
            const from = draft.byId.get(e.dataTransfer.getData("text/plain"));
            if (from && !subtree(from).has(c.id) && from.parentId !== c.id) onEdit({ action: "move", id: from.id, new_parent_id: c.id });
          }}
        >
          <button
            type="button"
            className="taxonomy-studio-toggle"
            aria-expanded={open}
            aria-label={open ? t("knowledge.studio.collapse", { name: name(c) }) : t("knowledge.studio.expand", { name: name(c) })}
            onClick={() => toggleExpand(c)}
          >
            {open ? "▾" : "▸"}
          </button>
          <input
            type="checkbox"
            checked={selectedClusters.includes(c.id)}
            aria-label={t("knowledge.studio.select", { name: name(c) })}
            onChange={() => onToggleCluster(c.id)}
          />
          {renaming?.id === c.id ? (
            <form
              className="taxonomy-studio-rename"
              onSubmit={(e) => {
                e.preventDefault();
                const n = renaming.name.trim();
                if (n) onEdit({ action: "rename", id: c.id, name: n });
                setRenaming(null);
              }}
            >
              <input
                autoFocus
                value={renaming.name}
                aria-label={t("knowledge.studio.renameLabel", { name: name(c) })}
                onChange={(e) => setRenaming({ id: c.id, name: e.target.value })}
              />
              <button type="submit" disabled={busy || !renaming.name.trim()}>
                {t("knowledge.studio.save")}
              </button>
              <button type="button" onClick={() => setRenaming(null)}>
                {t("knowledge.studio.cancel")}
              </button>
            </form>
          ) : (
            <span className="taxonomy-studio-name">{name(c)}</span>
          )}
          <span className="taxonomy-studio-figures">
            {t("knowledge.studio.size", { size: fmt.number(c.size) })}
            {c.stability !== undefined && <> · {t("knowledge.studio.stability", { value: fmt.number(c.stability, { maximumFractionDigits: 2 }) })}</>}
            {c.loose > 0 && <> · {t("knowledge.studio.loose", { count: fmt.number(c.loose) })}</>}
            {top && (
              <>
                {" · "}
                {t("knowledge.studio.overlap", { share: fmt.percent(top.concepts[0].share, 0), concept: top.concepts[0].name, scheme: top.scheme })}
              </>
            )}
            {c.edited && <> · {t("knowledge.studio.edited", { action: c.edited })}</>}
          </span>
        </div>
        {c.terms.length > 0 && <div className="taxonomy-studio-terms">{t("knowledge.studio.terms", { terms: c.terms.join(", ") })}</div>}
        <div className="taxonomy-studio-actions">
          <button type="button" disabled={busy} onClick={() => setRenaming({ id: c.id, name: c.title })}>
            {t("knowledge.studio.rename")}
          </button>
          <select
            value=""
            disabled={busy}
            aria-label={t("knowledge.studio.moveLabel", { name: name(c) })}
            onChange={(e) => move(c, e.target.value)}
          >
            <option value="">{t("knowledge.studio.moveTo")}</option>
            {c.parentId && <option value={TOP}>{t("knowledge.studio.topLevel")}</option>}
            {targets.map((o) => (
              <option key={o.id} value={o.id}>
                {`${"·".repeat(o.level - 1)} ${name(o)}`.trim()}
              </option>
            ))}
          </select>
          <input
            type="number"
            min={2}
            max={8}
            value={k}
            aria-label={t("knowledge.studio.splitK", { name: name(c) })}
            onChange={(e) => setSplitK((s) => ({ ...s, [c.id]: Math.max(2, Math.min(8, Number(e.target.value) || 2)) }))}
          />
          <button type="button" disabled={busy} onClick={() => onEdit({ action: "split", id: c.id, k: [k] })}>
            {t("knowledge.studio.split")}
          </button>
        </div>
        {open && (
          <div className="taxonomy-studio-members">
            <div className="taxonomy-studio-members-head">{t("knowledge.studio.members")}</div>
            {c.members.length === 0 ? (
              <>
                <p className="taxonomy-studio-muted">{t("knowledge.studio.noMembers")}</p>
                {/* Without the side table's list, the exemplars op=cluster wrote
                    into the body still name some members. */}
                {c.exemplars.length > 0 && (
                  <ul>
                    {c.exemplars.map((ex) => (
                      <li key={ex.documentId}>
                        <label>
                          <input
                            type="checkbox"
                            checked={selectedDocuments.includes(ex.documentId)}
                            onChange={() => onToggleDocument(ex.documentId)}
                          />
                          {ex.title || ex.documentId}
                        </label>
                      </li>
                    ))}
                  </ul>
                )}
              </>
            ) : loadingMembers.has(c.id) ? (
              <p className="taxonomy-studio-muted">{t("knowledge.studio.membersLoading")}</p>
            ) : (
              <ul>
                {c.members.slice(0, MEMBERS_SHOWN).map((id) => (
                  <li key={id}>
                    <label>
                      <input type="checkbox" checked={selectedDocuments.includes(id)} onChange={() => onToggleDocument(id)} />
                      {titles[id] || id}
                    </label>
                  </li>
                ))}
                {c.members.length > MEMBERS_SHOWN && (
                  <li className="taxonomy-studio-muted">{t("knowledge.studio.membersMore", { count: fmt.number(c.members.length - MEMBERS_SHOWN) })}</li>
                )}
              </ul>
            )}
          </div>
        )}
        {c.children.length > 0 && <ul className="taxonomy-studio-children">{c.children.map(row)}</ul>}
      </li>
    );
  };

  return (
    <div className="taxonomy-studio-tree">
      <div className="taxonomy-studio-merge">
        {mergeable && target ? (
          <>
            <label>
              {t("knowledge.studio.mergeInto")}{" "}
              <select value={target.id} onChange={(e) => setMergeTarget(e.target.value)}>
                {selected.map((c) => (
                  <option key={c.id} value={c.id}>
                    {name(c)}
                  </option>
                ))}
              </select>
            </label>
            <button
              type="button"
              disabled={busy}
              onClick={() =>
                onEdit({ action: "merge", into_id: target.id, from_ids: selected.filter((c) => c.id !== target.id).map((c) => c.id) })
              }
            >
              {t("knowledge.studio.merge")}
            </button>
          </>
        ) : (
          <span className="taxonomy-studio-muted">{t("knowledge.studio.mergeHint")}</span>
        )}
      </div>
      <p className="taxonomy-studio-muted">{t("knowledge.studio.dropHint")}</p>
      <ul className="taxonomy-studio-roots">{draft.clusters.map(row)}</ul>
    </div>
  );
}
