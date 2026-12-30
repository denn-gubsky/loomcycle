import { describe, expect, it } from "vitest";
import { asksAnotherAccount, redirectLoginError, redirectLoginHref } from "./oidcGate";

describe("redirectLoginHref", () => {
  it("links to the start route with a /ui return path only", () => {
    expect(redirectLoginHref("google")).toBe("/v1/_auth/login/google");
    expect(redirectLoginHref("google", "/ui/account", true)).toBe(
      "/v1/_auth/login/google?return_to=%2Fui%2Faccount&reauth=1",
    );
    expect(redirectLoginHref("google", "https://evil.example/")).toBe("/v1/_auth/login/google");
    expect(redirectLoginHref("a/b")).toBe("/v1/_auth/login/a%2Fb");
  });
});

describe("asksAnotherAccount", () => {
  it("asks after the account was refused, and not after another failure", () => {
    for (const code of ["login_failed", "access_denied", "account_unlinked"]) {
      expect(asksAnotherAccount("?gate=google&error=" + code)).toBe(true);
    }
    for (const code of ["login_expired", "gate_unavailable", "too_many_attempts", "insecure_transport", "return_to_refused"]) {
      expect(asksAnotherAccount("?error=" + code)).toBe(false);
    }
    expect(asksAnotherAccount("")).toBe(false);
    expect(asksAnotherAccount("?another_account=1")).toBe(true);
    expect(redirectLoginHref("google", "", false, true)).toBe("/v1/_auth/login/google?another_account=1");
  });
});

describe("redirectLoginError", () => {
  it("maps known codes and hides unknown ones", () => {
    expect(redirectLoginError("")).toBe("");
    expect(redirectLoginError("login_expired")).toMatch(/took too long/);
    expect(redirectLoginError("account_unlinked")).toMatch(/ask your administrator/);
    expect(redirectLoginError("<script>")).toBe("Sign-in failed — try again.");
  });
});
