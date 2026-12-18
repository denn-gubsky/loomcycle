import { useEffect, useRef, useState } from "react";
import {
  CredentialMeta,
  CredentialScope,
  OAuthFlow,
  oauthConnectStart,
  oauthConnectStatus,
  oauthDisconnect,
} from "../api";
import { refusalText } from "../lib/cryptoKeys";
import { useAccessT, type AccessT } from "../i18n/access";
import {
  ConnectDeps,
  ConnectPhase,
  abortableSleep,
  connectFlowOf,
  connectLabel,
  openSignInTab,
  runOAuthConnect,
  stateBadge,
} from "../lib/oauthConnect";

const browserDeps: ConnectDeps = {
  start: oauthConnectStart,
  status: oauthConnectStatus,
  sleep: abortableSleep,
  now: () => Date.now(),
};

// OAuthConnect is an OAuth credential's detail in the credentials table: its
// state, the account it is connected as, and Connect / Reconnect /
// Disconnect. A connect shows the code to approve (the device flow) or opens
// the provider's sign-in in a new tab (the code flow, RFC IM), and watches the
// credential until it connects, is refused or the connect expires. Only the
// newest connect is watched: starting again abandons the one before, as the
// server does. A static client's redirect URI is shown to copy, for its owner
// to register at the provider before connecting.
export function OAuthConnect({
  meta,
  scope,
  onChanged,
  deps = browserDeps,
}: {
  meta: CredentialMeta;
  scope: CredentialScope;
  // Called after the credential's state changed here (connected, refused,
  // disconnected), so the page reloads its list.
  onChanged: () => void;
  deps?: ConnectDeps;
}) {
  const t = useAccessT();
  const [phase, setPhase] = useState<ConnectPhase | null>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  // What was last copied, so only its own button says so.
  const [copied, setCopied] = useState<string | null>(null);
  const flight = useRef<AbortController | null>(null);
  const onChangedRef = useRef(onChanged);
  onChangedRef.current = onChanged;

  // Leaving the page stops watching; the server keeps polling on its own.
  useEffect(() => () => flight.current?.abort(), []);

  const ref = { scope, name: meta.name };
  const o = meta.oauth;
  const badge = stateBadge(o?.state, t);
  const flow = connectFlowOf(meta);
  const watching = phase?.kind === "starting" || phase?.kind === "waiting" || phase?.kind === "authorize";

  const connect = () => {
    flight.current?.abort();
    const ctl = new AbortController();
    flight.current = ctl;
    setErr(null);
    setCopied(null);
    // Opened here, in the click, or the browser blocks it as a pop-up.
    const tab = flow === "code" ? openSignInTab() : null;
    void runOAuthConnect(
      ref,
      deps,
      (p) => {
        setPhase(p);
        if (p.kind === "connected" || p.kind === "failed" || p.kind === "expired") onChangedRef.current();
      },
      ctl.signal,
      t,
      tab,
    );
  };

  const disconnect = async () => {
    if (
      !confirm(t("access.credentials.oauth.confirmDisconnect", { scope, name: meta.name }))
    ) {
      return;
    }
    flight.current?.abort();
    setPhase(null);
    setBusy(true);
    setErr(null);
    try {
      await oauthDisconnect(ref);
      onChangedRef.current();
    } catch (e) {
      setErr(refusalText(e instanceof Error ? e.message : String(e)));
    } finally {
      setBusy(false);
    }
  };

  const copy = async (text: string) => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(text);
    } catch {
      setCopied(null);
    }
  };

  return (
    <div className="oauth-connect">
      <span className={`status-pill ${badge.className}`} title={badge.title}>
        {/* "OAuth" is a protocol name, kept in every language. */}
        {`OAuth · ${badge.label}`}
      </span>
      {o?.resource && <div className="settings-muted">{t("access.credentials.oauth.for", { resource: o.resource })}</div>}
      {o?.state === "connected" && o.connected_as && (
        <div className="settings-muted">{t("access.credentials.oauth.connectedAs", { account: o.connected_as })}</div>
      )}
      {o?.state !== "connected" && o?.last_error && !watching && (
        <div className="settings-muted">{o.last_error}</div>
      )}
      {o?.client_id && (
        <div className="settings-muted">
          {t.rich("access.credentials.oauth.clientId", { id: <code>{o.client_id}</code> })}
        </div>
      )}
      {o?.redirect_uri && flow === "code" && (
        <div className="oauth-redirect">
          <span className="settings-muted">{t("access.credentials.oauth.redirectUri")}</span>
          <div className="token-reveal-row">
            <code>{o.redirect_uri}</code>
            <button type="button" className="ghost-btn" onClick={() => void copy(o.redirect_uri!)}>
              {copied === o.redirect_uri ? t("access.credentials.oauth.copied") : t("access.credentials.oauth.copyRedirectUri")}
            </button>
          </div>
        </div>
      )}
      <div className="oauth-connect-actions">
        <button type="button" className="ghost-btn" onClick={connect} disabled={busy || phase?.kind === "starting"}>
          {watching ? restartLabel(flow, t) : connectLabel(o?.state, t)}
        </button>{" "}
        {o?.state && o.state !== "revoked" && (
          <button type="button" className="ghost-btn danger" onClick={() => void disconnect()} disabled={busy}>
            {t("access.credentials.oauth.disconnect")}
          </button>
        )}
      </div>
      {err && <div className="settings-error">{err}</div>}
      {phase && <ConnectPhaseView phase={phase} flow={flow} copied={copied} onCopy={(s) => void copy(s)} onRestart={connect} />}
    </div>
  );
}

// restartLabel is the word for starting over: a new code to approve, or the
// sign-in again.
function restartLabel(flow: OAuthFlow, t: AccessT): string {
  return flow === "code" ? t("access.credentials.oauth.signInAgain") : t("access.credentials.oauth.newCode");
}

// ConnectPhaseView renders one step of a connect by flow.
export function ConnectPhaseView({
  phase,
  flow,
  copied,
  onCopy,
  onRestart,
}: {
  phase: ConnectPhase;
  flow: OAuthFlow;
  copied: string | null;
  onCopy: (code: string) => void;
  onRestart: () => void;
}) {
  const t = useAccessT();
  const hint = t("access.credentials.oauth.codeHint");
  switch (phase.kind) {
    case "starting":
      return (
        <div className="settings-muted">
          {flow === "code" ? t("access.credentials.oauth.startingSignIn") : t("access.credentials.oauth.starting")}
        </div>
      );
    case "authorize":
      return (
        <div className="token-reveal oauth-code" role="status">
          <div className="token-reveal-head">
            <strong>{phase.tabOpened ? t("access.credentials.oauth.signInOpened") : t("access.credentials.oauth.signInOpen")}</strong>
          </div>
          {phase.link ? (
            <div className="token-reveal-row">
              <a className="ghost-btn" href={phase.link} target="_blank" rel="noopener noreferrer">
                {t("access.credentials.oauth.openPage")}
              </a>
            </div>
          ) : (
            <code>{phase.authorizationURL}</code>
          )}
          <div className="token-reveal-meta">{t("access.credentials.oauth.signInHelp")}</div>
        </div>
      );
    case "waiting":
      return (
        <div className="token-reveal oauth-code" role="status">
          <div className="token-reveal-head">
            <strong>{t("access.credentials.oauth.approve")}</strong>
            <span className="token-reveal-warn">{hint}</span>
          </div>
          <div className="token-reveal-row">
            <code className="token-secret">{phase.userCode}</code>
            <button type="button" className="primary-btn" onClick={() => onCopy(phase.userCode)}>
              {copied === phase.userCode ? t("access.credentials.oauth.copied") : t("access.credentials.oauth.copy")}
            </button>
            {phase.link && (
              <a className="ghost-btn" href={phase.link} target="_blank" rel="noopener noreferrer">
                {t("access.credentials.oauth.openPage")}
              </a>
            )}
          </div>
          <div className="token-reveal-meta">
            {t.rich(phase.link ? "access.credentials.oauth.opens" : "access.credentials.oauth.open", {
              uri: <code>{phase.verificationURI}</code>,
            })}
          </div>
        </div>
      );
    case "connected":
      return (
        <div className="settings-flash">
          {phase.connectedAs
            ? t("access.credentials.oauth.connectedAsDone", { account: phase.connectedAs })
            : t("access.credentials.oauth.connected")}
        </div>
      );
    case "expired":
      return (
        <div className="settings-error">
          {phase.flow === "code" ? t("access.credentials.oauth.signInExpired") : t("access.credentials.oauth.expired")}{" "}
          <button type="button" className="ghost-btn" onClick={onRestart}>
            {restartLabel(phase.flow, t)}
          </button>{" "}
          {phase.flow === "device" && hint}
        </div>
      );
    case "failed":
      return <div className="settings-error">{t("access.credentials.oauth.failed", { reason: phase.reason })}</div>;
  }
}
