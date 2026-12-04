// The Web UI's own Russian bundle, loaded on demand by ../bundles.ts. Not built
// with defineBundle: the nav's English is derived from the menu tables, so its
// keys are not known to the type checker. The shell's translation is typed
// (../ru/shell.ts) and the catalog test checks every key of both.
import type { CatalogBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE } from "../en";
import { messages } from "../ru";

const bundle: CatalogBundle = { namespace: NAMESPACE, locale: "ru", messages };
export default bundle;
