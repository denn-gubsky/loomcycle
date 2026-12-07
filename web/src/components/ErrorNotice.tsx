import { ApiError, denyingReasons, forbiddenKind } from "../lib/apiError";
import { useWebT } from "../i18n";
import { shell } from "../i18n/en/shell";

// ErrorNotice renders a thrown API error. A "you may not" refusal (403
// acl_denied / insufficient_scope / acl_self_elevation) reads as a refusal —
// with the action, resource and denying rules for acl_denied — rather than as
// a crash. Another error whose code the catalog words (errors.<code>, RFC HQ
// §7) gets that headline in the reader's language, with the server's own text
// under it; anything else is the usual error line. The message text itself is
// already readable (lib/apiError), so a page that renders `e.message` alone
// loses nothing but the layout.
export default function ErrorNotice({ error }: { error: unknown }) {
  const t = useWebT();
  if (error === null || error === undefined || error === "") return null;
  const kind = forbiddenKind(error);
  if (kind === "acl_denied" && error instanceof ApiError && error.acl) {
    const d = error.acl;
    const denies = denyingReasons(d);
    return (
      <div className="acl-denied" role="alert">
        <div className="acl-denied-head">{t("error.accessDenied")}</div>
        <div>
          {t.rich("error.mayNot", { action: <code>{d.action || "?"}</code>, resource: <code>{d.resource || "?"}</code> })}
        </div>
        {denies.length > 0 ? (
          <ul className="acl-denied-reasons">
            {denies.map((r, i) => (
              <li key={i}>
                {t.rich("error.deniedBy", {
                  acl: <code>{r.acl}</code>,
                  version: r.version ? <span className="settings-muted"> {/* i18n-allow: version mark */}v{r.version}</span> : "",
                  rule: String(r.rule),
                })}
              </li>
            ))}
          </ul>
        ) : (
          <div className="settings-muted">{t("error.noRule")}</div>
        )}
      </div>
    );
  }
  const message = error instanceof Error ? error.message : String(error);
  if (kind) {
    return (
      <div className="acl-denied" role="alert">
        <div className="acl-denied-head">{kind === "acl_self_elevation" ? t("error.refused") : t("error.notPermitted")}</div>
        <div>{message.replace(/^\d{3} [^:]*: /, "")}</div>
      </div>
    );
  }
  const headline = error instanceof ApiError && error.code ? `errors.${error.code}` : "";
  if (headline && Object.hasOwn(shell, headline)) {
    const detail = (error as ApiError).detail;
    return (
      <div className="settings-error" role="alert">
        <div>{t.dynamic(headline, shell[headline as keyof typeof shell] as string)}</div>
        {detail && <div className="settings-muted">{detail}</div>}
      </div>
    );
  }
  return <div className="settings-error">{message}</div>;
}
