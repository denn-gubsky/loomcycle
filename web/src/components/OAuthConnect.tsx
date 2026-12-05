import { useEffect, useRef, useState } from "react";
import {
  CredentialMeta,
  CredentialScope,
  oauthConnectStart,
  oauthConnectStatus,
  oauthDisconnect,
} from "../api";
import { refusalText } from "../lib/cryptoKeys";
import { useAccessT } from "../i18n/access";
import {
  ConnectDeps,
  ConnectPhase,
  abortableSleep,
  connectLabel,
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
// Disconnect. A connect shows the code to approve and watches the credential
// until it connects, is refused or the code expires. Only the newest connect
// is watched: starting again abandons the one before, as the server does.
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
  const [copied, setCopied] = useState(false);
  const flight = useRef<AbortController | null>(null);
  const onChangedRef = useRef(onChanged);
  onChangedRef.current = onChanged;

  // Leaving the page stops watching; the server keeps polling on its own.
  useEffect(() => () => flight.current?.abort(), []);

  const ref = { scope, name: meta.name };
  const o = meta.oauth;
  const badge = stateBadge(o?.state, t);
  const watching = phase?.kind === "starting" || phase?.kind === "waiting";

  const connect = () => {
    flight.current?.abort();
    const ctl = new AbortController();
    flight.current = ctl;
    setErr(null);
    setCopied(false);
    void runOAuthConnect(
      ref,
      deps,
      (p) => {
        setPhase(p);
        if (p.kind === "connected" || p.kind === "failed" || p.kind === "expired") onChangedRef.current();
      },
      ctl.signal,
      t,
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

  const copyCode = async (code: string) => {
    try {
      await navigator.clipboard.writeText(code);
      setCopied(true);
    } catch {
      setCopied(false);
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
      <div className="oauth-connect-actions">
        <button type="button" className="ghost-btn" onClick={connect} disabled={busy || phase?.kind === "starting"}>
          {watching ? t("access.credentials.oauth.newCode") : connectLabel(o?.state, t)}
        </button>{" "}
        {o?.state && o.state !== "revoked" && (
          <button type="button" className="ghost-btn danger" onClick={() => void disconnect()} disabled={busy}>
            {t("access.credentials.oauth.disconnect")}
          </button>
        )}
      </div>
      {err && <div className="settings-error">{err}</div>}
      {phase && <ConnectPhaseView phase={phase} copied={copied} onCopy={copyCode} onRestart={connect} />}
    </div>
  );
}

// ConnectPhaseView renders one step of a connect.
export function ConnectPhaseView({
  phase,
  copied,
  onCopy,
  onRestart,
}: {
  phase: ConnectPhase;
  copied: boolean;
  onCopy: (code: string) => void;
  onRestart: () => void;
}) {
  const t = useAccessT();
  const hint = t("access.credentials.oauth.codeHint");
  switch (phase.kind) {
    case "starting":
      return <div className="settings-muted">{t("access.credentials.oauth.starting")}</div>;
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
              {copied ? t("access.credentials.oauth.copied") : t("access.credentials.oauth.copy")}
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
          {t("access.credentials.oauth.expired")}{" "}
          <button type="button" className="ghost-btn" onClick={onRestart}>
            {t("access.credentials.oauth.newCode")}
          </button>{" "}
          {hint}
        </div>
      );
    case "failed":
      return <div className="settings-error">{t("access.credentials.oauth.failed", { reason: phase.reason })}</div>;
  }
}
