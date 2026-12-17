import { FormEvent, useState } from "react";
import { createOAuthCredential, type CredentialScope, type OAuthAuthorizeParamKey, type OAuthFlow } from "../api";
import { isCredStoreDisabled, parseAllowedURLs } from "../lib/credentialForm";
import { refusalText } from "../lib/cryptoKeys";
import {
  EMPTY_OAUTH_FORM,
  OAUTH_TOKEN_AUTHS,
  buildOAuthInput,
  formFlow,
  oauthFormReady,
  takesSecret,
  unusedParamKeys,
  type AuthorizeParamRow,
  type OAuthCreateForm,
  type OAuthTokenAuth,
} from "../lib/oauthCreate";
import { useAccessT } from "../i18n/access";
import { DetailHeader } from "./console/parts";

// NewOAuthCredential creates an OAuth credential: for a client the runtime
// registers itself (dynamic), or one its owner registered by hand at the
// provider (static, RFC IM). The client secret is write-only like a secret's
// value: cleared on submit, success or failure, and never shown.
export function NewOAuthCredential({
  userOnly,
  onCancel,
  onCreated,
  onDisabled,
}: {
  userOnly: boolean;
  onCancel: () => void;
  onCreated: (scope: CredentialScope, name: string) => Promise<void>;
  onDisabled: () => void;
}) {
  const t = useAccessT();
  const [name, setName] = useState("");
  const [form, setForm] = useState<OAuthCreateForm>(EMPTY_OAUTH_FORM);
  const [allowedURLs, setAllowedURLs] = useState("");
  const [scope, setScope] = useState<CredentialScope>(userOnly ? "user" : "tenant");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const set = (patch: Partial<OAuthCreateForm>) => setForm((f) => ({ ...f, ...patch }));
  const setRow = (i: number, patch: Partial<AuthorizeParamRow>) =>
    set({ params: form.params.map((r, j) => (j === i ? { ...r, ...patch } : r)) });
  const isStatic = form.registration === "static";
  const freeKeys = unusedParamKeys(form.params);
  const ready = !!name.trim() && oauthFormReady(form);

  const onSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy || !ready) return;
    setBusy(true);
    setErr(null);
    const created = name.trim();
    const useScope: CredentialScope = userOnly ? "user" : scope;
    try {
      await createOAuthCredential({
        scope: useScope,
        name: created,
        oauth: buildOAuthInput(form),
        ...parseAllowedURLs(allowedURLs),
      });
      set({ clientSecret: "" });
      await onCreated(useScope, created);
    } catch (e2) {
      set({ clientSecret: "" }); // clear the secret even on failure, never retained
      const msg = e2 instanceof Error ? e2.message : String(e2);
      if (isCredStoreDisabled(msg)) onDisabled();
      else setErr(refusalText(msg));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="console-detail">
      {/* "OAuth" is a protocol name, kept in every language. */}
      <DetailHeader crumbs={[{ label: "OAuth", onClick: onCancel }, { label: t("access.credentials.oauthNew.title") }]} />
      <form className="console-detail-body users-form cred-form" onSubmit={onSubmit}>
        <label>
          <span>{t("access.credentials.field.name")}</span>
          <input type="text" value={name} onChange={(e) => setName(e.target.value)} autoComplete="off" spellCheck={false} autoFocus />
        </label>
        <label>
          <span>{t("access.credentials.oauthNew.resource")}</span>
          <input type="url" value={form.resource} onChange={(e) => set({ resource: e.target.value })} autoComplete="off" spellCheck={false} />
        </label>
        <label>
          <span>{t("access.credentials.oauthNew.registration")}</span>
          <select value={form.registration} onChange={(e) => set({ registration: e.target.value as OAuthCreateForm["registration"] })}>
            <option value="dynamic">{t("access.credentials.oauthNew.registration.dynamic")}</option>
            <option value="static">{t("access.credentials.oauthNew.registration.static")}</option>
          </select>
        </label>
        <label>
          <span>{isStatic ? t("access.credentials.oauthNew.issuer") : t("access.credentials.oauthNew.issuerOptional")}</span>
          <input type="url" value={form.issuer} onChange={(e) => set({ issuer: e.target.value })} autoComplete="off" spellCheck={false} />
        </label>
        {isStatic && (
          <label>
            <span>{t("access.credentials.oauthNew.clientId")}</span>
            <input type="text" value={form.clientID} onChange={(e) => set({ clientID: e.target.value })} autoComplete="off" spellCheck={false} />
          </label>
        )}
        {takesSecret(form) && (
          <label>
            <span>{t("access.credentials.oauthNew.clientSecret")}</span>
            <input
              type="password"
              value={form.clientSecret}
              onChange={(e) => set({ clientSecret: e.target.value })}
              autoComplete="new-password"
            />
          </label>
        )}
        <label>
          <span>{t("access.credentials.oauthNew.tokenAuth")}</span>
          <select value={form.tokenAuth} onChange={(e) => set({ tokenAuth: e.target.value as OAuthTokenAuth | "" })}>
            <option value="">
              {t("access.credentials.oauthNew.default", { value: isStatic ? "client_secret_post" : "none" })}
            </option>
            {OAUTH_TOKEN_AUTHS.map((a) => (
              <option key={a} value={a}>
                {a}
              </option>
            ))}
          </select>
        </label>
        <label>
          <span>{t("access.credentials.oauthNew.flow")}</span>
          <select value={form.flow} onChange={(e) => set({ flow: e.target.value as OAuthFlow | "" })}>
            <option value="">{t("access.credentials.oauthNew.default", { value: isStatic ? "code" : "device" })}</option>
            <option value="code">{t("access.credentials.oauthNew.flow.code")}</option>
            <option value="device">{t("access.credentials.oauthNew.flow.device")}</option>
          </select>
        </label>
        <label>
          <span>{t("access.credentials.oauthNew.scopes")}</span>
          <input type="text" value={form.scopes} onChange={(e) => set({ scopes: e.target.value })} autoComplete="off" spellCheck={false} />
        </label>
        {formFlow(form) === "code" && (
          <fieldset className="cred-params">
            <legend>{t("access.credentials.oauthNew.params")}</legend>
            <p className="settings-help">
              {t.rich("access.credentials.oauthNew.params.help", {
                example: <code>{"access_type = offline, prompt = consent"}</code>,
              })}
            </p>
            {form.params.map((r, i) => (
              <div className="cred-param-row" key={r.key}>
                <select
                  value={r.key}
                  aria-label={t("access.credentials.oauthNew.params.key")}
                  onChange={(e) => setRow(i, { key: e.target.value as OAuthAuthorizeParamKey })}
                >
                  {[r.key, ...freeKeys].map((k) => (
                    <option key={k} value={k}>
                      {k}
                    </option>
                  ))}
                </select>
                <input
                  type="text"
                  value={r.value}
                  aria-label={t("access.credentials.oauthNew.params.value", { key: r.key })}
                  onChange={(e) => setRow(i, { value: e.target.value })}
                  autoComplete="off"
                  spellCheck={false}
                />
                <button
                  type="button"
                  className="console-btn"
                  aria-label={t("access.credentials.oauthNew.params.remove", { key: r.key })}
                  onClick={() => set({ params: form.params.filter((_, j) => j !== i) })}
                >
                  ×
                </button>
              </div>
            ))}
            {freeKeys.length > 0 && (
              <button type="button" className="console-btn" onClick={() => set({ params: [...form.params, { key: freeKeys[0], value: "" }] })}>
                {t("access.credentials.oauthNew.params.add")}
              </button>
            )}
          </fieldset>
        )}
        <label>
          <span>{t("access.credentials.oauthNew.allowedUrls")}</span>
          <input type="text" value={allowedURLs} onChange={(e) => setAllowedURLs(e.target.value)} autoComplete="off" spellCheck={false} />
        </label>
        {!userOnly && (
          <label>
            <span>{t("access.credentials.field.scope")}</span>
            <select value={scope} onChange={(e) => setScope(e.target.value as CredentialScope)} title={t("access.credentials.field.scope.title")}>
              <option value="tenant">{t("access.credentials.scope.tenant")}</option>
              <option value="user">{t("access.credentials.scope.user")}</option>
            </select>
          </label>
        )}
        <p className="settings-help">{t("access.credentials.oauthNew.createOnly")}</p>
        {err && <div className="settings-error">{err}</div>}
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy || !ready}>
            {busy ? t("access.credentials.oauthNew.creating") : t("access.credentials.oauthNew.create")}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            {t("access.credentials.cancel")}
          </button>
        </div>
      </form>
    </div>
  );
}
