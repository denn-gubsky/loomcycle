import { useEffect, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import { useMvT } from "../i18n/text";
import type { MemoryScope, VerificationStats } from "../types";
import { useMemoryData } from "../lib/dataLayer";
import { coverageSummary } from "../lib/coverage";

// CoverageBar — how much of this scope's fact store is actually verified (RFC CC).
//
// It sits above the list it summarises because the two are unreadable apart: a row's
// "refused" badge means little without knowing whether anything is judged at all, and
// the share means little without the rows behind it.
//
// THE TWO UNVERIFIED POPULATIONS STAY SEPARATE. A fact with no span can never be
// verified by anyone — the transcript it came from may be gone — while one merely
// awaiting a judge can. Rolling them together would make the backlog look like something
// a pass can fix.
export default function CoverageBar({
  scope,
  scopeId,
  reloadKey,
}: {
  scope: MemoryScope;
  scopeId?: string;
  reloadKey?: number;
}) {
  const data = useMemoryData();
  const t = useMvT();
  const fmt = useFormat();
  const [stats, setStats] = useState<VerificationStats | null>(null);
  const [unavailable, setUnavailable] = useState(false);

  useEffect(() => {
    let cancelled = false;
    data
      .verificationStats(scope, scopeId ? { scopeId } : undefined)
      .then((s) => {
        if (!cancelled) {
          setStats(s);
          setUnavailable(false);
        }
      })
      .catch(() => {
        // An older runtime has no such op. A missing coverage strip is not worth an
        // error banner over a list that works — it just does not render.
        if (!cancelled) setUnavailable(true);
      });
    return () => {
      cancelled = true;
    };
  }, [data, scope, scopeId, reloadKey]);

  // Every "what should this say" decision lives in one tested place — see the helper
  // for which numbers are misleading when rendered naively.
  const summary = coverageSummary(stats);
  if (unavailable || summary.empty || !stats) return null;
  // A count in bold, with the plural form chosen by the same number.
  const counted = (key: Parameters<typeof t.rich>[0], count: number, vars: Record<string, string> = {}) =>
    t.rich(key, { ...vars, count, n: <strong>{fmt.number(count)}</strong> });
  const supported = stats.supported ?? 0;
  return (
    <div className="fact-coverage">
      <span>{counted("coverage.facts", stats.facts)}</span>
      <span>
        {/* Rendered from the SERVER's share, never recomputed: two definitions of
            "verified" would eventually disagree, and the server's is the one the
            gate uses. Absent on an empty store rather than shown as 0%. */}
        {summary.sharePct !== null
          ? counted("coverage.verifiedShare", supported, { share: fmt.percent(summary.sharePct / 100, 0) })
          : counted("coverage.verified", supported)}
      </span>
      {(stats.withheld ?? 0) > 0 && (
        <span title={t("coverage.refusedTitle")}>{counted("coverage.refused", stats.withheld ?? 0)}</span>
      )}
      {(stats.awaiting_judge ?? 0) > 0 && (
        <span title={t("coverage.awaitingTitle")}>{counted("coverage.awaiting", stats.awaiting_judge ?? 0)}</span>
      )}
      {(stats.unverifiable_no_span ?? 0) > 0 && (
        <span title={t("coverage.unverifiableTitle")}>
          {counted("coverage.unverifiable", stats.unverifiable_no_span ?? 0)}
        </span>
      )}
      {summary.showUnjudgedNote && <span className="fact-coverage-note">{t("coverage.unjudged")}</span>}
    </div>
  );
}
