import { useState } from "react";
import { signOut } from "../lib/uiSession";
import { useAccessT } from "../i18n/access";

// LogoutView is /ui/logout, kept for bookmarks and old links. It does NOT sign
// out on load: any site can link here, and the page's own same-origin POST
// would carry the session cookie, so loading it must change nothing. It asks
// first, and the button sends POST /v1/_auth/logout. The settings menu's "Log
// out" signs out directly (a click on this server's own page).
export default function LogoutView() {
  const t = useAccessT();
  const [failed, setFailed] = useState(false);
  const confirm = async () => {
    setFailed(!(await signOut()));
  };
  return (
    <div className="login-page">
      <div className="login-card">
        <div className="login-brand">{/* i18n-allow: product name */}loomcycle</div>
        <h1 className="login-title">{t("access.signin.logout.title")}</h1>
        <p className="login-sub">{t("access.signin.logout.body")}</p>
        {failed && (
          <p className="login-error" role="alert">
            {t("access.signin.logout.failed")}
          </p>
        )}
        <button className="login-btn" type="button" onClick={confirm}>
          {t("access.signin.signOut")}
        </button>
        <a className="login-hint" href="/ui">
          {t("access.signin.logout.stay")}
        </a>
      </div>
    </div>
  );
}
