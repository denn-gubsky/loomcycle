import type { CSSProperties } from "react";

// An app's branding on loomcycle's own sign-in, invite and reset pages: the
// app's name, a logo and one accent colour, from a config client's
// `branding` block (auth.clients.<id>.branding). The server validates both;
// they are checked again here because the accent is written into the page's
// CSS (a custom property, nowhere else) and the logo URL into an <img src>.

export interface AppBranding {
  label: string;
  /** A same-origin path to the logo, "" for none. Only ever an <img src>:
   *  an SVG logo is never inlined into the page. */
  logoUrl: string;
  /** A #rrggbb colour, "" for none. */
  accent: string;
}

const ACCENT_RE = /^#[0-9a-fA-F]{6}$/;
const LOGO_URL_RE = /^\/v1\/_oauth\/clients\/[a-z0-9][a-z0-9_-]{0,47}\/logo$/;
const APP_ID_RE = /^[a-z0-9][a-z0-9_-]{0,47}$/;

/** Reads a server's app branding defensively: a field of the wrong shape is
 *  treated as absent, and a missing label means no app at all. */
export function parseAppBranding(raw: unknown): AppBranding | null {
  if (!raw || typeof raw !== "object") return null;
  const a = raw as Record<string, unknown>;
  if (typeof a.label !== "string" || a.label === "") return null;
  return {
    label: a.label,
    logoUrl: typeof a.logo_url === "string" && LOGO_URL_RE.test(a.logo_url) ? a.logo_url : "",
    accent: typeof a.accent === "string" && ACCENT_RE.test(a.accent) ? a.accent : "",
  };
}

/** The app id an invite or reset link names in its query (?app=), "" when
 *  it names none or something that is not a client id. */
export function appFromSearch(search: string): string {
  const app = new URLSearchParams(search).get("app") ?? "";
  return APP_ID_RE.test(app) ? app : "";
}

/** The text colour that reads best on a button of the accent colour: black
 *  or white, whichever has the higher WCAG contrast against it. The button
 *  is the accent in both themes, so the choice does not depend on the theme. */
export function accentTextColor(accent: string): "#000000" | "#ffffff" {
  if (!ACCENT_RE.test(accent)) return "#ffffff";
  const channel = (i: number) => {
    const c = parseInt(accent.slice(i, i + 2), 16) / 255;
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  };
  const l = 0.2126 * channel(1) + 0.7152 * channel(3) + 0.0722 * channel(5);
  const onBlack = (l + 0.05) / 0.05;
  const onWhite = 1.05 / (l + 0.05);
  return onBlack >= onWhite ? "#000000" : "#ffffff";
}

/** The card's class and style for an app's accent: the two custom
 *  properties the branded rules in styles.css read. Nothing when the app
 *  has no accent, so an unbranded page is unchanged. */
export function brandedCard(app: AppBranding | null): { className: string; style?: CSSProperties } {
  if (!app || !ACCENT_RE.test(app.accent)) return { className: "login-card" };
  return {
    className: "login-card login-branded",
    style: { "--login-accent": app.accent, "--login-accent-fg": accentTextColor(app.accent) } as CSSProperties,
  };
}
