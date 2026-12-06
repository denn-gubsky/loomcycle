import {
  contextLevel,
  fixed,
  formatCount,
  formatRate,
  type RunMetrics,
} from "../lib/runMetrics";
import { useFormat } from "@loomcycle/i18n";
import { useRunsT } from "../i18n/runs";

// RunMetricsBar is the live run pane's metrics strip: the provider/model that
// served the latest call (so a provider fallback shows), cumulative ▲ input /
// ▼ output, tokens per second, and the context gauge. Everything comes from
// the run's usage frames (lib/runMetrics); nothing renders until there is
// something to say.
export default function RunMetricsBar({
  metrics,
  running,
  knownWindow,
}: {
  metrics: RunMetrics;
  running: boolean;
  // The window a run of this agent starts with, when the caller knows it up
  // front (the agent library reports it) — so the gauge has a ceiling before
  // the first call reports one. The run's own report wins once it arrives.
  knownWindow?: number;
}) {
  const t = useRunsT();
  const num = useFormat().number;
  const ctxMax = metrics.maxContextTokens || knownWindow || 0;
  const serving = [metrics.provider, metrics.model].filter(Boolean).join("/");
  if (metrics.calls === 0 && ctxMax <= 0 && metrics.streamingTokPerSec <= 0) return null;
  return (
    <div className="run-metrics">
      {serving && (
        <span className="run-metrics-item run-metrics-model" title={t("runs.metrics.serving.title")}>
          {serving}
        </span>
      )}
      {metrics.calls > 0 && (
        <>
          <span
            className="run-metrics-item"
            title={
              t("runs.metrics.input.title", { count: metrics.calls }) +
              (metrics.cacheReadTokens ? t("runs.metrics.input.cache", { cache: metrics.cacheReadTokens }) : "")
            }
          >
            ▲ {formatCount(metrics.inputTokens, num)}
          </span>
          <span className="run-metrics-item" title={t("runs.metrics.output.title")}>
            ▼ {formatCount(metrics.outputTokens, num)}
          </span>
        </>
      )}
      <RunRate metrics={metrics} mode={running ? "live" : "average"} />
      <ContextMeter used={metrics.contextTokens} max={ctxMax} />
    </div>
  );
}

// RunRate renders output tokens per second. "live" is the live pane while the
// run is going: a call still streaming shows a provisional "~N tok/s" estimate
// from its streamed text (lib/runMetrics streamingEstimate), and otherwise the
// latest call's server-timed rate, which replaces the estimate the moment that
// call's usage frame arrives. "latest" is the latest timed call only; "average"
// is the run's, over every timed call, and says so.
export function RunRate({ metrics, mode }: { metrics: RunMetrics; mode: "live" | "latest" | "average" }) {
  const t = useRunsT();
  const num = useFormat().number;
  const avg = t("runs.metrics.average", {
    rate: formatRate(metrics.avgTokPerSec, num),
    tokens: metrics.timedOutputTokens,
    seconds: fixed(metrics.generationMs / 1000, 1, num),
  });
  if (mode === "live" && metrics.streamingTokPerSec > 0) {
    return (
      <span
        className="run-metrics-item run-metrics-rate live provisional"
        title={
          t("runs.metrics.estimate.title") +
          (metrics.timedOutputTokens > 0 ? t("runs.metrics.estimate.average", { average: avg }) : "")
        }
      >
        {t("runs.metrics.estimate", { rate: Math.round(metrics.streamingTokPerSec) })}
      </span>
    );
  }
  const rate = mode === "average" ? metrics.avgTokPerSec : metrics.lastCallTokPerSec;
  if (rate <= 0) return null;
  return (
    <span
      className={mode === "average" ? "run-metrics-item run-metrics-rate" : "run-metrics-item run-metrics-rate live"}
      title={
        mode === "average"
          ? t("runs.metrics.average.title", { average: avg })
          : t("runs.metrics.latest.title", { average: avg })
      }
    >
      {mode === "average"
        ? t("runs.metrics.rateAverage", { rate: formatRate(rate, num) })
        : t("runs.metrics.rate", { rate: formatRate(rate, num) })}
    </span>
  );
}

// ContextMeter renders how much of the context window the latest call's
// prompt filled: a thin bar + "ctx used / window (pct%)", amber above 80% and
// red from 95%. Before any call has been measured it shows the window alone
// ("ctx — / 200k"); with no known window it shows only the size, with no bar —
// a window of 0 means unknown, not empty.
export function ContextMeter({ used, max }: { used: number; max: number }) {
  const t = useRunsT();
  const num = useFormat().number;
  if (max <= 0) {
    if (used <= 0) return null;
    return (
      <span className="ctx-gauge" title={t("runs.metrics.ctx.unknown.title", { used })}>
        {t("runs.metrics.ctx", { used: formatCount(used, num) })}
      </span>
    );
  }
  const pct = Math.min(100, Math.round((used / max) * 100));
  const level = contextLevel((used / max) * 100);
  return (
    <span
      className="ctx-gauge"
      title={
        used > 0
          ? t("runs.metrics.ctx.filled.title", { used, max })
          : t("runs.metrics.ctx.empty.title", { max })
      }
    >
      <span className="ctx-bar">
        <span className="ctx-bar-fill" data-level={level} style={{ width: `${used > 0 ? pct : 0}%` }} />
      </span>
      {used > 0
        ? t("runs.metrics.ctx.gauge", { used: formatCount(used, num), max: formatCount(max, num), pct })
        : t("runs.metrics.ctx.empty", { max: formatCount(max, num) })}
    </span>
  );
}
