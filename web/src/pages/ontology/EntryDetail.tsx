import { useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import type { OntologyResponse, OntologyScheme } from "../../api";
import { ontologyEditHref } from "../../lib/ontologyEditHref";
import { defaultSchemeDocPath, defaultSchemeDocTitle, schemeIsEmpty } from "../../lib/ontologySchemeDocument";
import { useKnowledgeT } from "../../i18n/knowledge";
import {
  classDirectiveNotes,
  conceptPolicy,
  instanceStateLabel,
  relationSummary,
  typedFieldLabel,
} from "../../lib/ontologySections";
import { classWarnings, entryKindLabel, markLabel, type OntologyEntry } from "./entries";
import { DetailHeader, MetaGrid, type Crumb } from "../../components/console/parts";

// EntryActions are the operator's retire, delete and adopt of one ontology entry (RFC
// GQ P2.2). Absent for a caller who may not change the ontology (a member).
export type EntryActions = {
  busy: boolean;
  retire: (chunkId: string, name: string) => void;
  remove: (chunkId: string, name: string) => void;
  adopt: (name: string, section?: "relations") => void;
  // RFC GM P1.5 PR7: move a scheme's concepts into a new scheme document
  // (toDocument) or back inline under the entry.
  moveScheme: (chunkId: string, name: string, toDocument: boolean) => void;
  // RFC GM P1.5: give an empty scheme a new empty scheme document; an empty title or
  // path takes the server's default.
  createSchemeDocument: (name: string, title: string, path: string) => void;
};

// EntryDetail is one entry in the detail pane: a header with its breadcrumb and every
// action the entry offers, then what it declares, its warnings, and its meaning.
//
// Delete is offered on every entry with a chunk: the runtime refuses it while anything
// rests on the entry, for every caller, and the page shows that refusal with its
// counts — the operator learns what uses the entry by asking, never by losing it. A
// locked entry (RFC GQ P2.3) is offered neither retire nor delete: the runtime refuses
// both until an operator removes the @locked line in the document editor.
export default function EntryDetail({
  entry,
  path,
  sectionLabel,
  onSelectSection,
  onSelectEntry,
  state,
  actions,
  onLoadMoreConcepts,
  note,
  schemeTree,
}: {
  entry: OntologyEntry;
  // The entries from the root down to this one, for the breadcrumb.
  path: OntologyEntry[];
  sectionLabel: string;
  onSelectSection: () => void;
  onSelectEntry: (id: string) => void;
  state: OntologyResponse;
  actions?: EntryActions;
  // RFC GM P1.5: read a cut scheme's next page of concepts onto it.
  onLoadMoreConcepts?: (scheme: string) => Promise<void>;
  // What the last page read said about the scheme (read again from the top).
  note?: string | null;
  // RFC HU P3: a scheme's Tree tab, the taxonomy tree editor. Absent → no tabs.
  schemeTree?: (scheme: OntologyScheme) => ReactNode;
}) {
  const t = useKnowledgeT();
  // The entry whose scheme-document form is open; another entry selected closes it.
  const [docFormFor, setDocFormFor] = useState<string | null>(null);
  // The entry whose Tree tab is open; another entry selected opens on its details.
  const [treeFor, setTreeFor] = useState<string | null>(null);
  const treeOpen = !!entry.scheme && !!schemeTree && treeFor === entry.id;
  const crumbs: Crumb[] = [
    { label: sectionLabel, onClick: onSelectSection },
    ...path.slice(0, -1).map((e) => ({ label: e.name, onClick: () => onSelectEntry(e.id) })),
    { label: entry.name },
  ];
  const buttons: ReactNode[] = [];
  if (actions && entry.chunkId && !entry.locked) {
    const chunkId = entry.chunkId;
    if (!entry.retired) {
      buttons.push(
        <button
          key="retire"
          type="button"
          disabled={actions.busy}
          onClick={() => actions.retire(chunkId, entry.name)}
          title={t("knowledge.ontology.detail.retireTitle", { name: entry.name })}
        >
          {t("knowledge.ontology.detail.retire")}
        </button>,
      );
    }
    buttons.push(
      <button
        key="delete"
        type="button"
        className="danger"
        disabled={actions.busy}
        onClick={() => actions.remove(chunkId, entry.name)}
        title={t("knowledge.ontology.detail.deleteTitle", { name: entry.name })}
      >
        {t("knowledge.ontology.detail.delete")}
      </button>,
    );
  }
  // CREATE SCHEME DOCUMENT — an empty scheme (no concepts, no @document) gets a new
  // empty scheme document of its own (RFC GM P1.5). It replaces "Move into a document"
  // there, so one state offers one way. Not on a locked scheme: the route writes
  // @document into the entry, which the lock refuses; a locked empty scheme keeps the
  // move. Not on a retired one, which the runtime refuses.
  const createsDocument =
    !!actions && !!entry.scheme && !!entry.chunkId && !entry.retired && !entry.locked && schemeIsEmpty(entry.scheme);
  const docFormOpen = createsDocument && docFormFor === entry.id;
  if (actions && createsDocument) {
    buttons.push(
      <button
        key="scheme-document"
        type="button"
        disabled={actions.busy || docFormOpen}
        onClick={() => setDocFormFor(entry.id)}
        title={t("knowledge.ontology.scheme.document.createTitle", { name: entry.name })}
      >
        {t("knowledge.ontology.scheme.document.create")}
      </button>,
    );
  }
  // MOVE — a scheme's concepts into a scheme document, or back inline (RFC GM P1.5
  // PR7). Offered on a locked scheme too: a lock keeps an entry's name and place, which
  // the move does not change. Not on a retired one, which the runtime refuses.
  if (actions && entry.scheme && entry.chunkId && !entry.retired && !createsDocument) {
    const chunkId = entry.chunkId;
    const toDocument = !entry.scheme.document;
    buttons.push(
      <button
        key="move-scheme"
        type="button"
        disabled={actions.busy}
        onClick={() => actions.moveScheme(chunkId, entry.name, toDocument)}
        title={
          toDocument
            ? t("knowledge.ontology.scheme.move.toDocumentTitle", { name: entry.name })
            : t("knowledge.ontology.scheme.move.inlineTitle", { name: entry.name })
        }
      >
        {toDocument ? t("knowledge.ontology.scheme.move.toDocument") : t("knowledge.ontology.scheme.move.inline")}
      </button>,
    );
  }
  // ADOPT — a standard type or kind the document does not declare. Offered on the
  // entry because the documented way to subclass one is to declare it yourself first.
  if (actions && entry.standard && entry.kind === "class" && (state.adoptable ?? []).includes(entry.name)) {
    buttons.push(
      <button
        key="adopt"
        type="button"
        disabled={actions.busy}
        onClick={() => actions.adopt(entry.name)}
        title={t("knowledge.ontology.detail.adoptTitle", { name: entry.name })}
      >
        {t("knowledge.ontology.detail.adopt")}
      </button>,
    );
  }
  if (
    actions &&
    entry.standard &&
    entry.kind === "relation" &&
    (state.adoptable_relations ?? []).includes(entry.name)
  ) {
    buttons.push(
      <button
        key="adopt"
        type="button"
        disabled={actions.busy}
        onClick={() => actions.adopt(entry.name, "relations")}
        title={t("knowledge.ontology.detail.adoptRelationTitle", { name: entry.name })}
      >
        {t("knowledge.ontology.detail.adopt")}
      </button>,
    );
  }
  return (
    <div className="console-detail" aria-label={t("knowledge.ontology.detail.aria", { kind: entryKindLabel(entry.kind, t), name: entry.name })}>
      <DetailHeader crumbs={crumbs} actions={buttons.length ? buttons : undefined} />
      <div className="console-detail-body">
        {actions && docFormOpen && (
          <SchemeDocumentForm
            key={entry.id}
            busy={actions.busy}
            defaultTitle={defaultSchemeDocTitle(entry.name)}
            defaultPath={defaultSchemeDocPath(state.path, entry.name)}
            onCreate={(title, path) => actions.createSchemeDocument(entry.name, title, path)}
            onCancel={() => setDocFormFor(null)}
          />
        )}
        {entry.scheme && schemeTree && (
          <div className="scope-tabs" role="tablist" aria-label={t("knowledge.ontology.schemeTree.tabsAria")}>
            <button
              type="button"
              role="tab"
              aria-selected={!treeOpen}
              className={treeOpen ? undefined : "on"}
              onClick={() => setTreeFor(null)}
            >
              {t("knowledge.ontology.schemeTree.tab.details")}
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={treeOpen}
              className={treeOpen ? "on" : undefined}
              onClick={() => setTreeFor(entry.id)}
            >
              {t("knowledge.ontology.schemeTree.tab.tree")}
            </button>
          </div>
        )}
        {treeOpen && entry.scheme && schemeTree ? (
          schemeTree(entry.scheme)
        ) : (
          <EntryBody entry={entry} onLoadMoreConcepts={onLoadMoreConcepts} note={note} />
        )}
      </div>
    </div>
  );
}

// SchemeDocumentForm takes the optional title and path of a new scheme document (RFC GM
// P1.5). Each placeholder is the server's default, which an empty field takes; the
// page asks for confirmation before anything is sent.
function SchemeDocumentForm({
  busy,
  defaultTitle,
  defaultPath,
  onCreate,
  onCancel,
}: {
  busy: boolean;
  defaultTitle: string;
  defaultPath: string;
  onCreate: (title: string, path: string) => void;
  onCancel: () => void;
}) {
  const t = useKnowledgeT();
  const [title, setTitle] = useState("");
  const [path, setPath] = useState("");
  return (
    <form
      className="onto-scheme-doc-form"
      onSubmit={(e) => {
        e.preventDefault();
        onCreate(title, path);
      }}
    >
      <label>
        <span>{t("knowledge.ontology.scheme.document.titleLabel")}</span>
        <input type="text" value={title} placeholder={defaultTitle} onChange={(e) => setTitle(e.target.value)} disabled={busy} />
      </label>
      <label>
        <span>{t("knowledge.ontology.scheme.document.pathLabel")}</span>
        <input type="text" value={path} placeholder={defaultPath} onChange={(e) => setPath(e.target.value)} disabled={busy} />
      </label>
      <p className="settings-help">{t("knowledge.ontology.scheme.document.hint")}</p>
      <div className="settings-row-actions">
        <button type="submit" disabled={busy}>
          {t("knowledge.ontology.scheme.document.submit")}
        </button>
        <button type="button" onClick={onCancel} disabled={busy}>
          {t("knowledge.ontology.scheme.document.cancel")}
        </button>
      </div>
    </form>
  );
}

// LoadMore reads a cut scheme's next page of concepts (RFC GM P1.5).
function LoadMore({ onLoad }: { onLoad: () => Promise<void> }) {
  const t = useKnowledgeT();
  const [busy, setBusy] = useState(false);
  return (
    <div className="settings-row-actions">
      <button
        type="button"
        disabled={busy}
        onClick={() => {
          setBusy(true);
          void onLoad().finally(() => setBusy(false));
        }}
      >
        {busy ? t("knowledge.ontology.scheme.loading") : t("knowledge.ontology.scheme.loadMore")}
      </button>
    </div>
  );
}

function Status({ entry }: { entry: OntologyEntry }) {
  const t = useKnowledgeT();
  const words: ReactNode[] = [];
  for (const m of entry.marks) {
    if (m === "retired") {
      words.push(
        <span key={m} className="ontology-warn" title={t("knowledge.ontology.detail.retiredTitle")}>
          {markLabel(m, t)}
        </span>,
      );
    } else if (m === "locked") {
      words.push(
        <span key={m} title={t("knowledge.ontology.detail.lockedTitle")}>
          {markLabel(m, t)}
        </span>,
      );
    } else words.push(<span key={m}>{markLabel(m, t)}</span>);
  }
  if (words.length === 0) return null;
  return (
    <>
      {words.map((w, i) => (
        <span key={i}>
          {i > 0 && " · "}
          {w}
        </span>
      ))}
    </>
  );
}

function Warnings({ items }: { items: string[] }) {
  if (items.length === 0) return null;
  return (
    <ul className="onto-warnings">
      {items.map((w) => (
        <li key={w} className="ontology-warn">
          {w}
        </li>
      ))}
    </ul>
  );
}

function Meaning({ text }: { text?: string }) {
  return text ? <p className="onto-meaning">{text}</p> : null;
}

function EntryBody({
  entry,
  onLoadMoreConcepts,
  note,
}: {
  entry: OntologyEntry;
  onLoadMoreConcepts?: (scheme: string) => Promise<void>;
  note?: string | null;
}) {
  const t = useKnowledgeT();
  const yes = t("knowledge.ontology.value.yes");
  const status = <Status entry={entry} />;
  const hasStatus = entry.marks.length > 0;
  if (entry.term) {
    const term = entry.term;
    // Typed classes (RFC FO) show each field's type and flags; an untyped field reads
    // as its bare name. Typed labels carry commas of their own, so they are separated
    // by semicolons.
    const declared = term.field_specs?.length ? term.field_specs.map(typedFieldLabel) : (term.fields ?? []);
    const inherited = term.inherited_specs?.length ? term.inherited_specs.map(typedFieldLabel) : (term.inherited ?? []);
    const sep = [...declared, ...inherited].some((l) => l.includes(":")) ? "; " : ", ";
    const directives = classDirectiveNotes(term, t);
    return (
      <>
        <MetaGrid
          rows={[
            [
              t("knowledge.ontology.meta.kind"),
              term.document_class || entry.kind === "document-class"
                ? t("knowledge.ontology.value.documentClass")
                : t("knowledge.ontology.value.class"),
            ],
            [
              t("knowledge.ontology.meta.source"),
              entry.standard ? t("knowledge.ontology.value.standardType") : t("knowledge.ontology.value.thisDeployment"),
            ],
            [t("knowledge.ontology.meta.status"), hasStatus && status],
            [t("knowledge.ontology.meta.parent"), term.parent && <code>{term.parent}</code>],
            [
              t("knowledge.ontology.meta.fields"),
              declared.length > 0 ? declared.join(sep) : t("knowledge.ontology.value.noneOwn"),
            ],
            [
              t("knowledge.ontology.meta.inherited"),
              inherited.length > 0 && <span className="ontology-inherited">{inherited.join(sep)}</span>,
            ],
            [t("knowledge.ontology.meta.directives"), directives.length > 0 && directives.join(" · ")],
          ]}
        />
        <Warnings items={classWarnings(term, entry.children.length === 0, t)} />
      </>
    );
  }
  if (entry.relation) {
    const r = entry.relation;
    return (
      <>
        <MetaGrid
          rows={[
            [t("knowledge.ontology.meta.kind"), t("knowledge.ontology.value.relationKind")],
            [
              t("knowledge.ontology.meta.source"),
              r.source === "tenant"
                ? t("knowledge.ontology.value.thisDeployment")
                : r.source === "reserved"
                  ? t("knowledge.ontology.value.reserved")
                  : t("knowledge.ontology.value.standardKind"),
            ],
            [t("knowledge.ontology.meta.status"), hasStatus && status],
            [t("knowledge.ontology.meta.parent"), r.parent && <code>{r.parent}</code>],
            [t("knowledge.ontology.meta.declares"), relationSummary(r, t)],
          ]}
        />
        <Warnings
          items={[
            ...(r.issues ?? []),
            ...(r.name_issue ? [t("knowledge.ontology.entry.nameIssue", { issue: r.name_issue })] : []),
          ]}
        />
        <Meaning text={r.meaning} />
      </>
    );
  }
  if (entry.scheme) {
    const s = entry.scheme;
    return (
      <>
        <MetaGrid
          rows={[
            [t("knowledge.ontology.meta.kind"), t("knowledge.ontology.value.conceptScheme")],
            [t("knowledge.ontology.meta.status"), hasStatus && status],
            [
              t("knowledge.ontology.meta.concepts"),
              s.concepts_total !== undefined && s.concepts_total > (s.concepts ?? []).length
                ? t("knowledge.ontology.scheme.shownOf", { shown: (s.concepts ?? []).length, total: s.concepts_total })
                : String((s.concepts ?? []).length),
            ],
            [t("knowledge.ontology.meta.ordered"), s.ordered && yes],
            [t("knowledge.ontology.meta.listed"), s.render && yes],
            [
              t("knowledge.ontology.meta.schemeDocument"),
              s.document && <Link to={ontologyEditHref(s.document)}>{s.document}</Link>,
            ],
          ]}
        />
        {note && (
          <div className="settings-help" role="status">
            {note.split("\n").map((line, i) => (
              <p key={i}>{line}</p>
            ))}
          </div>
        )}
        {s.concepts_next && onLoadMoreConcepts && <LoadMore onLoad={() => onLoadMoreConcepts(s.name)} />}
        <Warnings items={s.issues ?? []} />
        <Meaning text={s.meaning} />
      </>
    );
  }
  if (entry.concept) {
    const c = entry.concept;
    const policy = conceptPolicy(c, t);
    return (
      <>
        <MetaGrid
          rows={[
            [t("knowledge.ontology.meta.kind"), t("knowledge.ontology.value.concept")],
            [t("knowledge.ontology.meta.scheme"), <code>{c.scheme}</code>],
            [t("knowledge.ontology.meta.tag"), <code>{c.tag}</code>],
            [t("knowledge.ontology.meta.status"), hasStatus && status],
            [t("knowledge.ontology.meta.notation"), c.notation],
            [t("knowledge.ontology.meta.rank"), c.rank !== undefined && String(c.rank)],
            [t("knowledge.ontology.meta.also"), (c.alt ?? []).length > 0 && (c.alt ?? []).join(", ")],
            [t("knowledge.ontology.meta.exactMatch"), c.exact_match],
            [
              t("knowledge.ontology.meta.policy"),
              policy.length > 0 && t("knowledge.ontology.concept.notEnforced", { policy: policy.join(", ") }),
            ],
          ]}
        />
        <Warnings items={c.issues ?? []} />
        <Meaning text={c.meaning} />
      </>
    );
  }
  if (entry.instance) {
    const i = entry.instance;
    return (
      <>
        <MetaGrid
          rows={[
            [t("knowledge.ontology.meta.kind"), t("knowledge.ontology.value.instance")],
            [t("knowledge.ontology.meta.instanceOf"), i.class && <code>{i.class}</code>],
            [
              t("knowledge.ontology.meta.state"),
              <span className={i.state === "error" ? "ontology-warn" : undefined}>{instanceStateLabel(i, t)}</span>,
            ],
            [t("knowledge.ontology.meta.registryKey"), i.key && <code>{i.key}</code>],
            [t("knowledge.ontology.meta.status"), hasStatus && status],
          ]}
        />
      </>
    );
  }
  if (entry.grammar) {
    const g = entry.grammar;
    const rules = [
      ...(g.patterns ?? []).map((x) => `pattern: ${x}`),
      ...(g.resolve ? [`resolve: ${g.resolve}`] : []),
      ...(g.scopes ?? []).map((r) => `scope: ${r.pattern} => ${r.templates.join(" | ")}`),
      ...(g.anchors ?? []).map((r) => `anchor: ${r.pattern} => ${r.templates.join(" | ")}`),
    ];
    return (
      <>
        <MetaGrid
          rows={[
            [t("knowledge.ontology.meta.kind"), t("knowledge.ontology.value.grammar")],
            [t("knowledge.ontology.meta.under"), g.class && <code>{g.class}</code>],
            [t("knowledge.ontology.meta.patterns"), String(g.patterns?.length ?? 0)],
            [t("knowledge.ontology.meta.resolvesTo"), g.resolve && <code>{g.resolve}</code>],
            [t("knowledge.ontology.meta.scopeRules"), (g.scopes?.length ?? 0) > 0 && String(g.scopes?.length)],
            [t("knowledge.ontology.meta.anchorRules"), (g.anchors?.length ?? 0) > 0 && String(g.anchors?.length)],
          ]}
        />
        <Warnings items={g.issue ? [t("knowledge.ontology.entry.disabledIssue", { issue: g.issue })] : []} />
        {rules.length > 0 && (
          <>
            <div className="console-section-label">{t("knowledge.ontology.meta.rules")}</div>
            <pre className="ontology-evidence ontology-rules">{rules.join("\n")}</pre>
          </>
        )}
      </>
    );
  }
  return null;
}
