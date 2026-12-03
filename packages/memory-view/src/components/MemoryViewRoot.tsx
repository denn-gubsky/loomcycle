import { useMemo, type ReactNode } from "react";
import type { LoomcycleClient } from "@loomcycle/client";
import type { LocaleProps } from "@loomcycle/i18n";
import { createLoomcycleClient, type Connection } from "../lib/createClient";
import {
  MemoryDataProvider,
  dataLayerFromClient,
  dataLayerFromConnection,
  type MemoryDataLayer,
  type MemoryBrowseOptions,
} from "../lib/dataLayer";
import { useMvT } from "../i18n/text";

// MemoryDataSource is the data-source contract for the public <MemoryView> root.
// Provide exactly one; precedence is dataLayer > client > connection. The default
// path is `connection` → an internal LoomcycleClient.
export interface MemoryDataSource {
  /** A raw connection (baseUrl + optional token + optional fetch override). */
  connection?: Connection;
  /** A prebuilt @loomcycle/client instance. */
  client?: LoomcycleClient;
  /** A fully custom data layer (e.g. a cookie-authed same-origin fetcher). */
  dataLayer?: MemoryDataLayer;
  /** Which workspace to browse — today, a super-admin's tenant focus. Applies to
   *  the `connection` and `client` paths; a host supplying its own `dataLayer`
   *  has already decided, so it is ignored there. */
  browse?: MemoryBrowseOptions;
}

// MemoryViewLocale is the localization contract of the public root (RFC HQ): the
// locale to render in, the bundles a host loaded (`@loomcycle/memory-view/
// locales/uk`), and single-string overrides. Omit all three to inherit them from
// a LoomcycleI18nProvider around the component; with neither, English.
export interface MemoryViewLocale {
  /** The locale to render in ("uk", "ru-RU"). The root carries it as `lang`. */
  locale?: LocaleProps["locale"];
  /** The catalog bundles to translate from, e.g. `@loomcycle/memory-view/locales/uk`. */
  catalogs?: LocaleProps["catalogs"];
  /** Single strings by full key: `{ "memory-view.tabs.entries": "Записи" }`. */
  overrides?: LocaleProps["overrides"];
}

// useResolvedDataLayer picks the data layer from the source props once per
// connection identity. Depending on the connection's PRIMITIVE fields (not the
// object) keeps an inline `connection={{...}}` from rebuilding the client every
// render.
export function useResolvedDataLayer(src: MemoryDataSource): MemoryDataLayer | null {
  const { dataLayer, client, connection, browse } = src;
  // Depend on the tenant PRIMITIVE, not the browse object, so an inline
  // browse={{...}} does not rebuild the layer every render — the same reason the
  // connection is destructured field-by-field below. Rebuilding on a REAL change
  // is the point: the layer captures the tenant, so switching must produce a new one.
  const tenant = browse?.tenant;
  return useMemo<MemoryDataLayer | null>(() => {
    if (dataLayer) return dataLayer;
    if (client) return dataLayerFromClient(client, { tenant });
    // The connection path gets the change-feed tail too — it is the only path
    // holding the base URL + fetch that SSE needs (see dataLayerFromConnection).
    if (connection) {
      return dataLayerFromConnection(connection, createLoomcycleClient(connection), { tenant });
    }
    return null;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dataLayer, client, connection?.baseUrl, connection?.token, connection?.fetch, tenant]);
}

// MemoryViewRoot renders the themeable `.loomcycle-memory-view` wrapper + provides
// the data layer to the console. When no data source resolved, it shows an inline
// error banner instead (so a misconfiguration is visible, not silent). The
// component NEVER redirects on 401 — the host owns the auth flow. It renders
// inside the root's LocaleScope, so the banner is in the root's language.
export function MemoryViewRoot({
  theme,
  lang,
  dataLayer,
  children,
}: {
  theme?: "light" | "dark";
  lang?: string;
  dataLayer: MemoryDataLayer | null;
  children: ReactNode;
}) {
  const t = useMvT();
  // The root says which language it renders in only when a locale was set on
  // it; otherwise it inherits the page's (or an ancestor's) lang.
  const themeAttr = { ...(theme ? { "data-theme": theme } : {}), ...(lang ? { lang } : {}) };
  if (!dataLayer) {
    return (
      <div className="loomcycle-memory-view" {...themeAttr}>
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
    <div className="loomcycle-memory-view" {...themeAttr}>
      <MemoryDataProvider value={dataLayer}>{children}</MemoryDataProvider>
    </div>
  );
}
