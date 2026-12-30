import type { CSSProperties } from "react";

// An app's branding on loomcycle's own sign-in, invite and reset pages: the
// app's name, a logo, and one accent colour or colours per theme, from a
// config client's `branding` block (auth.clients.<id>.branding). The server
// validates them; they are checked again here because a colour is written into
// the page's CSS (a custom property, nowhere else) and the logo URL into an
// <img src>.

/** One theme's colours, each #rrggbb. The server derives accentText, muted,
 *  border and (when the app gives none) link, so that all of them read. */
export interface AppColors {
  accent: string;
  accentText: string;
  background: string;
  surface: string;
  text: string;
  muted: string;
  border: string;
  link: string;
}

export interface AppBranding {
  label: string;
  /** A same-origin path to the logo, "" for none. Only ever an <img src>:
   *  an SVG logo is never inlined into the page. */
  logoUrl: string;
  /** A #rrggbb colour, "" for none. */
  accent: string;
  /** The app's colours for each theme it gives any; loomcycle's otherwise. */
  colors: { light?: AppColors; dark?: AppColors };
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
    colors: parseColors(a.colors),
  };
}

function parseColors(raw: unknown): AppBranding["colors"] {
  const c = (raw && typeof raw === "object" ? raw : {}) as Record<string, unknown>;
  const out: AppBranding["colors"] = {};
  for (const theme of ["light", "dark"] as const) {
    const t = parseThemeColors(c[theme]);
    if (t) out[theme] = t;
  }
  return out;
}

/** A theme's colours, null unless every one is #rrggbb: some of them alone
 *  could leave text that does not read. */
function parseThemeColors(raw: unknown): AppColors | null {
  if (!raw || typeof raw !== "object") return null;
  const c = raw as Record<string, unknown>;
  const { accent, accent_text: accentText, background, surface, text, muted, border, link } = c;
  const all = { accent, accentText, background, surface, text, muted, border, link };
  return Object.values(all).every((v) => typeof v === "string" && ACCENT_RE.test(v)) ? (all as AppColors) : null;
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

/** The page's class and style for an app's colours: custom properties per
 *  theme, which the login-own rules in styles.css read for the theme the page
 *  is in. Nothing when the app gives no colours. */
export function brandedPage(app: AppBranding | null): { className: string; style?: CSSProperties } {
  const { light, dark } = app?.colors ?? {};
  if (!light && !dark) return { className: "login-page" };
  const classes = ["login-page"];
  const style = {};
  if (light) {
    classes.push("login-own-light");
    Object.assign(style, {
      "--login-light-accent": light.accent,
      "--login-light-accent-text": light.accentText,
      "--login-light-background": light.background,
      "--login-light-surface": light.surface,
      "--login-light-text": light.text,
      "--login-light-muted": light.muted,
      "--login-light-border": light.border,
      "--login-light-link": light.link,
    });
  }
  if (dark) {
    classes.push("login-own-dark");
    Object.assign(style, {
      "--login-dark-accent": dark.accent,
      "--login-dark-accent-text": dark.accentText,
      "--login-dark-background": dark.background,
      "--login-dark-surface": dark.surface,
      "--login-dark-text": dark.text,
      "--login-dark-muted": dark.muted,
      "--login-dark-border": dark.border,
      "--login-dark-link": dark.link,
    });
  }
  return { className: classes.join(" "), style };
}
