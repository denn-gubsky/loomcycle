// The explorer's navigator choice: the Path tree (the default), the slot a
// host provides (the 3D star map), or the tenant ontology's taxonomies (RFC
// HU). Remembered per browser; storage failures (private mode, blocked site
// data) fall back to the tree.

export type NavigatorMode = "tree" | "stars" | "taxonomy";

export const NAVIGATOR_KEY = "loomcycle.explorer.navigator";

export function readNavigatorMode(storage: Pick<Storage, "getItem"> | undefined): NavigatorMode {
  try {
    const v = storage?.getItem(NAVIGATOR_KEY);
    return v === "stars" || v === "taxonomy" ? v : "tree";
  } catch {
    return "tree";
  }
}

export function writeNavigatorMode(
  storage: Pick<Storage, "setItem"> | undefined,
  mode: NavigatorMode,
): void {
  try {
    storage?.setItem(NAVIGATOR_KEY, mode);
  } catch {
    // Blocked storage: the choice lasts for this page only.
  }
}

/** availableMode falls back to the tree when the host does not offer the mode
 *  asked for (no star-map slot, or no taxonomy view). */
export function availableMode(
  mode: NavigatorMode,
  offers: { stars: boolean; taxonomy: boolean },
): NavigatorMode {
  if (mode === "stars" && !offers.stars) return "tree";
  if (mode === "taxonomy" && !offers.taxonomy) return "tree";
  return mode;
}
