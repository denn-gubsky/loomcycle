import type { AccessT } from "../../i18n/access";

// The words the access pages show for wire values: a binding's or member's
// subject kind, a rule's effect, a decision's outcome. An unknown value (a
// newer server) shows as it came.

export function kindLabel(t: AccessT, kind: string): string {
  switch (kind) {
    case "user":
      return t("access.acl.kind.user");
    case "group":
      return t("access.acl.kind.group");
    case "token":
      return t("access.acl.kind.token");
    case "tenant":
      return t("access.acl.kind.tenant");
  }
  return kind;
}

export function effectLabel(t: AccessT, effect: string): string {
  if (effect === "allow") return t("access.acl.effect.allow");
  if (effect === "deny") return t("access.acl.effect.deny");
  return effect;
}

export function dayLabel(t: AccessT, day: string): string {
  switch (day) {
    case "mon":
      return t("access.acl.day.mon");
    case "tue":
      return t("access.acl.day.tue");
    case "wed":
      return t("access.acl.day.wed");
    case "thu":
      return t("access.acl.day.thu");
    case "fri":
      return t("access.acl.day.fri");
    case "sat":
      return t("access.acl.day.sat");
    case "sun":
      return t("access.acl.day.sun");
  }
  return day;
}
