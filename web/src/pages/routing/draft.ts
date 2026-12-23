import type {
  ModelConfigCandidateInput,
  ModelConfigLayer,
  ModelConfigList,
  ModelConfigPatch,
  ModelConfigPriceInput,
  ModelConfigSource,
  ModelConfigView,
} from "../../api";

// The routing page's draft: the layer being edited, as a document. Every edit
// makes a new layer, what the page shows is viewOf(inherited, layer), and what
// it sends is the merge patch from the stored layer to the draft. Nothing here
// decides whether a change is allowed: the server does, on check and on save.

export const TIERS = ["low", "middle", "high"] as const;

/** One model of a tier: an alias, or a provider and its model. */
export interface Candidate {
  alias?: string;
  provider?: string;
  model?: string;
}

export const candidateLabel = (c: Candidate): string => c.alias ?? `${c.provider ?? ""}/${c.model ?? ""}`;

type Aliases = Pick<ModelConfigView, "models">;

// besideProvider: the entry names an alias AND a provider of its own, as the
// yaml may ({provider: ollama, model: fast}), so the alias's provider is not the
// one it runs on. It shows only where the two differ, which is where it matters.
const besideProvider = (view: Aliases, c: Candidate): boolean => {
  const a = c.alias ? view.models[c.alias] : undefined;
  return !!a && (a.provider !== c.provider || (a.model ?? a.model_pattern) !== c.model);
};

const toInput = (view: Aliases, c: Candidate): ModelConfigCandidateInput =>
  !c.alias
    ? { provider: c.provider ?? "", model: c.model ?? "" }
    : besideProvider(view, c)
      ? { provider: c.provider ?? "", model: c.alias }
      : c.alias; // sent by name, so it follows the alias when that is changed

/** What a run of a view would make of an entry. */
export function expand(view: Aliases, c: ModelConfigCandidateInput): Candidate {
  if (typeof c !== "string") return { provider: c.provider, model: c.model };
  const a = view.models[c];
  return a ? { alias: c, provider: a.provider, model: a.model ?? a.model_pattern } : { alias: c };
}

const plain = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);
const same = (a: unknown, b: unknown): boolean => JSON.stringify(sorted(a)) === JSON.stringify(sorted(b));
const sorted = (v: unknown): unknown =>
  plain(v) ? Object.fromEntries(Object.keys(v).sort().map((k) => [k, sorted(v[k])])) : Array.isArray(v) ? v.map(sorted) : v;

/** The JSON merge patch (RFC 7396) that turns from into to. */
export function mergePatch(from: ModelConfigLayer, to: ModelConfigLayer): ModelConfigPatch {
  const diff = (a: Record<string, unknown>, b: Record<string, unknown>): Record<string, unknown> => {
    const out: Record<string, unknown> = {};
    for (const k of Object.keys(a)) if (!(k in b)) out[k] = null;
    for (const [k, v] of Object.entries(b)) {
      const was = a[k];
      if (plain(v) && plain(was)) {
        const d = diff(was, v);
        if (Object.keys(d).length > 0) out[k] = d;
      } else if (!same(was, v)) out[k] = v;
    }
    return out;
  };
  return diff(from as Record<string, unknown>, to as Record<string, unknown>) as ModelConfigPatch;
}

/** from with patch applied: a draft carried over to a newer revision. */
export function applyPatch(from: ModelConfigLayer, patch: ModelConfigPatch): ModelConfigLayer {
  const apply = (a: unknown, p: unknown): unknown => {
    if (!plain(p)) return p;
    const out: Record<string, unknown> = plain(a) ? { ...a } : {};
    for (const [k, v] of Object.entries(p)) {
      if (v === null) delete out[k];
      else out[k] = apply(out[k], v);
    }
    return out;
  };
  return tidy(apply(from, patch) as ModelConfigLayer);
}

// tidy drops blocks with nothing in them, so that undoing an edit leaves no
// trace. A user tier's own entry is kept: an empty one declares the user tier.
function tidy(l: ModelConfigLayer): ModelConfigLayer {
  const out: ModelConfigLayer = { ...l };
  if (out.user_tiers) {
    out.user_tiers = Object.fromEntries(
      Object.entries(out.user_tiers).map(([n, ut]) => [n, ut.tiers && Object.keys(ut.tiers).length === 0 ? without(ut, "tiers") : ut]),
    );
  }
  if (out.pricing?.models && Object.keys(out.pricing.models).length === 0) out.pricing = without(out.pricing, "models");
  if (out.hide) out.hide = Object.fromEntries(Object.entries(out.hide).filter(([, v]) => (v as string[]).length > 0));
  for (const k of ["models", "tiers", "user_tiers", "defaults", "pricing", "hide"] as const) {
    if (out[k] && Object.keys(out[k]!).length === 0) delete out[k];
  }
  return out;
}

function without<T extends object>(o: T, key: string): T {
  const out = { ...o } as Record<string, unknown>;
  delete out[key];
  return out as T;
}

/** The entries two layers differ in, by their path in the document. */
export function changedPaths(from: ModelConfigLayer, to: ModelConfigLayer): string[] {
  const entries = (l: ModelConfigLayer): Map<string, unknown> => {
    const out = new Map<string, unknown>();
    for (const [n, v] of Object.entries(l.models ?? {})) out.set(`models.${n}`, v);
    for (const [n, v] of Object.entries(l.tiers ?? {})) out.set(`tiers.${n}`, v);
    for (const [n, ut] of Object.entries(l.user_tiers ?? {})) {
      const { tiers, ...fields } = ut;
      const own = [...Object.entries(tiers ?? {}).map(([t, v]) => [`tiers.${t}`, v] as const), ...Object.entries(fields)];
      if (own.length === 0) out.set(`user_tiers.${n}`, true);
      for (const [f, v] of own) out.set(`user_tiers.${n}.${f}`, v);
    }
    if (l.provider_priority) out.set("provider_priority", l.provider_priority);
    if (l.defaults) out.set("defaults", l.defaults);
    if (l.pricing?.currency) out.set("pricing.currency", l.pricing.currency);
    for (const [n, v] of Object.entries(l.pricing?.models ?? {})) out.set(`pricing.${n}`, v);
    for (const [block, names] of Object.entries(l.hide ?? {})) for (const n of names ?? []) out.set(`hide.${block}.${n}`, true);
    return out;
  };
  const a = entries(from);
  const b = entries(to);
  return [...new Set([...a.keys(), ...b.keys()])].filter((k) => !same(a.get(k), b.get(k))).sort();
}

/** What runs would resolve against with this layer over inherited: the server's
 *  merge, for showing an edit before it is checked. */
export function viewOf(inherited: ModelConfigView, layer: ModelConfigLayer, source: ModelConfigSource): ModelConfigView {
  const hidden = layer.hide ?? {};
  const v: ModelConfigView = {
    ...inherited,
    models: { ...inherited.models },
    tiers: { ...inherited.tiers },
    user_tiers: { ...inherited.user_tiers },
    pricing: { ...inherited.pricing, models: { ...inherited.pricing.models } },
  };
  for (const n of hidden.models ?? []) delete v.models[n];
  for (const n of hidden.tiers ?? []) delete v.tiers[n];
  for (const n of hidden.user_tiers ?? []) delete v.user_tiers[n];
  for (const [n, a] of Object.entries(layer.models ?? {})) v.models[n] = { ...a, source };
  // Every list is read again: an alias this layer retargets moves the lists
  // that name it, inherited ones too.
  const reread = (l: ModelConfigList): ModelConfigList => ({ ...l, candidates: l.candidates.map((c) => (c.alias && layer.models?.[c.alias] && !besideProvider(inherited, c) ? expand(v, c.alias) : c)) });
  const list = (cands: ModelConfigCandidateInput[], listOrder: boolean): ModelConfigList => ({
    candidates: cands.map((c) => expand(v, c)),
    list_order: listOrder,
    source,
  });
  const priority = (layer.provider_priority ?? []).length > 0;
  for (const [t, l] of Object.entries(v.tiers)) v.tiers[t] = { ...reread(l), list_order: l.list_order && !priority };
  if (priority) {
    v.provider_priority = layer.provider_priority!;
    v.provider_priority_source = source;
  }
  for (const [t, cands] of Object.entries(layer.tiers ?? {})) v.tiers[t] = list(cands, !priority);
  for (const [n, ut] of Object.entries(v.user_tiers)) {
    v.user_tiers[n] = { ...ut, tiers: Object.fromEntries(Object.entries(ut.tiers).map(([t, l]) => [t, reread(l)])) };
  }
  for (const [n, ut] of Object.entries(layer.user_tiers ?? {})) {
    const { tiers, ...fields } = ut;
    const was = v.user_tiers[n] ?? { tiers: {}, fallback_on_error: false, source };
    const ownPriority = (ut.provider_priority ?? []).length > 0;
    const merged = Object.fromEntries(Object.entries(was.tiers).map(([t, l]) => [t, { ...l, list_order: l.list_order && !ownPriority }]));
    for (const [t, cands] of Object.entries(tiers ?? {})) merged[t] = list(cands, !ownPriority);
    // The server leaves a zero out.
    const set = Object.fromEntries(Object.entries({ ...was, ...fields }).filter(([, x]) => x !== 0)) as typeof was;
    v.user_tiers[n] = { ...set, tiers: merged, source };
  }
  if (layer.defaults) v.defaults = { ...layer.defaults, ...(layer.defaults.provider ? {} : expandDefault(v, layer.defaults.model)), source };
  for (const [k, p] of Object.entries(layer.pricing?.models ?? {})) v.pricing.models[k] = { ...p, source };
  if (layer.pricing?.currency) v.pricing.currency = layer.pricing.currency;
  return v;
}

function expandDefault(v: ModelConfigView, model?: string): { provider?: string; model?: string } {
  const a = model ? v.models[model] : undefined;
  return a ? { provider: a.provider, model: a.model } : { model };
}

// --- edits: each returns a new layer ---

/** Where a tier's list is: the library's ("") or a user tier's own. */
export interface TierRef {
  userTier: string;
  tier: string;
}

export const tierPath = (r: TierRef): string => (r.userTier ? `user_tiers.${r.userTier}.tiers.${r.tier}` : `tiers.${r.tier}`);

const unhide = (l: ModelConfigLayer, block: "models" | "tiers" | "user_tiers", name: string): ModelConfigLayer => {
  const left = (l.hide?.[block] ?? []).filter((n) => n !== name);
  return { ...l, hide: { ...l.hide, [block]: left } };
};

/** Sets a tier's list; null goes back to the inherited one. */
export function setList(l: ModelConfigLayer, r: TierRef, list: Candidate[] | null, view: Aliases): ModelConfigLayer {
  const put = (tiers: Record<string, ModelConfigCandidateInput[]> | undefined) =>
    list ? { ...tiers, [r.tier]: list.map((c) => toInput(view, c)) } : without({ ...tiers }, r.tier);
  if (!r.userTier) return tidy({ ...unhide(l, "tiers", r.tier), tiers: put(l.tiers) });
  const ut = l.user_tiers?.[r.userTier] ?? {};
  return dropIdle(tidy({ ...l, user_tiers: { ...l.user_tiers, [r.userTier]: { ...ut, tiers: put(ut.tiers) } } }), r.userTier, list !== null);
}

// dropIdle takes out a user tier's entry that says nothing, unless it is the
// one that declares the user tier (keep).
function dropIdle(l: ModelConfigLayer, name: string, keep: boolean): ModelConfigLayer {
  const ut = l.user_tiers?.[name];
  if (keep || !ut || Object.keys(ut).length > 0) return l;
  return tidy({ ...l, user_tiers: without({ ...l.user_tiers }, name) });
}

export type UserTierFields = Omit<NonNullable<ModelConfigLayer["user_tiers"]>[string], "tiers">;

/** Sets fields of a user tier; an undefined one goes back to the inherited. */
export function setUserTier(l: ModelConfigLayer, name: string, fields: UserTierFields, inheritedToo: boolean): ModelConfigLayer {
  const ut = { ...l.user_tiers?.[name], ...fields } as Record<string, unknown>;
  for (const k of Object.keys(ut)) if (ut[k] === undefined) delete ut[k];
  return dropIdle(tidy({ ...unhide(l, "user_tiers", name), user_tiers: { ...l.user_tiers, [name]: ut } }), name, !inheritedToo);
}

/** Takes the layer's own version of an entry away. */
export function resetEntry(l: ModelConfigLayer, block: "models" | "tiers" | "user_tiers", name: string): ModelConfigLayer {
  return tidy({ ...unhide(l, block, name), [block]: without({ ...l[block] }, name) });
}

/** Hides an inherited entry. */
export function hideEntry(l: ModelConfigLayer, block: "models" | "tiers" | "user_tiers", name: string): ModelConfigLayer {
  const clean = resetEntry(l, block, name);
  return { ...clean, hide: { ...clean.hide, [block]: [...(clean.hide?.[block] ?? []), name].sort() } };
}

export function setAlias(l: ModelConfigLayer, name: string, provider: string, model: string): ModelConfigLayer {
  return tidy({ ...unhide(l, "models", name), models: { ...l.models, [name]: { provider, model } } });
}

export function setDefaults(l: ModelConfigLayer, c: Candidate | null): ModelConfigLayer {
  if (!c) return tidy(without(l, "defaults"));
  return { ...l, defaults: c.alias ? { model: c.alias } : { provider: c.provider, model: c.model } };
}

export function setPriority(l: ModelConfigLayer, order: string[] | null): ModelConfigLayer {
  return order && order.length > 0 ? { ...l, provider_priority: order } : without(l, "provider_priority");
}

export function setPrice(l: ModelConfigLayer, key: string, price: ModelConfigPriceInput | null): ModelConfigLayer {
  const models = price ? { ...l.pricing?.models, [key]: price } : without({ ...l.pricing?.models }, key);
  return tidy({ ...l, pricing: { ...l.pricing, models } });
}

/** Swaps two neighbours of a list. */
export function moved<T>(list: readonly T[], from: number, to: number): T[] {
  const out = [...list];
  if (to < 0 || to >= out.length) return out;
  [out[from], out[to]] = [out[to]!, out[from]!];
  return out;
}

/** The problem of the entry at path. */
export function problemAt(problems: readonly { path: string; message: string }[], path: string): string | undefined {
  return problems.find((p) => p.path === path)?.message;
}

/** The list a tier runs. A user tier with none of its own runs the library's,
 *  without the providers its own order leaves out. */
export function runList(v: ModelConfigView, at: TierRef): ModelConfigView["tiers"][string] | undefined {
  if (!at.userTier) return v.tiers[at.tier];
  const ut = v.user_tiers[at.userTier];
  const own = ut?.tiers[at.tier];
  const library = v.tiers[at.tier];
  const order = ut?.provider_priority;
  if (own || !library || !order?.length) return own ?? library;
  return { ...library, candidates: library.candidates.filter((c) => !c.provider || order.includes(c.provider)) };
}
