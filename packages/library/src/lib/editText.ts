import { buildState, makeT } from "@loomcycle/i18n";
import { NAMESPACE, en, type EnKey } from "../i18n/en";

// The edit modals' checks run outside React (they are plain functions, tested
// without a DOM), so they cannot call useLibT. They return what to say as a
// catalog key and its values; the modal renders it with its translator, and
// the exported English wrappers render it with englishT.

type Vars = Readonly<Record<string, string | number>>;

/** A message from the package's catalog, or text that is data — a runtime
 *  refusal passed through, or a def-fields check's own wording. */
export type EditMessage = { key: EnKey; vars?: Vars } | { text: string };

type Translate = (key: EnKey, vars?: Vars) => string;

const englishT: Translate = makeT(buildState({}), NAMESPACE, en);

/** The message as text, through `t` (the modal's translator, or English). */
export function editText(m: EditMessage, t: Translate = englishT): string {
  return "text" in m ? m.text : t(m.key, m.vars);
}
