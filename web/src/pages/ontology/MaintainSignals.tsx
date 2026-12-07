import { type ReactNode, useState } from "react";
import { Link } from "react-router-dom";
import ErrorNotice from "../../components/ErrorNotice";
import { type OntologyResponse, type OntologySignals, getOntologyMaintainSignals } from "../../api";
import { useKnowledgeT } from "../../i18n/knowledge";
import { evidenceHref } from "../../lib/ontologyEntryProposal";

// entryNames maps an entry's chunk id to its name, from what the page already read:
// a signal names entries by chunk id only.
export function entryNames(state: OntologyResponse): Map<string, string> {
  const m = new Map<string, string>();
  for (const [name, id] of Object.entries(state.class_chunks ?? {})) m.set(id, name);
  for (const [name, id] of Object.entries(state.instance_chunks ?? {})) m.set(id, name);
  for (const r of state.relations ?? []) if (r.chunk_id) m.set(r.chunk_id, r.name);
  return m;
}

// MaintainSignals is the four signals kb/ontologist files change and instance proposals
// from (RFC GQ P7.13): recurring subjects, undeclared fields, near duplicates, unused
// entries. They walk the ontology's plans, so they are read on request
// (GET /v1/_ontology?signals=all), never with the page. Ids, names and counts only.
export default function MaintainSignals({ state }: { state: OntologyResponse }) {
  const t = useKnowledgeT();
  const [signals, setSignals] = useState<OntologySignals | null>(null);
  const [missing, setMissing] = useState(false);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const load = async () => {
    setLoading(true);
    setErr(null);
    try {
      const resp = await getOntologyMaintainSignals();
      setSignals(resp.signals ?? null);
      setMissing(!resp.signals);
    } catch (e) {
      setErr(e);
    } finally {
      setLoading(false);
    }
  };
  const names = entryNames(state);
  const nameOf = (id: string) => names.get(id);
  return (
    <div className="settings-help ontology-maintain" aria-label={t("knowledge.ontology.maintain.aria")}>
      <p>
        <strong>{t("knowledge.ontology.maintain.title")}</strong>{" "}
        <button type="button" className="ghost-btn" onClick={() => void load()} disabled={loading}>
          {loading
            ? t("knowledge.ontology.maintain.loading")
            : signals
              ? t("knowledge.ontology.maintain.loadAgain")
              : t("knowledge.ontology.maintain.load")}
        </button>
      </p>
      <p className="settings-muted">{t("knowledge.ontology.maintain.help")}</p>
      {err != null && <ErrorNotice error={err} />}
      {missing && <p className="settings-muted">{t("knowledge.ontology.maintain.none")}</p>}
      {signals && (
        <>
          <RecurringSubjectsCard s={signals} />
          <UndeclaredFieldsCard s={signals} />
          <NearDuplicatesCard s={signals} nameOf={nameOf} />
          <UnusedEntriesCard s={signals} nameOf={nameOf} />
        </>
      )}
    </div>
  );
}

// EntryRef is an entry by its name when the page knows it, with its chunk id.
function EntryRef({ id, name }: { id: string; name?: string }) {
  return name ? (
    <>
      <code>{name}</code> <span className="settings-muted">{id}</span>
    </>
  ) : (
    <code>{id}</code>
  );
}

function Card({ label, help, children }: { label: string; help: string; children: ReactNode }) {
  return (
    <section className="ontology-signal-card" aria-label={label}>
      <h4>{label}</h4>
      <p className="settings-muted">{help}</p>
      {children}
    </section>
  );
}

function RecurringSubjectsCard({ s }: { s: OntologySignals }) {
  const t = useKnowledgeT();
  const r = s.recurring_subjects;
  if (!r) return null;
  return (
    <Card label={t("knowledge.ontology.maintain.recurring.title")} help={t("knowledge.ontology.maintain.recurring.help")}>
      {r.subjects.length === 0 ? (
        <p>{t("knowledge.ontology.maintain.empty")}</p>
      ) : (
        <table className="settings-table">
          <thead>
            <tr>
              <th>{t("knowledge.ontology.maintain.col.subject")}</th>
              <th>{t("knowledge.ontology.maintain.col.class")}</th>
              <th>{t("knowledge.ontology.signals.col.documents")}</th>
              <th>{t("knowledge.ontology.signals.col.statements")}</th>
            </tr>
          </thead>
          <tbody>
            {r.subjects.map((x) => (
              <tr key={x.document_id}>
                <td>
                  <Link to={evidenceHref(x.document_id, x.root_chunk_id)}>{x.document_id}</Link>
                </td>
                <td>
                  <code>{x.class}</code>
                </td>
                <td>{x.documents}</td>
                <td>{x.statements}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {r.truncated && <p className="settings-muted">{t("knowledge.ontology.maintain.truncated")}</p>}
    </Card>
  );
}

function UndeclaredFieldsCard({ s }: { s: OntologySignals }) {
  const t = useKnowledgeT();
  const f = s.undeclared_fields;
  if (!f) return null;
  const listed = f.classes.filter((c) => c.fields.length > 0);
  return (
    <Card label={t("knowledge.ontology.maintain.fields.title")} help={t("knowledge.ontology.maintain.fields.help")}>
      <p className="settings-muted">{t("knowledge.ontology.maintain.fields.scanned", { count: f.classes_scanned })}</p>
      {listed.length === 0 && <p>{t("knowledge.ontology.maintain.empty")}</p>}
      {listed.map((c) => (
        <table key={c.chunk_id} className="settings-table">
          <caption>
            {t.rich("knowledge.ontology.maintain.fields.class", {
              class: <code>{c.class}</code>,
              sampled: c.sampled,
              rows: c.rows,
            })}
          </caption>
          <thead>
            <tr>
              <th>{t("knowledge.ontology.maintain.col.field")}</th>
              <th>{t("knowledge.ontology.maintain.col.inferred")}</th>
              <th>{t("knowledge.ontology.maintain.col.chunks")}</th>
              <th>{t("knowledge.ontology.signals.col.documents")}</th>
            </tr>
          </thead>
          <tbody>
            {c.fields.map((x) => (
              <tr key={x.name}>
                <td>
                  <code>{x.name}</code>
                </td>
                <td>{x.type}</td>
                <td>{x.chunks}</td>
                <td>{x.documents}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ))}
      {!f.complete && <p className="settings-muted">{t("knowledge.ontology.maintain.fields.incomplete")}</p>}
      {f.truncated && <p className="settings-muted">{t("knowledge.ontology.maintain.truncated")}</p>}
    </Card>
  );
}

function NearDuplicatesCard({ s, nameOf }: { s: OntologySignals; nameOf: (id: string) => string | undefined }) {
  const t = useKnowledgeT();
  const d = s.near_duplicates;
  if (!d) return null;
  const side = (c: { class: string; rows: number; dependents: number }) =>
    t.rich("knowledge.ontology.maintain.dup.side", { class: <code>{c.class}</code>, rows: c.rows, dependents: c.dependents });
  const pairs = (label: string, list: { a: string; b: string; match: string }[]) =>
    list.length > 0 && (
      <>
        <p>{label}</p>
        <ul>
          {list.map((p) => (
            <li key={`${p.a}:${p.b}`}>
              <EntryRef id={p.a} name={nameOf(p.a)} /> ↔ <EntryRef id={p.b} name={nameOf(p.b)} />{" "}
              <span className="settings-muted">({p.match})</span>
            </li>
          ))}
        </ul>
      </>
    );
  return (
    <Card label={t("knowledge.ontology.maintain.dup.title")} help={t("knowledge.ontology.maintain.dup.help")}>
      {d.classes.length + d.relations.length + d.instances.length === 0 && <p>{t("knowledge.ontology.maintain.empty")}</p>}
      {d.classes.length > 0 && (
        <table className="settings-table">
          <thead>
            <tr>
              <th>{t("knowledge.ontology.maintain.col.retire")}</th>
              <th>{t("knowledge.ontology.maintain.col.mergeInto")}</th>
              <th>{t("knowledge.ontology.maintain.col.match")}</th>
              <th>{t("knowledge.ontology.maintain.col.overlap")}</th>
              <th>{t("knowledge.ontology.maintain.col.collisions")}</th>
            </tr>
          </thead>
          <tbody>
            {d.classes.map((c) => (
              <tr key={`${c.retire.chunk_id}:${c.merge_into.chunk_id}`}>
                <td>{side(c.retire)}</td>
                <td>{side(c.merge_into)}</td>
                <td>{c.match}</td>
                <td>{c.field_overlap.toFixed(2)}</td>
                <td>{c.identity_collisions}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {pairs(t("knowledge.ontology.maintain.dup.relations"), d.relations)}
      {pairs(t("knowledge.ontology.maintain.dup.instances"), d.instances)}
      {!d.complete && <p className="settings-muted">{t("knowledge.ontology.maintain.dup.incomplete")}</p>}
      {d.truncated && <p className="settings-muted">{t("knowledge.ontology.maintain.truncated")}</p>}
    </Card>
  );
}

function UnusedEntriesCard({ s, nameOf }: { s: OntologySignals; nameOf: (id: string) => string | undefined }) {
  const t = useKnowledgeT();
  const u = s.unused_entries;
  if (!u) return null;
  return (
    <Card label={t("knowledge.ontology.maintain.unused.title")} help={t("knowledge.ontology.maintain.unused.help")}>
      <p className="settings-muted">{t("knowledge.ontology.maintain.unused.checked", { count: u.checked })}</p>
      {/* An incomplete count lists no entry by design: it cannot say nothing uses one. */}
      {!u.complete ? (
        <p className="ontology-warn">{t("knowledge.ontology.maintain.unused.incomplete")}</p>
      ) : u.entries.length === 0 ? (
        <p>{t("knowledge.ontology.maintain.empty")}</p>
      ) : (
        <table className="settings-table">
          <thead>
            <tr>
              <th>{t("knowledge.ontology.maintain.col.entry")}</th>
              <th>{t("knowledge.ontology.signals.col.kind")}</th>
              <th>{t("knowledge.ontology.maintain.col.age")}</th>
            </tr>
          </thead>
          <tbody>
            {u.entries.map((e) => (
              <tr key={e.chunk_id}>
                <td>
                  <EntryRef id={e.chunk_id} name={nameOf(e.chunk_id)} />
                </td>
                <td>{e.kind}</td>
                <td>{e.age_days}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {u.truncated && <p className="settings-muted">{t("knowledge.ontology.maintain.truncated")}</p>}
    </Card>
  );
}
