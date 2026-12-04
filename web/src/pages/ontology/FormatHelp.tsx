import { useKnowledgeT } from "../../i18n/knowledge";

// OntologyFormatHelp states the document's format rather than leaving it to be inferred
// from a template — guessing it was half of the report that the ontology was unusable.
export default function OntologyFormatHelp() {
  const t = useKnowledgeT();
  return (
    <details className="settings-help">
      <summary>{t("knowledge.ontology.format.summary")}</summary>
      <p>
        <strong>{t("knowledge.ontology.format.sectionsTitle")}</strong>{" "}
        {t.rich("knowledge.ontology.format.sections", {
          classes: <code>{"@section classes"}</code>,
          relations: <code>{"relations"}</code>,
          schemes: <code>{"schemes"}</code>,
          instances: <code>{"instances"}</code>,
          section: <code>{"@section"}</code>,
        })}
      </p>
      <p>
        <strong>{t("knowledge.ontology.format.classesTitle")}</strong>{" "}
        {t.rich("knowledge.ontology.format.classes", {
          field: <code>{"- `field`"}</code>,
          document: <code>{"Document"}</code>,
          titlePattern: <code>{"@title_pattern"}</code>,
          identifierPattern: <code>{"@identifier_pattern"}</code>,
          citationGrammar: <code>{"@citation_grammar"}</code>,
          anchorGrammar: <code>{"@anchor_grammar"}</code>,
        })}
      </p>
      <p>
        <strong>{t("knowledge.ontology.format.grammarsTitle")}</strong>{" "}
        {t.rich("knowledge.ontology.format.grammars", {
          heading: <code>{"grammar:<name>"}</code>,
          pattern: <code>{"pattern:"}</code>,
          resolve: <code>{"resolve:"}</code>,
          scope: <code>{"scope: <pattern> => <alt> | <alt>"}</code>,
          anchor: <code>{"anchor: …"}</code>,
        })}
      </p>
      <p>
        <strong>{t("knowledge.ontology.format.relationsTitle")}</strong>{" "}
        {t.rich("knowledge.ontology.format.relations", {
          amends: <em>{t("knowledge.ontology.format.amends")}</em>,
          changes: <em>{t("knowledge.ontology.format.changes")}</em>,
          schemesTitle: <strong>{t("knowledge.ontology.format.schemesTitle")}</strong>,
          instancesTitle: <strong>{t("knowledge.ontology.format.instancesTitle")}</strong>,
          a: <code>{"@a <class>"}</code>,
        })}
      </p>
      <p>
        {t.rich("knowledge.ontology.format.effect", {
          releases: <em>{t("knowledge.ontology.format.releases")}</em>,
        })}
      </p>
    </details>
  );
}
