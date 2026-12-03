import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import type { MemorySearchEntry, MemoryScope, MemorySource } from "../types";
import { useMemoryData } from "../lib/dataLayer";
import { searchHitLabel } from "../lib/searchLabels";
import { keyPath } from "../lib/keyTree";
import Splitter from "./Splitter";
import ChunkDetailPanel from "./ChunkDetailPanel";
import {
  CollapseButton,
  DetailHeader,
  MetaGrid,
  MvIcon,
  PaneRail,
  TreeItem,
  treeKeyDown,
  usePersistedFlag,
  type Crumb,
} from "./Pane";

// SearchPanel — the off-run UNIFIED semantic search (POST /v1/_memory/search), in
// the same two-pane shell as Entries and Facts. One ranked list; each hit is
// labelled by kind (RFC BW): "fact" (a consolidator distilled it), "note" (an
// agent wrote it directly), or "document" (a Document chunk body). A document hit
// opens the shared ChunkDetailPanel (its entity block via get_chunk); a fact/note
// hit shows its key + value and can be opened in the Entries tab.
//
// Search needs an embedder + a vector store. The page asks up front (embed_stats
// rejects when vectors are not configured, as the Entries console reads it) and
// also treats the server's 400 `search_unavailable` as that state, not an error.
export interface SearchPanelProps {
  /** Search scope (agent | user | tenant). Default "user". */
  scope?: MemoryScope;
  /** Default scope_id target. Required for agent/user; ignored for tenant (one
   *  tenant-wide keyspace). Unset → the caller's own subject when it has rows,
   *  else the first subject that does. */
  scopeId?: string;
  /** The "open in Entries" action on a memory hit's detail — deep-link it in the
   *  host (e.g. the k/v console). Unwired = the action isn't offered. */
  onSelectEntry?: (scope: MemoryScope, scopeId: string, key: string) => void;
  /** The "open in Documents" action on a document hit's detail. Unwired = the
   *  action isn't offered. */
  onOpenDocument?: (documentId: string, chunkId: string, scope: MemoryScope) => void;
}

const FALLBACK_SCOPES = ["user", "agent", "tenant"];

// defaultSubject picks the subject a search starts on: the caller's own when
// it is a subject that exists, else the first subject with rows, else the
// first suggestion. A subject that does not exist (an open-mode runtime names
// its caller "default") would only ever search nothing.
export function defaultSubject(
  scope: MemoryScope,
  me: string | undefined,
  withRows: readonly string[],
  suggested: readonly string[],
): string {
  if (scope === "tenant") return "";
  if (me && (withRows.includes(me) || suggested.includes(me))) return me;
  return withRows[0] ?? suggested[0] ?? "";
}

export default function SearchPanel({
  scope: scopeProp = "user",
  scopeId: scopeIdProp = "",
  onSelectEntry,
  onOpenDocument,
}: SearchPanelProps) {
  const data = useMemoryData();
  const [scopes, setScopes] = useState<string[]>(FALLBACK_SCOPES);
  const [query, setQuery] = useState("");
  const [scope, setScope] = useState<MemoryScope>(scopeProp);
  const [scopeId, setScopeId] = useState(scopeIdProp);
  // Once the reader picks or types a subject, the defaults stop moving it.
  const chosen = useRef(scopeIdProp !== "");
  // RFC BW `sources` selector (facts | notes | documents | traces). Empty = every
  // plane EXCEPT traces, which are opt-in by choosing them. A single value never
  // hits the invalid_sources 400 (which only rejects mixing "documents" with just
  // ONE of facts/notes).
  const [source, setSource] = useState("");
  const [results, setResults] = useState<MemorySearchEntry[] | null>(null);
  // The (scope, scope_id, query) the current `results` were fetched under —
  // snapshotted at search time so the detail panel + deep-link use the scope the
  // hits came from, NOT whatever the inputs say now (a hit's chunk_id is
  // scope-partitioned, so inspecting it under a since-changed scope would
  // dead-end on "no chunk").
  const [searched, setSearched] = useState<{ scope: MemoryScope; scopeId: string; query: string } | null>(null);
  const [selected, setSelected] = useState<string>("");
  const [err, setErr] = useState<string | null>(null);
  // null = not known yet.
  const [noEmbedder, setNoEmbedder] = useState<boolean | null>(null);
  const [loading, setLoading] = useState(false);
  const [listHidden, setListHidden] = usePersistedFlag("loomcycle.memory.collapsed.search");
  // A document hit names its chunk, not its document; the chunk read tells us.
  const [docOf, setDocOf] = useState<Record<string, string>>({});
  // Monotonic request token: only the LATEST in-flight search may write results,
  // so a slow earlier search can't overwrite a faster later one.
  const reqRef = useRef(0);

  // Subject suggestions (optional data-layer methods; absent → free text only).
  const [identity, setIdentity] = useState<{ subject: string; tenant: string } | null>(null);
  const [users, setUsers] = useState<string[]>([]);
  const [agents, setAgents] = useState<string[]>([]);
  const [withRows, setWithRows] = useState<string[]>([]);

  useEffect(() => {
    let cancelled = false;
    data
      .listScopes()
      .then((r) => {
        const names = (r.scopes ?? []).map((s) => s.name);
        if (!cancelled && names.length) setScopes(names);
      })
      .catch(() => {});
    data.whoami?.().then((w) => !cancelled && setIdentity(w)).catch(() => {});
    data.listUserIds?.().then((u) => !cancelled && setUsers(u)).catch(() => {});
    data.listAgentNames?.().then((a) => !cancelled && setAgents(a)).catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [data]);

  // Per scope: which subjects hold rows, and whether anything is searchable.
  useEffect(() => {
    let cancelled = false;
    setWithRows([]);
    setNoEmbedder(null);
    if (scope !== "tenant") {
      data
        .listScopeIDs(scope)
        .then((r) => !cancelled && setWithRows((r.scope_ids ?? []).map((s) => s.scope_id)))
        .catch(() => {});
    }
    data
      .embedStats(scope)
      .then(() => !cancelled && setNoEmbedder(false))
      .catch(() => !cancelled && setNoEmbedder(true));
    return () => {
      cancelled = true;
    };
  }, [data, scope]);

  const needsScopeId = scope !== "tenant";
  const suggested = scope === "user" ? users : scope === "agent" ? agents : [];
  const me = scope === "user" ? identity?.subject : undefined;

  useEffect(() => {
    if (!chosen.current) setScopeId(defaultSubject(scope, me, withRows, suggested));
    // suggested is derived from users/agents, which are in the deps.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scope, me, withRows, users, agents]);

  // Subjects with rows first (you first among them), then the rest suggested.
  const subjectOptions = useMemo(() => {
    const all = [...new Set([...(me ? [me] : []), ...withRows, ...suggested])];
    return all.map((v) => ({ value: v, label: v === me ? `${v} (you)` : v }));
  }, [me, withRows, suggested]);

  const pickScope = (s: string) => {
    chosen.current = false;
    setScope(s);
  };

  const runSearch = async () => {
    if (!query.trim() || (needsScopeId && !scopeId.trim()) || noEmbedder) return;
    const token = ++reqRef.current;
    const target = { scope, scopeId: needsScopeId ? scopeId.trim() : "", query: query.trim() };
    setLoading(true);
    setErr(null);
    setSelected("");
    try {
      const resp = await data.search({
        query: target.query,
        scope: target.scope,
        scopeId: target.scopeId,
        // An unknown source is dropped server-side (→ all planes), so the cast
        // is safe: the select offers the valid values, the server validates.
        sources: source ? [source as MemorySource] : undefined,
      });
      if (token !== reqRef.current) return; // a newer search superseded this one
      setResults(resp.entries ?? []);
      setSearched(target);
    } catch (e) {
      if (token !== reqRef.current) return;
      // The embedder-unavailable refusal is a deployment STATE, not a failure.
      if (isSearchUnavailable(e)) {
        setNoEmbedder(true);
        setResults(null);
        setSearched(null);
      } else {
        setErr(e instanceof Error ? e.message : String(e));
      }
    } finally {
      if (token === reqRef.current) setLoading(false);
    }
  };

  const sourceLabel = SOURCE_OPTIONS.find((o) => o.value === source)?.label ?? "all sources";
  const subjectLabel = (s: string, sid: string) => (s === "tenant" ? "tenant-wide" : sid || "—");
  const hit = results?.find((h) => rowId(h) === selected);

  const list = (
    <div className="mv-pane">
      <div className="mv-toolbar">
        <div className="mv-segmented" role="group" aria-label="Scope">
          {scopes.map((s) => (
            <button
              key={s}
              type="button"
              aria-pressed={s === scope}
              className={s === scope ? "active" : undefined}
              onClick={() => pickScope(s)}
              title={`Search the ${s} scope`}
            >
              {s}
            </button>
          ))}
        </div>
        <div className="mv-toolbar-actions">
          <CollapseButton label="search results" onClick={() => setListHidden(true)} />
        </div>
        <div className="mv-toolbar-row">
          <Combobox
            value={scope === "tenant" ? "" : scopeId}
            onChange={(v) => {
              chosen.current = true;
              setScopeId(v);
            }}
            options={subjectOptions}
            placeholder={needsScopeId ? "subject…" : "tenant-wide"}
            disabled={!needsScopeId}
            ariaLabel="Subject"
          />
          <select
            className="mv-select"
            value={source}
            onChange={(e) => setSource(e.target.value)}
            aria-label="Sources"
            title="Which kinds of memory to search"
          >
            {SOURCE_OPTIONS.map((o) => (
              <option key={o.value || "all"} value={o.value}>
                {o.label}
              </option>
            ))}
          </select>
        </div>
      </div>
      <form
        className="mv-find"
        role="search"
        onSubmit={(e) => {
          e.preventDefault();
          void runSearch();
        }}
      >
        <input
          type="search"
          className="mv-find-input"
          placeholder={noEmbedder ? "search is not available" : "search by meaning…"}
          aria-label="Search query"
          value={query}
          disabled={noEmbedder === true}
          onChange={(e) => setQuery(e.target.value)}
        />
        <button
          type="submit"
          className="mv-icon-btn"
          aria-label="Search"
          title="Search"
          disabled={loading || noEmbedder === true || !query.trim() || (needsScopeId && !scopeId.trim())}
        >
          <MvIcon kind="search" />
        </button>
      </form>
      <div className="mv-tree-box">
        {noEmbedder ? (
          <div className="mv-tree-empty">
            Semantic search needs an embedder, and this deployment has none configured, so nothing here is
            searchable.
          </div>
        ) : loading ? (
          <div className="mv-tree-empty">searching…</div>
        ) : results === null ? (
          <div className="mv-tree-empty">
            Searches the {sourceLabel === "all sources" ? "facts, notes and documents" : sourceLabel} of{" "}
            {scope} › {subjectLabel(scope, scopeId)} by meaning.
          </div>
        ) : results.length === 0 ? (
          <div className="mv-tree-empty">No results for “{searched?.query}”.</div>
        ) : (
          <ul className="etree" role="tree" aria-label="Search results" onKeyDown={treeKeyDown}>
            {results.map((h, i) => {
              const id = rowId(h);
              const doc = isDocHit(h);
              return (
                <TreeItem
                  key={id}
                  depth={0}
                  expandable={false}
                  expanded={false}
                  onToggle={() => {}}
                  selected={id === selected}
                  onSelect={() => setSelected(id)}
                  tabbable={id === selected || (!selected && i === 0)}
                  icon={
                    <span role="img" aria-label={doc ? "document chunk" : "memory key"} title={doc ? "document chunk" : `memory key (${h.kind})`}>
                      <MvIcon kind={doc ? "fact" : "key"} />
                    </span>
                  }
                  name={doc ? searchHitLabel(h) : keyPath(h.key).leaf}
                  title={doc ? `${searchHitLabel(h)} (${h.chunk_id ?? h.key})` : h.key}
                  count={
                    <span
                      className="etree-count"
                      aria-label={`score ${h.score.toFixed(3)}`}
                      title={`similarity ${h.score.toFixed(3)} · rank ${h.rank_score.toFixed(3)}`}
                    >
                      {h.score.toFixed(3)}
                    </span>
                  }
                />
              );
            })}
          </ul>
        )}
      </div>
    </div>
  );

  let detail: ReactNode = <div className="mv-empty">Pick a result to inspect it.</div>;
  if (hit && searched) {
    const base: Crumb[] = [
      { label: searched.scope, title: `${searched.scope} scope` },
      { label: subjectLabel(searched.scope, searched.scopeId) },
    ];
    if (isDocHit(hit)) {
      const chunkId = hit.chunk_id!;
      const docId = docOf[chunkId];
      detail = (
        <div className="mv-detail">
          <DetailHeader
            crumbs={[
              ...base,
              ...(hit.document ? [{ label: hit.document }] : []),
              { label: hit.title || hit.document || chunkId, title: chunkId },
            ]}
            actions={
              onOpenDocument && docId ? (
                <button
                  type="button"
                  className="mv-btn"
                  onClick={() => onOpenDocument(docId, chunkId, searched.scope)}
                >
                  Open in Documents
                </button>
              ) : undefined
            }
          />
          {/* Inspect under the scope the SEARCH ran (searched), not the live
              inputs — the chunk_id is scope-partitioned. */}
          <ChunkDetailPanel
            scope={searched.scope}
            scopeId={searched.scopeId || undefined}
            chunkId={chunkId}
            onLoaded={(c) => c.document_id && setDocOf((m) => (m[chunkId] ? m : { ...m, [chunkId]: c.document_id }))}
          />
        </div>
      );
    } else {
      const path = keyPath(hit.key);
      detail = (
        <div className="mv-detail">
          <DetailHeader
            crumbs={[
              ...base,
              ...path.folders.map((f) => ({ label: f.name || "(empty)", title: f.prefix })),
              { label: path.leaf, title: hit.key },
            ]}
            actions={
              onSelectEntry ? (
                <button
                  type="button"
                  className="mv-btn"
                  onClick={() => onSelectEntry(searched.scope, searched.scopeId, hit.key)}
                >
                  Open in Entries
                </button>
              ) : undefined
            }
          />
          <div className="mv-detail-body">
            <MetaGrid
              rows={[
                ["key", <code>{hit.key}</code>],
                ["kind", hit.kind],
                ["similarity", hit.score.toFixed(3)],
                ["rank", hit.rank_score.toFixed(3)],
                [
                  "embedded with",
                  hit.embedded_with ? <code>{`${hit.embedded_with.provider}/${hit.embedded_with.model}`}</code> : null,
                ],
              ]}
            />
            <div className="mv-section-label">value</div>
            <pre className="mv-json">{fmtFullValue(hit.value)}</pre>
          </div>
        </div>
      );
    }
  }

  return (
    <div className="mv-console">
      {err && <div className="err memory-err">{err}</div>}
      <Splitter
        className="mv-split"
        defaultLeftWidth={380}
        minLeftWidth={260}
        minRightWidth={360}
        storageKey="loomcycle.split.search"
        hideLeft={listHidden}
        onHandleDoubleClick={() => setListHidden(true)}
        leftRail={
          <PaneRail
            label="search results"
            count={results ? results.length.toLocaleString("en-US") : undefined}
            countLabel={results ? `${results.length.toLocaleString("en-US")} results` : undefined}
            onExpand={() => setListHidden(false)}
          />
        }
      >
        {list}
        <div className="mv-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function rowId(h: MemorySearchEntry): string {
  return h.kind + ":" + h.key;
}

// A hit is read as a document chunk when it is one and names its chunk; a
// fact or note is a memory key.
function isDocHit(h: MemorySearchEntry): boolean {
  return h.kind === "document" && !!h.chunk_id;
}

// The RFC BW source kinds, plus an explicit "all" (empty selector = every plane).
const SOURCE_OPTIONS: { value: string; label: string }[] = [
  { value: "", label: "all sources" },
  { value: "facts", label: "facts" },
  { value: "notes", label: "notes" },
  { value: "documents", label: "documents" },
  // Raw conversation turns (RFC CI). Only reachable by CHOOSING it: an empty
  // selector means "every plane" and deliberately excludes traces, because they are
  // far more numerous than facts and lexically overlap them by construction — the
  // facts were extracted from them. The label says "said" rather than "traces"
  // because that is the question it answers.
  { value: "traces", label: "what was said (raw turns)" },
];

// Combobox — a VISIBLE dropdown of suggested values that is also free-text
// editable. A bare <datalist> reads as an empty text box (its choices only
// surface on focus, browser-dependent), so this is an explicit combobox: a text
// input + a chevron that opens the list on click, with outside-click / Escape to
// close. Typing passes straight through — a subject with no suggestion can still
// be searched. When `disabled` (tenant scope) it's a plain read-only input.
function Combobox({
  value,
  onChange,
  options,
  placeholder,
  disabled,
  ariaLabel,
}: {
  value: string;
  onChange: (v: string) => void;
  options: { value: string; label: string }[];
  placeholder?: string;
  disabled?: boolean;
  ariaLabel?: string;
}) {
  const [open, setOpen] = useState(false);
  const wrapRef = useRef<HTMLDivElement>(null);
  const canOpen = !disabled && options.length > 0;

  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (wrapRef.current && !wrapRef.current.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", onDown);
    return () => document.removeEventListener("mousedown", onDown);
  }, [open]);

  return (
    <div className="mv-combobox" ref={wrapRef}>
      <input
        type="text"
        className="mv-combobox-input"
        placeholder={placeholder}
        value={value}
        disabled={disabled}
        onChange={(e) => onChange(e.target.value)}
        onFocus={() => canOpen && setOpen(true)}
        onKeyDown={(e) => e.key === "Escape" && setOpen(false)}
        aria-label={ariaLabel}
      />
      {canOpen && (
        <button
          type="button"
          className="mv-combobox-toggle"
          aria-label="show suggestions"
          tabIndex={-1}
          onClick={() => setOpen((o) => !o)}
        >
          ▾
        </button>
      )}
      {open && canOpen && (
        <ul className="mv-combobox-menu" role="listbox" aria-label={ariaLabel}>
          {options.map((o) => (
            <li
              key={o.value || "__default__"}
              role="option"
              aria-selected={value === o.value}
              className={value === o.value ? "on" : ""}
              // onMouseDown + preventDefault so the pick registers before the
              // input's blur would close the menu.
              onMouseDown={(e) => {
                e.preventDefault();
                onChange(o.value);
                setOpen(false);
              }}
            >
              {o.label}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

// isSearchUnavailable detects the server's 400 `search_unavailable` refusal
// (no embedder / no vector index / stale dimension). The client raises it as an
// InvalidArgumentError whose message IS the JSON error body, so a substring
// check on the message is transport-robust without importing the client's error
// classes. `bodyText` is checked too for a custom data layer that surfaces the
// raw body separately.
function isSearchUnavailable(e: unknown): boolean {
  if (typeof e !== "object" || e === null) return false;
  const anyE = e as { message?: unknown; bodyText?: unknown };
  const hay = `${typeof anyE.message === "string" ? anyE.message : ""} ${
    typeof anyE.bodyText === "string" ? anyE.bodyText : ""
  }`;
  return hay.includes("search_unavailable");
}

// fmtFullValue renders a value in FULL for the detail pane — pretty-printed JSON
// for objects, the raw string for strings.
function fmtFullValue(v: unknown): string {
  if (typeof v === "string") return v;
  try {
    return JSON.stringify(v, null, 2) ?? String(v);
  } catch {
    return String(v);
  }
}
