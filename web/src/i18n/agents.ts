// The agents area's translator (RFC HQ P8b) and the message objects its lib
// helpers take. Each helper keeps its English as the default, so its own unit
// tests read the same; a component passes the object built here from its t.
import { useMemo } from "react";
import { useFormat, useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { agents } from "./en/agents";
import type { CheckMessages } from "../lib/teamCheck";
import type { ReachMessages } from "../lib/teamTenant";
import type { StartMessages } from "../lib/teamStart";
import type { LocalMessages } from "../lib/teamLocal";
import type { RowMessages } from "../pages/schedules/rows";
import type { WalkMessages } from "../lib/walkView";

export type AgentsT = TFunction<typeof agents>;

export function useAgentsT(): AgentsT {
  return useT(NAMESPACE, agents);
}

/** A duration in the run header's short form: "450ms", "1.5s", "2m 3s". */
export function useDuration(): (ms: number) => string {
  const t = useAgentsT();
  const f = useFormat();
  return useMemo(
    () => (ms: number) => {
      if (ms < 1000) return t("agents.duration.ms", { n: ms });
      if (ms < 60_000)
        return t("agents.duration.s", { n: f.number(ms / 1000, { minimumFractionDigits: 1, maximumFractionDigits: 1 }) });
      return t("agents.duration.ms2", { m: Math.floor(ms / 60_000), s: Math.round((ms % 60_000) / 1000) });
    },
    [t, f],
  );
}

/** A review hold's countdown: "1h 05m", "1m 05s", "9s", or "expiring". */
export function useCountdown(): (seconds: number) => string {
  const t = useAgentsT();
  return useMemo(
    () => (seconds: number) => {
      if (seconds <= 0) return t("agents.countdown.expiring");
      const h = Math.floor(seconds / 3600);
      const m = Math.floor((seconds % 3600) / 60);
      const s = seconds % 60;
      const pad = (n: number) => String(n).padStart(2, "0");
      if (h > 0) return t("agents.duration.hm", { h, m: pad(m) });
      return m > 0 ? t("agents.duration.ms2", { m, s: pad(s) }) : t("agents.duration.s", { n: s });
    },
    [t],
  );
}

export function checkMessages(t: AgentsT): CheckMessages {
  return {
    refused: (n) => t("agents.check.refused", { count: n }),
    unrunnable: (n) => t("agents.check.unrunnable", { count: n }),
    noChanges: (notes) => t("agents.check.noChanges", { notes }),
    ready: (notes) => t("agents.check.ready", { notes }),
    notes: (n) => (n > 0 ? t("agents.check.notes", { count: n }) : ""),
  };
}

export function reachMessages(t: AgentsT): ReachMessages {
  return {
    config: (key) => t("agents.reach.config", { key }),
    shared: (fromConfig, ownHasName) =>
      t("agents.reach.shared", {
        origin: t(fromConfig ? "agents.reach.originConfig" : "agents.reach.originShared"),
        run: t(ownHasName ? "agents.reach.runOwnHas" : "agents.reach.runInYours"),
      }),
    other: (tenant) => t("agents.reach.other", { tenant }),
  };
}

export function startMessages(t: AgentsT): StartMessages {
  return {
    notANumber: (label, value) => t("agents.start.notANumber", { label, value }),
    notJson: (label) => t("agents.start.notJson", { label }),
    tooLong: (bytes, max) => t("agents.start.tooLong", { bytes, max }),
    braces: () => t("agents.start.braces"),
    secret: () => t("agents.start.secret"),
    variable: (name, problem) => t("agents.start.variable", { name, problem }),
  };
}

export function localMessages(t: AgentsT): LocalMessages {
  return {
    model: (model) => t("agents.own.sum.model", { model }),
    providerTier: (provider, tier) => t("agents.own.sum.providerTier", { provider, tier }),
    tier: (tier) => t("agents.own.sum.tier", { tier }),
    defaultRouting: () => t("agents.own.sum.defaultRouting"),
    tools: (tools) => t("agents.own.sum.tools", { tools }),
    noTools: () => t("agents.own.sum.noTools"),
    noDescription: () => t("agents.own.sum.noDescription"),
    scope: (scope) => t("agents.own.sum.scope", { scope }),
    noScope: () => t("agents.own.sum.noScope"),
    noCadence: () => t("agents.own.sum.noCadence"),
    noChannel: () => t("agents.own.sum.noChannel"),
    hmacSecret: (env) => t("agents.own.sum.hmacSecret", { env }),
    hmacNoEnv: () => t("agents.own.sum.hmacNoEnv"),
    bearerToken: (env) => t("agents.own.sum.bearerToken", { env }),
    bearerNoEnv: () => t("agents.own.sum.bearerNoEnv"),
    noAuth: () => t("agents.own.sum.noAuth"),
    auth: (kind) => t("agents.own.sum.auth", { kind }),
  };
}

export function walkMessages(t: AgentsT): WalkMessages {
  return {
    captionVersion: (version) => t("agents.walk.captionVersion", { version }),
    captionRan: () => t("agents.walk.captionRan"),
    captionCurrent: () => t("agents.walk.captionCurrent"),
    ttlInvalid: () => t("agents.walk.ttlInvalid"),
  };
}

export function rowMessages(t: AgentsT): RowMessages {
  return {
    untilResumed: () => t("agents.rows.untilResumed"),
    until: (time) => t("agents.rows.until", { time }),
    noRuns: () => t("agents.rows.noRuns"),
    paused: (until) => t("agents.rows.paused", { until }),
    runningNow: () => t("agents.rows.runningNow"),
    lastCompleted: () => t("agents.rows.lastCompleted"),
    lastStatus: (status, error) =>
      error ? t("agents.rows.lastStatusError", { status, error }) : t("agents.rows.lastStatus", { status }),
    due: () => t("agents.rows.due"),
    justNow: () => t("agents.rows.justNow"),
    minutes: (n) => t("agents.rows.minutes", { n }),
    hours: (n) => t("agents.rows.hours", { n }),
    days: (n) => t("agents.rows.days", { n }),
    inTime: (time) => t("agents.rows.in", { time }),
    ago: (time) => t("agents.rows.ago", { time }),
    pausedShort: () => t("agents.rows.pausedShort"),
  };
}
