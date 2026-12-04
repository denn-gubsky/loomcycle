// MetricsDisabledEmpty — rendered when the server says metrics are
// off (either /healthz reports metrics_enabled: false on mount, or
// any /v1/_metrics request returns 503 with a typed-disabled
// result). Operator-facing copy explains how to turn it on.
//
// The server's own hint is shown as it came; the page's default one
// (DEFAULT_METRICS_DISABLED_HINT) is written in the page's language.
import { DEFAULT_METRICS_DISABLED_HINT } from "../../api";
import { useCostT } from "../../i18n/cost";

export interface MetricsDisabledEmptyProps {
  enableHint: string;
}

export default function MetricsDisabledEmpty({ enableHint }: MetricsDisabledEmptyProps) {
  const t = useCostT();
  const hint =
    enableHint === DEFAULT_METRICS_DISABLED_HINT
      ? t.rich("cost.activity.disabled.defaultHint", { setting: <code>{"metrics.enabled: true"}</code> })
      : <code>{enableHint}</code>;
  return (
    <div className="metrics-disabled">
      <div className="metrics-disabled-title">{t("cost.activity.disabled.title")}</div>
      <p className="metrics-disabled-body">{t.rich("cost.activity.disabled.body", { hint })}</p>
      <p className="metrics-disabled-body">
        {t.rich("cost.activity.disabled.host", { setting: <code>{"metrics.collect_system: true"}</code> })}
      </p>
    </div>
  );
}
