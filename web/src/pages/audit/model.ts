// Pure helpers for the Audit page (/audit): the row's time label, the payload
// preview and pretty form, and the pager's arithmetic.

export const PAGE_SIZE = 50;

// Event types that mean something went wrong; their rows carry a warning mark.
const WARN_TYPES = new Set(["error", "fallback_suppressed"]);

export function isWarnType(type: string): boolean {
  return WARN_TYPES.has(type);
}

const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const pad = (n: number) => String(n).padStart(2, "0");

// rowTime is the list row's short time in local time: HH:MM:SS for an event from
// today, "Mon D HH:MM" for an older one. The row's tooltip carries the full stamp.
// In another locale the older one is that locale's short month and day, with
// the same 24-hour time.
export function rowTime(iso: string, now: Date = new Date(), locale = "en"): string {
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  const sameDay =
    d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  if (sameDay) return `${hm}:${pad(d.getSeconds())}`;
  if (locale !== "en") {
    try {
      return `${new Intl.DateTimeFormat(locale, { month: "short", day: "numeric" }).format(d)} ${hm}`;
    } catch {
      // An unknown locale tag falls back to the English form.
    }
  }
  return `${MONTHS[d.getMonth()]} ${d.getDate()} ${hm}`;
}

// payloadPreview is the payload as one line of JSON, cut to max characters. Most
// payloads repeat the event's own type as their first key; the row already shows
// the type, so the preview leaves that key out.
export function payloadPreview(payload: unknown, type?: string, max = 160): string {
  let shown = payload;
  if (type && payload && typeof payload === "object" && !Array.isArray(payload)) {
    const rec = payload as Record<string, unknown>;
    if (rec.type === type) {
      const { type: _omit, ...rest } = rec;
      shown = rest;
    }
  }
  let s: string | undefined;
  try {
    s = JSON.stringify(shown);
  } catch {
    return "(unprintable)";
  }
  if (s === undefined) return "";
  return s.length > max ? s.slice(0, max) + "…" : s;
}

// payloadPretty is the payload as indented JSON for the detail pane.
export function payloadPretty(payload: unknown): string {
  try {
    return JSON.stringify(payload, null, 2) ?? "";
  } catch {
    return String(payload);
  }
}

// pageInfo is the pager's view of an offset into total events.
export function pageInfo(offset: number, total: number, size = PAGE_SIZE) {
  return {
    page: Math.floor(offset / size) + 1,
    pages: Math.max(1, Math.ceil(total / size)),
    hasPrev: offset > 0,
    hasNext: offset + size < total,
  };
}

// toRFC3339 turns an <input type="datetime-local"> value (local "YYYY-MM-DDTHH:MM")
// into the RFC 3339 instant the server filters on; empty or invalid gives "".
export function toRFC3339(local: string): string {
  if (!local) return "";
  const d = new Date(local);
  if (isNaN(d.getTime())) return "";
  return d.toISOString();
}
