import { useCallback, useEffect, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { usePrincipal, useUserId } from "../components/Layout";
import { canDecideOntology } from "../lib/ontologyAuthority";
import { ontologistRunHref, ontologyEditHref } from "../lib/ontologyEditHref";
import {
  buildRelationTree,
  classDirectiveNotes,
  conceptSummary,
  instanceStateLabel,
  factsUnderOlderVocabulary,
  ontologyTabs,
  pickOntologyTab,
  relationSummary,
  typedFieldLabel,
  type OntologyTab,
  type RelationNode,
} from "../lib/ontologySections";
import {
  diffRows,
  diffSideLabel,
  diffSummary,
  previousRelease,
  refusalText,
  releaseReasonLabel,
  releaseTime,
  releasesRefused,
} from "../lib/ontologyReleaseDiff";
import ErrorNotice from "../components/ErrorNotice";
import { forbiddenKind } from "../lib/apiError";
import { proposedOutlineText } from "../lib/ontologyProposedScheme";
import { changeConfirmText, proposedChangeText } from "../lib/ontologyProposedChange";
import {
  DiffOntologyReleasesResult,
  GetOntologyReleaseResult,
  OntologyProposal,
  OntologyRelease,
  ProposedChange,
  ProposedSchemeView,
  OntologyResponse,
  OntologyTerm,
  adoptOntologyType,
  deleteOntologyEntry,
  diffOntologyReleases,
  getOntology,
  getOntologyJob,
  getOntologyRelease,
  listOntologyReleases,
  OntologyJobStatus,
  planOntologyChanges,
  resumeOntologyJob,
  planOntologyRetire,
  retireOntologyEntry,
  resolveOntologyProposal,
  setOntologyStatus,
  OntologyRollbackReport,
  OntologyRollbackStep,
  applyOntologyRollback,
  planOntologyRollback,
  documentGetChunk,
  OntologySignals,
  ProposedEntry,
} from "../api";
import {
  entryDirectiveLines,
  entryEvidence,
  entryPlanText,
  entrySignalLabel,
  evidenceHref,
  filedByHref,
  kbOntologistReportHref,
  keepSignals,
  proposalCounts,
  proposalCountsText,
  replanText,
} from "../lib/ontologyEntryProposal";
import { type OntologyPlanResult, applyWithPlan, retireWithPlan } from "../lib/ontologyRetirePlan";
import { jobProgress, jobStateLabel, jobTitle, jobUnfinished } from "../lib/ontologyJob";
import {
  rollbackMatchesText,
  rollbackPlanRows,
  rollbackRefusal,
  rollbackRiskWarning,
} from "../lib/ontologyRollback";

// The ontology page (/ontology): the tenant ontology's confirm gate and the
// layered result, one section per tab.

// ─── Ontology tree rendering (RFC BZ P4) ─────────────────────────────────────

// OntologyNode is a term with its subclasses attached.
type OntologyNode = OntologyTerm & { children: OntologyNode[] };

// buildOntologyTree assembles the parent/child tree the panel renders.
//
// An ORPHAN — a term whose named parent is absent — is rendered at the root rather
// than dropped, matching what the prompt renderer does with the same input. A type
// missing from this panel is a type the operator cannot see is in force, which is the
// silent-loss failure the whole feature exists to end.
function buildOntologyTree(terms: OntologyTerm[]): OntologyNode[] {
  const byName = new Map<string, OntologyNode>();
  terms.forEach((t) => byName.set(t.name, { ...t, children: [] }));
  const roots: OntologyNode[] = [];
  byName.forEach((n) => {
    const parent = n.parent ? byName.get(n.parent) : undefined;
    if (parent && parent !== n) parent.children.push(n);
    else roots.push(n);
  });
  return roots;
}

// ontologyFieldSummary describes a type's fields the way an operator needs to judge it:
// how many there are in total, which the type declared, and which it inherited.
function OntologyFieldSummary({ term, isLeaf }: { term: OntologyNode; isLeaf: boolean }) {
  const declared = term.fields ?? [];
  const inherited = term.inherited ?? [];
  const total = declared.length + inherited.length;
  // THE PHANTOM TEST IS ON DECLARED FIELDS, NOT ON THE TOTAL, and getting this wrong
  // would have missed the exact case worth warning about. The scenario is an operator
  // adding a section chunk for readability — "Notes on naming" under `project` — which
  // silently becomes a subclass. It INHERITS its parent's fields, so a total-based test
  // sees a well-formed type and says nothing. A leaf that declares nothing of its own
  // is a folder, not a class.
  //
  // A node with CHILDREN that declares nothing is different and fine: that is a
  // deliberate abstract grouping type (`work item` over `project` and `task`).
  const phantom = declared.length === 0 && isLeaf;
  // Typed classes (RFC FO) show each field's type and flags; an untyped field reads
  // as its bare name, so a section-less ontology looks exactly as it did.
  const declaredLabels = term.field_specs?.length ? term.field_specs.map(typedFieldLabel) : declared;
  const inheritedLabels = term.inherited_specs?.length
    ? term.inherited_specs.map(typedFieldLabel)
    : inherited;
  const directives = classDirectiveNotes(term);
  // Typed labels carry commas of their own ("enum(a, b)", "required, identity"), so
  // they are separated by semicolons; plain names keep the comma they always had.
  const sep = [...declaredLabels, ...inheritedLabels].some((l) => l.includes(":")) ? "; " : ", ";
  return (
    <span className="settings-muted">
      {" "}
      {term.document_class && <span className="settings-flash">document class · </span>}
      {total === 0 ? "no fields" : `${total} field${total === 1 ? "" : "s"}`}
      {declaredLabels.length > 0 && <> — {declaredLabels.join(sep)}</>}
      {inheritedLabels.length > 0 && (
        <span className="ontology-inherited">
          {" "}
          · inherited: {inheritedLabels.join(sep)}
        </span>
      )}
      {directives.length > 0 && <> · {directives.join(" · ")}</>}
      {(term.issues ?? []).map((iss) => (
        <span className="ontology-warn" key={iss}>
          {" "}
          · {iss}
        </span>
      ))}
      {phantom && (
        <span className="ontology-warn">
          {" "}
          · declares no fields of its own — a section heading rather than a type?
        </span>
      )}
      {term.name_issue && (
        <span className="ontology-warn">
          {" "}
          · name {term.name_issue}
        </span>
      )}
    </span>
  );
}

// EntryActions are the operator's retire and delete of one ontology entry (RFC GQ
// P2.2). Absent for a caller who may not change the ontology (a member).
type EntryActions = {
  busy: boolean;
  retire: (chunkId: string, name: string) => void;
  remove: (chunkId: string, name: string) => void;
};

// EntryControls marks a retired entry and offers the operator retire and delete. Delete
// is offered on every entry: the runtime refuses it while anything rests on the entry,
// for every caller, and the page shows that refusal with its counts — the operator
// learns what uses the entry by asking, never by losing it. A locked entry (RFC GQ P2.3)
// is marked and offered neither: the runtime refuses both until an operator removes the
// @locked line in the document editor. An entry above a locked one still shows them; the
// runtime's refusal names the locked entry below.
function EntryControls({
  name,
  chunkId,
  retired,
  locked,
  actions,
}: {
  name: string;
  chunkId?: string;
  retired?: boolean;
  locked?: boolean;
  actions?: EntryActions;
}) {
  return (
    <>
      {retired && (
        <span className="ontology-warn" title="Kept for what already uses it; offered for no new write">
          {" "}
          · retired
        </span>
      )}
      {locked && (
        <span
          className="settings-muted"
          title="@locked: it cannot be renamed, moved, retired or deleted until an operator removes the line"
        >
          {" "}
          · locked
        </span>
      )}
      {actions && chunkId && !locked && (
        <span className="ontology-entry-actions">
          {!retired && (
            <button
              type="button"
              className="ghost-btn"
              disabled={actions.busy}
              onClick={() => actions.retire(chunkId, name)}
              title={`Retire "${name}": everything that uses it is kept; nothing new may use it`}
            >
              retire
            </button>
          )}
          <button
            type="button"
            className="ghost-btn"
            disabled={actions.busy}
            onClick={() => actions.remove(chunkId, name)}
            title={`Delete "${name}" — refused while anything uses it`}
          >
            delete
          </button>
        </span>
      )}
    </>
  );
}

// OntologyTermTree renders the nodes, recursing into subclasses.
//
// Depth-bounded even though the chunk tree cannot cycle: a malformed term list must not
// be able to hang the operator's browser on the one page they would use to fix it.
function OntologyTermTree({
  nodes,
  depth = 0,
  markSource = false,
  chunkOf,
  actions,
}: {
  nodes: OntologyNode[];
  depth?: number;
  markSource?: boolean;
  // The class's chunk, for the retire / delete controls (the tenant's own column).
  chunkOf?: (name: string) => string | undefined;
  actions?: EntryActions;
}) {
  if (nodes.length === 0 || depth > 8) return null;
  return (
    <ul className="ontology-tree">
      {nodes.map((n) => (
        <li key={n.name}>
          <code>{n.name}</code>
          {markSource && n.source === "tenant" && (
            <span className="settings-flash"> yours</span>
          )}
          <EntryControls
            name={n.name}
            chunkId={chunkOf?.(n.name)}
            retired={n.entry_status === "retired"}
            locked={n.locked}
            actions={actions}
          />
          <OntologyFieldSummary term={n} isLeaf={n.children.length === 0} />
          <OntologyTermTree
            nodes={n.children}
            depth={depth + 1}
            markSource={markSource}
            chunkOf={chunkOf}
            actions={actions}
          />
        </li>
      ))}
    </ul>
  );
}

// OntologyRelationTree renders relation kinds, recursing into sub-kinds. Depth-bounded
// like the class tree, for the same reason.
function OntologyRelationTree({
  nodes,
  depth = 0,
  markSource = false,
  actions,
}: {
  nodes: RelationNode[];
  depth?: number;
  markSource?: boolean;
  actions?: EntryActions;
}) {
  if (nodes.length === 0 || depth > 8) return null;
  return (
    <ul className="ontology-tree">
      {nodes.map((n) => {
        const summary = relationSummary(n);
        return (
          <li key={n.name}>
            <code>{n.name}</code>
            {markSource && n.source === "tenant" && <span className="settings-flash"> yours</span>}
            {markSource && n.source === "reserved" && (
              <span className="settings-muted"> reserved</span>
            )}
            <EntryControls
              name={n.name}
              chunkId={n.chunk_id}
              retired={n.entry_status === "retired"}
              locked={n.locked}
              actions={actions}
            />
            {summary && <span className="settings-muted"> {summary}</span>}
            {[...(n.issues ?? []), ...(n.name_issue ? [n.name_issue] : [])].map((iss) => (
              <span className="ontology-warn" key={iss}>
                {" "}
                · {iss}
              </span>
            ))}
            <OntologyRelationTree
              nodes={n.children}
              depth={depth + 1}
              markSource={markSource}
              actions={actions}
            />
          </li>
        );
      })}
    </ul>
  );
}

// OntologyRelationsDetail is the Relations section's half of the panel (RFC FO P1b): what
// this deployment declares beside what is in force — the standard kinds come into force
// with the section, but only the deployment's own (declared or adopted) are listed to
// agents, which is why adopting is offered here.
function OntologyRelationsDetail({
  state,
  busy,
  onAdopt,
  actions,
}: {
  state: OntologyResponse;
  busy: boolean;
  // Absent for a caller who may not adopt (a member): the server refuses it.
  onAdopt?: (name: string) => void;
  actions?: EntryActions;
}) {
  const mine = state.relations ?? [];
  const inForce = state.effective_relations ?? [];
  return (
    <>
      <div className="settings-row">
        <table className="settings-table ontology-compare">
          <thead>
            <tr>
              <th>relation kinds this deployment defines</th>
              <th>relation kinds in force now</th>
            </tr>
          </thead>
          <tbody>
            <tr>
              <td>
                {mine.length === 0 ? (
                  <span className="settings-muted">none yet — the standard kinds still apply</span>
                ) : (
                  <OntologyRelationTree nodes={buildRelationTree(mine)} actions={actions} />
                )}
              </td>
              <td>
                {inForce.length === 0 ? (
                  <span className="settings-muted">none — confirm the ontology to apply them</span>
                ) : (
                  <OntologyRelationTree nodes={buildRelationTree(inForce)} markSource />
                )}
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      {onAdopt && (state.adoptable_relations ?? []).length > 0 && (
        <p className="settings-help">
          <strong>List a standard kind to agents:</strong> standard kinds are valid without
          this, but agents are only told about the kinds your document declares. Adopting
          copies one in, frozen — edit it freely afterwards.
          <span className="ontology-adopt-row">
            {(state.adoptable_relations ?? []).map((name) => (
              <button
                key={name}
                type="button"
                className="ghost-btn"
                disabled={busy}
                onClick={() => onAdopt(name)}
                title={`Copy the standard relation kind "${name}" into your Relations section`}
              >
                adopt <code>{name}</code>
              </button>
            ))}
          </span>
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

// OntologyInstancesDetail is the Instances section's half of the panel (RFC FO P1c-2):
// each instance with its class, what a confirm does (or did) for it, and its registry key
// — the key the memory tier files facts about it under. Subjects whose instance was
// removed are listed as kept, because removal never erases.
function OntologyInstancesDetail({
  state,
  actions,
}: {
  state: OntologyResponse;
  actions?: EntryActions;
}) {
  const rep = state.instances;
  const did = state.instance_adoption;
  return (
    <div className="settings-row">
      <div>
        <strong>Instances</strong>
        <span className="settings-muted">
          {" "}
          — real organisations, units and posts; a confirm adopts them into memory.
        </span>
        {did && (
          <p className="settings-flash">
            This confirm adopted {did.adopted}, matched {did.linked} to existing subjects, renamed{" "}
            {did.renamed}, and wrote {did.statements} statement(s).
          </p>
        )}
        <ul className="ontology-tree">
          {(rep?.instances ?? []).map((i) => (
            <li key={i.name}>
              <code>{i.name}</code>
              {i.class && <span className="settings-muted"> · instance of {i.class}</span>}
              <span className={i.state === "error" ? "ontology-warn" : "settings-muted"}>
                {" "}
                · {instanceStateLabel(i)}
              </span>
              {i.key && <span className="settings-muted"> · {i.key}</span>}
              <EntryControls
                name={i.name}
                chunkId={state.instance_chunks?.[i.name]}
                retired={i.state === "retired"}
                locked={i.locked}
                actions={actions}
              />
            </li>
          ))}
        </ul>
        {(rep?.orphaned ?? []).length > 0 && (
          <p className="settings-help">
            No longer declared, kept in memory (delete a subject through erasure, not here):{" "}
            {(rep?.orphaned ?? []).join(", ")}
          </p>
        )}
      </div>
    </div>
  );
}

// OntologySchemesDetail is the Schemes section's half of the panel (RFC FO P1c): each
// scheme's concepts as a tree — a concept's tag is its identity in every scope, which is
// how a document is classified under it — and, when a concept chunk lacks its tag, the
// note that confirming again applies it.
function OntologySchemesDetail({
  state,
  actions,
}: {
  state: OntologyResponse;
  actions?: EntryActions;
}) {
  const stale = state.scheme_mirror_stale ?? [];
  return (
    <div className="settings-row">
      <div>
        <strong>Concept schemes</strong>
        <span className="settings-muted">
          {" "}
          — a document is classified under a concept by carrying its tag.
        </span>
        {(state.schemes ?? []).map((sc) => (
          <div key={sc.name}>
            <code>{sc.name}</code>
            {sc.ordered && <span className="settings-muted"> ordered</span>}
            {sc.render && <span className="settings-flash"> listed to agents</span>}
            <EntryControls
              name={sc.name}
              chunkId={sc.chunk_id}
              retired={sc.entry_status === "retired"}
              locked={sc.locked}
              actions={actions}
            />
            {(sc.issues ?? []).map((iss) => (
              <span className="ontology-warn" key={iss}>
                {" "}
                · {iss}
              </span>
            ))}
            <ul className="ontology-tree">
              {(sc.concepts ?? []).map((c) => (
                <li key={c.tag} style={{ marginLeft: `${(c.path.length - 1) * 1.2}em` }}>
                  <code>{c.name}</code>
                  <EntryControls
                    name={c.name}
                    chunkId={c.chunk_id}
                    retired={c.entry_status === "retired"}
                    locked={c.locked}
                    actions={actions}
                  />
                  <span className="settings-muted"> {conceptSummary(c)}</span>
                  {(c.issues ?? []).map((iss) => (
                    <span className="ontology-warn" key={iss}>
                      {" "}
                      · {iss}
                    </span>
                  ))}
                </li>
              ))}
            </ul>
          </div>
        ))}
        {stale.length > 0 && (
          <p className="settings-help">
            {stale.length} concept(s) do not carry their tag yet — confirm the ontology again to
            apply them.
          </p>
        )}
      </div>
    </div>
  );
}

// OntologyClassesTab is the classes a run extracts against: what this deployment
// defines beside what is in force — the gap between the two columns is the only
// visible evidence that a draft is inert — and the standard types it can adopt.
function OntologyClassesTab({
  state,
  busy,
  onAdopt,
  actions,
}: {
  state: OntologyResponse;
  busy: boolean;
  // Absent for a caller who may not adopt (a member): the server refuses it.
  onAdopt?: (name: string) => void;
  actions?: EntryActions;
}) {
  const tenantTerms = state.terms ?? [];
  return (
    <>
      {state.confirmed && tenantTerms.length === 0 && (
        <p className="settings-help">
          Confirmed, but no classes were found in the document. Each class needs its own
          heading, with field names in backticks on the bullets beneath it — anything else is
          skipped, so a differently-formatted document confirms to nothing.
        </p>
      )}
      {/* ADOPT — the standard types this document does not declare. Offered here
          because the documented way to subclass one is to declare it yourself first,
          which otherwise means retyping its field names off the column on the right. */}
      {onAdopt && (state.adoptable ?? []).length > 0 && (
        <p className="settings-help">
          <strong>Extend a standard type:</strong> adopting one copies it into your document
          with its fields, so you can add to it or nest subtypes under it. Your copy then
          overrides the standard one, wholesale — a field a later loomcycle release adds to it
          will not reach your copy.
          <span className="ontology-adopt-row">
            {(state.adoptable ?? []).map((name) => (
              <button
                key={name}
                type="button"
                className="ghost-btn"
                disabled={busy}
                onClick={() => onAdopt(name)}
                title={`Copy the standard "${name}" into your document so you can extend or subclass it`}
              >
                adopt <code>{name}</code>
              </button>
            ))}
          </span>
        </p>
      )}
      <div className="settings-row">
        <table className="settings-table ontology-compare">
          <thead>
            <tr>
              <th>this deployment defines</th>
              <th>in force now</th>
            </tr>
          </thead>
          <tbody>
            <tr>
              <td>
                {tenantTerms.length === 0 ? (
                  <span className="settings-muted">none yet</span>
                ) : (
                  <OntologyTermTree
                    nodes={buildOntologyTree(tenantTerms)}
                    chunkOf={(name) => state.class_chunks?.[name]}
                    actions={actions}
                  />
                )}
              </td>
              <td>
                <OntologyTermTree nodes={buildOntologyTree(state.effective ?? [])} markSource />
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </>
  );
}

// OntologyDocumentClassesTab: the classes that type a document rather than a fact —
// kept apart from Classes because they never reach an agent's prompt.
function OntologyDocumentClassesTab({ state }: { state: OntologyResponse }) {
  return (
    <div className="settings-row">
      <div>
        <span className="settings-muted">
          Govern a document's type: its title and identifier patterns, the grammars that read
          its citations and anchors, and the work key editions share. Never listed to agents
          as entity types.
        </span>
        <OntologyTermTree nodes={buildOntologyTree(state.document_classes ?? [])} markSource />
      </div>
    </div>
  );
}

// OntologyGrammarsTab lists each grammar with what it does, and its rules on demand:
// a grammar that misreads a citation is debugged by reading its patterns, and the
// document view shows them only one chunk at a time.
function OntologyGrammarsTab({ state }: { state: OntologyResponse }) {
  return (
    <div className="settings-row">
      <div>
        <span className="settings-muted">
          Patterns that read citations in a document's text and key its parts. A class uses
          one by naming it in <code>@citation_grammar</code> or <code>@anchor_grammar</code>; a
          grammar that cannot be used is disabled and reported, and the class stays in force.
        </span>
        <ul className="ontology-tree">
          {(state.grammars ?? []).map((g) => (
            <li key={g.name}>
              <code>{g.name}</code>
              {g.class && <span className="settings-muted"> under {g.class}</span>}
              {g.issue ? (
                <span className="ontology-warn"> · disabled: {g.issue}</span>
              ) : (
                <span className="settings-muted">
                  {" "}
                  · {g.patterns?.length ?? 0} pattern(s)
                  {g.resolve && <> → {g.resolve}</>}
                  {(g.scopes?.length ?? 0) > 0 && <> · {g.scopes?.length} scope(s)</>}
                  {(g.anchors?.length ?? 0) > 0 && <> · {g.anchors?.length} anchor rule(s)</>}
                </span>
              )}
              {((g.patterns?.length ?? 0) > 0 ||
                (g.scopes?.length ?? 0) > 0 ||
                (g.anchors?.length ?? 0) > 0) && (
                <details className="settings-help">
                  <summary>rules</summary>
                  <pre className="ontology-evidence ontology-rules">
                    {[
                      ...(g.patterns ?? []).map((x) => `pattern: ${x}`),
                      ...(g.resolve ? [`resolve: ${g.resolve}`] : []),
                      ...(g.scopes ?? []).map((r) => `scope: ${r.pattern} => ${r.templates.join(" | ")}`),
                      ...(g.anchors ?? []).map((r) => `anchor: ${r.pattern} => ${r.templates.join(" | ")}`),
                    ].join("\n")}
                  </pre>
                </details>
              )}
            </li>
          ))}
        </ul>
      </div>
    </div>
  );
}

// OntologyHealthTab: what in the tenant's data disagrees with the ontology. Nothing
// here is an error in the document; each is a gap between the vocabulary and the facts
// already written under it.
function OntologyHealthTab({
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

// EvidenceLink opens a quote's chunk. The proposal records the chunk only, so its
// document is read when the operator follows the link, not for every quote on load.
function EvidenceLink({ chunkId }: { chunkId: string }) {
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
    <span className="settings-muted">chunk {chunkId} cannot be opened</span>
  ) : (
    <button type="button" className="ghost-btn" onClick={() => void open()}>
      open chunk
    </button>
  );
}

// EntryProposalDetail is a class or relation add proposal filed with structured data:
// the signal it answers and its counts now, the meaning and directives accepting would
// write, the quotes it rests on, the plan as filed (and again, live, on request), and
// the run that filed it. Accepting and rejecting stay the card's own buttons.
function EntryProposalDetail({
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
      setReplan(replanText(await planOntologyChanges([{ op: "proposal", id: p.chunk_id }])));
    } catch (e) {
      setReplanErr(e);
    } finally {
      setPlanning(false);
    }
  };
  return (
    <div className="ontology-entry-proposal" aria-label={`proposal ${p.name}`}>
      {entry.signal && <div className="settings-muted">signal: {entrySignalLabel(entry.signal)}</div>}
      {counts && <div className="settings-muted">{proposalCountsText(counts)}</div>}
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
        {entry.plan ? entryPlanText(entry.plan) : "No plan was recorded when it was filed."}
        {decides && (
          <>
            {" "}
            <button type="button" className="ghost-btn" onClick={() => void planAgain()} disabled={planning}>
              {planning ? "Planning…" : "plan again"}
            </button>
          </>
        )}
      </div>
      {replan && <div className="settings-help">Now: {replan}</div>}
      {replanErr != null && <ErrorNotice error={replanErr} />}
      <div className="settings-muted">
        {entry.filed_by ? (
          <>
            filed by {entry.filed_by.agent ? <code>{entry.filed_by.agent}</code> : "a run"} —{" "}
            <Link to={filedByHref(entry.filed_by.run_id)}>run {entry.filed_by.run_id}</Link>
          </>
        ) : (
          "filed outside a run"
        )}
      </div>
    </div>
  );
}

// ─── The rename and re-tag job (RFC GQ P5.6) ─────────────────────────────────

// OntologyJobPanel shows the job that carries a class rename or a concept move
// through the tenant's stored rows: where it is, and — while it is unfinished — a
// button that gives it its next slice, as the next rename would. Shown to an operator
// only (the routes are an operator's); a refusal of the read hides the panel, since
// the page itself stays readable to whoever may read it.
function OntologyJobPanel() {
  const [job, setJob] = useState<OntologyJobStatus | null>(null);
  const [readFailed, setReadFailed] = useState(false);
  const [actErr, setActErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let live = true;
    getOntologyJob().then(
      (r) => {
        if (live) setJob(r.job);
      },
      () => {
        if (live) setReadFailed(true);
      },
    );
    return () => {
      live = false;
    };
  }, []);

  const resume = async () => {
    if (!job || busy) return;
    setBusy(true);
    setActErr(null);
    try {
      setJob((await resumeOntologyJob(job.id)).job);
    } catch (e) {
      setActErr(e);
      // The job may have moved on under another call: show where it is now.
      getOntologyJob().then((r) => setJob(r.job), () => undefined);
    } finally {
      setBusy(false);
    }
  };

  if (readFailed || !job) return null;
  const unfinished = jobUnfinished(job);
  const progress = jobProgress(job);
  return (
    <div className="settings-row ontology-job" aria-label="ontology job">
      <div>
        <strong>{unfinished ? "Rename job" : "Last rename job"}</strong>{" "}
        <span className="settings-muted">{jobStateLabel(job.state)}</span>
        <div>{jobTitle(job)}</div>
        {progress && <div className="settings-muted">{progress}</div>}
        {job.state === "blocked" && job.error && <div className="settings-error">{job.error}</div>}
        {unfinished && (
          <div className="settings-help">
            Until it finishes, every class rename and concept move is refused; rows not yet
            rewritten still read under the old name. Each rename also carries it on.
          </div>
        )}
        {job.updated_at ? <div className="settings-muted">updated {releaseTime(job.updated_at)}</div> : null}
        {actErr != null && <ErrorNotice error={actErr} />}
      </div>
      {unfinished && (
        <button type="button" onClick={() => void resume()} disabled={busy}>
          {busy ? "Resuming…" : "Resume"}
        </button>
      )}
    </div>
  );
}

// ─── Releases (RFC GQ P3.7) ──────────────────────────────────────────────────

const RELEASES_TAB: OntologyTab = { id: "releases", label: "releases", warn: false };

// ReleasesError reads a refusal as one: a scope or access-control refusal the way
// every page shows it (ErrorNotice), and the releases routes' own 403 (`forbidden`,
// which ErrorNotice does not know) in the same "Not permitted" form, saying why.
function ReleasesError({ error }: { error: unknown }) {
  if (!forbiddenKind(error) && releasesRefused(error)) {
    const message = refusalText(error);
    return (
      <div className="acl-denied" role="alert">
        <div className="acl-denied-head">Not permitted</div>
        <div>
          Releases are read by an admin or a tenant operator. A release keeps the
          ontology&rsquo;s text after an edit or an erasure removed it, so it is not offered to
          a member.
        </div>
        {message && <div className="settings-muted">{message}</div>}
      </div>
    );
  }
  return <ErrorNotice error={error} />;
}

// A rollback in the Releases tab (RFC GQ P5.7): the plan shown before anything is
// written, then what the apply did — or the refusal that stopped it.
type RollbackState =
  | { seq: number; plan: OntologyPlanResult; replanned?: boolean }
  | { seq: number; report: OntologyRollbackReport }
  | { seq: number; refused: { code: string; message: string }; applied?: OntologyRollbackStep[] };

// RollbackPlanView is the plan of rolling back to a release: every change it makes,
// what each does to what rests on its entry, a warning when its risk is not none, and
// the confirm that applies it. The plan wrote nothing.
function RollbackPlanView({
  seq,
  plan,
  replanned,
  busy,
  onApply,
  onCancel,
}: {
  seq: number;
  plan: OntologyPlanResult;
  replanned?: boolean;
  busy: boolean;
  onApply: () => void;
  onCancel: () => void;
}) {
  const rows = rollbackPlanRows(plan);
  const warning = rollbackRiskWarning(plan);
  return (
    <div className="ontology-rollback" role="region" aria-label="rollback plan">
      <h4>Roll back to release {seq}: the plan</h4>
      {replanned && (
        <p className="ontology-warn" role="status">
          The ontology changed after the plan you read, so the rollback was not applied. This is
          the plan as it stands now; read it again before applying.
        </p>
      )}
      <p className="settings-help">
        Nothing has been written. Applying makes the ontology in force declare what release {seq}{" "}
        declared, through the same checks as a direct edit, and takes a release of the result.
      </p>
      {rows.length === 0 ? (
        <p className="settings-muted">The ontology already declares what release {seq} declared: nothing to roll back.</p>
      ) : (
        <table className="settings-table ontology-rollback-plan">
          <thead>
            <tr>
              <th>change</th>
              <th>entry</th>
              <th>risk</th>
              <th>what rests on it</th>
              <th>notes</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r, i) => (
              <tr key={`${r.op}-${r.name}-${i}`}>
                <td>{r.op}</td>
                <td>
                  <code>{r.name}</code> <span className="settings-muted">{r.kind}</span>
                </td>
                <td className={r.risk === "none" ? undefined : "ontology-warn"}>{r.risk}</td>
                <td>
                  {r.effects.length > 0 ? (
                    r.effects.map((e) => <div key={e}>{e}</div>)
                  ) : (
                    <span className="settings-muted">{r.uncounted ? "not counted" : "nothing"}</span>
                  )}
                </td>
                <td>
                  {r.notes.map((n) => (
                    <div className="settings-muted" key={n}>
                      {n}
                    </div>
                  ))}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {warning && (
        <p className="ontology-warn" role="alert">
          {warning}
        </p>
      )}
      {!plan.complete && (
        <p className="ontology-warn">
          Not every scope could be counted ({plan.scopes_skipped ?? 0} skipped); the counts may be low.
        </p>
      )}
      {(plan.new_issues ?? []).map((i) => (
        <p className="ontology-warn" key={i}>
          After the rollback: {i}
        </p>
      ))}
      <div className="settings-row-actions">
        {rows.length > 0 && (
          <button type="button" disabled={busy} onClick={onApply}>
            {busy ? "Applying…" : `Apply rollback to release ${seq}`}
          </button>
        )}{" "}
        <button type="button" className="ghost-btn" disabled={busy} onClick={onCancel}>
          cancel
        </button>
      </div>
    </div>
  );
}

// RollbackStepList names the writes a rollback made.
function RollbackStepList({ steps }: { steps: OntologyRollbackStep[] }) {
  if (steps.length === 0) return <p className="settings-muted">No write was made.</p>;
  return (
    <ul className="ontology-rollback-applied">
      {steps.map((s, i) => (
        <li key={`${s.entry}-${i}`}>
          {s.op} <code>{s.name || s.entry}</code>
          {s.new_id && <span className="settings-muted"> (added back as {s.new_id})</span>}
        </li>
      ))}
    </ul>
  );
}

// RollbackOutcome is what the apply did, or why it stopped.
function RollbackOutcome({ state, onClose }: { state: RollbackState; onClose: () => void }) {
  if ("plan" in state) return null;
  const close = (
    <button type="button" className="ghost-btn" onClick={onClose}>
      close
    </button>
  );
  if ("refused" in state) {
    const partial = state.refused.code === "partially_applied";
    return (
      <div className="ontology-rollback" role="region" aria-label="rollback result">
        <h4>
          {partial ? `Rollback to release ${state.seq} stopped part of the way` : `Rollback to release ${state.seq} refused`}{" "}
          {close}
        </h4>
        <p className="settings-error">
          <code>{state.refused.code}</code>
          {state.refused.message && <> — {state.refused.message}</>}
        </p>
        {partial && (
          <>
            <p className="settings-help">
              Another write changed the ontology while the rollback ran, so it stopped. These writes
              were applied and stay; roll back to the release again to plan what is left.
            </p>
            <RollbackStepList steps={state.applied ?? []} />
          </>
        )}
      </div>
    );
  }
  const rep = state.report;
  const mismatch = rollbackMatchesText(rep);
  return (
    <div className="ontology-rollback" role="region" aria-label="rollback result">
      <h4>
        Rolled back to release {rep.release} {close}
      </h4>
      <p>
        {rep.matches ? (
          <span className="settings-flash">The ontology in force declares exactly what the release did.</span>
        ) : (
          <span className="ontology-warn">{mismatch}</span>
        )}
      </p>
      <p className="settings-muted">
        content version <code>{rep.content_version || "—"}</code>; the release&rsquo;s{" "}
        <code>{rep.release_content_version || "—"}</code>
      </p>
      {rep.rollback_release ? <p>Release {rep.rollback_release} was taken of the rolled-back ontology.</p> : null}
      {(rep.rename_jobs ?? []).length > 0 && (
        <p className="settings-help">
          A class rename started a rename job; it carries the rename through the stored rows, shown
          above.
        </p>
      )}
      <RollbackStepList steps={rep.applied ?? []} />
      {[...(rep.warnings ?? []), ...(rep.notes ?? [])].map((n) => (
        <p className="settings-muted" key={n}>
          {n}
        </p>
      ))}
    </div>
  );
}

// OntologyReleasesTab lists the copies of the ontology the runtime took on each
// confirm and each applied change, shows one as Markdown, and compares any two (or
// one with the ontology in force). An operator may roll the ontology back to one:
// planned first and shown, applied only on confirm with the plan's fingerprint.
function OntologyReleasesTab({
  currentVersion,
  canRollBack,
  onRolledBack,
}: {
  currentVersion?: string;
  canRollBack: boolean;
  onRolledBack: () => void;
}) {
  const [releases, setReleases] = useState<OntologyRelease[] | null>(null);
  const [listErr, setListErr] = useState<unknown>(null);
  const [viewed, setViewed] = useState<GetOntologyReleaseResult | null>(null);
  const [from, setFrom] = useState<number | null>(null);
  const [to, setTo] = useState<number | "current">("current");
  const [diff, setDiff] = useState<DiffOntologyReleasesResult | null>(null);
  const [actErr, setActErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [rollback, setRollback] = useState<RollbackState | null>(null);

  useEffect(() => {
    let live = true;
    listOntologyReleases().then(
      (r) => {
        if (!live) return;
        const rs = r.releases ?? [];
        setReleases(rs);
        if (rs.length > 0) setFrom(rs[0].seq);
      },
      (e) => {
        if (live) setListErr(e);
      },
    );
    return () => {
      live = false;
    };
  }, []);

  const run = async (call: () => Promise<void>) => {
    if (busy) return;
    setBusy(true);
    try {
      await call();
      setActErr(null);
    } catch (e) {
      setActErr(e);
    } finally {
      setBusy(false);
    }
  };
  const view = (seq: number) =>
    void run(async () => {
      setViewed(await getOntologyRelease(seq));
    });
  const compare = (f: number, t: number | "current") =>
    void run(async () => {
      setFrom(f);
      setTo(t);
      setDiff(await diffOntologyReleases(f, t));
    });
  const planRollback = (seq: number) =>
    void run(async () => {
      setRollback(null);
      setRollback({ seq, plan: await planOntologyRollback(seq) });
    });
  // A write was made (in whole or in part): the rollback took releases and may have
  // started a rename job, so the list and the page above it are read again.
  const afterWrite = async () => {
    onRolledBack();
    try {
      setReleases((await listOntologyReleases()).releases ?? []);
    } catch {
      // the outcome is already shown; the list stays as it was
    }
  };
  const applyRollback = () =>
    void run(async () => {
      if (!rollback || !("plan" in rollback)) return;
      const { seq, plan } = rollback;
      const res = await applyOntologyRollback(seq, plan.fingerprint);
      if (res.ok) {
        setRollback({ seq, report: res.data.rollback });
        await afterWrite();
        return;
      }
      const refused = rollbackRefusal(res.failure);
      // The ontology moved after the plan: plan again and show it. Never applied on
      // its own — the operator confirms against the counts that hold now.
      if (refused.code === "plan_stale" || refused.code === "plan_required") {
        setRollback({ seq, plan: await planOntologyRollback(seq), replanned: true });
        return;
      }
      const applied = res.failure.body?.applied ?? [];
      setRollback({ seq, refused, applied });
      if (applied.length > 0) await afterWrite();
    });

  if (listErr) return <ReleasesError error={listErr} />;
  if (releases === null) return <p className="settings-muted">Reading releases…</p>;

  const rows = diff ? diffRows(diff) : [];
  return (
    <>
      <p className="settings-help">
        A <strong>release</strong> is a copy of the ontology the runtime takes each time it is
        confirmed and each time an accepted change is applied; before either, a{" "}
        <em>catch-up</em> release records an edit made since the last one. Every fact, statement
        and annotation written under the ontology carries the <strong>content version</strong> it
        was written under, so a release says what that version declared. The newest 50 are kept.
        Compare two to see each entry that was added, removed or changed — a rename is one changed
        entry, matched by its chunk.
        {canRollBack && (
          <>
            {" "}
            <strong>Roll back to this release</strong> plans the changes that make the ontology in
            force declare what that release declared and shows them; nothing is written until you
            apply the plan.
          </>
        )}
      </p>

      {releases.length === 0 ? (
        <p className="settings-muted">
          No release yet. The first is taken when the ontology is confirmed.
        </p>
      ) : (
        <>
          <table className="settings-table ontology-releases">
            <thead>
              <tr>
                <th>#</th>
                <th>taken</th>
                <th>reason</th>
                <th>content version</th>
                <th>by</th>
                <th>entries</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {releases.map((r) => {
                const prev = previousRelease(releases, r.seq);
                return (
                  <tr key={r.seq}>
                    <td>{r.seq}</td>
                    <td>{releaseTime(r.created_at)}</td>
                    <td>{releaseReasonLabel(r.reason)}</td>
                    <td>
                      <code>{r.content_version || "—"}</code>
                      {currentVersion && r.content_version === currentVersion && (
                        <span className="settings-flash"> in force</span>
                      )}
                      {r.redacted && (
                        <>
                          {" "}
                          <span
                            className="chunk-badge"
                            title="A subject erasure redacted this release: its copy no longer hashes to the content version it records."
                          >
                            redacted
                          </span>
                        </>
                      )}
                    </td>
                    <td>{r.actor || <span className="settings-muted">—</span>}</td>
                    <td>{r.entries}</td>
                    <td className="settings-row-actions">
                      <button type="button" className="ghost-btn" disabled={busy} onClick={() => view(r.seq)}>
                        view
                      </button>
                      {prev && (
                        <button
                          type="button"
                          className="ghost-btn"
                          disabled={busy}
                          onClick={() => compare(prev.seq, r.seq)}
                        >
                          diff from {prev.seq}
                        </button>
                      )}
                      <button
                        type="button"
                        className="ghost-btn"
                        disabled={busy}
                        onClick={() => compare(r.seq, "current")}
                      >
                        diff to current
                      </button>
                      {canRollBack && (
                        <button
                          type="button"
                          className="ghost-btn"
                          disabled={busy}
                          aria-label={`Roll back to release ${r.seq}`}
                          onClick={() => planRollback(r.seq)}
                        >
                          roll back to this release
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>

          <div className="settings-row">
            <label>
              from{" "}
              <select
                aria-label="from release"
                value={from ?? ""}
                onChange={(e) => setFrom(Number(e.target.value))}
              >
                {releases.map((r) => (
                  <option key={r.seq} value={r.seq}>
                    release {r.seq}
                  </option>
                ))}
              </select>
            </label>{" "}
            <label>
              to{" "}
              <select
                aria-label="to release"
                value={String(to)}
                onChange={(e) => setTo(e.target.value === "current" ? "current" : Number(e.target.value))}
              >
                <option value="current">the ontology in force</option>
                {releases.map((r) => (
                  <option key={r.seq} value={r.seq}>
                    release {r.seq}
                  </option>
                ))}
              </select>
            </label>{" "}
            <button type="button" disabled={busy || from === null} onClick={() => from !== null && compare(from, to)}>
              Compare
            </button>
          </div>
        </>
      )}

      {actErr !== null && <ReleasesError error={actErr} />}

      {rollback && "plan" in rollback && (
        <RollbackPlanView
          seq={rollback.seq}
          plan={rollback.plan}
          replanned={rollback.replanned}
          busy={busy}
          onApply={applyRollback}
          onCancel={() => setRollback(null)}
        />
      )}
      {rollback && <RollbackOutcome state={rollback} onClose={() => setRollback(null)} />}

      {diff && (
        <div className="ontology-release-diff">
          <h4>
            From {diffSideLabel(diff.from)} to {diffSideLabel(diff.to)}: {diffSummary(diff)}
          </h4>
          <p className="settings-muted">
            content version <code>{diff.from.content_version || "—"}</code> →{" "}
            <code>{diff.to.content_version || "—"}</code>
          </p>
          {(diff.issues ?? []).map((i) => (
            <p className="ontology-warn" key={i}>
              {i}
            </p>
          ))}
          {rows.length > 0 && (
            <table className="settings-table ontology-compare">
              <thead>
                <tr>
                  <th>entry</th>
                  <th>field</th>
                  <th>before</th>
                  <th>after</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((row) =>
                  (row.lines.length > 0 ? row.lines : [{ field: "", before: "", after: "" }]).map((l, i) => (
                    <tr key={`${row.chunkId}-${i}`} data-chunk={row.chunkId}>
                      {i === 0 && (
                        <td rowSpan={Math.max(row.lines.length, 1)}>
                          <code>{row.name}</code>{" "}
                          <span className="settings-muted">
                            {row.kind} · {row.change}
                          </span>
                        </td>
                      )}
                      <td>{l.field}</td>
                      <td className="ontology-diff-before">{l.before}</td>
                      <td className="ontology-diff-after">{l.after}</td>
                    </tr>
                  )),
                )}
              </tbody>
            </table>
          )}
        </div>
      )}

      {viewed && (
        <div className="ontology-release-view">
          <h4>
            Release {viewed.release.seq} — {releaseReasonLabel(viewed.release.reason)},{" "}
            {releaseTime(viewed.release.created_at)}{" "}
            <button type="button" className="ghost-btn" onClick={() => setViewed(null)}>
              close
            </button>
          </h4>
          {viewed.plan_summary && (
            <details className="settings-help">
              <summary>The plan of the change it applied</summary>
              <pre className="ontology-evidence">{JSON.stringify(viewed.plan_summary, null, 2)}</pre>
            </details>
          )}
          <pre className="ontology-evidence ontology-release-md">{viewed.export_md}</pre>
        </div>
      )}
    </>
  );
}

// OntologySection is the tenant ontology's page.
//
// The failure it exists to prevent is not an error message: it is an operator who edits
// the ontology document, never learns that editing alone changes nothing, and concludes
// the feature is broken. So the page leads with the state of the gate, then what needs a
// decision (proposals), then the vocabulary one section per tab, each showing what is in
// force rather than only what is written.
//
// Authoring stays in the document editor (a Markdown document deserves it); the gate,
// the layered result and the review of proposals cannot live there, so they are here.
export default function OntologySection() {
  // The topbar user picker IS the survey scope: facts live per user, so which user the
  // curation run belongs to decides what it can see.
  const pickedUser = useUserId();
  // Confirming, adopting and ruling on suggestions are the operator's (the
  // server refuses a member); a member sees the state and the suggestions.
  const decides = canDecideOntology(usePrincipal());
  const [params] = useSearchParams();
  const [state, setState] = useState<OntologyResponse | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [jobRead, setJobRead] = useState(0);

  const load = useCallback(async () => {
    try {
      setState(await getOntology());
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  // Every action re-reads the whole state from its response, so the page shows the
  // effective result rather than an optimistic guess.
  const act = async (call: () => Promise<OntologyResponse>) => {
    if (busy) return;
    setBusy(true);
    try {
      const next = await call();
      setState((prev) => keepSignals(prev, next));
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  // RFC CA: accept puts the entity in force where it already sits; reject keeps it as a
  // tombstone so a curator stops re-proposing it.
  const resolveProposal = (chunkId: string, action: "accept" | "reject") =>
    act(() => resolveOntologyProposal(chunkId, action));
  // RFC GQ P4.2: a change or retire proposal is applied to the entry it names. The
  // proposal itself is planned first (P4.3: the runtime plans the direct changes
  // accepting it makes, as the accept does), the operator confirms against the plan's
  // counts, and the accept carries its fingerprint; a stale one re-plans once.
  const acceptChange = (chunkId: string, change: ProposedChange) =>
    act(async () => {
      const done = await applyWithPlan((plan) => changeConfirmText(change, plan), {
        plan: () => planOntologyChanges([{ op: "proposal", id: chunkId }]),
        apply: (fp) => resolveOntologyProposal(chunkId, "accept", undefined, fp),
        confirm: (text) => window.confirm(text),
      });
      return done ?? getOntology();
    });
  const adopt = (name: string, section?: "relations") =>
    act(() => adoptOntologyType(name, undefined, section));
  const flip = (status: "confirmed" | "draft") => act(() => setOntologyStatus(status));
  // RFC GQ P2.2: retire keeps what uses an entry; delete is refused while anything
  // does, and the refusal (with its counts) lands in the page's error line.
  const entryActions: EntryActions | undefined = decides
    ? {
        busy,
        // RFC GQ P2.4: the retire is planned first; the operator confirms against the
        // plan's counts and the retire carries its fingerprint. Declining re-reads.
        retire: (chunkId, name) =>
          void act(async () => {
            const done = await retireWithPlan(name, {
              plan: () => planOntologyRetire(chunkId),
              retire: (fp) => retireOntologyEntry(chunkId, fp),
              confirm: (text) => window.confirm(text),
            });
            return done ?? getOntology();
          }),
        remove: (chunkId, name) => {
          if (!window.confirm(`Delete "${name}" and everything under it from the ontology?`)) return;
          void act(() => deleteOntologyEntry(chunkId));
        },
      }
    : undefined;

  // Split by status rather than filtering twice at the render site: pending needs a
  // decision, rejected is a record.
  const allProposals: OntologyProposal[] = state?.proposals ?? [];
  const pendingProposals = allProposals.filter((p) => p.status === "proposed");
  const rejectedProposals = allProposals.filter((p) => p.status === "rejected");
  // A status that is neither of the two words the gate accepts — reachable by editing
  // the document's status field by hand. Called out explicitly, because this is
  // precisely the state that looks confirmed and behaves as draft.
  const oddStatus = !!state?.status && state.status !== "confirmed" && state.status !== "draft";
  // Releases (RFC GQ P3.7) is offered to everyone the page is: the server decides who
  // may read them, and a refusal reads as one when the tab is opened.
  const tabs = state?.provisioned ? [...ontologyTabs(state), RELEASES_TAB] : [];
  const tab = pickOntologyTab(params.get("section"), tabs);
  const path = state?.path ?? "/memory/ontology";

  return (
    <div className="settings-panel">
      <h2>Ontology</h2>
      <p className="settings-help">
        The tenant&rsquo;s shared vocabulary: the classes agents extract and documents are typed
        by, the relation kinds that link them, the concept schemes that classify documents, the
        real organisations and posts the tenant knows, and the grammars that read citations.
        Every tenant starts from a standard set; yours is layered on top once you confirm it.
        Until then your edits are stored and inert.
      </p>

      {/* THE EDIT AFFORDANCE: a labelled action that lands ON the document, not a path in
          prose. ?scope=tenant is load-bearing — the viewer folds an absent scope to
          `user`, which opened the right id in the wrong store (ontologyEditHref). Falls
          back to the Paths browser only when there is no id to address. */}
      <p className="settings-help">
        {state?.document_id ? (
          <Link className="settings-action-link" to={ontologyEditHref(state.document_id)}>
            {decides ? "Edit ontology →" : "View ontology →"}
          </Link>
        ) : (
          <Link to="/documents">{path}</Link>
        )}{" "}
        <span className="settings-muted-inline">{path} (tenant scope)</span>
      </p>

      {err && <div className="settings-error">{err}</div>}

      {state && !state.provisioned && (
        <div className="settings-muted">
          No ontology document — this deployment has no SQL Memory configured, so agents run on
          the standard types alone.
        </div>
      )}

      {state?.provisioned && (
        <>
          <div className="settings-row">
            <span className={state.confirmed ? "settings-flash" : "settings-muted"}>
              {state.confirmed ? "Confirmed — in force" : "Draft — NOT in force"}
              {state.ontology_version ? ` · version ${state.ontology_version}` : ""}
              {(state.sections ?? []).length > 0
                ? ` · sections: ${(state.sections ?? []).join(", ")}`
                : " · classes only (no @section)"}
            </span>
            {decides &&
              (state.confirmed ? (
                <button type="button" onClick={() => void flip("draft")} disabled={busy}>
                  Revert to draft
                </button>
              ) : (
                <button type="button" onClick={() => void flip("confirmed")} disabled={busy}>
                  Confirm
                </button>
              ))}
          </div>

          {(state.notes ?? []).map((n) => (
            <p className="settings-help" key={n}>
              {n}
            </p>
          ))}

          {/* Keyed by jobRead: a rollback's class rename starts a job, so the panel
              mounts again and reads it. */}
          {decides && <OntologyJobPanel key={jobRead} />}

          {oddStatus && (
            <p className="settings-help">
              The document&rsquo;s status reads <code>{state.status}</code>, which is neither{" "}
              <code>draft</code> nor <code>confirmed</code> — the tenant layer is treated as
              draft. Use the button above rather than editing the status by hand; only the exact
              word activates it.
            </p>
          )}

          {/* PROPOSALS — above the tabs on purpose: they are the only thing here that
              needs a decision, whichever section they belong to, and a pending decision
              buried in a tab is a decision nobody makes. */}
          {pendingProposals.length > 0 && (
            <div className="settings-row ontology-proposals">
              <div>
                <strong>
                  {pendingProposals.length} suggestion{pendingProposals.length === 1 ? "" : "s"}
                </strong>{" "}
                <span className="settings-muted">
                  {decides
                    ? "not in force until you accept — accepting keeps each one exactly where it sits in the document"
                    : "not in force until a tenant operator accepts them"}
                </span>
                {pendingProposals.map((p) => (
                  <div className="ontology-proposal" key={p.chunk_id}>
                    <div>
                      <code>{p.name}</code>
                      <span className="settings-muted"> {proposalKind(p)}</span>
                      {p.parent && (
                        <span className="settings-muted">
                          {" "}
                          under <code>{p.parent}</code>
                        </span>
                      )}
                      {p.fields && p.fields.length > 0 && (
                        <span className="settings-muted"> — {p.fields.join(", ")}</span>
                      )}
                    </div>
                    {/* The evidence, so the operator judges a case and not a name. A
                        proposal with structured data shows it below; its filed text
                        stays one click away. */}
                    {p.body && !p.entry && <pre className="ontology-evidence">{p.body.trim()}</pre>}
                    {p.entry && (
                      <EntryProposalDetail p={p} entry={p.entry} signals={state.signals} decides={decides} />
                    )}
                    {p.body && p.entry && (
                      <details className="settings-help">
                        <summary>The proposal&rsquo;s text</summary>
                        <pre className="ontology-evidence">{p.body.trim()}</pre>
                      </details>
                    )}
                    {p.scheme && <ProposedSchemeDetail scheme={p.scheme} />}
                    {p.change && <pre className="ontology-evidence">{proposedChangeText(p.change)}</pre>}
                    {decides && (
                      <div className="settings-row-actions">
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => {
                            const change = p.change;
                            void (change
                              ? acceptChange(p.chunk_id, change)
                              : resolveProposal(p.chunk_id, "accept"));
                          }}
                        >
                          accept
                        </button>
                        <button
                          type="button"
                          className="ghost-btn"
                          disabled={busy}
                          onClick={() => void resolveProposal(p.chunk_id, "reject")}
                        >
                          reject
                        </button>
                      </div>
                    )}
                  </div>
                ))}
              </div>
            </div>
          )}

          {/* Where suggestions COME FROM. A link, not a button — it stages the run in the
              terminal so the agent and prompt are visible before tokens are spent. */}
          <p className="settings-help">
            <Link className="settings-action-link" to={ontologistRunHref(pickedUser)}>
              Review suggestions →
            </Link>{" "}
            <span className="settings-muted">
              stages a pass that reads {pickedUser ? <code>{pickedUser}</code> : "a user"}
              &rsquo;s stored facts and files suggestions here. It cannot change anything on its
              own — everything it files waits for {decides ? "you" : "a tenant operator"}.
            </span>
          </p>
          <p className="settings-help">
            <Link className="settings-action-link" to={kbOntologistReportHref()}>
              Report what the corpus needs →
            </Link>{" "}
            <span className="settings-muted">
              stages <code>kb/ontologist</code> in report mode: it reads the tenant&rsquo;s signals
              and says which classes and relation kinds a propose pass would suggest. It calls no
              model and writes nothing.
            </span>
          </p>

          {rejectedProposals.length > 0 && (
            <details className="settings-help">
              <summary>
                {rejectedProposals.length} rejected suggestion
                {rejectedProposals.length === 1 ? "" : "s"}
              </summary>
              <p>
                {decides
                  ? "Kept on purpose: a rejection is a record, so an automated curator can see what you already turned down instead of proposing it again. They are not in force, and never will be unless you clear the status in the document editor."
                  : "Kept on purpose: a rejection is a record, so an automated curator can see what a tenant operator already turned down instead of proposing it again. They are not in force."}
              </p>
              {rejectedProposals.map((p) => (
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

          {/* The sections, one per tab. The tab is in the URL (?section=) so a link
              to "the ontology's relations" survives a reload and can be shared. */}
          <div className="library-subtabs ontology-tabs" role="tablist">
            {tabs.map((t) => (
              <Link
                key={t.id}
                to={`?section=${t.id}`}
                role="tab"
                aria-selected={t.id === tab}
                className={"library-subtab" + (t.id === tab ? " library-subtab-active" : "")}
              >
                {t.label}
                {t.count !== undefined && <> <span className="library-subtab-count">{t.count}</span></>}
                {t.warn && <span className="ontology-warn"> !</span>}
              </Link>
            ))}
          </div>

          {decides && (
            <p className="settings-help">
              <strong>Retire, don&rsquo;t delete:</strong> retiring an entry keeps everything
              that already uses it, readable, and offers it for no new write; clear its status in
              the document editor to bring it back. Deleting is refused while anything uses the
              entry or an entry under it.
            </p>
          )}

          <div className="ontology-tab-body">
            {tab === "classes" && (
              <OntologyClassesTab
                state={state}
                busy={busy}
                onAdopt={decides ? (name) => void adopt(name) : undefined}
                actions={entryActions}
              />
            )}
            {tab === "document-classes" && <OntologyDocumentClassesTab state={state} />}
            {tab === "relations" && (
              <OntologyRelationsDetail
                state={state}
                busy={busy}
                onAdopt={decides ? (name) => void adopt(name, "relations") : undefined}
                actions={entryActions}
              />
            )}
            {tab === "schemes" && <OntologySchemesDetail state={state} actions={entryActions} />}
            {tab === "instances" && <OntologyInstancesDetail state={state} actions={entryActions} />}
            {tab === "grammars" && <OntologyGrammarsTab state={state} />}
            {tab === "health" && <OntologyHealthTab state={state} onRecount={() => void load()} busy={busy} />}
            {tab === "releases" && (
              <OntologyReleasesTab
                currentVersion={state.content_version}
                canRollBack={decides}
                onRolledBack={() => {
                  setJobRead((n) => n + 1);
                  void load();
                }}
              />
            )}
          </div>

          <OntologyFormatHelp />
        </>
      )}
    </div>
  );
}

// proposalKind names what a suggestion would become, so a relation kind is not judged
// as if it were an entity type.
function proposalKind(p: OntologyProposal): string {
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

// ProposedSchemeDetail shows what accepting a whole-scheme proposal puts in force: the
// header as directives and the concept tree, folded so a long scheme does not push the
// other suggestions off the page.
function ProposedSchemeDetail({ scheme }: { scheme: ProposedSchemeView }) {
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
        {header.length > 0 ? header.join(" · ") : "no header"} — {scheme.concepts} concept
        {scheme.concepts === 1 ? "" : "s"}
      </summary>
      <pre className="ontology-evidence">{proposedOutlineText(scheme.outline ?? [])}</pre>
    </details>
  );
}

// OntologyFormatHelp states the document's format rather than leaving it to be inferred
// from a template — guessing it was half of the report that the ontology was unusable.
function OntologyFormatHelp() {
  return (
    <details className="settings-help">
      <summary>How the document is written</summary>
      <p>
        <strong>Sections.</strong> Each top-level heading may open a section by putting{" "}
        <code>@section classes</code>, <code>relations</code>, <code>schemes</code> or{" "}
        <code>instances</code> on its first line. A document with no <code>@section</code> is
        all classes.
      </p>
      <p>
        <strong>Classes.</strong> A heading names a class and each <code>- `field`</code>{" "}
        bullet declares a field; prose around them is documentation. Nest a heading to make a
        subclass: it inherits every field above it, and a search for the general class also
        finds the specific ones. Reuse a standard type&rsquo;s name to override it.{" "}
        A class under <code>Document</code> types documents rather than facts, with{" "}
        <code>@title_pattern</code>, <code>@identifier_pattern</code>,{" "}
        <code>@citation_grammar</code> and <code>@anchor_grammar</code>.
      </p>
      <p>
        <strong>Grammars</strong> sit in the classes section under a heading{" "}
        <code>grammar:&lt;name&gt;</code>, one rule per line: <code>pattern:</code> and{" "}
        <code>resolve:</code> for citations, <code>scope: &lt;pattern&gt; =&gt; &lt;alt&gt; |
        &lt;alt&gt;</code> and <code>anchor: …</code> to key a document&rsquo;s parts.
      </p>
      <p>
        <strong>Relations</strong> nest as sub-kinds (<em>amends</em> under <em>changes</em>);{" "}
        <strong>schemes</strong> nest concepts broader to narrower, without inheritance;{" "}
        <strong>instances</strong> are the real organisations, units and posts, each naming its
        class with <code>@a &lt;class&gt;</code>, adopted into memory on confirm.
      </p>
      <p>
        Changes take effect on the next run once the document is confirmed. Revise the document
        in place: a replacement document gives every concept a new id. Each confirm and each
        applied change keeps a copy of the ontology as a release, listed and compared under{" "}
        <em>releases</em>.
      </p>
    </details>
  );
}
