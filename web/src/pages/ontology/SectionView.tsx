import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { ontologyHasQuestions, type OntologyProposal, type OntologyResponse } from "../../api";
import { useKnowledgeT } from "../../i18n/knowledge";
import { kbOntologistReportHref } from "../../lib/ontologyEntryProposal";
import { ontologistRunHref } from "../../lib/ontologyEditHref";
import { buildRelationTree, type OntologyTabId, type RelationNode } from "../../lib/ontologySections";
import OntologyFormatHelp from "./FormatHelp";
import OntologyHealthTab from "./Health";
import OntologyQuestionsTab from "./Questions";
import OntologyReleasesTab from "./Releases";
import { proposalKind } from "./proposalKind";
import { DetailHeader } from "../../components/console/parts";

// SectionView is the detail pane with a section selected and no entry: the text that
// explains the section, and the actions that belong to the section rather than to one
// entry (adopting a standard type, the curation runs). Health and releases have no
// entries, so their whole content is here.
export default function SectionView({
  section,
  label,
  state,
  decides,
  busy,
  pickedUser,
  onAdopt,
  onRecount,
  onRolledBack,
}: {
  section: OntologyTabId;
  label: string;
  state: OntologyResponse;
  decides: boolean;
  busy: boolean;
  pickedUser: string;
  // Absent for a caller who may not adopt (a member): the server refuses it.
  onAdopt?: (name: string, section?: "relations") => void;
  onRecount: () => void;
  onRolledBack: () => void;
}) {
  const t = useKnowledgeT();
  let body: ReactNode = null;
  switch (section) {
    case "suggestions":
      body = <SuggestionsIntro state={state} decides={decides} pickedUser={pickedUser} />;
      break;
    case "classes":
      body = <ClassesIntro state={state} decides={decides} busy={busy} onAdopt={onAdopt} />;
      break;
    case "document-classes":
      body = (
        <p className="settings-help">{t("knowledge.ontology.section.documentClasses")}</p>
      );
      break;
    case "relations":
      body = <RelationsIntro state={state} decides={decides} busy={busy} onAdopt={onAdopt} />;
      break;
    case "schemes":
      body = (
        <>
          <p className="settings-help">{t("knowledge.ontology.section.schemes")}</p>
          {(state.scheme_mirror_stale ?? []).length > 0 && (
            <p className="ontology-warn">
              {t("knowledge.ontology.section.mirrorStale", { count: (state.scheme_mirror_stale ?? []).length })}
            </p>
          )}
          {decides && <RetireHelp />}
        </>
      );
      break;
    case "instances":
      body = <InstancesIntro state={state} decides={decides} />;
      break;
    case "grammars":
      body = (
        <p className="settings-help">
          {t.rich("knowledge.ontology.section.grammars", {
            citation: <code>{"@citation_grammar"}</code>,
            anchor: <code>{"@anchor_grammar"}</code>,
          })}
        </p>
      );
      break;
    case "questions":
      body = <OntologyQuestionsTab state={state} />;
      break;
    case "health":
      body = <OntologyHealthTab state={state} onRecount={onRecount} busy={busy} />;
      break;
    case "releases":
      body = (
        <OntologyReleasesTab
          currentVersion={state.content_version}
          canRollBack={decides}
          runQuestions={ontologyHasQuestions(state)}
          onRolledBack={onRolledBack}
        />
      );
      break;
  }
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label }]} />
      <div className="console-detail-body">
        {body}
        <Footer state={state} decides={decides} />
      </div>
    </div>
  );
}

function RetireHelp() {
  const t = useKnowledgeT();
  return (
    <p className="settings-help">
      <strong>{t("knowledge.ontology.section.retireTitle")}</strong> {t("knowledge.ontology.section.retireHelp")}
    </p>
  );
}

// CurationLinks are where suggestions COME FROM. Links, not buttons — each stages a run
// in the terminal so the agent and prompt are visible before tokens are spent.
export function CurationLinks({ pickedUser, decides }: { pickedUser: string; decides: boolean }) {
  const t = useKnowledgeT();
  return (
    <>
      <p className="settings-help">
        <Link className="settings-action-link" to={ontologistRunHref(pickedUser)}>
          {t("knowledge.ontology.curation.review")}
        </Link>{" "}
        <span className="settings-muted">
          {t.rich("knowledge.ontology.section.reviewHelp", {
            user: pickedUser ? <code>{pickedUser}</code> : t("knowledge.ontology.section.aUser"),
            who: decides ? t("knowledge.ontology.section.you") : t("knowledge.ontology.section.anOperator"),
          })}
        </span>
      </p>
      <p className="settings-help">
        <Link className="settings-action-link" to={kbOntologistReportHref()}>
          {t("knowledge.ontology.curation.report")}
        </Link>{" "}
        <span className="settings-muted">
          {t.rich("knowledge.ontology.section.reportHelp", { agent: <code>{"kb/ontologist"}</code> })}
        </span>
      </p>
    </>
  );
}

function SuggestionsIntro({
  state,
  decides,
  pickedUser,
}: {
  state: OntologyResponse;
  decides: boolean;
  pickedUser: string;
}) {
  const t = useKnowledgeT();
  const pending = (state.proposals ?? []).filter((p) => p.status === "proposed").length;
  return (
    <>
      <p className="settings-help">
        <strong>{t("knowledge.ontology.section.suggestionCount", { count: pending })}</strong>{" "}
        {decides ? t("knowledge.ontology.section.suggestionsDecides") : t("knowledge.ontology.section.suggestionsMember")}
      </p>
      <CurationLinks pickedUser={pickedUser} decides={decides} />
    </>
  );
}

function AdoptRow({
  names,
  busy,
  onAdopt,
  title,
}: {
  names: string[];
  busy: boolean;
  onAdopt: (name: string) => void;
  title: (name: string) => string;
}) {
  const t = useKnowledgeT();
  return (
    <span className="ontology-adopt-row">
      {names.map((name) => (
        <button key={name} type="button" className="ghost-btn" disabled={busy} onClick={() => onAdopt(name)} title={title(name)}>
          {t.rich("knowledge.ontology.section.adopt", { name: <code>{name}</code> })}
        </button>
      ))}
    </span>
  );
}

function ClassesIntro({
  state,
  decides,
  busy,
  onAdopt,
}: {
  state: OntologyResponse;
  decides: boolean;
  busy: boolean;
  onAdopt?: (name: string) => void;
}) {
  const t = useKnowledgeT();
  const effective = state.effective ?? [];
  return (
    <>
      <p className="settings-help">
        {t.rich("knowledge.ontology.section.classes", {
          yours: <em>{t("knowledge.ontology.mark.yours")}</em>,
          notInForce: <em>{t("knowledge.ontology.mark.notInForce")}</em>,
        })}
      </p>
      {state.confirmed && (state.terms ?? []).length === 0 && (
        <p className="settings-help">{t("knowledge.ontology.section.noClasses")}</p>
      )}
      {decides && <RetireHelp />}
      {/* ADOPT — the standard types this document does not declare. Offered here
          because the documented way to subclass one is to declare it yourself first,
          which otherwise means retyping its field names off the list below. */}
      {onAdopt && (state.adoptable ?? []).length > 0 && (
        <p className="settings-help">
          <strong>{t("knowledge.ontology.section.extendTitle")}</strong> {t("knowledge.ontology.section.extendHelp")}
          <AdoptRow
            names={state.adoptable ?? []}
            busy={busy}
            onAdopt={onAdopt}
            title={(n) => t("knowledge.ontology.detail.adoptTitle", { name: n })}
          />
        </p>
      )}
      <div className="console-section-label">{t("knowledge.ontology.section.inForceNow")}</div>
      {effective.length === 0 ? (
        <p className="settings-muted">{t("knowledge.ontology.section.none")}</p>
      ) : (
        <NameTree
          nodes={nestByParent(effective)}
          mark={(n) => (n.source === "tenant" ? t("knowledge.ontology.mark.yours") : undefined)}
        />
      )}
    </>
  );
}

function RelationsIntro({
  state,
  decides,
  busy,
  onAdopt,
}: {
  state: OntologyResponse;
  decides: boolean;
  busy: boolean;
  onAdopt?: (name: string, section?: "relations") => void;
}) {
  const t = useKnowledgeT();
  const inForce = state.effective_relations ?? [];
  return (
    <>
      <p className="settings-help">{t("knowledge.ontology.section.relations")}</p>
      {decides && <RetireHelp />}
      {onAdopt && (state.adoptable_relations ?? []).length > 0 && (
        <p className="settings-help">
          <strong>{t("knowledge.ontology.section.listKindTitle")}</strong> {t("knowledge.ontology.section.listKindHelp")}
          <AdoptRow
            names={state.adoptable_relations ?? []}
            busy={busy}
            onAdopt={(n) => onAdopt(n, "relations")}
            title={(n) => t("knowledge.ontology.detail.adoptRelationTitle", { name: n })}
          />
        </p>
      )}
      <div className="console-section-label">{t("knowledge.ontology.section.inForceNow")}</div>
      {inForce.length === 0 ? (
        <p className="settings-muted">{t("knowledge.ontology.section.noRelations")}</p>
      ) : (
        <NameTree
          nodes={buildRelationTree(inForce)}
          mark={(n) =>
            n.source === "tenant"
              ? t("knowledge.ontology.mark.yours")
              : n.source === "reserved"
                ? t("knowledge.ontology.mark.reserved")
                : undefined
          }
        />
      )}
      {(state.undated_statements ?? 0) > 0 && (
        <p className="settings-help">{t("knowledge.ontology.section.undated", { count: state.undated_statements ?? 0 })}</p>
      )}
    </>
  );
}

function InstancesIntro({ state, decides }: { state: OntologyResponse; decides: boolean }) {
  const t = useKnowledgeT();
  const did = state.instance_adoption;
  const orphaned = state.instances?.orphaned ?? [];
  return (
    <>
      <p className="settings-help">{t("knowledge.ontology.section.instances")}</p>
      {did && (
        <p className="settings-flash">
          {t("knowledge.ontology.section.adoption", {
            adopted: did.adopted,
            linked: did.linked,
            renamed: did.renamed,
            statements: did.statements,
          })}
        </p>
      )}
      {orphaned.length > 0 && (
        <p className="settings-help">{t("knowledge.ontology.section.orphaned", { names: orphaned.join(", ") })}</p>
      )}
      {decides && <RetireHelp />}
    </>
  );
}

// Footer is what belongs to the page rather than to a section: the rejected
// suggestions on record and how the document is written.
function Footer({ state, decides }: { state: OntologyResponse; decides: boolean }) {
  const t = useKnowledgeT();
  const rejected: OntologyProposal[] = (state.proposals ?? []).filter((p) => p.status === "rejected");
  return (
    <div className="onto-footer">
      {rejected.length > 0 && (
        <details className="settings-help">
          <summary>{t("knowledge.ontology.section.rejected", { count: rejected.length })}</summary>
          <p>
            {decides ? t("knowledge.ontology.section.rejectedDecides") : t("knowledge.ontology.section.rejectedMember")}
          </p>
          {rejected.map((p) => (
            <div key={p.chunk_id}>
              <code>{p.name}</code>
              <span className="settings-muted"> {proposalKind(p, t)}</span>
              {p.parent && (
                <span className="settings-muted">
                  {" "}
                  {t.rich("knowledge.ontology.section.under", { parent: <code>{p.parent}</code> })}
                </span>
              )}
            </div>
          ))}
        </details>
      )}
      <details className="settings-help">
        <summary>{t("knowledge.ontology.section.about")}</summary>
        <p>{t("knowledge.ontology.section.aboutText")}</p>
      </details>
      <OntologyFormatHelp />
    </div>
  );
}

interface NamedNode {
  name: string;
  source?: string;
  children: NamedNode[];
}

function nestByParent<T extends { name: string; parent?: string; source?: string }>(items: T[]): NamedNode[] {
  const byName = new Map<string, NamedNode & { parent?: string }>();
  items.forEach((t) => byName.set(t.name, { name: t.name, source: t.source, parent: t.parent, children: [] }));
  const roots: NamedNode[] = [];
  byName.forEach((n) => {
    const parent = n.parent ? byName.get(n.parent) : undefined;
    if (parent && parent !== n) parent.children.push(n);
    else roots.push(n);
  });
  return roots;
}

// NameTree is the section's "in force now" list: names only, nested, depth-bounded.
function NameTree({
  nodes,
  mark,
  depth = 0,
}: {
  nodes: (NamedNode | RelationNode)[];
  mark: (n: NamedNode | RelationNode) => string | undefined;
  depth?: number;
}) {
  if (nodes.length === 0 || depth > 8) return null;
  return (
    <ul className="ontology-tree">
      {nodes.map((n) => {
        const m = mark(n);
        return (
          <li key={n.name}>
            <code>{n.name}</code>
            {m && <span className="settings-flash"> {m}</span>}
            <NameTree nodes={n.children as (NamedNode | RelationNode)[]} mark={mark} depth={depth + 1} />
          </li>
        );
      })}
    </ul>
  );
}
