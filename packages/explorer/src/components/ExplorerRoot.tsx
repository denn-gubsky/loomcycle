import { useMemo, type ReactNode } from "react";
import { LocaleScope, type LocaleProps } from "@loomcycle/i18n";
import type { LoomcycleClient } from "@loomcycle/client";
import {
  createLoomcycleClient,
  assetFetchFromConnection,
  jsonPostFromConnection,
  type Connection,
} from "../lib/createClient";
import {
  ExplorerDataProvider,
  dataLayerFromClient,
  type ExplorerDataLayer,
} from "../lib/dataLayer";
import { CardCacheProvider } from "./AnnotationCard";
import { useExT } from "../i18n/text";

// ExplorerDataSource is the data-source contract shared by both public roots
// (<PathExplorer> / <DocumentViewer>). Provide exactly one; precedence is
// dataLayer > client > connection. The default path is `connection` → an
// internal LoomcycleClient.
export interface ExplorerDataSource {
  /** A raw connection (baseUrl + optional token + optional fetch override). */
  connection?: Connection;
  /** A prebuilt @loomcycle/client instance. */
  client?: LoomcycleClient;
  /** A fully custom data layer (e.g. a cookie-authed same-origin fetcher). */
  dataLayer?: ExplorerDataLayer;
}

// ExplorerLocale is the localization contract of both public roots (RFC HQ):
// the locale to render in, the bundles a host loaded (`@loomcycle/explorer/
// locales/uk`), and single-string overrides. Omit all three to inherit them
// from a LoomcycleI18nProvider around the component; with neither, English.
export interface ExplorerLocale {
  /** The locale to render in ("uk", "ru-RU"). The root carries it as `lang`. */
  locale?: LocaleProps["locale"];
  /** The catalog bundles to translate from, e.g. `@loomcycle/explorer/locales/uk`. */
  catalogs?: LocaleProps["catalogs"];
  /** Single strings by full key: `{ "explorer.tree.newFolder": "Нова папка" }`. */
  overrides?: LocaleProps["overrides"];
}

// useResolvedDataLayer picks the data layer from the source props once per
// connection identity. Depending on the connection's PRIMITIVE fields (not the
// object) keeps an inline `connection={{...}}` from rebuilding the client every
// render.
export function useResolvedDataLayer(src: ExplorerDataSource): ExplorerDataLayer | null {
  const { dataLayer, client, connection } = src;
  return useMemo<ExplorerDataLayer | null>(() => {
    if (dataLayer) return dataLayer;
    if (client) return dataLayerFromClient(client);
    if (connection)
      return dataLayerFromClient(
        createLoomcycleClient(connection),
        assetFetchFromConnection(connection), // RFC BO — binary image-asset GET
        jsonPostFromConnection(connection), // RFC FS — the review routes
      );
    return null;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dataLayer, client, connection?.baseUrl, connection?.token, connection?.fetch]);
}

// ExplorerRoot renders the themeable `.loomcycle-explorer` wrapper + provides the
// data layer to nested components. When no data source resolved, it shows an
// inline error banner instead (so a misconfiguration is visible, not silent).
// The component NEVER redirects on 401 — the host owns the auth flow.
export function ExplorerRoot({
  theme,
  dataLayer,
  locale,
  catalogs,
  overrides,
  children,
}: ExplorerLocale & {
  theme?: "light" | "dark";
  dataLayer: ExplorerDataLayer | null;
  children: ReactNode;
}) {
  return (
    <LocaleScope locale={locale} catalogs={catalogs} overrides={overrides}>
      <ExplorerFrame theme={theme} lang={locale} dataLayer={dataLayer}>
        {children}
      </ExplorerFrame>
    </LocaleScope>
  );
}

function ExplorerFrame({
  theme,
  lang,
  dataLayer,
  children,
}: {
  theme?: "light" | "dark";
  lang?: string;
  dataLayer: ExplorerDataLayer | null;
  children: ReactNode;
}) {
  // Inside LocaleScope, so the banner below is in the root's language.
  const t = useExT();
  // The root says which language it renders in only when a locale was set on
  // it; otherwise it inherits the page's (or an ancestor's) lang.
  const themeAttr = { ...(theme ? { "data-theme": theme } : {}), ...(lang ? { lang } : {}) };
  if (!dataLayer) {
    return (
      <div className="loomcycle-explorer" {...themeAttr}>
        <div className="error-banner">
          {t.rich("root.noSource", {
            connection: <code>connection</code>,
            client: <code>client</code>,
            dataLayer: <code>dataLayer</code>,
          })}
        </div>
      </div>
    );
  }
  return (
    <div className="loomcycle-explorer" {...themeAttr}>
      <ExplorerDataProvider value={dataLayer}>
        {/* The annotation cards' briefs, read once per session. */}
        <CardCacheProvider>{children}</CardCacheProvider>
      </ExplorerDataProvider>
    </div>
  );
}
