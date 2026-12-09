// @vitest-environment happy-dom
import { act, createElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { BindingDetail, BindingTree, NewBinding, groupBindings } from "./BindingsTab";
import { GroupDetail } from "./GroupsTab";
import ErrorNotice from "../ErrorNotice";
import { apiError } from "../../lib/apiError";
import type { AclBinding, GroupRow } from "../../api";

// RFC HT P3: the bind form's except_groups, and a password gate's manager
// groups on the Groups and Bindings pages.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const noop = () => {};
const groups: GroupRow[] = [{ name: "support" }, { name: "temps" }, { name: "editors", manager_of_gates: ["local"] }];

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function mountNewBinding() {
  const posted: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      posted.push(JSON.parse(String(init?.body ?? "{}")));
      return new Response(JSON.stringify({ binding_id: "b9", acl: "dossier", subject_kind: "tenant" }), { status: 201 });
    }),
  );
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  const created = vi.fn(async () => {});
  await act(async () =>
    root!.render(createElement(NewBinding, { lists: ["dossier"], groups, initialAcl: "dossier", onCancel: noop, onCreated: created })),
  );
  return { el: host, posted, created };
}

async function pick(el: HTMLSelectElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(el, value);
    el.dispatchEvent(new Event("change", { bubbles: true }));
  });
}

async function type(el: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(el, value);
    el.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

const kindSelect = (el: HTMLElement) => el.querySelector<HTMLSelectElement>('select[aria-label="subject kind"]')!;
const exemptBoxes = (el: HTMLElement) => [...el.querySelectorAll<HTMLInputElement>(".acl-except input[type=checkbox]")];
const bindButton = (el: HTMLElement) => el.querySelector<HTMLButtonElement>('button[type="submit"]')!;

describe("the bind form's except groups", () => {
  it("TestNewBinding_SendsTheTickedExemptGroupsOnATenantBinding", async () => {
    const { el, posted, created } = await mountNewBinding();
    // A user binding takes no exemption, so the picker is not offered.
    expect(el.querySelector(".acl-except")).toBeNull();
    await pick(kindSelect(el), "tenant");
    const boxes = exemptBoxes(el);
    expect(boxes.map((b) => b.parentElement?.textContent)).toEqual(["support", "temps", "editors"]);
    await act(async () => boxes[2]!.click());
    await act(async () => bindButton(el).click());
    await settle();
    expect(posted).toEqual([{ acl: "dossier", subject_kind: "tenant", except_groups: ["editors"] }]);
    expect(created).toHaveBeenCalledWith("dossier");
  });

  it("TestNewBinding_DropsExemptGroupsWhenTheKindTakesNone", async () => {
    const { el, posted } = await mountNewBinding();
    await pick(kindSelect(el), "tenant");
    await act(async () => exemptBoxes(el)[0]!.click());
    await pick(kindSelect(el), "token");
    expect(el.querySelector(".acl-except")).toBeNull();
    await type(el.querySelector<HTMLInputElement>('input[aria-label="subject id"]')!, "tok-1");
    await act(async () => bindButton(el).click());
    await settle();
    expect(posted).toEqual([{ acl: "dossier", subject_kind: "token", subject_id: "tok-1" }]);
  });

  it("TestNewBinding_ExplainsAManagerGroupMayNotBeBound", async () => {
    const { el, posted } = await mountNewBinding();
    await pick(kindSelect(el), "group");
    await type(el.querySelector<HTMLInputElement>('input[aria-label="subject id"]')!, "editors");
    expect(el.textContent).toContain("editors is a manager group of local: a rule list may not be bound to it.");
    expect(bindButton(el).disabled).toBe(true);
    // The bound group is no exemption from its own binding.
    expect(exemptBoxes(el).map((b) => b.parentElement?.textContent)).toEqual(["support", "temps"]);
    // The subject suggestions leave the manager group out.
    expect([...el.querySelectorAll("#acl-binding-groups option")].map((o) => o.getAttribute("value"))).toEqual(["support", "temps"]);
    await act(async () => bindButton(el).click());
    expect(posted).toEqual([]);
  });

  it("TestNewBinding_StopsTickingAtTheServersCap", async () => {
    const many: GroupRow[] = Array.from({ length: 17 }, (_, i) => ({ name: `g${i}` }));
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
    await act(async () => root!.render(createElement(NewBinding, { lists: [], groups: many, onCancel: noop, onCreated: async () => {} })));
    await pick(kindSelect(host), "tenant");
    for (const b of exemptBoxes(host).slice(0, 16)) await act(async () => b.click());
    const boxes = exemptBoxes(host);
    expect(boxes.filter((b) => b.checked)).toHaveLength(16);
    expect(boxes[16]!.disabled).toBe(true);
  });
});

describe("exempt groups and manager groups on display", () => {
  const binding: AclBinding = {
    binding_id: "1",
    acl: "dossier",
    subject_kind: "tenant",
    created_at: "",
    except_groups: ["editors", "support"],
  };

  it("TestBindingDetail_ShowsTheExemptGroups", () => {
    const out = renderToStaticMarkup(createElement(BindingDetail, { b: binding, onSelectList: noop, onRemove: noop }));
    expect(out).toContain("except groups");
    expect(out).toContain("<code>editors, support</code>");
    const tree = renderToStaticMarkup(
      createElement(BindingTree, {
        grouped: groupBindings([binding], ""),
        filtering: false,
        closed: new Set<string>(),
        onToggle: noop,
        selection: null,
        onSelect: noop,
      }),
    );
    expect(tree).toContain(">2 exempt<");
  });

  it("TestGroupDetail_ExplainsAManagerGroupAndOffersNoNesting", () => {
    const detail = (group: GroupRow) =>
      renderToStaticMarkup(
        createElement(GroupDetail, {
          group,
          idx: {},
          allGroups: groups.map((g) => g.name),
          managerOf: { editors: ["local"] },
          onSelectSection: noop,
          onChanged: async () => {},
          onDelete: noop,
        }),
      );
    const manager = detail({ name: "editors", manager_of_gates: ["local"] });
    expect(manager).toContain("The manager credential of sign-in gate local may add users to this group");
    expect(manager).toContain("manager group of");
    expect(manager).toContain('<option value="user"');
    expect(manager).not.toContain('<option value="group"');
    const plain = detail({ name: "support" });
    expect(plain).toContain('<option value="group"');
    expect(plain).not.toContain("manager credential");
    // A manager group is not offered as a group to nest.
    expect(plain).not.toContain('<option value="editors">');
    expect(plain).toContain('<option value="temps">');
  });

  it("TestErrorNotice_WordsTheExemptionAndManagerGroupRefusals", () => {
    for (const [status, code, headline] of [
      [400, "exemption_on_allow_list", "Exempt groups only fit a rule list that only denies"],
      [400, "except_group_not_found", "An exempt group does not exist in this tenant"],
      [409, "list_has_exemptions", "A binding of this list has exempt groups, so the list may not allow"],
      [409, "group_is_manager_group", "This group is a sign-in gate&#x27;s manager group"],
      [409, "manager_group_not_inert", "This manager group carries a binding, nesting or an external id"],
    ] as const) {
      const out = renderToStaticMarkup(
        createElement(ErrorNotice, { error: apiError(status, "x", JSON.stringify({ code, error: `server says ${code}` })) }),
      );
      expect(out, code).toContain(headline);
      expect(out, code).toContain(`server says ${code}`);
    }
  });
});
