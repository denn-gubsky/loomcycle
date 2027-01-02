import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { LimitPutBody, TokenLimit, WalkGroup, deleteLimit, listLimits, listWalkGroups, putLimit } from "../api";
import { amountHint, fmtTokens, parseTokenAmount } from "../lib/tokenAmount";
import { ceilingText } from "./limits/model";
import { usePrincipal } from "../components/Layout";
import Splitter from "../components/Splitter";
import TenantCombobox from "../components/TenantCombobox";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { AddWalkGroupForm, WalkGroupDetail, WalkGroupTree, WalkGroupsAbout, type WalkGroupSelection } from "./limits/WalkGroups";
import { SCOPES, filterWalkGroups, groupLimits, limitKey, limitLabelWith, limitState, scopeOf, usedShare, walkGroupKey, type LimitScope } from "./limits/model";
import { useFormat } from "@loomcycle/i18n";
import { limitWords, useCostT, type CostT } from "../i18n/cost";

// LimitsView — GET/PUT/DELETE /v1/_limits (RFC AW Phase 1).
//
// Per-scope monthly token budgets: a soft ceiling (warn, the run continues) and
// a hard ceiling (this run finishes, the next is refused at admission) on a
// scope's calendar-month token total. Each budget shows live month-to-date `used`
// so an operator sets a ceiling against real consumption. Tenant-scoped by the
// API (RFC AS): a substrate:tenant operator manages only its own tenant + its
// users; an admin sees all rows and may focus one tenant via ?tenant=. The page
// is data-driven — no client-side role branch (the server scopes + gates).
//
// Laid out as the two-pane console of the other pages: the budgets on the left in
// sections by scope, each row its use against its ceiling; the selected budget on
// the right with its ceilings to edit, Save and Remove in its header; + New opens
// the add form there. A last section holds the walk groups (RFC JR), how many team
// walks of a group run at once: another kind of limit, with its own detail and form
// (limits/WalkGroups.tsx).

const SCOPE_IDS = ["operator", "tenant", "user"] as const;
type Scope = (typeof SCOPE_IDS)[number];

// TokenAmountInput is the soft/hard ceiling editor: a text field (not type=number,
// which rejects letters) that accepts a plain integer OR a shorthand — 500K, 5M,
// 2G — and shows the exact value it resolves to as live feedback. parseTokenAmount
// does the recognition on save; this only renders the input + the hint.
function TokenAmountInput({
  value,
  onChange,
  placeholder,
  disabled,
}: {
  value: string;
  onChange: (v: string) => void;
  placeholder?: string;
  disabled?: boolean;
}) {
  const t = useCostT();
  const f = useFormat();
  const hint = amountHint(value, f);
  return (
    <div className="limits-amount">
      <input
        className="limits-num"
        type="text"
        inputMode="text"
        autoComplete="off"
        spellCheck={false}
        placeholder={placeholder}
        title={t("cost.limits.amountTitle")}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        disabled={disabled}
      />
      {hint && (
        <span className={"limits-amount-hint" + (hint.invalid ? " invalid" : "")}>
          {hint.invalid ? t("cost.limits.notANumber") : hint.text}
        </span>
      )}
    </div>
  );
}

// useLimitLabel is limitLabel in the page's words.
function useLimitLabel(): (r: TokenLimit) => string {
  const t = useCostT();
  return useMemo(() => limitLabelWith(limitWords(t)), [t]);
}

const scopeLabel = (t: CostT, id: LimitScope) => t(`cost.limits.scope.${id}.label`);
const scopeAbout = (t: CostT, id: LimitScope) => t(`cost.limits.scope.${id}.about`);
// scopeValue names one budget's scope; a scope the page does not know (a newer
// server's) shows as it came.
const scopeValue = (t: CostT, scope: string) =>
  (SCOPE_IDS as readonly string[]).includes(scope) ? t(`cost.limits.scopeValue.${scope as Scope}`) : scope;

type Selection = { kind: "limit"; key: string } | { kind: "scope"; id: LimitScope } | { kind: "new"; scope?: LimitScope } | WalkGroupSelection | null;

export default function LimitsView() {
  const [rows, setRows] = useState<TokenLimit[] | null>(null);
  const [walkGroups, setWalkGroups] = useState<WalkGroup[]>([]);
  const [groupsClosed, setGroupsClosed] = useState(false);
  const [err, setErr] = useState("");
  const [loading, setLoading] = useState(false);
  const [tenant, setTenant] = useState("");
  const [filter, setFilter] = useState("");
  const [closed, setClosed] = useState<ReadonlySet<LimitScope>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.limits.collapsed.tree");
  const [selection, setSelection] = useState<Selection>(null);
  // Only an admin can list tenants (and only an admin's ?tenant= is honoured), so
  // only an admin gets the drop-down; anyone else keeps the plain input. A null
  // principal is open mode, which is admin-equivalent.
  const principal = usePrincipal();
  const isAdmin = !principal || principal.is_admin;
  const t = useCostT();
  const f = useFormat();
  const limitLabel = useLimitLabel();

  const fetchLimits = useCallback(async (focus?: string) => {
    setLoading(true);
    setErr("");
    const t = (focus ?? "").trim() || undefined;
    // Two lists: one that cannot be read does not hide the other.
    const failed = (e: unknown) => setErr(e instanceof Error ? e.message : String(e));
    await Promise.all([
      listLimits(t).then((r) => setRows(r.limits ?? []), failed),
      listWalkGroups(t).then((r) => setWalkGroups(r.groups ?? []), failed),
    ]);
    setLoading(false);
  }, []);

  // Read on mount; later reads are driven by reload or a picked tenant, so a
  // half-typed focus doesn't spam the endpoint.
  useEffect(() => {
    void fetchLimits("");
  }, [fetchLimits]);
  const reload = () => fetchLimits(tenant);

  const groups = useMemo(() => groupLimits(rows ?? [], filter), [rows, filter]);
  const shownGroups = useMemo(() => filterWalkGroups(walkGroups, filter), [walkGroups, filter]);
  const filtering = filter.trim() !== "";
  const selectedGroup = selection?.kind === "group" ? walkGroups.find((g) => walkGroupKey(g) === selection.key) : undefined;
  const inGroups = selection?.kind === "group" || selection?.kind === "groups" || selection?.kind === "newGroup";
  const selected = selection?.kind === "limit" ? (rows ?? []).find((r) => limitKey(r) === selection.key) : undefined;

  // Open on the first budget.
  useEffect(() => {
    if (selection || !rows || rows.length === 0) return;
    const first = SCOPES.flatMap((s) => groups[s.id])[0];
    if (first) setSelection({ kind: "limit", key: limitKey(first) });
  }, [rows, groups, selection]);

  const toggle = (id: LimitScope) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  const total = (rows ?? []).length;
  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">{t("cost.limits.count", { count: total })}</span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void reload()}
            disabled={loading}
            title={t("cost.limits.reload")}
            aria-label={t("cost.limits.reload")}
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() =>
              setSelection(
                inGroups
                  ? { kind: "newGroup" }
                  : { kind: "new", scope: selection?.kind === "scope" ? selection.id : selected ? scopeOf(selected) : undefined },
              )
            }
            title={inGroups ? t("cost.walkGroups.newTitle") : t("cost.limits.newTitle")}
          >
            {t("cost.limits.new")}
          </button>
          <CollapseButton label={t("cost.limits.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("cost.limits.filterPlaceholder")}
          aria-label={t("cost.limits.filterAria")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("cost.limits.treeAria")} onKeyDown={treeKeyDown}>
          {SCOPES.map((sec) => {
            const list = groups[sec.id];
            if (list.length === 0) return null;
            const scopeSelected = selection?.kind === "scope" && selection.id === sec.id;
            return (
              <TreeItem
                key={sec.id}
                depth={0}
                className="onto-section"
                expandable
                expanded={filtering || !closed.has(sec.id)}
                onToggle={() => toggle(sec.id)}
                selected={scopeSelected}
                onSelect={() => setSelection({ kind: "scope", id: sec.id })}
                tabbable={scopeSelected}
                name={scopeLabel(t, sec.id)}
                title={scopeAbout(t, sec.id)}
                count={
                  <span className="etree-count" aria-label={t("cost.limits.count", { count: list.length })}>
                    {list.length}
                  </span>
                }
              >
                {list.map((r) => {
                  const key = limitKey(r);
                  const st = limitState(r);
                  const cap = r.hard_limit ?? r.soft_limit;
                  const isSel = selection?.kind === "limit" && selection.key === key;
                  return (
                    <TreeItem
                      key={key}
                      depth={1}
                      expandable={false}
                      expanded={false}
                      onToggle={() => {}}
                      selected={isSel}
                      onSelect={() => setSelection({ kind: "limit", key })}
                      tabbable={isSel}
                      name={limitLabel(r)}
                      title={
                        cap != null
                          ? t("cost.limits.rowTitleOf", { label: limitLabel(r), used: fmtTokens(r.used, f), cap: fmtTokens(cap, f) })
                          : t("cost.limits.rowTitle", { label: limitLabel(r), used: fmtTokens(r.used, f) })
                      }
                      marks={
                        <span className="etree-marks">
                          {r.scope === "user" && r.tenant_id && <span className="console-mark">{r.tenant_id}</span>}
                          {st === "hard" && <span className="console-mark limits-mark-hard">{t("cost.limits.overHard")}</span>}
                          {st === "soft" && <span className="console-mark console-mark-warn">{t("cost.limits.overSoft")}</span>}
                        </span>
                      }
                      count={
                        <span className="etree-count">
                          {fmtTokens(r.used, f)}
                          {cap != null ? ` / ${fmtTokens(cap, f)}` : ""}
                        </span>
                      }
                    />
                  );
                })}
              </TreeItem>
            );
          })}
          {rows && (!filtering || shownGroups.length > 0) && (
            <WalkGroupTree
              groups={shownGroups}
              expanded={filtering || !groupsClosed}
              onToggle={() => setGroupsClosed((c) => !c)}
              selection={selection}
              onSelect={setSelection}
            />
          )}
        </ul>
        {rows && total === 0 && <p className="console-tree-note">{t("cost.limits.none")}</p>}
        {filtering && total + walkGroups.length > 0 && shownGroups.length === 0 && SCOPES.every((s) => groups[s.id].length === 0) && (
          <p className="console-tree-note" role="status">
            {t("cost.limits.noMatch")}
          </p>
        )}
      </div>
    </div>
  );

  let detail;
  if (selection?.kind === "new") {
    detail = (
      <AddLimitForm
        key={selection.scope ?? ""}
        initialScope={selection.scope}
        tenantFocus={tenant.trim()}
        onCancel={() => setSelection(null)}
        onSaved={async (body) => {
          await reload();
          setSelection({ kind: "limit", key: limitKey({ tenant_id: body.tenant_id, scope: body.scope, scope_id: body.scope_id }) });
        }}
      />
    );
  } else if (selection?.kind === "newGroup") {
    detail = (
      <AddWalkGroupForm
        tenantFocus={tenant.trim()}
        isAdmin={isAdmin}
        onCancel={() => setSelection({ kind: "groups" })}
        onSaved={async (g) => {
          await reload();
          setSelection({ kind: "group", key: walkGroupKey(g) });
        }}
      />
    );
  } else if (selectedGroup) {
    detail = (
      <WalkGroupDetail
        key={walkGroupKey(selectedGroup)}
        group={selectedGroup}
        onSelectSection={() => setSelection({ kind: "groups" })}
        onChanged={reload}
        onRemoved={async () => {
          setSelection({ kind: "groups" });
          await reload();
        }}
      />
    );
  } else if (inGroups) {
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={[{ label: t("cost.limits.title"), onClick: () => setSelection(null) }, { label: t("cost.walkGroups.label") }]}
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "newGroup" })}>
              {t("cost.walkGroups.new")}
            </button>
          }
        />
        <div className="console-detail-body">
          <WalkGroupsAbout />
        </div>
      </div>
    );
  } else if (selected) {
    detail = (
      <LimitDetail
        key={limitKey(selected)}
        row={selected}
        onSelectScope={() => setSelection({ kind: "scope", id: scopeOf(selected) })}
        onChanged={reload}
        onRemoved={async () => {
          setSelection({ kind: "scope", id: scopeOf(selected) });
          await reload();
        }}
      />
    );
  } else {
    const sec = selection?.kind === "scope" ? SCOPES.find((s) => s.id === selection.id) : undefined;
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={
            sec
              ? [{ label: t("cost.limits.title"), onClick: () => setSelection(null) }, { label: scopeLabel(t, sec.id) }]
              : [{ label: t("cost.limits.title") }]
          }
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new", scope: sec?.id })}>
              {t("cost.limits.newBudget")}
            </button>
          }
        />
        <div className="console-detail-body">
          {sec && <p className="settings-help">{scopeAbout(t, sec.id)}</p>}
          <LimitsAbout />
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("cost.limits.title")}</h2>
        <span className="settings-muted">{t("cost.limits.subtitle")}</span>
        {isAdmin && (
          <label className="limits-tenant">
            {t("cost.limits.tenant")}
            <TenantCombobox
              value={tenant}
              onChange={setTenant}
              onPick={(t) => {
                setTenant(t);
                setSelection(null);
                void fetchLimits(t);
              }}
              enabled={isAdmin}
              placeholder={t("cost.limits.tenantAll")}
            />
          </label>
        )}
      </div>
      {err && <div className="settings-error">{err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={420}
        storageKey="loomcycle.split.limits"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("cost.limits.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function LimitsAbout() {
  const t = useCostT();
  const f = useFormat();
  return (
    <p className="settings-help">
      {t.rich("cost.limits.about", {
        soft: <code>{"soft"}</code>,
        hard: <code>{"hard"}</code>,
        k: <code>{"K"}</code>,
        m: <code>{"M"}</code>,
        g: <code>{"G"}</code>,
        example: <code>{"5M"}</code>,
        value: f.number(5_000_000),
      })}
    </p>
  );
}

// LimitDetail is one budget: its scope and use, with a bar against its ceilings,
// and its soft and hard ceilings to edit; Save upserts, Remove deletes (→
// unlimited).
function LimitDetail({
  row,
  onSelectScope,
  onChanged,
  onRemoved,
}: {
  row: TokenLimit;
  onSelectScope: () => void;
  onChanged: () => Promise<void>;
  onRemoved: () => Promise<void>;
}) {
  const [soft, setSoft] = useState<string>(ceilingText(row.soft_limit));
  const [hard, setHard] = useState<string>(ceilingText(row.hard_limit));
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [saved, setSaved] = useState(false);
  const t = useCostT();
  const f = useFormat();
  const limitLabel = useLimitLabel();

  // Re-sync the drafts when the persisted row changes under us (a refresh after
  // this or another operator's write). Keyed on the values, not the object.
  useEffect(() => {
    setSoft(ceilingText(row.soft_limit));
    setHard(ceilingText(row.hard_limit));
  }, [row.soft_limit, row.hard_limit]);

  // Changed when a field reads a different amount than the stored one: "5M" and
  // "5000000" are the same ceiling.
  // An unset ceiling may come back absent rather than null.
  const dirty = parseTokenAmount(soft) !== (row.soft_limit ?? null) || parseTokenAmount(hard) !== (row.hard_limit ?? null);

  const save = async () => {
    // undefined = a non-empty entry that didn't parse (a typo); null = unset.
    const softV = parseTokenAmount(soft);
    const hardV = parseTokenAmount(hard);
    if (softV === undefined || hardV === undefined) {
      setErr(t("cost.limits.enterAmount"));
      return;
    }
    setBusy(true);
    setErr("");
    setSaved(false);
    try {
      const body: LimitPutBody = { scope: row.scope, soft_limit: softV, hard_limit: hardV };
      // tenant_id addresses the row's tenant (admin); harmlessly ignored for a
      // scoped operator (its own tenant is stamped server-side).
      if (row.tenant_id) body.tenant_id = row.tenant_id;
      // scope_id carries the user subject only; tenant/operator rows have "".
      if (row.scope === "user" && row.scope_id) body.scope_id = row.scope_id;
      await putLimit(body);
      setSaved(true);
      await onChanged();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const remove = async () => {
    if (!confirm(t("cost.limits.confirmRemove", { scope: scopeValue(t, row.scope), label: limitLabel(row) }))) return;
    setBusy(true);
    setErr("");
    try {
      await deleteLimit(row.scope, row.scope === "user" ? row.scope_id : undefined, row.tenant_id || undefined);
      await onRemoved();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
      setBusy(false);
    }
  };

  const st = limitState(row);
  const share = usedShare(row);
  const sec = SCOPES.find((s) => s.id === scopeOf(row))!;
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: scopeLabel(t, sec.id), onClick: onSelectScope }, { label: limitLabel(row) }]}
        actions={
          <>
            <button type="button" className="console-primary" onClick={() => void save()} disabled={busy || !dirty}>
              {busy ? "…" : t("cost.limits.save")}
            </button>
            <button type="button" className="danger" onClick={() => void remove()} disabled={busy}>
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
            [t("cost.limits.field.scope"), scopeValue(t, row.scope)],
            [t("cost.limits.field.tenant"), row.scope === "operator" ? null : <code key="t">{row.tenant_id || t("cost.limits.shared")}</code>],
            [t("cost.limits.field.user"), row.scope === "user" ? <code key="u">{row.scope_id}</code> : null],
            [t("cost.limits.field.used"), fmtTokens(row.used, f)],
            [
              t("cost.limits.field.state"),
              st === "hard" ? (
                <span key="s" className="status-pill acl-pill-deny">{t("cost.limits.state.hard")}</span>
              ) : st === "soft" ? (
                <span key="s" className="status-pill status-warn">{t("cost.limits.state.soft")}</span>
              ) : st === "none" ? (
                t("cost.limits.state.none")
              ) : (
                <span key="s" className="status-pill status-ok">{t("cost.limits.state.ok")}</span>
              ),
            ],
            [t("cost.limits.field.updated"), row.updated_at ? f.dateTime(row.updated_at) : null],
            [t("cost.limits.field.updatedBy"), row.updated_by ?? null],
          ]}
        />
        {share != null && (
          <div
            className={`limits-bar limits-bar-${st}`}
            role="meter"
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={Math.round(share * 100)}
            aria-label={t("cost.limits.meterAria")}
          >
            <span style={{ width: `${share * 100}%` }} />
          </div>
        )}
        <div className="console-section-label">{t("cost.limits.ceilings")}</div>
        <div className="limits-ceilings">
          <label>
            <span>{t("cost.limits.soft")}</span>
            <TokenAmountInput value={soft} onChange={setSoft} placeholder={t("cost.limits.unlimited")} disabled={busy} />
          </label>
          <label>
            <span>{t("cost.limits.hard")}</span>
            <TokenAmountInput value={hard} onChange={setHard} placeholder={t("cost.limits.unlimited")} disabled={busy} />
          </label>
        </div>
        <LimitsAbout />
      </div>
    </div>
  );
}

// AddLimitForm sets a new budget. Scope drives which id fields apply:
//   operator — global, no ids;
//   tenant   — tenant_id names the tenant (scope_id must be empty);
//   user     — scope_id is the subject, tenant_id names its tenant.
// A tenant operator may leave tenant_id blank (stamped from its identity).
function AddLimitForm({
  initialScope,
  tenantFocus,
  onCancel,
  onSaved,
}: {
  initialScope?: LimitScope;
  tenantFocus: string;
  onCancel: () => void;
  onSaved: (body: LimitPutBody) => Promise<void>;
}) {
  const [scope, setScope] = useState<Scope>(initialScope ?? "tenant");
  const [tenantId, setTenantId] = useState("");
  const [scopeId, setScopeId] = useState("");
  const [soft, setSoft] = useState("");
  const [hard, setHard] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const t = useCostT();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    // undefined = a non-empty entry that didn't parse (a typo); null = unset.
    const softV = parseTokenAmount(soft);
    const hardV = parseTokenAmount(hard);
    if (softV === undefined || hardV === undefined) {
      setErr(t("cost.limits.enterAmount"));
      return;
    }
    setBusy(true);
    setErr("");
    try {
      const body: LimitPutBody = { scope, soft_limit: softV, hard_limit: hardV };
      if (scope !== "operator") {
        // Fall back to the admin tenant focus when the field is blank.
        const t = tenantId.trim() || tenantFocus;
        if (t) body.tenant_id = t;
      }
      if (scope === "user") {
        if (!scopeId.trim()) {
          setErr(t("cost.limits.userRequired"));
          setBusy(false);
          return;
        }
        body.scope_id = scopeId.trim();
      }
      await putLimit(body);
      await onSaved(body);
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("cost.limits.title"), onClick: onCancel }, { label: t("cost.limits.newCrumb") }]} />
      <form className="console-detail-body users-form" onSubmit={submit}>
        <label>
          <span>{t("cost.limits.field.scope")}</span>
          <select value={scope} onChange={(e) => setScope(e.target.value as Scope)}>
            {SCOPE_IDS.map((s) => (
              <option key={s} value={s}>
                {scopeValue(t, s)}
              </option>
            ))}
          </select>
        </label>
        {scope !== "operator" && (
          <label>
            <span>{t("cost.limits.field.tenant")}</span>
            <input
              type="text"
              placeholder={tenantFocus ? t("cost.limits.tenantFocus", { tenant: tenantFocus }) : t("cost.limits.tenantId")}
              value={tenantId}
              onChange={(e) => setTenantId(e.target.value)}
              title={t("cost.limits.tenantTitle")}
            />
          </label>
        )}
        {scope === "user" && (
          <label>
            <span>{t("cost.limits.userSubject")}</span>
            <input type="text" value={scopeId} onChange={(e) => setScopeId(e.target.value)} />
          </label>
        )}
        <label>
          <span>{t("cost.limits.soft")}</span>
          <TokenAmountInput value={soft} onChange={setSoft} placeholder={t("cost.limits.unlimited")} disabled={busy} />
        </label>
        <label>
          <span>{t("cost.limits.hard")}</span>
          <TokenAmountInput value={hard} onChange={setHard} placeholder={t("cost.limits.unlimited")} disabled={busy} />
        </label>
        {err && <div className="settings-error">{err}</div>}
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy}>
            {busy ? "…" : t("cost.limits.setBudget")}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            {t("cost.limits.cancel")}
          </button>
        </div>
      </form>
    </div>
  );
}
