import { useEffect, useState } from "react";
import { forgetHash } from "../lib/passwordGate";
import { type DeviceRequest, decideDevice, deviceInfo, deviceRefusalText, userCodeFromHash } from "../lib/deviceLogin";
import { useFormat } from "@loomcycle/i18n";
import { useAccessT } from "../i18n/access";

// DeviceView is /ui/device (RFC FA P5, RFC 8628): where a person approves a
// device login a CLI or the MCP thin client started. It needs a Web UI session
// from any gate; a signed-out visitor is sent to the login page and brought
// back. Typing the code shows what is asking — the client's name, the scopes,
// the address the request came from — and nothing is approved until the
// person presses Approve. The token is issued to the person signed in here.

const pendingCodeKey = "lc_device_code";

function rememberCode(code: string) {
  try {
    if (code) window.sessionStorage.setItem(pendingCodeKey, code);
  } catch {
    /* storage may be unavailable; the person retypes the code */
  }
}

function takeRememberedCode(): string {
  try {
    const c = window.sessionStorage.getItem(pendingCodeKey) ?? "";
    window.sessionStorage.removeItem(pendingCodeKey);
    return c;
  } catch {
    return "";
  }
}

export default function DeviceView() {
  const t = useAccessT();
  const fmt = useFormat();
  const [code, setCode] = useState("");
  const [signedIn, setSignedIn] = useState<boolean | null>(null);
  const [req, setReq] = useState<DeviceRequest | null>(null);
  const [refusal, setRefusal] = useState("");
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState<"approved" | "denied" | null>(null);

  useEffect(() => {
    const fromLink = userCodeFromHash(window.location.hash);
    forgetHash();
    const initial = fromLink || takeRememberedCode();
    setCode(initial);
    fetch("/v1/_me", { credentials: "same-origin" })
      .then((r) => {
        if (r.status === 401) {
          rememberCode(initial);
          setSignedIn(false);
        } else {
          setSignedIn(r.ok);
        }
      })
      .catch(() => setSignedIn(false));
  }, []);

  const lookup = async (e: React.FormEvent) => {
    e.preventDefault();
    if (code.trim() === "") return;
    setBusy(true);
    setRefusal("");
    const r = await deviceInfo(code);
    setBusy(false);
    if (r.ok) setReq(r.data);
    else setRefusal(r.code);
  };

  const decide = async (approve: boolean) => {
    setBusy(true);
    setRefusal("");
    const r = await decideDevice(code, approve);
    setBusy(false);
    if (r.ok) setDone(approve ? "approved" : "denied");
    else setRefusal(r.code);
  };

  let body: React.ReactNode;
  if (signedIn === null) {
    body = <p className="login-sub">{t("access.signin.device.checking")}</p>;
  } else if (!signedIn) {
    body = (
      <>
        <p className="login-sub">{t("access.signin.device.signInFirst")}</p>
        <a className="login-btn" href="/ui/login?next=/ui/device">
          {t("access.signin.signIn")}
        </a>
      </>
    );
  } else if (done) {
    body = (
      <p className="login-sub">
        {done === "approved"
          ? t("access.signin.device.approved")
          : t("access.signin.device.denied")}
      </p>
    );
  } else if (req) {
    body = (
      <>
        <p className="login-sub">
          {req.tenant_id
            ? t.rich("access.signin.device.askingTenant", {
                client: <strong>{req.client_id}</strong>,
                subject: <strong>{req.subject}</strong>,
                tenant: req.tenant_id,
              })
            : t.rich("access.signin.device.asking", {
                client: <strong>{req.client_id}</strong>,
                subject: <strong>{req.subject}</strong>,
              })}
        </p>
        <dl className="login-details">
          <dt>{t("access.signin.device.requestedFrom")}</dt>
          <dd>{req.source_addr || t("access.signin.device.unknownAddress")}</dd>
          <dt>{t("access.signin.device.started")}</dt>
          <dd>{fmt.dateTime(req.created_at)}</dd>
          <dt>{t("access.signin.device.access")}</dt>
          <dd>{req.scopes.length ? req.scopes.join(", ") : t("access.signin.device.ownAccess")}</dd>
        </dl>
        <p className="login-hint">{t("access.signin.device.approveHint")}</p>
        <button className="login-btn" type="button" disabled={busy} onClick={() => decide(true)}>
          {t("access.signin.device.approve")}
        </button>
        <button className="login-btn secondary" type="button" disabled={busy} onClick={() => decide(false)}>
          {t("access.signin.device.deny")}
        </button>
      </>
    );
  } else {
    body = (
      <form onSubmit={lookup}>
        <p className="login-sub">{t("access.signin.device.enterCode")}</p>
        <input
          className="login-input"
          value={code}
          onChange={(e) => setCode(e.target.value)}
          /* i18n-allow: example device code */ placeholder="BCDF-GHJK"
          autoComplete="off"
          autoCapitalize="characters"
          spellCheck={false}
          maxLength={16}
          aria-label={t("access.signin.device.code")}
        />
        <button className="login-btn" type="submit" disabled={busy || code.trim() === ""}>
          {t("access.signin.continue")}
        </button>
      </form>
    );
  }

  return (
    <div className="login-page">
      <div className="login-card">
        <div className="login-brand">{/* i18n-allow: product name */}loomcycle</div>
        <h1 className="login-title">{t("access.signin.device.title")}</h1>
        {refusal && (
          <p className="login-error" role="alert">
            {deviceRefusalText(refusal, t)}
          </p>
        )}
        {body}
      </div>
    </div>
  );
}
