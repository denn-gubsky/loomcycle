import { type FormEvent, useCallback, useEffect, useState } from "react";
import { type MemoryOrphanReport, repairTenantMemory } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import {
  distinctScopeIds,
  groupLabel,
  movable,
  type RepairTarget,
  selectionOf,
  targetKey,
} from "./maintenance/model";
import { useFormat } from "@loomcycle/i18n";
import { useSystemT } from "../i18n/system";

// MaintenanceView (/maintenance) re-stamps memory rows stranded at the legacy ""
// tenant, as the two-pane console of the other pages: the stranded rows by
// (scope, scope_id) on the left, counted against the tenant chosen in the
// toolbar; the selection on the right, with what an apply would move.
//
// RFC BL added tenant_id to the memory table without backfilling pre-existing
// rows, so anything written before that upgrade is unreadable from a
// tenant-scoped session. It presents as corruption rather than as an access
// problem: Document keeps chunk BODIES there but chunk STRUCTURE in SQL Memory,
// which is not partitioned the same way, so an affected document still lists,
// still opens, and still exports as a full heading tree with empty sections.
//
// This lives in the UI because the deployments most likely to be affected are
// appliance-style ones with no shell — the alternative is hand-writing a
// collision-aware UPDATE against a live database.

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

interface Discovery {
  orphaned: number;
  candidates: string[];
}

interface Applied {
  tenant: string;
  label: string;
  moved: number;
}

export default function MaintenanceView() {
  const t = useSystemT();
  const fmt = useFormat();
  const [discovery, setDiscovery] = useState<Discovery | null>(null);
  // Deliberately NOT prefilled from the principal, nor remembered. A legacy or
  // open-mode token reports tenant "default", which holds none of the stranded
  // rows: prefilling it would put a plausible-but-wrong destination one click
  // from Apply. The tenantless discovery call reports the real candidates.
  const [tenantInput, setTenantInput] = useState("");
  const [tenant, setTenant] = useState("");
  const [report, setReport] = useState<MemoryOrphanReport | null>(null);
  const [target, setTarget] = useState<RepairTarget>({ kind: "all" });
  const [applied, setApplied] = useState<Applied | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.maintenance.collapsed.tree");

  // Discovery: what is stranded, and which tenants could own it. Cannot write.
  const discover = useCallback(async () => {
    try {
      const r = await repairTenantMemory("", true);
      setDiscovery({ orphaned: r.orphaned, candidates: r.candidate_tenants ?? [] });
      setErr(null);
    } catch (e) {
      setErr(errText(e));
    }
  }, []);

  // The scan against a tenant: the groups, and the collisions with that tenant's rows.
  const scan = useCallback(async (tn: string) => {
    if (!tn) return;
    try {
      setReport(await repairTenantMemory(tn, true));
      setErr(null);
    } catch (e) {
      setReport(null);
      setErr(errText(e));
    }
  }, []);

  useEffect(() => {
    void discover();
  }, [discover]);

  useEffect(() => {
    setReport(null);
    setTarget({ kind: "all" });
    void scan(tenant);
  }, [tenant, scan]);

  const choose = (v: string) => {
    setTenantInput(v);
    // A listed tenant is chosen at once; a typed one when the form is submitted.
    if (discovery?.candidates.includes(v)) setTenant(v);
  };

  const submit = (e: FormEvent) => {
    e.preventDefault();
    const v = tenantInput.trim();
    if (v === tenant) void scan(v);
    else setTenant(v);
  };

  const reload = () => {
    void discover();
    void scan(tenant);
  };

  const groups = report?.groups ?? [];
  const selected = report ? selectionOf(report, target) : null;
  // A group that went (moved, or written meanwhile) falls back to every row.
  useEffect(() => {
    if (report && !selected) setTarget({ kind: "all" });
  }, [report, selected]);

  const apply = async () => {
    if (busy || !report || !selected) return;
    const n = movable(selected.rows, selected.collisions);
    const label =
      target.kind === "all" ? t("system.maintenance.everyRow") : groupLabel({ scope: target.scope, scope_id: target.scopeId });
    if (!confirm(t("system.maintenance.confirm", { count: n, label, tenant })))
      return;
    setBusy(true);
    try {
      const r = await repairTenantMemory(tenant, false, selected.scopeIds);
      setApplied({ tenant, label, moved: r.moved });
      setErr(null);
      await Promise.all([discover(), scan(tenant)]);
    } catch (e) {
      setErr(errText(e));
    } finally {
      setBusy(false);
    }
  };

  const selKey = targetKey(target);
  const nothing = discovery?.orphaned === 0;

  const tree = (
    <div className="console-pane">
      <form className="console-toolbar" onSubmit={submit}>
        <input
          className="maintenance-tenant"
          list="maintenance-tenants"
          value={tenantInput}
          onChange={(e) => choose(e.target.value)}
          placeholder={t("system.maintenance.targetPlaceholder")}
          aria-label={t("system.maintenance.targetLabel")}
          title={t("system.maintenance.targetTitle")}
          disabled={nothing}
        />
        <datalist id="maintenance-tenants">
          {(discovery?.candidates ?? []).map((c) => (
            <option key={c} value={c} />
          ))}
        </datalist>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={reload} title={t("system.maintenance.scanAgain")}
            aria-label={t("system.maintenance.scanAgain")}
          >
            ↻
          </button>
          <CollapseButton label={t("system.maintenance.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </form>
      <div className="console-tree-box">
        {discovery === null ? (
          <p className="console-tree-note">{t("system.maintenance.scanning")}</p>
        ) : nothing ? (
          <p className="console-tree-note">{t("system.maintenance.nothing")}</p>
        ) : !tenant ? (
          <p className="console-tree-note">{t("system.maintenance.chooseTenant", { count: discovery.orphaned })}</p>
        ) : report === null ? (
          <p className="console-tree-note">{t("system.maintenance.scanning")}</p>
        ) : (
          <ul className="etree" role="tree" aria-label={t("system.maintenance.treeLabel")} onKeyDown={treeKeyDown}>
            <TreeItem
              depth={0}
              expandable={false}
              expanded={false}
              onToggle={() => {}}
              selected={selKey === "all"}
              onSelect={() => setTarget({ kind: "all" })}
              tabbable={selKey === "all"}
              name={t("system.maintenance.allRows")}
              marks={<CollisionMark n={report.collisions} />}
              count={<span className="etree-count">{fmt.number(report.orphaned)}</span>}
            />
            {groups.map((g) => {
              const k = targetKey({ kind: "group", scope: g.scope, scopeId: g.scope_id });
              return (
                <TreeItem
                  key={k}
                  depth={1}
                  expandable={false}
                  expanded={false}
                  onToggle={() => {}}
                  selected={selKey === k}
                  onSelect={() => setTarget({ kind: "group", scope: g.scope, scopeId: g.scope_id })}
                  tabbable={selKey === k}
                  name={groupLabel(g)}
                  marks={<CollisionMark n={g.collisions} />}
                  count={<span className="etree-count">{fmt.number(g.rows)}</span>}
                />
              );
            })}
          </ul>
        )}
      </div>
      {report && report.skipped_global > 0 && (
        <div className="console-pager">
          <span className="console-tree-count" title={t("system.maintenance.globalTitle")}>
            {t("system.maintenance.globalStay", { count: report.skipped_global })}
          </span>
        </div>
      )}
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.maintenance.title")}</h2>
        <span className="settings-muted">{t("system.maintenance.subtitle")}</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={420}
        storageKey="loomcycle.split.maintenance"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("system.maintenance.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          <div className="console-detail">
            {report && selected && tenant ? (
              <>
                <DetailHeader
                  crumbs={[
                    {
                      label: t("system.maintenance.title"),
                      onClick: target.kind === "all" ? undefined : () => setTarget({ kind: "all" }),
                    },
                    {
                      label:
                        target.kind === "all"
                          ? t("system.maintenance.allRows")
                          : groupLabel({ scope: target.scope, scope_id: target.scopeId }),
                    },
                  ]}
                  actions={
                    <button
                      type="button"
                      className="console-btn console-primary"
                      onClick={() => void apply()}
                      disabled={busy || movable(selected.rows, selected.collisions) === 0}
                      title={t("system.maintenance.applyTitle", { tenant })}
                    >
                      {busy ? t("system.maintenance.moving") : t("system.maintenance.apply")}
                    </button>
                  }
                />
                <div className="console-detail-body">
                  <MetaGrid
                    rows={[
                      [t("system.maintenance.meta.target"), <code key="t">{tenant}</code>],
                      [t("system.maintenance.meta.rows"), fmt.number(selected.rows)],
                      [t("system.maintenance.meta.collisions"), fmt.number(selected.collisions)],
                      [
                        t("system.maintenance.meta.wouldMove"),
                        t("system.maintenance.wouldMove", { count: movable(selected.rows, selected.collisions), tenant }),
                      ],
                      [
                        t("system.maintenance.meta.alsoMoves"),
                        selected.alsoMoves.length > 0 ? selected.alsoMoves.map((g) => `${groupLabel(g)} (${g.rows})`).join(", ") : null,
                      ],
                      [
                        t("system.maintenance.meta.lastApply"),
                        applied
                          ? t("system.maintenance.lastApply", { count: applied.moved, label: applied.label, tenant: applied.tenant })
                          : null,
                      ],
                    ]}
                  />
                  {selected.alsoMoves.length > 0 && (
                    <div className="settings-warning">
                      {t.rich("system.maintenance.alsoMovesWarning", { scopeId: <code>{selected.scopeIds![0]}</code> })}
                    </div>
                  )}
                  {target.kind === "all" && distinctScopeIds(groups) > 1 && (
                    <div className="settings-warning">
                      {t.rich("system.maintenance.manyScopeIds", {
                        count: distinctScopeIds(groups),
                        tenant: <code>{tenant}</code>,
                      })}
                    </div>
                  )}
                  {selected.collisions > 0 && (
                    <p className="settings-help">
                      {t.rich("system.maintenance.collisionHelp", { tenant: <code>{tenant}</code> })}
                    </p>
                  )}
                  <div className="console-section-label">{t("system.maintenance.whyLabel")}</div>
                  <MaintenanceAbout />
                </div>
              </>
            ) : (
              <>
                <DetailHeader crumbs={[{ label: t("system.maintenance.title") }]} />
                <div className="console-detail-body">
                  <MetaGrid
                    rows={[
                      [
                        t("system.maintenance.meta.stranded"),
                        discovery ? t("system.maintenance.rowCount", { count: discovery.orphaned }) : null,
                      ],
                      [
                        t("system.maintenance.meta.candidates"),
                        discovery && discovery.candidates.length > 0 ? discovery.candidates.join(", ") : null,
                      ],
                      [
                        t("system.maintenance.meta.lastApply"),
                        applied
                          ? t("system.maintenance.lastApply", { count: applied.moved, label: applied.label, tenant: applied.tenant })
                          : null,
                      ],
                    ]}
                  />
                  <MaintenanceAbout />
                </div>
              </>
            )}
          </div>
        </div>
      </Splitter>
    </div>
  );
}

function CollisionMark({ n }: { n: number }) {
  const t = useSystemT();
  if (n <= 0) return null;
  return (
    <span className="etree-marks">
      <span className="console-mark console-mark-warn" title={t("system.maintenance.collisionTitle")}>
        {t("system.maintenance.collisionCount", { count: n })}
      </span>
    </span>
  );
}

function MaintenanceAbout() {
  const t = useSystemT();
  return <p className="settings-help">{t("system.maintenance.about")}</p>;
}
