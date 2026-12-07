// The Web UI's language preference (RFC HQ P7). The choice lives in the browser
// only (ruling D13): localStorage for the app, mirrored into a cookie so the
// server-rendered pages (sign-in gate, OAuth consent; P10) can follow it.
//
// A reader who never chose gets the first of the browser's preferred languages
// (navigator.languages) that the UI has, else English. That guess is not
// stored, so a browser setting changed later still takes effect; only a choice
// in the menu is remembered. The server-rendered pages make the same guess from
// Accept-Language when the cookie is absent (P10).
//
// index.html makes the same choice for <html lang> before React mounts; keep
// the two in step.

export type Language = "en" | "uk" | "ru";

export const STORAGE_KEY = "loomcycle.lang";
export const COOKIE_NAME = "loomcycle.lang";
const COOKIE_MAX_AGE = 60 * 60 * 24 * 365;

/** The languages the menu offers, each named in its own language. */
export const LANGUAGES: readonly { code: Language; name: string }[] = [
  { code: "en", name: "English" },
  { code: "uk", name: "Українська" },
  { code: "ru", name: "Русский" },
];

export function isLanguage(v: unknown): v is Language {
  return v === "en" || v === "uk" || v === "ru";
}

type Store = Pick<Storage, "getItem" | "setItem">;

/** The language this browser chose, or null when it chose none. */
function chosenLanguage(store: Store | null): Language | null {
  try {
    const v = store?.getItem(STORAGE_KEY) ?? null;
    return isLanguage(v) ? v : null;
  } catch {
    return null;
  }
}

/** The first of the browser's preferred languages the UI has, by primary
 *  subtag ("uk-UA" is "uk"), or null. */
export function preferredLanguage(preferred: readonly string[]): Language | null {
  for (const tag of preferred) {
    const primary = tag.split("-")[0].toLowerCase();
    if (isLanguage(primary)) return primary;
  }
  return null;
}

/** The language to show: the reader's choice, else the browser's preference,
 *  else English. */
export function initialLanguage(store: Store | null, preferred: readonly string[]): Language {
  return chosenLanguage(store) ?? preferredLanguage(preferred) ?? "en";
}

/** The browser's preferred languages, most preferred first. */
export function browserLanguages(): readonly string[] {
  try {
    return navigator.languages?.length ? navigator.languages : [navigator.language];
  } catch {
    return [];
  }
}

/** The cookie that carries the choice to the server-rendered pages. */
export function languageCookie(lang: Language): string {
  return `${COOKIE_NAME}=${lang}; Path=/; Max-Age=${COOKIE_MAX_AGE}; SameSite=Lax`;
}

/** Records the choice: storage, the cookie and <html lang>. Storage may be
 *  blocked (a private window); the choice then lasts for this page. */
export function saveLanguage(lang: Language, store: Store | null, doc: Document): void {
  try {
    store?.setItem(STORAGE_KEY, lang);
  } catch {
    /* not remembered across reloads */
  }
  doc.cookie = languageCookie(lang);
  doc.documentElement.lang = lang;
}

export function browserStorage(): Storage | null {
  try {
    return window.localStorage;
  } catch {
    return null;
  }
}
