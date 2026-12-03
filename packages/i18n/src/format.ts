import { useContext, useMemo } from "react";
import { I18nContext } from "./context";
import { safeLocale } from "./message";
import type { Locale } from "./types";

export type DateInput = Date | number | string;
export type DateStyle = "short" | "medium" | "long";

/** Locale-bound formatters. Every number, date, size and list a component shows
 *  goes through these, so it matches the language of the text around it rather
 *  than the browser's own locale (RFC HQ D9). */
export interface Formatters {
  readonly locale: Locale;
  number(n: number, opts?: Intl.NumberFormatOptions): string;
  /** 0.125 → "12.5%" / "12,5 %". */
  percent(fraction: number, maximumFractionDigits?: number): string;
  /** 12345 → "12.3K" / "12,3 тис." */
  compact(n: number): string;
  /** 1536 → "1.5 kB" / "1,5 кБ". Powers of 1024, as loomcycle's limits are. */
  bytes(n: number): string;
  date(d: DateInput, style?: DateStyle): string;
  time(d: DateInput, withSeconds?: boolean): string;
  dateTime(d: DateInput, style?: DateStyle): string;
  /** A moment relative to `now`: "3 minutes ago" / "3 хвилини тому", "yesterday". */
  relative(d: DateInput, now?: DateInput): string;
  /** ["a","b","c"] → "a, b, and c" / "a, b і c". */
  list(items: readonly string[], type?: "conjunction" | "disjunction"): string;
}

const cache = new Map<Locale, Formatters>();

function toDate(d: DateInput): Date {
  return d instanceof Date ? d : new Date(d);
}

const BYTE_UNITS = ["byte", "kilobyte", "megabyte", "gigabyte", "terabyte", "petabyte"] as const;

// Units for relative time, largest first, with their length in seconds. Months
// and years are calendar-approximate, which is what "3 months ago" means anyway.
const RELATIVE_STEPS: ReadonlyArray<[Intl.RelativeTimeFormatUnit, number]> = [
  ["year", 365 * 86400],
  ["month", 30 * 86400],
  ["week", 7 * 86400],
  ["day", 86400],
  ["hour", 3600],
  ["minute", 60],
  ["second", 1],
];

export function formattersFor(locale: Locale): Formatters {
  const hit = cache.get(locale);
  if (hit) return hit;
  const tag = safeLocale(locale);
  const nf = new Intl.NumberFormat(tag);
  const compactNf = new Intl.NumberFormat(tag, { notation: "compact", maximumFractionDigits: 1 });
  const rtf = new Intl.RelativeTimeFormat(tag, { numeric: "auto" });
  const dateFmts = new Map<string, Intl.DateTimeFormat>();
  const dtf = (key: string, opts: Intl.DateTimeFormatOptions) => {
    let f = dateFmts.get(key);
    if (!f) {
      f = new Intl.DateTimeFormat(tag, opts);
      dateFmts.set(key, f);
    }
    return f;
  };
  const f: Formatters = {
    locale,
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
      return new Intl.NumberFormat(tag, {
        style: "unit",
        unit: BYTE_UNITS[i],
        unitDisplay: "short",
        maximumFractionDigits: i === 0 ? 0 : 1,
      }).format(n < 0 ? -v : v);
    },
    date: (d, style = "medium") => dtf(`d:${style}`, { dateStyle: style }).format(toDate(d)),
    time: (d, withSeconds = false) =>
      dtf(`t:${withSeconds}`, { timeStyle: withSeconds ? "medium" : "short" }).format(toDate(d)),
    dateTime: (d, style = "medium") =>
      dtf(`dt:${style}`, { dateStyle: style, timeStyle: "short" }).format(toDate(d)),
    relative: (d, now = Date.now()) => {
      const diffSec = (toDate(d).getTime() - toDate(now).getTime()) / 1000;
      const abs = Math.abs(diffSec);
      for (const [unit, secs] of RELATIVE_STEPS) {
        if (abs >= secs || unit === "second") return rtf.format(Math.round(diffSec / secs), unit);
      }
      return rtf.format(0, "second");
    },
    list: (items, type = "conjunction") => new Intl.ListFormat(tag, { type }).format(items),
  };
  cache.set(locale, f);
  return f;
}

/** The formatters for the active locale. */
export function useFormat(): Formatters {
  const { locale } = useContext(I18nContext);
  return useMemo(() => formattersFor(locale), [locale]);
}
