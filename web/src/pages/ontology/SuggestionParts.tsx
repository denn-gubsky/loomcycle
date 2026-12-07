import { useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import ErrorNotice from "../../components/ErrorNotice";
import { useKnowledgeT } from "../../i18n/knowledge";
import {
  type OntologyProposal,
  type OntologySignals,
  type ProposedChange,
  type ProposedEntry,
  type ProposedSchemeView,
  documentGetChunk,
  planOntologyChanges,
} from "../../api";
import {
  entryDirectiveLines,
  entryEvidence,
  entryPlanText,
  entrySignalLabel,
  evidenceHref,
  filedByHref,
  proposalCounts,
  proposalCountsText,
  replanText,
} from "../../lib/ontologyEntryProposal";
import { proposedOutlineText } from "../../lib/ontologyProposedScheme";
import { proposedChangeText } from "../../lib/ontologyProposedChange";

// EvidenceLink opens a quote's chunk. The proposal records the chunk only, so its
// document is read when the operator follows the link, not for every quote on load.
export function EvidenceLink({ chunkId }: { chunkId: string }) {
  const t = useKnowledgeT();
  const navigate = useNavigate();
  const [failed, setFailed] = useState(false);
  const open = async () => {
    try {
      const c = await documentGetChunk(chunkId, "tenant");
      navigate(evidenceHref(c.document_id, chunkId));
    } catch {
      setFailed(true);
    }
  };
  return failed ? (
    <span className="settings-muted">{t("knowledge.ontology.suggestion.chunkUnavailable", { id: chunkId })}</span>
  ) : (
    <button type="button" className="ghost-btn" onClick={() => void open()}>
      {t("knowledge.ontology.suggestion.openChunk")}
    </button>
  );
}

// EntryProposalDetail is a class or relation add proposal filed with structured data:
// the signal it answers and its counts now, the meaning and directives accepting would
// write, the quotes it rests on, the plan as filed (and again, live, on request), and
// the run that filed it. Accepting and rejecting are the detail header's buttons.
export function EntryProposalDetail({
  p,
  entry,
  signals,
  decides,
}: {
  p: OntologyProposal;
  entry: ProposedEntry;
  signals?: OntologySignals;
  decides: boolean;
}) {
  const t = useKnowledgeT();
  const counts = proposalCounts(p, signals);
  const directives = entryDirectiveLines(entry);
  const evidence = entryEvidence(entry);
  const [replan, setReplan] = useState<string | null>(null);
  const [replanErr, setReplanErr] = useState<unknown>(null);
  const [planning, setPlanning] = useState(false);
  const planAgain = async () => {
    setPlanning(true);
    setReplanErr(null);
    try {
      setReplan(replanText(await planOntologyChanges([{ op: "proposal", id: p.chunk_id }]), t));
    } catch (e) {
      setReplanErr(e);
    } finally {
      setPlanning(false);
    }
  };
  return (
    <div className="ontology-entry-proposal" aria-label={t("knowledge.ontology.suggestion.aria", { name: p.name })}>
      {entry.signal && (
        <div className="settings-muted">
          {t("knowledge.ontology.suggestion.signal", { signal: entrySignalLabel(entry.signal, t) })}
        </div>
      )}
      {counts && <div className="settings-muted">{proposalCountsText(counts, t)}</div>}
      {entry.meaning && <p className="ontology-entry-meaning">{entry.meaning}</p>}
      {directives.length > 0 && (
        <ul className="ontology-entry-directives">
          {directives.map((d) => (
            <li key={d}>
              <code>{d}</code>
            </li>
          ))}
        </ul>
      )}
      {evidence.length > 0 && (
        <ul className="ontology-entry-evidence">
          {evidence.map((ev, i) => (
            <li key={`${ev.chunk_id}-${i}`}>
              <q>{ev.quote}</q> <EvidenceLink chunkId={ev.chunk_id} />
            </li>
          ))}
        </ul>
      )}
      <div className="settings-muted">
        {entry.plan ? entryPlanText(entry.plan, t) : t("knowledge.ontology.suggestion.noPlan")}
        {decides && (
          <>
            {" "}
            <button type="button" className="ghost-btn" onClick={() => void planAgain()} disabled={planning}>
              {planning ? t("knowledge.ontology.suggestion.planning") : t("knowledge.ontology.suggestion.planAgain")}
            </button>
          </>
        )}
      </div>
      {replan && <div className="settings-help">{t("knowledge.ontology.suggestion.now", { plan: replan })}</div>}
      {replanErr != null && <ErrorNotice error={replanErr} />}
      <div className="settings-muted">
        {entry.filed_by ? (
          t.rich("knowledge.ontology.suggestion.filedBy", {
            agent: entry.filed_by.agent ? <code>{entry.filed_by.agent}</code> : t("knowledge.ontology.suggestion.aRun"),
            run: (
              <Link to={filedByHref(entry.filed_by.run_id)}>
                {t("knowledge.ontology.suggestion.run", { id: entry.filed_by.run_id })}
              </Link>
            ),
          })
        ) : (
          t("knowledge.ontology.suggestion.filedOutside")
        )}
      </div>
    </div>
  );
}

// ChangeProposalDetail is a change or retire proposal (RFC GQ P4.1): what it would do,
// including the fields a class edit adds and the class a retire merges into, and, when
// kb/ontologist filed it from a maintain signal (RFC GQ P7.9), that signal, the quotes
// it rests on and the run that filed it.
export function ChangeProposalDetail({ p, change }: { p: OntologyProposal; change: ProposedChange }) {
  const t = useKnowledgeT();
  const evidence = (change.evidence ?? []).slice(0, 5);
  return (
    <div className="ontology-entry-proposal" aria-label={t("knowledge.ontology.suggestion.changeAria", { name: p.name })}>
      {change.signal && (
        <div className="settings-muted">
          {t("knowledge.ontology.suggestion.signal", { signal: entrySignalLabel(change.signal, t) })}
        </div>
      )}
      <pre className="ontology-evidence">{proposedChangeText(change, t)}</pre>
      {evidence.length > 0 && (
        <ul className="ontology-entry-evidence">
          {evidence.map((ev, i) => (
            <li key={`${ev.chunk_id}-${i}`}>
              <q>{ev.quote}</q> <EvidenceLink chunkId={ev.chunk_id} />
            </li>
          ))}
        </ul>
      )}
      {change.filed_by && (
        <div className="settings-muted">
          {t.rich("knowledge.ontology.suggestion.filedBy", {
            agent: change.filed_by.agent ? <code>{change.filed_by.agent}</code> : t("knowledge.ontology.suggestion.aRun"),
            run: (
              <Link to={filedByHref(change.filed_by.run_id)}>
                {t("knowledge.ontology.suggestion.run", { id: change.filed_by.run_id })}
              </Link>
            ),
          })}
        </div>
      )}
    </div>
  );
}

// ProposedSchemeDetail shows what accepting a whole-scheme proposal puts in force: the
// header as directives and the concept tree, folded so a long scheme does not push the
// other suggestions off the page.
export function ProposedSchemeDetail({ scheme }: { scheme: ProposedSchemeView }) {
  const t = useKnowledgeT();
  const h = scheme.header;
  const header = [
    h.domain && `@domain ${h.domain}`,
    h.projects && h.projects.length > 0 && `@projects ${h.projects.join(", ")}`,
    h.origin && `@origin ${h.origin}`,
    h.source && `@source ${h.source}`,
    h.version && `@version ${h.version}`,
  ].filter(Boolean) as string[];
  return (
    <details className="settings-help">
      <summary>
        {t("knowledge.ontology.suggestion.schemeSummary", {
          header: header.length > 0 ? header.join(" · ") : t("knowledge.ontology.suggestion.noHeader"),
          count: scheme.concepts,
        })}
      </summary>
      <pre className="ontology-evidence">{proposedOutlineText(scheme.outline ?? [])}</pre>
    </details>
  );
}
