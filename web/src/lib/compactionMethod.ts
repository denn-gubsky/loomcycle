// compactionMethod — a short label (plus tooltip lines) for what a run does with
// its context as the window fills: the retention mode, and when it distils.
//
// It reads the run's RECORDED compaction and context blocks (the run's spec:
// per-run overrides already merged over the agent's definition when the run
// started — the values a resume comes back on), and fills what neither set
// with the runtime's defaults.
//
// What the loop actually does, which the label has to match (internal/loop
// distillAtBoundary, backstopAvailable, stateful.go):
//   - append: compaction summarises at compaction.autocompact_at_pct. An UNSET
//     compaction.enabled still compacts there — the runtime's safety net — and
//     only an explicit `enabled: false` turns that off, leaving the Compact
//     button (and an exhaustion report) as the only recourse.
//   - recap: recaps evicted reasoning at context.autorecap_at_pct; compaction is
//     the fallback at its own threshold unless explicitly disabled.
//   - stateful: no transcript to summarise — the least significant state
//     entries are evicted at compaction.autocompact_at_pct, unless disabled.
//   - auto: resolved when the run starts — recap on a local model or an
//     interactive run, stateful otherwise. Only the interactive half is
//     knowable here.
// Every automatic trigger needs the provider to report a context window.

import { englishRunsT, type RunsT } from "../i18n/runs";

// The runtime's defaults, applied at use time when a field is unset. A copy —
// the UI renders before asking the server — kept honest by a test against a
// fixture generated from the Go constants (internal/config).
export const CONTEXT_DEFAULTS = {
  compaction: {
    autocompact_at_pct: 80,
    keep_first: true,
    keep_last_n: 4,
    target_percentage: 10,
  },
  context: {
    autorecap_at_pct: 80,
    keep_last_n: 6,
    mode: "append",
    reasoning: "recap",
    recap_max_chars: 512,
  },
};

export interface CompactionBlock {
  enabled?: boolean;
  target_percentage?: number;
  keep_last_n?: number;
  keep_first?: boolean;
  autocompact_at_pct?: number;
  model?: string;
  memory_flush?: boolean;
}

export interface ContextBlock {
  mode?: string;
  keep_last_n?: number;
  reasoning?: string;
  model?: string;
  autorecap_at_pct?: number;
  harvest_to_memory?: boolean;
}

export interface ContextMethod {
  label: string;
  details: string[];
}

// The label and the lines are in t's language (English by default); the
// field names and values in them (compaction.enabled: false, recap) stay as
// the config spells them.
export function contextMethod(
  spec: { compaction?: CompactionBlock | null; context?: ContextBlock | null },
  opts: { interactive?: boolean } = {},
  t: RunsT = englishRunsT,
): ContextMethod {
  const WINDOW_NOTE = t("runs.ctxMethod.windowNote");
  const c = spec.compaction ?? {};
  const x = spec.context ?? {};
  const D = CONTEXT_DEFAULTS;
  const compactAt = c.autocompact_at_pct ?? D.compaction.autocompact_at_pct;
  const compactionOff = c.enabled === false;
  let mode = x.mode || D.context.mode;
  let auto = false;
  const prefixed = (label: string) => (auto ? t("runs.ctxMethod.auto.prefix", { label }) : label);
  const details: string[] = [];

  if (mode === "auto") {
    if (!opts.interactive) {
      return {
        label: t("runs.ctxMethod.auto"),
        details: [t("runs.ctxMethod.auto.detail"), WINDOW_NOTE],
      };
    }
    details.push(t("runs.ctxMethod.auto.interactive"));
    auto = true;
    mode = "recap";
  }

  if (mode === "stateful") {
    details.push(t("runs.ctxMethod.stateful.detail"));
    if (compactionOff) {
      details.push(t("runs.ctxMethod.stateful.off"));
      return { label: prefixed(t("runs.ctxMethod.stateful")), details };
    }
    details.push(t("runs.ctxMethod.stateful.at", { pct: compactAt }));
    details.push(WINDOW_NOTE);
    return { label: prefixed(t("runs.ctxMethod.stateful.evicts", { pct: compactAt })), details };
  }

  if (mode === "recap") {
    const recapAt = x.autorecap_at_pct ?? D.context.autorecap_at_pct;
    const reasoning = x.reasoning || D.context.reasoning;
    details.push(
      t("runs.ctxMethod.recap.at", { pct: recapAt, reasoning, keep: x.keep_last_n ?? D.context.keep_last_n }),
    );
    if (x.model) details.push(t("runs.ctxMethod.recap.model", { model: x.model }));
    if (x.harvest_to_memory) details.push(t("runs.ctxMethod.recap.harvest"));
    details.push(
      compactionOff
        ? t("runs.ctxMethod.recap.noFallback")
        : t("runs.ctxMethod.recap.fallback", { pct: compactAt }),
    );
    if (!compactionOff) details.push(...summaryDetails(c, t));
    details.push(WINDOW_NOTE);
    return { label: prefixed(t("runs.ctxMethod.recap", { pct: recapAt })), details };
  }

  // append (and anything unrecognised, which the server would have refused).
  if (compactionOff) {
    return {
      label: t("runs.ctxMethod.manual"),
      details: [t("runs.ctxMethod.manual.detail"), ...summaryDetails(c, t)],
    };
  }
  details.push(
    c.enabled
      ? t("runs.ctxMethod.append.enabled", { pct: compactAt })
      : t("runs.ctxMethod.append.safetyNet", { pct: compactAt }),
  );
  details.push(...summaryDetails(c, t), WINDOW_NOTE);
  return { label: t("runs.ctxMethod.append", { pct: compactAt }), details };
}

// summaryDetails describes what one compaction keeps and how it summarises.
function summaryDetails(c: CompactionBlock, t: RunsT): string[] {
  const D = CONTEXT_DEFAULTS.compaction;
  const vars = { keep: c.keep_last_n ?? D.keep_last_n, target: c.target_percentage ?? D.target_percentage };
  const out = [(c.keep_first ?? D.keep_first) ? t("runs.ctxMethod.keepsFirst", vars) : t("runs.ctxMethod.keeps", vars)];
  if (c.model) out.push(t("runs.ctxMethod.summaryModel", { model: c.model }));
  if (c.memory_flush) out.push(t("runs.ctxMethod.memoryFlush"));
  return out;
}

/** The method of a run from its recorded spec (Agent.spec), or null when the
 *  spec cannot say: absent, or a no-trace run's record, which holds its
 *  retention and nothing else. Fields that are not the expected shape are
 *  ignored rather than trusted. */
export function contextMethodFromSpec(
  spec: unknown,
  opts: { interactive?: boolean } = {},
  t: RunsT = englishRunsT,
): ContextMethod | null {
  if (!spec || typeof spec !== "object") return null;
  const rec = spec as Record<string, unknown>;
  if (rec.retention === "none") return null;
  const obj = (v: unknown) => (v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : undefined);
  return contextMethod(
    { compaction: obj(rec.compaction) as CompactionBlock | undefined, context: obj(rec.context) as ContextBlock | undefined },
    opts,
    t,
  );
}
