import type {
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
} from "../../api";
import { DetailHeader, MetaGrid } from "../../components/console/parts";
import { useCostT, type CostT } from "../../i18n/cost";

// The routing page's rows and cards: what GET /v1/_routing reports, drawn the
// same whether the page can be edited or not.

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

export const userTierLabel = (t: CostT, name: string) => name || t("cost.routing.defaultRouting");

export function Detail({
  crumbs,
  actions,
  children,
}: {
  crumbs: { label: string; onClick?: () => void }[];
  actions?: React.ReactNode;
  children?: React.ReactNode;
}) {
  return (
    <div className="console-detail">
      <DetailHeader crumbs={crumbs} actions={actions} />
      <div className="console-detail-body">{children}</div>
    </div>
  );
}

export function Legend({ services }: { services: boolean }) {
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
export function ProviderDetail({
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
export function EmbedderCard({ e }: { e: RoutingEmbedder }) {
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
export function DecisionCard({ d }: { d: RoutingDecision }) {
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
export function MediaCard({ m }: { m: RoutingMedia }) {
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
              unavail={p.reachable === false || !!p.problem}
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
  if (p.problem) return "down";
  if (p.reachable === undefined) return undefined;
  if (!p.reachable) return "down";
  return p.listed === false ? "warn" : "up";
}

function mediaStatusText(t: CostT, p: RoutingMediaProfile): string {
  if (p.problem) return p.problem;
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

export function SearchRow({ sp }: { sp: SearchRoutingProvider }) {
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

export function TierCard({ tier, onOpen }: { tier: RoutingTier; onOpen?: () => void }) {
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

export function CandidateRow({ c, withState }: { c: RoutingCandidate; withState?: boolean }) {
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
