import { useEffect, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import {
  type ModelConfigIssue,
  type ModelConfigLayer,
  type ModelConfigList,
  type ModelConfigMove,
  type ModelConfigPolicy,
  type ModelConfigOwnProvider,
  type ModelConfigResult,
  type ModelConfigRevision,
  type ModelConfigSource,
  type ModelConfigTarget,
  type ModelConfigView,
  type RoutingCandidate,
  type RoutingResponse,
  createCredential,
  listModelConfigRevisions,
  restoreModelConfig,
  setModelConfigPolicy,
} from "../../api";
import ErrorNotice from "../../components/ErrorNotice";
import { MetaGrid } from "../../components/console/parts";
import { useFormat } from "@loomcycle/i18n";
import { useCostT, type CostT } from "../../i18n/cost";
import {
  TIERS,
  type Candidate,
  type DraftProvider,
  type TierRef,
  type UserTierFields,
  candidateLabel,
  hideEntry,
  moved,
  problemAt,
  resetEntry,
  runList,
  setAlias,
  setDefaults,
  setList,
  setPrice,
  setPriority,
  setProvider,
  setUserTier,
  tierPath,
} from "./draft";
import { Detail, candidateStatusText, userTierLabel } from "./cards";
import { type ModelLists, ModelPicker, NumberField, OrderEditor, PriceRow, RowButtons, type Service, TryModel } from "./widgets";

// The right pane of the routing page, one component per kind of tree entry. Each
// reads the view and writes the draft through `edit`; none of them saves.

export type Sel =
  | { kind: "overview" | "settings" | "agents" | "policy" | "history" | "services" }
  | { kind: "usertier" | "alias" | "provider"; name: string }
  | { kind: "tier"; userTier: string; tier: string }
  | { kind: "new"; what: "alias" | "usertier" | "provider" };

export interface PaneProps {
  result: ModelConfigResult;
  inherited: ModelConfigView;
  /** What runs would resolve against with the draft applied. */
  view: ModelConfigView;
  draft: ModelConfigLayer;
  /** A function gets the draft as it is by then, for an edit that waited. */
  edit: (l: ModelConfigLayer | ((cur: ModelConfigLayer) => ModelConfigLayer)) => void;
  canEdit: boolean;
  target: ModelConfigTarget;
  models: ModelLists;
  providers: DraftProvider[];
  /** The signed-in person's own credentials are this tenant's. */
  ownTenant: boolean;
  resp: RoutingResponse | null;
  problems: ModelConfigIssue[];
  select: (s: Sel) => void;
}

export function sourceText(t: CostT, s: ModelConfigSource): string {
  if (s === "tenant") return t("cost.routing.edit.source.tenant");
  return s === "deployment" ? t("cost.routing.edit.source.deployment") : t("cost.routing.edit.source.yaml");
}

export function keyText(t: CostT, p: DraftProvider | undefined): string {
  switch (p?.key) {
    case "tenant":
      return t("cost.routing.edit.key.tenant");
    case "operator":
      return t("cost.routing.edit.key.operator");
    case "missing":
      return t("cost.routing.edit.key.missing");
    case "none":
      return t("cost.routing.edit.key.none");
    default:
      return "";
  }
}

/** What the last routing answer says of each provider/model. */
export function availability(resp: RoutingResponse | null): Map<string, RoutingCandidate> {
  const out = new Map<string, RoutingCandidate>();
  for (const ut of resp?.user_tiers ?? []) for (const tr of ut.tiers ?? []) for (const c of tr.cascade ?? []) out.set(`${c.provider}/${c.model}`, c);
  return out;
}

function Problem({ text }: { text?: string }) {
  return text ? (
    <p className="routing-problem" role="alert">
      {text}
    </p>
  ) : null;
}

// EntryActions: reset, hide or delete, by where the entry comes from.
function EntryActions({ p, block, name, after }: { p: PaneProps; block: "models" | "user_tiers"; name: string; after: () => void }) {
  const t = useCostT();
  if (!p.canEdit) return null;
  const inherited = name in p.inherited[block];
  const own = name in (p.draft[block] ?? {});
  const hidden = (p.draft.hide?.[block] ?? []).includes(name);
  return (
    <>
      {(hidden || (inherited && own)) && (
        <button type="button" onClick={() => p.edit(resetEntry(p.draft, block, name))}>
          {hidden ? t("cost.routing.edit.showAgain") : t("cost.routing.edit.reset")}
        </button>
      )}
      {inherited && !hidden && (
        <button type="button" title={t("cost.routing.edit.hideTitle")} onClick={() => p.edit(hideEntry(p.draft, block, name))}>
          {t("cost.routing.edit.hide")}
        </button>
      )}
      {!inherited && own && (
        <button
          type="button"
          onClick={() => {
            p.edit(resetEntry(p.draft, block, name));
            after();
          }}
        >
          {t("cost.routing.edit.delete")}
        </button>
      )}
    </>
  );
}

// --- a tier ---

export function TierPane({ p, at }: { p: PaneProps; at: TierRef }) {
  const t = useCostT();
  const userTier = p.view.user_tiers[at.userTier];
  const lists = at.userTier ? (userTier?.tiers ?? {}) : p.view.tiers;
  const inheritedList = (at.userTier ? p.inherited.user_tiers[at.userTier]?.tiers : p.inherited.tiers)?.[at.tier];
  const own = !!(at.userTier ? p.draft.user_tiers?.[at.userTier]?.tiers : p.draft.tiers)?.[at.tier];
  const hidden = !at.userTier && (p.draft.hide?.tiers ?? []).includes(at.tier);
  const list = lists[at.tier];
  // A user tier without a list of its own runs the library's.
  const shown = runList(p.view, at);
  const borrowed = !list && at.userTier !== "";
  const editable = p.canEdit && !borrowed;
  const set = (cands: Candidate[] | null) => p.edit(setList(p.draft, at, cands, at.userTier in p.inherited.user_tiers));
  const agents = (p.result.agents ?? []).filter((a) => a.tier === at.tier && !a.fixed);
  const fixed = (p.result.agents ?? []).filter((a) => a.fixed);
  return (
    <Detail
      crumbs={[
        { label: userTierLabel(t, at.userTier), onClick: () => p.select(at.userTier ? { kind: "usertier", name: at.userTier } : { kind: "overview" }) },
        { label: at.tier },
      ]}
      actions={
        p.canEdit && (
          <>
            {(own || hidden) && (
              <button type="button" onClick={() => (hidden ? p.edit(resetEntry(p.draft, "tiers", at.tier)) : set(null))}>
                {hidden ? t("cost.routing.edit.showAgain") : inheritedList || at.userTier ? t("cost.routing.edit.reset") : t("cost.routing.edit.delete")}
              </button>
            )}
            {!at.userTier && inheritedList && !hidden && (
              <button type="button" title={t("cost.routing.edit.hideTitle")} onClick={() => p.edit(hideEntry(p.draft, "tiers", at.tier))}>
                {t("cost.routing.edit.hide")}
              </button>
            )}
          </>
        )
      }
    >
      <Problem text={problemAt(p.problems, tierPath(at)) ?? shown?.problem} />
      {borrowed && (
        <p className="settings-help">
          {t("cost.routing.edit.borrowed")}{" "}
          {p.canEdit && (
            <button type="button" className="console-btn" onClick={() => set(shown?.candidates ?? [])} disabled={!shown}>
              {t("cost.routing.edit.ownList")}
            </button>
          )}
        </p>
      )}
      {shown && shown.candidates.length > 0 ? (
        <TierList p={p} list={shown} fallback={(userTier ?? p.view.user_tiers["default"])?.fallback_on_error === true} canEdit={editable} onChange={set} />
      ) : (
        <p className="settings-help">{hidden ? t("cost.routing.edit.hidden") : t("cost.routing.noCandidates")}</p>
      )}
      {editable && !hidden && (
        <ModelPicker
          models={p.models}
          providers={p.providers}
          view={p.view}
          withAlias
          submit={t("cost.routing.edit.addModel")}
          onPick={(c) => set([...(list?.candidates ?? []), c])}
        />
      )}
      {(own || hidden) && inheritedList && (
        <p className="settings-muted">{t("cost.routing.edit.inherited", { list: inheritedList.candidates.map(candidateLabel).join(" → ") })}</p>
      )}
      <p className="settings-muted">
        {shown && <>{t("cost.routing.edit.setBy", { source: sourceText(t, shown.source) })} · </>}
        {t("cost.routing.edit.usedBy", { count: agents.length })}
        {fixed.length > 0 && (
          <>
            {" · "}
            <button type="button" className="routing-use" onClick={() => p.select({ kind: "agents" })}>
              {t("cost.routing.edit.fixedAgents", { count: fixed.length })}
            </button>
          </>
        )}
      </p>
    </Detail>
  );
}

function TierList({ p, list, fallback, canEdit, onChange }: { p: PaneProps; list: ModelConfigList; fallback: boolean; canEdit: boolean; onChange: (c: Candidate[]) => void }) {
  const t = useCostT();
  const avail = availability(p.resp);
  const cands = list.candidates;
  const seen = new Map<string, number>();
  return (
    <>
      {!list.list_order && <p className="settings-help">{t("cost.routing.edit.providerOrders", { order: p.view.provider_priority.join(", ") })}</p>}
      <ol className="routing-cascade routing-cascade-detail">
        {cands.map((c, i) => {
          const pair = c.provider && c.model ? `${c.provider}/${c.model}` : "";
          const pattern = !!(c.alias && p.view.models[c.alias]?.model_pattern);
          const live = avail.get(pair);
          // By name, not by place: a moved entry keeps its focus and its open price.
          const label = candidateLabel(c);
          const nth = seen.get(label) ?? 0;
          seen.set(label, nth + 1);
          const provider = p.providers.find((x) => x.id === c.provider);
          const up = live?.available ?? provider?.reachable;
          return (
            <li key={`${label}/${nth}`} className={`routing-cand${up === false ? " unavail" : ""}`}>
              {up === undefined ? <span className="routing-dot-space" aria-hidden="true" /> : <span className={`routing-dot ${up ? "up" : "down"}`} aria-hidden="true" />}
              <div className="routing-cand-body">
                <span className="routing-model">
                  {c.alias ?? c.model}
                  {canEdit && (
                    <RowButtons
                      name={candidateLabel(c)}
                      first={i === 0}
                      last={i === cands.length - 1}
                      onMove={(by) => onChange(moved(cands, i, i + by))}
                      onRemove={cands.length > 1 ? () => onChange(cands.filter((_, j) => j !== i)) : undefined}
                    />
                  )}
                </span>
                <span className="routing-cand-meta">
                  {list.list_order && (
                    <span className="routing-rank">
                      {i === 0 ? t("cost.routing.edit.first") : fallback ? t("cost.routing.edit.thenFails") : t("cost.routing.edit.thenUnavailable")}
                    </span>
                  )}
                  {pair ? <span>{c.alias ? `${c.provider}/${c.model}` : c.provider}</span> : <span className="routing-problem">{t("cost.routing.edit.aliasGone")}</span>}
                  <span className={provider?.key === "missing" ? "routing-problem" : undefined}>{keyText(t, provider)}</span>
                  {up === false && (
                    <span className="routing-state">{live ? candidateStatusText(t, live) : t("cost.routing.status.providerUnreachable")}</span>
                  )}
                </span>
                {pair && !pattern && (
                  <PriceRow
                    pair={pair}
                    view={p.view}
                    own={pair in (p.draft.pricing?.models ?? {})}
                    canEdit={p.canEdit}
                    onChange={(price) => p.edit(setPrice(p.draft, pair, price))}
                  />
                )}
                {p.canEdit && <TryModel target={p.target} c={pattern ? { alias: c.alias } : c} />}
              </div>
            </li>
          );
        })}
      </ol>
    </>
  );
}

// --- a user tier ---

export function UserTierPane({ p, name }: { p: PaneProps; name: string }) {
  const t = useCostT();
  const ut = p.view.user_tiers[name];
  const own = p.draft.user_tiers?.[name];
  const inherited = p.inherited.user_tiers[name];
  const set = (f: UserTierFields) => p.edit(setUserTier(p.draft, name, f, !!inherited));
  return (
    <Detail
      crumbs={[{ label: t("cost.routing.title"), onClick: () => p.select({ kind: "overview" }) }, { label: name }]}
      actions={<EntryActions p={p} block="user_tiers" name={name} after={() => p.select({ kind: "overview" })} />}
    >
      <Problem text={problemAt(p.problems, `user_tiers.${name}`)} />
      {!ut ? (
        <p className="settings-help">{t("cost.routing.edit.hidden")}</p>
      ) : (
        <>
          <div className="routing-tier-grid">
            {TIERS.map((tier) => (
              <TierSummary key={tier} p={p} at={{ userTier: name, tier }} />
            ))}
          </div>
          <div className="console-section-label">{t("cost.routing.edit.onFailure")}</div>
          <label className="routing-check">
            <input type="checkbox" checked={ut.fallback_on_error} disabled={!p.canEdit} onChange={(e) => set({ fallback_on_error: e.target.checked })} />
            <span>{t("cost.routing.edit.fallbackOnError")}</span>
          </label>
          <div className="routing-price-fields">
            {(["max_fallback_attempts", "retry_attempts", "rate_limit_cooldown_ms"] as const).map((k) => (
              <NumberField key={k} integer label={t(`cost.routing.edit.${k}`)} value={own?.[k] ?? ut[k]} disabled={!p.canEdit} onChange={(v) => set({ [k]: v })} />
            ))}
          </div>
          <Problem text={(["fallback_on_error", "max_fallback_attempts", "retry_attempts", "rate_limit_cooldown_ms"] as const).map((k) => problemAt(p.problems, `user_tiers.${name}.${k}`)).find(Boolean)} />
          <div className="console-section-label">{t("cost.routing.edit.providerOrder")}</div>
          <p className="settings-help">{t("cost.routing.edit.userTierOrderHelp")}</p>
          <Problem text={problemAt(p.problems, `user_tiers.${name}.provider_priority`)} />
          <OrderEditor items={ut.provider_priority ?? []} all={p.providers.filter((x) => !x.refused).map((x) => x.id)} canEdit={p.canEdit} onChange={(v) => set({ provider_priority: v })} />
          {own?.provider_priority && p.canEdit && (
            <button type="button" className="console-btn" onClick={() => set({ provider_priority: undefined })}>
              {t("cost.routing.edit.reset")}
            </button>
          )}
        </>
      )}
    </Detail>
  );
}

function TierSummary({ p, at }: { p: PaneProps; at: TierRef }) {
  const t = useCostT();
  const own = at.userTier ? p.view.user_tiers[at.userTier]?.tiers[at.tier] : p.view.tiers[at.tier];
  const list = runList(p.view, at);
  return (
    <div className="routing-tier-card">
      <div className="routing-tier-title">
        <button type="button" className="routing-tier-open" onClick={() => p.select({ kind: "tier", ...at })} title={t("cost.routing.openCascade", { tier: at.tier })}>
          {at.tier}
        </button>
      </div>
      {!own && list && <p className="settings-muted">{t("cost.routing.edit.asDefault")}</p>}
      {list?.candidates.length ? (
        <ol className="routing-uses">
          {list.candidates.map((c, i) => (
            <li key={i}>
              <code>{candidateLabel(c)}</code>
            </li>
          ))}
        </ol>
      ) : (
        <div className="routing-tier-empty">{t("cost.routing.noCandidates")}</div>
      )}
      <Problem text={problemAt(p.problems, tierPath(at)) ?? own?.problem} />
    </div>
  );
}

// --- the library's tiers together, which every user tier without a list runs ---

export function OverviewPane({ p }: { p: PaneProps }) {
  const t = useCostT();
  const f = useFormat();
  const agents = p.result.agents ?? [];
  const changes = Object.keys(p.draft).length > 0;
  return (
    <Detail
      crumbs={[{ label: t("cost.routing.defaultRouting") }]}
      actions={
        p.canEdit &&
        changes && (
          <button type="button" title={t("cost.routing.edit.resetAllTitle")} onClick={() => p.edit({})}>
            {t("cost.routing.edit.resetAll")}
          </button>
        )
      }
    >
      {p.resp?.operator_key_restricted && <p className="routing-tenant-note">{t("cost.routing.restricted")}</p>}
      <p className="settings-help">{p.canEdit ? t("cost.routing.edit.help") : t("cost.routing.edit.readOnly")}</p>
      <div className="routing-tier-grid">
        {TIERS.map((tier) => (
          <TierSummary key={tier} p={p} at={{ userTier: "", tier }} />
        ))}
      </div>
      <MetaGrid
        rows={[
          [t("cost.routing.edit.defaultModel"), <DefaultModel key="d" view={p.view} />],
          [
            t("cost.routing.edit.agents"),
            <button key="a" type="button" className="routing-use" onClick={() => p.select({ kind: "agents" })}>
              {t("cost.routing.edit.agentCount", { count: agents.length })}
            </button>,
          ],
          [
            t("cost.routing.edit.lastChange"),
            p.result.updated_at ? t("cost.routing.edit.changedBy", { time: f.dateTime(p.result.updated_at), who: p.result.updated_by ?? "" }) : t("cost.routing.edit.neverChanged"),
          ],
        ]}
      />
    </Detail>
  );
}

// --- an alias ---

/** The lists and settings of a view that name an alias. */
export function aliasUses(v: ModelConfigView, alias: string): TierRef[] {
  const out: TierRef[] = [];
  const scan = (userTier: string, tiers: Record<string, ModelConfigList>) => {
    for (const [tier, l] of Object.entries(tiers)) if (l.candidates.some((c) => c.alias === alias)) out.push({ userTier, tier });
  };
  scan("", v.tiers);
  for (const [n, ut] of Object.entries(v.user_tiers)) scan(n, ut.tiers);
  return out;
}

function Uses({ p, uses }: { p: PaneProps; uses: TierRef[] }) {
  const t = useCostT();
  return (
    <>
      <div className="console-section-label">{t("cost.routing.usedIn", { count: uses.length })}</div>
      {uses.length > 0 && (
        <ul className="routing-uses">
          {uses.map((u) => (
            <li key={tierPath(u)}>
              <button type="button" className="routing-use" onClick={() => p.select({ kind: "tier", ...u })}>
                {userTierLabel(t, u.userTier)} › {u.tier}
              </button>
            </li>
          ))}
        </ul>
      )}
    </>
  );
}

/** The drivers that speak and transcribe, and those that make media. The server
 *  knows more, such as that only one of the latter draws, and says it on a check. */
const SERVICE_DRIVERS: Record<Service, string[]> = { audio: ["openai"], media: ["openai", "gemini"] };

function serviceOf(kind: string | undefined): Service | undefined {
  if (kind === "synthesizer" || kind === "transcriber") return "audio";
  if (kind === "image_generator" || kind === "audio_generator") return "media";
  return undefined;
}

export function AliasPane({ p, name }: { p: PaneProps; name: string }) {
  const t = useCostT();
  const a = p.view.models[name];
  const was = p.inherited.models[name];
  const chat = !a?.kind || a.kind === "chat";
  const service = serviceOf(a?.kind);
  const mine = name in (p.draft.models ?? {});
  const pair = a?.provider && a.model ? `${a.provider}/${a.model}` : "";
  return (
    <Detail
      crumbs={[{ label: t("cost.routing.edit.aliases"), onClick: () => p.select({ kind: "overview" }) }, { label: name }]}
      actions={
        chat ? (
          <EntryActions p={p} block="models" name={name} after={() => p.select({ kind: "overview" })} />
        ) : (
          // It cannot be hidden: the operator's settings name it.
          service && mine && p.canEdit && (
            <button type="button" onClick={() => p.edit(resetEntry(p.draft, "models", name))}>
              {t("cost.routing.edit.reset")}
            </button>
          )
        )
      }
    >
      <Problem text={problemAt(p.problems, `models.${name}`) ?? a?.problem} />
      {!a ? (
        <p className="settings-help">{t("cost.routing.edit.hidden")}</p>
      ) : (
        <>
          <MetaGrid
            rows={[
              [t("cost.routing.field.provider"), a.provider],
              [t("cost.routing.edit.model"), <code key="m">{a.model ?? a.model_pattern}</code>],
              [t("cost.routing.edit.kind"), chat ? null : a.kind],
              [t("cost.routing.edit.keyUsed"), keyText(t, p.providers.find((x) => x.id === a.provider))],
              [t("cost.routing.edit.setByLabel"), sourceText(t, a.source)],
              [t("cost.routing.edit.inheritedLabel"), name in (p.draft.models ?? {}) && was ? <code key="w">{`${was.provider}/${was.model ?? was.model_pattern}`}</code> : null],
            ]}
          />
          {(chat || service) && pair && (
            <PriceRow
              service={service}
              pair={pair}
              view={p.view}
              own={pair in (p.draft.pricing?.models ?? {})}
              canEdit={p.canEdit}
              onChange={(price) => p.edit(setPrice(p.draft, pair, price))}
            />
          )}
          {chat && p.canEdit && a.provider && <TryModel key={pair} target={p.target} c={a.model ? { provider: a.provider, model: a.model } : { alias: name }} />}
          {!chat && <p className="settings-help">{t(service ? `cost.routing.edit.${service}Alias` : "cost.routing.edit.notChat")}</p>}
          {(chat || service) && p.canEdit && (
            <>
              <div className="console-section-label">{t("cost.routing.edit.pointElsewhere")}</div>
              <ModelPicker
                models={p.models}
                providers={service ? p.providers.filter((x) => SERVICE_DRIVERS[service].includes(x.driver ?? "")) : p.providers}
                view={p.view}
                withAlias={false}
                submit={t("cost.routing.edit.use")}
                onPick={(c) => p.edit(setAlias(p.draft, name, c.provider!, c.model!, a.kind))}
              />
            </>
          )}
          <Uses p={p} uses={aliasUses(p.view, name)} />
        </>
      )}
    </Detail>
  );
}

// --- new entries ---

export function NewPane({ p, what }: { p: PaneProps; what: "alias" | "usertier" | "provider" }) {
  const t = useCostT();
  const [name, setName] = useState("");
  if (what === "provider") {
    return (
      <Detail crumbs={[{ label: t("cost.routing.providers"), onClick: () => p.select({ kind: "overview" }) }, { label: t("cost.routing.edit.newProvider") }]}>
        <p className="settings-help">{t("cost.routing.edit.newProviderHelp")}</p>
        <ProviderForm p={p} />
      </Detail>
    );
  }
  const n = name.trim();
  const taken = what === "alias" ? n in p.view.models : n in p.view.user_tiers;
  const title = what === "alias" ? t("cost.routing.edit.newAlias") : t("cost.routing.edit.newUserTier");
  return (
    <Detail crumbs={[{ label: t("cost.routing.title"), onClick: () => p.select({ kind: "overview" }) }, { label: title }]}>
      <p className="settings-help">{what === "alias" ? t("cost.routing.edit.newAliasHelp") : t("cost.routing.edit.newUserTierHelp")}</p>
      <label className="routing-number">
        <span>{t("cost.routing.edit.name")}</span>
        <input type="text" value={name} onChange={(e) => setName(e.target.value)} />
      </label>
      {taken && <Problem text={t("cost.routing.edit.nameTaken")} />}
      {what === "alias" ? (
        n &&
        !taken && (
          <ModelPicker
            models={p.models}
            providers={p.providers}
            view={p.view}
            withAlias={false}
            submit={t("cost.routing.edit.create")}
            onPick={(c) => {
              p.edit(setAlias(p.draft, n, c.provider!, c.model!));
              p.select({ kind: "alias", name: n });
            }}
          />
        )
      ) : (
        <button
          type="button"
          className="console-btn"
          disabled={!n || taken}
          onClick={() => {
            p.edit(setUserTier(p.draft, n, {}, false));
            p.select({ kind: "usertier", name: n });
          }}
        >
          {t("cost.routing.edit.create")}
        </button>
      )}
    </Detail>
  );
}

// --- a provider ---

const DRIVERS = ["openai", "anthropic", "gemini", "deepseek", "ollama", "vllm", "llamacpp"] as const;

/** The credential a provider's key goes in. The prefix keeps it apart from the
 *  names the operator's providers and tools look a tenant's key up by: a provider
 *  called openai-api must not end up holding OPENAI_API_KEY. */
export const keyNameOf = (id: string): string => `OWN_PROVIDER_${id.toUpperCase().replace(/[^A-Z0-9]/g, "_")}_KEY`;

/** A new credential's name for each key typed. The saved provider goes on with
 *  the key it has until the draft is saved, and nothing is written over. */
const newKeyName = (id: string): string => `${keyNameOf(id)}_${[...crypto.getRandomValues(new Uint8Array(4))].map((b) => b.toString(16).padStart(2, "0")).join("").toUpperCase()}`;

/** Adds a provider of the tenant's, or changes one (id). A key is stored at once,
 *  as a new credential of the tenant's and for this address alone; the rest, the
 *  credential's name included, waits in the draft. */
function ProviderForm({ p, id }: { p: PaneProps; id?: string }) {
  const t = useCostT();
  const was = id === undefined ? undefined : p.draft.providers?.[id];
  const [name, setName] = useState(id ?? "");
  const [driver, setDriver] = useState<ModelConfigOwnProvider["driver"]>(was?.driver ?? "openai");
  const [url, setURL] = useState(was?.base_url ?? "");
  const [key, setKey] = useState("");
  const [keyless, setKeyless] = useState(!!was && !was.credential);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const n = name.trim();
  const base = url.trim();
  const taken = id === undefined && p.providers.some((x) => x.id === n);
  const save = async () => {
    setBusy(true);
    setErr(null);
    try {
      let credential = keyless ? undefined : was?.credential || keyNameOf(n);
      if (key && !keyless) {
        credential = newKeyName(n);
        await createCredential({ scope: "tenant", name: credential, value: key, allowed_urls: [base] });
        setKey("");
      }
      p.edit((cur) => {
        const { credential: _, ...rest } = cur.providers?.[n] ?? {};
        return setProvider(cur, n, { ...rest, driver, base_url: base, ...(credential ? { credential } : {}) });
      });
      p.select({ kind: "provider", name: n });
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  };
  return (
    <form
      className="routing-provider-form"
      onSubmit={(e) => {
        e.preventDefault();
        void save();
      }}
    >
      {id === undefined && (
        <label className="routing-number routing-wide">
          <span>{t("cost.routing.edit.name")}</span>
          <input type="text" value={name} required pattern="[a-z0-9][a-z0-9._\-]*" title={t("cost.routing.edit.providerNameRule")} /* i18n-allow: example id */ placeholder="acme-gateway" onChange={(e) => setName(e.target.value)} />
        </label>
      )}
      {taken && <Problem text={t("cost.routing.edit.nameTaken")} />}
      <label className="routing-number routing-wide">
        <span>{t("cost.routing.edit.providerType")}</span>
        <select value={driver} onChange={(e) => setDriver(e.target.value as ModelConfigOwnProvider["driver"])}>
          {DRIVERS.map((d) => (
            <option key={d} value={d}>
              {d === "openai" ? t("cost.routing.edit.openaiCompatible") : d}
            </option>
          ))}
        </select>
      </label>
      <label className="routing-number routing-wide">
        <span>{t("cost.routing.edit.address")}</span>
        <input type="url" value={url} required pattern="https://.+" title={t("cost.routing.edit.addressRule")} /* i18n-allow: example address */ placeholder="https://llm.example.com/v1" onChange={(e) => setURL(e.target.value)} />
      </label>
      <label className="routing-check">
        <input type="checkbox" checked={keyless} onChange={(e) => setKeyless(e.target.checked)} />
        <span>{t("cost.routing.edit.takesNoKey")}</span>
      </label>
      {!keyless &&
        (p.ownTenant ? (
          <>
            <label className="routing-number routing-wide">
              <span>{was?.credential ? t("cost.routing.edit.newKey") : t("cost.routing.edit.keyUsed")}</span>
              <input type="password" autoComplete="off" value={key} required={!was?.credential} onChange={(e) => setKey(e.target.value)} />
            </label>
            <p className="settings-help">{t("cost.routing.edit.keyStored")}</p>
            {was?.credential && base !== was.base_url && !key && <p className="settings-help">{t("cost.routing.edit.keyForOldAddress")}</p>}
          </>
        ) : (
          n && (
            <>
              <p className="settings-help">{t("cost.routing.edit.keyElsewhere", { name: was?.credential || keyNameOf(n) })}</p>
              {was?.credential && base !== was.base_url && <p className="settings-help">{t("cost.routing.edit.keyForOldAddressElsewhere")}</p>}
            </>
          )
        ))}
      <ErrorNotice error={err} />
      <button type="submit" className="console-btn" disabled={busy || taken || !n || !base}>
        {id === undefined ? t("cost.routing.edit.create") : t("cost.routing.edit.use")}
      </button>
    </form>
  );
}

export function ProviderPane({ p, id }: { p: PaneProps; id: string }) {
  const t = useCostT();
  const [models, setModels] = useState<string[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const info = p.providers.find((x) => x.id === id);
  const own = p.draft.providers?.[id];
  // The operator's health of a provider says nothing of a tenant's of that name.
  const live = own ? undefined : p.resp?.providers?.find((x) => x.provider === id);
  if (!info) return null;
  const up = live ? live.reachable && !live.excluded : info.reachable;
  const uses: TierRef[] = [];
  const scan = (userTier: string, tiers: Record<string, ModelConfigList>) => {
    for (const [tier, l] of Object.entries(tiers)) if (l.candidates.some((c) => c.provider === id)) uses.push({ userTier, tier });
  };
  scan("", p.view.tiers);
  for (const [n, ut] of Object.entries(p.view.user_tiers)) scan(n, ut.tiers);
  const list = async () => {
    setBusy(true);
    setErr(null);
    try {
      setModels(await p.models(id));
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  };
  return (
    <Detail
      crumbs={[{ label: t("cost.routing.providers"), onClick: () => p.select({ kind: "overview" }) }, { label: id }]}
      actions={
        own &&
        p.canEdit && (
          <button
            type="button"
            onClick={() => {
              p.edit(setProvider(p.draft, id, null));
              p.select({ kind: "overview" });
            }}
          >
            {t("cost.routing.edit.delete")}
          </button>
        )
      }
    >
      <Problem text={problemAt(p.problems, `providers.${id}`) ?? info.refused} />
      <MetaGrid
        rows={[
          [
            t("cost.routing.field.state"),
            up === undefined ? null : (
              <span key="s" className={"status-pill " + (up ? "status-ok" : "status-retired")}>
                {live?.excluded ? t("cost.routing.excludedFromRouting") : up ? t("cost.routing.reachable") : t("cost.routing.unreachable")}
              </span>
            ),
          ],
          [t("cost.routing.edit.driver"), info.driver],
          [t("cost.routing.edit.address"), own ? <code key="u">{own.base_url}</code> : null],
          [t("cost.routing.edit.keyUsed"), keyText(t, info)],
          [t("cost.routing.edit.credential"), info.key_name ? <Link key="c" to="/credentials" target="_blank" rel="noopener">{info.key_name}</Link> : null],
          [t("cost.routing.field.lastError"), live?.last_error ? <code key="e">{live.last_error}</code> : null],
        ]}
      />
      {info.key_name && !own && p.target.scope !== "deployment" && <p className="settings-help">{t("cost.routing.edit.keyHelp", { name: info.key_name })}</p>}
      {p.canEdit && (
        <button type="button" className="console-btn" onClick={() => void list()} disabled={busy || !!info.refused || info.unsaved} title={info.unsaved ? t("cost.routing.edit.saveFirst") : undefined}>
          {t("cost.routing.edit.listModels")}
        </button>
      )}
      <ErrorNotice error={err} />
      {models && (
        <ul className="routing-uses routing-model-list">
          {models.map((m) => (
            <li key={m}>
              <code>{m}</code>
            </li>
          ))}
        </ul>
      )}
      {models?.length === 0 && <p className="settings-help">{t("cost.routing.edit.noModels")}</p>}
      {own && p.canEdit && (
        <>
          <div className="console-section-label">{t("cost.routing.edit.changeProvider")}</div>
          <ProviderForm key={JSON.stringify(own)} p={p} id={id} />
        </>
      )}
      <Uses p={p} uses={uses} />
    </Detail>
  );
}

// --- the default model, provider order ---

const hasDefault = (view: ModelConfigView): boolean => candidateLabel(view.defaults) !== "/";

function DefaultModel({ view }: { view: ModelConfigView }) {
  const t = useCostT();
  return hasDefault(view) ? <code>{candidateLabel(view.defaults)}</code> : <span className="settings-muted">{t("cost.routing.edit.defaultNone")}</span>;
}

export function SettingsPane({ p }: { p: PaneProps }) {
  const t = useCostT();
  return (
    <Detail crumbs={[{ label: t("cost.routing.title"), onClick: () => p.select({ kind: "overview" }) }, { label: t("cost.routing.edit.settings") }]}>
      <div className="console-section-label">{t("cost.routing.edit.defaultModel")}</div>
      <p className="settings-help">{t("cost.routing.edit.defaultHelp")}</p>
      <Problem text={problemAt(p.problems, "defaults") ?? p.view.defaults.problem} />
      <p>
        <DefaultModel view={p.view} />{" "}
        {hasDefault(p.view) && <span className="settings-muted">{t("cost.routing.edit.setBy", { source: sourceText(t, p.view.defaults.source) })}</span>}{" "}
        {p.canEdit && p.draft.defaults && (
          <button type="button" className="console-btn" onClick={() => p.edit(setDefaults(p.draft, null))}>
            {t("cost.routing.edit.reset")}
          </button>
        )}
      </p>
      {p.canEdit && (
        <ModelPicker models={p.models} providers={p.providers} view={p.view} withAlias submit={t("cost.routing.edit.use")} onPick={(c) => p.edit(setDefaults(p.draft, c))} />
      )}
      <div className="console-section-label">{t("cost.routing.edit.providerOrder")}</div>
      <p className="settings-help">{t("cost.routing.edit.orderHelp")}</p>
      <Problem text={problemAt(p.problems, "provider_priority")} />
      <OrderEditor
        items={p.view.provider_priority}
        all={p.providers.filter((x) => !x.refused).map((x) => x.id)}
        canEdit={p.canEdit}
        onChange={(v) => p.edit(setPriority(p.draft, v))}
      />
      {p.canEdit && p.draft.provider_priority && (
        <button type="button" className="console-btn" onClick={() => p.edit(setPriority(p.draft, null))}>
          {t("cost.routing.edit.reset")}
        </button>
      )}
    </Detail>
  );
}

// --- agents ---

export function AgentsPane({ p }: { p: PaneProps }) {
  const t = useCostT();
  const agents = p.result.agents ?? [];
  return (
    <Detail crumbs={[{ label: t("cost.routing.title"), onClick: () => p.select({ kind: "overview" }) }, { label: t("cost.routing.edit.agents") }]}>
      <p className="settings-help">{t("cost.routing.edit.agentsHelp")}</p>
      <table className="routing-agents">
        <thead>
          <tr>
            <th>{t("cost.routing.edit.agent")}</th>
            <th>{t("cost.routing.edit.follows")}</th>
            <th>{t("cost.routing.edit.model")}</th>
          </tr>
        </thead>
        <tbody>
          {agents.map((a) => (
            <tr key={a.name}>
              <td>{a.name}</td>
              <td>{a.fixed ? t("cost.routing.edit.ownModel") : (a.tier ?? a.alias ?? t("cost.routing.edit.defaultModel"))}</td>
              <td>{a.problem ? <span className="routing-problem">{a.problem}</span> : <code>{candidateLabel({ provider: a.provider, model: a.model })}</code>}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {p.result.agents_truncated && <p className="settings-help">{t("cost.routing.edit.agentsTruncated")}</p>}
    </Detail>
  );
}

// --- what a tenant may change: an admin's, stored at once and not part of the draft ---

const globs = (s: string) => s.split(/[\s,]+/).filter(Boolean);

export function PolicyPane({ p, dirty, onSaved }: { p: PaneProps; dirty: boolean; onSaved: () => void }) {
  const t = useCostT();
  // Only what was touched is sent beside what is stored: a field left out keeps
  // following the deployment's value.
  const [touched, setTouched] = useState<Partial<ModelConfigPolicy>>({});
  const [text, setText] = useState<{ providers?: string; models?: string }>({});
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const now: ModelConfigPolicy | undefined = p.result.policy && { ...p.result.policy, ...touched };
  if (!now) return null;
  const save = async (policy: Partial<ModelConfigPolicy> | null) => {
    setBusy(true);
    setErr(null);
    try {
      await setModelConfigPolicy(p.target, policy);
      setTouched({});
      setText({});
      onSaved();
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  };
  const list = (k: "providers" | "models", label: string) => (
    <label className="routing-number routing-wide">
      <span>{label}</span>
      <input
        type="text"
        value={text[k] ?? now[k].join(", ")}
        onChange={(e) => {
          setText({ ...text, [k]: e.target.value });
          setTouched({ ...touched, [k]: globs(e.target.value) });
        }}
      />
    </label>
  );
  return (
    <Detail
      crumbs={[{ label: t("cost.routing.title"), onClick: () => p.select({ kind: "overview" }) }, { label: t("cost.routing.edit.policy") }]}
      actions={
        <>
          {p.result.stored_policy && (
            <button type="button" disabled={busy || dirty} onClick={() => void save(null)}>
              {t("cost.routing.edit.policyReset")}
            </button>
          )}
          <button type="button" className="console-primary" disabled={busy || dirty || Object.keys(touched).length === 0} onClick={() => void save({ ...p.result.stored_policy, ...touched })}>
            {t("cost.routing.edit.policySave")}
          </button>
        </>
      }
    >
      <p className="settings-help">{p.result.stored_policy ? t("cost.routing.edit.policyOwn") : t("cost.routing.edit.policyInherited")}</p>
      {dirty && <p className="settings-help">{t("cost.routing.edit.finishFirst")}</p>}
      <ErrorNotice error={err} />
      <label className="routing-check">
        <input type="checkbox" checked={now.self_service} onChange={(e) => setTouched({ ...touched, self_service: e.target.checked })} />
        <span>{t("cost.routing.edit.policySelfService")}</span>
      </label>
      <label className="routing-check">
        <input type="checkbox" checked={now.operator_key === "allow"} onChange={(e) => setTouched({ ...touched, operator_key: e.target.checked ? "allow" : "deny" })} />
        <span>{t("cost.routing.edit.policyOperatorKey")}</span>
      </label>
      <label className="routing-check">
        <input type="checkbox" checked={now.own_providers} onChange={(e) => setTouched({ ...touched, own_providers: e.target.checked })} />
        <span>{t("cost.routing.edit.policyOwnProviders")}</span>
      </label>
      {list("providers", t("cost.routing.edit.policyProviders"))}
      {list("models", t("cost.routing.edit.policyModels"))}
      <p className="settings-help">{t("cost.routing.edit.policyGlobs")}</p>
    </Detail>
  );
}

// --- history ---

export function MoveList({ moves }: { moves: ModelConfigMove[] }) {
  const t = useCostT();
  return (
    <ul className="routing-moves">
      {moves.map((m, i) => (
        <li key={i}>
          <details>
            <summary>
              {m.to
                ? t("cost.routing.edit.move", { count: m.agents.length, from: m.from ?? "", to: m.to })
                : t("cost.routing.edit.moveRefused", { count: m.agents.length, reason: m.reason ?? "" })}
              {m.user_tier && <span className="settings-muted"> ({userTierLabel(t, m.user_tier)})</span>}
            </summary>
            {m.agents.join(", ")}
          </details>
        </li>
      ))}
    </ul>
  );
}

export function IssueList({ issues }: { issues: ModelConfigIssue[] }) {
  if (issues.length === 0) return null;
  return (
    <ul className="routing-moves routing-problem">
      {issues.map((w, i) => (
        <li key={i}>
          {w.tenant && <strong>{w.tenant}: </strong>}
          <code>{w.path}</code> {w.message}
        </li>
      ))}
    </ul>
  );
}

function actionText(t: CostT, action: string): string {
  switch (action) {
    case "update":
      return t("cost.routing.edit.action.update");
    case "delete":
      return t("cost.routing.edit.action.delete");
    case "restore":
      return t("cost.routing.edit.action.restore");
    default:
      return action;
  }
}

export function HistoryPane({ p, dirty, onRestored }: { p: Pick<PaneProps, "result" | "target" | "canEdit" | "select">; dirty: boolean; onRestored: () => void }) {
  const t = useCostT();
  const f = useFormat();
  const [revs, setRevs] = useState<ModelConfigRevision[] | null>(null);
  const [open, setOpen] = useState<{ rev: ModelConfigRevision; dry?: ModelConfigResult } | null>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const { scope, tenant } = p.target;
  const { revision } = p.result;

  useEffect(() => {
    let gone = false;
    setOpen(null);
    listModelConfigRevisions({ scope, tenant }).then(
      (r) => !gone && setRevs(r.revisions ?? []),
      (e: unknown) => !gone && setErr(e),
    );
    return () => {
      gone = true;
    };
  }, [scope, tenant, revision]);

  const act = async (call: () => Promise<void>) => {
    setBusy(true);
    setErr(null);
    try {
      await call();
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  };
  // What going back would do is shown with the revision, before the button that
  // does it.
  const look = (n: number) =>
    act(async () => {
      const full = (await listModelConfigRevisions(p.target, n)).revisions?.[0];
      if (!full) return;
      setOpen({ rev: full });
      if (p.canEdit && n !== revision) setOpen({ rev: full, dry: await restoreModelConfig(p.target, n, revision, true) });
    });
  let note: ReactNode = null;
  if (open?.dry) {
    note = (
      <>
        <MoveList moves={open.dry.moves ?? []} />
        <IssueList issues={open.dry.warnings ?? []} />
        {dirty && <p className="settings-help">{t("cost.routing.edit.restoreDirty")}</p>}
        <button
          type="button"
          className="console-btn"
          disabled={busy || dirty || !open.dry.changed}
          onClick={() =>
            void act(async () => {
              await restoreModelConfig(p.target, open.rev.revision, revision);
              onRestored();
            })
          }
        >
          {open.dry.changed ? t("cost.routing.edit.restore", { n: open.rev.revision }) : t("cost.routing.edit.restoreSame")}
        </button>
      </>
    );
  }
  return (
    <Detail crumbs={[{ label: t("cost.routing.title"), onClick: () => p.select({ kind: "overview" }) }, { label: t("cost.routing.edit.history") }]}>
      <ErrorNotice error={err} />
      {revs?.length === 0 && <p className="settings-help">{t("cost.routing.edit.neverChanged")}</p>}
      <ul className="routing-uses">
        {(revs ?? []).map((r) => (
          <li key={r.revision}>
            <button type="button" className="routing-use" disabled={busy} onClick={() => void look(r.revision)}>
              {t("cost.routing.edit.revision", { n: r.revision })}
            </button>{" "}
            {actionText(t, r.action)}{" "}
            <span className="settings-muted">
              {r.created_at && f.dateTime(r.created_at)} {r.created_by}
            </span>
          </li>
        ))}
      </ul>
      {open && (
        <>
          <div className="console-section-label">{t("cost.routing.edit.revision", { n: open.rev.revision })}</div>
          <pre className="routing-layer">{JSON.stringify(open.rev.layer ?? {}, null, 2)}</pre>
          {note}
        </>
      )}
    </Detail>
  );
}
