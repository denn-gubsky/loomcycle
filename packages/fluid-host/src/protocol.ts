// The client half of the surface host channel (docs/FLUIDUI.md, "The host
// channel, `$host`, tokens"). Every message is an object with `fluidHost: 1`
// and a `type`. Everything is data: nothing a page sends is run, opened or
// drawn as HTML.

/** The protocol version this package speaks. */
export const FLUID_HOST_VERSION = 1;

/** The page takes a title of at most this many characters. */
export const MAX_TITLE_CHARS = 200;

export type ColorScheme = "light" | "dark";

/** Design tokens for the page, name → CSS value. The page sets each one that
 *  passes its own checks as `--lc-<name>` and drops the rest. */
export type HostTokens = Readonly<Record<string, string>>;

/** The fields of a `context` message. A context is whole: the page removes
 *  the tokens a later one no longer carries. */
export interface HostContext {
  color_scheme: ColorScheme;
  locale: string;
  width: number;
  height: number;
  reduced_motion: boolean;
  /** Whether the page's sounds are off. Absent, the page keeps its own. */
  muted?: boolean;
  tokens?: Record<string, string>;
}

export type ClientMessage =
  | ({ fluidHost: 1; type: "context" } & HostContext)
  | { fluidHost: 1; type: "visibility"; visible: boolean };

/** What a page may tell its client. */
export type PageMessage =
  | { type: "ready" }
  | { type: "size"; height: number }
  | { type: "title"; title: string }
  | { type: "attention" }
  /** The person turned the page's sounds off or on. */
  | { type: "mute"; muted: boolean };

export function contextMessage(ctx: HostContext): ClientMessage {
  return { fluidHost: 1, type: "context", ...ctx };
}

export function visibilityMessage(visible: boolean): ClientMessage {
  return { fluidHost: 1, type: "visibility", visible };
}

/** parsePageMessage reads a message's data as one of the page messages,
 *  or null. It keeps only the fields the protocol names, each checked, so
 *  nothing else a page puts in a message reaches the caller. Whether the
 *  message came from the frame is the caller's check. */
export function parsePageMessage(data: unknown): PageMessage | null {
  if (!data || typeof data !== "object") return null;
  const d = data as Record<string, unknown>;
  if (d.fluidHost !== FLUID_HOST_VERSION) return null;
  switch (d.type) {
    case "ready":
      return { type: "ready" };
    case "attention":
      return { type: "attention" };
    case "mute":
      if (typeof d.muted !== "boolean") return null;
      return { type: "mute", muted: d.muted };
    case "size":
      if (typeof d.height !== "number" || !Number.isFinite(d.height) || d.height < 0) return null;
      return { type: "size", height: Math.round(d.height) };
    case "title":
      if (typeof d.title !== "string") return null;
      return { type: "title", title: plainTitle(d.title) };
    default:
      return null;
  }
}

/** plainTitle bounds a page's title as the protocol does: plain text without
 *  control characters, trimmed, at most 200 characters. The page already does
 *  this; the client does not rely on it. */
export function plainTitle(s: string): string {
  const clean = s.replace(/[\u0000-\u001f\u007f-\u009f]/g, " ").trim();
  return Array.from(clean).slice(0, MAX_TITLE_CHARS).join("").trim();
}

/** clampHeight keeps a height the page asks for inside the host's bounds. */
export function clampHeight(height: number, min: number, max: number): number {
  const lo = Math.max(0, Math.round(min));
  const hi = Math.max(lo, Math.round(max));
  return Math.min(hi, Math.max(lo, Math.round(height)));
}

/** hostTokens keeps the entries of a token map that are strings; the page
 *  checks names and values itself. Keys are sorted so that two maps with the
 *  same entries make the same message. */
export function hostTokens(tokens: HostTokens | undefined): Record<string, string> | undefined {
  if (!tokens) return undefined;
  const out: Record<string, string> = {};
  for (const name of Object.keys(tokens).sort()) {
    const value = tokens[name];
    if (typeof value === "string") out[name] = value;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}
