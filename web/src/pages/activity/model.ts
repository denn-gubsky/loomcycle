import type { ProcessSample, SummaryBucket } from "../../api";
import { formattersFor, type Formatters } from "@loomcycle/i18n/catalog";
import type { Series, SeriesPoint } from "../../components/activity/LineChart";
import { dateTimeFormat } from "../../lib/intlDate";

// The Activity page's metrics, the series each one charts and the numbers its
// list row and detail show. Kept out of the view so the arithmetic is tested on
// its own.

export type ActivityMode = "live" | "1h" | "24h" | "7d";
export const MODES: ActivityMode[] = ["live", "1h", "24h", "7d"];

export type MetricKey = "memory" | "runs" | "cpu" | "goroutines" | "heap" | "host-memory";

export interface MetricDef {
  key: MetricKey;
  // The summary endpoint (1h / 24h / 7d) buckets only memory, CPU and active
  // runs; these exist only in the live window.
  liveOnly: boolean;
}

// The metrics, in list order. Their names and descriptions are in the catalog
// (i18n/en/cost.ts: cost.activity.metric.<key>.label / .about).
export const METRICS: MetricDef[] = [
  { key: "memory", liveOnly: false },
  { key: "runs", liveOnly: false },
  { key: "cpu", liveOnly: false },
  { key: "goroutines", liveOnly: true },
  { key: "heap", liveOnly: true },
  { key: "host-memory", liveOnly: true },
];

// Series colours. Accent / running / muted are theme-aware design tokens (inline
// SVG reads ancestor CSS vars); the rest are a fixed palette that reads on both themes.
const C_ACCENT = "var(--lc-accent)";
const C_RUNNING = "var(--lc-running)";
const C_MUTED = "var(--lc-chart-axis)";
const C_ORANGE = "#ffb766";
const C_GREEN = "#6ee7a3";
const C_VIOLET = "#c9a8ff";

export interface MetricChart {
  series: Series[];
  yLeftFormat: (v: number) => string;
  yRightFormat?: (v: number) => string;
  yLeftDomain?: [number, number];
}

export interface MetricData {
  samples: ProcessSample[];
  buckets: SummaryBucket[];
  mode: ActivityMode;
  showHost: boolean;
}

const EN = formattersFor("en");

// SeriesId names a series a chart draws; its words are in the catalog
// (cost.activity.series.<id>). The English here is the default.
export type SeriesId = keyof typeof EN_SERIES;
export const EN_SERIES = {
  memory: "memory",
  memoryMean: "memory (mean)",
  activeAgents: "active agents",
  activeAgentsMax: "active agents (max)",
  active: "active",
  queued: "queued",
  activeMax: "active (max)",
  processCpu: "process CPU",
  processCpuP95: "process CPU (p95)",
  hostCpu: "host CPU",
  goroutines: "goroutines",
  heapAlloc: "heap alloc",
  heapInUse: "heap in use",
  used: "used",
  available: "available",
} as const;

const unit = (f: Formatters, v: number, u: "megabyte" | "gigabyte" | "percent", digits: number) =>
  f.number(u === "percent" ? v / 100 : v, {
    style: u === "percent" ? "percent" : "unit",
    ...(u === "percent" ? {} : { unit: u, unitDisplay: "short" as const }),
    minimumFractionDigits: digits,
    maximumFractionDigits: digits,
  });

// metricChart builds the series one metric draws. The first series is always the
// metric's own: its points are what the list row and the stats read. f writes
// the axis numbers and label the series' names (both English by default).
export function metricChart(
  key: MetricKey,
  d: MetricData,
  f: Formatters = EN,
  label: (id: SeriesId) => string = (id) => EN_SERIES[id],
): MetricChart {
  const mbTick = (v: number) => unit(f, v, "megabyte", 0);
  const countTick = (v: number) => f.number(Math.round(v));
  const live = d.mode === "live";
  const s = d.samples;
  const b = d.buckets;
  switch (key) {
    case "memory":
      return {
        series: [
          {
            label: live ? label("memory") : label("memoryMean"),
            color: C_ACCENT,
            points: live ? s.map((x) => pt(x.sampled_at, bytesToMB(x.loomcycle_rss_bytes))) : b.map((x) => pt(x.at, bytesToMB(x.mean_rss_bytes))),
          },
          {
            label: live ? label("activeAgents") : label("activeAgentsMax"),
            color: C_ORANGE,
            yAxis: "right",
            points: live ? s.map((x) => pt(x.sampled_at, x.active_runs)) : b.map((x) => pt(x.at, x.active_runs_max)),
          },
        ],
        yLeftFormat: mbTick,
        yRightFormat: countTick,
      };
    case "runs":
      return {
        series: live
          ? [
              { label: label("active"), color: C_RUNNING, fill: true, points: s.map((x) => pt(x.sampled_at, x.active_runs)) },
              { label: label("queued"), color: C_ACCENT, fill: true, points: s.map((x) => pt(x.sampled_at, x.queued_runs)) },
            ]
          : [{ label: label("activeMax"), color: C_RUNNING, fill: true, points: b.map((x) => pt(x.at, x.active_runs_max)) }],
        yLeftFormat: countTick,
      };
    case "cpu": {
      const series: Series[] = [
        {
          label: live ? label("processCpu") : label("processCpuP95"),
          color: C_ACCENT,
          points: live
            ? s.map((x) => pt(x.sampled_at, x.loomcycle_cpu_pct_x100 / 100))
            : b.map((x) => pt(x.at, x.p95_cpu_pct_x100 / 100)),
        },
      ];
      // The summary endpoint does not bucket the host's CPU.
      if (live && d.showHost) {
        series.push({
          label: label("hostCpu"),
          color: C_MUTED,
          points: s.filter((x) => x.system_cpu_pct_x100 != null).map((x) => pt(x.sampled_at, (x.system_cpu_pct_x100 as number) / 100)),
        });
      }
      return { series, yLeftFormat: (v) => unit(f, v, "percent", 0), yLeftDomain: [0, 100] };
    }
    case "goroutines":
      return {
        series: [{ label: label("goroutines"), color: C_GREEN, points: live ? s.map((x) => pt(x.sampled_at, x.loomcycle_num_goroutines)) : [] }],
        yLeftFormat: countTick,
      };
    case "heap":
      return {
        series: [
          { label: label("heapAlloc"), color: C_ACCENT, points: live ? s.map((x) => pt(x.sampled_at, bytesToMB(x.loomcycle_heap_alloc_bytes))) : [] },
          { label: label("heapInUse"), color: C_VIOLET, points: live ? s.map((x) => pt(x.sampled_at, bytesToMB(x.loomcycle_heap_inuse_bytes))) : [] },
        ],
        yLeftFormat: mbTick,
      };
    case "host-memory": {
      const withMem = live ? s.filter((x) => x.system_mem_used_mb != null) : [];
      return {
        series: [
          { label: label("used"), color: C_ORANGE, points: withMem.map((x) => pt(x.sampled_at, x.system_mem_used_mb as number)) },
          {
            label: label("available"),
            color: C_GREEN,
            points: withMem.filter((x) => x.system_mem_available_mb != null).map((x) => pt(x.sampled_at, x.system_mem_available_mb as number)),
          },
        ],
        yLeftFormat: mbTick,
      };
    }
  }
}

// formatValue renders one of a metric's own values (its first series) in its unit.
export function formatValue(key: MetricKey, v: number, f: Formatters = EN): string {
  switch (key) {
    case "memory":
    case "heap":
    case "host-memory":
      return formatMB(v, f);
    case "cpu":
      return unit(f, v, "percent", 1);
    default:
      return f.number(Math.round(v));
  }
}

export interface Stats {
  now: number;
  min: number;
  max: number;
  mean: number;
  count: number;
}

// stats summarises a series over the window shown. "now" is the newest point,
// whatever order the points came in.
export function stats(points: SeriesPoint[]): Stats | undefined {
  if (points.length === 0) return undefined;
  let newest = points[0]!;
  let min = Infinity;
  let max = -Infinity;
  let sum = 0;
  for (const p of points) {
    if (p.t > newest.t) newest = p;
    if (p.y < min) min = p.y;
    if (p.y > max) max = p.y;
    sum += p.y;
  }
  return { now: newest.y, min, max, mean: sum / points.length, count: points.length };
}

// hostAvailable: the server sends host figures only with metrics.collect_system.
export function hostAvailable(samples: ProcessSample[]): boolean {
  return samples.some((s) => s.system_cpu_pct_x100 != null || s.system_mem_used_mb != null);
}

// latestQueued is the newest sample's queue, which the runs row marks when above zero.
export function latestQueued(samples: ProcessSample[]): number {
  let newest: ProcessSample | undefined;
  for (const s of samples) if (!newest || Date.parse(s.sampled_at) > Date.parse(newest.sampled_at)) newest = s;
  return newest?.queued_runs ?? 0;
}

export function readMode(v: string | null): ActivityMode {
  return v === "1h" || v === "24h" || v === "7d" ? v : "live";
}

export function formatMB(v: number, f: Formatters = EN): string {
  return v >= 1024 ? unit(f, v / 1024, "gigabyte", 2) : unit(f, v, "megabyte", 0);
}

// xFormatForMode writes a chart time in the page's locale, on a 24-hour clock
// as the chart always has: seconds in the short windows, the date in the week.
export function xFormatForMode(mode: ActivityMode, f: Formatters = EN) {
  const opts: Intl.DateTimeFormatOptions =
    mode === "live" || mode === "1h"
      ? { hour: "2-digit", minute: "2-digit", second: "2-digit" }
      : mode === "24h"
        ? { hour: "2-digit", minute: "2-digit" }
        : { month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit" };
  const dtf = dateTimeFormat(f, { ...opts, hourCycle: "h23" });
  return (t: number) => dtf.format(new Date(t));
}

function pt(iso: string, y: number): SeriesPoint {
  return { t: Date.parse(iso), y };
}

function bytesToMB(b: number): number {
  return b / (1024 * 1024);
}
