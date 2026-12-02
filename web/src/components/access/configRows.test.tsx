import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { PolicyEditor, policyRows } from "./PoliciesTab";
import { BindingDetail, bindingKey } from "./BindingsTab";
import { GroupDetail, loadMembersIndex } from "./GroupsTab";
import { slotsFromRules, type AclCatalog } from "../../lib/aclRules";
import type { AclBinding, AclDefRow, GroupRow } from "../../api";

// Entries the config declares (`acls:` / `groups:` / `acl_bindings:`) arrive
// in the lists marked "source":"config". The server has no row to write for
// them, so the console offers no write: like a built-in, they are shown, can
// be opened and simulated, and say why they are read-only.

const catalog: AclCatalog = {
  catalog_version: 1,
  transports: ["http"],
  types: [{ type: "tool", verbs: ["invoke"] }],
};
const noop = () => {};
const html = (el: Parameters<typeof renderToStaticMarkup>[0]) => renderToStaticMarkup(el);
const rules = [{ effect: "deny" as const, actions: ["invoke"], resources: ["tool:Bash"] }];

describe("config-declared rule lists", () => {
  const stored: AclDefRow = {
    name: "no-shell",
    version: 2,
    content_sha256: "x",
    catalog_version: 1,
    rules,
    created_at: "2026-10-23T00:00:00Z",
    updated_at: "2026-10-23T00:00:00Z",
  };
  const fromConfig: AclDefRow = { name: "yaml-list", rules, source: "config" };

  it("sorts a config list into its own section, beside a stored one with its version", () => {
    const sections = policyRows([stored, fromConfig], [], "");
    expect(sections.stored.map((r) => [r.name, r.version, r.retired])).toEqual([["no-shell", 2, false]]);
    expect(sections.config.map((r) => r.name)).toEqual(["yaml-list"]);
    expect(policyRows([stored, fromConfig], [], "yaml").stored).toEqual([]);
  });

  it("opens a config list read-only: no save, no retire, but simulate unsaved still works", () => {
    const out = html(
      createElement(PolicyEditor, {
        catalog,
        onClose: noop,
        onSaved: noop,
        onRetired: noop,
        onSimulate: noop,
        initial: { name: "yaml-list", description: "", isNew: false, builtin: false, config: true, retired: false, slots: slotsFromRules(catalog, rules) },
      }),
    );
    expect(out).toContain("config · read-only");
    expect(out).not.toContain(">Save</button>");
    expect(out).not.toContain(">Retire</button>");
    expect(out).toContain("Simulate unsaved");
    expect(out).toMatch(/<fieldset class="acl-rule acl-rule-deny" disabled="">/);
  });
});

describe("config-declared groups", () => {
  const groups: GroupRow[] = [
    { name: "support", created_at: "2026-10-23T00:00:00Z" },
    { name: "yaml-group", source: "config", members: ["alice"], groups: ["support"] },
  ];

  const detail = (group: GroupRow, idx = {}) =>
    html(
      createElement(GroupDetail, {
        group,
        idx,
        allGroups: ["support", "yaml-group"],
        onSelectSection: noop,
        onChanged: async () => {},
        onDelete: noop,
      }),
    );

  it("has no delete for a config group, and a pill saying why", () => {
    expect(detail(groups[0]!)).toContain(">Delete</button>");
    const out = detail(groups[1]!);
    expect(out).toContain("config · read-only");
    expect(out).not.toContain(">Delete</button>");
  });

  it("offers no member add or remove on a config group", () => {
    const idx = { "yaml-group": [{ group: "yaml-group", member_kind: "user" as const, member_id: "alice", added_at: "" }] };
    const out = detail(groups[1]!, idx);
    expect(out).toContain("Declared in the config");
    expect(out).not.toContain('title="Remove member"');
    expect(out).not.toContain('aria-label="member id"');
  });

  it("indexes a config group's members from the list itself, not a per-group fetch the server would 404", async () => {
    const idx = await loadMembersIndex([groups[1]]);
    expect(idx["yaml-group"].map((m) => `${m.member_kind}:${m.member_id}`)).toEqual(["user:alice", "group:support"]);
  });
});

describe("config-declared bindings", () => {
  const stored: AclBinding = { binding_id: "aclb_1", acl: "no-shell", subject_kind: "user", subject_id: "alice", created_at: "", created_by: "ops" };
  const a: AclBinding = { acl: "yaml-list", subject_kind: "group", subject_id: "support", source: "config" };
  const b: AclBinding = { acl: "yaml-list", subject_kind: "tenant", source: "config" };

  it("keys a binding with no id on what it binds, so two config bindings do not collide", () => {
    expect(bindingKey(stored)).toBe("aclb_1");
    expect(bindingKey(a)).not.toBe(bindingKey(b));
    expect(bindingKey(a)).toContain("yaml-list");
  });

  it("offers no remove on a config binding, and marks it", () => {
    const one = (x: AclBinding) => html(createElement(BindingDetail, { b: x, onSelectList: noop, onRemove: noop }));
    expect(one(stored)).toContain(">Remove</button>");
    expect(one(a)).not.toContain(">Remove</button>");
    expect(one(a)).toContain("config · read-only");
    expect(one(b)).toContain(">never<");
  });
});
