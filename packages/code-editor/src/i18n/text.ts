import { useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE, en } from "./en";

/** The package's translator: `t("structured.wrap")`, `t("parse.tag", { tag })`. */
export function useCeT(): TFunction<typeof en> {
  return useT(NAMESPACE, en);
}

/** CodeMirror's phrase table in the active locale: CodeMirror's own English
 *  phrase → our catalog's text for it. The catalog keeps those phrases under
 *  `cm.*`, each with CodeMirror's English as its English, so in English the
 *  table changes nothing. */
export function cmPhrases(t: TFunction<typeof en>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [key, english] of Object.entries(en)) {
    if (key.startsWith("cm.")) out[english] = t(key as keyof typeof en);
  }
  return out;
}
