import type { Catalog } from "@loomcycle/i18n/catalog";
import { NAV_GROUPS, NAV_ITEMS, ZONE_LABELS, type NavGroup, type NavItem, type NavZone } from "../../components/navItems";
import { accountMenuItems, type AccountMenuItem } from "../../lib/accountMenu";

// English for the left nav and the account menu, taken from the menus' own
// tables (navItems.ts, accountMenu.ts) so a page added there has its English
// here without a second edit. The translations list every key; the catalog test
// fails when a page is added without them.
//
// Keys: nav.item.<page id>, nav.group.<group key>, nav.zone.<zone>,
// account.item.<link id | logout>.

export const navItemKey = (it: Pick<NavItem, "id">) => `nav.item.${it.id}`;
export const navGroupKey = (g: Pick<NavGroup, "key">) => `nav.group.${g.key}`;
export const navZoneKey = (z: NavZone) => `nav.zone.${z}`;
export const accountItemKey = (it: AccountMenuItem) =>
  it.kind === "logout" ? "account.item.logout" : `account.item.${it.id}`;

// Every row the account menu can hold: a signed-in admin sees them all.
const allAccountItems = accountMenuItems(true, true, undefined, true);

export const nav: Catalog = {
  "nav.main": "Main",
  ...Object.fromEntries(NAV_ITEMS.map((it) => [navItemKey(it), it.label])),
  ...Object.fromEntries(NAV_GROUPS.map((g) => [navGroupKey(g), g.label])),
  ...Object.fromEntries(
    (Object.keys(ZONE_LABELS) as NavZone[]).map((z) => [navZoneKey(z), ZONE_LABELS[z]]),
  ),
  ...Object.fromEntries(allAccountItems.map((it) => [accountItemKey(it), it.label])),
};
