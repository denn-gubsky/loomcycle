import type { OntologyResponse, OntologySignals } from "../../api";
import { factsUnderOlderVocabulary } from "../../lib/ontologySections";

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
  const versions = factsUnderOlderVocabulary(state);
  return (
    <>
      {state.signals && <OntologySignalsView signals={state.signals} onRecount={onRecount} busy={busy} />}
      {/* A member's read carries no signals (they count every user's scope): the
          tenant-scope list is what it may see. */}
      {!state.signals && (state.undeclared_types ?? []).length > 0 && (
        <p className="settings-help">
          <strong>Types in use that no class declares</strong> (tenant scope):{" "}
          {(state.undeclared_types ?? []).map((t) => (
            <span key={t.type}>
              <code>{t.type}</code> <span className="settings-muted">×{t.count}</span>{" "}
            </span>
          ))}
          — declare them as classes, or map an old name with <code>@renamed_from</code>.
        </p>
      )}
      {(versions.older > 0 || versions.unknown > 0) && (
        <p className="settings-help">
          Facts in the tenant scope: {versions.older} written under an older vocabulary than the
          current one (version {state.ontology_version}), {versions.unknown} with no recorded
          version.
        </p>
      )}
      {(state.undated_statements ?? 0) > 0 && (
        <p className="settings-help">
          {state.undated_statements} statement(s) of a dated relation kind carry no date.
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
  const priv = s.private;
  return (
    <div className="settings-help" aria-label="ontology signals">
      <p>
        <strong>What the corpus uses and the ontology does not declare</strong>{" "}
        <span className="settings-muted">
          counted over the tenant scope and {s.scopes_counted} user and agent scope
          {s.scopes_counted === 1 ? "" : "s"} when the page was read.
        </span>{" "}
        <button type="button" className="ghost-btn" onClick={onRecount} disabled={busy}>
          Count again
        </button>
      </p>
      {!s.complete && (
        <p className="settings-muted">
          {s.scopes_skipped} scope{s.scopes_skipped === 1 ? "" : "s"} could not be counted; the
          counts are a floor.
        </p>
      )}
      {s.undeclared_types.length > 0 && (
        <table className="settings-table">
          <caption>Types no class declares</caption>
          <thead>
            <tr>
              <th>type</th>
              <th>on</th>
              <th>rows</th>
              <th>documents</th>
              <th>tenant scope</th>
              <th>other scopes</th>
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
          <caption>Relation kinds no relation declares</caption>
          <thead>
            <tr>
              <th>kind</th>
              <th>statements</th>
              <th>tenant scope</th>
              <th>other scopes</th>
              <th>ends</th>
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
                  {k.ends.map((e) => `${e.from || "untyped"} → ${e.to || "untyped"} ×${e.n}`).join(", ")}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {s.invalid_ends.length > 0 && (
        <table className="settings-table">
          <caption>Statements whose ends the kind does not admit</caption>
          <thead>
            <tr>
              <th>kind</th>
              <th>from → to</th>
              <th>statements</th>
              <th>the kind admits</th>
            </tr>
          </thead>
          <tbody>
            {s.invalid_ends.map((e) => (
              <tr key={`${e.kind}:${e.from}:${e.to}`}>
                <td>
                  <code>{e.kind}</code>
                </td>
                <td>
                  {e.from || "untyped"} → {e.to || "untyped"}
                </td>
                <td>{e.n}</td>
                <td>
                  {(e.domain.length > 0 ? e.domain.join(", ") : "any")} →{" "}
                  {e.range.length > 0 ? e.range.join(", ") : "any"}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {(priv.types > 0 || priv.kinds > 0 || priv.ends > 0) && (
        <p className="settings-muted">
          Not named here, because only users&rsquo; and agents&rsquo; own scopes use them:{" "}
          {priv.types} type{priv.types === 1 ? "" : "s"} on {priv.type_rows} row
          {priv.type_rows === 1 ? "" : "s"}, {priv.kinds} relation kind{priv.kinds === 1 ? "" : "s"} on{" "}
          {priv.kind_statements} statement{priv.kind_statements === 1 ? "" : "s"}, and {priv.ends} pair
          {priv.ends === 1 ? "" : "s"} of ends naming such a type.
        </p>
      )}
      {s.truncated.length > 0 && (
        <p className="settings-muted">Cut at their limit: {s.truncated.join(", ")}.</p>
      )}
      {s.undeclared_types.length + s.undeclared_kinds.length + s.invalid_ends.length === 0 &&
        priv.types + priv.kinds + priv.ends === 0 && <p>Nothing: every type and kind in use is declared.</p>}
    </div>
  );
}
