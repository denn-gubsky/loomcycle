import { useEffect, useMemo, useState } from "react";
import { useFormat, type TFunction } from "@loomcycle/i18n";
import type { DefRow, LibraryEntry } from "../types";
import type { en } from "../i18n/en";
import { useLibT } from "../i18n/text";
import { useLibraryData } from "../lib/dataLayer";
import { useErrorText } from "../lib/errorText";
import Splitter from "./Splitter";
import LineageTree, { buildLineageTree } from "./LineageTree";
import { contextWindowLabel } from "../lib/contextWindow";
import { buildNameTree, foldersOf, type NameNode } from "../lib/nameTree";
import { DetailHeader, MetaGrid, TreeItem, treeKeyDown } from "./console";

// LineagePanel is the shared shape that backs each Library sub-tab
// (Agents / Skills / MCP Servers / Hooks), laid out as the loomcycle Web UI's
// two-pane console: the names on the left as a prefix tree (chat/ › high), one
// line each; the selected entry on the right with its actions in the header
// (Edit, Clone, Promote, Retire — on the version shown), that version's
// definition, and its versions to pick from.
//
// v0.9.x Library v2: each entry can be source=static-only,
// dynamic-only, or both. Static-only entries appear as a synthetic
// v0 row in the tree (def_id="static:<name>") so the same LineageTree
// component renders them uniformly with substrate-backed rows.
//
// Polling cadence: entry list refresh is owned by the parent
// (Library calls listAgents / listSkills / etc.); version lineage
// refreshes on selection change via the injected data layer.

// The substrate kinds the Library browses; each has its own texts (the list's
// name, its empty states, the "+ New" tooltip) under tree.<kind>.*.
export type LineageKind = "agentdef" | "skilldef" | "mcpserverdef" | "hookdef";

export interface LineagePanelProps {
  // Substrate kind used in the listDefVersionsByName data call and to pick
  // the kind's texts.
  kind: LineageKind;
  // Unified entries — fetched by the parent so the polling
  // strategy stays uniform with other admin pages.
  entries: LibraryEntry[];
  // Storage key for the Splitter's persisted width (per sub-tab so
  // the operator can size them independently).
  splitterStorageKey: string;
  // Kind-specific renderer for the version's Definition JSON shape.
  // Used by Agents (system_prompt + tools) / Skills (body) /
  // MCP Servers (url + headers + discovered_tools).
  renderDefinition: (row: DefRow) => React.ReactNode;
  // v0.10.4 — admin mutation callbacks. When wired, the right pane
  // gains a "+ New" CTA and rows gain Edit / Retire / Promote
  // buttons. Optional — backward compat for any future callsite
  // that wants the panel read-only.
  onCreateNew?: () => void;
  onEditRow?: (row: DefRow) => void;
  onCloneRow?: (row: DefRow) => void;
  onRetireRow?: (row: DefRow) => void;
  onPromoteRow?: (row: DefRow) => void;
  // v0.10.4 — MCP-only "Rediscover tools" button in the header.
  // Optional + only wired by Library for the mcp-servers tab.
  // The callback receives the currently-selected entry's name so the
  // caller doesn't have to re-derive it.
  onRediscover?: (name: string) => void;
  // RFC AU — "Import" CTA beside "+ New" (skills + mcp-servers tabs).
  // Opens the Claude Code import flow. Optional.
  onImport?: () => void;
  // Optional host error sink — called when the version-lineage load
  // fails (in addition to the inline error banner).
  onError?: (e: unknown) => void;
  // Initial state of the "Hide retired" toggle (default false). Library sets it
  // true for the agents tab so retired/inactive lineage versions are hidden by
  // default; still user-toggleable.
  defaultHideRetired?: boolean;
}

export default function LineagePanel({
  kind,
  entries,
  splitterStorageKey,
  renderDefinition,
  onCreateNew,
  onEditRow,
  onCloneRow,
  onRetireRow,
  onPromoteRow,
  onRediscover,
  onImport,
  onError,
  defaultHideRetired,
}: LineagePanelProps) {
  const data = useLibraryData();
  const errorText = useErrorText();
  const t = useLibT();
  const f = useFormat();
  const kindLabel = t(`tree.${kind}.label` as const);
  const [selectedName, setSelectedName] = useState<string>(() =>
    entries.length > 0 ? entries[0]!.name : "",
  );

  // List controls (per-tab: each sub-tab renders its own LineagePanel, so the
  // filter/type/hide-retired state is naturally independent per tab).
  const [filterText, setFilterText] = useState("");
  const [typeFilter, setTypeFilter] = useState<TypeFilter>("all");
  const [hideRetired, setHideRetired] = useState(!!defaultHideRetired);

  // The entries the tree draws = entries ∘ name-filter ∘ type-filter ∘
  // hide-retired; the tree orders them by name. Memoised so selecting a row
  // doesn't re-run the chain; the detail pane keeps showing a selected entry even
  // when a filter hides it from the list (selectedEntry reads full entries).
  const visibleEntries = useMemo(
    () =>
      entries.filter((e) => {
        if (!nameMatches(e.name, filterText)) return false;
        if (typeFilter === "dynamic" && !e.in_substrate) return false;
        if (typeFilter === "static" && !e.in_static) return false;
        if (hideRetired && entryRetired(e)) return false;
        return true;
      }),
    [entries, filterText, typeFilter, hideRetired],
  );
  const [versions, setVersions] = useState<DefRow[]>([]);
  const [versionsErr, setVersionsErr] = useState<string | null>(null);
  const [versionsLoading, setVersionsLoading] = useState(false);
  const [selectedDefID, setSelectedDefID] = useState<string>("");

  const selectedEntry = useMemo(
    () => entries.find((e) => e.name === selectedName),
    [entries, selectedName],
  );

  // When the entries list updates and the currently-selected name is
  // gone (renamed / retired tree), fall back to the first available.
  useEffect(() => {
    if (selectedName && entries.find((e) => e.name === selectedName)) return;
    setSelectedName(entries.length > 0 ? entries[0]!.name : "");
  }, [entries, selectedName]);

  // Fetch the lineage for the selected entry.
  // - Static-only: synthesize a single v0 pseudo-row from
  //   entry.static_definition. Skip the network call entirely.
  // - dynamic-only / both: fetch the substrate lineage chain.
  useEffect(() => {
    if (!selectedName || !selectedEntry) {
      setVersions([]);
      setSelectedDefID("");
      return;
    }
    // The static base is shown as a synthetic "v0" row (def_id
    // "static:<name>") built from the entry's static_definition. We surface it
    // whenever the entry HAS a static base — not only when there are zero
    // dynamic versions — so it stays visible + fork-from-able, and (when no
    // dynamic version is active) it's the definition runs actually resolve to.
    // Without this, once any dynamic version exists (even all-retired / no
    // active pointer) the static base was buried and couldn't be edited/forked.
    const staticRow: DefRow | null = selectedEntry.in_static
      ? {
          def_id: `static:${selectedEntry.name}`,
          name: selectedEntry.name,
          version: 0,
          created_at: "",
          definition: selectedEntry.static_definition,
        }
      : null;

    if (!selectedEntry.in_substrate) {
      // Static-only — no network; the static row is the whole lineage.
      setVersions(staticRow ? [staticRow] : []);
      setSelectedDefID(staticRow?.def_id ?? "");
      setVersionsLoading(false);
      setVersionsErr(null);
      return;
    }
    let cancelled = false;
    setVersionsLoading(true);
    setVersionsErr(null);
    data
      .listDefVersionsByName(kind, selectedName)
      .then((r) => {
        if (cancelled) return;
        const dynVersions = r.versions ?? [];
        // Surface the static base alongside the dynamic lineage.
        setVersions(staticRow ? [staticRow, ...dynVersions] : dynVersions);
        setVersionsLoading(false);
        // Pre-select the EFFECTIVE definition — what a run resolves to: the
        // promoted dynamic version if one is active, else the static base
        // (runtime falls through to it when no dynamic is active), else the
        // newest dynamic row.
        if (selectedEntry.active_def_id) {
          setSelectedDefID(selectedEntry.active_def_id);
        } else if (staticRow) {
          setSelectedDefID(staticRow.def_id);
        } else if (dynVersions.length > 0) {
          const top = [...dynVersions].sort((a, b) => b.version - a.version)[0]!;
          setSelectedDefID(top.def_id);
        } else {
          setSelectedDefID("");
        }
      })
      .catch((e: unknown) => {
        if (cancelled) return;
        setVersionsErr(errorText(e));
        setVersionsLoading(false);
        onError?.(e);
      });
    return () => {
      cancelled = true;
    };
  }, [data, kind, selectedName, selectedEntry, onError, errorText]);

  const tree = useMemo(() => buildLineageTree(versions), [versions]);
  const activeDefID = selectedEntry?.active_def_id ?? "";
  // When NO dynamic version is active, the static base is the definition a run
  // resolves to — flag it "effective" in the tree. (When a dynamic version is
  // active, activeDefID already badges it "active ★".)
  const effectiveDefID =
    selectedEntry && !activeDefID && selectedEntry.in_static
      ? `static:${selectedEntry.name}`
      : "";

  // The prefix tree of the names the filters keep; the folders above the selected
  // name start open, and a filter opens every folder it finds something in.
  const nameTree = useMemo(() => buildNameTree(visibleEntries), [visibleEntries]);
  const [openFolders, setOpenFolders] = useState<ReadonlySet<string>>(() => new Set(foldersOf(selectedName)));
  useEffect(() => {
    if (!selectedName) return;
    setOpenFolders((cur) => {
      const want = foldersOf(selectedName).filter((f) => !cur.has(f));
      return want.length === 0 ? cur : new Set([...cur, ...want]);
    });
  }, [selectedName]);
  const filtering = filterText.trim() !== "";
  const toggleFolder = (path: string) =>
    setOpenFolders((cur) => {
      const n = new Set(cur);
      if (n.has(path)) n.delete(path);
      else n.add(path);
      return n;
    });

  const renderNodes = (nodes: NameNode[], depth: number): React.ReactNode[] =>
    nodes.map((n) => {
      if (n.kind === "folder") {
        return (
          <TreeItem
            key={`f:${n.path}`}
            depth={depth}
            className="lib-folder"
            expandable
            expanded={filtering || openFolders.has(n.path)}
            onToggle={() => toggleFolder(n.path)}
            selected={false}
            onSelect={() => toggleFolder(n.path)}
            tabbable={false}
            name={`${n.label}/`}
            title={n.path}
            count={<span className="etree-count">{n.count}</span>}
          >
            {renderNodes(n.children, depth + 1)}
          </TreeItem>
        );
      }
      const e = n.entry;
      const isSel = e.name === selectedName;
      return (
        <TreeItem
          key={`e:${e.name}`}
          depth={depth}
          expandable={false}
          expanded={false}
          onToggle={() => {}}
          selected={isSel}
          onSelect={() => setSelectedName(e.name)}
          tabbable={isSel}
          name={n.label}
          title={`${e.name} — ${entryCountLabel(e, t)}${contextWindowLabel(e.context_window) ? ` · ${t("tree.entryContext", { size: contextWindowLabel(e.context_window)! })}` : ""}`}
          marks={<EntryMarks e={e} />}
          count={
            e.in_substrate && e.active_def_id && !e.active_retired ? (
              <span className="etree-count">v{e.latest_version ?? "?"}</span>
            ) : undefined
          }
        />
      );
    });

  // The version the detail shows: the one picked in the versions list, else the
  // effective one chosen when the lineage loaded.
  const shown = versions.find((v) => v.def_id === selectedDefID);
  const shownStatic = !!shown && shown.version === 0 && shown.def_id.startsWith("static:");
  const shownActive = !!shown && shown.def_id === activeDefID;
  const folderCrumbs = foldersOf(selectedName).map((f) => ({ label: f.slice(0, -1).split("/").pop()! + "/", title: f }));

  return (
    <Splitter storageKey={splitterStorageKey} defaultLeftWidth={320} minLeftWidth={220} minRightWidth={360}>
      <div className="console-pane lib-left">
        <div className="console-toolbar">
          <div className="console-segmented" role="group" aria-label={t("tree.source")}>
            {(["all", "dynamic", "static"] as const).map((tf) => (
              <button
                key={tf}
                type="button"
                className={typeFilter === tf ? "active" : undefined}
                aria-pressed={typeFilter === tf}
                onClick={() => setTypeFilter(tf)}
                title={t(`tree.${tf}Title` as const)}
              >
                {t(`tree.${tf}` as const)}
              </button>
            ))}
          </div>
          <div className="console-toolbar-actions">
            <label className="lib-check" title={t("tree.hideRetiredTitle")}>
              <input type="checkbox" checked={hideRetired} onChange={(e) => setHideRetired(e.target.checked)} /> {t("tree.hideRetired")}
            </label>
            {onImport && (
              <button type="button" className="console-btn" onClick={onImport} title={t("tree.importTitle")}>
                {t("tree.import")}
              </button>
            )}
            {onCreateNew && (
              <button type="button" className="console-btn console-primary" onClick={onCreateNew} title={t(`tree.${kind}.new` as const)}>
                {t("tree.new")}
              </button>
            )}
          </div>
        </div>
        <div className="console-find" role="search">
          <input
            type="search"
            placeholder={t("tree.filter")}
            value={filterText}
            onChange={(e) => setFilterText(e.target.value)}
            aria-label={t("tree.filterLabel")}
          />
        </div>
        <div className="console-tree-box">
          {entries.length === 0 ? (
            <p className="console-tree-note">
              {t(`tree.${kind}.empty` as const, { route: `POST /v1/_${kind}` })}
            </p>
          ) : visibleEntries.length === 0 ? (
            <p className="console-tree-note">{t(`tree.${kind}.noMatch` as const)}</p>
          ) : (
            <ul className="etree" role="tree" aria-label={kindLabel} onKeyDown={treeKeyDown}>
              {renderNodes(nameTree, 0)}
            </ul>
          )}
        </div>
      </div>
      <div className="console-pane">
        <div className="console-detail">
          <DetailHeader
            crumbs={selectedName ? [...folderCrumbs, { label: selectedName.split("/").pop()!, title: selectedName }] : [{ label: kindLabel }]}
            actions={
              <>
                {onRediscover && selectedName && (
                  <button
                    type="button"
                    onClick={() => onRediscover(selectedName)}
                    title={t("lineage.rediscoverTitle", { name: selectedName })}
                  >
                    {t("lineage.rediscover")}
                  </button>
                )}
                {shown && onEditRow && (
                  <button
                    type="button"
                    className={shownStatic || shownActive ? "console-primary" : undefined}
                    onClick={() => onEditRow(shown)}
                    title={shownStatic ? t("lineage.editStaticTitle") : t("lineage.editTitle")}
                  >
                    {shownStatic ? t("lineage.editStatic") : t("lineage.editVersion", { version: shown.version })}
                  </button>
                )}
                {shown && onCloneRow && (
                  <button
                    type="button"
                    onClick={() => onCloneRow(shown)}
                    title={t("lineage.cloneTitle")}
                  >
                    {t("lineage.clone")}
                  </button>
                )}
                {shown && onPromoteRow && !shownActive && !shownStatic && !shown.retired && (
                  <button type="button" onClick={() => onPromoteRow(shown)} title={t("lineage.promoteTitle")}>
                    {t("lineage.promote")}
                  </button>
                )}
                {shown && onRetireRow && !shownStatic && !shown.retired && (
                  <button
                    type="button"
                    className="danger"
                    onClick={() => onRetireRow(shown)}
                    title={
                      shownActive ? t("lineage.retireActiveTitle") : t("lineage.retireTitle")
                    }
                  >
                    {t("lineage.retire")}
                  </button>
                )}
              </>
            }
          />
          <div className="console-detail-body">
            {versionsErr && <div className="error-banner">{t("lineage.loadFailed", { error: versionsErr })}</div>}
            {!selectedEntry ? (
              <p className="lib-help">
                {entries.length === 0 ? t(`tree.${kind}.none` as const) : t(`tree.${kind}.select` as const)}
              </p>
            ) : (
              <>
                <div className="lib-summary">
                  <EntryMarks e={selectedEntry} all />
                  {contextWindowLabel(selectedEntry.context_window) && (
                    <span
                      className="console-mark"
                      title={t("lineage.contextWindowTitle")}
                    >
                      {t("lineage.contextWindow", { size: contextWindowLabel(selectedEntry.context_window)! })}
                    </span>
                  )}
                  {versionsLoading && <span className="console-mark">{t("lineage.loading")}</span>}
                </div>
                {shown && (
                  <>
                    <div className="lib-shown">
                      <span className="lib-shown-version">{shownStatic ? t("lineage.staticBase") : `v${shown.version}`}</span>
                      {shownActive && <span className="def-chip def-chip-active">{t("lineage.active")}</span>}
                      {shownStatic && !!effectiveDefID && <span className="def-chip def-chip-effective">{t("lineage.effective")}</span>}
                      {shown.retired && <span className="def-chip def-chip-retired">{t("lineage.retired")}</span>}
                    </div>
                    <MetaGrid
                      rows={[
                        ["def_id", shownStatic ? null : <code key="d">{shown.def_id}</code>],
                        [t("lineage.forkedFrom"), shown.parent_def_id ? <code key="p">{shown.parent_def_id}</code> : null],
                        [t("lineage.created"), shown.created_at ? f.dateTime(shown.created_at) : null],
                        [t("lineage.content"), shown.content_sha256 ? <code key="c" title={shown.content_sha256}>{shown.content_sha256.slice(0, 20)}…</code> : null],
                      ]}
                    />
                    <div className="console-section-label">{t("lineage.definition")}</div>
                    <div className="lib-definition">{renderDefinition(shown)}</div>
                  </>
                )}
                {versions.length > 0 && (
                  <>
                    <div className="console-section-label">
                      {t(versions.length > 1 ? "lineage.versionsHeadingSelect" : "lineage.versionsHeading", { count: versions.length })}
                    </div>
                    <LineageTree
                      tree={tree}
                      activeDefID={activeDefID}
                      effectiveDefID={effectiveDefID}
                      selectedDefID={selectedDefID}
                      onSelect={setSelectedDefID}
                    />
                  </>
                )}
              </>
            )}
          </div>
        </div>
      </div>
    </Splitter>
  );
}

// EntryMarks are a list row's marks: where the entry comes from and any problem
// with its active version. `all` adds the version count, for the detail's summary.
function EntryMarks({ e, all }: { e: LibraryEntry; all?: boolean }) {
  const t = useLibT();
  const source = t(e.in_static && e.in_substrate ? "tree.mark.staticDynamic" : e.in_static ? "tree.mark.static" : "tree.mark.dynamic");
  const inactive = e.in_substrate && !e.in_static && !e.active_def_id && e.live_version_count === 0;
  return (
    <span className="etree-marks">
      {(all || e.in_static) && <span className="console-mark">{source}</span>}
      {all && e.in_substrate && <span className="console-mark">{entryCountLabel(e, t)}</span>}
      {e.in_substrate && e.active_retired && <span className="console-mark console-mark-warn">{t("tree.mark.activeRetired")}</span>}
      {inactive && <span className="console-mark console-mark-warn">{t("tree.mark.inactive")}</span>}
      {e.in_substrate && !e.active_def_id && !inactive && <span className="console-mark console-mark-warn">{t("tree.mark.noActive")}</span>}
    </span>
  );
}

type TypeFilter = "all" | "dynamic" | "static";

// nameMatches implements the list filter. A trailing "/" or a "*" makes it a
// PREFIX match (so "doc/" and "doc/*" both mean "names under the doc/ group");
// any other text is a case-insensitive substring match.
function nameMatches(name: string, filter: string): boolean {
  const f = filter.trim().toLowerCase();
  if (!f) return true;
  const n = name.toLowerCase();
  if (f.includes("*")) return n.startsWith(f.slice(0, f.indexOf("*")));
  if (f.endsWith("/")) return n.startsWith(f);
  return n.includes(f);
}

// entryRetired reports whether an entry should be hidden by "Hide retired": its
// active def points at a retired row, OR it's a dynamic-only name whose every
// version is retired (no active pointer, zero live versions) — the reclaimable
// "inactive" state. A static (bundled/yaml) entry is never retired. The
// live_version_count / active_retired fields are populated for agents, skills,
// and mcp-servers by the *ListNames summary queries.
function entryRetired(e: LibraryEntry): boolean {
  if (e.active_retired) return true;
  return (
    e.in_substrate &&
    !e.in_static &&
    !e.active_def_id &&
    (e.live_version_count ?? 0) === 0
  );
}

function entryCountLabel(e: LibraryEntry, t: TFunction<typeof en>): string {
  if (!e.in_substrate) return t("lineage.staticOnly");
  const n = e.version_count;
  const base = t("lineage.versions", { count: n });
  // When some versions are retired, show the live count too so the operator
  // sees how many are still usable (e.g. "3 versions · 1 live").
  if (e.live_version_count !== undefined && e.live_version_count < n) {
    return t("lineage.liveCount", { versions: base, live: e.live_version_count });
  }
  return base;
}
