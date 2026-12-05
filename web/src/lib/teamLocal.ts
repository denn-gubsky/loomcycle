// teamLocal — what a team definition declares for itself, read off its graph
// JSON for the Teams page: its variables and its `local` agents, skills,
// channels, schedules and webhooks. Each entry gets a one-line summary.
//
// Only names and shapes are read. A webhook's secrets are env-var NAMES in the
// definition (`signing_secret_env`, `bearer_token_env`) and only those fields
// are read, so a summary can never carry a secret value.

import { declaredVars, type VarField } from "./teamStart";

type Obj = Record<string, unknown>;
const isObj = (v: unknown): v is Obj => typeof v === "object" && v !== null && !Array.isArray(v);
const str = (v: unknown): string => (typeof v === "string" ? v.trim() : "");

/** The kinds a team may declare under `local`, in the order the page lists them. */
export const LOCAL_KINDS = ["agents", "skills", "channels", "schedules", "webhooks"] as const;
export type LocalKind = (typeof LOCAL_KINDS)[number];

export interface LocalEntry {
  name: string;
  summary: string;
}

export interface TeamOwnDefinitions {
  vars: VarField[];
  local: Record<LocalKind, LocalEntry[]>;
}

/** The summaries' words, in the page's language. ENGLISH_LOCAL is the default. */
export interface LocalMessages {
  model(model: string): string;
  providerTier(provider: string, tier: string): string;
  tier(tier: string): string;
  defaultRouting(): string;
  tools(tools: string): string;
  noTools(): string;
  noDescription(): string;
  scope(scope: string): string;
  noScope(): string;
  noCadence(): string;
  noChannel(): string;
  hmacSecret(env: string): string;
  hmacNoEnv(): string;
  bearerToken(env: string): string;
  bearerNoEnv(): string;
  noAuth(): string;
  auth(kind: string): string;
}

export const ENGLISH_LOCAL: LocalMessages = {
  model: (model) => `model ${model}`,
  providerTier: (provider, tier) => `${provider}, tier ${tier}`,
  tier: (tier) => `tier ${tier}`,
  defaultRouting: () => "default routing",
  tools: (tools) => `tools: ${tools}`,
  noTools: () => "no tools",
  noDescription: () => "(no description)",
  scope: (scope) => `scope ${scope}`,
  noScope: () => "no scope set",
  noCadence: () => "(no cadence)",
  noChannel: () => "(no channel)",
  hmacSecret: (env) => `hmac, secret in ${env}`,
  hmacNoEnv: () => "hmac, no secret env set",
  bearerToken: (env) => `bearer, token in ${env}`,
  bearerNoEnv: () => "bearer, no token env set",
  noAuth: () => "no auth",
  auth: (kind) => `auth ${kind}`,
};

/** teamOwnDefinitions reads a definition's `vars` and `local` block. `team` and
 *  `tenant` (the team's owning tenant, "" for the shared one) build each
 *  webhook's route. */
export function teamOwnDefinitions(
  definition: unknown,
  team: string,
  tenant: string,
  m: LocalMessages = ENGLISH_LOCAL,
): TeamOwnDefinitions {
  const local = isObj(definition) && isObj(definition.local) ? definition.local : {};
  const entries = (kind: LocalKind, summarize: (name: string, body: Obj) => string): LocalEntry[] => {
    const block = local[kind];
    if (!isObj(block)) return [];
    return Object.entries(block).map(([name, body]) => ({ name, summary: summarize(name, isObj(body) ? body : {}) }));
  };
  return {
    vars: declaredVars(definition),
    local: {
      agents: entries("agents", (_, b) => agentSummary(b, m)),
      skills: entries("skills", (_, b) => skillSummary(b, m)),
      channels: entries("channels", (_, b) => channelSummary(b, m)),
      schedules: entries("schedules", (_, b) => scheduleSummary(b, m)),
      webhooks: entries("webhooks", (name, b) => webhookSummary(b, webhookRoute(tenant, team, name), m)),
    },
  };
}

/** countOwnDefinitions is how many variables and local entries there are. */
export function countOwnDefinitions(d: TeamOwnDefinitions): number {
  return d.vars.length + LOCAL_KINDS.reduce((n, k) => n + d.local[k].length, 0);
}

/** agentSummary: where it routes, then its tools. */
export function agentSummary(body: Obj, m: LocalMessages = ENGLISH_LOCAL): string {
  const provider = str(body.provider);
  const model = str(body.model);
  const tier = str(body.tier);
  let routing: string;
  if (provider && model) routing = `${provider}/${model}`;
  else if (model) routing = m.model(model);
  else if (provider) routing = tier ? m.providerTier(provider, tier) : provider;
  else if (tier) routing = m.tier(tier);
  else routing = m.defaultRouting();
  const tools = Array.isArray(body.tools) ? body.tools.filter((t): t is string => typeof t === "string") : [];
  return `${routing} · ${tools.length > 0 ? m.tools(tools.join(", ")) : m.noTools()}`;
}

/** skillSummary: its description, or the tools it needs when it has none. */
export function skillSummary(body: Obj, m: LocalMessages = ENGLISH_LOCAL): string {
  const description = str(body.description);
  if (description) return description;
  const tools = Array.isArray(body.tools) ? body.tools.filter((t): t is string => typeof t === "string") : [];
  return tools.length > 0 ? `${m.noDescription()} · ${m.tools(tools.join(", "))}` : m.noDescription();
}

/** channelSummary: its scope. */
export function channelSummary(body: Obj, m: LocalMessages = ENGLISH_LOCAL): string {
  const scope = str(body.scope);
  return scope ? m.scope(scope) : m.noScope();
}

/** scheduleSummary: the cadence and the channel each tick goes to. */
export function scheduleSummary(body: Obj, m: LocalMessages = ENGLISH_LOCAL): string {
  return `${str(body.schedule) || m.noCadence()} → ${str(body.channel) || m.noChannel()}`;
}

/** webhookRoute is the path a team's own webhook answers on while a walk of
 *  the team runs: with the tenant segment for a team in a tenant, without it
 *  for one in the shared tenant. */
export function webhookRoute(tenant: string, team: string, name: string): string {
  const seg = encodeURIComponent;
  return tenant
    ? `/v1/_teams/${seg(tenant)}/${seg(team)}/webhooks/${seg(name)}`
    : `/v1/_teams/${seg(team)}/webhooks/${seg(name)}`;
}

/** webhookSummary: the route, how a delivery authenticates (naming the env
 *  var that holds the secret, never a value) and the channel it publishes to. */
export function webhookSummary(body: Obj, route: string, m: LocalMessages = ENGLISH_LOCAL): string {
  const auth = isObj(body.auth) ? body.auth : {};
  const kind = str(auth.kind) || "hmac";
  let how: string;
  if (kind === "hmac") {
    const env = str(auth.signing_secret_env);
    how = env ? m.hmacSecret(env) : m.hmacNoEnv();
  } else if (kind === "bearer") {
    const env = str(auth.bearer_token_env);
    how = env ? m.bearerToken(env) : m.bearerNoEnv();
  } else if (kind === "none") {
    how = m.noAuth();
  } else {
    how = m.auth(kind);
  }
  return `POST ${route} · ${how} → ${str(body.channel) || m.noChannel()}`;
}

/** readLocalAgent is one of the team's own agents' body (the overlay an agent
 *  definition takes), or undefined when the definition declares no such agent. */
export function readLocalAgent(definition: unknown, name: string): Obj | undefined {
  if (!isObj(definition) || !isObj(definition.local) || !isObj(definition.local.agents)) return undefined;
  const body = definition.local.agents[name];
  return isObj(body) ? body : undefined;
}

/** writeLocalAgent returns the definition with one local agent's body
 *  replaced, everything else — the other agents, the other local kinds, the
 *  graph — as it was. The input is not modified. A name the definition does
 *  not declare leaves it unchanged: this edits agents, it does not add them. */
export function writeLocalAgent(definition: unknown, name: string, body: Obj): unknown {
  if (readLocalAgent(definition, name) === undefined) return definition;
  const def = definition as Obj;
  const local = def.local as Obj;
  return { ...def, local: { ...local, agents: { ...(local.agents as Obj), [name]: body } } };
}

const nonEmpty = (v: unknown): boolean => isObj(v) && Object.keys(v).length > 0;
const absent = (v: unknown): boolean => v === undefined || v === null;

/** keepOwnDefinitionRemovals is a team fork's graph with every variable list
 *  or local kind the operator removed sent as a clear. A fork keeps the
 *  parent's `vars`, and each parent `local` kind, when the key is absent (or
 *  null) — a `local` block without a kind, or no `local` at all, leaves that
 *  kind alone — so deleting the key from the editor would save a version that
 *  still declares them. Only an empty object declares none, so that is what is
 *  sent for each section the parent had and the edit dropped. A section the
 *  edit still carries, even emptied by hand, is sent as written. A dropped
 *  `max_iterations` is sent as 0, the default, for the same reason. */
export function keepOwnDefinitionRemovals(source: unknown, edited: unknown): unknown {
  if (!isObj(source) || !isObj(edited)) return edited;
  let out: Obj = edited;
  if (nonEmpty(source.vars) && absent(edited.vars)) out = { ...out, vars: {} };
  // A fork keeps the parent's cap when the key is absent; 0 is the default.
  if (typeof source.max_iterations === "number" && source.max_iterations !== 0 && absent(edited.max_iterations)) {
    out = { ...out, max_iterations: 0 };
  }
  const had = isObj(source.local) ? source.local : {};
  const dropped = LOCAL_KINDS.filter((k) => nonEmpty(had[k]));
  if (dropped.length === 0) return out;
  const local = edited.local;
  // A `local` that is neither absent nor an object is the server's to refuse.
  if (!absent(local) && !isObj(local)) return out;
  const nextLocal: Obj = isObj(local) ? { ...local } : {};
  let changed = false;
  for (const k of dropped) {
    if (absent(nextLocal[k])) {
      nextLocal[k] = {};
      changed = true;
    }
  }
  return changed ? { ...out, local: nextLocal } : out;
}
