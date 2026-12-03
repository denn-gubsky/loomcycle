import { describe, expect, it } from "vitest";
import type { CredentialMeta, CredentialScope } from "../api";
import { groupCredentials, kindOf } from "./CredentialsPanel";

const c = (name: string, scope: CredentialScope, over: Partial<CredentialMeta> = {}) => ({
  name,
  scope,
  _scope: scope,
  ...over,
});

describe("credentials grouping", () => {
  const rows = [
    c("ZETA_TOKEN", "user"),
    c("ANTHROPIC_API_KEY", "tenant"),
    c("ANTHROPIC_API_KEY", "user"),
    c("github", "tenant", { usage: "oauth" }),
    c("invoice-signing", "tenant", { usage: "crypto", key_type: "ed25519" }),
  ];
  it("sorts secrets, OAuth credentials and crypto keys apart", () => {
    expect(kindOf(rows[3]!)).toBe("oauth");
    expect(kindOf(rows[4]!)).toBe("crypto");
    expect(kindOf(rows[0]!)).toBe("secret");
    const g = groupCredentials(rows, "");
    expect(g.secret.map((r) => `${r._scope}/${r.name}`)).toEqual([
      "tenant/ANTHROPIC_API_KEY",
      "user/ANTHROPIC_API_KEY",
      "user/ZETA_TOKEN",
    ]);
    expect(g.oauth.map((r) => r.name)).toEqual(["github"]);
    expect(g.crypto.map((r) => r.name)).toEqual(["invoice-signing"]);
  });
  it("filters on the name, ignoring case", () => {
    const g = groupCredentials(rows, " anthropic ");
    expect(g.secret).toHaveLength(2);
    expect(g.crypto).toEqual([]);
  });
});
