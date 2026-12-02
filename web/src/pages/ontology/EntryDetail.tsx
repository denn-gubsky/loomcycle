import type { ReactNode } from "react";
import type { OntologyResponse } from "../../api";
import {
  classDirectiveNotes,
  instanceStateLabel,
  relationSummary,
  typedFieldLabel,
} from "../../lib/ontologySections";
import { classWarnings, type OntologyEntry } from "./entries";
import { DetailHeader, MetaGrid, type Crumb } from "../../components/console/parts";

// EntryActions are the operator's retire, delete and adopt of one ontology entry (RFC
// GQ P2.2). Absent for a caller who may not change the ontology (a member).
export type EntryActions = {
  busy: boolean;
  retire: (chunkId: string, name: string) => void;
  remove: (chunkId: string, name: string) => void;
  adopt: (name: string, section?: "relations") => void;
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
}: {
  entry: OntologyEntry;
  // The entries from the root down to this one, for the breadcrumb.
  path: OntologyEntry[];
  sectionLabel: string;
  onSelectSection: () => void;
  onSelectEntry: (id: string) => void;
  state: OntologyResponse;
  actions?: EntryActions;
}) {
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
          title={`Retire "${entry.name}": everything that uses it is kept; nothing new may use it`}
        >
          retire
        </button>,
      );
    }
    buttons.push(
      <button
        key="delete"
        type="button"
        className="console-danger"
        disabled={actions.busy}
        onClick={() => actions.remove(chunkId, entry.name)}
        title={`Delete "${entry.name}" — refused while anything uses it`}
      >
        delete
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
        title={`Copy the standard "${entry.name}" into your document so you can extend or subclass it`}
      >
        adopt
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
        title={`Copy the standard relation kind "${entry.name}" into your Relations section`}
      >
        adopt
      </button>,
    );
  }
  return (
    <div className="console-detail" aria-label={`${entry.kind} ${entry.name}`}>
      <DetailHeader crumbs={crumbs} actions={buttons.length ? buttons : undefined} />
      <div className="console-detail-body">
        <EntryBody entry={entry} />
      </div>
    </div>
  );
}

function Status({ entry }: { entry: OntologyEntry }) {
  const words: ReactNode[] = [];
  for (const m of entry.marks) {
    if (m === "retired") {
      words.push(
        <span key={m} className="ontology-warn" title="Kept for what already uses it; offered for no new write">
          retired
        </span>,
      );
    } else if (m === "locked") {
      words.push(
        <span
          key={m}
          title="@locked: it cannot be renamed, moved, retired or deleted until an operator removes the line"
        >
          locked
        </span>,
      );
    } else words.push(<span key={m}>{m}</span>);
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

function EntryBody({ entry }: { entry: OntologyEntry }) {
  const status = <Status entry={entry} />;
  const hasStatus = entry.marks.length > 0;
  if (entry.term) {
    const t = entry.term;
    // Typed classes (RFC FO) show each field's type and flags; an untyped field reads
    // as its bare name. Typed labels carry commas of their own, so they are separated
    // by semicolons.
    const declared = t.field_specs?.length ? t.field_specs.map(typedFieldLabel) : (t.fields ?? []);
    const inherited = t.inherited_specs?.length ? t.inherited_specs.map(typedFieldLabel) : (t.inherited ?? []);
    const sep = [...declared, ...inherited].some((l) => l.includes(":")) ? "; " : ", ";
    const directives = classDirectiveNotes(t);
    return (
      <>
        <MetaGrid
          rows={[
            ["kind", t.document_class || entry.kind === "document-class" ? "document class" : "class"],
            ["source", entry.standard ? "standard type" : "this deployment"],
            ["status", hasStatus && status],
            ["parent", t.parent && <code>{t.parent}</code>],
            ["fields", declared.length > 0 ? declared.join(sep) : "none of its own"],
            ["inherited", inherited.length > 0 && <span className="ontology-inherited">{inherited.join(sep)}</span>],
            ["directives", directives.length > 0 && directives.join(" · ")],
          ]}
        />
        <Warnings items={classWarnings(t, entry.children.length === 0)} />
      </>
    );
  }
  if (entry.relation) {
    const r = entry.relation;
    return (
      <>
        <MetaGrid
          rows={[
            ["kind", "relation kind"],
            ["source", r.source === "tenant" ? "this deployment" : r.source === "reserved" ? "reserved" : "standard kind"],
            ["status", hasStatus && status],
            ["parent", r.parent && <code>{r.parent}</code>],
            ["declares", relationSummary(r)],
          ]}
        />
        <Warnings items={[...(r.issues ?? []), ...(r.name_issue ? [`name ${r.name_issue}`] : [])]} />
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
            ["kind", "concept scheme"],
            ["status", hasStatus && status],
            ["concepts", String((s.concepts ?? []).length)],
            ["ordered", s.ordered && "yes"],
            ["listed to agents", s.render && "yes"],
          ]}
        />
        <Warnings items={s.issues ?? []} />
        <Meaning text={s.meaning} />
      </>
    );
  }
  if (entry.concept) {
    const c = entry.concept;
    const policy = [c.retention && `retention ${c.retention}`, c.acl && `access ${c.acl}`].filter(Boolean) as string[];
    return (
      <>
        <MetaGrid
          rows={[
            ["kind", "concept"],
            ["scheme", <code>{c.scheme}</code>],
            ["tag", <code>{c.tag}</code>],
            ["status", hasStatus && status],
            ["notation", c.notation],
            ["rank", c.rank !== undefined && String(c.rank)],
            ["also", (c.alt ?? []).length > 0 && (c.alt ?? []).join(", ")],
            ["exact match", c.exact_match],
            ["policy", policy.length > 0 && `${policy.join(", ")} (not enforced yet)`],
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
            ["kind", "instance"],
            ["instance of", i.class && <code>{i.class}</code>],
            ["state", <span className={i.state === "error" ? "ontology-warn" : undefined}>{instanceStateLabel(i)}</span>],
            ["registry key", i.key && <code>{i.key}</code>],
            ["status", hasStatus && status],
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
            ["kind", "grammar"],
            ["under", g.class && <code>{g.class}</code>],
            ["patterns", String(g.patterns?.length ?? 0)],
            ["resolves to", g.resolve && <code>{g.resolve}</code>],
            ["scope rules", (g.scopes?.length ?? 0) > 0 && String(g.scopes?.length)],
            ["anchor rules", (g.anchors?.length ?? 0) > 0 && String(g.anchors?.length)],
          ]}
        />
        <Warnings items={g.issue ? [`disabled: ${g.issue}`] : []} />
        {rules.length > 0 && (
          <>
            <div className="console-section-label">rules</div>
            <pre className="ontology-evidence ontology-rules">{rules.join("\n")}</pre>
          </>
        )}
      </>
    );
  }
  return null;
}
