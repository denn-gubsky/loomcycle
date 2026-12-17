import {
  OAUTH_AUTHORIZE_PARAM_KEYS,
  type OAuthAuthorizeParamKey,
  type OAuthAuthorizeParams,
  type OAuthCredentialInput,
  type OAuthFlow,
} from "../api";

// The create form of an OAuth credential without React: its fields as typed,
// which of them apply, and the oauth object they make.

export type OAuthTokenAuth = "none" | "client_secret_post" | "client_secret_basic";
export const OAUTH_TOKEN_AUTHS: OAuthTokenAuth[] = ["client_secret_post", "client_secret_basic", "none"];

export interface AuthorizeParamRow {
  key: OAuthAuthorizeParamKey;
  value: string;
}

export interface OAuthCreateForm {
  resource: string;
  issuer: string;
  scopes: string;
  registration: "dynamic" | "static";
  clientID: string;
  clientSecret: string;
  // "" lets the server choose: client_secret_post for a static client's
  // secret, none for a dynamic client.
  tokenAuth: OAuthTokenAuth | "";
  // "" is the default flow: code for a static client, device for a dynamic one.
  flow: OAuthFlow | "";
  params: AuthorizeParamRow[];
}

export const EMPTY_OAUTH_FORM: OAuthCreateForm = {
  resource: "",
  issuer: "",
  scopes: "",
  registration: "dynamic",
  clientID: "",
  clientSecret: "",
  tokenAuth: "",
  flow: "",
  params: [],
};

export function formFlow(f: OAuthCreateForm): OAuthFlow {
  return f.flow || (f.registration === "static" ? "code" : "device");
}

// takesSecret: a static client is confidential unless it authenticates with
// none.
export function takesSecret(f: OAuthCreateForm): boolean {
  return f.registration === "static" && f.tokenAuth !== "none";
}

// oauthFormReady: every field the server requires is filled. An empty secret
// is never read as a public client; that takes choosing none.
export function oauthFormReady(f: OAuthCreateForm): boolean {
  if (!f.resource.trim()) return false;
  if (f.registration === "dynamic") return true;
  return !!f.issuer.trim() && !!f.clientID.trim() && (!takesSecret(f) || !!f.clientSecret);
}

// unusedParamKeys are the authorization parameters no row names yet.
export function unusedParamKeys(rows: AuthorizeParamRow[]): OAuthAuthorizeParamKey[] {
  return OAUTH_AUTHORIZE_PARAM_KEYS.filter((k) => !rows.some((r) => r.key === k));
}

// buildOAuthInput is the request's oauth object. A field that does not apply
// to the chosen client or flow is left out even if it was typed before the
// choice changed: the server refuses a client id or secret on a dynamic
// client.
export function buildOAuthInput(f: OAuthCreateForm): OAuthCredentialInput {
  const isStatic = f.registration === "static";
  const scopes = f.scopes.split(/[\s,]+/).filter(Boolean);
  const params: OAuthAuthorizeParams = {};
  if (formFlow(f) === "code") {
    for (const r of f.params) if (r.value.trim()) params[r.key] = r.value.trim();
  }
  return {
    resource: f.resource.trim(),
    ...(f.issuer.trim() ? { issuer: f.issuer.trim() } : {}),
    ...(scopes.length > 0 ? { scopes } : {}),
    client: {
      registration: f.registration,
      ...(f.tokenAuth ? { token_endpoint_auth: f.tokenAuth } : {}),
      ...(isStatic ? { client_id: f.clientID.trim() } : {}),
      ...(takesSecret(f) ? { client_secret: f.clientSecret } : {}),
      ...(f.flow ? { flow: f.flow } : {}),
    },
    ...(Object.keys(params).length > 0 ? { authorize_params: params } : {}),
  };
}
