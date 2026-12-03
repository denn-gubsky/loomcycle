import { createContext, type Context } from "react";
import { DEFAULT_STATE, type I18nState } from "./resolve";

// The context object lives on globalThis under a registered symbol, not in this
// module's scope. React matches a provider to its readers by object identity, so
// if a host ends up with two copies of this package (one nested under
// @loomcycle/explorer, one under @loomcycle/library, at different patch
// versions), a module-scoped context would split: the host's provider would be
// invisible to half its components and they would render English. Every copy of
// the same major version finds the same context through the symbol. A change to
// I18nState that an older copy could not read takes a new symbol (/v2) together
// with a major version.
const KEY = Symbol.for("loomcycle.i18n.context/v1");

type Registry = { [KEY]?: Context<I18nState> };

function sharedContext(): Context<I18nState> {
  const g = globalThis as Registry;
  let ctx = g[KEY];
  if (!ctx) {
    ctx = createContext<I18nState>(DEFAULT_STATE);
    ctx.displayName = "LoomcycleI18n";
    g[KEY] = ctx;
  }
  return ctx;
}

export const I18nContext: Context<I18nState> = sharedContext();
