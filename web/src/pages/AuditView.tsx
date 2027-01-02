import { useCallback, useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { AuditEvent, ListEventsResponse, listEvents } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { useFormat } from "@loomcycle/i18n";
import { useSystemT } from "../i18n/system";
import { isWarnType, PAGE_SIZE, pageCount, payloadPretty, payloadPreview, rowTime, toRFC3339 } from "./audit/model";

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
// Each page names the next one's cursor, so the view keeps the cursors of the
// pages behind it to go back. Only the first page is counted, up to 10,000.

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
  const t = useSystemT();
  const fmt = useFormat();
  const [filterType, setFilterType] = useState("");
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  // The cursors of the pages opened after the first; the last is this page's.
  const [trail, setTrail] = useState<string[]>([]);
  const [count, setCount] = useState({ total: 0, capped: false });
  const [resp, setResp] = useState<ListEventsResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [selectedSeq, setSelectedSeq] = useState<number | null>(null);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.audit.collapsed.tree");

  const cursor = trail[trail.length - 1];
  const params = useMemo(
    () => ({
      type: filterType || undefined,
      from: toRFC3339(from) || undefined,
      to: toRFC3339(to) || undefined,
      limit: PAGE_SIZE,
      cursor,
    }),
    [filterType, from, to, cursor],
  );

  const fetchPage = useCallback(async () => {
    setLoading(true);
    try {
      const page = await listEvents(params);
      setResp(page);
      if (page.total !== undefined) setCount({ total: page.total, capped: page.total_capped ?? false });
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
    setTrail([]);
  }, [filterType, from, to]);

  const events = useMemo(() => resp?.events ?? [], [resp]);
  const pages = count.capped ? undefined : pageCount(count.total);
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
          placeholder={t("system.audit.anyType")}
          aria-label={t("system.audit.eventType")}
          title={t("system.audit.eventTypeTitle")}
        />
        <datalist id="audit-event-types">
          {COMMON_TYPES.map((type) => (
            <option key={type} value={type} />
          ))}
        </datalist>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void fetchPage()}
            title={t("system.audit.reload")}
            aria-label={t("system.audit.reload")}
          >
            ↻
          </button>
          <CollapseButton label={t("system.audit.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find audit-range" role="search">
        <label>
          {t("system.audit.from")}
          <input
            type="datetime-local"
            aria-label={t("system.audit.fromTime")}
            value={from}
            onChange={(e) => setFrom(e.target.value)}
          />
        </label>
        <label>
          {t("system.audit.to")}
          <input type="datetime-local" aria-label={t("system.audit.toTime")} value={to} onChange={(e) => setTo(e.target.value)} />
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
          title={t("system.audit.clearTitle")}
        >
          {t("system.audit.clear")}
        </button>
      </div>
      <div className="console-tree-box">
        {events.length === 0 ? (
          <p className="console-tree-note">
            {loading ? t("system.common.loading") : filtered ? t("system.audit.noMatch") : t("system.audit.noEvents")}
          </p>
        ) : (
          <ul className="etree audit-list" role="tree" aria-label={t("system.audit.events")} onKeyDown={treeKeyDown}>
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
                  title={t("system.audit.rowTitle", { type: ev.type, time: fmt.dateTime(ev.timestamp), run: ev.run_id })}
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
                  count={<span className="etree-count">{rowTime(ev.timestamp, now, fmt.locale)}</span>}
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
          disabled={trail.length === 0}
          onClick={() => setTrail(trail.slice(0, -1))}
          aria-label={t("system.audit.newerLabel")}
        >
          {t("system.audit.newer")}
        </button>
        <span className="console-tree-count">
          {loading
            ? t("system.common.loading")
            : pages === undefined
              ? `${t("system.audit.eventCountCapped", { count: count.total })} · ${t("system.audit.pageOnly", { page: trail.length + 1 })}`
              : `${t("system.audit.eventCount", { count: count.total })} · ${t("system.audit.page", { page: trail.length + 1, pages })}`}
        </span>
        <button
          type="button"
          className="console-btn"
          disabled={loading || !resp?.next_cursor}
          onClick={() => setTrail([...trail, resp!.next_cursor!])}
          aria-label={t("system.audit.olderLabel")}
        >
          {t("system.audit.older")}
        </button>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.audit.title")}</h2>
        <span className="settings-muted">{t("system.audit.subtitle")}</span>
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
        leftRail={<PaneRail label={t("system.audit.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {selected ? (
            <EventDetail ev={selected} onFilterType={setFilterType} />
          ) : (
            <div className="console-detail">
              <DetailHeader crumbs={[{ label: t("system.audit.title") }]} />
              <div className="console-detail-body">
                <p className="settings-help">{t("system.audit.about")}</p>
              </div>
            </div>
          )}
        </div>
      </Splitter>
    </div>
  );
}

function EventDetail({ ev, onFilterType }: { ev: AuditEvent; onFilterType: (type: string) => void }) {
  const t = useSystemT();
  const fmt = useFormat();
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
        crumbs={[
          { label: ev.type, title: t("system.audit.showOnly", { type: ev.type }), onClick: () => onFilterType(ev.type) },
          { label: `#${ev.seq}` },
        ]}
        actions={
          <>
            <button type="button" onClick={() => void copy()} title={t("system.audit.copyTitle")}>
              {copyState === "copied"
                ? t("system.common.copied")
                : copyState === "error"
                  ? t("system.common.copyFailed")
                  : t("system.common.copyPayload")}
            </button>
            <Link
              className="console-btn"
              to={`/agents?run=${encodeURIComponent(ev.run_id)}`}
              title={t("system.audit.openRunTitle")}
            >
              {t("system.audit.openRun")}
            </Link>
          </>
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("system.audit.meta.type"), <span key="t">{ev.type}</span>],
            [t("system.audit.meta.time"), isNaN(when.getTime()) ? ev.timestamp : `${fmt.dateTime(when)} (${ev.timestamp})`],
            [t("system.audit.meta.seq"), String(ev.seq)],
            [t("system.audit.meta.run"), <code key="r">{ev.run_id}</code>],
            [t("system.audit.meta.session"), <code key="s">{ev.session_id}</code>],
          ]}
        />
        <div className="console-section-label">{t("system.audit.payload")}</div>
        <pre className="audit-payload">{pretty}</pre>
      </div>
    </div>
  );
}
