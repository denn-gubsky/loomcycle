import { describe, expect, it } from "vitest";
import { EMPTY_OAUTH_FORM, buildOAuthInput, oauthFormReady, unusedParamKeys, type OAuthCreateForm } from "./oauthCreate";

const google: OAuthCreateForm = {
  ...EMPTY_OAUTH_FORM,
  resource: " https://docsmcp.example.com/mcp ",
  issuer: "https://accounts.example.com",
  scopes: "docs, openid",
  registration: "static",
  clientID: " cid-1 ",
  clientSecret: "not-a-real-secret",
  params: [
    { key: "access_type", value: "offline" },
    { key: "prompt", value: " " },
  ],
};

describe("the OAuth create form", () => {
  it("builds a static client, leaving unset choices to the server", () => {
    expect(buildOAuthInput(google)).toEqual({
      resource: "https://docsmcp.example.com/mcp",
      issuer: "https://accounts.example.com",
      scopes: ["docs", "openid"],
      client: { registration: "static", client_id: "cid-1", client_secret: "not-a-real-secret" },
      authorize_params: { access_type: "offline" },
    });
  });

  it("drops what no longer applies once the client or the flow changes", () => {
    expect(buildOAuthInput({ ...google, registration: "dynamic" })).toEqual({
      resource: "https://docsmcp.example.com/mcp",
      issuer: "https://accounts.example.com",
      scopes: ["docs", "openid"],
      client: { registration: "dynamic" },
    });
    expect(buildOAuthInput({ ...google, tokenAuth: "none" }).client).toEqual({
      registration: "static",
      token_endpoint_auth: "none",
      client_id: "cid-1",
    });
    expect(buildOAuthInput({ ...google, flow: "device" }).authorize_params).toBeUndefined();
    expect(buildOAuthInput({ ...google, registration: "dynamic", flow: "code" }).authorize_params).toEqual({ access_type: "offline" });
  });

  it("is ready only with what the server requires of the client", () => {
    expect(oauthFormReady(EMPTY_OAUTH_FORM)).toBe(false);
    expect(oauthFormReady({ ...EMPTY_OAUTH_FORM, resource: "https://r.example.com" })).toBe(true);
    expect(oauthFormReady(google)).toBe(true);
    expect(oauthFormReady({ ...google, issuer: "" })).toBe(false);
    expect(oauthFormReady({ ...google, clientID: "" })).toBe(false);
    expect(oauthFormReady({ ...google, clientSecret: "" })).toBe(false);
    expect(oauthFormReady({ ...google, clientSecret: "", tokenAuth: "none" })).toBe(true);
  });

  it("offers each authorization parameter once", () => {
    expect(unusedParamKeys(google.params)).toEqual(["include_granted_scopes", "login_hint", "hd"]);
  });
});
