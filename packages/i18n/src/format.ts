import { safeLocale } from "./message";
import type { Locale } from "./types";

// React-free: part of the `catalog` entry, usable from server code. The hook
// that binds these to the provider's locale is useFormat (provider.tsx).

export type DateInput = Date | number | string;
export type DateStyle = "short" | "medium" | "long";

/** Locale-bound formatters. Every number, date, size and list a component shows
 *  goes through these, so it matches the language of the text around it rather
 *  than the browser's own locale (RFC HQ D9). A date that does not parse never
 *  throws: it renders as its input string (or "" for an invalid Date), so one
 *  malformed timestamp from a server cannot take down the page. */
export interface Formatters {
  readonly locale: Locale;
  readonly timeZone?: string;
  number(n: number, opts?: Intl.NumberFormatOptions): string;
  /** 0.125 → "12.5%" / "12,5 %". */
  percent(fraction: number, maximumFractionDigits?: number): string;
  /** 12345 → "12.3K" / "12,3 тис." */
  compact(n: number): string;
  /** 1536 → "1.5 kB" / "1,5 кБ". Powers of 1024 (the unit label is Intl's
   *  kilobyte/megabyte, as most file managers show binary sizes). */
  bytes(n: number): string;
  date(d: DateInput, style?: DateStyle): string;
  time(d: DateInput, withSeconds?: boolean): string;
  dateTime(d: DateInput, style?: DateStyle): string;
  /** A moment relative to `now`: "3 minutes ago" / "3 хвилини тому", "yesterday". */
  relative(d: DateInput, now?: DateInput): string;
  /** ["a","b","c"] → "a, b, and c" / "a, b і c". */
  list(items: readonly string[], type?: "conjunction" | "disjunction"): string;
}

const cache = new Map<string, Formatters>();

function toDate(d: DateInput): Date | undefined {
  const date = d instanceof Date ? d : new Date(d);
  return Number.isNaN(date.getTime()) ? undefined : date;
}

function unparsed(d: DateInput): string {
  return d instanceof Date ? "" : String(d);
}

const BYTE_UNITS = ["byte", "kilobyte", "megabyte", "gigabyte", "terabyte", "petabyte"] as const;

// Units for relative time, smallest first: its length in seconds, and how many
// of it make the next unit. A value is shown in the largest unit it reaches,
// then rounded; when rounding reaches the next unit ("60 seconds", "24 hours",
// "12 months") it is shown in that unit instead.
const RELATIVE: ReadonlyArray<{ unit: Intl.RelativeTimeFormatUnit; secs: number; carry: number }> = [
  { unit: "second", secs: 1, carry: 60 },
  { unit: "minute", secs: 60, carry: 60 },
  { unit: "hour", secs: 3600, carry: 24 },
  { unit: "day", secs: 86400, carry: 7 },
  // A month is 30 days: "4 weeks" is the most a week count shows before months.
  { unit: "week", secs: 7 * 86400, carry: Infinity },
  { unit: "month", secs: 30 * 86400, carry: 12 },
  { unit: "year", secs: 365 * 86400, carry: Infinity },
];

export function formattersFor(locale: Locale, timeZone?: string): Formatters {
  const cacheKey = `${locale}\u0000${timeZone ?? ""}`;
  const hit = cache.get(cacheKey);
  if (hit) return hit;
  const tag = safeLocale(locale);
  const nf = new Intl.NumberFormat(tag);
  const compactNf = new Intl.NumberFormat(tag, { notation: "compact", maximumFractionDigits: 1 });
  const rtf = new Intl.RelativeTimeFormat(tag, { numeric: "auto" });
  const dateFmts = new Map<string, Intl.DateTimeFormat>();
  const dtf = (key: string, opts: Intl.DateTimeFormatOptions) => {
    let f = dateFmts.get(key);
    if (!f) {
      f = new Intl.DateTimeFormat(tag, safeZone({ ...opts, timeZone }));
      dateFmts.set(key, f);
    }
    return f;
  };
  const formatDate = (key: string, opts: Intl.DateTimeFormatOptions, d: DateInput) => {
    const date = toDate(d);
    return date ? dtf(key, opts).format(date) : unparsed(d);
  };
  const f: Formatters = {
    locale,
    timeZone,
    number: (n, opts) => (opts ? new Intl.NumberFormat(tag, opts).format(n) : nf.format(n)),
    percent: (fraction, digits = 1) =>
      new Intl.NumberFormat(tag, { style: "percent", maximumFractionDigits: digits }).format(fraction),
    compact: (n) => compactNf.format(n),
    bytes: (n) => {
      let v = Math.abs(n);
      let i = 0;
      while (v >= 1024 && i < BYTE_UNITS.length - 1) {
        v /= 1024;
        i++;
      }
      // 1048575 bytes is 1023.999 kB, which rounds to "1,024 kB": carry it.
      const digits = i === 0 ? 0 : 1;
      if (i < BYTE_UNITS.length - 1 && Number(v.toFixed(digits)) >= 1024) {
        v /= 1024;
        i++;
      }
      return new Intl.NumberFormat(tag, {
        style: "unit",
        unit: BYTE_UNITS[i],
        unitDisplay: "short",
        maximumFractionDigits: i === 0 ? 0 : 1,
      }).format(n < 0 ? -v : v);
    },
    date: (d, style = "medium") => formatDate(`d:${style}`, { dateStyle: style }, d),
    time: (d, withSeconds = false) =>
      formatDate(`t:${withSeconds}`, { timeStyle: withSeconds ? "medium" : "short" }, d),
    dateTime: (d, style = "medium") => formatDate(`dt:${style}`, { dateStyle: style, timeStyle: "short" }, d),
    relative: (d, now = Date.now()) => {
      const date = toDate(d);
      const base = toDate(now);
      if (!date || !base) return date ? "" : unparsed(d);
      const diff = (date.getTime() - base.getTime()) / 1000;
      const abs = Math.abs(diff);
      let i = 0;
      while (i < RELATIVE.length - 1 && abs >= RELATIVE[i + 1].secs) i++;
      let value = Math.round(abs / RELATIVE[i].secs);
      if (value >= RELATIVE[i].carry && i < RELATIVE.length - 1) {
        i++;
        value = Math.max(1, Math.round(abs / RELATIVE[i].secs));
      }
      return rtf.format(diff < 0 ? -value : value, RELATIVE[i].unit);
    },
    list: (items, type = "conjunction") => new Intl.ListFormat(tag, { type }).format(items),
  };
  cache.set(cacheKey, f);
  return f;
}

// An unknown IANA zone makes DateTimeFormat throw; like an unknown locale, it
// degrades (to the runtime's zone) instead of crashing the page.
function safeZone(opts: Intl.DateTimeFormatOptions): Intl.DateTimeFormatOptions {
  if (!opts.timeZone) {
    const { timeZone: _drop, ...rest } = opts;
    void _drop;
    return rest;
  }
  try {
    new Intl.DateTimeFormat("en", { timeZone: opts.timeZone });
    return opts;
  } catch {
    const { timeZone: _drop, ...rest } = opts;
    void _drop;
    return rest;
  }
}
