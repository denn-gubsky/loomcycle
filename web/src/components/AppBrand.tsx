import type { AppBranding } from "../lib/appBranding";
import { useAccessT } from "../i18n/access";

// AppBrand is the app's mark on a sign-in page: its logo (when it has one)
// beside its name. The logo is an <img> from loomcycle's own origin, so an
// SVG logo renders as a picture and never joins the page's DOM. The name is
// next to it, so the picture itself is decorative (alt="").
export function AppBrand({ app }: { app: AppBranding }) {
  return (
    <div className="login-app">
      {app.logoUrl && <img className="login-app-logo" src={app.logoUrl} alt="" />}
      <span className="login-app-name">{app.label}</span>
    </div>
  );
}

// AppThrough is the top of the card on every page shown for an app and in
// every step of it: loomcycle's mark, and the line that says whose page this
// is. An app can colour the page but not remove or hide this.
export function AppThrough({ app }: { app: AppBranding | null }) {
  const t = useAccessT();
  return (
    <>
      <div className="login-brand">{/* i18n-allow: product name */}loomcycle</div>
      {app && <p className="login-through">{t("access.signin.login.through", { app: app.label })}</p>}
    </>
  );
}
