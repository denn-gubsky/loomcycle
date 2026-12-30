import { useEffect } from "react";
import { type Theme, applyTheme, resolveTheme } from "../hooks/useTheme";
import { appFromSearch } from "./appBranding";
import { appSignInRequest } from "./appSignIn";

// The theme an app names for the pages it sends a person to (RFC JJ):
// ui_theme in the authorize query a sign-in page was handed, or in the address
// of an invite or reset link that names an app. It lasts for that page only:
// the person's own choice (loomcycle.theme) is never written.

/** "light" or "dark", "" for any other value. */
export function parseTheme(v: unknown): Theme | "" {
  return v === "light" || v === "dark" ? v : "";
}

/** The theme an address asks for, "" for none. The inline script of
 *  index.html applies the same rule before the first paint. */
export function themeFromAddress(pathname: string, search: string): Theme | "" {
  if (pathname.endsWith("/ui/login")) return parseTheme(new URLSearchParams(appSignInRequest(search)).get("ui_theme"));
  if (/\/ui\/(invite|reset)$/.test(pathname) && appFromSearch(search)) {
    return parseTheme(new URLSearchParams(search).get("ui_theme"));
  }
  return "";
}

/** Shows the page in the app's theme, or in the person's own for "". Pass
 *  null until the server has said which app the page is for: the first
 *  paint's theme then stays. Leaving the page gives the person's theme back. */
export function useAppTheme(theme: Theme | "" | null): void {
  useEffect(() => {
    if (theme !== null) applyTheme(theme || resolveTheme());
  }, [theme]);
  useEffect(() => () => applyTheme(resolveTheme()), []);
}
