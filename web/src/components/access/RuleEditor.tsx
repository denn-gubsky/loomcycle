import { ArrowDown, ArrowUp, Plus, Trash2, X } from "lucide-react";
import {
  WEEKDAYS,
  buildSelector,
  catalogType,
  coversEveryInstance,
  emptySelector,
  everyInstanceOnly,
  everySelector,
  selectorShape,
  setActions,
  setResourceType,
  typeLevelActions,
  validateDraft,
  verbsFor,
  type AclCatalog,
  type ConditionDraft,
  type RuleDraft,
  type SelectorDraft,
  type TriState,
} from "../../lib/aclRules";
import { useAccessT, type AccessT } from "../../i18n/access";
import { dayLabel, effectLabel } from "./labels";

// RuleEditor is the structured editor for ONE rule. Every picker is fed by the
// catalog: the type list, the scope list of the chosen type, and the action
// checkboxes (only the verbs every chosen resource type has). Changing a
// resource's type resets its selector and drops actions the new set lacks, so
// the draft never holds a pair the catalog refuses. A resource whose type the
// rule's actions ask only of every instance (the run verbs, `read agent`) shows
// no selector picker: it is `<type>:*`, the only selector the server accepts.

function globHint(tr: AccessT, type: string): string | undefined {
  switch (type) {
    case "agent":
      return tr("access.acl.rule.ph.agent");
    case "tool":
      return tr("access.acl.rule.ph.tool");
    case "volume":
      return tr("access.acl.rule.ph.volume");
    case "mcp":
      return tr("access.acl.rule.ph.mcp");
    case "skill":
      return "support/**";
  }
  return undefined;
}

function namePlaceholder(tr: AccessT, cat: AclCatalog, s: SelectorDraft): string {
  const t = catalogType(cat, s.type);
  if (!t) return "";
  if (selectorShape(t) === "scoped")
    return t.separator === ":" ? tr("access.acl.rule.ph.pathGlob") : tr("access.acl.rule.ph.nameGlob");
  return globHint(tr, s.type) ?? tr("access.acl.rule.ph.default");
}

export function RuleEditor({
  catalog,
  draft,
  index,
  count,
  readOnly,
  onChange,
  onRemove,
  onMove,
}: {
  catalog: AclCatalog;
  draft: RuleDraft;
  index: number;
  count: number;
  readOnly?: boolean;
  onChange: (d: RuleDraft) => void;
  onRemove?: () => void;
  onMove?: (delta: -1 | 1) => void;
}) {
  const tr = useAccessT();
  const verbs = verbsFor(
    catalog,
    draft.resources.map((r) => r.type),
  );
  const errors = validateDraft(catalog, draft, tr);
  const setRes = (i: number, patch: Partial<SelectorDraft>) =>
    onChange({ ...draft, resources: draft.resources.map((r, j) => (j === i ? { ...r, ...patch } : r)) });
  const setWhen = (patch: Partial<ConditionDraft>) => onChange({ ...draft, when: { ...draft.when, ...patch } });
  const toggle = (list: string[], v: string) => (list.includes(v) ? list.filter((x) => x !== v) : [...list, v]);
  const toggleAction = (v: string) =>
    onChange(
      setActions(
        catalog,
        draft,
        verbs.filter((x) => (x === v ? !draft.actions.includes(v) : draft.actions.includes(x))),
      ),
    );
  // How many conditions are set, as the saved rule's `when` keys count them
  // (days, the window and tz are one `time` condition).
  const w = draft.when;
  const whenCount = [
    w.transport.length > 0,
    w.days.length > 0 || !!w.from || !!w.to || !!w.tz,
    w.interactive !== "",
    !!w.tier.trim(),
    !!w.userTier.trim(),
    !!w.sourceCidr.trim(),
    w.ownerIsSelf !== "",
    !!w.agent.trim(),
    w.depthMax.trim() !== "",
  ].filter(Boolean).length;

  return (
    <fieldset className={"acl-rule acl-rule-" + draft.effect} disabled={readOnly}>
      <div className="acl-rule-head">
        <span className="acl-rule-index">{tr("access.acl.rule.index", { index: String(index) })}</span>
        <select
          aria-label={tr("access.acl.rule.effect")}
          value={draft.effect}
          onChange={(e) => onChange({ ...draft, effect: e.target.value as "allow" | "deny" })}
        >
          <option value="allow">{effectLabel(tr, "allow")}</option>
          <option value="deny">{effectLabel(tr, "deny")}</option>
        </select>
        <input
          className="acl-rule-desc"
          type="text"
          placeholder={tr("access.acl.common.descOptional")}
          value={draft.description}
          onChange={(e) => onChange({ ...draft, description: e.target.value })}
        />
        {!readOnly && (
          <span className="acl-rule-tools">
            {onMove && (
              <>
                <button type="button" className="ghost-btn" title={tr("access.acl.rule.moveUp")} disabled={index === 0} onClick={() => onMove(-1)}>
                  <ArrowUp size={14} />
                </button>
                <button type="button" className="ghost-btn" title={tr("access.acl.rule.moveDown")} disabled={index === count - 1} onClick={() => onMove(1)}>
                  <ArrowDown size={14} />
                </button>
              </>
            )}
            {onRemove && (
              <button type="button" className="ghost-btn danger" title={tr("access.acl.rule.removeRule")} onClick={onRemove}>
                <Trash2 size={14} />
              </button>
            )}
          </span>
        )}
      </div>

      <div className="acl-rule-section">
        <span className="acl-rule-label">{tr("access.acl.rule.resources")}</span>
        <div className="acl-rule-resources">
          {draft.resources.map((r, i) => {
            const t = catalogType(catalog, r.type);
            const shape = t ? selectorShape(t) : "glob";
            const everyOnly = !!t && everyInstanceOnly(t, draft.actions);
            const why = t ? typeLevelActions(t, draft.actions) : [];
            return (
              <div className="acl-rule-resource" key={i}>
                <select aria-label={tr("access.acl.rule.resourceType")} value={r.type} onChange={(e) => onChange(setResourceType(catalog, draft, i, e.target.value))}>
                  {catalog.types.map((ct) => (
                    <option key={ct.type} value={ct.type}>
                      {ct.type}
                    </option>
                  ))}
                </select>
                {everyOnly && t && (
                  <span className="acl-rule-every" title={tr("access.acl.rule.everyTitle", {
                      what: why.length ? tr("access.acl.rule.actionsOf", { actions: why.join(", "), type: t.type }) : t.type,
                      type: t.type,
                    })}>
                    {coversEveryInstance(t, r) ? (
                      <>{tr("access.acl.rule.every", { type: t.type })}</>
                    ) : (
                      <>
                        <s>{buildSelector(catalog, r)}</s>{" "}
                        <button type="button" className="ghost-btn" onClick={() => setRes(i, everySelector(t))}>
                          {tr("access.acl.rule.useEvery", { type: t.type })}
                        </button>
                      </>
                    )}
                  </span>
                )}
                {!everyOnly && shape !== "glob" && t && (
                  <select aria-label={tr("access.acl.rule.scope")} value={r.scope} onChange={(e) => setRes(i, { scope: e.target.value })}>
                    {[...t.scopes!, "*"].map((sc) => (
                      <option key={sc} value={sc}>
                        {sc === "*" ? tr("access.acl.rule.everyScope") : sc}
                      </option>
                    ))}
                  </select>
                )}
                {!everyOnly && shape !== "enum" && (
                  <input
                    aria-label={tr("access.acl.rule.selector")}
                    type="text"
                    value={r.name}
                    placeholder={namePlaceholder(tr, catalog, r)}
                    onChange={(e) => setRes(i, { name: e.target.value })}
                  />
                )}
                {draft.resources.length > 1 && !readOnly && (
                  <button
                    type="button"
                    className="ghost-btn"
                    title={tr("access.acl.rule.removeResource")}
                    onClick={() => {
                      const resources = draft.resources.filter((_, j) => j !== i);
                      const keep = verbsFor(
                        catalog,
                        resources.map((x) => x.type),
                      );
                      onChange({ ...draft, resources, actions: draft.actions.filter((a) => keep.includes(a)) });
                    }}
                  >
                    <X size={14} />
                  </button>
                )}
              </div>
            );
          })}
          {!readOnly && (
            <button
              type="button"
              className="ghost-btn acl-rule-add"
              onClick={() => {
                const t = catalogType(catalog, draft.resources[0]?.type ?? "") ?? catalog.types[0];
                if (t) onChange({ ...draft, resources: [...draft.resources, emptySelector(t)] });
              }}
            >
              <Plus size={14} /> {tr("access.acl.rule.addResource")}
            </button>
          )}
        </div>
      </div>

      <div className="acl-rule-section">
        <span className="acl-rule-label">{tr("access.acl.rule.actions")}</span>
        <div className="acl-rule-checks">
          {verbs.length === 0 ? (
            <span className="settings-muted">{tr("access.acl.rule.noSharedAction")}</span>
          ) : (
            verbs.map((v) => (
              <label key={v} className="acl-check">
                <input type="checkbox" checked={draft.actions.includes(v)} onChange={() => toggleAction(v)} /> {v}
              </label>
            ))
          )}
        </div>
      </div>

      <details className="acl-rule-when" open={whenCount > 0}>
        <summary>
          {whenCount > 0 ? tr("access.acl.rule.whenSet", { count: whenCount }) : tr("access.acl.rule.whenAlways")}
        </summary>
        <div className="acl-when-grid">
          <span className="acl-rule-label">{tr("access.acl.rule.transport")}</span>
          <div className="acl-rule-checks">
            {catalog.transports.map((tr) => (
              <label key={tr} className="acl-check">
                <input type="checkbox" checked={draft.when.transport.includes(tr)} onChange={() => setWhen({ transport: toggle(draft.when.transport, tr) })} />{" "}
                {tr}
              </label>
            ))}
          </div>
          <span className="acl-rule-label">{tr("access.acl.rule.days")}</span>
          <div className="acl-rule-checks">
            {WEEKDAYS.map((d) => (
              <label key={d} className="acl-check">
                <input type="checkbox" checked={draft.when.days.includes(d)} onChange={() => setWhen({ days: toggle(draft.when.days, d) })} /> {dayLabel(tr, d)}
              </label>
            ))}
          </div>
          <span className="acl-rule-label">{tr("access.acl.rule.between")}</span>
          <div className="acl-rule-inline">
            <input aria-label={tr("access.acl.rule.from")} type="text" placeholder={tr("access.acl.rule.hhmm")} value={draft.when.from} onChange={(e) => setWhen({ from: e.target.value })} />
            <span>–</span>
            <input aria-label={tr("access.acl.rule.to")} type="text" placeholder={tr("access.acl.rule.hhmm")} value={draft.when.to} onChange={(e) => setWhen({ to: e.target.value })} />
            <input aria-label={tr("access.acl.rule.timeZone")} type="text" placeholder={tr("access.acl.rule.tzPlaceholder")} value={draft.when.tz} onChange={(e) => setWhen({ tz: e.target.value })} />
          </div>
          <span className="acl-rule-label">{tr("access.acl.rule.interactive")}</span>
          <TriSelect label={tr("access.acl.rule.interactive")} value={draft.when.interactive} onChange={(v) => setWhen({ interactive: v })} />
          <span className="acl-rule-label">{tr("access.acl.rule.ownerIsSelf")}</span>
          <TriSelect label={tr("access.acl.rule.ownerIsSelf")} value={draft.when.ownerIsSelf} onChange={(v) => setWhen({ ownerIsSelf: v })} />
          <span className="acl-rule-label">{tr("access.acl.rule.agent")}</span>
          <input aria-label={tr("access.acl.rule.agentGlob")} type="text" placeholder={tr("access.acl.rule.agentPlaceholder")} value={draft.when.agent} onChange={(e) => setWhen({ agent: e.target.value })} />
          <span className="acl-rule-label">{tr("access.acl.rule.maxDepth")}</span>
          <input aria-label={tr("access.acl.rule.maxDepth")} type="text" inputMode="numeric" placeholder={tr("access.acl.rule.depthPlaceholder")} value={draft.when.depthMax} onChange={(e) => setWhen({ depthMax: e.target.value })} />
          <span className="acl-rule-label">{tr("access.acl.rule.tier")}</span>
          <input aria-label={tr("access.acl.rule.tier")} type="text" placeholder={tr("access.acl.rule.commaSeparated")} value={draft.when.tier} onChange={(e) => setWhen({ tier: e.target.value })} />
          <span className="acl-rule-label">{tr("access.acl.rule.userTier")}</span>
          <input aria-label={tr("access.acl.rule.userTier")} type="text" placeholder={tr("access.acl.rule.commaSeparated")} value={draft.when.userTier} onChange={(e) => setWhen({ userTier: e.target.value })} />
          <span className="acl-rule-label">{tr("access.acl.rule.sourceCidr")}</span>
          <input aria-label={tr("access.acl.rule.sourceCidr")} type="text" placeholder="10.0.0.0/8, …" value={draft.when.sourceCidr} onChange={(e) => setWhen({ sourceCidr: e.target.value })} />
        </div>
      </details>

      {errors.length > 0 && !readOnly && (
        <ul className="acl-rule-errors">
          {errors.map((e) => (
            <li key={e}>{e}</li>
          ))}
        </ul>
      )}
    </fieldset>
  );
}

function TriSelect({ label, value, onChange }: { label: string; value: TriState; onChange: (v: TriState) => void }) {
  const tr = useAccessT();
  return (
    <select aria-label={label} value={value} onChange={(e) => onChange(e.target.value as TriState)}>
      <option value="">{tr("access.acl.common.any")}</option>
      <option value="true">{tr("access.acl.common.yes")}</option>
      <option value="false">{tr("access.acl.common.no")}</option>
    </select>
  );
}
