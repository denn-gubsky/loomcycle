import { editText, type EditMessage } from "./editText";

// The server masks the secret-bearing fields of a yaml MCP server before the
// Library sees them (header and env values, URL userinfo, query values and
// fragment become "****"). A fork seeded from that definition would save the
// mask as the real value and break the connection, so the editor refuses to
// submit while one is still there.
export const MASKED_VALUE = "****";

// The two reference forms the message offers, passed as values: they are
// syntax the operator types, and `${…}` would otherwise read as a placeholder.
const REFS = { mask: MASKED_VALUE, cred: "$cred:<name>", runCred: "${run.credentials.<name>}" };

/** The structured form of maskedSecretProblem, for the editor to translate. */
export function maskedSecretProblemOf(fields: {
  url?: string;
  headers?: { key: string; value: string }[];
  env?: { key: string; value: string }[];
}): EditMessage | null {
  if (fields.url?.includes(MASKED_VALUE)) return { key: "edit.problem.maskedUrl", vars: REFS };
  for (const [msg, rows] of [
    ["edit.problem.maskedHeader", fields.headers],
    ["edit.problem.maskedEnv", fields.env],
  ] as const) {
    for (const { key, value } of rows ?? []) {
      if (key.trim() && value.includes(MASKED_VALUE)) {
        return { key: msg, vars: { ...REFS, key: key.trim() } };
      }
    }
  }
  return null;
}

/** maskedSecretProblem reports a masked value still in the form, in English. */
export function maskedSecretProblem(fields: Parameters<typeof maskedSecretProblemOf>[0]): string | null {
  const p = maskedSecretProblemOf(fields);
  return p ? editText(p) : null;
}
