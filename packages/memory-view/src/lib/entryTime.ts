// The runtime serializes an unset time.Time as Go's zero value,
// "0001-01-01T00:00:00Z", rather than omitting it. So "has an expiry" cannot be
// read as "the field is non-empty": every key would then look like it expires,
// at the start of year 1. Anything at or before year 1 is the zero value.
export function setTime(t: string | undefined | null): string | null {
  if (!t) return null;
  if (t.startsWith("0001-01-01")) return null;
  const ms = Date.parse(t);
  if (Number.isNaN(ms)) return t;
  return new Date(ms).getUTCFullYear() <= 1 ? null : t;
}

// formatTime renders a wire timestamp in the viewer's locale, keeping the raw
// value when it does not parse (shown rather than hidden: it is still data).
export function formatTime(t: string): string {
  const ms = Date.parse(t);
  return Number.isNaN(ms) ? t : new Date(ms).toLocaleString();
}
