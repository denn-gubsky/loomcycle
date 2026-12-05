import type { OntologyProposal } from "../../api";
import type { KnowledgeT } from "../../i18n/knowledge";
import { englishKnowledgeT } from "../../lib/ontologyText";

// proposalKind names what a suggestion would become, so a relation kind is not judged
// as if it were an entity type.
export function proposalKind(p: OntologyProposal, tr: KnowledgeT = englishKnowledgeT): string {
  if (p.change) {
    const vars = { kind: p.change.kind, name: p.change.target_name };
    return p.change.op === "retire"
      ? tr("knowledge.ontology.kind.retirementOf", vars)
      : tr("knowledge.ontology.kind.changeOf", vars);
  }
  if (p.scheme) {
    return tr("knowledge.ontology.kind.scheme", { count: p.scheme.concepts });
  }
  switch (p.section) {
    case "relations":
      return tr("knowledge.ontology.kind.relationKind");
    case "schemes":
      return tr("knowledge.ontology.kind.concept");
    case "instances":
      return tr("knowledge.ontology.kind.instance");
    default:
      return tr("knowledge.ontology.kind.class");
  }
}
