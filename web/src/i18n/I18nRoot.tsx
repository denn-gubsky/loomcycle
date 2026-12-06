// The Web UI's i18n root (RFC HQ P7): the language this browser chose (see
// language.ts), the catalogs it needs, and the menu's way to change it.
import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from "react";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import type { CatalogBundle } from "@loomcycle/i18n/catalog";
import { loadBundles } from "./bundles";
import { browserLanguages, browserStorage, initialLanguage, saveLanguage, type Language } from "./language";

interface LanguageState {
  language: Language;
  setLanguage: (lang: Language) => void;
}

// Outside the root (a component under test) the page is English and the menu
// changes nothing.
const LanguageContext = createContext<LanguageState>({ language: "en", setLanguage: () => {} });

/** The language the reader chose, and the way to change it. */
export function useLanguage(): LanguageState {
  return useContext(LanguageContext);
}

export default function I18nRoot({ children }: { children: ReactNode }) {
  const [language, setChosen] = useState<Language>(() => initialLanguage(browserStorage(), browserLanguages()));
  // What the page renders in: it moves to the chosen language once that
  // language's catalogs have loaded, so a switch never shows a half-loaded page.
  const [rendered, setRendered] = useState<{ locale: Language; catalogs: CatalogBundle[] }>({
    locale: "en",
    catalogs: [],
  });

  useEffect(() => {
    let live = true;
    loadBundles(language).then(
      (catalogs) => live && setRendered({ locale: language, catalogs }),
      (err: unknown) => console.warn("loomcycle: could not load the", language, "catalogs", err),
    );
    return () => {
      live = false;
    };
  }, [language]);

  const setLanguage = useCallback((lang: Language) => {
    saveLanguage(lang, browserStorage(), document);
    setChosen(lang);
  }, []);

  const value = useMemo(() => ({ language, setLanguage }), [language, setLanguage]);

  return (
    <LanguageContext.Provider value={value}>
      <LoomcycleI18nProvider locale={rendered.locale} catalogs={rendered.catalogs}>
        {children}
      </LoomcycleI18nProvider>
    </LanguageContext.Provider>
  );
}
