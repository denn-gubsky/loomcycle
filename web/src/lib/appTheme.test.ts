// @vitest-environment happy-dom
import { readFileSync } from "node:fs";
import { afterEach, describe, expect, it, vi } from "vitest";
import { themeFromAddress } from "./appTheme";

// The theme an app names for the pages it sends a person to (RFC JJ). The
// page reads it before the first paint, so the inline script of index.html
// has its own copy of the rule: both are checked against the same addresses.

const html = readFileSync("index.html", "utf8");
const inline = new DOMParser().parseFromString(html, "text/html").querySelector("script:not([src])")!.textContent!;

const login = (theme: string) => "/ui/login?" + new URLSearchParams({ oauth: "client_id=acme-app&ui_theme=" + theme });

afterEach(() => {
  localStorage.clear();
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
  document.documentElement.removeAttribute("data-theme");
});

describe.each([
  [login("light"), "light"],
  [login("dark"), "dark"],
  [login("sepia"), ""],
  [login("dark") + "&error=login_failed&gate=idp", "dark"],
  ["/ui/login", ""],
  // Only the app's request names a theme, not the page's own address.
  ["/ui/login?ui_theme=light", ""],
  ["/ui/invite?app=acme-app&ui_theme=light", "light"],
  ["/ui/reset?app=acme-app&ui_theme=dark", "dark"],
  ["/ui/invite?ui_theme=light", ""],
  ["/ui/reset?app=acme-app&ui_theme=x", ""],
  // The console is never themed by an address.
  ["/ui/runs?app=acme-app&ui_theme=light&oauth=ui_theme%3Dlight", ""],
] as const)("the address %s", (address, want) => {
  it("names the theme " + (want || "of the person"), () => {
    const u = new URL(address, "http://x");
    expect(themeFromAddress(u.pathname, u.search)).toBe(want);
  });

  it("is painted by the inline script, over the person's own choice, which it keeps", () => {
    for (const own of ["light", "dark"]) {
      localStorage.setItem("loomcycle.theme", own);
      window.history.replaceState(null, "", address);
      new Function(inline)();
      expect(document.documentElement.getAttribute("data-theme")).toBe(want || own);
      expect(localStorage.getItem("loomcycle.theme")).toBe(own);
    }
  });
});
