import { useCallback, useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { AuditEvent, ListEventsResponse, listEvents } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { isWarnType, PAGE_SIZE, pageInfo, payloadPretty, payloadPreview, rowTime, toRFC3339 } from "./audit/model";

// AuditView is the cross-session event log (/audit), laid out as the two-pane
// console of the other pages: one page of events on the left, newest first, with
// the type and time filters above it and the pager below; the selected event on
// the right with its ids and its payload.
//
// Why a separate view (not "the transcript page, but bigger"): the per-session
// transcript answers "what did THIS run do?". Audit answers "across every run,
// what tool calls happened in the last hour?" or "show me every `error` event
// yesterday."
//
// Pagination is offset-based (the server clamps limit to 500) — fine at today's
// scale; cursor paging is a future migration if the events table grows into
// millions.

// Well-known event types loomcycle emits. The type box lists these for
// discoverability; any other value can be typed (the server filters on an exact
// match). Kept in sync with internal/providers/provider.go EventType constants.
//
// Note on "hook calls": hooks are dispatched synchronously by the loop and do not
// emit a dedicated `hook_*` event type. Their audit footprint is the side-effects
// they produce — most notably `host_widened` when a Pre-hook grants `allow_hosts`.
const COMMON_TYPES = [
  "text",
  "thinking",
  "tool_call",
  "tool_result",
  "usage",
  "done",
  "error",
  "started",
  "retry",
  "provider_fallback",
  "fallback_suppressed",
  "cache_invalidated",
  "reasoning_invalidated",
  "host_widened",
  "channel_publish",
  "channel_delivery",
  "interruption_pending",
];

export default function AuditView() {
  const [filterType, setFilterType] = useState("");
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const [offset, setOffset] = useState(0);
  const [resp, setResp] = useState<ListEventsResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [selectedSeq, setSelectedSeq] = useState<number | null>(null);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.audit.collapsed.tree");

  const params = useMemo(
    () => ({
      type: filterType || undefined,
      from: toRFC3339(from) || undefined,
      to: toRFC3339(to) || undefined,
      limit: PAGE_SIZE,
      offset,
    }),
    [filterType, from, to, offset],
  );

  const fetchPage = useCallback(async () => {
    setLoading(true);
    try {
      setResp(await listEvents(params));
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, [params]);

  useEffect(() => {
    void fetchPage();
  }, [fetchPage]);

  // A filter change moves the result set, so paging restarts at its first page.
  useEffect(() => {
    setOffset(0);
  }, [filterType, from, to]);

  const total = resp?.total ?? 0;
  const events = useMemo(() => resp?.events ?? [], [resp]);
  const pg = pageInfo(offset, total);
  const selected = events.find((e) => e.seq === selectedSeq);

  // Open on the newest event of each page; keep the selection while it is on it.
  useEffect(() => {
    if (selected || events.length === 0) return;
    setSelectedSeq(events[0]!.seq);
  }, [events, selected]);

  const filtered = Boolean(filterType || from || to);
  const now = new Date();

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <input
          className="audit-type-input"
          list="audit-event-types"
          value={filterType}
          onChange={(e) => setFilterType(e.target.value)}
          placeholder="any type"
          aria-label="Event type"
          title="Show only events of this type"
        />
        <datalist id="audit-event-types">
          {COMMON_TYPES.map((t) => (
            <option key={t} value={t} />
          ))}
        </datalist>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void fetchPage()}
            title="Reload this page of events"
            aria-label="Reload this page of events"
          >
            ↻
          </button>
          <CollapseButton label="event list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find audit-range" role="search">
        <label>
          from
          <input type="datetime-local" aria-label="From time" value={from} onChange={(e) => setFrom(e.target.value)} />
        </label>
        <label>
          to
          <input type="datetime-local" aria-label="To time" value={to} onChange={(e) => setTo(e.target.value)} />
        </label>
        <button
          type="button"
          className="console-btn"
          disabled={!filtered}
          onClick={() => {
            setFilterType("");
            setFrom("");
            setTo("");
          }}
          title="Clear the type and time filters"
        >
          Clear
        </button>
      </div>
      <div className="console-tree-box">
        {events.length === 0 ? (
          <p className="console-tree-note">
            {loading ? "loading…" : filtered ? "no events match the filters" : "no events recorded yet"}
          </p>
        ) : (
          <ul className="etree audit-list" role="tree" aria-label="Events" onKeyDown={treeKeyDown}>
            {events.map((ev) => {
              const isSel = ev.seq === selectedSeq;
              return (
                <TreeItem
                  key={ev.seq}
                  depth={0}
                  expandable={false}
                  expanded={false}
                  onToggle={() => {}}
                  selected={isSel}
                  onSelect={() => setSelectedSeq(ev.seq)}
                  tabbable={isSel}
                  title={`${ev.type} · ${new Date(ev.timestamp).toLocaleString()} · run ${ev.run_id}`}
                  name={
                    <span className="audit-line">
                      <span className="audit-line-type">{ev.type}</span>
                      <span className="audit-line-preview">{payloadPreview(ev.payload, ev.type)}</span>
                    </span>
                  }
                  marks={
                    isWarnType(ev.type) ? (
                      <span className="etree-marks">
                        <span className="console-warn-mark" title={ev.type}>
                          !
                        </span>
                      </span>
                    ) : undefined
                  }
                  count={<span className="etree-count">{rowTime(ev.timestamp, now)}</span>}
                />
              );
            })}
          </ul>
        )}
      </div>
      <div className="console-pager">
        <button
          type="button"
          className="console-btn"
          disabled={!pg.hasPrev}
          onClick={() => setOffset(Math.max(0, offset - PAGE_SIZE))}
          aria-label="Newer events"
        >
          ‹ newer
        </button>
        <span className="console-tree-count">
          {loading ? "loading…" : `${total.toLocaleString()} event${total === 1 ? "" : "s"} · page ${pg.page} of ${pg.pages}`}
        </span>
        <button
          type="button"
          className="console-btn"
          disabled={!pg.hasNext}
          onClick={() => setOffset(offset + PAGE_SIZE)}
          aria-label="Older events"
        >
          older ›
        </button>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Audit</h2>
        <span className="settings-muted">every event every run recorded, newest first</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={440}
        minLeftWidth={280}
        minRightWidth={380}
        storageKey="loomcycle.split.audit"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="event list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {selected ? (
            <EventDetail ev={selected} onFilterType={setFilterType} />
          ) : (
            <div className="console-detail">
              <DetailHeader crumbs={[{ label: "Audit" }]} />
              <div className="console-detail-body">
                <p className="settings-help">
                  Every event a run records lands here: model text, tool calls and results, usage, errors, fallbacks,
                  host widenings and channel traffic. Filter by type or time on the left and pick an event to see its
                  payload.
                </p>
              </div>
            </div>
          )}
        </div>
      </Splitter>
    </div>
  );
}

function EventDetail({ ev, onFilterType }: { ev: AuditEvent; onFilterType: (t: string) => void }) {
  const pretty = useMemo(() => payloadPretty(ev.payload), [ev.payload]);
  const [copyState, setCopyState] = useState<"idle" | "copied" | "error">("idle");
  useEffect(() => setCopyState("idle"), [ev.seq]);

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(pretty);
      setCopyState("copied");
    } catch {
      setCopyState("error");
    }
    setTimeout(() => setCopyState("idle"), 1200);
  };

  const when = new Date(ev.timestamp);
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: ev.type, title: `Show only ${ev.type} events`, onClick: () => onFilterType(ev.type) }, { label: `#${ev.seq}` }]}
        actions={
          <>
            <button type="button" onClick={() => void copy()} title="Copy the payload as JSON">
              {copyState === "copied" ? "Copied" : copyState === "error" ? "Copy failed" : "Copy payload"}
            </button>
            <Link className="console-btn" to={`/agents?run=${encodeURIComponent(ev.run_id)}`} title="Open the run that recorded this event">
              Open run
            </Link>
          </>
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["type", <span key="t">{ev.type}</span>],
            ["time", isNaN(when.getTime()) ? ev.timestamp : `${when.toLocaleString()} (${ev.timestamp})`],
            ["seq", String(ev.seq)],
            ["run", <code key="r">{ev.run_id}</code>],
            ["session", <code key="s">{ev.session_id}</code>],
          ]}
        />
        <div className="console-section-label">payload</div>
        <pre className="audit-payload">{pretty}</pre>
      </div>
    </div>
  );
}
