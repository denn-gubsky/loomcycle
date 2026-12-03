import type { OntologyProposal, OntologySignals } from "../../api";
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
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: "suggestions", onClick: onSelectSection }, { label: p.name }]}
        actions={
          decides ? (
            <>
              <button type="button" className="console-primary" disabled={busy} onClick={onAccept}>
                accept
              </button>
              <button type="button" disabled={busy} onClick={onReject}>
                reject
              </button>
            </>
          ) : undefined
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["would become", proposalKind(p)],
            ["under", p.parent && <code>{p.parent}</code>],
            ["fields", p.fields && p.fields.length > 0 && p.fields.join(", ")],
            [
              "status",
              decides
                ? "not in force until you accept — accepting keeps it exactly where it sits in the document"
                : "not in force until a tenant operator accepts it",
            ],
          ]}
        />
        {p.body && !p.entry && <pre className="ontology-evidence">{p.body.trim()}</pre>}
        {p.entry && <EntryProposalDetail p={p} entry={p.entry} signals={signals} decides={decides} />}
        {p.body && p.entry && (
          <details className="settings-help">
            <summary>The proposal&rsquo;s text</summary>
            <pre className="ontology-evidence">{p.body.trim()}</pre>
          </details>
        )}
        {p.scheme && <ProposedSchemeDetail scheme={p.scheme} />}
        {p.change && <pre className="ontology-evidence">{proposedChangeText(p.change)}</pre>}
      </div>
    </div>
  );
}
