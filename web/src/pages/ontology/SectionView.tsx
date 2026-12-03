import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import type { OntologyProposal, OntologyResponse } from "../../api";
import { kbOntologistReportHref } from "../../lib/ontologyEntryProposal";
import { ontologistRunHref } from "../../lib/ontologyEditHref";
import { buildRelationTree, type OntologyTabId, type RelationNode } from "../../lib/ontologySections";
import OntologyFormatHelp from "./FormatHelp";
import OntologyHealthTab from "./Health";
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
        <p className="settings-help">
          Govern a document&rsquo;s type: its title and identifier patterns, the grammars that read
          its citations and anchors, and the work key editions share. Never listed to agents as
          entity types.
        </p>
      );
      break;
    case "relations":
      body = <RelationsIntro state={state} decides={decides} busy={busy} onAdopt={onAdopt} />;
      break;
    case "schemes":
      body = (
        <>
          <p className="settings-help">A document is classified under a concept by carrying its tag.</p>
          {(state.scheme_mirror_stale ?? []).length > 0 && (
            <p className="ontology-warn">
              {(state.scheme_mirror_stale ?? []).length} concept(s) do not carry their tag yet — confirm
              the ontology again to apply them.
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
          Patterns that read citations in a document&rsquo;s text and key its parts. A class uses one
          by naming it in <code>@citation_grammar</code> or <code>@anchor_grammar</code>; a grammar
          that cannot be used is disabled and reported, and the class stays in force.
        </p>
      );
      break;
    case "health":
      body = <OntologyHealthTab state={state} onRecount={onRecount} busy={busy} />;
      break;
    case "releases":
      body = (
        <OntologyReleasesTab currentVersion={state.content_version} canRollBack={decides} onRolledBack={onRolledBack} />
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
  return (
    <p className="settings-help">
      <strong>Retire, don&rsquo;t delete:</strong> retiring an entry keeps everything that already
      uses it, readable, and offers it for no new write; clear its status in the document editor to
      bring it back. Deleting is refused while anything uses the entry or an entry under it.
    </p>
  );
}

// CurationLinks are where suggestions COME FROM. Links, not buttons — each stages a run
// in the terminal so the agent and prompt are visible before tokens are spent.
export function CurationLinks({ pickedUser, decides }: { pickedUser: string; decides: boolean }) {
  return (
    <>
      <p className="settings-help">
        <Link className="settings-action-link" to={ontologistRunHref(pickedUser)}>
          Review suggestions →
        </Link>{" "}
        <span className="settings-muted">
          stages a pass that reads {pickedUser ? <code>{pickedUser}</code> : "a user"}
          &rsquo;s stored facts and files suggestions here. It cannot change anything on its own —
          everything it files waits for {decides ? "you" : "a tenant operator"}.
        </span>
      </p>
      <p className="settings-help">
        <Link className="settings-action-link" to={kbOntologistReportHref()}>
          Report what the corpus needs →
        </Link>{" "}
        <span className="settings-muted">
          stages <code>kb/ontologist</code> in report mode: it reads the tenant&rsquo;s signals and says
          which classes and relation kinds a propose pass would suggest. It calls no model and
          writes nothing.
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
  const pending = (state.proposals ?? []).filter((p) => p.status === "proposed").length;
  return (
    <>
      <p className="settings-help">
        <strong>
          {pending} suggestion{pending === 1 ? "" : "s"}
        </strong>{" "}
        {decides
          ? "not in force until you accept — accepting keeps each one exactly where it sits in the document. Pick one on the left to read its evidence and decide."
          : "not in force until a tenant operator accepts them."}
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
  return (
    <span className="ontology-adopt-row">
      {names.map((name) => (
        <button key={name} type="button" className="ghost-btn" disabled={busy} onClick={() => onAdopt(name)} title={title(name)}>
          adopt <code>{name}</code>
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
  const effective = state.effective ?? [];
  return (
    <>
      <p className="settings-help">
        The classes agents extract and documents are typed by. The tree on the left holds this
        deployment&rsquo;s own classes (marked <em>yours</em>, or <em>not in force</em> until the ontology
        is confirmed) and the standard ones it has not redefined.
      </p>
      {state.confirmed && (state.terms ?? []).length === 0 && (
        <p className="settings-help">
          Confirmed, but no classes were found in the document. Each class needs its own heading,
          with field names in backticks on the bullets beneath it — anything else is skipped, so a
          differently-formatted document confirms to nothing.
        </p>
      )}
      {decides && <RetireHelp />}
      {/* ADOPT — the standard types this document does not declare. Offered here
          because the documented way to subclass one is to declare it yourself first,
          which otherwise means retyping its field names off the list below. */}
      {onAdopt && (state.adoptable ?? []).length > 0 && (
        <p className="settings-help">
          <strong>Extend a standard type:</strong> adopting one copies it into your document with its
          fields, so you can add to it or nest subtypes under it. Your copy then overrides the
          standard one, wholesale — a field a later loomcycle release adds to it will not reach your
          copy.
          <AdoptRow
            names={state.adoptable ?? []}
            busy={busy}
            onAdopt={onAdopt}
            title={(n) => `Copy the standard "${n}" into your document so you can extend or subclass it`}
          />
        </p>
      )}
      <div className="console-section-label">in force now</div>
      {effective.length === 0 ? (
        <p className="settings-muted">none</p>
      ) : (
        <NameTree
          nodes={nestByParent(effective)}
          mark={(n) => (n.source === "tenant" ? "yours" : undefined)}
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
  const inForce = state.effective_relations ?? [];
  return (
    <>
      <p className="settings-help">
        The relation kinds that link classes. The standard kinds come into force with the section,
        but only the deployment&rsquo;s own (declared or adopted) are listed to agents.
      </p>
      {decides && <RetireHelp />}
      {onAdopt && (state.adoptable_relations ?? []).length > 0 && (
        <p className="settings-help">
          <strong>List a standard kind to agents:</strong> standard kinds are valid without this, but
          agents are only told about the kinds your document declares. Adopting copies one in, frozen
          — edit it freely afterwards.
          <AdoptRow
            names={state.adoptable_relations ?? []}
            busy={busy}
            onAdopt={(n) => onAdopt(n, "relations")}
            title={(n) => `Copy the standard relation kind "${n}" into your Relations section`}
          />
        </p>
      )}
      <div className="console-section-label">in force now</div>
      {inForce.length === 0 ? (
        <p className="settings-muted">none — confirm the ontology to apply them</p>
      ) : (
        <NameTree
          nodes={buildRelationTree(inForce)}
          mark={(n) => (n.source === "tenant" ? "yours" : n.source === "reserved" ? "reserved" : undefined)}
        />
      )}
      {(state.undated_statements ?? 0) > 0 && (
        <p className="settings-help">{state.undated_statements} statement(s) of a dated relation kind carry no date.</p>
      )}
    </>
  );
}

function InstancesIntro({ state, decides }: { state: OntologyResponse; decides: boolean }) {
  const did = state.instance_adoption;
  const orphaned = state.instances?.orphaned ?? [];
  return (
    <>
      <p className="settings-help">
        Real organisations, units and posts; a confirm adopts them into memory, under the registry key
        the memory tier files facts about them by.
      </p>
      {did && (
        <p className="settings-flash">
          This confirm adopted {did.adopted}, matched {did.linked} to existing subjects, renamed{" "}
          {did.renamed}, and wrote {did.statements} statement(s).
        </p>
      )}
      {orphaned.length > 0 && (
        <p className="settings-help">
          No longer declared, kept in memory (delete a subject through erasure, not here):{" "}
          {orphaned.join(", ")}
        </p>
      )}
      {decides && <RetireHelp />}
    </>
  );
}

// Footer is what belongs to the page rather than to a section: the rejected
// suggestions on record and how the document is written.
function Footer({ state, decides }: { state: OntologyResponse; decides: boolean }) {
  const rejected: OntologyProposal[] = (state.proposals ?? []).filter((p) => p.status === "rejected");
  return (
    <div className="onto-footer">
      {rejected.length > 0 && (
        <details className="settings-help">
          <summary>
            {rejected.length} rejected suggestion{rejected.length === 1 ? "" : "s"}
          </summary>
          <p>
            {decides
              ? "Kept on purpose: a rejection is a record, so an automated curator can see what you already turned down instead of proposing it again. They are not in force, and never will be unless you clear the status in the document editor."
              : "Kept on purpose: a rejection is a record, so an automated curator can see what a tenant operator already turned down instead of proposing it again. They are not in force."}
          </p>
          {rejected.map((p) => (
            <div key={p.chunk_id}>
              <code>{p.name}</code>
              <span className="settings-muted"> {proposalKind(p)}</span>
              {p.parent && (
                <span className="settings-muted">
                  {" "}
                  under <code>{p.parent}</code>
                </span>
              )}
            </div>
          ))}
        </details>
      )}
      <details className="settings-help">
        <summary>About the ontology</summary>
        <p>
          The tenant&rsquo;s shared vocabulary: the classes agents extract and documents are typed by,
          the relation kinds that link them, the concept schemes that classify documents, the real
          organisations and posts the tenant knows, and the grammars that read citations. Every tenant
          starts from a standard set; yours is layered on top once you confirm it. Until then your
          edits are stored and inert.
        </p>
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
