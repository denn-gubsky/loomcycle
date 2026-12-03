import { createContext, useContext, useMemo, type ReactNode } from "react";
import { useT, type TFunction } from "@loomcycle/i18n";
import type { FieldGroupSpec, FieldSpec } from "../types";
import { NAMESPACE, en } from "./en";
import { fieldKey } from "./registry";

/** The package's translator. */
export function useDefT(): TFunction<typeof en> {
  return useT(NAMESPACE, en);
}

// Where a row sits: the registry kind and the path of its parent field. Set by
// FoldedFieldList (the kind) and by each FieldRow for its children (the path).
// A row rendered with no kind — a host placing FieldRow by itself — shows the
// registry's English, as before.
interface FieldScope {
  kind?: string;
  path: string;
}

const ScopeContext = createContext<FieldScope>({ path: "" });

export function FieldScopeProvider({ kind, path, children }: { kind?: string; path: string; children?: ReactNode }) {
  const outer = useContext(ScopeContext);
  const value = useMemo(() => ({ kind: kind ?? outer.kind, path }), [kind, outer.kind, path]);
  return <ScopeContext.Provider value={value}>{children}</ScopeContext.Provider>;
}

export function useFieldScope(): FieldScope {
  return useContext(ScopeContext);
}

export interface FieldText {
  label: string;
  hint: string;
  placeholder?: string;
  unsetMeans?: string;
  /** This field's path, for the scope of its children. */
  path: string;
}

/** A field's texts in the active language, falling back to the registry's
 *  English. */
export function useFieldText(spec: FieldSpec): FieldText {
  const t = useDefT();
  const { kind, path: parent } = useFieldScope();
  return useMemo(() => {
    const path = parent === "" ? spec.key : `${parent}.${spec.key}`;
    if (!kind) return { label: spec.label, hint: spec.hint, placeholder: spec.placeholder, unsetMeans: spec.unsetMeans, path };
    const k = fieldKey(kind, path);
    return {
      label: t.dynamic(`${k}.label`, spec.label),
      hint: t.dynamic(`${k}.hint`, spec.hint),
      placeholder: spec.placeholder === undefined ? undefined : t.dynamic(`${k}.placeholder`, spec.placeholder),
      unsetMeans: spec.unsetMeans === undefined ? undefined : t.dynamic(`${k}.unsetMeans`, spec.unsetMeans),
      path,
    };
  }, [t, kind, parent, spec]);
}

/** A group's heading and hint in the active language. */
export function groupText(t: TFunction<typeof en>, kind: string, g: FieldGroupSpec): { name: string; hint?: string } {
  if (!g.id) return { name: g.name, hint: g.hint };
  return {
    name: t.dynamic(`${kind}.group.${g.id}.name`, g.name),
    hint: g.hint === undefined ? undefined : t.dynamic(`${kind}.group.${g.id}.hint`, g.hint),
  };
}

/** A top-level field's displayed label and hint, for the search box. */
export function shownText(t: TFunction<typeof en>, kind: string, f: FieldSpec): string[] {
  const k = fieldKey(kind, f.key);
  return [t.dynamic(`${k}.label`, f.label), t.dynamic(`${k}.hint`, f.hint)];
}
