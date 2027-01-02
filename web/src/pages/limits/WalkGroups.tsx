import { useEffect, useState, type FormEvent } from "react";
import { deleteWalkGroup, putWalkGroup, type WalkGroup } from "../../api";
import { DetailHeader, MetaGrid, TreeItem } from "../../components/console/parts";
import { useFormat } from "@loomcycle/i18n";
import { useCostT } from "../../i18n/cost";
import { parseMaxRunning, walkGroupKey } from "./model";

// The walk groups (RFC JR) of the Limits page: how many team walks of a group
// run at once, and how many run and wait now. Everyone who can open the page
// reads them; the server refuses a write that is not an operator's.

export type WalkGroupSelection = { kind: "group"; key: string } | { kind: "groups" } | { kind: "newGroup" };

export function WalkGroupTree({
  groups,
  expanded,
  onToggle,
  selection,
  onSelect,
}: {
  groups: WalkGroup[];
  expanded: boolean;
  onToggle: () => void;
  selection: { kind: string; key?: string } | null;
  onSelect: (s: WalkGroupSelection) => void;
}) {
  const t = useCostT();
  const f = useFormat();
  const sectionSelected = selection?.kind === "groups";
  return (
    <TreeItem
      depth={0}
      className="onto-section"
      expandable={groups.length > 0}
      expanded={expanded}
      onToggle={onToggle}
      selected={sectionSelected}
      onSelect={() => onSelect({ kind: "groups" })}
      tabbable={sectionSelected}
      name={t("cost.walkGroups.label")}
      title={t("cost.walkGroups.short")}
      count={
        <span className="etree-count" aria-label={t("cost.walkGroups.count", { count: groups.length })}>
          {groups.length}
        </span>
      }
    >
      {groups.map((g) => {
        const key = walkGroupKey(g);
        const isSel = selection?.kind === "group" && selection.key === key;
        const counts = { running: f.number(g.running), max: f.number(g.max_running), queued: f.number(g.queued) };
        return (
          <TreeItem
            key={key}
            depth={1}
            expandable={false}
            expanded={false}
            onToggle={() => {}}
            selected={isSel}
            onSelect={() => onSelect({ kind: "group", key })}
            tabbable={isSel}
            name={g.name}
            title={t("cost.walkGroups.rowTitle", { name: g.name, ...counts })}
            marks={
              <span className="etree-marks">
                {g.tenant && <span className="console-mark">{g.tenant}</span>}
                {g.queued > 0 && (
                  <span className="console-mark console-mark-warn">{t("cost.walkGroups.waiting", { count: g.queued })}</span>
                )}
              </span>
            }
            count={<span className="etree-count">{`${counts.running} / ${counts.max}`}</span>}
          />
        );
      })}
    </TreeItem>
  );
}

export function WalkGroupsAbout() {
  const t = useCostT();
  return (
    <p className="settings-help">
      {t.rich("cost.walkGroups.about", { field: <code>{'walk_limit: {"group": "…"}'}</code> })}
    </p>
  );
}

// WalkGroupDetail is one group: its walks now, and its number to edit.
export function WalkGroupDetail({
  group,
  onSelectSection,
  onChanged,
  onRemoved,
}: {
  group: WalkGroup;
  onSelectSection: () => void;
  onChanged: () => Promise<void>;
  onRemoved: () => Promise<void>;
}) {
  const t = useCostT();
  const f = useFormat();
  const [max, setMax] = useState(String(group.max_running));
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [saved, setSaved] = useState(false);
  useEffect(() => setMax(String(group.max_running)), [group.max_running]);

  const n = parseMaxRunning(max);
  const dirty = n !== group.max_running;

  const run = async (act: () => Promise<void>) => {
    setBusy(true);
    setErr("");
    setSaved(false);
    try {
      await act();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const save = (e?: FormEvent) => {
    e?.preventDefault();
    if (busy || !dirty) return;
    if (n === undefined) {
      setErr(t("cost.walkGroups.enterNumber"));
      return;
    }
    void run(async () => {
      await putWalkGroup({ name: group.name, max_running: n, tenant: group.tenant || undefined });
      setSaved(true);
      await onChanged();
    });
  };
  const remove = () => {
    if (!confirm(t("cost.walkGroups.confirmRemove", { name: group.name }))) return;
    void run(async () => {
      await deleteWalkGroup(group.name, group.tenant || undefined);
      await onRemoved();
    });
  };

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("cost.walkGroups.label"), onClick: onSelectSection }, { label: group.name }]}
        actions={
          <>
            <button type="button" className="console-primary" onClick={() => save()} disabled={busy || !dirty}>
              {busy ? "…" : t("cost.limits.save")}
            </button>
            <button type="button" className="danger" onClick={remove} disabled={busy}>
              {t("cost.limits.remove")}
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        {err && <div className="settings-error">{err}</div>}
        {saved && !dirty && <div className="settings-flash">{t("cost.limits.saved")}</div>}
        <MetaGrid
          rows={[
            [t("cost.limits.field.tenant"), <code key="t">{group.tenant || t("cost.limits.shared")}</code>],
            [t("cost.walkGroups.running"), f.number(group.running)],
            [t("cost.walkGroups.queued"), f.number(group.queued)],
            [t("cost.limits.field.updated"), group.updated_at ? f.dateTime(group.updated_at) : null],
            [t("cost.limits.field.updatedBy"), group.updated_by || null],
          ]}
        />
        <form className="limits-ceilings" onSubmit={save}>
          <label>
            <span>{t("cost.walkGroups.max")}</span>
            <input className="limits-num" type="number" min={1} max={1000} value={max} onChange={(e) => setMax(e.target.value)} disabled={busy} />
          </label>
        </form>
        <WalkGroupsAbout />
      </div>
    </div>
  );
}

export function AddWalkGroupForm({
  tenantFocus,
  isAdmin,
  onCancel,
  onSaved,
}: {
  tenantFocus: string;
  isAdmin: boolean;
  onCancel: () => void;
  onSaved: (g: WalkGroup) => Promise<void>;
}) {
  const t = useCostT();
  const [name, setName] = useState("");
  const [max, setMax] = useState("");
  const [tenant, setTenant] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const n = parseMaxRunning(max);
    if (!name.trim() || n === undefined) {
      setErr(t(name.trim() ? "cost.walkGroups.enterNumber" : "cost.walkGroups.nameRequired"));
      return;
    }
    setBusy(true);
    setErr("");
    try {
      await onSaved(await putWalkGroup({ name: name.trim(), max_running: n, tenant: tenant.trim() || tenantFocus || undefined }));
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
      setBusy(false);
    }
  };

  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("cost.walkGroups.label"), onClick: onCancel }, { label: t("cost.walkGroups.newCrumb") }]} />
      <form className="console-detail-body users-form" onSubmit={submit}>
        <label>
          <span>{t("cost.walkGroups.name")}</span>
          <input type="text" value={name} maxLength={128} onChange={(e) => setName(e.target.value)} autoComplete="off" spellCheck={false} />
        </label>
        <label>
          <span>{t("cost.walkGroups.max")}</span>
          <input type="number" min={1} max={1000} value={max} onChange={(e) => setMax(e.target.value)} />
        </label>
        {isAdmin && (
          <label>
            <span>{t("cost.limits.field.tenant")}</span>
            <input
              type="text"
              placeholder={tenantFocus ? t("cost.limits.tenantFocus", { tenant: tenantFocus }) : t("cost.limits.tenantId")}
              value={tenant}
              onChange={(e) => setTenant(e.target.value)}
            />
          </label>
        )}
        {err && <div className="settings-error">{err}</div>}
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy}>
            {busy ? "…" : t("cost.walkGroups.create")}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            {t("cost.limits.cancel")}
          </button>
        </div>
      </form>
    </div>
  );
}
