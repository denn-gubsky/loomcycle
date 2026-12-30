import { useEffect, useState } from "react";
import { signOut } from "../lib/uiSession";
import { ANOTHER_ACCOUNT_LOGIN } from "../lib/oidcGate";
import { useAccessT } from "../i18n/access";

// signOutToAnotherAccount: whoever signs out while waiting for approval wants to
// come in as somebody else, and the provider would answer with the same
// account. A provider's own end-session page is followed as it is.
export const signOutToAnotherAccount = () =>
  signOut(fetch, (next) => window.location.assign(next === "/ui/login" ? ANOTHER_ACCOUNT_LOGIN : next));

// PendingView is /ui/pending: a person an identity provider let in, whose
// account an operator has not approved yet (RFC FA §3.7a). The session they
// hold reaches nothing but GET /v1/_me, so this page is all they see until an
// operator approves them in the Users console.
export default function PendingView() {
  const t = useAccessT();
  const [subject, setSubject] = useState("");
  const [approved, setApproved] = useState(false);
  useEffect(() => {
    fetch("/v1/_me", { credentials: "same-origin" })
      .then((r) => {
        if (r.status === 401) {
          window.location.replace("/ui/login");
          return null;
        }
        return r.ok ? r.json() : null;
      })
      .then((me: { subject?: string; auth?: { status?: string } } | null) => {
        if (!me) return;
        setSubject(me.subject ?? "");
        setApproved(me.auth?.status !== "pending");
      })
      .catch(() => {});
  }, []);
  return (
    <div className="login-page">
      <div className="login-card">
        <div className="login-brand">{/* i18n-allow: product name */}loomcycle</div>
        {approved ? (
          <>
            <h1 className="login-title">{t("access.signin.pending.approved")}</h1>
            <a className="login-btn" href="/ui/">
              {t("access.signin.continue")}
            </a>
          </>
        ) : (
          <>
            <h1 className="login-title">{t("access.signin.pending.title")}</h1>
            <p className="login-sub">
              {subject
                ? t.rich("access.signin.pending.bodyAs", { subject: <code>{subject}</code> })
                : t("access.signin.pending.body")}
            </p>
            <button className="login-btn" type="button" onClick={() => void signOutToAnotherAccount()}>
              {t("access.signin.signOut")}
            </button>
          </>
        )}
      </div>
    </div>
  );
}
