import type { OntologyProposal, OntologySignals } from "../../api";
import { useKnowledgeT } from "../../i18n/knowledge";
import { proposedChangeText } from "../../lib/ontologyProposedChange";
import { proposalKind } from "./proposalKind";
import { EntryProposalDetail, ProposedSchemeDetail } from "./SuggestionParts";
import { DetailHeader, MetaGrid } from "../../components/console/parts";

// SuggestionDetail is one pending suggestion in the detail pane: accept and reject in
// the header, then the evidence, so the operator judges a case and not a name. A
// proposal with structured data shows it; its filed text stays one click away.
export default function SuggestionDetail({
  p,
  signals,
  decides,
  busy,
  onSelectSection,
  onAccept,
  onReject,
}: {
  p: OntologyProposal;
  signals?: OntologySignals;
  decides: boolean;
  busy: boolean;
  onSelectSection: () => void;
  onAccept: () => void;
  onReject: () => void;
}) {
  const t = useKnowledgeT();
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("knowledge.ontology.tab.suggestions"), onClick: onSelectSection }, { label: p.name }]}
        actions={
          decides ? (
            <>
              <button type="button" className="console-primary" disabled={busy} onClick={onAccept}>
                {t("knowledge.ontology.suggestion.accept")}
              </button>
              <button type="button" disabled={busy} onClick={onReject}>
                {t("knowledge.ontology.suggestion.reject")}
              </button>
            </>
          ) : undefined
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("knowledge.ontology.meta.wouldBecome"), proposalKind(p, t)],
            [t("knowledge.ontology.meta.under"), p.parent && <code>{p.parent}</code>],
            [t("knowledge.ontology.meta.fields"), p.fields && p.fields.length > 0 && p.fields.join(", ")],
            [
              t("knowledge.ontology.meta.status"),
              decides ? t("knowledge.ontology.suggestion.statusDecides") : t("knowledge.ontology.suggestion.statusMember"),
            ],
          ]}
        />
        {p.body && !p.entry && <pre className="ontology-evidence">{p.body.trim()}</pre>}
        {p.entry && <EntryProposalDetail p={p} entry={p.entry} signals={signals} decides={decides} />}
        {p.body && p.entry && (
          <details className="settings-help">
            <summary>{t("knowledge.ontology.suggestion.text")}</summary>
            <pre className="ontology-evidence">{p.body.trim()}</pre>
          </details>
        )}
        {p.scheme && <ProposedSchemeDetail scheme={p.scheme} />}
        {p.change && <pre className="ontology-evidence">{proposedChangeText(p.change, t)}</pre>}
      </div>
    </div>
  );
}
