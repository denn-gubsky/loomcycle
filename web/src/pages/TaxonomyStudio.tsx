import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useFormat } from "@loomcycle/i18n";
import {
  getOntology,
  listTaxonomyDrafts,
  loadTaxonomyDraftParts,
  runTaxonomyCluster,
  taxonomyClusterEdit,
  type ClusterEditAction,
  type ClusterRunResult,
} from "../api";
import AgentAssistantPanel from "../components/AgentAssistantPanel";
import { useKnowledgeT } from "../i18n/knowledge";
import { buildTaxonomyDraft, colourByLevel, studioContext, type TaxonomyDraft } from "../lib/taxonomyDraft";
import TaxonomyStudioTree from "./TaxonomyStudioTree";

// The taxonomy studio (/taxonomy-studio, RFC HU P6 §7): an operator clusters the
// tenant's documents in one lens with op=cluster, which writes an inert draft at
// /taxonomies/.drafts/<name>, then shapes it — on the map (coloured by cluster,
// with a lasso), in the draft tree (rename, merge, move, split through
// op=cluster_edit) and with the studio agent, which reads and edits the same
// draft and files it as a proposed scheme. Every write here is to a draft; a
// scheme is accepted on the Ontology page, never here.
//
// Operator only: the nav row and the route guard (SectionPage) use the server's
// capability answer, which names the page for an operator alone.

const STUDIO_AGENT = "kb/taxonomy-studio";
const STUDIO_BUNDLE = "bundles/knowledge-base";
// The built-in lens: the vectors as they are. Offered beside the declared lenses.
const RAW_LENS = "raw";

const TaxonomyStudioMap = lazy(() => import("../components/TaxonomyStudioMap"));

interface Selection {
  documents: string[];
  clusters: string[];
}

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));
const toggle = (list: string[], id: string) => (list.includes(id) ? list.filter((x) => x !== id) : [...list, id]);

export default function TaxonomyStudio() {
  const t = useKnowledgeT();
  const fmt = useFormat();
  const [params, setParams] = useSearchParams();
  const draftPath = params.get("draft") ?? "";

  const [lenses, setLenses] = useState<string[]>([]);
  const [lens, setLens] = useState("");
  const [levels, setLevels] = useState(1);
  const [name, setName] = useState("");
  const [drafts, setDrafts] = useState<string[]>([]);
  const [draft, setDraft] = useState<TaxonomyDraft | null>(null);
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [result, setResult] = useState<ClusterRunResult | null>(null);
  const [level, setLevel] = useState(1);
  const [selection, setSelection] = useState<Selection>({ documents: [], clusters: [] });
  const [mapToken, setMapToken] = useState(0);
  const [assistantKey, setAssistantKey] = useState(0);

  // The lenses in force, and the drafts there are.
  useEffect(() => {
    let cancelled = false;
    getOntology()
      .then((o) => {
        if (cancelled) return;
        const names = (o.lenses ?? []).filter((l) => l.in_force).map((l) => l.name);
        if (!names.includes(RAW_LENS)) names.push(RAW_LENS);
        setLenses(names);
        setLens((cur) => cur || names[0] || "");
      })
      .catch((e) => !cancelled && setMessage(errText(e)));
    return () => {
      cancelled = true;
    };
  }, []);

  const refreshDrafts = useCallback(() => {
    listTaxonomyDrafts()
      .then(setDrafts)
      .catch(() => setDrafts([]));
  }, []);
  useEffect(refreshDrafts, [refreshDrafts]);

  // A reload whose answer arrives after another draft was opened is dropped.
  const loadSeq = useRef(0);
  const loadDraft = useCallback(async (path: string) => {
    const seq = ++loadSeq.current;
    if (!path) {
      setDraft(null);
      return;
    }
    setLoading(true);
    try {
      const parts = await loadTaxonomyDraftParts(path);
      if (seq !== loadSeq.current) return;
      setDraft(buildTaxonomyDraft(path, parts));
    } catch (e) {
      if (seq !== loadSeq.current) return;
      setDraft(null);
      setMessage(errText(e));
    } finally {
      if (seq === loadSeq.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    setSelection({ documents: [], clusters: [] });
    void loadDraft(draftPath);
  }, [draftPath, loadDraft]);

  // Keep the colour level within the draft's levels; a reload keeps the
  // selection's clusters that still exist.
  useEffect(() => {
    if (!draft) return;
    setLevel((l) => Math.min(Math.max(1, l), Math.max(1, draft.levels)));
    setSelection((s) => ({ ...s, clusters: s.clusters.filter((id) => draft.byId.has(id)) }));
  }, [draft]);

  const openDraft = (path: string) => setParams(path ? { draft: path } : {}, { replace: false });

  const reload = useCallback(() => {
    refreshDrafts();
    void loadDraft(draftPath);
  }, [refreshDrafts, loadDraft, draftPath]);

  const cluster = async () => {
    if (!lens) return;
    setBusy(true);
    setMessage("");
    setResult(null);
    try {
      const res = await runTaxonomyCluster({ lens, levels, name: name.trim() || undefined });
      setResult(res);
      if (res.draft?.path) {
        refreshDrafts();
        setName("");
        openDraft(res.draft.path);
        setMapToken((n) => n + 1);
      }
    } catch (e) {
      setMessage(errText(e));
    } finally {
      setBusy(false);
    }
  };

  const edit = async (action: ClusterEditAction) => {
    if (!draft) return;
    setBusy(true);
    setMessage("");
    try {
      await taxonomyClusterEdit(draft.path, action);
      await loadDraft(draft.path);
    } catch (e) {
      setMessage(errText(e));
    } finally {
      setBusy(false);
    }
  };

  const colourBy = useMemo(() => (draft ? colourByLevel(draft, level) : {}), [draft, level]);
  const legend = useMemo(() => {
    if (!draft) return [];
    return [...draft.byId.values()].filter((c) => c.level === level).map((c) => ({ key: c.key, name: c.title || c.key }));
  }, [draft, level]);
  const onLasso = useCallback((ids: string[]) => setSelection((s) => ({ ...s, documents: ids })), []);

  // The assistant reads the page's state at send time.
  const buildContext = useCallback(() => studioContext(draft, selection), [draft, selection]);
  const metadata = useCallback(() => ({ draft: draft?.path ?? "", lens: draft?.lens ?? lens }), [draft, lens]);
  const onAssistantStopped = useCallback((error?: string) => {
    if (error) setMessage(error);
    setAssistantKey((k) => k + 1);
  }, []);

  const figures = result?.overall ?? (result ? undefined : draft?.overall);
  const listedDrafts = draftPath && !drafts.includes(draftPath) ? [draftPath, ...drafts] : drafts;

  return (
    <div className="taxonomy-studio">
      <header className="taxonomy-studio-header">
        <h2>{t("knowledge.studio.title")}</h2>
        <p className="settings-help">{t("knowledge.studio.intro")}</p>
        <div className="taxonomy-studio-toolbar">
          <label>
            {t("knowledge.studio.lens")}{" "}
            <select value={lens} onChange={(e) => setLens(e.target.value)}>
              {lenses.length === 0 && <option value="">{t("knowledge.studio.chooseLens")}</option>}
              {lenses.map((l) => (
                <option key={l} value={l}>
                  {l}
                </option>
              ))}
            </select>
          </label>
          <label>
            {t("knowledge.studio.levels")}{" "}
            <select value={levels} onChange={(e) => setLevels(Number(e.target.value))}>
              {[1, 2, 3].map((n) => (
                <option key={n} value={n}>
                  {fmt.number(n)}
                </option>
              ))}
            </select>
          </label>
          <label>
            {t("knowledge.studio.name")}{" "}
            <input value={name} placeholder={t("knowledge.studio.namePlaceholder")} onChange={(e) => setName(e.target.value)} />
          </label>
          <button type="button" className="primary" disabled={busy || !lens} onClick={() => void cluster()}>
            {busy ? t("knowledge.studio.clustering") : t("knowledge.studio.cluster")}
          </button>
          <label>
            {t("knowledge.studio.draft")}{" "}
            <select value={draftPath} onChange={(e) => openDraft(e.target.value)}>
              <option value="">{listedDrafts.length === 0 ? t("knowledge.studio.noDrafts") : t("knowledge.studio.chooseDraft")}</option>
              {listedDrafts.map((p) => (
                <option key={p} value={p}>
                  {p.split("/").pop()}
                </option>
              ))}
            </select>
          </label>
          <button type="button" disabled={busy || loading} onClick={reload}>
            {t("knowledge.studio.reload")}
          </button>
        </div>
        {result && !result.vectors && (
          <p className="taxonomy-studio-note" role="status">
            {t("knowledge.studio.notClustered", { note: result.note ?? "" })}
          </p>
        )}
        {result?.truncated && (
          <p className="taxonomy-studio-note" role="status">
            {t("knowledge.studio.truncated")}
          </p>
        )}
        {result && result.vectors && !result.truncated && (
          <p className="taxonomy-studio-note" role="status">
            {result.draft ? t("knowledge.studio.draftWritten", { path: result.draft.path }) : t("knowledge.studio.noDraftWritten")}
          </p>
        )}
        {figures && (
          <p className="taxonomy-studio-figures-line">
            {t("knowledge.studio.figures", {
              silhouette: figures.silhouette !== undefined ? fmt.number(figures.silhouette, { maximumFractionDigits: 2 }) : "—",
              coverage: figures.coverage !== undefined ? fmt.percent(figures.coverage, 0) : "—",
              found: (figures.found ?? []).map((n) => fmt.number(n)).join(" / ") || "—",
              kept: (figures.kept ?? []).map((n) => fmt.number(n)).join(" / ") || "—",
            })}
          </p>
        )}
        <p className="settings-help">
          {t.rich("knowledge.studio.proposalNote", { link: <Link to="/ontology">{t("knowledge.studio.ontologyLink")}</Link> })}
        </p>
        {message && (
          <p className="taxonomy-studio-error" role="alert">
            {message}
          </p>
        )}
      </header>

      <div className="taxonomy-studio-panes">
        <section className="taxonomy-studio-pane" aria-label={t("knowledge.studio.map")}>
          <h3>{t("knowledge.studio.map")}</h3>
          {draft && draft.levels > 1 && (
            <label className="taxonomy-studio-level">
              {t("knowledge.studio.colourLevel")}{" "}
              <select value={level} onChange={(e) => setLevel(Number(e.target.value))}>
                {Array.from({ length: draft.levels }, (_, i) => i + 1).map((n) => (
                  <option key={n} value={n}>
                    {t("knowledge.studio.level", { level: fmt.number(n) })}
                  </option>
                ))}
              </select>
            </label>
          )}
          {draft && draft.lens && (
            <Suspense fallback={null}>
              <TaxonomyStudioMap lens={draft.lens} colourBy={colourBy} legend={legend} onLasso={onLasso} reloadToken={mapToken} />
            </Suspense>
          )}
        </section>

        <section className="taxonomy-studio-pane" aria-label={t("knowledge.studio.tree")}>
          <h3>{t("knowledge.studio.tree")}</h3>
          {(selection.documents.length > 0 || selection.clusters.length > 0) && (
            <p className="taxonomy-studio-selection">
              {t("knowledge.studio.selection", {
                documents: fmt.number(selection.documents.length),
                clusters: fmt.number(selection.clusters.length),
              })}{" "}
              <button type="button" onClick={() => setSelection({ documents: [], clusters: [] })}>
                {t("knowledge.studio.clearSelection")}
              </button>
            </p>
          )}
          {draft?.membersError && (
            <p className="taxonomy-studio-note">{t("knowledge.studio.membersError", { error: draft.membersError })}</p>
          )}
          {loading && !draft ? (
            <p className="taxonomy-studio-muted">{t("knowledge.studio.loading")}</p>
          ) : draft ? (
            <TaxonomyStudioTree
              draft={draft}
              selectedClusters={selection.clusters}
              selectedDocuments={selection.documents}
              onToggleCluster={(id) => setSelection((s) => ({ ...s, clusters: toggle(s.clusters, id) }))}
              onToggleDocument={(id) => setSelection((s) => ({ ...s, documents: toggle(s.documents, id) }))}
              busy={busy}
              onEdit={(a) => void edit(a)}
            />
          ) : (
            <p className="taxonomy-studio-muted">{t("knowledge.studio.empty")}</p>
          )}
        </section>

        <section className="taxonomy-studio-pane taxonomy-studio-assistant" aria-label={t("knowledge.studio.assistant")}>
          <h3>{t("knowledge.studio.assistant")}</h3>
          <AgentAssistantPanel
            key={assistantKey}
            agent={STUDIO_AGENT}
            bundle={STUDIO_BUNDLE}
            buildContext={buildContext}
            metadata={metadata}
            placeholder={t("knowledge.studio.assistantPlaceholder")}
            onChanged={reload}
            onStopped={onAssistantStopped}
          />
        </section>
      </div>
    </div>
  );
}
