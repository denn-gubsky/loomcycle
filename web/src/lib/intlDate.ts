import type { Formatters } from "@loomcycle/i18n/catalog";

// dateTimeFormat is an Intl.DateTimeFormat for the page's locale (a Formatters
// from useFormat) with options the formatters' fixed styles do not cover: a
// chart's tick, a UTC bucket. The formatters' time zone applies unless the
// options name one. A tag Intl rejects ("uk_UA" from a host, a typo) degrades to
// English rather than crashing the page, as the formatters themselves do.
export function dateTimeFormat(f: Formatters, opts: Intl.DateTimeFormatOptions): Intl.DateTimeFormat {
  const withZone = f.timeZone && !opts.timeZone ? { ...opts, timeZone: f.timeZone } : opts;
  try {
    return new Intl.DateTimeFormat(f.locale.trim().replace(/_/g, "-"), withZone);
  } catch {
    return new Intl.DateTimeFormat("en", opts);
  }
}
