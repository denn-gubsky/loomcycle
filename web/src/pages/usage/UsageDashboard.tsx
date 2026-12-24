import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import {
  getUsage,
  getUsageMedia,
  getUsageSpeed,
  listLimits,
  listUsers,
  type TokenLimit,
  type UsageAggregate,
  type UsageReportParams,
  type UsageMedia,
  type UsageSpeed,
} from "../../api";
import { useFocusTenant, usePrincipal } from "../../components/Layout";
import Splitter from "../../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../../components/console/parts";
import {
  DIMS,
  FILTER_DIMS,
  MEASURES,
  OTHER_KEY,
  PRESETS,
  TABS,
  addFilter,
  assignSlots,
  budgetFor,
  compact,
  formatMs,
  speedByModel,
  currencies,
  effectiveStep,
  filtersFromSearch,
  formatMeasure,
  hourAllowed,
  inCurrency,
  measureOf,
  periodRange,
  previousRange,
  series,
  slices,
  sumBy,
  toCSV,
  topByFor,
  alignPrevious,
  type DimSpec,
  type Filters,
  type Measure,
  type PeriodPreset,
  type Range,
  type Budget,
  type Slice,
  type Step,
  type UsageTab,
} from "../../lib/usageReport";
import { Donut, TimeChart, colorOf, usePalette } from "./charts";
import { dateTimeFormat } from "../../lib/intlDate";
import { dimWords, useCostNumbers, useCostT } from "../../i18n/cost";
import { useSystemT } from "../../i18n/system";
import { formatBytes } from "../snapshots/model";

// UsageDashboard — the Usage pages (RFC FM), as the two-pane console of the
// other pages: the reports on the left, the active one opened to its ranked
// rows; on the right, the report (figures, a donut of shares, use over time, a
// ranked table) or one row of it alone. One filter bar above both panes, its
// state in the URL (the report in the path, the open row in ?item=) so a view
// can be linked. Clicking a slice, a legend entry or a table row opens that row;
// its detail narrows every report to it.
//
// Loaded on its own (React.lazy in main.tsx): the chart library is in this
// chunk only.

type Rows = UsageAggregate[];

interface Loaded {
  main: Rows; // the tab's dimension over the window — donut and table
  series: Rows; // the same, bucketed and top-folded — the chart
  classTotals: Rows; // every class, for totals and the background share
  sources: Rows; // operator- vs tenant-paid
  prev?: Rows; // the previous window, bucketed — compare
  overview?: { model: Rows; provider: Rows; tier: Rows; class: Rows; top: Rows };
  limits?: TokenLimit[]; // users and tenants: the month's budgets
  speed?: UsageSpeed[]; // models: how fast each answered (D6)
}

// Noun is the kind of row a report lists; the sentences that name it are in
// the catalog per noun (cost.usage.noun.<noun>.*), as their grammar differs.
type Noun = "model" | "provider" | "modelTier" | "userTier" | "user" | "tenant" | "purpose";

// The dimension a tab reports on, and any filter it always applies.
function tabSpec(tab: UsageTab, tierDim: "tier" | "user_tier"): { spec: DimSpec; noun: Noun; forced?: Filters } {
  switch (tab) {
    case "models":
      return { spec: DIMS.model, noun: "model" };
    case "providers":
      return { spec: DIMS.provider, noun: "provider" };
    case "tiers":
      return { spec: DIMS[tierDim], noun: tierDim === "tier" ? "modelTier" : "userTier" };
    case "users":
      return { spec: DIMS.user, noun: "user" };
    case "tenants":
      return { spec: DIMS.tenant, noun: "tenant" };
    case "background":
      return { spec: DIMS.purpose, noun: "purpose", forced: { class: ["background"] } };
    case "overview":
    default:
      return { spec: DIMS.provider, noun: "provider" };
  }
}

// The column names of the CSV export stay English: a file read by scripts and
// spreadsheets keeps stable headers whatever the page's language.
const CSV_NOUN: Record<Noun, string> = {
  model: "model",
  provider: "provider",
  modelTier: "model tier",
  userTier: "user tier",
  user: "user",
  tenant: "tenant",
  purpose: "purpose",
};

const iso = (d: Date) => d.toISOString().replace(/\.\d{3}Z$/, "Z");

function sum(rows: Rows, m: Measure): number {
  return rows.reduce((s, r) => s + measureOf(r, m), 0);
}

export default function UsageDashboard() {
  const params = useParams();
  const navigate = useNavigate();
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.usage.collapsed.tree");
  const [folded, setFolded] = useState(false);
  const principal = usePrincipal();
  const isAdmin = !principal || principal.is_admin;
  const globalFocus = useFocusTenant();
  const [sp, setSp] = useSearchParams();
  const palette = usePalette();
  const t = useCostT();
  const systemT = useSystemT();
  const nw = useCostNumbers();
  const words = useMemo(() => dimWords(t), [t]);

  const requested = (params.tab ?? "overview") as UsageTab;
  const tab: UsageTab = TABS.some((x) => x.id === requested && (!x.adminOnly || isAdmin)) ? requested : "overview";

  // --- state from the URL ---
  const preset = (sp.get("period") ?? "30d") as PeriodPreset;
  const customFrom = sp.get("from") ?? "";
  const customTo = sp.get("to") ?? "";
  const stepChoice = (sp.get("step") ?? "auto") as Step | "auto";
  const measure = (sp.get("measure") ?? "cost") as Measure;
  const mode = sp.get("chart") === "stacked" || (tab === "background" && !sp.get("chart")) ? "stacked" : "lines";
  const compare = sp.get("compare") === "1";
  const tenant = isAdmin ? (sp.get("tenant") ?? globalFocus) : "";
  const tierDim = sp.get("tierdim") === "user_tier" ? "user_tier" : "tier";
  const filters = useMemo(() => filtersFromSearch(sp), [sp]);
  const currencyChoice = sp.get("currency") ?? "";

  const setParam = useCallback(
    (changes: Record<string, string | null>) => {
      setSp(
        (cur) => {
          const next = new URLSearchParams(cur);
          for (const [k, v] of Object.entries(changes)) {
            if (v === null || v === "") next.delete(k);
            else next.set(k, v);
          }
          return next;
        },
        { replace: true },
      );
    },
    [setSp],
  );

  // A reload re-reads "now"; the range is otherwise stable across renders.
  const [tick, setTick] = useState(0);
  const range: Range = useMemo(
    () => periodRange(preset, new Date(), { from: customFrom, to: customTo }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [preset, customFrom, customTo, tick],
  );
  const [detailSince, setDetailSince] = useState<string | undefined>();
  const step = effectiveStep(stepChoice, range, detailSince);

  const { spec, noun, forced } = tabSpec(tab, tierDim);

  // --- loading ---
  const [data, setData] = useState<Loaded | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState("");
  const [names, setNames] = useState<Map<string, string>>(new Map());
  const filterKey = JSON.stringify(filters);

  useEffect(() => {
    let cancelled = false;
    const base = (r: Range, extra?: Filters): UsageReportParams => ({
      from: iso(r.from),
      to: iso(r.to),
      tenant: tenant || undefined,
      filters: { ...addFilter(filters, extra ?? {}) },
    });
    const g = (p: UsageReportParams) => getUsage(p);
    const topBy = topByFor(measure);
    const main = base(range, forced);
    const load = async (): Promise<Loaded> => {
      const [mainRes, seriesRes, classRes, sourceRes, prevRes] = await Promise.all([
        g({ ...main, group_by: spec.groupBy.join(",") }),
        g({ ...main, group_by: spec.groupBy.join(","), bucket: step, top: 5, top_by: topBy }),
        g({ ...base(range), group_by: "class" }),
        g({ ...main, group_by: "source" }),
        compare ? g({ ...base(previousRange(range), forced), group_by: "class", bucket: step }) : Promise.resolve(null),
      ]);
      const since = mainRes.detail_since;
      if (!cancelled) setDetailSince(since);
      const out: Loaded = {
        main: mainRes.rows ?? [],
        series: seriesRes.rows ?? [],
        classTotals: classRes.rows ?? [],
        sources: sourceRes.rows ?? [],
        prev: prevRes?.rows ?? undefined,
      };
      // Budgets and speed are extras: a viewer who may not read them still
      // gets the report.
      if (tab === "users" || tab === "tenants") {
        out.limits = (await listLimits(tenant || undefined).catch(() => ({ limits: [] }))).limits ?? [];
      }
      if (tab === "models") {
        out.speed = (await getUsageSpeed(main).catch(() => ({ models: [] }))).models ?? [];
      }
      if (tab === "overview") {
        const [m, p, t, c, top] = await Promise.all([
          g({ ...main, group_by: "model" }),
          g({ ...main, group_by: "provider" }),
          g({ ...main, group_by: "tier" }),
          g({ ...main, group_by: "class" }),
          g({ ...main, group_by: isAdmin ? "tenant" : "user,tenant" }),
        ]);
        out.overview = { model: m.rows ?? [], provider: p.rows ?? [], tier: t.rows ?? [], class: c.rows ?? [], top: top.rows ?? [] };
      }
      return out;
    };
    setLoading(true);
    setErr("");
    load()
      .then((d) => {
        if (!cancelled) setData(d);
      })
      .catch((e) => {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [tab, range, step, measure, compare, tenant, tierDim, filterKey]);

  // The surface media store, on its own so it never holds the report back. It
  // is one tenant's, whoever filled it, so a filter hides it; an admin looking
  // at every tenant sees the shared one, which is all a one-tenant install
  // has. A member may not read it.
  const operator = isAdmin || principal.scopes.includes("substrate:tenant");
  const wantsMedia = operator && tab === "overview" && filterKey === "{}";
  const [media, setMedia] = useState<UsageMedia | null>(null);
  useEffect(() => {
    let cancelled = false;
    setMedia(null);
    if (!wantsMedia) return;
    getUsageMedia(tenant || undefined)
      .then((m) => {
        if (!cancelled) setMedia(m);
      })
      .catch(() => undefined);
    return () => {
      cancelled = true;
    };
  }, [wantsMedia, tenant, tick]);
  const everyTenant = isAdmin && !tenant;
  const showMedia = media && (media.used_bytes > 0 || (media.enabled && !everyTenant)) ? media : null;

  // Display names for users, where the identity store knows them (D9). Best
  // effort: a viewer who may not list users sees subject ids.
  useEffect(() => {
    if (tab !== "users" && !(tab === "overview" && !isAdmin)) return;
    let cancelled = false;
    listUsers(tenant || undefined)
      .then((r) => {
        if (cancelled) return;
        const m = new Map<string, string>();
        for (const u of r.users ?? []) if (u.display_name) m.set(u.user_id, u.display_name);
        setNames(m);
      })
      .catch(() => undefined);
    return () => {
      cancelled = true;
    };
  }, [tab, tenant, isAdmin]);

  // --- currency (D10): a cost chart shows one currency at a time ---
  const allCurrencies = useMemo(() => currencies(data?.main ?? []), [data]);
  const currency = allCurrencies.includes(currencyChoice) ? currencyChoice : (allCurrencies[0] ?? "");
  const cur = useCallback(
    (rows: Rows | undefined): Rows => (measure === "cost" && currency ? inCurrency(rows ?? [], currency) : (rows ?? [])),
    [measure, currency],
  );

  // --- stable colours: a value keeps its slot as filters and periods change ---
  const slotsRef = useRef<Record<string, Map<string, number>>>({});
  const slotsFor = (dimName: string, keys: string[]) => {
    const next = assignSlots(slotsRef.current[dimName] ?? new Map(), keys);
    slotsRef.current[dimName] = next;
    return next;
  };

  // --- a row's detail narrows every report to it ---
  const tableRef = useRef<HTMLDivElement>(null);
  const narrow = (s: DimSpec, r: UsageAggregate | undefined, other = false) => {
    if (other || !r) {
      tableRef.current?.scrollIntoView({ behavior: "smooth", block: "start" });
      return;
    }
    const c = s.click(r);
    const changes: Record<string, string | null> = {};
    if (c.tenant !== undefined && isAdmin && c.tenant !== "") changes.tenant = c.tenant;
    if (c.filters) {
      const next = addFilter(filters, c.filters);
      for (const d of FILTER_DIMS) changes[d] = next[d]?.join(",") ?? null;
    }
    setParam(changes);
  };

  // --- clicking a row, slice or legend entry opens it: the report in the path,
  // the row in ?item=, the filters kept ---
  const openReport = (t: UsageTab, item?: string) => {
    const next = new URLSearchParams(sp);
    if (item) next.set("item", item);
    else next.delete("item");
    const q = next.toString();
    navigate(`/usage/${t}${q ? "?" + q : ""}`);
  };
  // The report a dimension's rows open in; the class split has none, so a click
  // there narrows instead, as before.
  const reportOf = (s: DimSpec): UsageTab | null =>
    s === DIMS.model
      ? "models"
      : s === DIMS.provider
        ? "providers"
        : s === DIMS.tier || s === DIMS.user_tier
          ? "tiers"
          : s === DIMS.tenant
            ? "tenants"
            : s === DIMS.user
              ? "users"
              : s === DIMS.purpose
                ? "background"
                : null;
  const pickRow = (s: DimSpec, r: UsageAggregate | undefined, other = false) => {
    const t = reportOf(s);
    if (other || !r || !t || (t === "tenants" && !isAdmin)) return narrow(s, r, other);
    openReport(t, s.key(r));
  };
  const pickSlice = (s: DimSpec) => (sl: Slice) => pickRow(s, sl.row, sl.other);
  // isNarrowedTo: the filters (and tenant) already hold all a row's click adds.
  const isNarrowedTo = (c: ReturnType<DimSpec["click"]>) =>
    (!c.tenant || !isAdmin || c.tenant === tenant) &&
    Object.entries(c.filters ?? {}).every(([d, vs]) => (vs ?? []).every((v) => (filters[d as keyof Filters] ?? []).includes(v)));

  // --- figures ---
  const totals = cur(data?.classTotals);
  const scoped = cur(tab === "overview" ? data?.overview?.class : data?.main);
  const total = sum(scoped, measure);
  const prevTotal = data?.prev ? sum(cur(data.prev), measure) : undefined;
  const delta = prevTotal !== undefined && prevTotal > 0 ? (total - prevTotal) / prevTotal : undefined;
  const calls = scoped.reduce((s, r) => s + r.call_count, 0);
  const unpriced = scoped.reduce((s, r) => s + r.unpriced_calls, 0);
  const sources = cur(data?.sources);
  const operatorPaid = sources.filter((r) => (r.credential_source || "operator") === "operator").reduce((s, r) => s + r.cost, 0);
  const tenantPaid = sources.filter((r) => r.credential_source === "tenant" || r.credential_source === "user").reduce((s, r) => s + r.cost, 0);
  const bgTotal = totals.filter((r) => r.class === "background").reduce((s, r) => s + measureOf(r, measure), 0);
  const allTotal = sum(totals, measure);

  // --- the tab's charts ---
  const tabSlices = slices(cur(data?.main), spec, measure, names, words);
  const tabSeries = series(cur(data?.series), spec, measure, names, words);
  const tabSlots = slotsFor(`${tab}:${spec.groupBy.join(",")}`, [...tabSeries.keys, ...tabSlices.map((s) => s.key)]);
  const previous =
    compare && data?.prev
      ? alignPrevious(cur(data.prev), measure, previousRange(range), tabSeries.points.map((p) => String(p.period)), range, step)
      : undefined;

  // --- the table ---
  const tableRows = [...sumBy(cur(data?.main), spec).values()].sort((a, b) => measureOf(b, measure) - measureOf(a, measure));
  const tableTotal = tableRows.reduce((s, r) => s + measureOf(r, measure), 0);
  const hasAudio = tableRows.some((r) => (r.audio_seconds ?? 0) > 0);
  const hasChars = tableRows.some((r) => (r.input_chars ?? 0) > 0);
  const hasPieces = tableRows.some((r) => (r.pieces ?? 0) > 0);
  const speed = tab === "models" && data?.speed?.length ? speedByModel(data.speed) : undefined;
  const now = new Date();
  const budgetOf = (r: UsageAggregate): Budget | undefined => {
    if (!data?.limits?.length) return undefined;
    if (tab === "tenants") return budgetFor(data.limits, "tenant", r.tenant_id ?? "", "", now);
    if (tab === "users") return budgetFor(data.limits, "user", r.tenant_id ?? "", r.user_id ?? "", now);
    return undefined;
  };
  const hasBudgets = tableRows.some((r) => budgetOf(r) !== undefined);

  // --- the open row (?item=): its figures from the table, its use over time
  // fetched narrowed to it (the chart's series fold all but the top five) ---
  const itemKey = tab === "overview" ? null : sp.get("item");
  const item = itemKey === null ? undefined : tableRows.find((r) => spec.key(r) === itemKey);
  const [itemRows, setItemRows] = useState<{ key: string; rows: Rows } | null>(null);
  useEffect(() => {
    if (!item) return;
    let cancelled = false;
    const c = spec.click(item);
    const key = spec.key(item);
    getUsage({
      from: iso(range.from),
      to: iso(range.to),
      tenant: (isAdmin && c.tenant) || tenant || undefined,
      filters: addFilter(addFilter(filters, forced ?? {}), c.filters ?? {}),
      group_by: spec.groupBy.join(","),
      bucket: step,
    })
      .then((r) => {
        if (!cancelled) setItemRows({ key, rows: r.rows ?? [] });
      })
      .catch(() => {
        if (!cancelled) setItemRows({ key, rows: [] });
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [tab, itemKey, item === undefined, range, step, tenant, tierDim, filterKey]);
  const itemSeries =
    item && itemRows?.key === spec.key(item)
      ? series(cur(itemRows.rows.filter((r) => spec.key(r) === spec.key(item))), spec, measure, names, words)
      : undefined;

  const exportCSV = () => {
    const header = [CSV_NOUN[noun], "input", "output", "cache", ...(hasAudio ? ["audio_minutes"] : []), ...(hasChars ? ["characters"] : []), ...(hasPieces ? ["files_made"] : []), "calls", "unpriced_calls", "cost", "currency"];
    const body = tableRows.map((r) => [
      spec.label(r, names, words),
      r.input_tokens,
      r.output_tokens,
      r.cache_creation_tokens + r.cache_read_tokens,
      ...(hasAudio ? [((r.audio_seconds ?? 0) / 60).toFixed(2)] : []),
      ...(hasChars ? [r.input_chars ?? 0] : []),
      ...(hasPieces ? [r.pieces ?? 0] : []),
      r.call_count,
      r.unpriced_calls,
      r.cost.toFixed(6),
      measure === "cost" ? currency : r.currency ?? "",
    ]);
    const blob = new Blob([toCSV(header, body)], { type: "text/csv" });
    const a = document.createElement("a");
    a.href = URL.createObjectURL(blob);
    a.download = `usage-${tab}-${iso(range.from).slice(0, 10)}-${iso(range.to).slice(0, 10)}.csv`;
    a.click();
    URL.revokeObjectURL(a.href);
  };

  const chips: { label: string; clear: () => void }[] = [];
  if (isAdmin && tenant) chips.push({ label: t("cost.usage.chipTenant", { tenant }), clear: () => setParam({ tenant: "" }) });
  for (const d of FILTER_DIMS) {
    for (const v of filters[d] ?? []) {
      chips.push({
        label: t("cost.usage.chip", { dim: t(`cost.usage.dim.${d}`), value: d === "user" ? (names.get(v) ?? v) : v }),
        clear: () => {
          const rest = (filters[d] ?? []).filter((x) => x !== v);
          setParam({ [d]: rest.length ? rest.join(",") : null });
        },
      });
    }
  }

  const hourOK = hourAllowed(range, detailSince);
  const fmt = (v: number) => formatMeasure(v, measure, currency, nw);
  const reports = TABS.filter((x) => !x.adminOnly || isAdmin);
  const reportLabel = (id: UsageTab) => t(`cost.usage.tab.${id}`);
  // The tree lists the active report's rows up to a bound; the table has them all.
  const TREE_ROWS = 100;
  const treeRows = tab === "overview" ? [] : tableRows.slice(0, TREE_ROWS);
  const measureLabel = MEASURES.includes(measure) ? t(`cost.usage.measure.${measure}`) : measure;

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {loading ? t("cost.usage.loading") : t("cost.usage.reportCount", { count: reports.length })}
        </span>
        <div className="console-toolbar-actions">
          <CollapseButton label={t("cost.usage.reportList")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("cost.usage.reportsAria")} onKeyDown={treeKeyDown}>
          {reports.map((rep) => {
            const active = rep.id === tab;
            const hasRows = active && treeRows.length > 0;
            return (
              <TreeItem
                key={rep.id}
                depth={0}
                expandable={hasRows}
                expanded={hasRows && !folded}
                onToggle={() => setFolded((f) => !f)}
                selected={active && !item}
                onSelect={() => openReport(rep.id)}
                tabbable={active && !item}
                name={reportLabel(rep.id)}
                count={active && data ? <span className="etree-count">{fmt(total)}</span> : undefined}
              >
                {hasRows &&
                  treeRows.map((r) => {
                    const k = spec.key(r);
                    const sel = item !== undefined && spec.key(item) === k;
                    return (
                      <TreeItem
                        key={k}
                        depth={1}
                        expandable={false}
                        expanded={false}
                        onToggle={() => {}}
                        selected={sel}
                        onSelect={() => openReport(tab, k)}
                        tabbable={sel}
                        name={spec.label(r, names, words)}
                        marks={
                          r.unpriced_calls > 0 ? (
                            <span className="console-mark console-mark-warn">{t("cost.usage.unpricedMark")}</span>
                          ) : undefined
                        }
                        count={<span className="etree-count">{fmt(measureOf(r, measure))}</span>}
                      />
                    );
                  })}
              </TreeItem>
            );
          })}
        </ul>
        {tableRows.length > TREE_ROWS && tab !== "overview" && (
          <div className="console-tree-note">
            {t(`cost.usage.noun.${noun}.firstOf`, { shown: TREE_ROWS, count: tableRows.length })}
          </div>
        )}
      </div>
    </div>
  );

  return (
    <div className="console-page usage-view usage-dashboard">
      <div className="console-title">
        <h2>{t("cost.usage.title")}</h2>
        <span className="settings-muted">{t("cost.usage.subtitle")}</span>
      </div>

      <div className="usage-controls usage-filterbar">
        <label className="usage-field">
          {t("cost.usage.filter.period")}
          <select value={preset} onChange={(e) => setParam({ period: e.target.value })}>
            {PRESETS.map((p) => (
              <option key={p} value={p}>
                {t(`cost.usage.period.${p}`)}
              </option>
            ))}
          </select>
        </label>
        {preset === "custom" && (
          <>
            <label className="usage-field">
              {t("cost.usage.filter.fromUtc")}
              <input
                type="datetime-local"
                value={customFrom ? customFrom.slice(0, 16) : iso(range.from).slice(0, 16)}
                onChange={(e) => setParam({ from: e.target.value ? e.target.value + ":00Z" : null })}
              />
            </label>
            <label className="usage-field">
              {t("cost.usage.filter.toUtc")}
              <input
                type="datetime-local"
                value={customTo ? customTo.slice(0, 16) : iso(range.to).slice(0, 16)}
                onChange={(e) => setParam({ to: e.target.value ? e.target.value + ":00Z" : null })}
              />
            </label>
          </>
        )}
        <label className="usage-field">
          {t("cost.usage.filter.step")}
          <select value={stepChoice} onChange={(e) => setParam({ step: e.target.value === "auto" ? null : e.target.value })}>
            <option value="auto">{t("cost.usage.filter.auto", { step: t(`cost.usage.step.${step}`) })}</option>
            <option value="hour" disabled={!hourOK} title={hourOK ? undefined : t("cost.usage.filter.hourOnlyDetail")}>
              {t("cost.usage.step.hour")}
            </option>
            <option value="day">{t("cost.usage.step.day")}</option>
            <option value="week">{t("cost.usage.step.week")}</option>
            <option value="month">{t("cost.usage.step.month")}</option>
          </select>
        </label>
        <label className="usage-field">
          {t("cost.usage.filter.measure")}
          <select value={measure} onChange={(e) => setParam({ measure: e.target.value === "cost" ? null : e.target.value })}>
            {MEASURES.map((m) => (
              <option key={m} value={m}>
                {t(`cost.usage.measure.${m}`)}
              </option>
            ))}
          </select>
        </label>
        {measure === "cost" && allCurrencies.length > 1 && (
          <label className="usage-field">
            {t("cost.usage.filter.currency")}
            <select value={currency} onChange={(e) => setParam({ currency: e.target.value })}>
              {allCurrencies.map((c) => (
                <option key={c} value={c}>
                  {c}
                </option>
              ))}
            </select>
          </label>
        )}
        {tab === "tiers" && (
          <label className="usage-field">
            {t("cost.usage.filter.tierOf")}
            <select value={tierDim} onChange={(e) => setParam({ tierdim: e.target.value === "tier" ? null : e.target.value })}>
              <option value="tier">{t("cost.usage.filter.tierOfModel")}</option>
              <option value="user_tier">{t("cost.usage.filter.tierOfUser")}</option>
            </select>
          </label>
        )}
        <label className="usage-field">
          {t("cost.usage.filter.chart")}
          <select value={mode} onChange={(e) => setParam({ chart: e.target.value })}>
            <option value="lines">{t("cost.usage.filter.lines")}</option>
            <option value="stacked">{t("cost.usage.filter.stacked")}</option>
          </select>
        </label>
        <label className="usage-check">
          <input type="checkbox" checked={compare} onChange={(e) => setParam({ compare: e.target.checked ? "1" : null })} />
          {t("cost.usage.filter.compare")}
        </label>
        <div className="usage-filterbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => setTick((n) => n + 1)}
            disabled={loading}
            title={loading ? t("cost.usage.filter.loading") : t("cost.usage.filter.reload")}
            aria-label={t("cost.usage.filter.reload")}
          >
            {loading ? "…" : "↻"}
          </button>
          <button type="button" className="console-btn" onClick={exportCSV} disabled={tableRows.length === 0}>
            {t("cost.usage.filter.exportCsv")}
          </button>
        </div>
        {chips.length > 0 && (
          <div className="usage-chips">
            {chips.map((c) => (
              <span key={c.label} className="usage-chip">
                {c.label}
                <button type="button" aria-label={t("cost.usage.chipRemove", { label: c.label })} onClick={c.clear}>
                  ×
                </button>
              </span>
            ))}
            {chips.length > 1 && (
              <button
                type="button"
                className="usage-chip-clear"
                onClick={() => setParam(Object.fromEntries([["tenant", ""], ...FILTER_DIMS.map((d) => [d, null])]))}
              >
                {t("cost.usage.chipClearAll")}
              </button>
            )}
          </div>
        )}
      </div>

      {err && <div className="settings-error">{err}</div>}

      <Splitter
        className="console-split"
        defaultLeftWidth={280}
        minLeftWidth={200}
        minRightWidth={520}
        storageKey="loomcycle.split.usage"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("cost.usage.reportList")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {item ? (
            <ItemDetail
              report={reportLabel(tab)}
              noun={noun}
              label={spec.label(item, names, words)}
              row={item}
              share={tableTotal > 0 ? measureOf(item, measure) / tableTotal : undefined}
              measure={measure}
              measureLabel={measureLabel ?? measure}
              currency={currency}
              speed={speed?.get(item.model ?? "")}
              budget={budgetOf(item)}
              series={itemSeries}
              slots={tabSlots}
              palette={palette}
              step={step}
              mode={mode}
              onReport={() => openReport(tab)}
              narrowed={isNarrowedTo(spec.click(item))}
              onNarrow={() => narrow(spec, item)}
            />
          ) : (
            <div className="console-detail">
              <DetailHeader crumbs={[{ label: t("cost.usage.title") }, { label: reportLabel(tab) }]} />
              <div className={"console-detail-body usage-body" + (loading ? " is-loading" : "")}>
                {!data ? (
                  !err && <p className="settings-muted">{t("cost.usage.loading")}</p>
                ) : (
                  <>
              <div className="usage-summary usage-figures">
                <Figure label={t("cost.usage.figure.total", { measure: measureLabel })} value={fmt(total)} delta={delta} />
                <Figure label={t("cost.usage.figure.calls")} value={nw.f.number(calls)} />
                {measure === "cost" && <Figure label={t("cost.usage.figure.operatorPaid")} value={fmt(operatorPaid)} />}
                {measure === "cost" && <Figure label={t("cost.usage.figure.tenantPaid")} value={fmt(tenantPaid)} />}
                {(tab === "overview" || tab === "background") && allTotal > 0 && (
                  <Figure label={t("cost.usage.figure.backgroundShare")} value={nw.f.percent(bgTotal / allTotal, 0)} />
                )}
                {unpriced > 0 && <Figure label={t("cost.usage.figure.unpricedCalls")} value={nw.f.number(unpriced)} warn />}
                {showMedia && (
                  <Figure
                    label={t(everyTenant ? "cost.usage.figure.mediaShared" : "cost.usage.figure.media")}
                    value={t("cost.usage.figure.mediaOf", {
                      used: formatBytes(showMedia.used_bytes, systemT, nw.f),
                      limit: formatBytes(showMedia.limit_bytes, systemT, nw.f),
                    })}
                    warn={showMedia.used_bytes >= 0.9 * showMedia.limit_bytes}
                  />
                )}
              </div>

              {tab === "overview" && data.overview ? (
                <Overview
                  data={data.overview}
                  seriesRows={cur(data.series)}
                  measure={measure}
                  measureLabel={measureLabel}
                  currency={currency}
                  step={step}
                  mode={mode}
                  previous={previous}
                  isAdmin={isAdmin}
                  names={names}
                  words={words}
                  palette={palette}
                  cur={cur}
                  slotsFor={slotsFor}
                  onPick={pickRow}
                />
              ) : (
                <div className="usage-charts">
                  <Donut
                    title={t(`cost.usage.noun.${noun}.shareBy`)}
                    slices={tabSlices}
                    slots={tabSlots}
                    palette={palette}
                    measure={measure}
                    currency={currency}
                    onPick={pickSlice(spec)}
                  />
                  <TimeChart
                    title={t("cost.usage.chart.overTime", {
                      measure: measureLabel,
                      per: t(`cost.usage.per.${step}`),
                      by: t(`cost.usage.noun.${noun}.by`),
                    })}
                    data={tabSeries}
                    slots={tabSlots}
                    palette={palette}
                    measure={measure}
                    currency={currency}
                    step={step}
                    mode={mode}
                    previous={previous}
                    onPick={(k) => {
                      const r = (data.main ?? []).find((x) => spec.key(x) === k);
                      pickRow(spec, r, k === OTHER_KEY);
                    }}
                  />
                </div>
              )}

              <div className="usage-table-wrap" ref={tableRef}>
                <table className="usage-table">
                  <thead>
                    <tr>
                      <th>{tab === "overview" ? t("cost.usage.noun.provider.label") : t(`cost.usage.noun.${noun}.label`)}</th>
                      <th className="num">{t("cost.usage.col.input")}</th>
                      <th className="num">{t("cost.usage.col.output")}</th>
                      <th className="num">{t("cost.usage.col.cache")}</th>
                      {hasAudio && <th className="num">{t("cost.usage.col.audio")}</th>}
                      {hasChars && <th className="num">{t("cost.usage.col.characters")}</th>}
                      {hasPieces && <th className="num">{t("cost.usage.col.pieces")}</th>}
                      <th className="num">{t("cost.usage.col.calls")}</th>
                      <th className="num">{t("cost.usage.col.cost")}</th>
                      <th className="num">{t("cost.usage.col.share")}</th>
                      {speed && (
                        <>
                          <th className="num" title={t("cost.usage.col.typicalTitle")}>
                            {t("cost.usage.col.typical")}
                          </th>
                          <th className="num" title={t("cost.usage.col.slowTitle")}>
                            {t("cost.usage.col.slow")}
                          </th>
                          <th className="num" title={t("cost.usage.col.firstTokenTitle")}>
                            {t("cost.usage.col.firstToken")}
                          </th>
                          <th className="num" title={t("cost.usage.col.tokensPerSecondTitle")}>
                            {t("cost.usage.col.tokensPerSecond")}
                          </th>
                        </>
                      )}
                      {hasBudgets && <th title={t("cost.usage.col.budgetTitle")}>{t("cost.usage.col.budget")}</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {tableRows.map((r) => (
                      <tr key={spec.key(r)} className="usage-row-pick" onClick={() => pickRow(spec, r)} tabIndex={0}
                        onKeyDown={(e) => {
                          if (e.key === "Enter") pickRow(spec, r);
                        }}>
                        <td>
                          <span className="usage-swatch" style={{ background: colorOf(palette, tabSlots, spec.key(r)) }} />
                          {spec.label(r, names, words)}
                        </td>
                        <td className="num">{formatMeasure(r.input_tokens, "tokens", undefined, nw)}</td>
                        <td className="num">{formatMeasure(r.output_tokens, "tokens", undefined, nw)}</td>
                        <td className="num">{formatMeasure(r.cache_creation_tokens + r.cache_read_tokens, "tokens", undefined, nw)}</td>
                        {hasAudio && (
                          <td className="num">
                            {(r.audio_seconds ?? 0) > 0 ? formatMeasure((r.audio_seconds ?? 0) / 60, "audio", undefined, nw) : "—"}
                          </td>
                        )}
                        {hasChars && (
                          <td className="num">{(r.input_chars ?? 0) > 0 ? formatMeasure(r.input_chars ?? 0, "chars", undefined, nw) : "—"}</td>
                        )}
                        {hasPieces && <td className="num">{(r.pieces ?? 0) > 0 ? nw.f.number(r.pieces ?? 0) : "—"}</td>}
                        <td className="num">
                          {nw.f.number(r.call_count)}
                          {r.unpriced_calls > 0 && (
                            <span className="usage-unpriced"> {t("cost.usage.unpricedCount", { count: r.unpriced_calls })}</span>
                          )}
                        </td>
                        <td className="num">{formatMeasure(r.cost, "cost", measure === "cost" ? currency : r.currency, nw)}</td>
                        <td className="num">{tableTotal > 0 ? sharePct(nw, measureOf(r, measure) / tableTotal) : "—"}</td>
                        {speed && <SpeedCells s={speed.get(r.model ?? "")} />}
                        {hasBudgets && (
                          <td>
                            <BudgetMeter b={budgetOf(r)} />
                          </td>
                        )}
                      </tr>
                    ))}
                  </tbody>
                </table>
                {tableRows.length === 0 && <div className="empty">{t("cost.usage.noUsage")}</div>}
              </div>
              {tab === "users" && <p className="usage-note">{t("cost.usage.usersNote")}</p>}
              {data.main.length > 0 && detailSince && (
                <p className="usage-note">{t("cost.usage.detailSince", { date: utcDateTime(nw, detailSince) })}</p>
              )}
                  </>
                )}
              </div>
            </div>
          )}
        </div>
      </Splitter>
    </div>
  );
}

// ItemDetail is one row of a report alone: its figures, its speed (models) or
// budget (users, tenants), and its use over time. Narrowing is here, where a
// click on the row used to do it: every report then shows only this row's calls.
function ItemDetail(props: {
  report: string;
  noun: Noun;
  label: string;
  row: UsageAggregate;
  share?: number;
  measure: Measure;
  measureLabel: string;
  currency: string;
  speed?: UsageSpeed;
  budget?: Budget;
  series?: ReturnType<typeof series>;
  slots: Map<string, number>;
  palette: ReturnType<typeof usePalette>;
  step: Step;
  mode: "lines" | "stacked";
  narrowed: boolean;
  onReport: () => void;
  onNarrow: () => void;
}) {
  const { row: r, measure, currency, speed: s } = props;
  const t = useCostT();
  const nw = useCostNumbers();
  const tokens = (n: number) => formatMeasure(n, "tokens", undefined, nw);
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("cost.usage.title") }, { label: props.report, onClick: props.onReport }, { label: props.label }]}
        actions={
          <button
            type="button"
            className="console-btn"
            onClick={props.onNarrow}
            disabled={props.narrowed}
            title={
              props.narrowed ? t(`cost.usage.noun.${props.noun}.narrowedTitle`) : t(`cost.usage.noun.${props.noun}.narrowTitle`)
            }
          >
            {t(`cost.usage.noun.${props.noun}.narrow`)}
          </button>
        }
      />
      <div className="console-detail-body usage-body">
        <MetaGrid
          rows={[
            [
              props.measureLabel,
              <span key="m">
                {formatMeasure(measureOf(r, measure), measure, measure === "cost" ? currency : r.currency, nw)}
                {props.share !== undefined && (
                  <span className="settings-muted"> {t("cost.usage.item.share", { share: sharePct(nw, props.share) })}</span>
                )}
              </span>,
            ],
            [t("cost.usage.item.cost"), measure === "cost" ? null : formatMeasure(r.cost, "cost", r.currency, nw)],
            [
              t("cost.usage.item.calls"),
              <span key="c">
                {nw.f.number(r.call_count)}
                {r.unpriced_calls > 0 && (
                  <span className="usage-unpriced"> {t("cost.usage.unpricedCount", { count: r.unpriced_calls })}</span>
                )}
              </span>,
            ],
            [t("cost.usage.col.input"), tokens(r.input_tokens)],
            [t("cost.usage.col.output"), tokens(r.output_tokens)],
            [t("cost.usage.col.cache"), tokens(r.cache_creation_tokens + r.cache_read_tokens)],
            [t("cost.usage.col.audio"), (r.audio_seconds ?? 0) > 0 ? formatMeasure((r.audio_seconds ?? 0) / 60, "audio", undefined, nw) : null],
            [t("cost.usage.col.characters"), (r.input_chars ?? 0) > 0 ? formatMeasure(r.input_chars ?? 0, "chars", undefined, nw) : null],
            [t("cost.usage.col.pieces"), (r.pieces ?? 0) > 0 ? nw.f.number(r.pieces ?? 0) : null],
            [
              t("cost.usage.col.typical"),
              s ? t("cost.usage.item.typical", { duration: formatMs(s.duration_p50_ms, nw), count: s.calls }) : null,
            ],
            [t("cost.usage.col.slow"), s ? formatMs(s.duration_p95_ms, nw) : null],
            [t("cost.usage.col.firstToken"), s?.ttft_p50_ms ? formatMs(s.ttft_p50_ms, nw) : null],
            [t("cost.usage.col.tokensPerSecond"), s?.output_tokens_per_s ? nw.f.number(Math.round(s.output_tokens_per_s)) : null],
            [t("cost.usage.item.budget"), props.budget ? <BudgetMeter key="b" b={props.budget} /> : null],
          ]}
        />
        {props.series ? (
          props.series.points.length > 0 ? (
            <TimeChart
              title={t("cost.usage.chart.perStep", { measure: props.measureLabel, per: t(`cost.usage.per.${props.step}`) })}
              data={props.series}
              slots={props.slots}
              palette={props.palette}
              measure={measure}
              currency={currency}
              step={props.step}
              mode={props.mode}
            />
          ) : (
            <p className="settings-muted">{t("cost.usage.item.noUseOverTime")}</p>
          )
        ) : (
          <p className="settings-muted">{t("cost.usage.loading")}</p>
        )}
      </div>
    </div>
  );
}

function SpeedCells({ s }: { s?: UsageSpeed }) {
  const t = useCostT();
  const nw = useCostNumbers();
  if (!s) {
    return (
      <>
        <td className="num">—</td>
        <td className="num">—</td>
        <td className="num">—</td>
        <td className="num">—</td>
      </>
    );
  }
  return (
    <>
      <td className="num" title={t("cost.usage.timedCalls", { count: s.calls })}>
        {formatMs(s.duration_p50_ms, nw)}
      </td>
      <td className="num">{formatMs(s.duration_p95_ms, nw)}</td>
      <td className="num">{formatMs(s.ttft_p50_ms ?? 0, nw)}</td>
      <td className="num">{s.output_tokens_per_s ? nw.f.number(Math.round(s.output_tokens_per_s)) : "—"}</td>
    </>
  );
}

// BudgetMeter draws month-to-date use against the hard limit (or the soft one
// when only that is set), the soft limit as a tick, and the month-end
// projection. Its state is written out, never carried by colour alone.
function BudgetMeter({ b }: { b?: Budget }) {
  const t = useCostT();
  const nw = useCostNumbers();
  if (!b) return <span className="usage-budget-none">{t("cost.usage.budget.none")}</span>;
  const cap = b.hard ?? b.soft ?? 0;
  const pct = cap > 0 ? Math.min(100, (b.used / cap) * 100) : 0;
  const state =
    b.hard != null && b.used >= b.hard
      ? t("cost.usage.budget.atHard")
      : b.soft != null && b.used >= b.soft
        ? t("cost.usage.budget.overSoft")
        : b.hard != null && b.projected >= b.hard
          ? t("cost.usage.budget.onCourse")
          : "";
  const level = b.hard != null && b.used >= b.hard ? "critical" : state ? "warning" : "ok";
  return (
    <div className={`usage-budget usage-budget-${level}`}>
      <div className="usage-budget-track" aria-hidden>
        <span className="usage-budget-fill" style={{ width: `${pct}%` }} />
        {b.soft != null && b.hard != null && b.hard > 0 && (
          <span className="usage-budget-soft" style={{ left: `${Math.min(100, (b.soft / b.hard) * 100)}%` }} />
        )}
      </div>
      <span className="usage-budget-text">
        {t("cost.usage.budget.used", { used: compact(b.used, nw), cap: compact(cap, nw) })}
        {b.projected > b.used && t("cost.usage.budget.projected", { projected: compact(b.projected, nw) })}
        {state && <strong> · {state}</strong>}
      </span>
    </div>
  );
}

function Figure(props: { label: string; value: string; delta?: number; warn?: boolean }) {
  const t = useCostT();
  const nw = useCostNumbers();
  return (
    <div className={"usage-stat" + (props.warn ? " usage-warn" : "")}>
      <span className="usage-stat-label">{props.label}</span>
      <span className="usage-stat-value">{props.value}</span>
      {props.delta !== undefined && (
        <span className="usage-stat-delta">
          {t("cost.usage.figure.delta", { arrow: props.delta >= 0 ? "▲" : "▼", share: nw.f.percent(Math.abs(props.delta), 0) })}
        </span>
      )}
    </div>
  );
}

function Overview(props: {
  data: NonNullable<Loaded["overview"]>;
  seriesRows: Rows;
  measure: Measure;
  measureLabel: string;
  currency: string;
  step: Step;
  mode: "lines" | "stacked";
  previous?: Array<number | undefined>;
  isAdmin: boolean;
  names: Map<string, string>;
  words: ReturnType<typeof dimWords>;
  palette: ReturnType<typeof usePalette>;
  cur: (r: Rows | undefined) => Rows;
  slotsFor: (dim: string, keys: string[]) => Map<string, number>;
  onPick: (s: DimSpec, r: UsageAggregate | undefined, other?: boolean) => void;
}) {
  const { data, measure, currency, palette, cur, slotsFor, onPick } = props;
  const t = useCostT();
  const nw = useCostNumbers();
  const provSeries = series(props.seriesRows, DIMS.provider, measure, undefined, props.words);
  const donut = (title: string, spec: DimSpec, rows: Rows, dim: string) => {
    const s = slices(cur(rows), spec, measure, props.names, props.words);
    const slots = slotsFor(dim, s.map((x) => x.key));
    return (
      <Donut
        key={dim}
        title={title}
        slices={s}
        slots={slots}
        palette={palette}
        measure={measure}
        currency={currency}
        size={140}
        pickVerb={dim === "overview:class" ? "filter" : "open"}
        onPick={(sl) => onPick(spec, sl.row, sl.other)}
      />
    );
  };
  const provSlots = slotsFor("overview:provider", [...provSeries.keys]);
  const topSpec = props.isAdmin ? DIMS.tenant : DIMS.user;
  const top = slices(cur(data.top), topSpec, measure, props.names, props.words).filter((s) => !s.other);
  return (
    <>
      <TimeChart
        title={t("cost.usage.chart.overTime", {
          measure: props.measureLabel,
          per: t(`cost.usage.per.${props.step}`),
          by: t("cost.usage.noun.provider.by"),
        })}
        data={provSeries}
        slots={provSlots}
        palette={palette}
        measure={measure}
        currency={currency}
        step={props.step}
        mode={props.mode}
        previous={props.previous}
        onPick={(k) => onPick(DIMS.provider, cur(data.provider).find((r) => DIMS.provider.key(r) === k), k === OTHER_KEY)}
      />
      <div className="usage-donut-grid">
        {donut(t("cost.usage.noun.model.by"), DIMS.model, data.model, "overview:model")}
        {donut(t("cost.usage.noun.provider.by"), DIMS.provider, data.provider, "overview:provider")}
        {donut(t("cost.usage.noun.modelTier.by"), DIMS.tier, data.tier, "overview:tier")}
        {donut(t("cost.usage.chart.byClass"), DIMS.class, data.class, "overview:class")}
      </div>
      {top.length > 0 && (
        <div className="usage-card">
          <div className="usage-card-title">{props.isAdmin ? t("cost.usage.largestTenants") : t("cost.usage.largestUsers")}</div>
          <ol className="usage-ranked">
            {top.map((s) => (
              <li key={s.key}>
                <button type="button" onClick={() => onPick(topSpec, s.row)}>
                  <span className="usage-ranked-label">{s.label}</span>
                  <span className="usage-ranked-bar" aria-hidden>
                    <span style={{ width: `${Math.max(2, s.share * 100)}%`, background: palette.series[0] }} />
                  </span>
                  <span className="usage-legend-value">{formatMeasure(s.value, measure, currency, nw)}</span>
                </button>
              </li>
            ))}
          </ol>
        </div>
      )}
    </>
  );
}

// sharePct writes a share to one decimal, as the table always has: "12.5%".
function sharePct(nw: ReturnType<typeof useCostNumbers>, fraction: number): string {
  return nw.f.number(fraction, { style: "percent", minimumFractionDigits: 1, maximumFractionDigits: 1 });
}

// utcDateTime writes the start of the per-call detail in UTC, as the buckets are.
function utcDateTime(nw: ReturnType<typeof useCostNumbers>, iso: string): string {
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  return `${dateTimeFormat(nw.f, { dateStyle: "medium", timeStyle: "short", timeZone: "UTC" }).format(d)} UTC`;
}
