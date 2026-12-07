import type { OntologyResponse, OntologySignals } from "../../api";
import { useKnowledgeT } from "../../i18n/knowledge";
import { factsUnderOlderVocabulary } from "../../lib/ontologySections";
import MaintainSignals from "./MaintainSignals";

// OntologyHealthTab: what in the tenant's data disagrees with the ontology. Nothing
// here is an error in the document; each is a gap between the vocabulary and the facts
// already written under it.
export default function OntologyHealthTab({
  state,
  onRecount,
  busy,
}: {
  state: OntologyResponse;
  onRecount: () => void;
  busy: boolean;
}) {
  const t = useKnowledgeT();
  const versions = factsUnderOlderVocabulary(state);
  return (
    <>
      {state.signals && <OntologySignalsView signals={state.signals} onRecount={onRecount} busy={busy} />}
      {/* Only a reader the default signals were given to may ask for the maintain ones:
          the route refuses them to a member the same way. */}
      {state.signals && <MaintainSignals state={state} />}
      {/* A member's read carries no signals (they count every user's scope): the
          tenant-scope list is what it may see. */}
      {!state.signals && (state.undeclared_types ?? []).length > 0 && (
        <p className="settings-help">
          {t.rich("knowledge.ontology.health.undeclared", {
            title: <strong>{t("knowledge.ontology.health.undeclaredTitle")}</strong>,
            types: (state.undeclared_types ?? []).map((u) => (
              <span key={u.type}>
                <code>{u.type}</code> <span className="settings-muted">×{u.count}</span>{" "}
              </span>
            )),
            renamedFrom: <code>{"@renamed_from"}</code>,
          })}
        </p>
      )}
      {(versions.older > 0 || versions.unknown > 0) && (
        <p className="settings-help">
          {t("knowledge.ontology.health.versions", {
            older: versions.older,
            version: String(state.ontology_version ?? ""),
            unknown: versions.unknown,
          })}
        </p>
      )}
      {(state.undated_statements ?? 0) > 0 && (
        <p className="settings-help">
          {t("knowledge.ontology.health.undated", { count: state.undated_statements ?? 0 })}
        </p>
      )}
    </>
  );
}

// ─── Signals and kb/ontologist's proposals (RFC GQ P6.8) ─────────────────────

const proposalState = (p: string) => (p ? <span className="settings-muted"> ({p})</span> : null);

// OntologySignalsView is what the tenant's corpus uses and the ontology does not
// declare, across the tenant scope and every user and agent scope. Names only those
// scopes use are counted, not named: they are their owners'.
function OntologySignalsView({
  signals: s,
  onRecount,
  busy,
}: {
  signals: OntologySignals;
  onRecount: () => void;
  busy: boolean;
}) {
  const t = useKnowledgeT();
  const priv = s.private;
  const untyped = t("knowledge.ontology.signals.untyped");
  const any = t("knowledge.ontology.signals.any");
  return (
    <div className="settings-help" aria-label={t("knowledge.ontology.signals.aria")}>
      <p>
        <strong>{t("knowledge.ontology.signals.title")}</strong>{" "}
        <span className="settings-muted">{t("knowledge.ontology.signals.counted", { count: s.scopes_counted })}</span>{" "}
        <button type="button" className="ghost-btn" onClick={onRecount} disabled={busy}>
          {t("knowledge.ontology.signals.countAgain")}
        </button>
      </p>
      {!s.complete && (
        <p className="settings-muted">
          {t("knowledge.ontology.signals.skipped", { count: s.scopes_skipped })}
        </p>
      )}
      {s.undeclared_types.length > 0 && (
        <table className="settings-table">
          <caption>{t("knowledge.ontology.signals.typesCaption")}</caption>
          <thead>
            <tr>
              <th>{t("knowledge.ontology.signals.col.type")}</th>
              <th>{t("knowledge.ontology.signals.col.on")}</th>
              <th>{t("knowledge.ontology.signals.col.rows")}</th>
              <th>{t("knowledge.ontology.signals.col.documents")}</th>
              <th>{t("knowledge.ontology.signals.col.tenantScope")}</th>
              <th>{t("knowledge.ontology.signals.col.otherScopes")}</th>
            </tr>
          </thead>
          <tbody>
            {s.undeclared_types.map((t) => (
              <tr key={`${t.population}:${t.type}`}>
                <td>
                  <code>{t.type}</code>
                  {proposalState(t.proposal)}
                </td>
                <td>{t.population}</td>
                <td>{t.n}</td>
                <td>{t.documents}</td>
                <td>{t.tenant_scope}</td>
                <td>{t.other_scopes}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {s.undeclared_kinds.length > 0 && (
        <table className="settings-table">
          <caption>{t("knowledge.ontology.signals.kindsCaption")}</caption>
          <thead>
            <tr>
              <th>{t("knowledge.ontology.signals.col.kind")}</th>
              <th>{t("knowledge.ontology.signals.col.statements")}</th>
              <th>{t("knowledge.ontology.signals.col.tenantScope")}</th>
              <th>{t("knowledge.ontology.signals.col.otherScopes")}</th>
              <th>{t("knowledge.ontology.signals.col.ends")}</th>
            </tr>
          </thead>
          <tbody>
            {s.undeclared_kinds.map((k) => (
              <tr key={k.kind}>
                <td>
                  <code>{k.kind}</code>
                  {proposalState(k.proposal)}
                </td>
                <td>{k.n}</td>
                <td>{k.tenant_scope}</td>
                <td>{k.other_scopes}</td>
                <td>
                  {k.ends
                    .map((e) => t("knowledge.ontology.signals.end", { from: e.from || untyped, to: e.to || untyped, n: e.n }))
                    .join(", ")}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {s.invalid_ends.length > 0 && (
        <table className="settings-table">
          <caption>{t("knowledge.ontology.signals.endsCaption")}</caption>
          <thead>
            <tr>
              <th>{t("knowledge.ontology.signals.col.kind")}</th>
              <th>{t("knowledge.ontology.signals.col.fromTo")}</th>
              <th>{t("knowledge.ontology.signals.col.statements")}</th>
              <th>{t("knowledge.ontology.signals.col.admits")}</th>
            </tr>
          </thead>
          <tbody>
            {s.invalid_ends.map((e) => (
              <tr key={`${e.kind}:${e.from}:${e.to}`}>
                <td>
                  <code>{e.kind}</code>
                </td>
                <td>
                  {e.from || untyped} → {e.to || untyped}
                </td>
                <td>{e.n}</td>
                <td>
                  {e.domain.length > 0 ? e.domain.join(", ") : any} → {e.range.length > 0 ? e.range.join(", ") : any}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {(priv.types > 0 || priv.kinds > 0 || priv.ends > 0) && (
        <p className="settings-muted">
          {t("knowledge.ontology.signals.private", {
            types: t("knowledge.ontology.signals.privateTypes", { count: priv.types }),
            typeRows: t("knowledge.ontology.signals.privateRows", { count: priv.type_rows }),
            kinds: t("knowledge.ontology.signals.privateKinds", { count: priv.kinds }),
            kindStatements: t("knowledge.ontology.signals.privateStatements", { count: priv.kind_statements }),
            ends: t("knowledge.ontology.signals.privateEnds", { count: priv.ends }),
          })}
        </p>
      )}
      {s.truncated.length > 0 && (
        <p className="settings-muted">{t("knowledge.ontology.signals.truncated", { list: s.truncated.join(", ") })}</p>
      )}
      {s.undeclared_types.length + s.undeclared_kinds.length + s.invalid_ends.length === 0 &&
        priv.types + priv.kinds + priv.ends === 0 && <p>{t("knowledge.ontology.signals.nothing")}</p>}
    </div>
  );
}
