import type { DefRegistry, FieldSpec } from "../types";

// The English of a registry as catalog entries: what a translation of the
// registry's fields must cover. Keys are relative to the "def-fields"
// namespace:
//
//   <kind>.group.<id>.name / .hint
//   <kind>.<field path>.label / .hint / .placeholder / .unsetMeans
//
// where a nested field's path joins the keys ("sampling.temperature"); the
// fields of an object-array item share one path, whatever the item's index.
// A group without an `id` has no stable key and is left out.

function fieldPath(path: string, f: FieldSpec): string {
  return path === "" ? f.key : `${path}.${f.key}`;
}

/** The key prefix of a field's texts: "<kind>.<path>". */
export function fieldKey(kind: string, path: string): string {
  return `${kind}.${path}`;
}

/** Every translatable text of a registry, keyed as the components look it up. */
export function registryMessages(reg: DefRegistry): Record<string, string> {
  const out: Record<string, string> = {};
  for (const g of reg.groups) {
    if (!g.id) continue;
    out[`${reg.kind}.group.${g.id}.name`] = g.name;
    if (g.hint) out[`${reg.kind}.group.${g.id}.hint`] = g.hint;
  }
  const walk = (fields: readonly FieldSpec[], path: string) => {
    for (const f of fields) {
      const p = fieldPath(path, f);
      const k = fieldKey(reg.kind, p);
      out[`${k}.label`] = f.label;
      out[`${k}.hint`] = f.hint;
      if (f.placeholder !== undefined) out[`${k}.placeholder`] = f.placeholder;
      if (f.unsetMeans !== undefined) out[`${k}.unsetMeans`] = f.unsetMeans;
      if (f.fields) walk(f.fields, p);
    }
  };
  walk(reg.fields, "");
  return out;
}
