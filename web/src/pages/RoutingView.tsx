import { useCallback, useEffect, useMemo, useState } from "react";
import {
  RoutingCandidate,
  RoutingDecision,
  RoutingDecisionModel,
  RoutingEmbedder,
  RoutingProvider,
  RoutingResponse,
  RoutingTier,
  SearchRoutingProvider,
  getRouting,
} from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";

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

const userTierLabel = (name: string) => name || "default routing";

type Selection =
  | { kind: "usertier"; name: string }
  | { kind: "tier"; userTier: string; tier: string }
  | { kind: "provider"; name: string }
  | { kind: "section"; id: "providers" | "services" }
  | { kind: "search" }
  | { kind: "embedder" }
  | { kind: "decision" }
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
        <span className="console-tree-count">{resp ? `as of ${new Date(resp.generated_at).toLocaleTimeString()}` : "loading…"}</span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void fetchRouting()}
            disabled={loading}
            title="Resolve the routing again"
            aria-label="Resolve the routing again"
          >
            ↻
          </button>
          <CollapseButton label="routing tree" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        {resp && (
          <ul className="etree" role="tree" aria-label="Routing" onKeyDown={treeKeyDown}>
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
                  name={ut.name ? `user tier ${ut.name}` : "default routing"}
                >
                  {ut.tiers.map((t) => {
                    const now = runsNow(t);
                    const hasAvail = (t.cascade ?? []).some((c) => c.available !== undefined);
                    return leaf(
                      { kind: "tier", userTier: ut.name, tier: t.tier },
                      {
                        name: t.tier,
                        title: now ? `${t.tier} runs ${now.model} (${now.provider})` : `${t.tier}: nothing available`,
                        icon: hasAvail ? <span className={`routing-dot ${now ? "up" : "down"}`} /> : undefined,
                        count: (
                          <span className="etree-count routing-tree-model" title={now ? `${now.model} · ${now.provider}` : undefined}>
                            {now ? now.model : (t.cascade ?? []).length === 0 ? "no candidates" : "none available"}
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
                name="providers"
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
                          <span className="console-mark console-mark-warn">excluded</span>
                        </span>
                      ) : undefined,
                    },
                  );
                })}
              </TreeItem>
            )}
            {(resp.search?.length || resp.embedder || resp.decision) && (
              <TreeItem
                depth={0}
                className="onto-section"
                expandable
                expanded={!closed.has("s:services")}
                onToggle={() => toggle("s:services")}
                selected={key === "s:services"}
                onSelect={() => setSelection({ kind: "section", id: "services" })}
                tabbable={key === "s:services"}
                name="services"
              >
                {resp.search && resp.search.length > 0
                  ? leaf({ kind: "search" }, { name: "web search", count: <span className="etree-count">{resp.search.find((s) => s.selected)?.provider ?? ""}</span> })
                  : null}
                {resp.embedder
                  ? leaf(
                      { kind: "embedder" },
                      {
                        name: "embedder",
                        icon: <span className={`routing-dot ${resp.embedder.state === "ok" ? "up" : resp.embedder.state === "failing" ? "down" : "warn"}`} />,
                        count: <span className="etree-count routing-tree-model">{resp.embedder.model ?? resp.embedder.alias ?? ""}</span>,
                      },
                    )
                  : null}
                {resp.decision ? leaf({ kind: "decision" }, { name: "decision", count: <span className="etree-count">{(resp.decision.models ?? []).length}</span> }) : null}
              </TreeItem>
            )}
          </ul>
        )}
        {resp && resp.user_tiers.length === 0 && <p className="console-tree-note">no tiers configured</p>}
      </div>
    </div>
  );

  let detail: React.ReactNode = null;
  if (resp) {
    const legend = hasAvailability && <Legend services={!!(resp.embedder || resp.decision)} />;
    const note = resp.operator_key_restricted && (
      <p className="routing-tenant-note">
        Operator API keys are not available to your tenant — only providers you have your own credentials for are shown.
      </p>
    );
    if (selection?.kind === "usertier") {
      const ut = sorted.find((u) => u.name === selection.name);
      detail = ut && (
        <Detail crumbs={[{ label: "Routing", onClick: () => setSelection(null) }, { label: userTierLabel(ut.name) }]}>
          {note}
          <div className="routing-tier-grid">
            {ut.tiers.map((t) => (
              <TierCard key={t.tier} tier={t} onOpen={() => setSelection({ kind: "tier", userTier: ut.name, tier: t.tier })} />
            ))}
          </div>
          {legend}
        </Detail>
      );
    } else if (selection?.kind === "tier") {
      const ut = sorted.find((u) => u.name === selection.userTier);
      const t = ut?.tiers.find((x) => x.tier === selection.tier);
      const now = t && runsNow(t);
      detail = t && (
        <Detail
          crumbs={[
            { label: userTierLabel(selection.userTier), onClick: () => setSelection({ kind: "usertier", name: selection.userTier }) },
            { label: t.tier },
          ]}
        >
          <MetaGrid
            rows={[
              ["runs now", now ? <code key="m">{now.model}</code> : "nothing available"],
              ["provider", now ? now.provider : null],
              ["candidates", String((t.cascade ?? []).length)],
            ]}
          />
          <div className="console-section-label">cascade — tried top first</div>
          <ol className="routing-cascade routing-cascade-detail">
            {(t.cascade ?? []).map((c, i) => (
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
        <Detail crumbs={[{ label: "services", onClick: () => setSelection({ kind: "section", id: "services" }) }, { label: "web search" }]}>
          <div className="routing-tier-card">
            <div className="routing-tier-title">web search</div>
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
        <Detail crumbs={[{ label: "services", onClick: () => setSelection({ kind: "section", id: "services" }) }, { label: "embedder" }]}>
          <EmbedderCard e={resp.embedder} />
          {legend}
        </Detail>
      );
    } else if (selection?.kind === "decision" && resp.decision) {
      detail = (
        <Detail crumbs={[{ label: "services", onClick: () => setSelection({ kind: "section", id: "services" }) }, { label: "decision" }]}>
          <DecisionCard d={resp.decision} />
          {legend}
        </Detail>
      );
    } else {
      const sec = selection?.kind === "section" ? selection.id : undefined;
      detail = (
        <Detail crumbs={sec ? [{ label: "Routing", onClick: () => setSelection(null) }, { label: sec }] : [{ label: "Routing" }]}>
          {note}
          <p className="settings-help">
            {sec === "providers"
              ? "Every configured provider, and whether routing can reach it right now. Select one to see where it is used."
              : sec === "services"
                ? "The web-search cascade and the service models: the memory embedder and the decision models."
                : "The provider & model each tier resolves to right now — top choice first, then the fallback cascade. Select a user tier to see its tiers side by side, or a tier for its whole cascade."}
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
                    title={p.excluded ? "excluded from routing" : p.last_error || (up ? "reachable" : "unreachable")}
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
        <h2>Routing</h2>
        <span className="settings-muted">which provider &amp; model each tier runs now</span>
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
        leftRail={<PaneRail label="routing tree" onExpand={() => setTreeHidden(false)} />}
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
  return (
    <div className="routing-legend">
      <span>
        <span className="routing-dot up" /> available
      </span>
      <span>
        <span className="routing-dot down" /> unavailable
      </span>
      <span>
        <span className="routing-selected-key">selected</span> = what runs now (first available)
      </span>
      {services && (
        <span>
          <span className="routing-dot warn" /> service model not yet confirmed (embedder untried, or decision model not pulled)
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
  const up = p.reachable && !p.excluded;
  const uses = providerUses(resp, p.provider);
  return (
    <Detail crumbs={[{ label: "providers", onClick: onSelectSection }, { label: p.provider }]}>
      <MetaGrid
        rows={[
          [
            "state",
            <span key="s" className={"status-pill " + (up ? "status-ok" : "status-retired")}>
              {p.excluded ? "excluded from routing" : up ? "reachable" : "unreachable"}
            </span>,
          ],
          ["auth", p.auth ?? null],
          ["last error", p.last_error ? <code key="e">{p.last_error}</code> : null],
        ]}
      />
      <div className="console-section-label">used in {uses.length} cascade{uses.length === 1 ? "" : "s"}</div>
      {uses.length === 0 ? (
        <p className="settings-help">No tier&rsquo;s cascade names this provider.</p>
      ) : (
        <ul className="routing-uses">
          {uses.map((u, i) => (
            <li key={i}>
              <button type="button" className="routing-use" onClick={() => onOpenTier(u.userTier, u.tier)}>
                {userTierLabel(u.userTier)} › {u.tier}
              </button>{" "}
              <code>{u.model}</code>
              {u.selected && <span className="routing-selected-badge">selected</span>}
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
  const dot = e.state === "ok" ? "up" : e.state === "failing" ? "down" : "warn";
  return (
    <div className="routing-tier-card">
      <div className="routing-tier-title">embedder</div>
      <ol className="routing-cascade">
        <RouteRow
          unavail={e.state === "failing"}
          dot={dot}
          dotTitle={embedderStatusText(e)}
          main={e.model ?? e.alias ?? "(no model)"}
          rank="memory"
          detail={e.provider}
        />
      </ol>
      <div className="routing-service-note">
        {e.alias && (
          <>
            alias <code>{e.alias}</code> ·{" "}
          </>
        )}
        {embedderStatusText(e)}
        {e.dimension ? ` · ${e.dimension} dimensions` : ""}
      </div>
    </div>
  );
}

function embedderStatusText(e: RoutingEmbedder): string {
  if (e.state === "untried") return "untried: nothing embedded since boot";
  if (e.state === "failing") {
    const kind = e.last_failure_kind ? `, last: ${e.last_failure_kind}` : "";
    return `failing: last call failed (${e.failures} of ${e.calls} failed${kind})`;
  }
  return `ok: ${e.calls} calls since boot, ${e.failures} failed`;
}

// DecisionCard lists the decision models, the default first.
function DecisionCard({ d }: { d: RoutingDecision }) {
  const models = [...(d.models ?? [])].sort(
    (a, b) => Number(!!b.default) - Number(!!a.default),
  );
  return (
    <div className="routing-tier-card">
      <div className="routing-tier-title">decision</div>
      {models.length === 0 ? (
        <div className="routing-tier-empty">no decision models you can key</div>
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
  // No dot when the provider was never probed: there is nothing to report.
  const hasState = m.reachable !== undefined;
  const dot = m.available ? "up" : m.reachable && m.listed === false ? "warn" : "down";
  return (
    <RouteRow
      unavail={hasState && !m.available}
      dot={hasState ? dot : undefined}
      dotTitle={decisionStatusText(m)}
      main={m.name}
      rank={m.default ? "default" : "allowed"}
      detail={`${m.provider}/${m.model}`}
    />
  );
}

function decisionStatusText(m: RoutingDecisionModel): string {
  if (m.available) return "available";
  if (m.reachable === false) return "provider unreachable";
  if (m.listed === false) return "provider reachable, model not in its model list (not pulled?)";
  return "unavailable";
}

function SearchRow({ sp }: { sp: SearchRoutingProvider }) {
  const hasAvail = sp.available !== undefined;
  return (
    <RouteRow
      selected={sp.selected === true}
      unavail={hasAvail && !sp.available}
      dot={hasAvail ? (sp.available ? "up" : "down") : undefined}
      dotTitle={searchStatusText(sp)}
      main={sp.provider}
      rank={sp.primary ? "top" : "fallback"}
      detail={sp.keyable === false ? "no key for your scope" : undefined}
    />
  );
}

// searchStatusText: a human hover string for a search provider's dot.
function searchStatusText(sp: SearchRoutingProvider): string {
  if (sp.keyable === false) return "no usable key for your scope";
  if (sp.available) return "available";
  if (sp.last_error) return `in cooldown: ${sp.last_error}`;
  if (sp.reachable === false) return "in failure cooldown";
  return "unavailable";
}

function TierCard({ tier, onOpen }: { tier: RoutingTier; onOpen?: () => void }) {
  // Defensive: the backend now serializes an empty cascade as [], but guard null
  // too so a single tier can never blank the whole routing view.
  const cascade = tier.cascade ?? [];
  return (
    <div className="routing-tier-card">
      <div className="routing-tier-title">
        {onOpen ? (
          <button type="button" className="routing-tier-open" onClick={onOpen} title={`Open the ${tier.tier} cascade`}>
            {tier.tier}
          </button>
        ) : (
          tier.tier
        )}
      </div>
      {cascade.length === 0 ? (
        <div className="routing-tier-empty">no candidates</div>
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
  // Availability dots render purely by field presence — the backend populates
  // these for a tenant too now (admin only differs by seeing last_error).
  const hasAvail = c.available !== undefined;
  return (
    <RouteRow
      selected={c.selected === true}
      unavail={hasAvail && !c.available}
      dot={hasAvail ? (c.available ? "up" : "down") : undefined}
      dotTitle={candidateStatusText(c)}
      main={c.model}
      rank={c.primary ? "top" : "fallback"}
      detail={c.provider}
      state={withState && hasAvail ? candidateStatusText(c) : undefined}
    />
  );
}

// candidateStatusText: a human hover string for the availability dot.
export function candidateStatusText(c: RoutingCandidate): string {
  if (c.available) return "available";
  if (c.reachable === false) return "provider unreachable";
  if (c.stalled) return "model stalled";
  if (c.rate_limited) return "rate-limited";
  return "unavailable";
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
          {props.selected && <span className="routing-selected-badge">selected</span>}
        </span>
      </div>
    </li>
  );
}
