// The English the ontology helpers (lib/ontology*.ts, pages/ontology/entries.ts)
// word their text in when no translator is passed: the knowledge catalog's own
// English, so a helper called from a unit test or outside React reads exactly as
// the page does in English. A page passes its useKnowledgeT() instead.
import { buildState, makeT } from "@loomcycle/i18n";
import { NAMESPACE } from "../i18n/en";
import { knowledge } from "../i18n/en/knowledge";
import type { KnowledgeT } from "../i18n/knowledge";

export const englishKnowledgeT: KnowledgeT = makeT(buildState({}), NAMESPACE, knowledge);
