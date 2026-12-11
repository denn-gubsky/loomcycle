import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useFormat } from "@loomcycle/i18n";
import { useKnowledgeT, type KnowledgeT } from "../i18n/knowledge";
import { usePrincipal, useUserId } from "../components/Layout";
import Splitter from "../components/Splitter";
import { canDecideOntology } from "../lib/ontologyAuthority";
import { ontologistRunHref, ontologyEditHref } from "../lib/ontologyEditHref";
import { ontologyTabs, pickOntologyTab, suggestionsTab, type OntologyTab, type OntologyTabId } from "../lib/ontologySections";
import { changeConfirmText } from "../lib/ontologyProposedChange";
import { kbOntologistReportHref, keepSignals } from "../lib/ontologyEntryProposal";
import { applyWithPlan, retireWithPlan } from "../lib/ontologyRetirePlan";
import { schemeMoveConfirmText, schemeMoveError, schemeMoveResultText } from "../lib/ontologySchemeMove";
import {
  createSchemeDocumentConfirmed,
  defaultSchemeDocPath,
  defaultSchemeDocTitle,
  schemeDocumentResultText,
} from "../lib/ontologySchemeDocument";
import {
  OntologyResponse,
  ProposedChange,
  adoptOntologyType,
  createOntologySchemeDocument,
  deleteOntologyEntry,
  getOntology,
  getOntologySchemeConcepts,
  moveOntologyScheme,
  ontologyHasQuestions,
  planOntologyChanges,
  planOntologyRetire,
  planOntologySchemeMove,
  retireOntologyEntry,
  resolveOntologyProposal,
  setOntologyStatus,
} from "../api";
import { countEntries, filterEntries, markLabel, pathTo, sectionEntries, type OntologyEntry } from "./ontology/entries";
import EntryDetail, { type EntryActions } from "./ontology/EntryDetail";
import OntologyJobPanel from "./ontology/JobPanel";
import SchemeTree from "./ontology/SchemeTree";
import SectionView from "./ontology/SectionView";
import SuggestionDetail from "./ontology/SuggestionDetail";
import { QuestionsCompareView } from "./ontology/Questions";
import { loadMoreSchemeConcepts } from "../lib/ontologySchemePaging";
import { CollapseButton, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";

// The ontology page (/ontology): the tenant ontology's confirm gate and the layered
// result, as a two-pane console like the Documents and Memory pages — the sections and
// their entries on the left, the selected entry (or the section) on the right.
//
// The failure it exists to prevent is not an error message: it is an operator who edits
// the ontology document, never learns that editing alone changes nothing, and concludes
// the feature is broken. So the pane leads with the state of the gate (the toolbar's
// badge), then what needs a decision (suggestions, the first section whenever any are
// pending), then the vocabulary one section at a time, each showing what is in force
// rather than only what is written.
//
// Authoring stays in the document editor (a Markdown document deserves it); the gate,
// the layered result and the review of proposals cannot live there, so they are here.

// Releases (RFC GQ P3.7) is offered to everyone the page is: the server decides who
// may read them, and a refusal reads as one when the section is opened.
const releasesTab = (t: KnowledgeT): OntologyTab => ({ id: "releases", label: t("knowledge.ontology.tab.releases"), warn: false });

// What a section's count counts, for its accessible name.
function countLabel(t: KnowledgeT, id: OntologyTabId, count: number): string {
  if (id === "suggestions") return t("knowledge.ontology.count.pending", { count });
  if (id === "health") return t("knowledge.ontology.count.findings", { count });
  if (id === "questions") return t("knowledge.ontology.count.questions", { count });
  return t("knowledge.ontology.count.entries", { count });
}

export default function OntologySection() {
  const t = useKnowledgeT();
  const fmt = useFormat();
  // The topbar user picker IS the survey scope: facts live per user, so which user the
  // curation run belongs to decides what it can see.
  const pickedUser = useUserId();
  // Confirming, adopting and ruling on suggestions are the operator's (the server
  // refuses a member); a member sees the state and the suggestions.
  const decides = canDecideOntology(usePrincipal());
  const [params, setParams] = useSearchParams();
  const [state, setState] = useState<OntologyResponse | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [jobRead, setJobRead] = useState(0);
  const [selectedId, setSelectedId] = useState<string>("");
  const [filter, setFilter] = useState("");
  const [collapsed, setCollapsed] = useState<Set<string>>(() => new Set());
  const [sectionOpen, setSectionOpen] = useState(true);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.ontology.collapsed.tree");

  // The content version each scheme's concepts were last paged under (RFC GM P1.5),
  // by scheme name; absent = the ontology read's own. Every read of the ontology
  // replaces the schemes with their first page, so it is cleared with it.
  const schemeVersions = useRef(new Map<string, string | undefined>());

  const load = useCallback(async () => {
    try {
      schemeVersions.current.clear();
      setState(await getOntology());
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  // Every action re-reads the whole state from its response, so the page shows the
  // effective result rather than an optimistic guess.
  const act = async (call: () => Promise<OntologyResponse>) => {
    if (busy) return;
    setBusy(true);
    try {
      const next = await call();
      schemeVersions.current.clear();
      setState((prev) => keepSignals(prev, next));
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  // RFC GQ P7.6: when the ontology declares competency questions, a plan runs them
  // (which would stop passing), and an accept runs them before and after
  // (run_questions) so the page shows the ones that stopped passing.
  const withQuestions = ontologyHasQuestions(state);
  // RFC CA: accept puts the entity in force where it already sits; reject keeps it as a
  // tombstone so a curator stops re-proposing it.
  const resolveProposal = (chunkId: string, action: "accept" | "reject") =>
    act(() => resolveOntologyProposal(chunkId, action, undefined, undefined, withQuestions && action === "accept"));
  // RFC GQ P4.2: a change or retire proposal is applied to the entry it names. The
  // proposal itself is planned first (P4.3: the runtime plans the direct changes
  // accepting it makes, as the accept does), the operator confirms against the plan's
  // counts, and the accept carries its fingerprint; a stale one re-plans once.
  const acceptChange = (chunkId: string, change: ProposedChange) =>
    act(async () => {
      const done = await applyWithPlan((plan) => changeConfirmText(change, plan, t), {
        plan: () => planOntologyChanges([{ op: "proposal", id: chunkId }], withQuestions),
        apply: (fp) => resolveOntologyProposal(chunkId, "accept", undefined, fp, withQuestions),
        confirm: (text) => window.confirm(text),
      });
      return done ?? getOntology();
    });
  const adopt = (name: string, section?: "relations") => act(() => adoptOntologyType(name, undefined, section));
  const flip = (status: "confirmed" | "draft") => act(() => setOntologyStatus(status));
  // RFC GM P1.5: read a cut scheme's next page onto it. A cursor the server no longer
  // knows, or an ontology that changed between pages, reads the scheme again from the
  // top (loadMoreSchemeConcepts); the page says so.
  const [schemeNote, setSchemeNote] = useState<{ scheme: string; text: string } | null>(null);
  const loadMoreConcepts = async (name: string) => {
    const sc = (state?.schemes ?? []).find((s) => s.name === name);
    if (!sc) return;
    const versions = schemeVersions.current;
    const known = versions.has(name) ? versions.get(name) : state?.content_version;
    try {
      const res = await loadMoreSchemeConcepts(sc, known, getOntologySchemeConcepts);
      versions.set(name, res.version);
      setState((prev) =>
        prev ? { ...prev, schemes: (prev.schemes ?? []).map((s) => (s.name === name ? res.scheme : s)) } : prev,
      );
      setSchemeNote(res.reloaded ? { scheme: name, text: t("knowledge.ontology.scheme.reloaded") } : null);
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  };
  // RFC GQ P2.2: retire keeps what uses an entry; delete is refused while anything
  // does, and the refusal (with its counts) lands in the page's error line.
  const entryActions: EntryActions | undefined = decides
    ? {
        busy,
        // RFC GQ P2.4: the retire is planned first; the operator confirms against the
        // plan's counts and the retire carries its fingerprint. Declining re-reads.
        retire: (chunkId, name) =>
          void act(async () => {
            const done = await retireWithPlan(
              name,
              {
                plan: () => planOntologyRetire(chunkId, withQuestions),
                retire: (fp) => retireOntologyEntry(chunkId, fp),
                confirm: (text) => window.confirm(text),
              },
              t,
            );
            return done ?? getOntology();
          }),
        remove: (chunkId, name) => {
          if (!window.confirm(t("knowledge.ontology.page.deleteConfirm", { name }))) return;
          void act(() => deleteOntologyEntry(chunkId));
        },
        adopt: (name, section) => void adopt(name, section),
        // RFC GM P1.5 PR7: move a scheme's concepts into a scheme document (the server
        // creates it) or back inline. Planned first; the operator confirms against the
        // plan and the move carries its fingerprint, re-planned once on plan_stale. The
        // result is shown on the scheme after the page reads the ontology again.
        moveScheme: (chunkId, name, toDocument) =>
          void act(async () => {
            let done;
            try {
              done = await applyWithPlan((plan) => schemeMoveConfirmText(name, toDocument, plan, t), {
                plan: () => planOntologySchemeMove(chunkId, withQuestions),
                apply: (fp) => moveOntologyScheme(chunkId, toDocument ? "document" : "inline", fp),
                confirm: (text) => window.confirm(text),
              });
            } catch (e) {
              throw schemeMoveError(e, t);
            }
            const next = await getOntology();
            setSchemeNote(done ? { scheme: name, text: schemeMoveResultText(done.move, t) } : null);
            return next;
          }),
        // RFC GM P1.5: an empty scheme's own scheme document. The route has no plan
        // step: a plan refusal carries the current fingerprint, which is sent only after
        // the operator confirms again (createSchemeDocumentConfirmed). The scheme detail
        // links the new document once the ontology is read again.
        createSchemeDocument: (name, title, path) =>
          void act(async () => {
            const shown = {
              title: title.trim() || defaultSchemeDocTitle(name),
              path: path.trim() || defaultSchemeDocPath(state?.path, name),
            };
            const done = await createSchemeDocumentConfirmed(
              name,
              shown,
              {
                create: (fp) => createOntologySchemeDocument({ scheme: name, title, path, fingerprint: fp }),
                confirm: (text) => window.confirm(text),
              },
              t,
            );
            const next = await getOntology();
            setSchemeNote(done ? { scheme: name, text: schemeDocumentResultText(done, t) } : null);
            return next;
          }),
      }
    : undefined;

  const pending = (state?.proposals ?? []).filter((p) => p.status === "proposed").length;
  const tabs = useMemo(
    () => (state?.provisioned ? [...suggestionsTab(pending, t), ...ontologyTabs(state, t), releasesTab(t)] : []),
    [state, pending, t],
  );
  const section = pickOntologyTab(params.get("section"), tabs);
  const sectionLabel = tabs.find((x) => x.id === section)?.label ?? section;
  const entries = useMemo(() => (state ? sectionEntries(section, state, t) : []), [state, section, t]);
  const shown = useMemo(() => filterEntries(entries, filter), [entries, filter]);
  const selectedPath = selectedId ? pathTo(entries, selectedId) : [];
  const selected = selectedPath[selectedPath.length - 1];

  // A section is its own view: moving to another one drops the entry that was open.
  const sectionRef = useRef(section);
  useEffect(() => {
    if (sectionRef.current === section) return;
    sectionRef.current = section;
    setSelectedId("");
    setSectionOpen(true);
  }, [section]);

  const go = (id: OntologyTabId) => {
    // The section is in the URL (?section=) so a link to "the ontology's relations"
    // survives a reload and can be shared.
    setParams((p) => {
      const n = new URLSearchParams(p);
      n.set("section", id);
      return n;
    });
    setSelectedId("");
  };
  const toggle = (id: string) =>
    setCollapsed((s) => {
      const n = new Set(s);
      if (!n.delete(id)) n.add(id);
      return n;
    });

  // A status that is neither of the two words the gate accepts — reachable by editing
  // the document's status field by hand. Called out explicitly, because this is
  // precisely the state that looks confirmed and behaves as draft.
  const oddStatus = !!state?.status && state.status !== "confirmed" && state.status !== "draft";
  const path = state?.path ?? "/memory/ontology";

  const renderEntries = (es: OntologyEntry[], depth: number): ReactNode =>
    es.map((e) => {
      const open = filter.trim() !== "" || !collapsed.has(e.id);
      return (
        <TreeItem
          key={e.id}
          depth={depth}
          expandable={e.children.length > 0}
          expanded={open}
          onToggle={() => toggle(e.id)}
          selected={e.id === selectedId}
          onSelect={() => setSelectedId(e.id)}
          tabbable={e.id === selectedId}
          name={e.name}
          title={e.meta ? `${e.name} — ${e.meta}` : e.name}
          marks={<EntryMarks entry={e} />}
          count={
            e.meta ? (
              <span className="etree-count onto-meta" aria-hidden="true">
                {e.meta}
              </span>
            ) : undefined
          }
        >
          {e.children.length > 0 ? renderEntries(e.children, depth + 1) : undefined}
        </TreeItem>
      );
    });

  const tree = state && (
    <div className="console-pane">
      <div className="console-toolbar">
        <span
          className={`console-badge ${state.confirmed ? "console-badge-on" : "console-badge-off"}`}
          role="status"
          title={
            (state.confirmed ? t("knowledge.ontology.badge.confirmed") : t("knowledge.ontology.badge.draft")) +
            (state.ontology_version ? t("knowledge.ontology.badge.version", { version: String(state.ontology_version) }) : "") +
            ((state.sections ?? []).length > 0
              ? t("knowledge.ontology.badge.sections", { sections: (state.sections ?? []).join(", ") })
              : t("knowledge.ontology.badge.classesOnly"))
          }
        >
          {state.confirmed
            ? state.ontology_version
              ? t("knowledge.ontology.badge.inForceVersion", { version: String(state.ontology_version) })
              : t("knowledge.ontology.badge.inForce")
            : t("knowledge.ontology.badge.notInForce")}
        </span>
        <div className="console-toolbar-actions">
          {/* THE EDIT AFFORDANCE: a labelled action that lands ON the document.
              ?scope=tenant is load-bearing (ontologyEditHref). Falls back to the
              Paths browser only when there is no id to address. */}
          {state.document_id ? (
            <Link className="console-btn" to={ontologyEditHref(state.document_id)} title={t("knowledge.ontology.page.scope", { path })}>
              {decides ? t("knowledge.ontology.toolbar.edit") : t("knowledge.ontology.toolbar.view")}
            </Link>
          ) : (
            <Link className="console-btn" to="/documents" title={t("knowledge.ontology.page.scope", { path })}>
              {path}
            </Link>
          )}
          {decides &&
            (state.confirmed ? (
              <button type="button" className="console-btn" onClick={() => void flip("draft")} disabled={busy}>
                {t("knowledge.ontology.toolbar.revert")}
              </button>
            ) : (
              <button type="button" className="console-btn console-primary" onClick={() => void flip("confirmed")} disabled={busy}>
                {t("knowledge.ontology.toolbar.confirm")}
              </button>
            ))}
          <MoreMenu pickedUser={pickedUser} />
          <CollapseButton label={t("knowledge.ontology.tree.label")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          // Health, questions and releases list no entries; their report is in the
          // detail pane.
          disabled={noEntries(section)}
          placeholder={
            noEntries(section)
              ? t("knowledge.ontology.tree.filterNone")
              : t("knowledge.ontology.tree.filterPlaceholder", { section: sectionLabel })
          }
          aria-label={t("knowledge.ontology.tree.filterAria")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("knowledge.ontology.tree.aria")} onKeyDown={treeKeyDown}>
          {tabs.map((tab) => {
            const current = tab.id === section;
            const hasEntries = !noEntries(tab.id);
            return (
              <TreeItem
                key={tab.id}
                depth={0}
                className="onto-section"
                expandable={hasEntries}
                expanded={current && sectionOpen}
                onToggle={() => (current ? setSectionOpen(!sectionOpen) : go(tab.id))}
                selected={current && !selected}
                onSelect={() => {
                  if (current) {
                    setSelectedId("");
                    setSectionOpen(true);
                  } else go(tab.id);
                }}
                tabbable={current && !selected}
                name={tab.label}
                marks={
                  tab.warn ? (
                    <span
                      className="console-warn-mark"
                      role="img"
                      aria-label={t("knowledge.ontology.tree.needsAttention")}
                      title={t("knowledge.ontology.tree.needsAttention")}
                    >
                      !
                    </span>
                  ) : undefined
                }
                count={
                  tab.count !== undefined ? (
                    <span className="etree-count" aria-label={countLabel(t, tab.id, tab.count)}>
                      {fmt.number(tab.count)}
                    </span>
                  ) : undefined
                }
              >
                {current && hasEntries
                  ? shown.length > 0
                    ? renderEntries(shown, 1)
                    : [
                        <li key="none" role="none" className="console-tree-note">
                          {filter.trim() ? t("knowledge.ontology.tree.noMatch") : t("knowledge.ontology.tree.none")}
                        </li>,
                      ]
                  : undefined}
              </TreeItem>
            );
          })}
        </ul>
        {filter.trim() !== "" && (
          <p className="console-tree-note" role="status">
            {t("knowledge.ontology.tree.shown", { shown: countEntries(shown), total: countEntries(entries) })}
          </p>
        )}
      </div>
    </div>
  );

  let detail: ReactNode = null;
  if (state && selected?.proposal) {
    const p = selected.proposal;
    detail = (
      <SuggestionDetail
        p={p}
        signals={state.signals}
        decides={decides}
        busy={busy}
        onSelectSection={() => setSelectedId("")}
        onAccept={() => {
          const change = p.change;
          void (change ? acceptChange(p.chunk_id, change) : resolveProposal(p.chunk_id, "accept"));
        }}
        onReject={() => void resolveProposal(p.chunk_id, "reject")}
      />
    );
  } else if (state && selected) {
    detail = (
      <EntryDetail
        entry={selected}
        path={selectedPath}
        sectionLabel={sectionLabel}
        onSelectSection={() => setSelectedId("")}
        onSelectEntry={setSelectedId}
        state={state}
        actions={entryActions}
        onLoadMoreConcepts={loadMoreConcepts}
        note={schemeNote && selected.scheme?.name === schemeNote.scheme ? schemeNote.text : null}
        // RFC HU P3: the scheme's Tree tab. A change there re-reads the ontology, and
        // the job panel too: a merge or a rename starts an ontology job.
        schemeTree={(s) => (
          <SchemeTree
            scheme={s}
            decides={decides}
            withQuestions={withQuestions}
            onChanged={async () => {
              setJobRead((n) => n + 1);
              await load();
            }}
          />
        )}
      />
    );
  } else if (state) {
    detail = (
      <SectionView
        section={section}
        label={sectionLabel}
        state={state}
        decides={decides}
        busy={busy}
        pickedUser={pickedUser}
        onAdopt={decides ? (name, sec) => void adopt(name, sec) : undefined}
        onRecount={() => void load()}
        onRolledBack={() => {
          // A rollback's class rename starts a job, so the panel mounts again and reads it.
          setJobRead((n) => n + 1);
          void load();
        }}
      />
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("knowledge.ontology.page.title")}</h2>
        <span className="settings-muted">{t("knowledge.ontology.page.scope", { path })}</span>
      </div>

      {err && <div className="settings-error">{err}</div>}

      {state && !state.provisioned && (
        <div className="settings-muted">
          {t("knowledge.ontology.page.noDocument")}
        </div>
      )}

      {state?.provisioned && (
        <>
          {(state.notes ?? []).map((n) => (
            <p className="settings-help console-notice" key={n}>
              {n}
            </p>
          ))}
          {oddStatus && (
            <p className="settings-help console-notice">
              {t.rich("knowledge.ontology.page.oddStatus", {
                status: <code>{state.status}</code>,
                draft: <code>{"draft"}</code>,
                confirmed: <code>{"confirmed"}</code>,
              })}
            </p>
          )}
          {/* Keyed by jobRead: a rollback's class rename starts a job, so the panel
              mounts again and reads it. */}
          {decides && <OntologyJobPanel key={jobRead} />}
          {state.questions_run && (
            <QuestionsCompareView
              compare={state.questions_run}
              onClose={() => setState((prev) => (prev ? { ...prev, questions_run: undefined } : prev))}
            />
          )}
          <Splitter
            className="console-split"
            defaultLeftWidth={340}
            minLeftWidth={260}
            minRightWidth={380}
            storageKey="loomcycle.split.ontology"
            hideLeft={treeHidden}
            onHandleDoubleClick={() => setTreeHidden(true)}
            leftRail={<PaneRail label={t("knowledge.ontology.tree.label")} onExpand={() => setTreeHidden(false)} />}
          >
            {tree}
            <div className="console-pane">{detail}</div>
          </Splitter>
        </>
      )}
    </div>
  );
}

// noEntries: the sections whose content is a report in the detail pane, not a tree.
function noEntries(id: OntologyTabId): boolean {
  return id === "health" || id === "questions" || id === "releases";
}

// EntryMarks are a row's words ("yours", "retired") and its warning mark. The words
// are the row's state at a glance; the warning's text is the mark's accessible name.
function EntryMarks({ entry }: { entry: OntologyEntry }) {
  const t = useKnowledgeT();
  if (entry.marks.length === 0 && !entry.warn) return null;
  return (
    <span className="etree-marks">
      {entry.marks.map((m) => (
        <span key={m} className={`console-mark${m === "retired" || m === "not in force" ? " console-mark-warn" : ""}`}>
          {markLabel(m, t)}
        </span>
      ))}
      {entry.warn && (
        <span className="console-warn-mark" role="img" aria-label={t("knowledge.ontology.tree.warning", { warning: entry.warn })} title={entry.warn}>
          !
        </span>
      )}
    </span>
  );
}

// MoreMenu holds the page's links that stage curation runs, so they stay reachable
// when there is no suggestion to review (the suggestions section is gone then).
function MoreMenu({ pickedUser }: { pickedUser: string }) {
  const t = useKnowledgeT();
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  const id = useId();
  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (ref.current && !ref.current.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", onDown);
    return () => document.removeEventListener("mousedown", onDown);
  }, [open]);
  return (
    <div className="console-menu" ref={ref}>
      <button
        type="button"
        className="console-btn console-icon-btn"
        aria-label={t("knowledge.ontology.toolbar.more")}
        title={t("knowledge.ontology.toolbar.curationRuns")}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? id : undefined}
        onClick={() => setOpen(!open)}
        onKeyDown={(e) => e.key === "Escape" && setOpen(false)}
      >
        ⋯
      </button>
      {open && (
        <div className="console-menu-list" role="menu" id={id} onKeyDown={(e) => e.key === "Escape" && setOpen(false)}>
          <Link role="menuitem" to={ontologistRunHref(pickedUser)} onClick={() => setOpen(false)}>
            {t("knowledge.ontology.curation.review")}
          </Link>
          <Link role="menuitem" to={kbOntologistReportHref()} onClick={() => setOpen(false)}>
            {t("knowledge.ontology.curation.report")}
          </Link>
        </div>
      )}
    </div>
  );
}
