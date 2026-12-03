import { useMemo, type ReactNode } from "react";
import { LocaleScope, type LocaleProps } from "@loomcycle/i18n";
import type { LoomcycleClient } from "@loomcycle/client";
import { createLoomcycleClient, type Connection } from "../lib/createClient";
import {
  LoomboardDataProvider,
  dataLayerFromClient,
  type LoomboardDataLayer,
} from "../lib/dataLayer";
import { useLbT } from "../i18n/text";

// LoomboardDataSource is the data-source contract for the public <Loomboard>
// root. Provide exactly one; precedence is dataLayer > client > connection. The
// default path is `connection` → an internal LoomcycleClient.
export interface LoomboardDataSource {
  /** A raw connection (baseUrl + optional token + optional fetch override). */
  connection?: Connection;
  /** A prebuilt @loomcycle/client instance. */
  client?: LoomcycleClient;
  /** A fully custom data layer (e.g. a cookie-authed same-origin fetcher). */
  dataLayer?: LoomboardDataLayer;
}

// LoomboardLocale is the localization contract of the public root (RFC HQ): the
// locale to render in, the bundles a host loaded (`@loomcycle/loomboard/
// locales/uk`), and single-string overrides. Omit all three to inherit them
// from a LoomcycleI18nProvider around the component; with neither, English.
export interface LoomboardLocale {
  /** The locale to render in ("uk", "ru-RU"). The root carries it as `lang`. */
  locale?: LocaleProps["locale"];
  /** The catalog bundles to translate from, e.g. `@loomcycle/loomboard/locales/uk`. */
  catalogs?: LocaleProps["catalogs"];
  /** Single strings by full key: `{ "loomboard.list.new": "+ Нове" }`. */
  overrides?: LocaleProps["overrides"];
}

// useResolvedDataLayer picks the data layer from the source props once per
// connection identity — keyed on the connection's PRIMITIVE fields so an inline
// `connection={{...}}` doesn't rebuild the client every render.
export function useResolvedDataLayer(src: LoomboardDataSource): LoomboardDataLayer | null {
  const { dataLayer, client, connection } = src;
  return useMemo<LoomboardDataLayer | null>(() => {
    if (dataLayer) return dataLayer;
    if (client) return dataLayerFromClient(client);
    if (connection) return dataLayerFromClient(createLoomcycleClient(connection));
    return null;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dataLayer, client, connection?.baseUrl, connection?.token, connection?.fetch]);
}

// LoomboardRoot renders the themeable `.loomcycle-loomboard` wrapper + provides
// the data layer. With no data source it shows an inline banner (so a misconfig
// is visible, not silent). It NEVER redirects on 401 — the host owns auth.
export function LoomboardRoot({
  theme,
  dataLayer,
  locale,
  catalogs,
  overrides,
  children,
}: LoomboardLocale & {
  theme?: "light" | "dark";
  dataLayer: LoomboardDataLayer | null;
  children: ReactNode;
}) {
  return (
    <LocaleScope locale={locale} catalogs={catalogs} overrides={overrides}>
      <LoomboardFrame theme={theme} lang={locale} dataLayer={dataLayer}>
        {children}
      </LoomboardFrame>
    </LocaleScope>
  );
}

function LoomboardFrame({
  theme,
  lang,
  dataLayer,
  children,
}: {
  theme?: "light" | "dark";
  lang?: string;
  dataLayer: LoomboardDataLayer | null;
  children: ReactNode;
}) {
  // Inside LocaleScope, so the banner below is in the root's language.
  const t = useLbT();
  // The root says which language it renders in only when a locale was set on
  // it; otherwise it inherits the page's (or an ancestor's) lang.
  const themeAttr = { ...(theme ? { "data-theme": theme } : {}), ...(lang ? { lang } : {}) };
  if (!dataLayer) {
    return (
      <div className="loomcycle-loomboard" {...themeAttr}>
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
    <div className="loomcycle-loomboard" {...themeAttr}>
      <LoomboardDataProvider value={dataLayer}>{children}</LoomboardDataProvider>
    </div>
  );
}
