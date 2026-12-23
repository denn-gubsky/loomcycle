import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import {
  ModelConfigError,
  type ModelConfigLayer,
  type ModelConfigResult,
  type ModelConfigTarget,
  type RoutingResponse,
  getModelConfig,
  getOwnModelConfig,
  getRouting,
  updateModelConfig,
} from "../../api";
import ErrorNotice from "../../components/ErrorNotice";
import { usePrincipal } from "../../components/Layout";
import Splitter from "../../components/Splitter";
import TenantCombobox from "../../components/TenantCombobox";
import { CollapseButton, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../../components/console/parts";
import { useCostT } from "../../i18n/cost";
import { TIERS, applyPatch, candidateLabel, changedPaths, mergePatch, tierPath, viewOf } from "./draft";
import { DecisionCard, Detail, EmbedderCard, MediaCard, SearchRow } from "./cards";
import {
  AgentsPane,
  AliasPane,
  HistoryPane,
  IssueList,
  MoveList,
  NewPane,
  OverviewPane,
  PolicyPane,
  ProviderPane,
  SettingsPane,
  TierPane,
  UserTierPane,
  type PaneProps,
  type Sel,
} from "./panes";

// The routing page where the model configuration can be read: the same two panes
// as before, with the tree's entries editable. Edits collect in a draft, "check"
// asks the server what they would do, and "save" stores them as one revision.
// The server holds every rule, so a refusal shows its own sentence, beside the
// entry it is about.

const selKey = (s: Sel): string => ("name" in s ? `${s.kind}:${s.name}` : s.kind === "tier" ? `tier:${s.userTier}:${s.tier}` : s.kind === "new" ? `new:${s.what}` : s.kind);

const targetOf = (r: ModelConfigResult): ModelConfigTarget => (r.scope === "deployment" ? { scope: "deployment" } : r.tenant ? { tenant: r.tenant } : {});

export default function ModelConfigPage({ initial }: { initial: ModelConfigResult }) {
  const t = useCostT();
  const principal = usePrincipal();
  // A null principal is open mode, which is admin-equivalent.
  const isAdmin = !principal || principal.is_admin;
  const [result, setResult] = useState(initial);
  const [draft, setDraft] = useState<ModelConfigLayer>(initial.layer ?? {});
  const [resp, setResp] = useState<RoutingResponse | null>(null);
  const [tenant, setTenant] = useState("");
  const [sel, setSel] = useState<Sel>({ kind: "overview" });
  const [closed, setClosed] = useState<ReadonlySet<string>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.routing.collapsed.tree");
  // The answer of a check or a save, and the draft it was about: once the draft
  // moves on it says nothing any more.
  const [answer, setAnswer] = useState<{ about: ModelConfigLayer; res: ModelConfigResult } | null>(null);
  const [refused, setRefused] = useState<{ about: ModelConfigLayer; err: ModelConfigError } | null>(null);
  const [err, setErr] = useState<unknown>(null);
  const [flash, setFlash] = useState("");
  const [busy, setBusy] = useState(false);
  const call = useRef(0);

  // An admin's calls name the tenant on screen, so a tenant typed but not loaded
  // cannot receive another tenant's draft. Anyone else's name none.
  const target = useMemo(() => (isAdmin ? targetOf(result) : {}), [isAdmin, result]);
  const stored = useMemo(() => result.layer ?? {}, [result]);
  const changes = useMemo(() => changedPaths(stored, draft), [stored, draft]);
  const dirty = changes.length > 0;

  const loadRouting = useCallback((tg: ModelConfigTarget) => {
    const n = call.current;
    // Best effort: without it the page only lacks the live availability.
    getRouting(tg.tenant).then(
      (r) => n === call.current && setResp(r),
      () => n === call.current && setResp(null),
    );
  }, []);

  const load = useCallback(
    // null is the caller's own layer.
    async (tg: ModelConfigTarget | null) => {
      const n = ++call.current;
      setBusy(true);
      setErr(null);
      try {
        const r = await (tg ? getModelConfig(tg) : getOwnModelConfig());
        if (n !== call.current) return;
        setResult(r);
        setDraft(r.layer ?? {});
        setAnswer(null);
        setRefused(null);
        setResp(null);
        loadRouting(tg ?? targetOf(r));
      } catch (e) {
        if (n === call.current) setErr(e);
      } finally {
        if (n === call.current) setBusy(false);
      }
    },
    [loadRouting],
  );

  useEffect(() => {
    loadRouting(isAdmin ? targetOf(initial) : {});
    // Once: later loads bring their own.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    if (!dirty) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty]);

  const go = (tg: ModelConfigTarget | null) => {
    setFlash("");
    setSel((s) => (s.kind === "policy" && tg?.scope === "deployment" ? { kind: "overview" } : s));
    void load(tg);
  };

  const send = async (dryRun: boolean) => {
    const about = draft;
    setBusy(true);
    setErr(null);
    setFlash("");
    setRefused(null);
    try {
      const patch = mergePatch(stored, about);
      const res = await updateModelConfig(target, patch, result.revision, dryRun);
      if (dryRun) {
        setAnswer({ about, res });
      } else {
        await load(target);
        setAnswer({ about, res });
        setFlash(t("cost.routing.edit.saved", { n: res.revision }));
      }
    } catch (e) {
      if (e instanceof ModelConfigError && e.status === 409) {
        // Someone saved since. The edits move onto their version, to be looked at
        // again before they are saved.
        const patch = mergePatch(stored, about);
        await load(target).then(() => setDraft((fresh) => applyPatch(fresh, patch)));
        setFlash(t("cost.routing.edit.conflict"));
      } else if (e instanceof ModelConfigError && e.problems.length > 0) {
        setRefused({ about, err: e });
      } else setErr(e);
    } finally {
      setBusy(false);
    }
  };

  const view = useMemo(
    () => (dirty && result.inherited ? viewOf(result.inherited, draft, result.scope) : result.effective),
    [dirty, draft, result],
  );
  const checked = answer?.about === draft ? answer.res : null;
  const saved = answer && !answer.res.dry_run && !dirty ? answer.res : null;
  const refusal = refused?.about === draft ? refused.err : null;
  const problems = useMemo(() => {
    if (refusal) return refusal.problems;
    const edited = new Set(changes);
    // A stored entry's problem says nothing about the entry as edited.
    return (checked?.problems ?? result.problems ?? []).filter((x) => checked || !edited.has(x.path));
  }, [refusal, checked, changes, result]);

  const pane: PaneProps | null =
    view && result.inherited
      ? {
          result,
          inherited: result.inherited,
          view,
          draft,
          edit: (l) => {
            setDraft(l);
            setFlash("");
          },
          canEdit: result.can_edit,
          target,
          resp,
          problems,
          select: setSel,
        }
      : null;

  const key = selKey(sel);
  const toggle = (k: string) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (!n.delete(k)) n.add(k);
      return n;
    });
  const mark = (own: boolean, bad: boolean) =>
    own || bad ? (
      <span className="etree-marks">
        {bad && (
          <span className="console-warn-mark" title={t("cost.routing.edit.hasProblem")}>
            !
          </span>
        )}
        {own && (
          <span className="routing-own" title={t("cost.routing.edit.changedHere")}>
            ●
          </span>
        )}
      </span>
    ) : undefined;
  const leaf = (s: Sel, name: string, props: { icon?: ReactNode; marks?: ReactNode; count?: ReactNode; className?: string } = {}, depth = 1) => (
    <TreeItem
      key={selKey(s)}
      depth={depth}
      expandable={false}
      expanded={false}
      onToggle={() => {}}
      selected={key === selKey(s)}
      onSelect={() => setSel(s)}
      tabbable={key === selKey(s)}
      name={name}
      {...props}
    />
  );
  // A section whose row only folds: its entries are what can be selected.
  const section = (id: string, name: string, children: ReactNode, opts: { sel?: Sel; add?: { label: string; onAdd: () => void }; marks?: ReactNode } = {}) => {
    const own = opts.sel ? selKey(opts.sel) : `s:${id}`;
    return (
      <TreeItem
        key={id}
        depth={0}
        className="onto-section"
        expandable
        expanded={!closed.has(id)}
        onToggle={() => toggle(id)}
        selected={key === own}
        onSelect={() => (opts.sel ? setSel(opts.sel) : toggle(id))}
        tabbable={key === own}
        name={name}
        marks={opts.marks}
        count={
          opts.add && (
            <button
              type="button"
              className="routing-add"
              aria-label={opts.add.label}
              title={opts.add.label}
              onClick={(e) => {
                e.stopPropagation();
                opts.add!.onAdd();
              }}
            >
              +
            </button>
          )
        }
      >
        {children}
      </TreeItem>
    );
  };

  let tree: ReactNode = null;
  if (pane && view) {
    const bad = (path: string) => problems.some((x) => x.path === path);
    const tierRow = (userTier: string, tier: string) => {
      const list = userTier ? view.user_tiers[userTier]?.tiers[tier] : view.tiers[tier];
      const own = !!(userTier ? draft.user_tiers?.[userTier]?.tiers : draft.tiers)?.[tier] || (!userTier && !!draft.hide?.tiers?.includes(tier));
      const first = list?.candidates[0];
      const text = first ? candidateLabel(first.alias ? { alias: first.alias } : { ...first }) : userTier && view.tiers[tier] ? t("cost.routing.edit.asDefault") : t("cost.routing.noCandidates");
      return leaf({ kind: "tier", userTier, tier }, tier, {
        marks: mark(own, bad(tierPath({ userTier, tier })) || !!list?.problem),
        count: (
          <span className="etree-count routing-tree-model" title={text}>
            {text}
          </span>
        ),
      });
    };
    const userTiers = [...new Set([...Object.keys(view.user_tiers), ...(draft.hide?.user_tiers ?? [])])].sort();
    const aliases = [...new Set([...Object.keys(view.models), ...(draft.hide?.models ?? [])])].sort();
    const canAdd = result.can_edit;
    const services = resp && (resp.search?.length || resp.embedder || resp.decision || resp.media);
    tree = (
      <ul className="etree" role="tree" aria-label={t("cost.routing.treeAria")} onKeyDown={treeKeyDown}>
        {section("default", t("cost.routing.defaultRouting"), TIERS.map((tier) => tierRow("", tier)), { sel: { kind: "overview" } })}
        {section(
          "usertiers",
          t("cost.routing.edit.userTiers"),
          userTiers.map((n) => {
            const own = draft.user_tiers?.[n];
            const hidden = !view.user_tiers[n];
            const s: Sel = { kind: "usertier", name: n };
            return (
              <TreeItem
                key={n}
                depth={1}
                className={hidden ? "routing-hidden" : undefined}
                expandable={!hidden}
                expanded={!closed.has(selKey(s))}
                onToggle={() => toggle(selKey(s))}
                selected={key === selKey(s)}
                onSelect={() => setSel(s)}
                tabbable={key === selKey(s)}
                name={n}
                marks={mark(!!own || hidden, bad(`user_tiers.${n}`))}
              >
                {TIERS.map((tier) => tierRow(n, tier))}
              </TreeItem>
            );
          }),
          canAdd ? { add: { label: t("cost.routing.edit.newUserTier"), onAdd: () => setSel({ kind: "new", what: "usertier" }) } } : {},
        )}
        {section(
          "providers",
          t("cost.routing.providers"),
          (result.providers ?? []).map((pr) => {
            const live = resp?.providers?.find((x) => x.provider === pr.id);
            const up = live ? live.reachable && !live.excluded : pr.reachable;
            return leaf({ kind: "provider", name: pr.id }, pr.id, {
              icon: up === undefined ? undefined : <span className={`routing-dot ${up ? "up" : "down"}`} />,
              className: pr.refused ? "routing-hidden" : undefined,
              count: pr.key === "missing" ? <span className="etree-count">{t("cost.routing.edit.noKey")}</span> : undefined,
            });
          }),
        )}
        {section(
          "aliases",
          t("cost.routing.edit.aliases"),
          aliases.map((n) => {
            const a = view.models[n];
            return leaf({ kind: "alias", name: n }, n, {
              className: a ? undefined : "routing-hidden",
              marks: mark(n in (draft.models ?? {}) || !a, bad(`models.${n}`) || !!a?.problem),
              count: <span className="etree-count routing-tree-model">{a?.model ?? a?.model_pattern ?? ""}</span>,
            });
          }),
          canAdd ? { add: { label: t("cost.routing.edit.newAlias"), onAdd: () => setSel({ kind: "new", what: "alias" }) } } : {},
        )}
        {leaf({ kind: "settings" }, t("cost.routing.edit.settings"), { className: "onto-section", marks: mark(!!(draft.defaults || draft.provider_priority), bad("defaults") || bad("provider_priority")) }, 0)}
        {leaf({ kind: "agents" }, t("cost.routing.edit.agents"), { className: "onto-section", count: <span className="etree-count">{(result.agents ?? []).length}</span> }, 0)}
        {isAdmin && result.scope === "tenant" && leaf({ kind: "policy" }, t("cost.routing.edit.policy"), { className: "onto-section", marks: mark(!!result.stored_policy, false) }, 0)}
        {services && leaf({ kind: "services" }, t("cost.routing.services"), { className: "onto-section" }, 0)}
      </ul>
    );
  }

  const count = changes.length;
  const moves = checked?.moves ?? [];
  const who = result.scope === "deployment" ? t("cost.routing.edit.forDeployment") : t("cost.routing.edit.forTenant", { tenant: result.tenant || t("cost.routing.edit.sharedTenant") });
  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("cost.routing.title")}</h2>
        <span className="settings-muted">{who}</span>
        <button type="button" className="routing-use" onClick={() => setSel({ kind: "history" })}>
          {t("cost.routing.edit.history")}
        </button>
        {isAdmin && (
          // A draft belongs to the layer it was made on, so the choice waits
          // until it is saved or discarded.
          <span className="telemetry-tenant" title={dirty ? t("cost.routing.edit.finishFirst") : undefined}>
            <label>
              {t("cost.routing.edit.tenant")}
              <TenantCombobox value={tenant} onChange={setTenant} onPick={(x) => !dirty && go(x ? { tenant: x } : null)} enabled placeholder={t("cost.routing.edit.tenantPlaceholder")} />
            </label>
            <button type="button" className="console-btn" disabled={busy || dirty} onClick={() => go(tenant.trim() ? { tenant: tenant.trim() } : null)}>
              {t("cost.routing.edit.load")}
            </button>
            <button type="button" className={`console-btn${result.scope === "deployment" ? " active" : ""}`} disabled={busy || dirty} onClick={() => go({ scope: "deployment" })}>
              {t("cost.routing.edit.deployment")}
            </button>
          </span>
        )}
      </div>
      <ErrorNotice error={err} />
      {flash && (
        <div className="settings-flash" role="status">
          {flash}
        </div>
      )}
      {saved?.warnings && <IssueList issues={saved.warnings} />}
      {!pane && <IssueList issues={result.problems ?? []} />}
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
        <div className="console-pane">
          <div className="console-toolbar">
            <span className="console-tree-count">{t("cost.routing.edit.legendOwn")}</span>
            <div className="console-toolbar-actions">
              <button
                type="button"
                className="console-btn console-icon-btn"
                onClick={() => go(target)}
                disabled={busy || dirty}
                title={t("cost.routing.reload")}
                aria-label={t("cost.routing.reload")}
              >
                ↻
              </button>
              <CollapseButton label={t("cost.routing.tree")} onClick={() => setTreeHidden(true)} />
            </div>
          </div>
          <div className="console-tree-box">{tree}</div>
        </div>
        <div className="console-pane">
          {pane && (
            <PaneBody
              // A pane's own state (a try's answer, a half-typed name) belongs to
              // its entry and its tenant.
              key={`${result.scope}|${result.tenant ?? ""}|${key}`}
              p={pane}
              sel={sel}
              dirty={dirty}
              onStored={() => void load(target)}
            />
          )}
          {dirty && (
            <div className="routing-bar" role="region" aria-label={t("cost.routing.edit.unsaved")}>
              {refusal && <IssueList issues={refusal.problems} />}
              {checked && (
                <>
                  {moves.length > 0 ? <MoveList moves={moves} /> : <p className="settings-help">{t("cost.routing.edit.noMoves")}</p>}
                  <IssueList issues={checked.warnings ?? []} />
                </>
              )}
              <div className="routing-bar-line">
                <span>
                  <strong title={changes.join("\n")}>{t("cost.routing.edit.changes", { count })}</strong>{" "}
                  <span className="settings-muted">{t("cost.routing.edit.newRuns")}</span>
                </span>
                <span className="console-toolbar-actions">
                  <button
                    type="button"
                    className="console-btn"
                    disabled={busy}
                    onClick={() => {
                      setDraft(stored);
                      setFlash("");
                    }}
                  >
                    {t("cost.routing.edit.discard")}
                  </button>
                  <button type="button" className="console-btn" disabled={busy} onClick={() => void send(true)}>
                    {t("cost.routing.edit.check")}
                  </button>
                  <button type="button" className="console-btn console-primary" disabled={busy} onClick={() => void send(false)}>
                    {t("cost.routing.edit.save")}
                  </button>
                </span>
              </div>
            </div>
          )}
        </div>
      </Splitter>
    </div>
  );
}

function PaneBody({ p, sel, dirty, onStored }: { p: PaneProps; sel: Sel; dirty: boolean; onStored: () => void }) {
  const t = useCostT();
  switch (sel.kind) {
    case "tier":
      return <TierPane p={p} at={sel} />;
    case "usertier":
      return <UserTierPane p={p} name={sel.name} />;
    case "alias":
      return <AliasPane p={p} name={sel.name} />;
    case "provider":
      return <ProviderPane p={p} id={sel.name} />;
    case "new":
      return <NewPane p={p} what={sel.what} />;
    case "settings":
      return <SettingsPane p={p} />;
    case "agents":
      return <AgentsPane p={p} />;
    case "policy":
      return <PolicyPane p={p} dirty={dirty} onSaved={onStored} />;
    case "history":
      return <HistoryPane p={p} dirty={dirty} onRestored={onStored} />;
    case "services":
      return (
        <Detail crumbs={[{ label: t("cost.routing.title"), onClick: () => p.select({ kind: "overview" }) }, { label: t("cost.routing.services") }]}>
          <p className="settings-help">{t("cost.routing.help.services")}</p>
          {p.resp?.search && p.resp.search.length > 0 && (
            <div className="routing-tier-card">
              <div className="routing-tier-title">{t("cost.routing.webSearch")}</div>
              <ol className="routing-cascade">
                {p.resp.search.map((sp, i) => (
                  <SearchRow key={i} sp={sp} />
                ))}
              </ol>
            </div>
          )}
          {p.resp?.embedder && <EmbedderCard e={p.resp.embedder} />}
          {p.resp?.decision && <DecisionCard d={p.resp.decision} />}
          {p.resp?.media && <MediaCard m={p.resp.media} />}
        </Detail>
      );
    default:
      return <OverviewPane p={p} />;
  }
}
