// The Web UI's language preference (RFC HQ P7). The choice lives in the browser
// only (ruling D13): localStorage for the app, mirrored into a cookie so the
// server-rendered pages (sign-in gate, OAuth consent; P10) can follow it.
//
// While the translation is in beta (until P9), only an explicit choice switches
// the language: a browser that merely prefers Ukrainian still gets English,
// because most pages are not translated yet and a half-translated page is worse
// than an English one. P9 adds matching on navigator.languages.
//
// index.html sets <html lang> from the same storage key before React mounts.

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

/** The language this browser chose, or "en" when it chose none. */
export function storedLanguage(store: Store | null): Language {
  try {
    const v = store?.getItem(STORAGE_KEY) ?? null;
    return isLanguage(v) ? v : "en";
  } catch {
    return "en";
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
