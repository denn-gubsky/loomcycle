import { describe, expect, it } from "vitest";
import { definitionFromForm, formFromDefinition, paramNames, summarize } from "./outbound";

const FULL = {
  description: "Open a ticket",
  url: "https://tickets.example.invalid/v1/queues/{queue}/tickets",
  method: "PUT",
  auth: { kind: "header", credential: "$cred:tickets", header: "X-Api-Key" },
  headers: { "X-Source": "loomcycle" },
  signing_secret: "$cred:tickets-signing",
  params: {
    queue: { in: "path", enum: ["support", "billing"] },
    urgency: { in: "query", type: "integer", max_length: 2, required: false, description: "1 to 5" },
  },
  body_schema: { type: "object", required: ["title"] },
  modes: ["send"],
  timeout_ms: 5000,
  max_request_bytes: 1024,
  max_response_bytes: 2048,
  retries: 2,
  send: { max_attempts: 5, max_age_seconds: 3600 },
  rate_limit: { requests_per_minute: 60, burst: 5 },
  enabled: false,
};

describe("the outbound webhook form", () => {
  it("round-trips a definition that uses every field", () => {
    const out = definitionFromForm(formFromDefinition(FULL));
    expect(out).toEqual({ definition: FULL });
  });

  // The form writes the whole definition, so a field it does not know would be
  // dropped from the next version of a webhook that has it.
  it("keeps url_credential in a new version", () => {
    const def = { url: "https://flows.example.invalid", url_credential: "$cred:teams" };
    expect(definitionFromForm(formFromDefinition(def))).toEqual({ definition: def });
  });

  it("writes the server's defaults as absent, so a minimal definition stays minimal", () => {
    const min = { url: "https://example.invalid/hook" };
    expect(definitionFromForm(formFromDefinition(min))).toEqual({ definition: min });
  });

  it("names the field a shape check refuses", () => {
    const f = formFromDefinition({ url: "https://example.invalid/hook" });
    expect(definitionFromForm({ ...f, url: " " })).toEqual({ problem: { kind: "required", field: "url" } });
    expect(definitionFromForm({ ...f, retries: "two" })).toEqual({ problem: { kind: "number", field: "retries" } });
    const bad = definitionFromForm({ ...f, bodySchema: "{" });
    expect("problem" in bad && bad.problem.kind === "json" && bad.problem.field).toBe("body_schema");
  });
});

describe("what a listing shows", () => {
  it("reads host, method and modes, with the defaults filled in", () => {
    expect(summarize({ url: "https://h.example.invalid/a/{b}" })).toEqual({
      host: "h.example.invalid",
      method: "POST",
      modes: ["call", "send"],
      enabled: true,
    });
    expect(summarize(FULL)).toEqual({ host: "tickets.example.invalid", method: "PUT", modes: ["send"], enabled: false });
  });

  it("lists the declared parameters sorted", () => {
    expect(paramNames(FULL)).toEqual(["queue", "urgency"]);
    expect(paramNames(undefined)).toEqual([]);
  });
});
