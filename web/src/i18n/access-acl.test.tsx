// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE, type CatalogBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import AccessView from "../pages/AccessView";
import { PolicyEditor } from "../components/access/PoliciesTab";
import { RuleEditor } from "../components/access/RuleEditor";
import SimulatorTab, { DraftAnswer, SavedAnswer } from "../components/access/SimulatorTab";
import UserAccessCell from "../components/UserAccessCell";
import { emptyRuleDraft, slotsFromRules, type AclCatalog, type Rule } from "../lib/aclRules";
import type { Principal } from "../api";

// The access-control console (RFC HQ P8e, the acl part) in the pseudo-locale:
// every catalog string comes out accented, so a plain English word left on the
// page is a literal nobody extracted. Each page is mounted against a stubbed
// server holding a representative tenant, so the populated views render.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

// Kept in English, so allowed: the server catalog's verbs, resource types,
// scopes and transports (identifiers the rules are written in), and the data
// the stub serves (subjects, group and list names, users, the tenant).
const IDENTIFIERS = [/\b(compat|shadow|enforce)\b/, /\b(run|read|spawn|invoke|write|cancel)\b/, /\b(agent|memory|tool)\b/, /\b(own|user|tenant)\b/, /\b(http|webui)\b/];
const DATA = [/chat\/support/, /\b(alice|carol|ops|support|temps|interns|family|okta|eng|acme|editors|local)\b/, /builtin:member/, /yaml-list/, /future_key/];
// The format names in the text view's picker (the glossary's "Keep in English").
const FORMATS = [/\b(YAML|JSON)\b/];
// Dates: the pseudo-locale formats them as English does.
const DATES = [/[A-Z][a-z]{2} \d{1,2}, \d{4}, \d{1,2}:\d{2} [AP]M/];
// The console's shared parts (components/console: the pane collapse button, a
// tree row's expander, the breadcrumb) belong to another area's PR.
const CONSOLE_PARTS = [/Collapse the/, /^collapse$/, /^expand$/, /^Breadcrumb$/];
const ALLOW = [...IDENTIFIERS, ...DATA, ...FORMATS, ...DATES, ...CONSOLE_PARTS];

const catalog: AclCatalog = {
  catalog_version: 3,
  transports: ["http", "webui"],
  types: [
    { type: "agent", verbs: ["run", "read", "spawn"], type_level_only: ["read"] },
    { type: "memory", verbs: ["read", "write"], scopes: ["user", "tenant"], separator: ":" },
    { type: "tool", verbs: ["invoke"] },
    { type: "run", verbs: ["read", "cancel"], scopes: ["own", "tenant"], type_level_only: ["read", "cancel"] },
  ],
};

const rules: Rule[] = [
  {
    effect: "deny",
    actions: ["invoke"],
    resources: ["tool:Workspace"],
    when: { transport: ["http"], time: { days: ["mon", "fri"], between: ["09:00", "18:00"], tz: "UTC" }, interactive: true, depth: { max: 1 } },
  },
  // A condition this console does not know: shown raw, with why.
  { effect: "allow", actions: ["run"], resources: ["agent:*"], when: { future_key: true } as Rule["when"] },
];

const admin: Principal = {
  tenant_id: "acme",
  subject: "ops",
  scopes: ["substrate:admin"],
  is_admin: true,
  legacy: false,
  acl_mode: "shadow",
  auth: { gate: "password" },
};

function stubServer() {
  const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
  vi.stubGlobal("confirm", () => false);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.startsWith("/v1/_acldef")) {
        const op = JSON.parse(String(init?.body ?? "{}")).op;
        if (op === "catalog") return json(catalog);
        if (op === "list")
          return json({
            acls: [
              { name: "interns", rules, version: 2, source: "store" },
              { name: "yaml-list", rules: [], source: "config" },
            ],
            builtin: [{ name: "builtin:member", rules: [{ effect: "allow", actions: ["run"], resources: ["agent:*"] }] }],
          });
        if (op === "get") return json({ name: "interns", rules, version: 2 });
        if (op === "validate") return json({ valid: true, rules: 2, catalog_version: 3 });
      }
      if (url.startsWith("/v1/_aclbinding"))
        return json({
          bindings: [
            { binding_id: "b1", acl: "interns", subject_kind: "group", subject_id: "temps", created_at: "2026-10-01T00:00:00Z", created_by: "ops", expires_at: "2030-01-01T00:00:00Z" },
            { binding_id: "b2", acl: "interns", subject_kind: "tenant", created_at: "2026-10-01T00:00:00Z", except_groups: ["support"] },
            { acl: "yaml-list", subject_kind: "user", subject_id: "alice", source: "config" },
          ],
        });
      if (url.startsWith("/v1/_groups/support"))
        return json({
          name: "support",
          members: [
            { group: "support", member_kind: "user", member_id: "alice", added_at: "" },
            { group: "support", member_kind: "group", member_id: "temps", added_at: "" },
          ],
        });
      if (url.startsWith("/v1/_groups/temps"))
        return json({ name: "temps", members: [{ group: "temps", member_kind: "user", member_id: "carol", added_at: "" }] });
      if (url.startsWith("/v1/_groups/editors")) return json({ name: "editors", manager_of_gates: ["local"], members: [] });
      if (url.startsWith("/v1/_groups/")) return json({ name: "okta-eng", members: [] });
      if (url.startsWith("/v1/_groups"))
        return json({ groups: [{ name: "support" }, { name: "temps" }, { name: "okta-eng", external_id: "okta:1" }, { name: "editors", manager_of_gates: ["local"] }, { name: "family", source: "config", members: ["carol"] }] });
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
  localStorage.clear();
});

async function settle() {
  for (let i = 0; i < 10; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function render(node: ReactNode, catalogs: CatalogBundle[] = [pseudoBundle(NAMESPACE, en)], locale = PSEUDO_LOCALE) {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () =>
    root!.render(
      <LoomcycleI18nProvider locale={locale} catalogs={catalogs}>
        {node}
      </LoomcycleI18nProvider>,
    ),
  );
  await settle();
  return host;
}

const page = (section: string) => (
  <MemoryRouter initialEntries={[`/access/${section}`]}>
    <Routes>
      <Route element={<Outlet context={{ principal: admin, userId: "", focusTenant: "" }} />}>
        <Route path="access/:section" element={<AccessView />} />
      </Route>
    </Routes>
  </MemoryRouter>
);

async function click(el: HTMLElement, selector: string, text?: string, nth = 0) {
  const target = [...el.querySelectorAll<HTMLElement>(selector)].filter((x) => text === undefined || x.textContent?.includes(text))[nth];
  expect(target, `${selector} ${text ?? ""}`).toBeDefined();
  await act(async () => target!.click());
  await settle();
}

describe("the access-control console has no untranslated text", () => {
  it("TestPolicies_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(page("policies"));
    expect(el.querySelector(".etree")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // Open the stored list: the editor, its rules and the text view.
    await click(el, ".etree-row", "interns");
    expect(el.querySelector(".acl-rule")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestPolicyEditor_NewAndBuiltinPseudoLocaleLeaveNoEnglish", async () => {
    const props = { catalog, onClose: () => {}, onSaved: () => {}, onRetired: () => {}, onSimulate: () => {} };
    const slots = slotsFromRules(catalog, [rules[0]!]);
    let el = await render(
      <PolicyEditor {...props} initial={{ name: "bad name!", description: "", isNew: true, builtin: false, retired: true, slots }} />,
    );
    // An invalid new name shows its error.
    expect(el.querySelector(".settings-error")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    act(() => root?.unmount());
    el = await render(
      <PolicyEditor {...props} initial={{ name: "builtin:member", description: "", isNew: false, builtin: true, retired: false, slots }} />,
    );
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestRuleEditor_EveryInstanceAndErrorsPseudoLocaleLeaveNoEnglish", async () => {
    const stored = {
      ...emptyRuleDraft(catalog),
      actions: ["cancel"],
      resources: [
        { type: "run", scope: "own", name: "" },
        { type: "memory", scope: "user", name: "" },
      ],
      when: { ...emptyRuleDraft(catalog).when, from: "9", depthMax: "x" },
    };
    const el = await render(<RuleEditor catalog={catalog} draft={stored} index={0} count={2} onChange={() => {}} onRemove={() => {}} onMove={() => {}} />);
    expect(el.querySelector(".acl-rule-errors")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestBindings_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(page("bindings"));
    // The first binding opens on its own.
    expect(el.querySelector(".console-meta-grid, dl")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(el, ".etree-row", "yaml-list");
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // A binding with exempt groups (RFC HT).
    // interns' rows are its group binding, then its tenant-wide one.
    await click(el, "[role=treeitem]:not([aria-expanded]) > .etree-row", undefined, 1);
    expect(el.querySelector(".console-meta-grid")?.textContent).toContain("support");
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(el, ".console-toolbar-actions button.console-primary");
    const kind = el.querySelector<HTMLSelectElement>("select[aria-label]");
    expect(kind).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // The except-groups picker, and the manager-group hint.
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(kind, "group");
      kind!.dispatchEvent(new Event("change", { bubbles: true }));
    });
    const subject = el.querySelector<HTMLInputElement>('.users-form input[list="acl-binding-groups"]');
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(subject, "editors");
      subject!.dispatchEvent(new Event("input", { bubbles: true }));
    });
    expect(el.querySelector(".acl-except")).not.toBeNull();
    expect(el.querySelector('.users-form p[role="status"]')).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestGroups_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(page("groups"));
    expect(el.querySelector(".acl-members")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(el, ".etree-row", "okta-eng");
    expect(el.querySelector(".acl-members li")).toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(el, ".etree-row", "family");
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // A manager group (RFC HT): its note and mark.
    await click(el, ".etree-row", "editors");
    expect(el.querySelector(".console-detail-body .settings-help")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(el, ".console-toolbar-actions button.console-primary");
    expect(el.querySelector("form.users-form")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestSimulator_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    let el = await render(page("simulator"));
    expect(el.querySelector(".acl-sim-form")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    act(() => root?.unmount());
    // The draft box open, and both kinds of answer.
    el = await render(
      <SimulatorTab catalog={catalog} draft="" onDraft={() => {}} useDraft onUseDraft={() => {}} />,
    );
    expect(el.querySelector(".acl-sim-draft")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    act(() => root?.unmount());
    el = await render(
      <>
        <SavedAnswer
          decision={{ decision: false, outcome: "no_match", mode: "compat" }}
          explain={{
            decision: { decision: false, outcome: "no_match", mode: "compat" },
            traces: [{ acl: "interns", rule: 0, effect: "deny", matched: false, why: "" }],
            applied_bindings: [{ acl: "interns", subject_kind: "group", subject_id: "temps" }],
            groups: ["temps"],
            missing_acls: ["interns"],
          }}
        />
        <DraftAnswer
          missing={["interns"]}
          result={{
            request: {},
            now: { decision: true, outcome: "allow", mode: "enforce" },
            with_draft: { decision: false, outcome: "deny", mode: "enforce", reasons: [{ acl: "interns", rule: 0, effect: "deny" }] },
            changed: true,
          }}
        />
      </>,
    );
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestUserAccessCell_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(
      <UserAccessCell
        subject="carol"
        now={Date.parse("2026-11-01T00:00:00Z")}
        snap={{
          idx: { support: [{ group: "support", member_kind: "group", member_id: "temps", added_at: "" }], temps: [{ group: "temps", member_kind: "user", member_id: "carol", added_at: "" }] },
          bindings: [
            { binding_id: "1", acl: "interns", subject_kind: "user", subject_id: "carol", created_at: "", expires_at: "2026-10-01T00:00:00Z" },
            { binding_id: "2", acl: "interns", subject_kind: "group", subject_id: "support", created_at: "" },
            { binding_id: "3", acl: "interns", subject_kind: "tenant", created_at: "" },
          ],
        }}
      />,
    );
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });
});

describe("the access-control console in Ukrainian", () => {
  it("TestPolicies_UkrainianBundleTranslatesThePage", async () => {
    stubServer();
    const el = await render(page("policies"), [uk], "uk");
    expect(el.textContent).toContain("Політики");
    expect(el.textContent).toContain("списки правил");
    expect(el.textContent).not.toContain("Policies");
  });
});
