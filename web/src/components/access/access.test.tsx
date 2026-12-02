import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { AccessConsoleFrame } from "./AccessConsole";
import { RuleEditor } from "./RuleEditor";
import { PolicyEditor, PolicyTree, policyRows } from "./PoliciesTab";
import { BindingDetail, BindingTree, groupBindings } from "./BindingsTab";
import { EffectiveMembers, GroupDetail, MembershipTree, groupSection, memberCounts } from "./GroupsTab";
import { DraftAnswer, SavedAnswer } from "./SimulatorTab";
import { emptyRuleDraft, slotsFromRules, type AclCatalog } from "../../lib/aclRules";
import { membershipTree } from "../../lib/aclAccess";
import type { AclBinding, GroupMember } from "../../api";

// Static renders: effects do not run, so each piece is rendered from the data
// it would be handed.

const catalog: AclCatalog = {
  catalog_version: 1,
  transports: ["http", "webui"],
  types: [
    { type: "agent", verbs: ["run", "read", "spawn"], type_level_only: ["read"] },
    { type: "memory", verbs: ["read", "write"], scopes: ["user", "tenant"], separator: ":" },
    { type: "tool", verbs: ["invoke"] },
    { type: "run", verbs: ["read", "cancel"], scopes: ["own", "tenant"], type_level_only: ["read", "cancel"] },
  ],
};
const noop = () => {};
const html = (el: Parameters<typeof renderToStaticMarkup>[0]) => renderToStaticMarkup(el);

describe("AccessConsoleFrame", () => {
  it("shows the section's title, the mode with its sentence and the tenant it acts in", () => {
    const out = html(createElement(AccessConsoleFrame, { mode: "shadow", tenantLabel: "acme", tab: "policies" }));
    expect(out).toContain("<h2>Access · Policies</h2>");
    expect(out).toContain("mode <code>shadow</code>");
    expect(out).toContain("every disagreement is logged and audited");
    expect(out).toContain("tenant: <code>acme</code>");
    // The sections are pages in the left nav now, not a tab strip here.
    expect(out).not.toContain("settings-tab");
  });
});

describe("RuleEditor", () => {
  it("offers only the chosen type's verbs as actions", () => {
    const d = { ...emptyRuleDraft(catalog), actions: ["run"] };
    const out = html(createElement(RuleEditor, { catalog, draft: d, index: 0, count: 1, onChange: noop }));
    for (const v of ["run", "read", "spawn"]) expect(out).toContain(`/> ${v}</label>`);
    expect(out).not.toContain("/> invoke</label>");
    expect(out).not.toContain("/> write</label>");
  });

  it("offers a scope picker for a scoped type and no action shared by mixed types", () => {
    const d = {
      ...emptyRuleDraft(catalog),
      resources: [
        { type: "memory", scope: "tenant", name: "" },
        { type: "tool", scope: "", name: "Bash" },
      ],
    };
    const out = html(createElement(RuleEditor, { catalog, draft: d, index: 2, count: 3, onChange: noop }));
    expect(out).toContain('<option value="tenant" selected="">tenant</option>');
    expect(out).toContain("share no action");
    expect(out).toContain("rule 2");
    expect(out).toContain("pick at least one action");
  });

  it("offers no instance selector for a verb asked only of every instance", () => {
    const run = { ...emptyRuleDraft(catalog), actions: ["cancel"], resources: [{ type: "run", scope: "*", name: "" }] };
    let out = html(createElement(RuleEditor, { catalog, draft: run, index: 0, count: 1, onChange: noop }));
    expect(out).not.toContain('aria-label="scope"');
    expect(out).not.toContain('value="own"');
    expect(out).toContain("every run");

    const agentRead = { ...emptyRuleDraft(catalog), actions: ["read"], resources: [{ type: "agent", scope: "", name: "*" }] };
    out = html(createElement(RuleEditor, { catalog, draft: agentRead, index: 0, count: 1, onChange: noop }));
    expect(out).not.toContain('aria-label="selector"');
    expect(out).toContain("every agent");

    // The run verb alone leaves the agent's name picker in place.
    const agentRun = { ...agentRead, actions: ["run"], resources: [{ type: "agent", scope: "", name: "chat/*" }] };
    out = html(createElement(RuleEditor, { catalog, draft: agentRun, index: 0, count: 1, onChange: noop }));
    expect(out).toContain('aria-label="selector"');
  });

  it("shows a stored run:own rule struck through with the fix, and the server's refusal", () => {
    const stored = { ...emptyRuleDraft(catalog), actions: ["cancel"], resources: [{ type: "run", scope: "own", name: "" }] };
    const out = html(createElement(RuleEditor, { catalog, draft: stored, index: 0, count: 1, onChange: noop }));
    expect(out).toContain("<s>run:own</s>");
    expect(out).toContain("use run:*");
    expect(out).toContain("cancel run is decided for every run, never one; use run:*");
  });

  it("is a disabled fieldset with no edit tools when read-only", () => {
    const out = html(createElement(RuleEditor, { catalog, draft: emptyRuleDraft(catalog), index: 0, count: 1, readOnly: true, onChange: noop, onRemove: noop }));
    expect(out).toMatch(/<fieldset class="acl-rule acl-rule-allow" disabled="">/);
    expect(out).not.toContain("Remove rule");
    expect(out).not.toContain("pick at least one action");
  });
});

describe("PolicyList and PolicyEditor", () => {
  it("lists the built-in lists in their own section, and says what an empty tenant has", () => {
    const out = html(
      createElement(PolicyTree, {
        sections: policyRows([], [{ name: "builtin:member", rules: [{ effect: "allow", actions: ["run"], resources: ["agent:*"] }] }], ""),
        loading: false,
        filtering: false,
        closed: new Set<"stored" | "config" | "builtin">(),
        onToggle: noop,
        selectedKey: "",
        selectedSection: null,
        onSelectSection: noop,
        onOpen: noop,
      }),
    );
    expect(out).toContain("no rule lists in this tenant yet");
    expect(out).toContain(">builtin:member<");
    expect(out).toContain(">built-in<");
  });

  it("opens a built-in list without save or retire, and a stored one with them", () => {
    const rules = [{ effect: "deny" as const, actions: ["invoke"], resources: ["tool:Bash"] }];
    const base = { name: "x", description: "", isNew: false, retired: false, version: 3, slots: slotsFromRules(catalog, rules) };
    const props = { catalog, onClose: noop, onSaved: noop, onRetired: noop, onSimulate: noop };
    const builtin = html(createElement(PolicyEditor, { ...props, initial: { ...base, builtin: true } }));
    expect(builtin).not.toContain(">Save</button>");
    expect(builtin).not.toContain(">Retire</button>");
    expect(builtin).toContain("Simulate unsaved");
    const stored = html(createElement(PolicyEditor, { ...props, initial: { ...base, builtin: false } }));
    expect(stored).toContain(">Save</button>");
    expect(stored).toContain(">Retire</button>");
    // The text view mirrors the rules in YAML.
    expect(stored).toContain("- effect: deny");
  });
});

describe("bindings", () => {
  const b = (over: Partial<AclBinding>): AclBinding => ({ binding_id: "1", acl: "l", subject_kind: "user", subject_id: "alice", created_at: "", ...over });
  const now = Date.parse("2026-10-23T12:00:00Z");

  it("shows never for no expiry, an expired binding as expired, and names a tenant-wide one", () => {
    const one = (x: AclBinding) => html(createElement(BindingDetail, { b: x, now, onSelectList: noop, onRemove: noop }));
    expect(one(b({}))).toContain(">never<");
    expect(one(b({}))).toContain(">Remove</button>");
    expect(one(b({ expires_at: "2026-10-01T00:00:00Z" }))).toContain(">expired<");
    expect(one(b({ subject_kind: "tenant", subject_id: undefined }))).toContain("whole tenant");
  });

  it("groups bindings under their list, by subject kind, and filters on list or subject", () => {
    const rows = [
      b({ binding_id: "1", acl: "zeta", subject_kind: "group", subject_id: "support" }),
      b({ binding_id: "2", acl: "alpha", subject_kind: "tenant", subject_id: undefined }),
      b({ binding_id: "3", acl: "alpha", subject_kind: "user", subject_id: "bob" }),
    ];
    const g = groupBindings(rows, "");
    expect(g.map((x) => x.acl)).toEqual(["alpha", "zeta"]);
    expect(g[0]!.rows.map((x) => x.subject_kind)).toEqual(["user", "tenant"]);
    expect(groupBindings(rows, "SUPP").map((x) => x.acl)).toEqual(["zeta"]);
  });

  it("marks an expired binding in the list", () => {
    const out = html(
      createElement(BindingTree, {
        grouped: groupBindings([b({ expires_at: "2026-10-01T00:00:00Z" })], ""),
        filtering: false,
        closed: new Set<string>(),
        onToggle: noop,
        selection: null,
        onSelect: noop,
        now,
      }),
    );
    expect(out).toContain(">expired<");
    expect(out).toContain(">alice<");
  });
});

describe("groups", () => {
  const m = (group: string, kind: "user" | "group", id: string): GroupMember => ({ group, member_kind: kind, member_id: id, added_at: "" });
  const idx = { support: [m("support", "user", "alice"), m("support", "group", "temps")], temps: [m("temps", "user", "carol")] };

  it("counts direct and effective members per group, and sorts a group by where it comes from", () => {
    expect(memberCounts("support", idx)).toEqual({ users: 1, groups: 1, effective: 2 });
    expect(memberCounts("nobody", idx)).toEqual({ users: 0, groups: 0, effective: 0 });
    expect(groupSection({ name: "support" })).toBe("stored");
    expect(groupSection({ name: "okta-eng", external_id: "okta:1" })).toBe("external");
    expect(groupSection({ name: "family", source: "config" })).toBe("config");
  });

  it("offers member edits and Delete on a stored group, and neither on an external one", () => {
    const detail = (group: { name: string; external_id?: string }) =>
      html(
        createElement(GroupDetail, {
          group,
          idx,
          allGroups: ["support", "temps"],
          onSelectSection: noop,
          onChanged: async () => {},
          onDelete: noop,
        }),
      );
    const stored = detail({ name: "support" });
    expect(stored).toContain(">Delete</button>");
    expect(stored).toContain('aria-label="Remove user alice"');
    expect(stored).toContain('aria-label="member id"');
    const external = detail({ name: "support", external_id: "okta:1" });
    expect(external).toContain("Managed by an identity provider");
    expect(external).not.toContain('aria-label="member id"');
    expect(external).not.toContain("Remove user alice");
  });

  it("draws the nesting and the effective users with how each is reached", () => {
    expect(html(createElement(MembershipTree, { node: membershipTree("support", idx) }))).toContain("<code>temps</code>");
    const eff = html(createElement(EffectiveMembers, { group: "support", idx }));
    expect(eff).toContain("<code>alice</code><span class=\"settings-muted\"> — direct</span>");
    expect(eff).toContain("<code>carol</code><span class=\"settings-muted\"> — via temps</span>");
  });
});

describe("simulator answers", () => {
  it("shows the decision, what no-match means in the mode, and the rule trail", () => {
    const out = html(
      createElement(SavedAnswer, {
        decision: { decision: false, outcome: "no_match", mode: "compat" },
        explain: {
          decision: { decision: false, outcome: "no_match", mode: "compat" },
          traces: [{ acl: "interns", rule: 0, effect: "deny", matched: false, why: "action not listed" }],
          applied_bindings: [{ acl: "interns", subject_kind: "group", subject_id: "temps" }],
          groups: ["temps"],
          missing_acls: ["ghost"],
        },
      }),
    );
    expect(out).toContain("no rule matched");
    expect(out).toContain("in compat mode the token’s scopes decide");
    expect(out).toContain("action not listed");
    expect(out).toContain("<code>interns</code> → group temps");
    expect(out).toContain("bound but not found");
  });

  it("compares now against the draft and says when the draft changes the answer", () => {
    const out = html(
      createElement(DraftAnswer, {
        missing: [],
        result: {
          request: {},
          now: { decision: false, outcome: "no_match", mode: "compat" },
          with_draft: {
            decision: false,
            outcome: "deny",
            mode: "compat",
            reasons: [
              { acl: "interns", rule: 0, effect: "deny" },
              { acl: "builtin:member", rule: 2, effect: "allow" },
            ],
          },
          changed: true,
        },
      }),
    );
    expect(out).toContain("the draft changes the answer");
    expect(out).toContain("<code>interns</code> rule 0 (deny)");
    // The allow the deny overrode is not presented as deciding it.
    expect(out).not.toContain("builtin:member");
  });
});
