import type {
  OntologyConcept,
  OntologyGrammar,
  OntologyInstanceState,
  OntologyProposal,
  OntologyRelation,
  OntologyResponse,
  OntologyScheme,
  OntologyTerm,
} from "../../api";
import type { OntologyTabId } from "../../lib/ontologySections";
import type { KnowledgeT } from "../../i18n/knowledge";
import { englishKnowledgeT } from "../../lib/ontologyText";
import { proposalKind } from "./proposalKind";

// The ontology console's left pane lists one section's entries as a tree. This
// module turns the ontology read into those rows — pure, so what each row says
// (and what it warns about) is tested without rendering.

export type EntryKind =
  | "suggestion"
  | "class"
  | "document-class"
  | "relation"
  | "scheme"
  | "concept"
  | "instance"
  | "grammar";

export interface OntologyEntry {
  // Unique across the page: section, kind and the entry's own name or tag.
  id: string;
  kind: EntryKind;
  name: string;
  // The short meta at the row's right edge ("3 fields", "instance of Unit").
  meta?: string;
  // The first warning, shown as a mark; the detail lists all of them.
  warn?: string;
  // "yours", "not in force", "reserved", "retired", "locked", "listed to agents" — a
  // word, not a sentence. Kept as the English code; markLabel words it for the page.
  marks: string[];
  // The entry's chunk, for retire and delete. Absent → neither is offered.
  chunkId?: string;
  retired?: boolean;
  locked?: boolean;
  children: OntologyEntry[];
  // What the detail pane renders; exactly one is set for the entry's kind.
  term?: OntologyTerm;
  // A class layered over the standard ones: true when the standard set has it and
  // the tenant does not (adoptable), false for the tenant's own.
  standard?: boolean;
  relation?: OntologyRelation;
  scheme?: OntologyScheme;
  concept?: OntologyConcept;
  instance?: OntologyInstanceState;
  grammar?: OntologyGrammar;
  proposal?: OntologyProposal;
}

// Depth-bounded even though the chunk tree cannot cycle: a malformed term list must not
// be able to hang the operator's browser on the one page they would use to fix it.
const MAX_DEPTH = 8;

// nest attaches each item under its parent by name. An ORPHAN — an item whose named
// parent is absent — is a root rather than dropped: an entry missing from the panel is
// one the operator cannot see is in force.
function nest(items: OntologyEntry[], parentOf: (e: OntologyEntry) => string | undefined): OntologyEntry[] {
  const byName = new Map(items.map((e) => [e.name, e]));
  const roots: OntologyEntry[] = [];
  for (const e of items) {
    const p = parentOf(e);
    const parent = p ? byName.get(p) : undefined;
    if (parent && parent !== e) parent.children.push(e);
    else roots.push(e);
  }
  const prune = (ns: OntologyEntry[], depth: number) => {
    for (const n of ns) {
      if (depth >= MAX_DEPTH) n.children = [];
      else prune(n.children, depth + 1);
    }
  };
  prune(roots, 0);
  return roots;
}

// phantomWarning is the class warning the old panel carried: a LEAF that declares no
// fields of its own. The test is on DECLARED fields, not the total — an operator who
// adds a section chunk for readability under `project` makes it a subclass that
// inherits its parent's fields, so a total-based test would see a well-formed type.
// A node with children that declares nothing is a deliberate abstract grouping.
export function classWarnings(t: OntologyTerm, isLeaf: boolean, tr: KnowledgeT = englishKnowledgeT): string[] {
  const out = [...(t.issues ?? [])];
  if ((t.fields ?? []).length === 0 && isLeaf) out.push(tr("knowledge.ontology.entry.phantom"));
  if (t.name_issue) out.push(tr("knowledge.ontology.entry.nameIssue", { issue: t.name_issue }));
  return out;
}

// markLabel words a row's mark (an English code in OntologyEntry.marks) for the page.
export function markLabel(m: string, tr: KnowledgeT = englishKnowledgeT): string {
  switch (m) {
    case "yours":
      return tr("knowledge.ontology.mark.yours");
    case "not in force":
      return tr("knowledge.ontology.mark.notInForce");
    case "reserved":
      return tr("knowledge.ontology.mark.reserved");
    case "retired":
      return tr("knowledge.ontology.mark.retired");
    case "locked":
      return tr("knowledge.ontology.mark.locked");
    case "listed to agents":
      return tr("knowledge.ontology.mark.listed");
    default:
      return m;
  }
}

// entryKindLabel names an entry's kind, for the detail pane's accessible name.
export function entryKindLabel(kind: EntryKind, tr: KnowledgeT = englishKnowledgeT): string {
  switch (kind) {
    case "suggestion":
      return tr("knowledge.ontology.entryKind.suggestion");
    case "class":
      return tr("knowledge.ontology.entryKind.class");
    case "document-class":
      return tr("knowledge.ontology.entryKind.documentClass");
    case "relation":
      return tr("knowledge.ontology.entryKind.relation");
    case "scheme":
      return tr("knowledge.ontology.entryKind.scheme");
    case "concept":
      return tr("knowledge.ontology.entryKind.concept");
    case "instance":
      return tr("knowledge.ontology.entryKind.instance");
    case "grammar":
      return tr("knowledge.ontology.entryKind.grammar");
  }
}

function fieldsMeta(t: OntologyTerm, tr: KnowledgeT): string {
  const total = (t.fields ?? []).length + (t.inherited ?? []).length;
  return total === 0 ? tr("knowledge.ontology.entry.noFields") : tr("knowledge.ontology.entry.fields", { count: total });
}

function statusMarks(e: { entry_status?: string; locked?: boolean }): string[] {
  return [e.entry_status === "retired" && "retired", e.locked && "locked"].filter(Boolean) as string[];
}

// classEntries is the classes section: the tenant's own classes and the standard ones
// it has not redefined, in one tree. The old page showed the two side by side; one
// tree with the tenant's marked keeps "what is in force" and "what is mine" both
// readable while the standard types stay reachable (to adopt).
function classEntries(r: OntologyResponse, tr: KnowledgeT): OntologyEntry[] {
  const own = r.terms ?? [];
  const ownNames = new Set(own.map((t) => t.name));
  const inForce = new Set((r.effective ?? []).filter((t) => t.source === "tenant").map((t) => t.name));
  const items: OntologyEntry[] = [
    ...own.map((t) => termEntry(t, "class", false, inForce.has(t.name), r.class_chunks?.[t.name], tr)),
    ...(r.effective ?? [])
      .filter((t) => !ownNames.has(t.name))
      .map((t) => termEntry(t, "class", t.source === "base", true, undefined, tr)),
  ];
  return finishTerms(nest(items, (e) => e.term?.parent), tr);
}

function documentClassEntries(r: OntologyResponse, tr: KnowledgeT): OntologyEntry[] {
  return finishTerms(
    nest(
      (r.document_classes ?? []).map((t) => termEntry(t, "document-class", t.source === "base", true, undefined, tr)),
      (e) => e.term?.parent,
    ),
    tr,
  );
}

function termEntry(
  t: OntologyTerm,
  kind: "class" | "document-class",
  standard: boolean,
  inForce: boolean,
  chunkId: string | undefined,
  tr: KnowledgeT,
): OntologyEntry {
  const marks = [
    !standard && t.source === "tenant" && (inForce ? "yours" : "not in force"),
    ...statusMarks(t),
  ].filter(Boolean) as string[];
  return {
    id: `${kind}:${t.name}`,
    kind,
    name: t.name,
    meta: fieldsMeta(t, tr),
    marks,
    chunkId,
    retired: t.entry_status === "retired",
    locked: t.locked,
    children: [],
    term: t,
    standard,
  };
}

// The phantom test needs the tree (a leaf is known only once children are attached).
function finishTerms(roots: OntologyEntry[], tr: KnowledgeT): OntologyEntry[] {
  const walk = (ns: OntologyEntry[]) =>
    ns.forEach((n) => {
      n.warn = classWarnings(n.term!, n.children.length === 0, tr)[0];
      walk(n.children);
    });
  walk(roots);
  return roots;
}

// relationEntries mirrors classEntries: the tenant's own kinds and the standard (and
// reserved) kinds in force that it has not redefined.
function relationEntries(r: OntologyResponse, tr: KnowledgeT): OntologyEntry[] {
  const own = r.relations ?? [];
  const ownNames = new Set(own.map((x) => x.name));
  const inForce = new Set((r.effective_relations ?? []).filter((x) => x.source === "tenant").map((x) => x.name));
  const items = [
    ...own.map((x) => relationEntry(x, inForce.has(x.name) ? "yours" : "not in force", tr)),
    ...(r.effective_relations ?? [])
      .filter((x) => !ownNames.has(x.name))
      .map((x) => relationEntry(x, x.source === "reserved" ? "reserved" : undefined, tr)),
  ];
  const roots = nest(items, (e) => e.relation?.parent);
  const sort = (ns: OntologyEntry[]) => {
    ns.sort((a, b) => a.name.localeCompare(b.name));
    ns.forEach((n) => sort(n.children));
  };
  sort(roots);
  return roots;
}

function relationEntry(x: OntologyRelation, mark: string | undefined, tr: KnowledgeT): OntologyEntry {
  const any = tr("knowledge.ontology.entry.any");
  const ends =
    (x.domain ?? []).length || (x.range ?? []).length
      ? `${(x.domain ?? []).join("|") || any} → ${(x.range ?? []).join("|") || any}`
      : undefined;
  return {
    id: `relation:${x.name}`,
    kind: "relation",
    name: x.name,
    meta: x.symmetric ? tr("knowledge.ontology.entry.eitherWay") : ends,
    warn: [...(x.issues ?? []), ...(x.name_issue ? [tr("knowledge.ontology.entry.nameIssue", { issue: x.name_issue })] : [])][0],
    marks: [mark, ...statusMarks(x)].filter(Boolean) as string[],
    chunkId: x.source === "tenant" ? x.chunk_id : undefined,
    retired: x.entry_status === "retired",
    locked: x.locked,
    children: [],
    relation: x,
    standard: x.source !== "tenant",
  };
}

// schemeEntries: each scheme, its concepts nested broader to narrower by their path.
function schemeEntries(r: OntologyResponse, tr: KnowledgeT): OntologyEntry[] {
  return (r.schemes ?? []).map((sc) => {
    const concepts = (sc.concepts ?? []).map(
      (c): OntologyEntry => ({
        id: `concept:${c.tag}`,
        kind: "concept",
        name: c.name,
        meta: c.notation,
        warn: (c.issues ?? [])[0],
        marks: statusMarks(c),
        chunkId: c.chunk_id,
        retired: c.entry_status === "retired",
        locked: c.locked,
        children: [],
        concept: c,
      }),
    );
    // A concept's parent is the concept one step up its path; nesting by tag rather
    // than by name, because two branches may each hold a concept of the same name.
    const byPath = new Map(concepts.map((e) => [e.concept!.path.join("/"), e]));
    const roots: OntologyEntry[] = [];
    for (const e of concepts) {
      const p = e.concept!.path;
      const parent = p.length > 1 ? byPath.get(p.slice(0, -1).join("/")) : undefined;
      if (parent && parent !== e && p.length <= MAX_DEPTH) parent.children.push(e);
      else roots.push(e);
    }
    const n = concepts.length;
    return {
      id: `scheme:${sc.name}`,
      kind: "scheme",
      name: sc.name,
      // A scheme cut at 500 concepts (RFC GM P1.5) counts all it has.
      meta: tr("knowledge.ontology.entry.concepts", { count: sc.concepts_total ?? n }),
      warn: (sc.issues ?? [])[0],
      marks: [sc.render && "listed to agents", ...statusMarks(sc)].filter(Boolean) as string[],
      chunkId: sc.chunk_id,
      retired: sc.entry_status === "retired",
      locked: sc.locked,
      children: roots,
      scheme: sc,
    };
  });
}

function instanceEntries(r: OntologyResponse, tr: KnowledgeT): OntologyEntry[] {
  return (r.instances?.instances ?? []).map((i) => ({
    id: `instance:${i.name}`,
    kind: "instance" as const,
    name: i.name,
    meta: i.class,
    warn: i.state === "error" ? i.note || tr("knowledge.ontology.entry.notAdopted") : undefined,
    marks: [i.state === "retired" && "retired", i.locked && "locked"].filter(Boolean) as string[],
    chunkId: r.instance_chunks?.[i.name],
    retired: i.state === "retired",
    locked: i.locked,
    children: [],
    instance: i,
  }));
}

function grammarEntries(r: OntologyResponse, tr: KnowledgeT): OntologyEntry[] {
  return (r.grammars ?? []).map((g) => {
    const n = g.patterns?.length ?? 0;
    return {
      id: `grammar:${g.name}`,
      kind: "grammar" as const,
      name: g.name,
      meta: g.issue ? tr("knowledge.ontology.entry.disabled") : tr("knowledge.ontology.entry.patterns", { count: n }),
      warn: g.issue ? tr("knowledge.ontology.entry.disabledIssue", { issue: g.issue }) : undefined,
      marks: [],
      children: [],
      grammar: g,
    };
  });
}

function suggestionEntries(r: OntologyResponse, tr: KnowledgeT): OntologyEntry[] {
  return (r.proposals ?? [])
    .filter((p) => p.status === "proposed")
    .map((p) => ({
      id: `suggestion:${p.chunk_id}`,
      kind: "suggestion" as const,
      name: p.name,
      meta: proposalKind(p, tr),
      marks: [],
      children: [],
      proposal: p,
    }));
}

// sectionEntries is the tree for one section. Health and releases have no entries:
// their content is a report and a table, shown whole in the detail pane.
export function sectionEntries(
  section: OntologyTabId,
  r: OntologyResponse,
  tr: KnowledgeT = englishKnowledgeT,
): OntologyEntry[] {
  switch (section) {
    case "suggestions":
      return suggestionEntries(r, tr);
    case "classes":
      return classEntries(r, tr);
    case "document-classes":
      return documentClassEntries(r, tr);
    case "relations":
      return relationEntries(r, tr);
    case "schemes":
      return schemeEntries(r, tr);
    case "instances":
      return instanceEntries(r, tr);
    case "grammars":
      return grammarEntries(r, tr);
    default:
      return [];
  }
}

// filterEntries keeps the entries whose name contains the query (case-insensitive),
// with the ancestors that lead to them, so a match deep in a tree stays in place.
export function filterEntries(entries: OntologyEntry[], query: string): OntologyEntry[] {
  const q = query.trim().toLowerCase();
  if (!q) return entries;
  const out: OntologyEntry[] = [];
  for (const e of entries) {
    const children = filterEntries(e.children, q);
    if (e.name.toLowerCase().includes(q) || children.length > 0) out.push({ ...e, children });
  }
  return out;
}

// pathTo is the chain of entries from a root down to the one with id, for the
// detail's breadcrumb; empty when it is not in the tree.
export function pathTo(entries: OntologyEntry[], id: string): OntologyEntry[] {
  for (const e of entries) {
    if (e.id === id) return [e];
    const below = pathTo(e.children, id);
    if (below.length) return [e, ...below];
  }
  return [];
}

export function countEntries(entries: OntologyEntry[]): number {
  return entries.reduce((n, e) => n + 1 + countEntries(e.children), 0);
}
