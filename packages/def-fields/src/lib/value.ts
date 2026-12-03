import type { DefRegistry, DefValue, FieldGroupSpec, FieldSpec } from "../types";

// isSet reports whether the overlay carries an explicit value for this key.
//
// The unset-vs-zero distinction is load-bearing: the substrate stores several
// knobs as POINTERS precisely so `0` / `false` / `""` are real, inheritable-over
// settings distinct from "not configured". So presence is decided by key
// presence, never by truthiness — `value[key] ?? fallback` would silently
// promote an explicit 0 to "inherit".
export function isSet(value: DefValue, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(value, key) && value[key] !== undefined;
}

/** setField returns a new overlay with `key` explicitly set. */
export function setField(value: DefValue, key: string, next: unknown): DefValue {
  return { ...value, [key]: next };
}

/** clearField returns a new overlay with `key` removed — i.e. back to inherit.
 *  Deleting (not writing null) is what the substrate reads as "unset", so the
 *  parent/operator value survives the merge. */
export function clearField(value: DefValue, key: string): DefValue {
  if (!isSet(value, key)) return value;
  const next = { ...value };
  delete next[key];
  return next;
}

/** countSet is the "(n)" badge on a folded group header. */
export function countSet(value: DefValue, fields: readonly FieldSpec[]): number {
  let n = 0;
  for (const f of fields) if (isSet(value, f.key)) n++;
  return n;
}

/** groupId is what identifies a group: its `id`, or its `name` when it has none. */
export function groupId(g: FieldGroupSpec): string {
  return g.id ?? g.name;
}

/** fieldsInGroup preserves registry order, which is the display order. `group`
 *  is a group's id; its English name is accepted too, so a caller written
 *  before groups had ids still finds the fields. */
export function fieldsInGroup(reg: DefRegistry, group: string): FieldSpec[] {
  const g = reg.groups.find((x) => groupId(x) === group) ?? reg.groups.find((x) => x.name === group);
  const id = g ? groupId(g) : group;
  return reg.fields.filter((f) => f.group === id);
}

// matchesQuery powers the list's search box. It matches the KEY, the label and
// the hint, so an operator who remembers "the thing about burst budget" finds
// the field without knowing its key.
//
// `shown` is the label and hint as displayed, when they are translated: an
// operator searches in the language on the screen, and the English still
// matches so a search copied from the docs works too.
export function matchesQuery(f: FieldSpec, query: string, shown?: readonly string[]): boolean {
  const q = query.trim().toLowerCase();
  if (q === "") return true;
  return (
    f.key.toLowerCase().includes(q) ||
    f.label.toLowerCase().includes(q) ||
    f.hint.toLowerCase().includes(q) ||
    (shown ?? []).some((s) => s.toLowerCase().includes(q))
  );
}

/** visibleFields applies the search + modified-only filters together. */
export function visibleFields(
  fields: readonly FieldSpec[],
  value: DefValue,
  query: string,
  modifiedOnly: boolean,
  shown?: (f: FieldSpec) => readonly string[],
): FieldSpec[] {
  return fields.filter(
    (f) => matchesQuery(f, query, shown?.(f)) && (!modifiedOnly || isSet(value, f.key)),
  );
}
