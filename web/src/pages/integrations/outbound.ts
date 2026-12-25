// The outbound webhook form's model (RFC HX), as pure functions: an
// OutboundWebhookDefinition read into form state and written back, and what a
// listing shows of one — tested without a page.
//
// The form checks only shape (a required field, a number, JSON). Every rule of
// the definition — the host list, the credential covering the URL, the
// ceilings, a placeholder naming a declared path parameter — is the server's,
// and its refusal is shown as it comes.

export type OutboundMethod = "POST" | "PUT" | "PATCH" | "GET" | "DELETE";
export const OUTBOUND_METHODS: readonly OutboundMethod[] = ["POST", "PUT", "PATCH", "GET", "DELETE"];
export type OutboundAuthKind = "" | "none" | "bearer" | "basic" | "header";
export const OUTBOUND_AUTH_KINDS: readonly Exclude<OutboundAuthKind, "">[] = ["none", "bearer", "basic", "header"];
export const PARAM_TYPES = ["string", "integer", "number", "boolean"] as const;

export interface KV {
  key: string;
  value: string;
}

export interface ParamRow {
  name: string;
  in: "path" | "query";
  type: "" | (typeof PARAM_TYPES)[number];
  enumList: string; // comma-separated
  pattern: string;
  maxLength: string;
  required: boolean;
  description: string;
}

// Number fields are kept as typed, so an empty box means "the default".
export interface OutboundForm {
  description: string;
  url: string;
  urlCredential: string;
  method: OutboundMethod;
  authKind: OutboundAuthKind;
  credential: string;
  authHeader: string;
  headers: KV[];
  signingSecret: string;
  params: ParamRow[];
  bodySchema: string; // JSON text
  call: boolean;
  send: boolean;
  timeoutMs: string;
  maxRequestBytes: string;
  maxResponseBytes: string;
  retries: string;
  sendMaxAttempts: string;
  sendMaxAgeSeconds: string;
  rateRpm: string;
  rateBurst: string;
  enabled: boolean;
}

export function emptyParam(): ParamRow {
  return { name: "", in: "query", type: "", enumList: "", pattern: "", maxLength: "", required: true, description: "" };
}

const o = (v: unknown): Record<string, unknown> => (v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : {});
const s = (v: unknown): string => (typeof v === "string" ? v : "");
const n = (v: unknown): string => (typeof v === "number" && Number.isFinite(v) ? String(v) : "");

export function formFromDefinition(def: Record<string, unknown> | undefined): OutboundForm {
  const d = o(def);
  const auth = o(d.auth);
  const send = o(d.send);
  const rl = o(d.rate_limit);
  const modes = Array.isArray(d.modes) ? d.modes.filter((m): m is string => typeof m === "string") : [];
  const method = s(d.method).toUpperCase();
  return {
    description: s(d.description),
    url: s(d.url),
    urlCredential: s(d.url_credential),
    method: (OUTBOUND_METHODS as readonly string[]).includes(method) ? (method as OutboundMethod) : "POST",
    authKind: (OUTBOUND_AUTH_KINDS as readonly string[]).includes(s(auth.kind)) ? (s(auth.kind) as OutboundAuthKind) : "",
    credential: s(auth.credential),
    authHeader: s(auth.header),
    headers: Object.entries(o(d.headers)).map(([key, value]) => ({ key, value: s(value) })),
    signingSecret: s(d.signing_secret),
    params: Object.entries(o(d.params)).map(([name, raw]) => {
      const p = o(raw);
      const type = s(p.type);
      return {
        name,
        in: s(p.in) === "path" ? "path" : "query",
        type: (PARAM_TYPES as readonly string[]).includes(type) ? (type as ParamRow["type"]) : "",
        enumList: Array.isArray(p.enum) ? p.enum.filter((e): e is string => typeof e === "string").join(", ") : "",
        pattern: s(p.pattern),
        maxLength: n(p.max_length),
        required: p.required !== false,
        description: s(p.description),
      };
    }),
    bodySchema: d.body_schema === undefined ? "" : JSON.stringify(d.body_schema, null, 2),
    // No modes written means both.
    call: modes.length === 0 || modes.includes("call"),
    send: modes.length === 0 || modes.includes("send"),
    timeoutMs: n(d.timeout_ms),
    maxRequestBytes: n(d.max_request_bytes),
    maxResponseBytes: n(d.max_response_bytes),
    retries: n(d.retries),
    sendMaxAttempts: n(send.max_attempts),
    sendMaxAgeSeconds: n(send.max_age_seconds),
    rateRpm: n(rl.requests_per_minute),
    rateBurst: n(rl.burst),
    enabled: d.enabled !== false,
  };
}

// FormProblem names what the form found wrong, for the modal to word: a key
// of the catalog plus the field it is about.
export type FormProblem =
  | { kind: "required"; field: string }
  | { kind: "number"; field: string }
  | { kind: "json"; field: string; error: string };

// definitionFromForm writes the form back as a whole definition. Empty fields
// are left out (the server's defaults apply); `enabled` is written only when
// false, and `modes` only when not both, so an untouched form round-trips to
// the definition it came from.
export function definitionFromForm(f: OutboundForm): { definition: Record<string, unknown> } | { problem: FormProblem } {
  if (!f.url.trim()) return { problem: { kind: "required", field: "url" } };
  const def: Record<string, unknown> = { url: f.url.trim() };
  if (f.urlCredential.trim()) def.url_credential = f.urlCredential.trim();
  if (f.description.trim()) def.description = f.description.trim();
  if (f.method !== "POST") def.method = f.method;
  const auth: Record<string, unknown> = {};
  if (f.authKind) auth.kind = f.authKind;
  if (f.credential.trim()) auth.credential = f.credential.trim();
  if (f.authHeader.trim()) auth.header = f.authHeader.trim();
  if (Object.keys(auth).length > 0) def.auth = auth;
  const headers: Record<string, string> = {};
  for (const h of f.headers) if (h.key.trim()) headers[h.key.trim()] = h.value;
  if (Object.keys(headers).length > 0) def.headers = headers;
  if (f.signingSecret.trim()) def.signing_secret = f.signingSecret.trim();
  const params: Record<string, unknown> = {};
  for (const p of f.params) {
    const name = p.name.trim();
    if (!name) continue;
    const out: Record<string, unknown> = { in: p.in };
    if (p.type) out.type = p.type;
    const en = p.enumList.split(",").map((e) => e.trim()).filter(Boolean);
    if (en.length > 0) out.enum = en;
    if (p.pattern.trim()) out.pattern = p.pattern.trim();
    const ml = whole(p.maxLength);
    if (ml === null) return { problem: { kind: "number", field: `params.${name}.max_length` } };
    if (ml !== undefined) out.max_length = ml;
    if (!p.required) out.required = false;
    if (p.description.trim()) out.description = p.description.trim();
    params[name] = out;
  }
  if (Object.keys(params).length > 0) def.params = params;
  if (f.bodySchema.trim()) {
    try {
      def.body_schema = JSON.parse(f.bodySchema);
    } catch (e) {
      return { problem: { kind: "json", field: "body_schema", error: e instanceof Error ? e.message : String(e) } };
    }
  }
  if (!(f.call && f.send)) {
    const modes: string[] = [];
    if (f.call) modes.push("call");
    if (f.send) modes.push("send");
    def.modes = modes;
  }
  const numbers: [string, string, (v: number) => void][] = [
    ["timeout_ms", f.timeoutMs, (v) => (def.timeout_ms = v)],
    ["max_request_bytes", f.maxRequestBytes, (v) => (def.max_request_bytes = v)],
    ["max_response_bytes", f.maxResponseBytes, (v) => (def.max_response_bytes = v)],
    ["retries", f.retries, (v) => (def.retries = v)],
  ];
  const send: Record<string, number> = {};
  const rate: Record<string, number> = {};
  numbers.push(
    ["send.max_attempts", f.sendMaxAttempts, (v) => (send.max_attempts = v)],
    ["send.max_age_seconds", f.sendMaxAgeSeconds, (v) => (send.max_age_seconds = v)],
    ["rate_limit.requests_per_minute", f.rateRpm, (v) => (rate.requests_per_minute = v)],
    ["rate_limit.burst", f.rateBurst, (v) => (rate.burst = v)],
  );
  for (const [field, text, set] of numbers) {
    const v = whole(text);
    if (v === null) return { problem: { kind: "number", field } };
    if (v !== undefined) set(v);
  }
  if (Object.keys(send).length > 0) def.send = send;
  if (Object.keys(rate).length > 0) def.rate_limit = rate;
  if (!f.enabled) def.enabled = false;
  return { definition: def };
}

// whole is a typed whole number: undefined for an empty box, null for text
// that is not one.
function whole(text: string): number | undefined | null {
  const t = text.trim();
  if (t === "") return undefined;
  return /^\d+$/.test(t) ? Number(t) : null;
}

// OutboundSummary is what a listing shows of a definition.
export interface OutboundSummary {
  host: string;
  method: string;
  modes: string[];
  enabled: boolean;
}

export function summarize(def: Record<string, unknown> | undefined): OutboundSummary {
  const d = o(def);
  let host = "";
  try {
    // A {param} placeholder is valid in a URL path, so the host parses.
    host = new URL(s(d.url)).host;
  } catch {
    host = s(d.url);
  }
  const modes = Array.isArray(d.modes) && d.modes.length > 0 ? d.modes.filter((m): m is string => typeof m === "string") : ["call", "send"];
  return { host, method: s(d.method).toUpperCase() || "POST", modes, enabled: d.enabled !== false };
}

// paramNames are the parameters a definition declares, in a stable order: the
// keys a test request is asked for.
export function paramNames(def: Record<string, unknown> | undefined): string[] {
  return Object.keys(o(o(def).params)).sort();
}
