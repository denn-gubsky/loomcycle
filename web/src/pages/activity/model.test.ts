import { describe, expect, it } from "vitest";
import type { ProcessSample, SummaryBucket } from "../../api";
import { formatValue, hostAvailable, latestQueued, metricChart, readMode, stats } from "./model";

const MB = 1024 * 1024;

function sample(at: string, o: Partial<ProcessSample> = {}): ProcessSample {
  return {
    sampled_at: at,
    active_runs: 0,
    queued_runs: 0,
    loomcycle_rss_bytes: 100 * MB,
    loomcycle_heap_alloc_bytes: 10 * MB,
    loomcycle_heap_inuse_bytes: 12 * MB,
    loomcycle_num_goroutines: 50,
    loomcycle_cpu_pct_x100: 250,
    ...o,
  };
}

describe("stats", () => {
  it("takes now from the newest point, whatever the order", () => {
    expect(
      stats([
        { t: 3, y: 30 },
        { t: 1, y: 10 },
        { t: 2, y: 50 },
      ]),
    ).toEqual({ now: 30, min: 10, max: 50, mean: 30, count: 3 });
  });
  it("has nothing to say about no points", () => {
    expect(stats([])).toBeUndefined();
  });
});

describe("metricChart", () => {
  const samples = [
    sample("2026-12-04T08:00:00Z", { active_runs: 1, queued_runs: 2, system_cpu_pct_x100: 4000 }),
    sample("2026-12-04T08:00:05Z", { active_runs: 3, loomcycle_cpu_pct_x100: 1250 }),
  ];
  const buckets: SummaryBucket[] = [
    { at: "2026-12-04T07:00:00Z", mean_rss_bytes: 200 * MB, max_rss_bytes: 300 * MB, p95_cpu_pct_x100: 900, active_runs_max: 4, sample_count: 12 },
  ];

  it("charts memory in MB against active agents on the right axis", () => {
    const c = metricChart("memory", { samples, buckets: [], mode: "live", showHost: false });
    expect(c.series[0]!.points.map((p) => p.y)).toEqual([100, 100]);
    expect(c.series[1]!.yAxis).toBe("right");
    expect(c.series[1]!.points.map((p) => p.y)).toEqual([1, 3]);
  });

  it("reads the bucketed fields in a summary window", () => {
    const d = { samples: [], buckets, mode: "1h" as const, showHost: false };
    expect(metricChart("memory", d).series[0]!.points[0]!.y).toBe(200);
    expect(metricChart("cpu", d).series[0]!.points[0]!.y).toBe(9);
    expect(metricChart("runs", d).series).toHaveLength(1);
  });

  it("draws the host CPU only when asked, and only live", () => {
    expect(metricChart("cpu", { samples, buckets: [], mode: "live", showHost: false }).series).toHaveLength(1);
    const withHost = metricChart("cpu", { samples, buckets: [], mode: "live", showHost: true });
    expect(withHost.series[1]!.points.map((p) => p.y)).toEqual([40]);
    expect(metricChart("cpu", { samples: [], buckets, mode: "1h", showHost: true }).series).toHaveLength(1);
  });

  it("stacks queued runs over active ones in the live window", () => {
    const c = metricChart("runs", { samples, buckets: [], mode: "live", showHost: false });
    expect(c.series.map((s) => s.label)).toEqual(["active", "queued"]);
    expect(c.series.every((s) => s.fill)).toBe(true);
  });
});

describe("formatValue / hostAvailable / latestQueued / readMode", () => {
  it("formats each metric in its unit", () => {
    expect(formatValue("memory", 2048)).toBe("2.00 GB");
    expect(formatValue("cpu", 3.14159)).toBe("3.1%");
    expect(formatValue("goroutines", 1234.4)).toBe((1234).toLocaleString());
  });
  it("knows the host figures only from a sample that carries them", () => {
    expect(hostAvailable([sample("2026-12-04T08:00:00Z")])).toBe(false);
    expect(hostAvailable([sample("2026-12-04T08:00:00Z", { system_mem_used_mb: 4000 })])).toBe(true);
  });
  it("reads the queue from the newest sample", () => {
    expect(
      latestQueued([sample("2026-12-04T08:00:05Z", { queued_runs: 0 }), sample("2026-12-04T08:00:00Z", { queued_runs: 7 })]),
    ).toBe(0);
    expect(latestQueued([])).toBe(0);
  });
  it("falls back to live for an unknown stored window", () => {
    expect(readMode("24h")).toBe("24h");
    expect(readMode("bogus")).toBe("live");
    expect(readMode(null)).toBe("live");
  });
});
