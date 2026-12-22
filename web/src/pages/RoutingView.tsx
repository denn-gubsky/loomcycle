import { useCallback, useEffect, useMemo, useState } from "react";
import {
  RoutingCandidate,
  RoutingDecision,
  RoutingDecisionModel,
  RoutingEmbedder,
  RoutingMedia,
  RoutingMediaProfile,
  RoutingProvider,
  RoutingResponse,
  RoutingTier,
  SearchRoutingProvider,
  getRouting,
} from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { useFormat } from "@loomcycle/i18n";
import { useCostT, type CostT } from "../i18n/cost";

// RoutingView — GET /v1/_routing.
//
// Answers "which provider + model will a consumer actually hit right now?"
// for every user_tier × tier. This is the resolution the loop performs at
// run time (per-agent overrides aside), surfaced so an operator can verify
// their provider_priority / tier config before a consumer discovers it the
// hard way.
//
// Every principal gets live availability per candidate (which one is SELECTED
// — the first reachable = what runs now) plus an active-providers header. The
// UI renders those purely by FIELD PRESENCE, not a client-side role check: a
// tenant's payload has last_error redacted and, under the operator-key gate, is
// filtered to the providers it can key — the same fields, fewer rows.
//
// Laid out as the two-pane console of the other pages: on the left a section per
// user tier whose rows are its tiers (each showing the model that runs now), and
// sections for the providers, search and the service models; on the right the
// selected user tier's cascades side by side, one tier's cascade, a provider's
// state and where it is used, or a service card.

// tierOrder gives low/middle/high a stable visual rank; anything else sorts
// after, preserving server order.
export function tierRank(tier: string): number {
  const i = ["low", "middle", "high"].indexOf(tier);
  return i === -1 ? 99 : i;
}

// runsNow is the candidate a tier resolves to now: the selected one, else (with no
// availability reported) the configured top.
export function runsNow(t: RoutingTier): RoutingCandidate | undefined {
  const c = t.cascade ?? [];
  return c.find((x) => x.selected) ?? (c.some((x) => x.available !== undefined) ? undefined : c.find((x) => x.primary) ?? c[0]);
}

// providerUses lists where a provider appears: "<user tier> · <tier>" per cascade.
export function providerUses(resp: RoutingResponse, provider: string): { userTier: string; tier: string; model: string; selected: boolean }[] {
  const out: { userTier: string; tier: string; model: string; selected: boolean }[] = [];
  for (const ut of resp.user_tiers) {
    for (const t of ut.tiers ?? []) {
      for (const c of t.cascade ?? []) {
        if (c.provider === provider) out.push({ userTier: ut.name, tier: t.tier, model: c.model, selected: c.selected === true });
      }
    }
  }
  return out;
}

const userTierLabel = (t: CostT, name: string) => name || t("cost.routing.defaultRouting");

type Selection =
  | { kind: "usertier"; name: string }
  | { kind: "tier"; userTier: string; tier: string }
  | { kind: "provider"; name: string }
  | { kind: "section"; id: "providers" | "services" }
  | { kind: "search" }
  | { kind: "embedder" }
  | { kind: "decision" }
  | { kind: "media" }
  | null;

const selKey = (s: Selection): string =>
  !s
    ? ""
    : s.kind === "usertier"
      ? `ut:${s.name}`
      : s.kind === "tier"
        ? `t:${s.userTier}:${s.tier}`
        : s.kind === "provider"
          ? `p:${s.name}`
          : s.kind === "section"
            ? `s:${s.id}`
            : s.kind;

export default function RoutingView() {
  const [resp, setResp] = useState<RoutingResponse | null>(null);
  const [err, setErr] = useState<string>("");
  const [loading, setLoading] = useState(false);
  const [selection, setSelection] = useState<Selection>(null);
  const [closed, setClosed] = useState<ReadonlySet<string>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.routing.collapsed.tree");
  const t = useCostT();
  const f = useFormat();

  const fetchRouting = useCallback(async () => {
    setLoading(true);
    setErr("");
    try {
      setResp(await getRouting());
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void fetchRouting();
  }, [fetchRouting]);

  // Open on the first user tier.
  useEffect(() => {
    if (selection || !resp || resp.user_tiers.length === 0) return;
    setSelection({ kind: "usertier", name: resp.user_tiers[0]!.name });
  }, [resp, selection]);

  const sorted = useMemo(
    () =>
      (resp?.user_tiers ?? []).map((ut) => ({
        ...ut,
        tiers: [...(ut.tiers ?? [])].sort((a, b) => tierRank(a.tier) - tierRank(b.tier)),
      })),
    [resp],
  );

  // Availability is present for every principal now (the backend populates it
  // for admin + tenant alike). Render the dots + legend purely by field
  // presence — a redacted/filtered tenant payload still shows what it has.
  const hasAvailability =
    (!!resp?.providers && resp.providers.length > 0) ||
    sorted.some((ut) => ut.tiers.some((t) => (t.cascade ?? []).some((c) => c.available !== undefined)));

  const key = selKey(selection);
  const toggle = (k: string) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(k)) n.delete(k);
      else n.add(k);
      return n;
    });

  const leaf = (s: Selection, props: { name: string; title?: string; icon?: React.ReactNode; marks?: React.ReactNode; count?: React.ReactNode }) => (
    <TreeItem
      key={selKey(s)}
      depth={1}
      expandable={false}
      expanded={false}
      onToggle={() => {}}
      selected={key === selKey(s)}
      onSelect={() => setSelection(s)}
      tabbable={key === selKey(s)}
      {...props}
    />
  );

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {resp ? t("cost.routing.asOf", { time: f.time(resp.generated_at, true) }) : t("cost.routing.loading")}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void fetchRouting()}
            disabled={loading}
            title={t("cost.routing.reload")}
            aria-label={t("cost.routing.reload")}
          >
            ↻
          </button>
          <CollapseButton label={t("cost.routing.tree")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        {resp && (
          <ul className="etree" role="tree" aria-label={t("cost.routing.treeAria")} onKeyDown={treeKeyDown}>
            {sorted.map((ut) => {
              const k = `ut:${ut.name}`;
              return (
                <TreeItem
                  key={k}
                  depth={0}
                  className="onto-section"
                  expandable={ut.tiers.length > 0}
                  expanded={!closed.has(k)}
                  onToggle={() => toggle(k)}
                  selected={key === k}
                  onSelect={() => setSelection({ kind: "usertier", name: ut.name })}
                  tabbable={key === k}
                  name={ut.name ? t("cost.routing.userTier", { name: ut.name }) : t("cost.routing.defaultRouting")}
                >
                  {ut.tiers.map((tr) => {
                    const now = runsNow(tr);
                    const hasAvail = (tr.cascade ?? []).some((c) => c.available !== undefined);
                    return leaf(
                      { kind: "tier", userTier: ut.name, tier: tr.tier },
                      {
                        name: tr.tier,
                        title: now
                          ? t("cost.routing.tierRuns", { tier: tr.tier, model: now.model, provider: now.provider })
                          : t("cost.routing.tierNothing", { tier: tr.tier }),
                        icon: hasAvail ? <span className={`routing-dot ${now ? "up" : "down"}`} /> : undefined,
                        count: (
                          <span className="etree-count routing-tree-model" title={now ? `${now.model} · ${now.provider}` : undefined}>
                            {now
                              ? now.model
                              : (tr.cascade ?? []).length === 0
                                ? t("cost.routing.noCandidates")
                                : t("cost.routing.noneAvailable")}
                          </span>
                        ),
                      },
                    );
                  })}
                </TreeItem>
              );
            })}
            {resp.providers && resp.providers.length > 0 && (
              <TreeItem
                depth={0}
                className="onto-section"
                expandable
                expanded={!closed.has("s:providers")}
                onToggle={() => toggle("s:providers")}
                selected={key === "s:providers"}
                onSelect={() => setSelection({ kind: "section", id: "providers" })}
                tabbable={key === "s:providers"}
                name={t("cost.routing.providers")}
                count={<span className="etree-count">{resp.providers.length}</span>}
              >
                {resp.providers.map((p) => {
                  const up = p.reachable && !p.excluded;
                  return leaf(
                    { kind: "provider", name: p.provider },
                    {
                      name: p.provider,
                      icon: <span className={`routing-dot ${up ? "up" : "down"}`} />,
                      marks: p.excluded ? (
                        <span className="etree-marks">
                          <span className="console-mark console-mark-warn">{t("cost.routing.excluded")}</span>
                        </span>
                      ) : undefined,
                    },
                  );
                })}
              </TreeItem>
            )}
            {(resp.search?.length || resp.embedder || resp.decision || resp.media) && (
              <TreeItem
                depth={0}
                className="onto-section"
                expandable
                expanded={!closed.has("s:services")}
                onToggle={() => toggle("s:services")}
                selected={key === "s:services"}
                onSelect={() => setSelection({ kind: "section", id: "services" })}
                tabbable={key === "s:services"}
                name={t("cost.routing.services")}
              >
                {resp.search && resp.search.length > 0
                  ? leaf({ kind: "search" }, { name: t("cost.routing.webSearch"), count: <span className="etree-count">{resp.search.find((s) => s.selected)?.provider ?? ""}</span> })
                  : null}
                {resp.embedder
                  ? leaf(
                      { kind: "embedder" },
                      {
                        name: t("cost.routing.embedder"),
                        icon: <span className={`routing-dot ${resp.embedder.state === "ok" ? "up" : resp.embedder.state === "failing" ? "down" : "warn"}`} />,
                        count: <span className="etree-count routing-tree-model">{resp.embedder.model ?? resp.embedder.alias ?? ""}</span>,
                      },
                    )
                  : null}
                {resp.decision ? leaf({ kind: "decision" }, { name: t("cost.routing.decision"), count: <span className="etree-count">{(resp.decision.models ?? []).length}</span> }) : null}
                {resp.media ? leaf({ kind: "media" }, { name: t("cost.routing.media"), count: <span className="etree-count">{resp.media.profiles.length}</span> }) : null}
              </TreeItem>
            )}
          </ul>
        )}
        {resp && resp.user_tiers.length === 0 && <p className="console-tree-note">{t("cost.routing.noTiers")}</p>}
      </div>
    </div>
  );

  let detail: React.ReactNode = null;
  if (resp) {
    const legend = hasAvailability && <Legend services={!!(resp.embedder || resp.decision || resp.media)} />;
    const note = resp.operator_key_restricted && (
      <p className="routing-tenant-note">{t("cost.routing.restricted")}</p>
    );
    if (selection?.kind === "usertier") {
      const ut = sorted.find((u) => u.name === selection.name);
      detail = ut && (
        <Detail crumbs={[{ label: t("cost.routing.title"), onClick: () => setSelection(null) }, { label: userTierLabel(t, ut.name) }]}>
          {note}
          <div className="routing-tier-grid">
            {ut.tiers.map((tr) => (
              <TierCard key={tr.tier} tier={tr} onOpen={() => setSelection({ kind: "tier", userTier: ut.name, tier: tr.tier })} />
            ))}
          </div>
          {legend}
        </Detail>
      );
    } else if (selection?.kind === "tier") {
      const ut = sorted.find((u) => u.name === selection.userTier);
      const tr = ut?.tiers.find((x) => x.tier === selection.tier);
      const now = tr && runsNow(tr);
      detail = tr && (
        <Detail
          crumbs={[
            { label: userTierLabel(t, selection.userTier), onClick: () => setSelection({ kind: "usertier", name: selection.userTier }) },
            { label: tr.tier },
          ]}
        >
          <MetaGrid
            rows={[
              [t("cost.routing.field.runsNow"), now ? <code key="m">{now.model}</code> : t("cost.routing.nothingAvailable")],
              [t("cost.routing.field.provider"), now ? now.provider : null],
              [t("cost.routing.field.candidates"), f.number((tr.cascade ?? []).length)],
            ]}
          />
          <div className="console-section-label">{t("cost.routing.cascade")}</div>
          <ol className="routing-cascade routing-cascade-detail">
            {(tr.cascade ?? []).map((c, i) => (
              <CandidateRow key={`${c.provider}/${c.model}/${i}`} c={c} withState />
            ))}
          </ol>
          {legend}
        </Detail>
      );
    } else if (selection?.kind === "provider") {
      const p = (resp.providers ?? []).find((x) => x.provider === selection.name);
      detail = p && <ProviderDetail p={p} resp={resp} onSelectSection={() => setSelection({ kind: "section", id: "providers" })} onOpenTier={(userTier, tier) => setSelection({ kind: "tier", userTier, tier })} />;
    } else if (selection?.kind === "search" && resp.search) {
      detail = (
        <Detail
          crumbs={[
            { label: t("cost.routing.services"), onClick: () => setSelection({ kind: "section", id: "services" }) },
            { label: t("cost.routing.webSearch") },
          ]}
        >
          <div className="routing-tier-card">
            <div className="routing-tier-title">{t("cost.routing.webSearch")}</div>
            <ol className="routing-cascade">
              {resp.search.map((sp, i) => (
                <SearchRow key={`${sp.provider}/${i}`} sp={sp} />
              ))}
            </ol>
          </div>
          {legend}
        </Detail>
      );
    } else if (selection?.kind === "embedder" && resp.embedder) {
      detail = (
        <Detail
          crumbs={[
            { label: t("cost.routing.services"), onClick: () => setSelection({ kind: "section", id: "services" }) },
            { label: t("cost.routing.embedder") },
          ]}
        >
          <EmbedderCard e={resp.embedder} />
          {legend}
        </Detail>
      );
    } else if (selection?.kind === "decision" && resp.decision) {
      detail = (
        <Detail
          crumbs={[
            { label: t("cost.routing.services"), onClick: () => setSelection({ kind: "section", id: "services" }) },
            { label: t("cost.routing.decision") },
          ]}
        >
          <DecisionCard d={resp.decision} />
          {legend}
        </Detail>
      );
    } else if (selection?.kind === "media" && resp.media) {
      detail = (
        <Detail
          crumbs={[
            { label: t("cost.routing.services"), onClick: () => setSelection({ kind: "section", id: "services" }) },
            { label: t("cost.routing.media") },
          ]}
        >
          <MediaCard m={resp.media} />
          {legend}
        </Detail>
      );
    } else {
      const sec = selection?.kind === "section" ? selection.id : undefined;
      detail = (
        <Detail
          crumbs={
            sec
              ? [{ label: t("cost.routing.title"), onClick: () => setSelection(null) }, { label: t(`cost.routing.${sec}`) }]
              : [{ label: t("cost.routing.title") }]
          }
        >
          {note}
          <p className="settings-help">
            {sec === "providers"
              ? t("cost.routing.help.providers")
              : sec === "services"
                ? t("cost.routing.help.services")
                : t("cost.routing.help.overview")}
          </p>
          {sec === "providers" && resp.providers && (
            <div className="routing-providers">
              {resp.providers.map((p) => {
                const up = p.reachable && !p.excluded;
                return (
                  <button
                    type="button"
                    key={p.provider}
                    className={`routing-provider-chip ${up ? "up" : "down"}`}
                    onClick={() => setSelection({ kind: "provider", name: p.provider })}
                    title={
                      p.excluded
                        ? t("cost.routing.excludedFromRouting")
                        : p.last_error || (up ? t("cost.routing.reachable") : t("cost.routing.unreachable"))
                    }
                  >
                    <span className={`routing-dot ${up ? "up" : "down"}`} aria-hidden="true" />
                    {p.provider}
                    {p.auth && <span className="routing-provider-auth"> · {p.auth}</span>}
                  </button>
                );
              })}
            </div>
          )}
          {legend}
        </Detail>
      );
    }
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("cost.routing.title")}</h2>
        <span className="settings-muted">{t("cost.routing.subtitle")}</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={460}
        storageKey="loomcycle.split.routing"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("cost.routing.tree")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function Detail({ crumbs, children }: { crumbs: { label: string; onClick?: () => void }[]; children?: React.ReactNode }) {
  return (
    <div className="console-detail">
      <DetailHeader crumbs={crumbs} />
      <div className="console-detail-body">{children}</div>
    </div>
  );
}

function Legend({ services }: { services: boolean }) {
  const t = useCostT();
  return (
    <div className="routing-legend">
      <span>
        <span className="routing-dot up" /> {t("cost.routing.legend.available")}
      </span>
      <span>
        <span className="routing-dot down" /> {t("cost.routing.legend.unavailable")}
      </span>
      <span>
        <span className="routing-selected-key">{t("cost.routing.selected")}</span> {t("cost.routing.legend.selected")}
      </span>
      {services && (
        <span>
          <span className="routing-dot warn" /> {t("cost.routing.legend.service")}
        </span>
      )}
    </div>
  );
}

// ProviderDetail is one provider: whether routing reaches it, how it
// authenticates, its last error, and every cascade it appears in.
function ProviderDetail({
  p,
  resp,
  onSelectSection,
  onOpenTier,
}: {
  p: RoutingProvider;
  resp: RoutingResponse;
  onSelectSection: () => void;
  onOpenTier: (userTier: string, tier: string) => void;
}) {
  const t = useCostT();
  const up = p.reachable && !p.excluded;
  const uses = providerUses(resp, p.provider);
  return (
    <Detail crumbs={[{ label: t("cost.routing.providers"), onClick: onSelectSection }, { label: p.provider }]}>
      <MetaGrid
        rows={[
          [
            t("cost.routing.field.state"),
            <span key="s" className={"status-pill " + (up ? "status-ok" : "status-retired")}>
              {p.excluded ? t("cost.routing.excludedFromRouting") : up ? t("cost.routing.reachable") : t("cost.routing.unreachable")}
            </span>,
          ],
          [t("cost.routing.field.auth"), p.auth ?? null],
          [t("cost.routing.field.lastError"), p.last_error ? <code key="e">{p.last_error}</code> : null],
        ]}
      />
      <div className="console-section-label">{t("cost.routing.usedIn", { count: uses.length })}</div>
      {uses.length === 0 ? (
        <p className="settings-help">{t("cost.routing.notUsed")}</p>
      ) : (
        <ul className="routing-uses">
          {uses.map((u, i) => (
            <li key={i}>
              <button type="button" className="routing-use" onClick={() => onOpenTier(u.userTier, u.tier)}>
                {userTierLabel(t, u.userTier)} › {u.tier}
              </button>{" "}
              <code>{u.model}</code>
              {u.selected && <span className="routing-selected-badge">{t("cost.routing.selected")}</span>}
            </li>
          ))}
        </ul>
      )}
    </Detail>
  );
}

// EmbedderCard shows the memory embedder. Its dot is the embedder's observed
// health, not a probe: amber "untried" means nothing has been embedded since
// boot, so whether it works is unknown.
function EmbedderCard({ e }: { e: RoutingEmbedder }) {
  const t = useCostT();
  const dot = e.state === "ok" ? "up" : e.state === "failing" ? "down" : "warn";
  return (
    <div className="routing-tier-card">
      <div className="routing-tier-title">{t("cost.routing.embedder")}</div>
      <ol className="routing-cascade">
        <RouteRow
          unavail={e.state === "failing"}
          dot={dot}
          dotTitle={embedderStatusText(t, e)}
          main={e.model ?? e.alias ?? t("cost.routing.noModel")}
          rank={t("cost.routing.rank.memory")}
          detail={e.provider}
        />
      </ol>
      <div className="routing-service-note">
        {e.alias && (
          <>
            {t("cost.routing.alias")} <code>{e.alias}</code> ·{" "}
          </>
        )}
        {embedderStatusText(t, e)}
        {e.dimension ? t("cost.routing.dimensions", { count: e.dimension }) : ""}
      </div>
    </div>
  );
}

function embedderStatusText(t: CostT, e: RoutingEmbedder): string {
  if (e.state === "untried") return t("cost.routing.embedder.untried");
  if (e.state === "failing") {
    return e.last_failure_kind
      ? t("cost.routing.embedder.failingKind", { failures: e.failures, calls: e.calls, kind: e.last_failure_kind })
      : t("cost.routing.embedder.failing", { failures: e.failures, calls: e.calls });
  }
  return t("cost.routing.embedder.ok", { calls: e.calls, failures: e.failures });
}

// DecisionCard lists the decision models, the default first.
function DecisionCard({ d }: { d: RoutingDecision }) {
  const t = useCostT();
  const models = [...(d.models ?? [])].sort(
    (a, b) => Number(!!b.default) - Number(!!a.default),
  );
  return (
    <div className="routing-tier-card">
      <div className="routing-tier-title">{t("cost.routing.decision")}</div>
      {models.length === 0 ? (
        <div className="routing-tier-empty">{t("cost.routing.noDecisionModels")}</div>
      ) : (
        <ol className="routing-cascade">
          {models.map((m) => (
            <DecisionRow key={m.name} m={m} />
          ))}
        </ol>
      )}
    </div>
  );
}

function DecisionRow({ m }: { m: RoutingDecisionModel }) {
  const t = useCostT();
  // No dot when the provider was never probed: there is nothing to report.
  const hasState = m.reachable !== undefined;
  const dot = m.available ? "up" : m.reachable && m.listed === false ? "warn" : "down";
  return (
    <RouteRow
      unavail={hasState && !m.available}
      dot={hasState ? dot : undefined}
      dotTitle={decisionStatusText(t, m)}
      main={m.name}
      rank={m.default ? t("cost.routing.rank.default") : t("cost.routing.rank.allowed")}
      detail={`${m.provider}/${m.model}`}
    />
  );
}

function decisionStatusText(t: CostT, m: RoutingDecisionModel): string {
  if (m.available) return t("cost.routing.status.available");
  if (m.reachable === false) return t("cost.routing.status.providerUnreachable");
  if (m.listed === false) return t("cost.routing.status.notListed");
  return t("cost.routing.status.unavailable");
}

// MediaCard lists the generation profiles, each with what it makes.
function MediaCard({ m }: { m: RoutingMedia }) {
  const t = useCostT();
  return (
    <div className="routing-tier-card">
      <div className="routing-tier-title">{t("cost.routing.media")}</div>
      {m.profiles.length === 0 ? (
        <div className="routing-tier-empty">{t("cost.routing.noMediaProfiles")}</div>
      ) : (
        <ol className="routing-cascade">
          {m.profiles.map((p) => (
            <RouteRow
              key={p.name}
              unavail={p.reachable === false}
              dot={mediaDot(p)}
              dotTitle={mediaStatusText(t, p)}
              main={p.name}
              rank={mediaMakesText(t, p.makes)}
              detail={`${p.provider}/${p.model}`}
              state={p.default ? t("cost.routing.rank.default") : undefined}
            />
          ))}
        </ol>
      )}
    </div>
  );
}

// mediaDot: none when the provider was never probed. Amber for a model its
// provider does not list, because the call is made all the same.
export function mediaDot(p: RoutingMediaProfile): "up" | "warn" | "down" | undefined {
  if (p.reachable === undefined) return undefined;
  if (!p.reachable) return "down";
  return p.listed === false ? "warn" : "up";
}

function mediaStatusText(t: CostT, p: RoutingMediaProfile): string {
  if (p.reachable === false) return t("cost.routing.status.providerUnreachable");
  if (p.listed === false) return t("cost.routing.status.mediaNotListed");
  return t("cost.routing.status.available");
}

function mediaMakesText(t: CostT, makes: string): string {
  switch (makes) {
    case "picture":
      return t("cost.routing.makes.picture");
    case "vector":
      return t("cost.routing.makes.vector");
    case "sound":
      return t("cost.routing.makes.sound");
    case "music":
      return t("cost.routing.makes.music");
    default:
      return makes;
  }
}

function SearchRow({ sp }: { sp: SearchRoutingProvider }) {
  const t = useCostT();
  const hasAvail = sp.available !== undefined;
  return (
    <RouteRow
      selected={sp.selected === true}
      unavail={hasAvail && !sp.available}
      dot={hasAvail ? (sp.available ? "up" : "down") : undefined}
      dotTitle={searchStatusText(t, sp)}
      main={sp.provider}
      rank={sp.primary ? t("cost.routing.rank.top") : t("cost.routing.rank.fallback")}
      detail={sp.keyable === false ? t("cost.routing.status.noKey") : undefined}
    />
  );
}

// searchStatusText: a human hover string for a search provider's dot.
function searchStatusText(t: CostT, sp: SearchRoutingProvider): string {
  if (sp.keyable === false) return t("cost.routing.status.noUsableKey");
  if (sp.available) return t("cost.routing.status.available");
  if (sp.last_error) return t("cost.routing.status.cooldown", { error: sp.last_error });
  if (sp.reachable === false) return t("cost.routing.status.failureCooldown");
  return t("cost.routing.status.unavailable");
}

function TierCard({ tier, onOpen }: { tier: RoutingTier; onOpen?: () => void }) {
  const t = useCostT();
  // Defensive: the backend now serializes an empty cascade as [], but guard null
  // too so a single tier can never blank the whole routing view.
  const cascade = tier.cascade ?? [];
  return (
    <div className="routing-tier-card">
      <div className="routing-tier-title">
        {onOpen ? (
          <button type="button" className="routing-tier-open" onClick={onOpen} title={t("cost.routing.openCascade", { tier: tier.tier })}>
            {tier.tier}
          </button>
        ) : (
          tier.tier
        )}
      </div>
      {cascade.length === 0 ? (
        <div className="routing-tier-empty">{t("cost.routing.noCandidates")}</div>
      ) : (
        <ol className="routing-cascade">
          {cascade.map((c, i) => (
            <CandidateRow key={`${c.provider}/${c.model}/${i}`} c={c} />
          ))}
        </ol>
      )}
    </div>
  );
}

function CandidateRow({ c, withState }: { c: RoutingCandidate; withState?: boolean }) {
  const t = useCostT();
  // Availability dots render purely by field presence — the backend populates
  // these for a tenant too now (admin only differs by seeing last_error).
  const hasAvail = c.available !== undefined;
  return (
    <RouteRow
      selected={c.selected === true}
      unavail={hasAvail && !c.available}
      dot={hasAvail ? (c.available ? "up" : "down") : undefined}
      dotTitle={candidateStatusText(t, c)}
      main={c.model}
      rank={c.primary ? t("cost.routing.rank.top") : t("cost.routing.rank.fallback")}
      detail={c.provider}
      state={withState && hasAvail ? candidateStatusText(t, c) : undefined}
    />
  );
}

// candidateStatusText: a human hover string for the availability dot.
export function candidateStatusText(t: CostT, c: RoutingCandidate): string {
  if (c.available) return t("cost.routing.status.available");
  if (c.reachable === false) return t("cost.routing.status.providerUnreachable");
  if (c.stalled) return t("cost.routing.status.stalled");
  if (c.rate_limited) return t("cost.routing.status.rateLimited");
  return t("cost.routing.status.unavailable");
}

// RouteRow is one entry of a cascade. The model is what an operator reads the
// page for, so it takes the first line whole and wraps rather than being cut
// off; where it sits in the cascade and which provider serves it go on a
// smaller line beneath, with the "selected" badge.
function RouteRow(props: {
  main: string;
  rank: string;
  detail?: string;
  dot?: "up" | "down" | "warn";
  dotTitle?: string;
  selected?: boolean;
  unavail?: boolean;
  // A state word shown on the meta line (the tier detail's cascade).
  state?: string;
}) {
  const rowClass = ["routing-cand", props.selected ? "selected" : "", props.unavail ? "unavail" : ""]
    .filter(Boolean)
    .join(" ");
  return (
    <li className={rowClass}>
      {props.dot ? (
        <span className={`routing-dot ${props.dot}`} title={props.dotTitle} aria-hidden="true" />
      ) : (
        <span className="routing-dot-space" aria-hidden="true" />
      )}
      <div className="routing-cand-body">
        <span className="routing-model">{props.main}</span>
        <span className="routing-cand-meta">
          <span className="routing-rank">{props.rank}</span>
          {props.detail && <span className="routing-provider">{props.detail}</span>}
          {props.state && <span className="routing-state">{props.state}</span>}
          {props.selected && <RouteSelectedBadge />}
        </span>
      </div>
    </li>
  );
}

function RouteSelectedBadge() {
  const t = useCostT();
  return <span className="routing-selected-badge">{t("cost.routing.selected")}</span>;
}
