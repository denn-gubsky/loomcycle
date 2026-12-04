// The Web UI's own Ukrainian bundle, loaded on demand by ../bundles.ts. Not built
// with defineBundle: the nav's English is derived from the menu tables, so its
// keys are not known to the type checker. The shell's translation is typed
// (../uk/shell.ts) and the catalog test checks every key of both.
import type { CatalogBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE } from "../en";
import { messages } from "../uk";

const bundle: CatalogBundle = { namespace: NAMESPACE, locale: "uk", messages };
export default bundle;
