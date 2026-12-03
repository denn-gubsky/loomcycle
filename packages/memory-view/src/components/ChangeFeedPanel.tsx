import { useEffect, useMemo, useState, type KeyboardEvent, type ReactNode } from "react";
import { useMemoryData } from "../lib/dataLayer";
import {
  appendChange,
  describeChange,
  emptyBuffer,
  isDocumentChange,
  matchesFilter,
  CHANGE_BUFFER_CAP,
  CHANGE_FEED_ENV,
  embedderNotice,
  type ChangeBuffer,
  type ChangeFamily,
  type ChangeFilter,
  type EmbedderHealth,
  type MemoryChangeRow,
} from "../lib/changeFeed";
import { keyPath } from "../lib/keyTree";
import Splitter from "./Splitter";
import { CollapseButton, DetailHeader, MetaGrid, MvIcon, PaneRail, usePersistedFlag, type Crumb } from "./Pane";

// ChangeFeedPanel — a live tail of the value-free change feed (RFC CF §9), in the
// same two-pane shell as the other tabs: the changes, newest first, on the left;
// the selected change's coordinates on the right.
//
// It answers one question an operator otherwise cannot: IS ANYTHING HAPPENING. A
// consolidation pass takes minutes and reports only at the end, so between starting
// it and reading its summary there is nothing to look at. This is that.
//
// It shows COORDINATES, never values, because that is all the feed carries — a
// deliberate privacy property of the endpoint. The detail pane does not fetch the
// value either: a reader who wants it opens the key in Entries, which reads it
// through the data API under their own access.
//
// THREE STATES, KEPT DISTINCT, and this is the part that earns the component:
//
//   unsupported  the data layer has no streamChanges (a host-supplied layer, or a
//                bare `client` with no base URL for SSE). Nothing will ever arrive
//                and the runtime is not the reason.
//   disabled     the runtime answered `enabled: false` — the feed exists but
//                LOOMCYCLE_MEMORY_CHANGES_ENABLED is unset, so no write is being
//                captured. Nothing will ever arrive and the fix is one env var.
//   live         connected and capturing. An empty list here genuinely means
//                nothing has changed.
//
// Collapsing those into "no rows yet" is the failure this panel is written against:
// all three look identical, and two of them are misconfigurations that a reader
// would instead take as "the pass is doing nothing".

const FAMILIES: ChangeFamily[] = ["memory", "documents"];

type FeedState = "connecting" | "live" | "disabled" | "unsupported" | "error";

export interface ChangeFeedPanelProps {
  /** Pre-narrow the tail to one scope_id (the console's current selection). The feed
   *  is TENANT-WIDE, so on a shared deployment an unfiltered tail is every user's
   *  activity at once. */
  scopeId?: string;
  /** The "open in Entries" action on a memory-key change. `gone` is true for a
   *  delete: the key no longer exists. Unwired = the action isn't offered. */
  onSelectEntry?: (scope: string, scopeId: string, key: string, gone: boolean) => void;
}

const changeId = (r: MemoryChangeRow) => `${r.type}:${r.seq}`;

export default function ChangeFeedPanel({ scopeId, onSelectEntry }: ChangeFeedPanelProps) {
  const data = useMemoryData();
  const supported = typeof data.streamChanges === "function";

  const [buf, setBuf] = useState<ChangeBuffer>(emptyBuffer);
  const [state, setState] = useState<FeedState>(supported ? "connecting" : "unsupported");
  const [err, setErr] = useState<string>("");
  const [paused, setPaused] = useState(false);
  const [selected, setSelected] = useState("");
  const [listHidden, setListHidden] = usePersistedFlag("loomcycle.memory.collapsed.activity");
  // Held separately from `state`: capture being on and the embedder working are
  // independent failures, and a store can be busily capturing rows that nothing
  // can find.
  const [embedder, setEmbedder] = useState<EmbedderHealth | undefined>();

  const [filter, setFilter] = useState<ChangeFilter>({
    family: "",
    scope: "",
    scopeId: scopeId ?? "",
    type: "",
  });

  // The effect below depends on `paused` and NOT on the filter: filtering is a VIEW
  // over what has already arrived, so re-opening the stream on a filter change would
  // silently discard rows the operator had seen and reset the counters they were
  // reading.
  useEffect(() => {
    if (!supported || paused) return;
    const ac = new AbortController();
    let cancelled = false;
    // Each family is its own endpoint, so both are tailed and merged here. A single
    // status is enough: the two share the flag, and reporting per-family would
    // invite a UI that shows one half live and the other silent for no real reason.
    const pumps = FAMILIES.map(async (family) => {
      for await (const frame of data.streamChanges!(family, { signal: ac.signal })) {
        if (cancelled) return;
        if (frame.kind === "status") {
          setState(frame.status.enabled ? "live" : "disabled");
          if (frame.status.embedder) setEmbedder(frame.status.embedder);
          continue;
        }
        setBuf((b) => appendChange(b, frame.change));
      }
    });
    Promise.all(pumps).catch((e: unknown) => {
      if (cancelled || ac.signal.aborted) return;
      setState("error");
      setErr(e instanceof Error ? e.message : String(e));
    });
    return () => {
      cancelled = true;
      ac.abort();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [supported, paused, data]);

  // Newest first by time: the two families arrive on separate streams, so the
  // order they landed in is not the order they happened in.
  const visible = useMemo(
    () => buf.rows.filter((r) => matchesFilter(r, filter)).sort(newestFirst),
    [buf, filter],
  );
  // The detail keeps the change it was opened on even after the bounded buffer
  // drops it or a filter hides it — a selection should not vanish under the reader.
  const [held, setHeld] = useState<MemoryChangeRow | null>(null);
  const current = buf.rows.find((r) => changeId(r) === selected) ?? (held && changeId(held) === selected ? held : null);

  const select = (r: MemoryChangeRow) => {
    setSelected(changeId(r));
    setHeld(r);
  };

  const onListKey = (e: KeyboardEvent<HTMLUListElement>) => {
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
    e.preventDefault();
    const at = visible.findIndex((r) => changeId(r) === selected);
    const next = visible[Math.max(0, Math.min(visible.length - 1, at + (e.key === "ArrowDown" ? 1 : -1)))];
    if (next) {
      select(next);
      Array.from(e.currentTarget.querySelectorAll<HTMLElement>("[data-id]"))
        .find((el) => el.dataset.id === changeId(next))
        ?.focus();
    }
  };

  const off = state === "disabled" || state === "unsupported";

  const list = (
    <div className="mv-pane">
      <div className="mv-toolbar">
        <FeedBadge state={state} paused={paused} />
        <div className="mv-segmented" role="group" aria-label="Family">
          {(["", "memory", "documents"] as const).map((f) => (
            <button
              key={f || "both"}
              type="button"
              aria-pressed={filter.family === f}
              className={filter.family === f ? "active" : undefined}
              onClick={() => setFilter((x) => ({ ...x, family: f }))}
            >
              {f || "both"}
            </button>
          ))}
        </div>
        <select
          className="mv-select"
          value={filter.scope}
          onChange={(e) => setFilter((f) => ({ ...f, scope: e.target.value as ChangeFilter["scope"] }))}
          aria-label="Scope"
        >
          <option value="">any scope</option>
          <option value="agent">agent</option>
          <option value="user">user</option>
          <option value="tenant">tenant</option>
        </select>
        <div className="mv-toolbar-actions">
          <button
            type="button"
            className="mv-icon-btn"
            onClick={() => setPaused((p) => !p)}
            disabled={off}
            aria-label={paused ? "Resume the feed" : "Pause the feed"}
            title={paused ? "Resume" : "Pause"}
          >
            <MvIcon kind={paused ? "play" : "pause"} />
          </button>
          <button
            type="button"
            className="mv-icon-btn"
            onClick={() => setBuf(emptyBuffer)}
            disabled={!buf.rows.length}
            aria-label="Clear the list"
            title="Clear"
          >
            <MvIcon kind="clear" />
          </button>
          <CollapseButton label="change list" onClick={() => setListHidden(true)} />
        </div>
      </div>
      <div className="mv-find" role="search">
        <input
          type="search"
          className="mv-find-input"
          placeholder="filter by subject (scope_id)…"
          aria-label="Filter by subject"
          value={filter.scopeId}
          onChange={(e) => setFilter((f) => ({ ...f, scopeId: e.target.value }))}
        />
      </div>
      <EmbedderNote health={embedder} />
      <Counters buf={buf} shown={visible.length} state={state} />
      <div className="mv-tree-box">
        {state === "unsupported" ? (
          <div className="mv-tree-empty">
            This build cannot tail the change feed: it needs a <code>connection</code> (base URL + fetch), which
            a prebuilt client or a custom data layer does not expose. Nothing will arrive here; the runtime is
            not the reason.
          </div>
        ) : state === "disabled" ? (
          <div className="mv-tree-empty">
            The change feed is off in this runtime, so no write is being recorded and nothing will ever arrive
            here. Set <code>{CHANGE_FEED_ENV}=1</code> and restart to turn it on.
          </div>
        ) : state === "error" ? (
          <div className="mv-tree-empty mv-tree-err">{err}</div>
        ) : visible.length === 0 ? (
          <div className="mv-tree-empty">
            {state === "live"
              ? buf.rows.length
                ? "No change matches these filters."
                : "Connected. Nothing has changed yet."
              : "connecting…"}
          </div>
        ) : (
          <ul className="mv-list" role="listbox" aria-label="Changes" onKeyDown={onListKey}>
            {visible.map((r, i) => (
              <ChangeRow
                key={changeId(r)}
                row={r}
                selected={changeId(r) === selected}
                tabbable={changeId(r) === selected || (!selected && i === 0)}
                onSelect={() => select(r)}
              />
            ))}
          </ul>
        )}
      </div>
    </div>
  );

  return (
    <div className="mv-console">
      <Splitter
        className="mv-split"
        defaultLeftWidth={420}
        minLeftWidth={280}
        minRightWidth={340}
        storageKey="loomcycle.split.activity"
        hideLeft={listHidden}
        onHandleDoubleClick={() => setListHidden(true)}
        leftRail={
          <PaneRail
            label="change list"
            count={visible.length.toLocaleString("en-US")}
            countLabel={`${visible.length.toLocaleString("en-US")} changes`}
            onExpand={() => setListHidden(false)}
          />
        }
      >
        {list}
        <div className="mv-pane">
          {current ? (
            <ChangeDetail row={current} onSelectEntry={onSelectEntry} />
          ) : (
            <div className="mv-empty">Pick a change to see what it names.</div>
          )}
        </div>
      </Splitter>
    </div>
  );
}

function newestFirst(a: MemoryChangeRow, b: MemoryChangeRow): number {
  const ta = Date.parse(a.at);
  const tb = Date.parse(b.at);
  if (!Number.isNaN(ta) && !Number.isNaN(tb) && ta !== tb) return tb - ta;
  return b.seq - a.seq;
}

type Op = "set" | "delete" | "other";

function opOf(row: MemoryChangeRow): Op {
  if (row.type.endsWith(".delete") || row.type.endsWith(".deleted") || row.type === "memory.scope_deleted") return "delete";
  if (row.type === "memory.set" || row.type === "document.chunk.updated") return "set";
  return "other";
}

const OP_LABEL: Record<Op, string> = { set: "set", delete: "del", other: "chg" };

function ChangeRow({
  row,
  selected,
  tabbable,
  onSelect,
}: {
  row: MemoryChangeRow;
  selected: boolean;
  tabbable: boolean;
  onSelect: () => void;
}) {
  const op = opOf(row);
  const where = `${row.scope}${row.scope_id ? `/${row.scope_id}` : ""}`;
  const what = describeChange(row);
  return (
    <li
      role="option"
      aria-selected={selected}
      aria-label={`${row.type} ${where} ${what} at ${row.at}`}
      tabIndex={tabbable ? 0 : -1}
      data-id={changeId(row)}
      className="mv-change-row"
      onClick={onSelect}
      onKeyDown={(e) => {
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          onSelect();
        }
      }}
      title={`${row.type} · ${where} › ${what}`}
    >
      <time className="mv-change-at" dateTime={row.at} title={row.at}>
        {formatAt(row.at)}
      </time>
      <span className={`mv-mark mv-op mv-op-${op}`}>{OP_LABEL[op]}</span>
      <span className="mv-change-coord">
        <span className="mv-change-where">{where}</span> › {what}
      </span>
    </li>
  );
}

// The fields every change carries, in the order the meta grid shows them; any
// other field a newer runtime adds is listed after them rather than dropped.
const KNOWN = new Set(["seq", "at", "type", "scope", "scope_id", "key", "chunk_id", "tenant"]);

function ChangeDetail({
  row,
  onSelectEntry,
}: {
  row: MemoryChangeRow;
  onSelectEntry?: ChangeFeedPanelProps["onSelectEntry"];
}) {
  const family: ChangeFamily = isDocumentChange(row.type) ? "documents" : "memory";
  const keyed = family === "memory" && !!row.key;
  const crumbs: Crumb[] = [{ label: row.scope }, { label: row.scope_id || (row.scope === "tenant" ? "tenant-wide" : "—") }];
  if (keyed) {
    const p = keyPath(row.key!);
    crumbs.push(...p.folders.map((f) => ({ label: f.name || "(empty)", title: f.prefix })), { label: p.leaf, title: row.key });
  } else {
    crumbs.push({ label: describeChange(row) });
  }
  const extra = Object.entries(row as unknown as Record<string, unknown>).filter(([k]) => !KNOWN.has(k));
  const rows: [string, ReactNode][] = [
    ["seq", String(row.seq)],
    [
      "time",
      <time dateTime={row.at} title={row.at}>
        {formatFull(row.at)}
      </time>,
    ],
    ["type", <code>{row.type}</code>],
    ["family", family],
    ["scope", row.scope],
    ["subject", row.scope_id ? <code>{row.scope_id}</code> : null],
    ["key", row.key ? <code>{row.key}</code> : null],
    ["chunk", row.chunk_id ? <code>{row.chunk_id}</code> : null],
    ["tenant", row.tenant ? <code>{row.tenant}</code> : null],
    ...extra.map(([k, v]): [string, ReactNode] => [k, <code>{typeof v === "string" ? v : JSON.stringify(v)}</code>]),
  ];
  return (
    <div className="mv-detail">
      <DetailHeader
        crumbs={crumbs}
        actions={
          keyed && onSelectEntry ? (
            <button
              type="button"
              className="mv-btn"
              onClick={() => onSelectEntry(row.scope, row.scope_id, row.key!, opOf(row) === "delete")}
            >
              Open in Entries
            </button>
          ) : undefined
        }
      />
      <div className="mv-detail-body">
        <MetaGrid rows={rows} />
        <p className="mv-note">The feed carries coordinates only, never values.</p>
      </div>
    </div>
  );
}

// EmbedderNote surfaces a failing or absent embedder. Silent when the embedder is
// fine OR when the runtime did not report one at all — an older runtime cannot say,
// and inventing "healthy" for it would be the same unchecked claim this panel exists
// to avoid.
function EmbedderNote({ health }: { health?: EmbedderHealth }) {
  const notice = embedderNotice(health);
  if (!notice) return null;
  return (
    <div className={"mv-list-meta" + (health?.state === "failing" ? " mv-list-warn" : "")}>
      {notice}
      {health?.provider && health?.model ? (
        <span>
          {" "}
          ({health.provider}/{health.model})
        </span>
      ) : null}
    </div>
  );
}

function FeedBadge({ state, paused }: { state: FeedState; paused: boolean }) {
  const label: Record<FeedState, string> = {
    connecting: "connecting…",
    live: "live",
    disabled: "feed off",
    unsupported: "unavailable",
    error: "error",
  };
  const shown = paused && state !== "disabled" && state !== "unsupported" ? "paused" : state;
  return (
    <span className={`mv-badge mv-badge-${shown}`} role="status">
      {shown === "paused" ? "paused" : label[state]}
    </span>
  );
}

// Counters states what is on screen against what arrived, and names the bound when
// it bit. A tail that quietly forgets makes "showing 200" read as "200 things
// happened" — the same silent-truncation trap as a capped scan reporting a clean
// zero.
function Counters({ buf, shown, state }: { buf: ChangeBuffer; shown: number; state: FeedState }) {
  if (state !== "live" && buf.seen === 0) return null;
  const parts = [`${shown} shown`];
  if (buf.seen !== shown) parts.push(`${buf.seen} received`);
  if (buf.dropped > 0) {
    parts.push(`${buf.dropped} older dropped (this view keeps the latest ${CHANGE_BUFFER_CAP})`);
  }
  return <div className="mv-list-meta">{parts.join(" · ")}</div>;
}

// formatAt shows the wall-clock time only. A change feed is read for ordering and
// recency, and a full RFC3339 stamp per row crowds out the coordinate that matters.
// An unparseable value is shown verbatim rather than as "Invalid Date".
function formatAt(at: string): string {
  const d = new Date(at);
  if (Number.isNaN(d.getTime())) return at;
  return d.toLocaleTimeString();
}

function formatFull(at: string): string {
  const d = new Date(at);
  return Number.isNaN(d.getTime()) ? at : d.toLocaleString();
}
