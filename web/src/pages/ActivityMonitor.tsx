import { useEffect, useMemo, useState } from "react";
import {
  DEFAULT_METRICS_DISABLED_HINT,
  type ProcessSample,
  type SummaryBucket,
  getHealth,
  getMetricsSamples,
  getMetricsSummary,
} from "../api";
import { useFormat } from "@loomcycle/i18n";
import { useCostT } from "../i18n/cost";
import LineChart from "../components/activity/LineChart";
import MetricsDisabledEmpty from "../components/activity/MetricsDisabledEmpty";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import {
  type ActivityMode,
  type MetricData,
  type MetricDef,
  type MetricKey,
  type SeriesId,
  METRICS,
  MODES,
  formatValue,
  hostAvailable,
  latestQueued,
  metricChart,
  readMode,
  stats,
  xFormatForMode,
} from "./activity/model";

// ActivityMonitor (/activity) charts the loomcycle process's load over time —
// memory, runs, CPU and the Go runtime — backed by the process-resource sampler.
// It is laid out as the two-pane console of the other pages: the metrics on the
// left, each with its newest value, under the window and pause controls; the
// selected metric's chart and its numbers on the right.

const LIVE_WINDOW_MS = 15 * 60 * 1000;
const LIVE_POLL_MS = 5000;
const SUMMARY_POLL_MS = 30_000;

// localStorage keys, under one prefix so they are easy to clear in DevTools.
const LS_MODE = "loomcycle.activity.mode";
const LS_AUTOREFRESH = "loomcycle.activity.autoRefresh";
const LS_SHOW_SYSTEM = "loomcycle.activity.showSystem";
const LS_METRIC = "loomcycle.activity.metric";

function readLSBool(key: string, fallback: boolean): boolean {
  const v = localStorage.getItem(key);
  return v === "1" ? true : v === "0" ? false : fallback;
}

function readMetric(): MetricKey {
  const v = localStorage.getItem(LS_METRIC);
  return METRICS.find((m) => m.key === v)?.key ?? "memory";
}

export default function ActivityMonitor() {
  const [mode, setMode] = useState<ActivityMode>(() => readMode(localStorage.getItem(LS_MODE)));
  const [autoRefresh, setAutoRefresh] = useState<boolean>(() => readLSBool(LS_AUTOREFRESH, true));
  const [showHost, setShowHost] = useState<boolean>(() => readLSBool(LS_SHOW_SYSTEM, false));
  const [selectedKey, setSelectedKey] = useState<MetricKey>(readMetric);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.activity.collapsed.tree");

  const [samples, setSamples] = useState<ProcessSample[]>([]);
  const [summary, setSummary] = useState<SummaryBucket[]>([]);
  const [disabled, setDisabled] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [lastUpdated, setLastUpdated] = useState<number | null>(null);
  // Whether the server sends host figures. Learned from live samples and kept,
  // so the host row does not vanish when the window moves to 1h.
  const [hostSeen, setHostSeen] = useState(false);
  const t = useCostT();
  const f = useFormat();
  const seriesLabel = (id: SeriesId) => t(`cost.activity.series.${id}`);

  // Probe /healthz first, so a server with the sampler off shows how to turn it
  // on rather than the 503 of a metrics request.
  useEffect(() => {
    let cancelled = false;
    getHealth()
      .then((h) => {
        if (!cancelled && h.metrics_enabled === false) setDisabled(DEFAULT_METRICS_DISABLED_HINT);
      })
      .catch(() => {
        // A failing health probe is a different problem; the metrics fetch reports its own error.
      });
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => localStorage.setItem(LS_MODE, mode), [mode]);
  useEffect(() => localStorage.setItem(LS_AUTOREFRESH, autoRefresh ? "1" : "0"), [autoRefresh]);
  useEffect(() => localStorage.setItem(LS_SHOW_SYSTEM, showHost ? "1" : "0"), [showHost]);
  useEffect(() => localStorage.setItem(LS_METRIC, selectedKey), [selectedKey]);

  // Polling. A window change drops the data held, so a chart never draws samples
  // against the wrong time axis.
  useEffect(() => {
    setSamples([]);
    setSummary([]);
    setErr(null);
    if (!autoRefresh || disabled) return;

    let cancelled = false;
    const tick = async () => {
      setLoading(true);
      try {
        if (mode === "live") {
          const since = new Date(Date.now() - LIVE_WINDOW_MS).toISOString();
          const r = await getMetricsSamples({ since, limit: 200 });
          if (cancelled) return;
          if (r.disabled) setDisabled(r.enableHint);
          else {
            setSamples(r.data.samples);
            if (hostAvailable(r.data.samples)) setHostSeen(true);
            setLastUpdated(Date.now());
          }
        } else {
          const r = await getMetricsSummary(mode);
          if (cancelled) return;
          if (r.disabled) setDisabled(r.enableHint);
          else {
            setSummary(r.data.buckets);
            setLastUpdated(Date.now());
          }
        }
        setErr(null);
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      } finally {
        if (!cancelled) setLoading(false);
      }
    };
    void tick();
    const id = setInterval(tick, mode === "live" ? LIVE_POLL_MS : SUMMARY_POLL_MS);
    return () => {
      cancelled = true;
      clearInterval(id);
    };
  }, [mode, autoRefresh, disabled]);

  const data: MetricData = { samples, buckets: summary, mode, showHost: showHost && hostSeen };
  const metrics = useMemo(() => METRICS.filter((m) => m.key !== "host-memory" || hostSeen), [hostSeen]);
  const selected = metrics.find((m) => m.key === selectedKey) ?? metrics[0]!;
  const queued = mode === "live" ? latestQueued(samples) : 0;

  const status = !autoRefresh
    ? t("cost.activity.status.paused")
    : loading && lastUpdated === null
      ? t("cost.activity.status.loading")
      : lastUpdated !== null
        ? t("cost.activity.status.updated", { ago: f.relative(lastUpdated) })
        : "";

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <div className="mode-tabs" role="group" aria-label={t("cost.activity.windowAria")}>
          {MODES.map((m) => (
            <button
              key={m}
              type="button"
              className={m === mode ? "mode-tab on" : "mode-tab"}
              aria-pressed={m === mode}
              onClick={() => setMode(m)}
              title={t(`cost.activity.modeTitle.${m}`)}
            >
              {t(`cost.activity.mode.${m}`)}
            </button>
          ))}
        </div>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn"
            onClick={() => setAutoRefresh(!autoRefresh)}
            title={autoRefresh ? t("cost.activity.pauseTitle") : t("cost.activity.resumeTitle")}
          >
            {autoRefresh ? t("cost.activity.pause") : t("cost.activity.resume")}
          </button>
          <CollapseButton label={t("cost.activity.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("cost.activity.treeAria")} onKeyDown={treeKeyDown}>
          {metrics.map((m) => {
            const isSel = m.key === selected.key;
            const unavailable = m.liveOnly && mode !== "live";
            const st = unavailable ? undefined : stats(metricChart(m.key, data, f, seriesLabel).series[0]!.points);
            const label = t(`cost.activity.metric.${m.key}.label`);
            return (
              <TreeItem
                key={m.key}
                depth={0}
                expandable={false}
                expanded={false}
                onToggle={() => {}}
                selected={isSel}
                onSelect={() => setSelectedKey(m.key)}
                tabbable={isSel}
                name={label}
                title={unavailable ? t("cost.activity.liveOnlyTitle", { metric: label }) : label}
                marks={
                  m.key === "runs" && queued > 0 ? (
                    <span className="etree-marks">
                      <span className="console-mark console-mark-warn" title={t("cost.activity.queuedTitle")}>
                        {t("cost.activity.queued", { count: queued })}
                      </span>
                    </span>
                  ) : undefined
                }
                count={
                  <span className={unavailable ? "etree-count activity-count-off" : "etree-count"}>
                    {unavailable ? t("cost.activity.liveOnly") : st ? formatValue(m.key, st.now, f) : "—"}
                  </span>
                }
              />
            );
          })}
        </ul>
      </div>
      <div className="console-pager">
        <span className="console-tree-count">{status}</span>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("cost.activity.title")}</h2>
        <span className="settings-muted">{t("cost.activity.subtitle")}</span>
      </div>
      {err && !disabled && <div className="settings-error">{err}</div>}
      {disabled ? (
        <MetricsDisabledEmpty enableHint={disabled} />
      ) : (
        <Splitter
          className="console-split"
          defaultLeftWidth={300}
          minLeftWidth={220}
          minRightWidth={420}
          storageKey="loomcycle.split.activity"
          hideLeft={treeHidden}
          onHandleDoubleClick={() => setTreeHidden(true)}
          leftRail={<PaneRail label={t("cost.activity.list")} onExpand={() => setTreeHidden(false)} />}
        >
          {tree}
          <div className="console-pane">
            <MetricDetail
              metric={selected}
              data={data}
              hostAvailable={hostSeen}
              onShowHost={setShowHost}
              onLive={() => setMode("live")}
            />
          </div>
        </Splitter>
      )}
    </div>
  );
}

function MetricDetail({
  metric,
  data,
  hostAvailable,
  onShowHost,
  onLive,
}: {
  metric: MetricDef;
  data: MetricData;
  hostAvailable: boolean;
  onShowHost: (v: boolean) => void;
  onLive: () => void;
}) {
  const t = useCostT();
  const f = useFormat();
  const live = data.mode === "live";
  const unavailable = metric.liveOnly && !live;
  const chart = metricChart(metric.key, data, f, (id) => t(`cost.activity.series.${id}`));
  const st = stats(chart.series[0]!.points);
  const fmt = (v: number) => formatValue(metric.key, v, f);
  const label = t(`cost.activity.metric.${metric.key}.label`);

  const hostToggle =
    metric.key === "cpu" && live && hostAvailable ? (
      <label className="activity-host-toggle" title={t("cost.activity.hostToggleTitle")}>
        <input type="checkbox" checked={data.showHost} onChange={(e) => onShowHost(e.target.checked)} />
        <span>{t("cost.activity.hostCpu")}</span>
      </label>
    ) : undefined;

  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("cost.activity.title") }, { label }]} actions={hostToggle} />
      <div className="console-detail-body">
        {unavailable ? (
          <div className="settings-help">
            <p>{t("cost.activity.unavailable", { window: t(`cost.activity.mode.${data.mode}`), metric: label })}</p>
            <button type="button" className="console-btn" onClick={onLive}>
              {t("cost.activity.showLive")}
            </button>
          </div>
        ) : (
          <>
            <div className="activity-chart">
              <LineChart
                series={chart.series}
                yLeftDomain={chart.yLeftDomain}
                yLeftFormat={chart.yLeftFormat}
                yRightFormat={chart.yRightFormat}
                xFormat={xFormatForMode(data.mode, f)}
                height={280}
              />
            </div>
            <div className="activity-legend">
              {chart.series.map((s) => (
                <span key={s.label} className="activity-legend-entry">
                  <span className="activity-legend-swatch" style={{ background: s.color }} />
                  {s.label}
                  {s.yAxis === "right" && t("cost.activity.rightAxis")}
                </span>
              ))}
            </div>
            <MetaGrid
              rows={[
                // The runs chart stacks queued runs over active ones; its numbers are the active runs'.
                [
                  metric.key === "runs" ? t("cost.activity.field.activeNow") : t("cost.activity.field.now"),
                  st ? fmt(st.now) : t("cost.activity.noSamples"),
                ],
                [t("cost.activity.field.queuedNow"), metric.key === "runs" && live ? f.number(latestQueued(data.samples)) : null],
                [t("cost.activity.field.min"), st ? fmt(st.min) : null],
                [t("cost.activity.field.max"), st ? fmt(st.max) : null],
                [t("cost.activity.field.mean"), st ? fmt(st.mean) : null],
                [t("cost.activity.field.window"), t(`cost.activity.window.${data.mode}`)],
                [t("cost.activity.field.points"), st ? f.number(st.count) : null],
              ]}
            />
          </>
        )}
        <p className="settings-help">{t(`cost.activity.metric.${metric.key}.about`)}</p>
      </div>
    </div>
  );
}
