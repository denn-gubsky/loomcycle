import type { TranscriptionEventInfo } from "../api";
import { formattersFor } from "@loomcycle/i18n/catalog";
import { englishRunsT, type RunsT } from "../i18n/runs";

// transcriptionLine is the one line a `transcription` event renders as, in the
// run page's cards and the terminal alike: which file was read, how much of it,
// by what, for how much, and how it ended. A dry run is an estimate and says
// so; the run, the output and the tokens stay in the expanded view.
export function transcriptionLine(t: TranscriptionEventInfo | undefined, tr: RunsT = englishRunsT): string {
  if (!t) return tr("runs.terminal.transcription");
  const what =
    t.purpose === "stt"
      ? tr("runs.terminal.transcription.stt")
      : t.purpose === "ocr"
        ? "OCR"
        : t.purpose || tr("runs.terminal.transcription");
  const parts = [`${what} ${baseName(t.ref)}`];
  const units = unitsOf(t, tr);
  if (units) parts.push(units);
  const by = t.model || t.engine;
  if (by) parts.push(by);
  if (t.cost !== undefined && t.cost !== null) parts.push(`${t.dry_run ? "~" : ""}${money(t.cost, t.currency)}`);
  parts.push(outcome(t, tr));
  return `⟲ ${parts.join(" · ")}`;
}

// transcriptionDetail is the expanded record: every field, an unpriced pass
// named as such rather than left blank.
export function transcriptionDetail(t: TranscriptionEventInfo, tr: RunsT = englishRunsT): string {
  const lines = [`ref: ${t.ref}`];
  if (t.out) lines.push(`out: ${t.out}`);
  lines.push(`purpose: ${t.purpose}`, `engine: ${t.engine}`);
  if (t.provider || t.model) lines.push(`model: ${[t.provider, t.model].filter(Boolean).join("/")}`);
  const units = unitsOf(t, tr);
  if (units) lines.push(`units: ${units}`);
  if (t.input_tokens || t.output_tokens) lines.push(`tokens: ${t.input_tokens ?? 0} in / ${t.output_tokens ?? 0} out`);
  lines.push(`cost: ${t.cost !== undefined && t.cost !== null ? money(t.cost, t.currency) : tr("runs.terminal.transcription.unpriced")}`);
  lines.push(`status: ${t.status}${t.dry_run ? tr("runs.terminal.transcription.dryRun") : ""}`);
  if (t.error) lines.push(`error: ${t.error}`);
  if (t.run_id) lines.push(`run_id: ${t.run_id}`);
  return lines.join("\n");
}

// outcome is the line's last part: the status, with a short form of the
// reason when the pass failed or stopped early. The whole reason is in the
// expanded view.
function outcome(t: TranscriptionEventInfo, tr: RunsT): string {
  let status = t.status || "?";
  if (t.error && (status === "failed" || status === "partial")) status += `: ${shorten(t.error, ERROR_ON_LINE)}`;
  if (!t.dry_run) return status;
  const estimate = tr("runs.terminal.transcription.estimate");
  return t.status === "ok" ? estimate : `${estimate} · ${status}`;
}

const ERROR_ON_LINE = 60;

function shorten(s: string, max: number): string {
  const one = s.replace(/\s+/g, " ").trim();
  return one.length > max ? `${one.slice(0, max - 1)}…` : one;
}

function unitsOf(t: TranscriptionEventInfo, tr: RunsT): string {
  if (t.pages) return tr("runs.terminal.transcription.pages", { count: t.pages });
  if (t.seconds) {
    const one = (n: number) => formattersFor(tr.locale).number(n, { minimumFractionDigits: 1, maximumFractionDigits: 1 });
    return t.seconds >= 60
      ? tr("runs.terminal.transcription.minutes", { n: one(t.seconds / 60) })
      : tr("runs.terminal.transcription.seconds", { n: one(t.seconds) });
  }
  return "";
}

// money keeps a sub-cent cost readable: two significant digits below a cent,
// two decimals above.
function money(cost: number, currency?: string): string {
  const n = cost === 0 ? "0" : cost < 0.01 ? cost.toPrecision(2) : cost.toFixed(2);
  return !currency || currency === "USD" ? `$${n}` : `${n} ${currency}`;
}

function baseName(ref: string): string {
  if (!ref) return "?";
  const i = Math.max(ref.lastIndexOf("/"), ref.lastIndexOf(":"));
  return ref.slice(i + 1) || ref;
}
