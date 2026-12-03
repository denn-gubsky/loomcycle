import { Suspense, lazy, useCallback, useEffect, useMemo, useState } from "react";
import { AGENT_HOOK_EVENTS, HookEventsControl, ToolHooksControl } from "@loomcycle/def-fields";
import "@loomcycle/def-fields/styles.css";
import {
  TeamDiagram,
  TeamDraftVerification,
  TeamNameSummary,
  createTeam,
  deleteTeam,
  forkTeam,
  getTeamDef,
  listHookDefNames,
  listTeams,
  previewTeamDiagram,
  renderTeamDiagram,
  verifyTeamDraft,
} from "../api";
import { usePrincipal } from "../components/Layout";
import { useTheme } from "../hooks/useTheme";
import { useMermaidSvg } from "../hooks/useMermaidSvg";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import TeamRunModal from "../components/TeamRunModal";
import { ownTenantOf, sameTeam, teamReach, teamTenantOf } from "../lib/teamTenant";
import { WALK, hookTargets, readTeamHooks, writeTeamHooks } from "../lib/teamHooks";
import TeamOwnDefinitionsPanel from "../components/TeamOwnDefinitionsPanel";
import { TeamCheckPanel } from "../components/TeamCheckPanel";
import { forkOverlayFor } from "../lib/teamCheck";
import type { ParseError } from "@loomcycle/code-editor";
import "@loomcycle/code-editor/styles.css";

// The team editor (RFC FW): JSON or YAML, highlighted and wrapped. Loaded with
// the page's first editor, so the YAML parser and CodeMirror stay out of the
// main bundle; until then a plain textarea edits the same JSON.
const StructuredEditor = lazy(() => import("@loomcycle/code-editor").then((m) => ({ default: m.StructuredEditor })));

// TeamsView — the agent-team board.
//
// Layout: the two-pane console of the other pages — the teams on the left (by
// tenant when an administrator sees several), the selected team on the right with
// Check, Save new version, Run and Delete in its header, and under it a draggable
// Splitter dividing the EDITOR (left) from the DIAGRAM (right). Selecting a team loads its editable
// definition into the editor and renders its stored diagram; the operator edits
// the graph JSON and clicks "Refresh diagram" to preview the unsaved edit
// (server syntax-checks + renders via render_diagram's dry-run overlay, no
// persist), then "Save new version" to fork+promote it. Create shows the editor
// with an EMPTY diagram (no stale one) until the first refresh.

// Starter templates — the two teams the team-examples bundle configures
// (`teams:`, RFC GS). That bundle already provides them as `sdlc` and
// `marketing` in the shared tenant, where creating either name again is
// refused, so a template suggests a name of its own. Their handler agents
// (sdlc/*, marketing/*) ship in that bundle, so a created team only RUNS if
// team-examples is selected; create validates the graph shape only, not agent
// existence.
const TEAM_TEMPLATES: { key: string; label: string; name: string; overlay: unknown }[] = [
  {
    key: "sdlc",
    label: "SDLC (software: architect → code → review → PR)",
    name: "my-sdlc",
    overlay: {
      entry: "architecture",
      max_iterations: 5,
      states: [
        { state: "architecture", handler: { kind: "agent", agent: "sdlc/architect" } },
        { state: "implementation", handler: { kind: "agent", agent: "sdlc/coder" } },
        { state: "review", handler: { kind: "agent", agent: "sdlc/reviewer" } },
        { state: "pr", handler: { kind: "terminal" } },
      ],
      transitions: [
        { from: "architecture", to: "implementation", on: "success" },
        { from: "implementation", to: "review", on: "success" },
        { from: "review", to: "pr", on: "success" },
        { from: "review", to: "implementation", on: "pushback:code-fix" },
      ],
    },
  },
  {
    key: "marketing",
    label: "Marketing (docs: draft → edit → publish)",
    name: "my-marketing",
    overlay: {
      entry: "draft",
      max_iterations: 4,
      states: [
        { state: "draft", handler: { kind: "agent", agent: "marketing/writer" } },
        { state: "edit", handler: { kind: "agent", agent: "marketing/editor" } },
        { state: "published", handler: { kind: "terminal" } },
      ],
      transitions: [
        { from: "draft", to: "edit", on: "success" },
        { from: "edit", to: "published", on: "success" },
        { from: "edit", to: "draft", on: "pushback:revise" },
      ],
    },
  },
];

const BLANK_OVERLAY = {
  entry: "start",
  states: [
    { state: "start", handler: { kind: "agent", agent: "your-agent" } },
    { state: "done", handler: { kind: "terminal" } },
  ],
  transitions: [{ from: "start", to: "done", on: "success" }],
};

const msg = (e: unknown) => (e instanceof Error ? e.message : String(e));
const pretty = (v: unknown) => JSON.stringify(v, null, 2);

// The diagram is rendered from one of two sources: a stored version (the one
// loaded in the editor), or an unsaved preview overlay. Highlight re-renders
// whichever. The stored one is addressed by its version id, never by name: the
// server resolves a name in the caller's own tenant, so an administrator
// looking at another tenant's team would get "team not found".
type DiagramSource =
  | { kind: "stored"; name: string; defId: string }
  | { kind: "preview"; name: string; overlay: unknown }
  | null;

export default function TeamsView() {
  const [teams, setTeams] = useState<TeamNameSummary[]>([]);
  const [selected, setSelected] = useState<string>("");
  // The selected team's tenant: a name alone does not identify a row in an
  // administrator's list, where two tenants may each have a team of that name.
  const [selectedTenant, setSelectedTenant] = useState<string>("");
  const ownTenant = ownTenantOf(usePrincipal());
  const [creating, setCreating] = useState(false);
  const [err, setErr] = useState<string>("");
  const [loading, setLoading] = useState(false);

  // Editor.
  const [editorText, setEditorText] = useState<string>("");
  // The stored definition the editor was loaded from: what a fork's graph is
  // compared with, so walk hooks, variables or a team's own definitions the
  // operator removed are sent as clears.
  const [loadedDef, setLoadedDef] = useState<unknown>(undefined);
  const [createName, setCreateName] = useState<string>("");
  const [editorErr, setEditorErr] = useState<string>("");
  // Why the editor's text does not parse, or null. In YAML mode `editorText`
  // keeps the last value that did, so a save must not go ahead on it.
  const [textError, setTextError] = useState<ParseError | null>(null);
  const [loadingDef, setLoadingDef] = useState(false);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);
  // The Run dialog (start a walk from the team's input form).
  const [runOpen, setRunOpen] = useState(false);
  // Check: what a save of the editor's text would run into, without saving.
  // Cleared on any edit — a result about other text would mislead.
  const [checking, setChecking] = useState(false);
  const [checkResult, setCheckResult] = useState<TeamDraftVerification | null>(null);
  useEffect(() => {
    setCheckResult(null);
  }, [editorText, creating, selected]);

  // Diagram.
  const [highlight, setHighlight] = useState<string>("");
  const [diagramSource, setDiagramSource] = useState<DiagramSource>(null);
  const [diagram, setDiagram] = useState<TeamDiagram | null>(null);
  const [diagErr, setDiagErr] = useState<string>("");

  // The team list's filter, folded tenant sections and collapsed state.
  const [filter, setFilter] = useState("");
  const [closedTenants, setClosedTenants] = useState<ReadonlySet<string>>(new Set());
  const toggleTenant = (tn: string) =>
    setClosedTenants((cur) => {
      const n = new Set(cur);
      if (n.has(tn)) n.delete(tn);
      else n.add(tn);
      return n;
    });
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.teams.collapsed.tree");

  // Rendered diagram (mermaid → SVG), theme-aware, with a source toggle.
  const { theme } = useTheme();
  const [showSource, setShowSource] = useState(false);

  const fetchTeams = useCallback(async () => {
    setLoading(true);
    setErr("");
    try {
      const resp = await listTeams();
      setTeams(resp.names ?? []);
    } catch (e) {
      setErr(msg(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void fetchTeams();
  }, [fetchTeams]);

  // Load a def's editable JSON into the editor (canonical, pretty-printed).
  const loadDefIntoEditor = useCallback(async (defId: string) => {
    setLoadingDef(true);
    setEditorErr("");
    try {
      const detail = await getTeamDef(defId);
      // `definition` is a json.RawMessage on the server → it arrives INLINED as
      // an object; only parse if it came back as a JSON string.
      const raw = detail.definition;
      const obj = typeof raw === "string" ? JSON.parse(raw) : raw;
      setLoadedDef(obj);
      setEditorText(pretty(obj));
    } catch (e) {
      setLoadedDef(undefined);
      setEditorText("");
      setEditorErr("Failed to load definition: " + msg(e));
    } finally {
      setLoadingDef(false);
    }
  }, []);

  // Select a stored team → load its definition + render its stored diagram.
  const selectTeam = useCallback(
    (t: TeamNameSummary) => {
      setCreating(false);
      setSelected(t.name);
      setSelectedTenant(teamTenantOf(t));
      setEditorErr("");
      setDiagErr("");
      setHighlight("");
      if (t.active_def_id) {
        setDiagramSource({ kind: "stored", name: t.name, defId: t.active_def_id });
        void loadDefIntoEditor(t.active_def_id);
      } else {
        setDiagramSource(null);
        setDiagram(null);
        setEditorText("");
        setEditorErr("This team has no active version to edit.");
      }
    },
    [loadDefIntoEditor],
  );

  // Render whichever source is current (stored or preview), applying highlight.
  // A stored miss / an invalid preview both surface in the diagram pane; a
  // JSON-syntax error is caught earlier (editor pane) before we get here.
  useEffect(() => {
    if (!diagramSource) {
      setDiagram(null);
      return;
    }
    let cancelled = false;
    setDiagErr("");
    void (async () => {
      try {
        const hl = highlight || undefined;
        const d =
          diagramSource.kind === "stored"
            ? await renderTeamDiagram(diagramSource, hl)
            : await previewTeamDiagram(diagramSource.name, diagramSource.overlay, hl);
        if (!cancelled) setDiagram(d);
      } catch (e) {
        if (!cancelled) {
          setDiagram(null);
          setDiagErr(msg(e));
        }
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [diagramSource, highlight]);

  // Render the Mermaid source to an SVG in-page; on failure the pane falls
  // back to the source view.
  const { svg, renderErr } = useMermaidSvg(diagram?.diagram, theme, "team-mmd");

  function startCreate() {
    setCreating(true);
    setSelected("");
    setCreateName("");
    setEditorText(pretty(BLANK_OVERLAY));
    setEditorErr("");
    setDiagErr("");
    setHighlight("");
    setDiagramSource(null); // EMPTY diagram until the first refresh.
    setDiagram(null);
  }

  function cancelCreate() {
    setCreating(false);
    setSelected("");
    setEditorText("");
    setEditorErr("");
    setDiagramSource(null);
    setDiagram(null);
  }

  function applyTemplate(key: string) {
    const t = TEAM_TEMPLATES.find((x) => x.key === key);
    setEditorText(pretty(t ? t.overlay : BLANK_OVERLAY));
    if (t && !createName) setCreateName(t.name);
  }

  // Parse the editor text as JSON; on failure set the editor error and return
  // undefined. The server does the graph syntax check (dry-run / create / fork).
  function parseEditor(): unknown | undefined {
    if (textError) {
      setEditorErr(`Fix the editor text first — line ${textError.line}, column ${textError.column}: ${textError.message}`);
      return undefined;
    }
    try {
      return JSON.parse(editorText);
    } catch (e) {
      setEditorErr("Not valid JSON: " + msg(e));
      return undefined;
    }
  }

  function onRefresh() {
    setEditorErr("");
    const parsed = parseEditor();
    if (parsed === undefined) return;
    const name = creating ? createName.trim() || "team" : selected;
    setDiagramSource({ kind: "preview", name, overlay: parsed });
  }

  async function onSave() {
    setEditorErr("");
    const parsed = parseEditor();
    if (parsed === undefined) return;
    setSaving(true);
    try {
      const res = await forkTeam(selected, forkOverlayFor(loadedDef, parsed));
      await fetchTeams();
      await loadDefIntoEditor(res.def_id);
      // The new version is stamped with the caller's tenant (a shared team's
      // saves land there as a copy), so that is the row now being edited.
      setSelectedTenant(ownTenant);
      setDiagramSource({ kind: "stored", name: selected, defId: res.def_id });
    } catch (e) {
      // The server 422s an invalid graph with the reason.
      setEditorErr(msg(e));
    } finally {
      setSaving(false);
    }
  }

  // onCheck asks the server what Save (or Create) would make of the editor's
  // text: the same overlay, judged by the same checks, nothing written.
  async function onCheck() {
    setEditorErr("");
    const parsed = parseEditor();
    if (parsed === undefined) return;
    if (creating && !createName.trim()) {
      setEditorErr("Name is required.");
      return;
    }
    setChecking(true);
    try {
      setCheckResult(
        creating
          ? await verifyTeamDraft(createName.trim(), parsed, "create")
          : await verifyTeamDraft(selected, forkOverlayFor(loadedDef, parsed), "fork"),
      );
    } catch (e) {
      setEditorErr("Check failed: " + msg(e));
    } finally {
      setChecking(false);
    }
  }

  async function onDelete() {
    if (!selected) return;
    if (!window.confirm(`Delete team "${selected}"? This removes all its versions and cannot be undone.`)) {
      return;
    }
    setEditorErr("");
    setDeleting(true);
    try {
      await deleteTeam(selected);
      await fetchTeams();
      // Clear the workspace — the team is gone.
      setSelected("");
      setEditorText("");
      setDiagramSource(null);
      setDiagram(null);
    } catch (e) {
      setEditorErr("Delete failed: " + msg(e));
    } finally {
      setDeleting(false);
    }
  }

  async function onCreate() {
    setEditorErr("");
    if (!createName.trim()) {
      setEditorErr("Name is required.");
      return;
    }
    const parsed = parseEditor();
    if (parsed === undefined) return;
    setSaving(true);
    try {
      const res = await createTeam(createName.trim(), parsed);
      await fetchTeams();
      setCreating(false);
      setSelected(res.name);
      setSelectedTenant(ownTenant);
      await loadDefIntoEditor(res.def_id);
      setDiagramSource({ kind: "stored", name: res.name, defId: res.def_id });
    } catch (e) {
      setEditorErr(msg(e));
    } finally {
      setSaving(false);
    }
  }

  const active = selected || creating;
  const selectedTeam = creating ? undefined : teams.find((t) => sameTeam(t, selected, selectedTenant));
  // What the by-name ops can do to the selected team. A team being created is
  // the caller's own.
  // A team the server's configuration holds, seen from its own tenant: the
  // server refuses every edit of it, so it opens read-only (RFC GS).
  const configOwned = !creating && selectedTenant === ownTenant && selectedTeam?.active_source === "config";
  const reach = teamReach(creating ? ownTenant : selectedTenant, ownTenant, {
    name: selected,
    fromConfig: !creating && selectedTeam?.active_source === "config",
    ownHasName: !creating && selectedTenant !== ownTenant && teams.some((t) => sameTeam(t, selected, ownTenant)),
  });

  // ---- Editor column (the inner Splitter's left) ----
  const editorPane = (
    <div className="teams-editor-col">
      {creating && (
        <div className="teams-create-row">
          <input
            value={createName}
            onChange={(e) => setCreateName(e.target.value)}
            placeholder="team name (e.g. sdlc)"
            aria-label="Team name"
          />
          <select defaultValue="" onChange={(e) => applyTemplate(e.target.value)} aria-label="Start from a template">
            <option value="">Template…</option>
            {TEAM_TEMPLATES.map((t) => (
              <option key={t.key} value={t.key}>
                {t.label}
              </option>
            ))}
          </select>
        </div>
      )}

      <Suspense
        fallback={
          <textarea
            value={editorText}
            onChange={(e) => setEditorText(e.target.value)}
            spellCheck={false}
            readOnly={configOwned}
            aria-label="Team definition"
            className="teams-editor-plain"
          />
        }
      >
        <StructuredEditor
          className="teams-structured-editor"
          value={editorText}
          onChange={setEditorText}
          defaultFormat="yaml"
          storageKey="loomcycle.teams.editor"
          onParseError={setTextError}
          readOnly={loadingDef || configOwned}
          ariaLabel="Team definition"
          placeholder="Team graph — entry / states / transitions"
        />
      </Suspense>

      <TeamHooksPanel editorText={editorText} setEditorText={setEditorText} disabled={saving || loadingDef || configOwned} />
      <TeamOwnDefinitionsPanel
        editorText={editorText}
        setEditorText={setEditorText}
        team={creating ? createName.trim() || "team" : selected}
        tenant={creating ? ownTenant : selectedTenant}
        disabled={saving || loadingDef || configOwned}
      />
    </div>
  );

  // ---- Diagram column (the inner Splitter's right) ----
  const diagramPane = (
    <div className="teams-diagram-col">
      <div className="teams-diagram-head">
        <span className="console-section-label">diagram</span>
        <label className="teams-highlight">
          highlight state
          <input value={highlight} onChange={(e) => setHighlight(e.target.value)} placeholder="(state id)" />
        </label>
        <button type="button" className="console-btn" onClick={onRefresh} disabled={saving || loadingDef} title="Render the editor's unsaved graph">
          Refresh
        </button>
      </div>
      {diagErr && <div className="settings-error teams-pre">{diagErr}</div>}
      {renderErr && <div className="settings-error">Diagram render failed: {renderErr}</div>}
      <div className="teams-diagram-box">
        {!diagram && !diagErr && (
          <p className="settings-help">
            {creating ? "Edit the graph, then Refresh to preview." : "Refresh to preview your edits."}
          </p>
        )}
        {diagram && svg && (
          <div
            // The rendered SVG. dangerouslySetInnerHTML is safe here
            // (double-sanitized): the source is server-generated + mmSanitize'd
            // (render.go strips newlines/-->/%% from ids/labels) and we render
            // with securityLevel:"strict" (mermaid's bundled DOMPurify).
            className="teams-diagram-svg"
            dangerouslySetInnerHTML={{ __html: svg }}
          />
        )}
        {diagram && (
          <div className="teams-diagram-source">
            <button type="button" className="console-btn" onClick={() => setShowSource((v) => !v)}>
              {showSource ? "Hide source" : "View source"}
            </button>
            {(showSource || (!svg && !renderErr)) && <pre>{diagram.diagram}</pre>}
          </div>
        )}
      </div>
    </div>
  );

  // The team list: one line per team, grouped by tenant when the list holds more
  // than one (an administrator's view).
  const q = filter.trim().toLowerCase();
  const shown = teams.filter((t) => q === "" || t.name.toLowerCase().includes(q));
  const tenants = [...new Set(teams.map((t) => teamTenantOf(t)))].sort();
  const grouped = tenants.length > 1;
  const teamRow = (t: TeamNameSummary, depth: number) => {
    const tenant = teamTenantOf(t);
    const isSel = !creating && sameTeam(t, selected, selectedTenant);
    return (
      <TreeItem
        key={`${tenant}/${t.name}`}
        depth={depth}
        expandable={false}
        expanded={false}
        onToggle={() => {}}
        selected={isSel}
        onSelect={() => selectTeam(t)}
        tabbable={isSel}
        name={t.name}
        title={`${t.name} — v${t.latest_version}, ${t.version_count} version${t.version_count === 1 ? "" : "s"}${tenant ? ` · ${tenant}` : ""}`}
        marks={
          <span className="etree-marks">
            {t.active_source === "config" && <span className="console-mark">config</span>}
            {t.active_retired && <span className="console-mark console-mark-warn">retired</span>}
            {!t.active_def_id && <span className="console-mark console-mark-warn">no active</span>}
          </span>
        }
        count={<span className="etree-count">v{t.latest_version}</span>}
      />
    );
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {teams.length} team{teams.length === 1 ? "" : "s"}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void fetchTeams()}
            disabled={loading}
            title="Reload the teams"
            aria-label="Reload the teams"
          >
            ↻
          </button>
          <button type="button" className="console-btn console-primary" onClick={startCreate} disabled={creating} title="Create a team">
            + New
          </button>
          <CollapseButton label="team list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input type="search" placeholder="filter by name…" aria-label="Filter teams by name" value={filter} onChange={(e) => setFilter(e.target.value)} />
      </div>
      <div className="console-tree-box">
        {teams.length === 0 && !loading ? (
          <p className="console-tree-note">
            no teams yet — + New (try a starter template), or ask the team/assistant agent
          </p>
        ) : (
          <ul className="etree" role="tree" aria-label="Teams" onKeyDown={treeKeyDown}>
            {grouped
              ? tenants.map((tn) => {
                  const rows = shown.filter((t) => teamTenantOf(t) === tn);
                  if (rows.length === 0) return null;
                  return (
                    <TreeItem
                      key={`t:${tn}`}
                      depth={0}
                      className="onto-section"
                      expandable
                      expanded={q !== "" || !closedTenants.has(tn)}
                      onToggle={() => toggleTenant(tn)}
                      selected={false}
                      onSelect={() => toggleTenant(tn)}
                      tabbable={false}
                      name={tn === ownTenant ? `${tn || "shared"} (yours)` : tn || "shared"}
                      count={<span className="etree-count">{rows.length}</span>}
                    >
                      {rows.map((t) => teamRow(t, 1))}
                    </TreeItem>
                  );
                })
              : shown.map((t) => teamRow(t, 0))}
          </ul>
        )}
        {q !== "" && teams.length > 0 && shown.length === 0 && (
          <p className="console-tree-note" role="status">
            nothing matches the filter
          </p>
        )}
      </div>
    </div>
  );

  const detail = active ? (
    <div className="console-detail">
      <DetailHeader
        crumbs={
          creating
            ? [{ label: "Teams", onClick: cancelCreate }, { label: createName.trim() || "new team" }]
            : [...(grouped ? [{ label: selectedTenant || "shared" }] : []), { label: selected }]
        }
        actions={
          <>
            <button
              type="button"
              onClick={() => void onCheck()}
              disabled={saving || loadingDef || checking || (!creating && !reach.save)}
              title={!creating && !reach.save ? reach.notice : "Run every check a save would, and list every problem — nothing is saved"}
            >
              {checking ? "Checking…" : "Check"}
            </button>
            {creating ? (
              <>
                <button type="button" className="console-primary" onClick={() => void onCreate()} disabled={saving}>
                  {saving ? "Creating…" : "Create"}
                </button>
                <button type="button" onClick={cancelCreate} disabled={saving}>
                  Cancel
                </button>
              </>
            ) : (
              <>
                <button
                  type="button"
                  className="console-primary"
                  onClick={() => void onSave()}
                  disabled={saving || loadingDef || !reach.save}
                  title={reach.save ? "Fork a new version from the editor's graph and make it active" : reach.notice}
                >
                  {saving ? "Saving…" : "Save new version"}
                </button>
                <button
                  type="button"
                  onClick={() => setRunOpen(true)}
                  disabled={saving || deleting || !selectedTeam?.active_def_id || !reach.run}
                  title={reach.run ? "Start a walk of this team's active version from its input form" : reach.notice}
                >
                  Run…
                </button>
                <button
                  type="button"
                  className="danger"
                  onClick={() => void onDelete()}
                  disabled={saving || deleting || loadingDef || !reach.del}
                  title={reach.del ? "Delete this team (all versions)" : reach.notice}
                >
                  {deleting ? "Deleting…" : "Delete"}
                </button>
              </>
            )}
          </>
        }
      />
      {(reach.notice || editorErr || checkResult || (!creating && selectedTeam)) && (
        <div className="teams-notes">
          {!creating && selectedTeam && (
            <div className="teams-summary">
              <span className="console-mark">v{selectedTeam.latest_version}</span>
              <span className="console-mark">
                {selectedTeam.version_count} version{selectedTeam.version_count === 1 ? "" : "s"}
              </span>
              {selectedTeam.active_source === "config" && <span className="console-mark">from config</span>}
              {selectedTeam.active_retired && <span className="console-mark console-mark-warn">active version retired</span>}
              {selectedTeam.last_updated && (
                <span className="console-mark">updated {new Date(selectedTeam.last_updated).toLocaleString()}</span>
              )}
            </div>
          )}
          {reach.notice && <p className="settings-help">{reach.notice}</p>}
          {editorErr && <div className="settings-error teams-pre">{editorErr}</div>}
          {checkResult && <TeamCheckPanel result={checkResult} onClose={() => setCheckResult(null)} />}
        </div>
      )}
      <div className="teams-work">
        <Splitter defaultLeftWidth={460} minLeftWidth={300} minRightWidth={280} storageKey="loomcycle.split.teams.editor">
          {editorPane}
          {diagramPane}
        </Splitter>
      </div>
    </div>
  ) : (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: "Teams" }]}
        actions={
          <button type="button" className="console-primary" onClick={startCreate}>
            + New team
          </button>
        }
      />
      <div className="console-detail-body">
        <p className="settings-help">
          Agent-team workflows. Select a team to edit its graph and preview the state-machine diagram: Refresh
          renders your unsaved edits, Check lists what a save would run into, Save forks a new version, Run starts a
          walk from the team&rsquo;s input form.
        </p>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Teams</h2>
        <span className="settings-muted">agent-team workflows — a graph of states, each run by an agent</span>
      </div>
      {err && <div className="settings-error">Failed to load teams: {err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={260}
        minLeftWidth={200}
        minRightWidth={600}
        storageKey="loomcycle.split.teams"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="team list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
      {runOpen && selectedTeam && <TeamRunModal team={selectedTeam} onClose={() => setRunOpen(false)} />}
    </div>
  );
}

// TeamHooksPanel edits the hooks in the graph JSON without hand-writing them:
// the walk's own (run_end, fired when the walk ends) and each run-starting
// state's, added to every run that state starts. It reads and rewrites the
// editor text, so the JSON stays the one source of truth; while the text does
// not parse, the panel says so rather than guessing.
function TeamHooksPanel({
  editorText, setEditorText, disabled,
}: {
  editorText: string;
  setEditorText: (s: string) => void;
  disabled: boolean;
}) {
  const [target, setTarget] = useState<string>(WALK);
  const [hookNames, setHookNames] = useState<string[]>([]);
  useEffect(() => {
    let cancelled = false;
    listHookDefNames().then(
      (r) => { if (!cancelled) setHookNames([...new Set((r.names ?? []).map((n) => n.name))]); },
      () => {},
    );
    return () => { cancelled = true; };
  }, []);

  const parsed = useMemo<{ ok: true; def: unknown } | { ok: false }>(() => {
    try {
      return { ok: true, def: JSON.parse(editorText) };
    } catch {
      return { ok: false };
    }
  }, [editorText]);

  if (editorText.trim() === "") return null;
  const targets = parsed.ok ? hookTargets(parsed.def) : [];
  const at = targets.some((t) => t.id === target) ? target : WALK;
  const current = parsed.ok ? readTeamHooks(parsed.def, at) : {};
  const write = (key: "hooks" | "tool_hooks", v: unknown) => {
    if (!parsed.ok) return;
    setEditorText(pretty(writeTeamHooks(parsed.def, at, key, v)));
  };

  return (
    <details style={{ flex: "0 0 auto", maxHeight: "45%", overflow: "auto" }}>
      <summary style={{ cursor: "pointer", fontSize: "0.9em" }}>Hooks</summary>
      {!parsed.ok ? (
        <p style={{ fontSize: "0.85em", opacity: 0.8 }}>Fix the JSON above to edit hooks here.</p>
      ) : (
        <div className="loomcycle-def-fields" style={{ display: "flex", flexDirection: "column", gap: "0.5rem", marginTop: "0.4rem" }}>
          <label style={{ fontSize: "0.85em" }}>
            attach to{" "}
            <select value={at} onChange={(e) => setTarget(e.target.value)} disabled={disabled}>
              {targets.map((t) => (
                <option key={t.id} value={t.id}>{t.label}</option>
              ))}
            </select>
          </label>
          <p style={{ fontSize: "0.8em", opacity: 0.8, margin: 0 }}>
            {at === WALK
              ? "Fired when the walk ends, whatever its outcome."
              : "Added to every run this state starts, outside that agent's own hooks: its gates still decide last on a tool call. They can add checks, never remove one."}
          </p>
          <HookEventsControl
            value={current.hooks}
            events={at === WALK ? ["run_end"] : AGENT_HOOK_EVENTS}
            hookNames={hookNames}
            disabled={disabled}
            onChange={(v) => write("hooks", v)}
          />
          {at !== WALK && (
            <>
              <strong style={{ fontSize: "0.85em" }}>Tool hooks</strong>
              <ToolHooksControl value={current.tool_hooks} hookNames={hookNames} disabled={disabled}
                onChange={(v) => write("tool_hooks", v)} />
            </>
          )}
        </div>
      )}
    </details>
  );
}
