import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { usePrincipal, useUserId } from "../components/Layout";
import Splitter from "../components/Splitter";
import { canDecideOntology } from "../lib/ontologyAuthority";
import { ontologistRunHref, ontologyEditHref } from "../lib/ontologyEditHref";
import { ontologyTabs, pickOntologyTab, suggestionsTab, type OntologyTab, type OntologyTabId } from "../lib/ontologySections";
import { changeConfirmText } from "../lib/ontologyProposedChange";
import { kbOntologistReportHref, keepSignals } from "../lib/ontologyEntryProposal";
import { applyWithPlan, retireWithPlan } from "../lib/ontologyRetirePlan";
import {
  OntologyResponse,
  ProposedChange,
  adoptOntologyType,
  deleteOntologyEntry,
  getOntology,
  planOntologyChanges,
  planOntologyRetire,
  retireOntologyEntry,
  resolveOntologyProposal,
  setOntologyStatus,
} from "../api";
import { countEntries, filterEntries, pathTo, sectionEntries, type OntologyEntry } from "./ontology/entries";
import EntryDetail, { type EntryActions } from "./ontology/EntryDetail";
import OntologyJobPanel from "./ontology/JobPanel";
import SectionView from "./ontology/SectionView";
import SuggestionDetail from "./ontology/SuggestionDetail";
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
const RELEASES_TAB: OntologyTab = { id: "releases", label: "releases", warn: false };

// What a section's count counts, for its accessible name.
const COUNT_NOUN: Partial<Record<OntologyTabId, string>> = {
  suggestions: "pending",
  health: "findings",
};

export default function OntologySection() {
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

  const load = useCallback(async () => {
    try {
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
      setState((prev) => keepSignals(prev, next));
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  // RFC CA: accept puts the entity in force where it already sits; reject keeps it as a
  // tombstone so a curator stops re-proposing it.
  const resolveProposal = (chunkId: string, action: "accept" | "reject") =>
    act(() => resolveOntologyProposal(chunkId, action));
  // RFC GQ P4.2: a change or retire proposal is applied to the entry it names. The
  // proposal itself is planned first (P4.3: the runtime plans the direct changes
  // accepting it makes, as the accept does), the operator confirms against the plan's
  // counts, and the accept carries its fingerprint; a stale one re-plans once.
  const acceptChange = (chunkId: string, change: ProposedChange) =>
    act(async () => {
      const done = await applyWithPlan((plan) => changeConfirmText(change, plan), {
        plan: () => planOntologyChanges([{ op: "proposal", id: chunkId }]),
        apply: (fp) => resolveOntologyProposal(chunkId, "accept", undefined, fp),
        confirm: (text) => window.confirm(text),
      });
      return done ?? getOntology();
    });
  const adopt = (name: string, section?: "relations") => act(() => adoptOntologyType(name, undefined, section));
  const flip = (status: "confirmed" | "draft") => act(() => setOntologyStatus(status));
  // RFC GQ P2.2: retire keeps what uses an entry; delete is refused while anything
  // does, and the refusal (with its counts) lands in the page's error line.
  const entryActions: EntryActions | undefined = decides
    ? {
        busy,
        // RFC GQ P2.4: the retire is planned first; the operator confirms against the
        // plan's counts and the retire carries its fingerprint. Declining re-reads.
        retire: (chunkId, name) =>
          void act(async () => {
            const done = await retireWithPlan(name, {
              plan: () => planOntologyRetire(chunkId),
              retire: (fp) => retireOntologyEntry(chunkId, fp),
              confirm: (text) => window.confirm(text),
            });
            return done ?? getOntology();
          }),
        remove: (chunkId, name) => {
          if (!window.confirm(`Delete "${name}" and everything under it from the ontology?`)) return;
          void act(() => deleteOntologyEntry(chunkId));
        },
        adopt: (name, section) => void adopt(name, section),
      }
    : undefined;

  const pending = (state?.proposals ?? []).filter((p) => p.status === "proposed").length;
  const tabs = useMemo(
    () => (state?.provisioned ? [...suggestionsTab(pending), ...ontologyTabs(state), RELEASES_TAB] : []),
    [state, pending],
  );
  const section = pickOntologyTab(params.get("section"), tabs);
  const sectionLabel = tabs.find((t) => t.id === section)?.label ?? section;
  const entries = useMemo(() => (state ? sectionEntries(section, state) : []), [state, section]);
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
            (state.confirmed ? "Confirmed — in force" : "Draft — NOT in force") +
            (state.ontology_version ? ` · version ${state.ontology_version}` : "") +
            ((state.sections ?? []).length > 0
              ? ` · sections: ${(state.sections ?? []).join(", ")}`
              : " · classes only (no @section)")
          }
        >
          {state.confirmed
            ? `${state.ontology_version ? `v${state.ontology_version} ` : ""}in force`
            : "draft — not in force"}
        </span>
        <div className="console-toolbar-actions">
          {/* THE EDIT AFFORDANCE: a labelled action that lands ON the document.
              ?scope=tenant is load-bearing (ontologyEditHref). Falls back to the
              Paths browser only when there is no id to address. */}
          {state.document_id ? (
            <Link className="console-btn" to={ontologyEditHref(state.document_id)} title={`${path} (tenant scope)`}>
              {decides ? "Edit ontology" : "View ontology"}
            </Link>
          ) : (
            <Link className="console-btn" to="/documents" title={`${path} (tenant scope)`}>
              {path}
            </Link>
          )}
          {decides &&
            (state.confirmed ? (
              <button type="button" className="console-btn" onClick={() => void flip("draft")} disabled={busy}>
                Revert to draft
              </button>
            ) : (
              <button type="button" className="console-btn console-primary" onClick={() => void flip("confirmed")} disabled={busy}>
                Confirm
              </button>
            ))}
          <MoreMenu pickedUser={pickedUser} />
          <CollapseButton label="ontology tree" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          // Health and releases list no entries; their report is in the detail pane.
          disabled={section === "health" || section === "releases"}
          placeholder={
            section === "health" || section === "releases" ? "no entries to filter" : `filter ${sectionLabel} by name…`
          }
          aria-label="Filter entries by name"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label="Ontology" onKeyDown={treeKeyDown}>
          {tabs.map((t) => {
            const current = t.id === section;
            const hasEntries = t.id !== "health" && t.id !== "releases";
            const noun = COUNT_NOUN[t.id] ?? "entries";
            return (
              <TreeItem
                key={t.id}
                depth={0}
                className="onto-section"
                expandable={hasEntries}
                expanded={current && sectionOpen}
                onToggle={() => (current ? setSectionOpen(!sectionOpen) : go(t.id))}
                selected={current && !selected}
                onSelect={() => {
                  if (current) {
                    setSelectedId("");
                    setSectionOpen(true);
                  } else go(t.id);
                }}
                tabbable={current && !selected}
                name={t.label}
                marks={
                  t.warn ? (
                    <span className="console-warn-mark" role="img" aria-label="needs attention" title="needs attention">
                      !
                    </span>
                  ) : undefined
                }
                count={
                  t.count !== undefined ? (
                    <span className="etree-count" aria-label={`${t.count.toLocaleString("en-US")} ${noun}`}>
                      {t.count.toLocaleString("en-US")}
                    </span>
                  ) : undefined
                }
              >
                {current && hasEntries
                  ? shown.length > 0
                    ? renderEntries(shown, 1)
                    : [
                        <li key="none" role="none" className="console-tree-note">
                          {filter.trim() ? "nothing matches the filter" : "none"}
                        </li>,
                      ]
                  : undefined}
              </TreeItem>
            );
          })}
        </ul>
        {filter.trim() !== "" && (
          <p className="console-tree-note" role="status">
            {countEntries(shown)} of {countEntries(entries)} shown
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
        <h2>Ontology</h2>
        <span className="settings-muted">{path} (tenant scope)</span>
      </div>

      {err && <div className="settings-error">{err}</div>}

      {state && !state.provisioned && (
        <div className="settings-muted">
          No ontology document — this deployment has no SQL Memory configured, so agents run on the
          standard types alone.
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
              The document&rsquo;s status reads <code>{state.status}</code>, which is neither{" "}
              <code>draft</code> nor <code>confirmed</code> — the tenant layer is treated as draft. Use
              the toolbar&rsquo;s button rather than editing the status by hand; only the exact word
              activates it.
            </p>
          )}
          {/* Keyed by jobRead: a rollback's class rename starts a job, so the panel
              mounts again and reads it. */}
          {decides && <OntologyJobPanel key={jobRead} />}
          <Splitter
            className="console-split"
            defaultLeftWidth={340}
            minLeftWidth={260}
            minRightWidth={380}
            storageKey="loomcycle.split.ontology"
            hideLeft={treeHidden}
            onHandleDoubleClick={() => setTreeHidden(true)}
            leftRail={<PaneRail label="ontology tree" onExpand={() => setTreeHidden(false)} />}
          >
            {tree}
            <div className="console-pane">{detail}</div>
          </Splitter>
        </>
      )}
    </div>
  );
}

// EntryMarks are a row's words ("yours", "retired") and its warning mark. The words
// are the row's state at a glance; the warning's text is the mark's accessible name.
function EntryMarks({ entry }: { entry: OntologyEntry }) {
  if (entry.marks.length === 0 && !entry.warn) return null;
  return (
    <span className="etree-marks">
      {entry.marks.map((m) => (
        <span key={m} className={`console-mark${m === "retired" || m === "not in force" ? " console-mark-warn" : ""}`}>
          {m}
        </span>
      ))}
      {entry.warn && (
        <span className="console-warn-mark" role="img" aria-label={`warning: ${entry.warn}`} title={entry.warn}>
          !
        </span>
      )}
    </span>
  );
}

// MoreMenu holds the page's links that stage curation runs, so they stay reachable
// when there is no suggestion to review (the suggestions section is gone then).
function MoreMenu({ pickedUser }: { pickedUser: string }) {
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
        aria-label="More"
        title="Curation runs"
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
            Review suggestions →
          </Link>
          <Link role="menuitem" to={kbOntologistReportHref()} onClick={() => setOpen(false)}>
            Report what the corpus needs →
          </Link>
        </div>
      )}
    </div>
  );
}
