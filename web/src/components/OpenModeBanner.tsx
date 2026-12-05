import { Principal } from "../api";
import { useWebT } from "../i18n";

// A server in open mode — no auth token, no config principals and no admin
// operator token — serves
// every route, token minting included, to anyone who can reach it. Everything
// in this UI works, so nothing else would tell the operator; this banner sits
// above every page until auth is configured.
export default function OpenModeBanner({ principal }: { principal: Principal | null | undefined }) {
  const t = useWebT();
  if (!principal?.open_mode) return null;
  return (
    <div className="open-mode-banner" role="alert">
      {t.rich("banner.openMode.text", {
        lead: <strong>{t("banner.openMode.lead")}</strong>,
        token: <code>{/* i18n-allow: env var */}LOOMCYCLE_AUTH_TOKEN</code>,
        principals: <code>{/* i18n-allow: config key */}principals:</code>,
      })}
    </div>
  );
}
