import { useCallback, useEffect, useMemo, useState } from "react";
import { type ModelConfigResult, type RoutingResponse, getOwnModelConfig, getRouting } from "../api";
import Splitter from "../components/Splitter";
import ErrorNotice from "../components/ErrorNotice";
import { CollapseButton, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { useFormat } from "@loomcycle/i18n";
import { useCostT } from "../i18n/cost";
import { ApiError } from "../lib/apiError";
import ModelConfigPage from "./routing/ModelConfigPage";
import {
  CandidateRow,
  DecisionCard,
  Detail,
  EmbedderCard,
  Legend,
  MediaCard,
  ProviderDetail,
  SearchRow,
  TierCard,
  runsNow,
  tierRank,
  userTierLabel,
} from "./routing/cards";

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

// notOffered: this caller or this deployment has no model configuration to show,
// which is a state of the page and not an error.
const notOffered = (e: unknown) => e instanceof ApiError && (e.status === 403 || e.status === 404 || e.code === "no_store");

// RoutingView is the editor where the model configuration can be read, and
// otherwise what runs now, read-only.
export default function RoutingView() {
  const [config, setConfig] = useState<ModelConfigResult | null | undefined>(undefined);
  const [err, setErr] = useState<unknown>(null);
  useEffect(() => {
    let gone = false;
    getOwnModelConfig().then(
      (r) => !gone && setConfig(r),
      (e: unknown) => {
        if (gone) return;
        setConfig(null);
        if (!notOffered(e)) setErr(e);
      },
    );
    return () => {
      gone = true;
    };
  }, []);
  if (config) return <ModelConfigPage initial={config} />;
  if (config === undefined) return <div className="console-page" />;
  return <RoutingStatus configError={err} />;
}

function RoutingStatus({ configError }: { configError: unknown }) {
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
      <ErrorNotice error={configError} />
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
