import { type FormEvent, useCallback, useEffect, useState } from "react";
import { type MemoryOrphanReport, repairTenantMemory } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import {
  distinctScopeIds,
  groupLabel,
  movable,
  plural,
  type RepairTarget,
  selectionOf,
  targetKey,
} from "./maintenance/model";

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
  const scan = useCallback(async (t: string) => {
    if (!t) return;
    try {
      setReport(await repairTenantMemory(t, true));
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
    const label = target.kind === "all" ? "every stranded row" : groupLabel({ scope: target.scope, scope_id: target.scopeId });
    if (
      !confirm(
        `Move ${plural(n, "memory row")} (${label}) onto tenant "${tenant}"?\n\nCollisions and global rows are left in place. This rewrites the rows in place.`,
      )
    )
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
          placeholder="target tenant"
          aria-label="Target tenant"
          title="The tenant the stranded rows belong to; pick one that holds rows, or type one and press Enter"
          disabled={nothing}
        />
        <datalist id="maintenance-tenants">
          {(discovery?.candidates ?? []).map((c) => (
            <option key={c} value={c} />
          ))}
        </datalist>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={reload} title="Scan again" aria-label="Scan again">
            ↻
          </button>
          <CollapseButton label="group list" onClick={() => setTreeHidden(true)} />
        </div>
      </form>
      <div className="console-tree-box">
        {discovery === null ? (
          <p className="console-tree-note">scanning…</p>
        ) : nothing ? (
          <p className="console-tree-note">Nothing stranded: this deployment is not affected.</p>
        ) : !tenant ? (
          <p className="console-tree-note">
            {plural(discovery.orphaned, "row")} stranded. Choose the tenant they belong to: the rows are listed by scope,
            with what collides with that tenant&rsquo;s own.
          </p>
        ) : report === null ? (
          <p className="console-tree-note">scanning…</p>
        ) : (
          <ul className="etree" role="tree" aria-label="Stranded memory" onKeyDown={treeKeyDown}>
            <TreeItem
              depth={0}
              expandable={false}
              expanded={false}
              onToggle={() => {}}
              selected={selKey === "all"}
              onSelect={() => setTarget({ kind: "all" })}
              tabbable={selKey === "all"}
              name="all stranded rows"
              marks={<CollisionMark n={report.collisions} />}
              count={<span className="etree-count">{report.orphaned.toLocaleString()}</span>}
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
                  count={<span className="etree-count">{g.rows.toLocaleString()}</span>}
                />
              );
            })}
          </ul>
        )}
      </div>
      {report && report.skipped_global > 0 && (
        <div className="console-pager">
          <span className="console-tree-count" title="Global memory is shared by design, so the legacy tenant is its home">
            {plural(report.skipped_global, "global row")} stay in place
          </span>
        </div>
      )}
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Maintenance</h2>
        <span className="settings-muted">re-stamp memory rows stranded at the legacy tenant</span>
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
        leftRail={<PaneRail label="group list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          <div className="console-detail">
            {report && selected && tenant ? (
              <>
                <DetailHeader
                  crumbs={[
                    { label: "Maintenance", onClick: target.kind === "all" ? undefined : () => setTarget({ kind: "all" }) },
                    { label: target.kind === "all" ? "all stranded rows" : groupLabel({ scope: target.scope, scope_id: target.scopeId }) },
                  ]}
                  actions={
                    <button
                      type="button"
                      className="console-btn console-primary"
                      onClick={() => void apply()}
                      disabled={busy || movable(selected.rows, selected.collisions) === 0}
                      title={`Move these rows onto ${tenant}`}
                    >
                      {busy ? "moving…" : "Apply"}
                    </button>
                  }
                />
                <div className="console-detail-body">
                  <MetaGrid
                    rows={[
                      ["target", <code key="t">{tenant}</code>],
                      ["rows", selected.rows.toLocaleString()],
                      ["collisions", selected.collisions.toLocaleString()],
                      ["would move", `${plural(movable(selected.rows, selected.collisions), "row")} onto ${tenant}`],
                      [
                        "also moves",
                        selected.alsoMoves.length > 0 ? selected.alsoMoves.map((g) => `${groupLabel(g)} (${g.rows})`).join(", ") : null,
                      ],
                      [
                        "last apply",
                        applied ? `${plural(applied.moved, "row")} of ${applied.label} moved onto ${applied.tenant}` : null,
                      ],
                    ]}
                  />
                  {selected.alsoMoves.length > 0 && (
                    <div className="settings-warning">
                      The move is narrowed by scope_id, whatever the scope, so it also takes the other groups with scope_id{" "}
                      <code>{selected.scopeIds![0]}</code>.
                    </div>
                  )}
                  {target.kind === "all" && distinctScopeIds(groups) > 1 && (
                    <div className="settings-warning">
                      {plural(distinctScopeIds(groups), "scope_id")} are stranded. If they belong to different tenants,
                      applying here moves them all to <code>{tenant}</code>: the legacy partition records no owner. Select
                      a group to move only its rows.
                    </div>
                  )}
                  {selected.collisions > 0 && (
                    <p className="settings-help">
                      A collision means <code>{tenant}</code> already holds a row for the same scope, scope_id and key.
                      Those are never merged: which side should win depends on content the server cannot judge, and
                      overwriting would destroy live data. They stay where they are; inspect them directly.
                    </p>
                  )}
                  <div className="console-section-label">why rows are stranded</div>
                  <MaintenanceAbout />
                </div>
              </>
            ) : (
              <>
                <DetailHeader crumbs={[{ label: "Maintenance" }]} />
                <div className="console-detail-body">
                  <MetaGrid
                    rows={[
                      ["stranded", discovery ? plural(discovery.orphaned, "row") : null],
                      [
                        "candidates",
                        discovery && discovery.candidates.length > 0 ? discovery.candidates.join(", ") : null,
                      ],
                      [
                        "last apply",
                        applied ? `${plural(applied.moved, "row")} of ${applied.label} moved onto ${applied.tenant}` : null,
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
  if (n <= 0) return null;
  return (
    <span className="etree-marks">
      <span className="console-mark console-mark-warn" title="rows the target tenant already holds; never moved">
        {plural(n, "collision")}
      </span>
    </span>
  );
}

function MaintenanceAbout() {
  return (
    <p className="settings-help">
      Upgrading to v1.33.0 partitioned memory by tenant without moving the rows already in it, so anything written
      earlier is invisible to a tenant-scoped session: documents open with empty sections, and older agent memory reads
      as absent. Nothing was deleted. Choosing the tenant the rows belong to lists them by scope, and Apply re-stamps
      them onto it; collisions and global rows stay where they are.
    </p>
  );
}
