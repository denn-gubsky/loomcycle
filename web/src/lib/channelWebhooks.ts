import type { ChannelWebhookBinding } from "../api";

// A channel's outbound webhook bindings (RFC HX) as the channel form edits
// them: a row per webhook, its params as key/value text. Pure, so the
// round trip and the "did it change" rule are tested without a page.

export interface BindingRow {
  name: string;
  params: { key: string; value: string }[];
}

export function rowsFromBindings(ws: ChannelWebhookBinding[] | undefined): BindingRow[] {
  return (ws ?? []).map((w) => ({
    name: w.name,
    params: Object.entries(w.params ?? {}).map(([key, value]) => ({ key, value: String(value) })),
  }));
}

// bindingsFromRows drops a row with no name and a param with no key. A value
// is sent as the text typed: the server checks it against the parameter's
// declared type, which accepts a string for any type.
export function bindingsFromRows(rows: BindingRow[]): ChannelWebhookBinding[] {
  const out: ChannelWebhookBinding[] = [];
  for (const r of rows) {
    const name = r.name.trim();
    if (!name) continue;
    const params: Record<string, string> = {};
    for (const p of r.params) if (p.key.trim()) params[p.key.trim()] = p.value;
    out.push(Object.keys(params).length > 0 ? { name, params } : { name });
  }
  return out;
}

// bindingsChanged: an edit sends the bindings only when the operator changed
// them, so saving a channel's description does not re-check a binding whose
// webhook has changed since (the server checks every binding it is sent).
export function bindingsChanged(before: ChannelWebhookBinding[] | undefined, rows: BindingRow[]): boolean {
  return JSON.stringify(bindingsFromRows(rowsFromBindings(before))) !== JSON.stringify(bindingsFromRows(rows));
}

// bindingLabel is a binding as a listing shows it: the name, then its params.
export function bindingLabel(w: ChannelWebhookBinding): string {
  const ps = Object.entries(w.params ?? {}).map(([k, v]) => `${k}=${String(v)}`);
  return ps.length > 0 ? `${w.name} (${ps.join(", ")})` : w.name;
}
