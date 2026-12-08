import type { AppBranding } from "../lib/appBranding";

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
