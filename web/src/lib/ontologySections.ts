// ontologySections — formatting for the sectioned ontology (RFC FO) in the
// Settings → Ontology panel. Pure so it is tested without rendering.

import type {
  OntologyConcept,
  OntologyInstanceState,
  OntologyFieldSpec,
  OntologyRelation,
  OntologyResponse,
  OntologyTerm,
} from "../api";
import type { KnowledgeT } from "../i18n/knowledge";
import { englishKnowledgeT } from "./ontologyText";

// typedFieldLabel renders one typed field the way an operator wrote it:
// `rank: concept(normative-rank), required`. A plain text field with no flags
// is just its name, so an ontology that never typed anything reads as before.
export function typedFieldLabel(f: OntologyFieldSpec): string {
  let type = "";
  if (f.type === "enum") type = `enum(${(f.enum ?? []).join(", ")})`;
  else if (f.type === "concept" || f.type === "ref") type = `${f.type}(${f.range ?? ""})`;
  else if (f.type && f.type !== "text") type = f.type;
  const flags = [f.required && "required", f.identity && "identity", f.unique && "unique"].filter(
    Boolean,
  ) as string[];
  const tail = [type, ...flags].filter(Boolean).join(", ");
  return tail ? `${f.name}: ${tail}` : f.name;
}

// classDirectiveNotes lists the class directives a term carries (declared or
// inherited), for the one-line summary under the class name. Inherited ones are
// marked so the panel never claims a declaration the class did not write.
export function classDirectiveNotes(t: OntologyTerm, tr: KnowledgeT = englishKnowledgeT): string[] {
  const out: string[] = [];
  const declared: Record<string, string | undefined> = {
    identifier_pattern: t.identifier_pattern,
    title_pattern: t.title_pattern,
    anchor_grammar: t.anchor_grammar,
    citation_grammar: t.citation_grammar,
    definitions: t.definitions,
    exclude: t.exclude?.join(", "),
  };
  const labels: Record<string, string> = {
    identifier_pattern: tr("knowledge.ontology.directive.identifierPattern"),
    title_pattern: tr("knowledge.ontology.directive.titlePattern"),
    anchor_grammar: tr("knowledge.ontology.directive.anchors"),
    citation_grammar: tr("knowledge.ontology.directive.citations"),
    definitions: tr("knowledge.ontology.directive.definitions"),
    exclude: tr("knowledge.ontology.directive.excludes"),
  };
  for (const key of Object.keys(labels)) {
    const own = declared[key];
    const inherited = t.inherited_directives?.[key];
    if (own) out.push(tr("knowledge.ontology.directive.value", { label: labels[key], value: own }));
    else if (inherited) out.push(tr("knowledge.ontology.directive.inheritedValue", { label: labels[key], value: inherited }));
  }
  if (t.title_identity) out.push(tr("knowledge.ontology.directive.titleIdentity"));
  else if (t.inherited_title_identity) out.push(tr("knowledge.ontology.directive.titleIdentityInherited"));
  if (t.norm) out.push(tr("knowledge.ontology.directive.norm"));
  else if (t.inherited_norm) out.push(tr("knowledge.ontology.directive.normInherited"));
  if (t.renamed_from) out.push(tr("knowledge.ontology.directive.renamedFrom", { name: t.renamed_from }));
  return out;
}

// factsUnderOlderVocabulary counts the tenant-scope facts written under an
// ontology version older than the current one. Facts with no recorded version
// (0) are counted separately — "unknown" is not "older".
export function factsUnderOlderVocabulary(r: OntologyResponse): { older: number; unknown: number } {
  const current = r.ontology_version ?? 0;
  let older = 0;
  let unknown = 0;
  for (const v of r.fact_versions ?? []) {
    if (v.version === 0) unknown += v.count;
    else if (v.version < current) older += v.count;
  }
  return { older, unknown };
}

// relationSummary is the one-line description of a relation kind under its name in the
// panel: direction, the classes at either end, characteristics, qualifiers and flags.
export function relationSummary(r: OntologyRelation, tr: KnowledgeT = englishKnowledgeT): string {
  const parts: string[] = [];
  const anything = tr("knowledge.ontology.relation.anything");
  if (r.symmetric) parts.push(tr("knowledge.ontology.relation.eitherDirection"));
  else if (r.inverse) parts.push(tr("knowledge.ontology.relation.inverse", { name: r.inverse }));
  if ((r.domain ?? []).length || (r.range ?? []).length) {
    parts.push(`${(r.domain ?? []).join("|") || anything} → ${(r.range ?? []).join("|") || anything}`);
  }
  const traits = [
    r.asymmetric && tr("knowledge.ontology.relation.asymmetric"),
    r.irreflexive && tr("knowledge.ontology.relation.irreflexive"),
    r.functional && tr("knowledge.ontology.relation.functional"),
    r.transitive && tr("knowledge.ontology.relation.transitive"),
    r.transitive_within && tr("knowledge.ontology.relation.transitiveWithin", { name: r.transitive_within }),
    r.dated && tr("knowledge.ontology.relation.dated"),
  ].filter(Boolean) as string[];
  parts.push(...traits);
  if ((r.qualifiers ?? []).length) {
    const qs = (r.qualifiers ?? []).map((q) =>
      q.values?.length ? `${q.name}(${q.values.join("|")})` : q.name,
    );
    parts.push(tr("knowledge.ontology.relation.qualifiers", { list: qs.join(", ") }));
  }
  if (r.discriminator) parts.push(tr("knowledge.ontology.relation.distinctPer", { name: r.discriminator }));
  if (r.walk) parts.push(tr("knowledge.ontology.relation.walked"));
  if (r.auto_assert) parts.push(tr("knowledge.ontology.relation.autoAsserted"));
  if (r.renamed_from) parts.push(tr("knowledge.ontology.directive.renamedFrom", { name: r.renamed_from }));
  return parts.join(" · ");
}

// buildRelationTree nests relation kinds under their parent kind. A kind whose parent is
// not in the list (a standard kind's parent shown elsewhere, say) is a root rather than
// dropped — a kind missing from the panel is one the operator cannot see is in force.
export interface RelationNode extends OntologyRelation {
  children: RelationNode[];
}

export function buildRelationTree(relations: OntologyRelation[]): RelationNode[] {
  const byName = new Map<string, RelationNode>();
  relations.forEach((r) => byName.set(r.name, { ...r, children: [] }));
  const roots: RelationNode[] = [];
  byName.forEach((n) => {
    const parent = n.parent ? byName.get(n.parent) : undefined;
    if (parent && parent !== n) parent.children.push(n);
    else roots.push(n);
  });
  const sort = (ns: RelationNode[]) => {
    ns.sort((a, b) => a.name.localeCompare(b.name));
    ns.forEach((n) => sort(n.children));
  };
  sort(roots);
  return roots;
}

// conceptSummary is the one-line description of a concept in the panel: its tag (its
// identity across scopes), notation, rank, aliases, and — on a file plan — the policy it
// carries, labelled as not yet enforced so no operator relies on it.
export function conceptSummary(c: OntologyConcept, tr: KnowledgeT = englishKnowledgeT): string {
  const parts: string[] = [c.tag];
  if (c.notation) parts.push(c.notation);
  if (c.rank) parts.push(tr("knowledge.ontology.concept.rank", { rank: String(c.rank) }));
  if ((c.alt ?? []).length) parts.push(tr("knowledge.ontology.concept.also", { names: (c.alt ?? []).join(", ") }));
  const policy = conceptPolicy(c, tr);
  if (policy.length) parts.push(tr("knowledge.ontology.concept.notEnforced", { policy: policy.join(", ") }));
  return parts.join(" · ");
}

// conceptPolicy is the policy a concept carries, each as "retention 7y" / "access g".
export function conceptPolicy(c: OntologyConcept, tr: KnowledgeT = englishKnowledgeT): string[] {
  return [
    c.retention && tr("knowledge.ontology.concept.retention", { value: c.retention }),
    c.acl && tr("knowledge.ontology.concept.access", { value: c.acl }),
  ].filter(Boolean) as string[];
}

// instanceStateLabel says what a confirm does (or did) for one instance, in operator
// words rather than the wire state.
export function instanceStateLabel(s: OntologyInstanceState, tr: KnowledgeT = englishKnowledgeT): string {
  switch (s.state) {
    case "pending":
      return tr("knowledge.ontology.instance.pending");
    case "adopted":
      return tr("knowledge.ontology.instance.adopted");
    case "linked":
      return tr("knowledge.ontology.instance.linked");
    case "renamed":
      return tr("knowledge.ontology.instance.renamed");
    case "unchanged":
      return tr("knowledge.ontology.instance.unchanged");
    case "retired":
      return tr("knowledge.ontology.instance.retired");
    default:
      return s.note
        ? tr("knowledge.ontology.instance.notAdoptedNote", { note: s.note })
        : tr("knowledge.ontology.entry.notAdopted");
  }
}

// ─── The page's section tabs ─────────────────────────────────────────────────

export type OntologyTabId =
  | "suggestions"
  | "classes"
  | "document-classes"
  | "relations"
  | "schemes"
  | "instances"
  | "grammars"
  | "questions"
  | "health"
  | "releases";

export interface OntologyTab {
  id: OntologyTabId;
  label: string;
  /** What the tab holds, shown beside its label; absent when the page does not
   *  know it before the tab is opened (releases are read on opening). */
  count?: number;
  /** Something in it needs the operator: a disabled grammar, a stale concept tag… */
  warn: boolean;
}

// ontologyTabs lists the page's tabs for one ontology: Classes always (a section-less
// document is all classes), every other section only when the document declares it or
// the server reported it, and Health only when it has a finding. A tab for a section
// the document lacks would be an empty page that reads as data lost.
export function ontologyTabs(r: OntologyResponse, tr: KnowledgeT = englishKnowledgeT): OntologyTab[] {
  const tabs: OntologyTab[] = [];
  const termWarn = (ts: OntologyTerm[] | undefined) =>
    (ts ?? []).some((t) => (t.issues ?? []).length > 0 || !!t.name_issue);
  tabs.push({
    id: "classes",
    label: tr("knowledge.ontology.tab.classes"),
    count: (r.effective ?? []).length,
    warn: termWarn(r.terms),
  });
  if ((r.document_classes ?? []).length > 0) {
    tabs.push({
      id: "document-classes",
      label: tr("knowledge.ontology.tab.documentClasses"),
      count: (r.document_classes ?? []).length,
      warn: termWarn(r.document_classes),
    });
  }
  if (r.relations !== undefined) {
    tabs.push({
      id: "relations",
      label: tr("knowledge.ontology.tab.relations"),
      count: (r.relations ?? []).length,
      warn: (r.relations ?? []).some((x) => (x.issues ?? []).length > 0 || !!x.name_issue),
    });
  }
  if (r.schemes !== undefined) {
    tabs.push({
      id: "schemes",
      label: tr("knowledge.ontology.tab.schemes"),
      count: (r.schemes ?? []).length,
      warn:
        (r.scheme_mirror_stale ?? []).length > 0 ||
        (r.schemes ?? []).some(
          (s) => (s.issues ?? []).length > 0 || (s.concepts ?? []).some((c) => (c.issues ?? []).length > 0),
        ),
    });
  }
  if (r.instances !== undefined) {
    const list = r.instances?.instances ?? [];
    tabs.push({
      id: "instances",
      label: tr("knowledge.ontology.tab.instances"),
      count: list.length,
      warn: list.some((i) => i.state === "error"),
    });
  }
  if ((r.grammars ?? []).length > 0) {
    tabs.push({
      id: "grammars",
      label: tr("knowledge.ontology.tab.grammars"),
      count: (r.grammars ?? []).length,
      warn: (r.grammars ?? []).some((g) => !!g.issue),
    });
  }
  // RFC GQ P7.6: the competency questions are the operator's — a member's read carries
  // neither the questions nor the section's name, and gets no tab.
  if (r.questions !== undefined || (r.question_issues ?? []).length > 0) {
    tabs.push({
      id: "questions",
      label: tr("knowledge.ontology.tab.questions"),
      count: (r.questions ?? []).length,
      warn: (r.question_issues ?? []).length > 0 || (r.questions ?? []).some((q) => (q.issues ?? []).length > 0),
    });
  }
  const findings = ontologyHealthFindings(r);
  // An operator (whose read carries signals) always gets the tab: the maintain signals
  // are asked for there (RFC GQ P7.13), and an ontology with no finding still has them.
  if (findings > 0) tabs.push({ id: "health", label: tr("knowledge.ontology.tab.health"), count: findings, warn: true });
  else if (r.signals) tabs.push({ id: "health", label: tr("knowledge.ontology.tab.health"), warn: false });
  return tabs;
}

// ontologyHealthFindings counts what the Health tab reports: types in use that no class
// declares, facts written under an older or unknown vocabulary, and undated statements
// of a dated relation kind. Each kind counts once, however many rows it covers. With
// the tenant's signals read (RFC GQ P6.8) they replace the tenant-scope type list:
// undeclared types and kinds (named or private) are one finding, invalid ends another.
export function ontologyHealthFindings(r: OntologyResponse): number {
  const v = factsUnderOlderVocabulary(r);
  const s = r.signals;
  const undeclared = s
    ? (s.undeclared_types.length > 0 || s.undeclared_kinds.length > 0 || s.private.types > 0 || s.private.kinds > 0
        ? 1
        : 0) + (s.invalid_ends.length > 0 ? 1 : 0)
    : (r.undeclared_types ?? []).length > 0
      ? 1
      : 0;
  return (
    undeclared +
    (v.older > 0 || v.unknown > 0 ? 1 : 0) +
    ((r.undated_statements ?? 0) > 0 ? 1 : 0)
  );
}

// pickOntologyTab resolves the tab a URL asks for against the tabs this ontology has:
// an unknown or absent one (a link from before a section was removed) opens
// Suggestions when the list has it — pending decisions come first — else Classes.
export function pickOntologyTab(requested: string | null, tabs: OntologyTab[]): OntologyTabId {
  const asked = tabs.find((t) => t.id === requested)?.id;
  if (asked) return asked;
  return tabs.some((t) => t.id === "suggestions") ? "suggestions" : "classes";
}

// suggestionsTab is the page's first section when suggestions wait for a decision,
// and absent otherwise: an empty "suggestions 0" would read as a section to visit.
export function suggestionsTab(pending: number, tr: KnowledgeT = englishKnowledgeT): OntologyTab[] {
  return pending > 0 ? [{ id: "suggestions", label: tr("knowledge.ontology.tab.suggestions"), count: pending, warn: false }] : [];
}
