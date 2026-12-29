import { useMemo, useState } from "react";
import { LocaleScope, useFormat, type LocaleProps } from "@loomcycle/i18n";
import type { DefRegistry, DefValue, FieldSpec } from "./types";
import { FieldRow } from "./components/FieldRow";
import { FieldScopeProvider, groupText, shownText, useDefT } from "./i18n/text";
import { clearField, countSet, fieldsInGroup, groupId, setField, visibleFields } from "./lib/value";

// The folded list: every parameter of a substrate primitive, one row each,
// folded under collapsible groups.
//
// It exists because a def has far more parameters than a form can show at once
// without becoming a wall. Folding keeps the whole surface REACHABLE (nothing
// hides behind a free-text JSON box) while keeping it SCANNABLE (a closed group
// costs one line). The same registry also drives the grouped form, so the two
// are two arrangements of one truth, not two implementations.

export interface FoldedFieldListProps extends LocaleProps {
  registry: DefRegistry;
  value: DefValue;
  onChange: (next: DefValue) => void;
  disabled?: boolean;
  /** The caller may not store new or changed code (the server's
   *  `capabilities.code_authoring` is false): code fields are read-only. */
  codeReadOnly?: boolean;
  /** Groups open on first render, by id (a group's English name is accepted
   *  too). Default: those with at least one value set, so reopening a def
   *  lands on what it actually overrides. */
  defaultOpenGroups?: readonly string[];
  /** Hide the search + modified-only toolbar (e.g. a narrow canvas inspector). */
  hideToolbar?: boolean;
  /** Parameters the HOST already renders elsewhere (e.g. a shared identity row
   *  carrying name + description). Omitted rather than removed from the
   *  registry, so the registry stays the complete description of the primitive
   *  and each host decides what it has already covered. */
  omitKeys?: readonly string[];
  /** Palette. Defaults to the dark tokens; a host that themes an ancestor with
   *  data-theme="light" gets light without passing this. */
  theme?: "dark" | "light";
  /** Extra class on the component root, for host layout. */
  className?: string;
}

/** The folded list. Its text follows the nearest LoomcycleI18nProvider; the
 *  `locale` / `catalogs` / `overrides` props set it for this list alone. */
export function FoldedFieldList({ locale, catalogs, overrides, ...props }: FoldedFieldListProps) {
  return (
    <LocaleScope locale={locale} catalogs={catalogs} overrides={overrides}>
      <FieldScopeProvider kind={props.registry.kind} path="">
        <FoldedFieldListBody {...props} />
      </FieldScopeProvider>
    </LocaleScope>
  );
}

function FoldedFieldListBody({
  registry, value, onChange, disabled, codeReadOnly, defaultOpenGroups, hideToolbar, omitKeys, theme, className,
}: Omit<FoldedFieldListProps, keyof LocaleProps>) {
  const t = useDefT();
  const f = useFormat();
  const omitted = useMemo(() => new Set(omitKeys ?? []), [omitKeys]);
  const [query, setQuery] = useState("");
  const [modifiedOnly, setModifiedOnly] = useState(false);
  const [showAdvanced, setShowAdvanced] = useState<Set<string>>(() => new Set());
  const [open, setOpen] = useState<Set<string>>(() => {
    if (defaultOpenGroups) {
      // Ids, or the English names hosts passed before groups had ids.
      return new Set(
        registry.groups
          .filter((g) => defaultOpenGroups.includes(groupId(g)) || defaultOpenGroups.includes(g.name))
          .map(groupId),
      );
    }
    // Default-open exactly the groups this def actually overrides: the first
    // thing an operator wants on reopen is "what did I change here".
    const seeded = registry.groups
      .map(groupId)
      .filter((id) => countSet(value, fieldsInGroup(registry, id)) > 0);
    return new Set(seeded);
  });

  const searching = query.trim() !== "" || modifiedOnly;

  const groups = useMemo(
    () =>
      registry.groups.map((g) => {
        const all = fieldsInGroup(registry, groupId(g)).filter((f) => !omitted.has(f.key));
        const shown = visibleFields(all, value, query, modifiedOnly, (f) => shownText(t, registry.kind, f));
        // An `advanced` field folds away only while it is UNSET and no filter is
        // active. A rarely-tuned knob that this def actually overrides is not
        // rarely-tuned any more, and hiding it would make a set value invisible.
        const deferred = (f: FieldSpec) =>
          !!f.advanced && !searching && value[f.key] === undefined;
        return {
          id: groupId(g),
          text: groupText(t, registry.kind, g),
          all,
          primary: shown.filter((f) => !deferred(f)),
          advanced: shown.filter(deferred),
          setCount: countSet(value, all),
        };
      }),
    [registry, value, query, modifiedOnly, searching, omitted, t],
  );

  const toggle = (name: string) =>
    setOpen((prev) => {
      const next = new Set(prev);
      if (next.has(name)) next.delete(name); else next.add(name);
      return next;
    });

  const toggleAdvanced = (name: string) =>
    setShowAdvanced((prev) => {
      const next = new Set(prev);
      if (next.has(name)) next.delete(name); else next.add(name);
      return next;
    });

  const totalShown = groups.reduce((n, g) => n + g.primary.length + g.advanced.length, 0);

  const rowFor = (spec: FieldSpec) => (
    <FieldRow
      key={spec.key}
      spec={spec}
      value={value[spec.key]}
      disabled={disabled}
      compact
      codeReadOnly={codeReadOnly}
      onChange={(next) =>
        onChange(next === undefined ? clearField(value, spec.key) : setField(value, spec.key, next))
      }
      onClear={() => onChange(clearField(value, spec.key))}
    />
  );

  return (
    <div
      className={`loomcycle-def-fields${className ? ` ${className}` : ""}`}
      data-theme={theme}
      data-kind={registry.kind}
    >
      {!hideToolbar && (
        <div className="lc-df-toolbar">
          <input
            className="lc-df-input lc-df-search"
            type="search"
            value={query}
            placeholder={t("list.search")}
            disabled={disabled}
            onChange={(e) => setQuery(e.target.value)}
          />
          <label className="lc-df-toggle">
            <input
              type="checkbox"
              checked={modifiedOnly}
              disabled={disabled}
              onChange={(e) => setModifiedOnly(e.target.checked)}
            />
            <span>{t("list.modifiedOnly")}</span>
          </label>
        </div>
      )}

      {searching && totalShown === 0 && (
        <p className="lc-df-empty">{t("list.noMatch")}</p>
      )}

      {groups.map(({ id, text, all, primary, advanced, setCount }) => {
        if (primary.length + advanced.length === 0) return null;
        // While filtering, force groups open — a match the operator cannot see
        // reads as "no result", which is worse than no search at all.
        const isOpen = searching || open.has(id);
        const advOpen = showAdvanced.has(id);
        const shownCount = primary.length + advanced.length;
        return (
          <section className="lc-df-group" key={id}>
            <button
              type="button"
              className="lc-df-group-head"
              aria-expanded={isOpen}
              onClick={() => toggle(id)}
            >
              <span className="lc-df-caret" aria-hidden="true">{isOpen ? "▾" : "▸"}</span>
              <span className="lc-df-group-name">{text.name}</span>
              <span className="lc-df-group-count">
                ({searching ? `${f.number(shownCount)}/${f.number(all.length)}` : f.number(all.length)})
              </span>
              {setCount > 0 && <span className="lc-df-group-set">{t("list.setCount", { count: setCount })}</span>}
            </button>

            {isOpen && (
              <div className="lc-df-group-body">
                {text.hint && <p className="lc-df-group-hint">{text.hint}</p>}
                {primary.map(rowFor)}
                {advanced.length > 0 && (
                  <>
                    {advOpen && advanced.map(rowFor)}
                    <button
                      type="button"
                      className="lc-df-more"
                      aria-expanded={advOpen}
                      onClick={() => toggleAdvanced(id)}
                    >
                      {advOpen ? t("list.hideAdvanced") : t("list.moreAdvanced", { count: advanced.length })}
                    </button>
                  </>
                )}
              </div>
            )}
          </section>
        );
      })}
    </div>
  );
}
