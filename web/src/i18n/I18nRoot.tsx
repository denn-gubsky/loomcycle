// The Web UI's i18n root (RFC HQ P6): English, unless a reviewer asked for a
// package language with the hidden `?lang=` switch (see reviewLocale.ts).
import { useEffect, useState, type ReactNode } from "react";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import type { CatalogBundle } from "@loomcycle/i18n/catalog";
import { loadReviewBundles, reviewLocale } from "./reviewLocale";

function tabStorage(): Storage | null {
  try {
    return window.sessionStorage;
  } catch {
    return null; // storage blocked: the switch then lasts one page load
  }
}

export default function I18nRoot({ children }: { children: ReactNode }) {
  const [state, setState] = useState<{
    locale: string;
    catalogs: CatalogBundle[];
  }>({ locale: "en", catalogs: [] });

  useEffect(() => {
    const wanted = reviewLocale(window.location.search, tabStorage());
    if (!wanted) return;
    let live = true;
    loadReviewBundles(wanted).then(
      (catalogs) => live && setState({ locale: wanted, catalogs }),
      (err: unknown) =>
        console.warn("loomcycle: could not load the", wanted, "bundles", err),
    );
    return () => {
      live = false;
    };
  }, []);

  return (
    <LoomcycleI18nProvider locale={state.locale} catalogs={state.catalogs}>
      {children}
    </LoomcycleI18nProvider>
  );
}
