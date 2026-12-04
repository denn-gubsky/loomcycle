import { useEffect, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import { listRetentionOverrides, RetentionOverride } from "../api";
import { useWebT } from "../i18n";

// While an operator has lifted the no-trace mode of an agent, runs of that
// agent are being stored. That is a deliberate, temporary state somebody
// switched on to debug, and it should be hard to forget: this banner sits
// above every page for as long as one is in force, and says until when.
//
// Rendered for an admin or a tenant operator only — the route refuses a
// member, and what is being debugged is not theirs to see.
const POLL_MS = 30_000;

export default function NoTraceOverrideBanner() {
  const [overrides, setOverrides] = useState<RetentionOverride[]>([]);
  const t = useWebT();
  const fmt = useFormat();

  useEffect(() => {
    let cancelled = false;
    const poll = async () => {
      try {
        const res = await listRetentionOverrides();
        if (!cancelled) setOverrides(res.overrides ?? []);
      } catch {
        // Not permitted, or no store: there is nothing to show.
        if (!cancelled) setOverrides([]);
      }
    };
    poll();
    const t = setInterval(poll, POLL_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, []);

  if (overrides.length === 0) return null;
  return (
    <div className="no-trace-override-banner" role="status">
      <strong>{t("banner.noTrace.lead", { count: overrides.length })}</strong>{" "}
      {overrides.map((o, i) => {
        const vars = { agent: <code>{o.agent}</code>, tenant: o.tenant, until: fmt.dateTime(o.until, "medium") };
        return (
          <span key={`${o.tenant}/${o.agent}`}>
            {i > 0 && "; "}
            {t.rich(o.tenant ? "banner.noTrace.entryTenant" : "banner.noTrace.entry", vars)}
            {o.set_by ? `, ${t("banner.noTrace.setBy", { who: o.set_by })}` : ""}
          </span>
        );
      })}
      . {t("banner.noTrace.tail")}
    </div>
  );
}
