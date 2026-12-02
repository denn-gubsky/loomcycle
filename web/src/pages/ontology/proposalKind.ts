import type { OntologyProposal } from "../../api";

// proposalKind names what a suggestion would become, so a relation kind is not judged
// as if it were an entity type.
export function proposalKind(p: OntologyProposal): string {
  if (p.change) {
    return `${p.change.op === "retire" ? "retirement" : "change"} of the ${p.change.kind} ${p.change.target_name}`;
  }
  if (p.scheme) {
    const n = p.scheme.concepts;
    return `scheme of ${n} concept${n === 1 ? "" : "s"}`;
  }
  switch (p.section) {
    case "relations":
      return "relation kind";
    case "schemes":
      return "concept";
    case "instances":
      return "instance";
    default:
      return "class";
  }
}
