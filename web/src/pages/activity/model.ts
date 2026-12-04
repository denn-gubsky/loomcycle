import type { ProcessSample, SummaryBucket } from "../../api";
import type { Series, SeriesPoint } from "../../components/activity/LineChart";

// The Activity page's metrics, the series each one charts and the numbers its
// list row and detail show. Kept out of the view so the arithmetic is tested on
// its own.

export type ActivityMode = "live" | "1h" | "24h" | "7d";
export const MODES: ActivityMode[] = ["live", "1h", "24h", "7d"];

export type MetricKey = "memory" | "runs" | "cpu" | "goroutines" | "heap" | "host-memory";

export interface MetricDef {
  key: MetricKey;
  label: string;
  // The summary endpoint (1h / 24h / 7d) buckets only memory, CPU and active
  // runs; these exist only in the live window.
  liveOnly: boolean;
  about: string;
}

export const METRICS: MetricDef[] = [
  {
    key: "memory",
    label: "memory",
    liveOnly: false,
    about:
      "The loomcycle process's resident memory, against the number of agents running. Memory that climbs while the agent count stays flat is the shape of a leak.",
  },
  {
    key: "runs",
    label: "runs",
    liveOnly: false,
    about:
      "Runs executing now, and runs admitted but waiting for a slot. A queue that stays above zero means the concurrency caps are the bottleneck. The 1h, 24h and 7d windows keep only the peak of active runs per bucket.",
  },
  {
    key: "cpu",
    label: "CPU",
    liveOnly: false,
    about:
      "CPU used by the loomcycle process, in percent of one core summed over cores. The 1h, 24h and 7d windows show the 95th percentile of each bucket. The host's CPU can be drawn over it when the server collects host metrics.",
  },
  {
    key: "goroutines",
    label: "goroutines",
    liveOnly: true,
    about:
      "Goroutines in the Go runtime. A count that only grows, run after run, is a goroutine leak.",
  },
  {
    key: "heap",
    label: "heap",
    liveOnly: true,
    about:
      "The Go heap: bytes allocated to live objects, and bytes held in in-use spans. A wide gap between them is fragmentation the runtime has not returned.",
  },
  {
    key: "host-memory",
    label: "host memory",
    liveOnly: true,
    about: "Memory on the host, used and available, as the operating system reports it.",
  },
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

const mbTick = (v: number) => `${v.toFixed(0)} MB`;
const countTick = (v: number) => v.toFixed(0);

// metricChart builds the series one metric draws. The first series is always the
// metric's own: its points are what the list row and the stats read.
export function metricChart(key: MetricKey, d: MetricData): MetricChart {
  const live = d.mode === "live";
  const s = d.samples;
  const b = d.buckets;
  switch (key) {
    case "memory":
      return {
        series: [
          {
            label: live ? "memory" : "memory (mean)",
            color: C_ACCENT,
            points: live ? s.map((x) => pt(x.sampled_at, bytesToMB(x.loomcycle_rss_bytes))) : b.map((x) => pt(x.at, bytesToMB(x.mean_rss_bytes))),
          },
          {
            label: live ? "active agents" : "active agents (max)",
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
              { label: "active", color: C_RUNNING, fill: true, points: s.map((x) => pt(x.sampled_at, x.active_runs)) },
              { label: "queued", color: C_ACCENT, fill: true, points: s.map((x) => pt(x.sampled_at, x.queued_runs)) },
            ]
          : [{ label: "active (max)", color: C_RUNNING, fill: true, points: b.map((x) => pt(x.at, x.active_runs_max)) }],
        yLeftFormat: countTick,
      };
    case "cpu": {
      const series: Series[] = [
        {
          label: live ? "process CPU" : "process CPU (p95)",
          color: C_ACCENT,
          points: live
            ? s.map((x) => pt(x.sampled_at, x.loomcycle_cpu_pct_x100 / 100))
            : b.map((x) => pt(x.at, x.p95_cpu_pct_x100 / 100)),
        },
      ];
      // The summary endpoint does not bucket the host's CPU.
      if (live && d.showHost) {
        series.push({
          label: "host CPU",
          color: C_MUTED,
          points: s.filter((x) => x.system_cpu_pct_x100 != null).map((x) => pt(x.sampled_at, (x.system_cpu_pct_x100 as number) / 100)),
        });
      }
      return { series, yLeftFormat: (v) => `${v.toFixed(0)}%`, yLeftDomain: [0, 100] };
    }
    case "goroutines":
      return {
        series: [{ label: "goroutines", color: C_GREEN, points: live ? s.map((x) => pt(x.sampled_at, x.loomcycle_num_goroutines)) : [] }],
        yLeftFormat: countTick,
      };
    case "heap":
      return {
        series: [
          { label: "heap alloc", color: C_ACCENT, points: live ? s.map((x) => pt(x.sampled_at, bytesToMB(x.loomcycle_heap_alloc_bytes))) : [] },
          { label: "heap in use", color: C_VIOLET, points: live ? s.map((x) => pt(x.sampled_at, bytesToMB(x.loomcycle_heap_inuse_bytes))) : [] },
        ],
        yLeftFormat: mbTick,
      };
    case "host-memory": {
      const withMem = live ? s.filter((x) => x.system_mem_used_mb != null) : [];
      return {
        series: [
          { label: "used", color: C_ORANGE, points: withMem.map((x) => pt(x.sampled_at, x.system_mem_used_mb as number)) },
          {
            label: "available",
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
export function formatValue(key: MetricKey, v: number): string {
  switch (key) {
    case "memory":
    case "heap":
    case "host-memory":
      return formatMB(v);
    case "cpu":
      return `${v.toFixed(1)}%`;
    default:
      return Math.round(v).toLocaleString();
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

export function windowText(mode: ActivityMode): string {
  return mode === "live" ? "the last 15 minutes, every 5 s" : `the last ${mode}, in buckets`;
}

export function formatMB(v: number): string {
  return v >= 1024 ? `${(v / 1024).toFixed(2)} GB` : `${v.toFixed(0)} MB`;
}

export function xFormatForMode(mode: ActivityMode) {
  return (t: number) => {
    const d = new Date(t);
    const pad = (n: number) => String(n).padStart(2, "0");
    if (mode === "live" || mode === "1h") return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
    if (mode === "24h") return `${pad(d.getHours())}:${pad(d.getMinutes())}`;
    return `${d.getMonth() + 1}/${d.getDate()} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
  };
}

function pt(iso: string, y: number): SeriesPoint {
  return { t: Date.parse(iso), y };
}

function bytesToMB(b: number): number {
  return b / (1024 * 1024);
}
