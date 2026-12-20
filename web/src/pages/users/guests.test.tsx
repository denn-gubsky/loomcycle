// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Guest } from "../../api";
import UsersView from "../UsersView";
import { guestChanges, localInput } from "./guests";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const at = "2027-03-01T09:30:15Z";
const gil: Guest = {
  tenant_id: "acme", subject: "guest:engineers:gil", home_tenant: "engineers", home_subject: "gil", display_name: "Gil",
  access_mode: "tenant", groups: ["deployers"], expires_at: at, note: "ticket-7", created_at: at, created_by: "root", live: true,
};

describe("guestChanges", () => {
  const same = { groups: ["deployers"], expires: localInput(at), note: "ticket-7" };
  it("sends nothing for an untouched form, though its expiry has no seconds", () => {
    expect(guestChanges(gil, same)).toEqual({});
  });
  it("sends only what changed, and null to remove the expiry", () => {
    expect(guestChanges(gil, { ...same, note: " ticket-8 " })).toEqual({ note: "ticket-8" });
    expect(guestChanges(gil, { ...same, expires: "" })).toEqual({ expires_at: null });
    expect(guestChanges(gil, { ...same, groups: [] })).toEqual({ groups: [] });
    expect(guestChanges(gil, { ...same, expires: "nonsense" })).toBe("bad_expiry");
  });
});

describe("guests on the Users page", () => {
  let root: Root;
  let host: HTMLElement;
  let calls: { method: string; url: string; body?: unknown }[];
  let guests: Response | Guest[];

  beforeEach(() => {
    calls = [];
    guests = [gil];
    vi.stubGlobal("confirm", () => true);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
        if (method !== "GET") {
          calls.push({ method, url, body: init?.body ? JSON.parse(init.body as string) : undefined });
          return method === "DELETE" ? new Response(null, { status: 204 }) : json(gil);
        }
        if (url.startsWith("/v1/_users/guests")) return Array.isArray(guests) ? json({ guests }) : guests.clone();
        if (url.endsWith("/tokens") || url.includes("/tokens?")) return json({ subject: "x", tokens: [] });
        if (url.startsWith("/v1/_users"))
          return json({
            users: [gil.subject, "zoe"].map((user_id) => ({
              user_id, registered: true, status: "active", access_mode: "tenant", running_count: 0, total_count: 0, last_started_at: at,
            })),
          });
        if (url.startsWith("/v1/_groups/")) return json({ group: { name: "deployers" }, members: [] });
        if (url.startsWith("/v1/_groups")) return json({ groups: [{ name: "deployers" }] });
        if (url.startsWith("/v1/_aclbinding")) return json({ bindings: [] });
        return new Response("", { status: 404 });
      }),
    );
  });
  afterEach(() => {
    act(() => root.unmount());
    host.remove();
    vi.unstubAllGlobals();
  });

  const settle = async () => {
    for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
  };
  const open = async () => {
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
    await act(async () =>
      root.render(
        <MemoryRouter initialEntries={["/users"]}>
          <Routes>
            <Route element={<Outlet context={{ focusTenant: "acme" }} />}>
              <Route path="users" element={<UsersView />} />
            </Route>
          </Routes>
        </MemoryRouter>,
      ),
    );
    await settle();
  };
  const button = (text: string) => [...host.querySelectorAll("button")].find((b) => b.textContent === text);
  const click = async (el?: HTMLElement | null) => {
    expect(el).toBeTruthy();
    await act(async () => el!.click());
    await settle();
  };
  const type = async (label: string, value: string) => {
    const input = [...host.querySelectorAll("label")].find((l) => l.textContent?.startsWith(label))!.querySelector("input")!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
  };

  it("marks a guest and names its home; a local user has neither", async () => {
    await open();
    const rows = [...host.querySelectorAll(".etree-row")];
    expect(rows.find((r) => r.textContent?.includes(gil.subject))!.querySelector(".console-mark")?.textContent).toBe("guest · engineers");
    expect(host.querySelector(".console-meta-grid")?.textContent).toContain("engineers");
    expect(button("Delete")).toBeUndefined();
    await click(rows.find((r) => r.textContent?.includes("zoe")) as HTMLElement);
    expect(button("Delete")).toBeTruthy();
    expect(button("Remove guest")).toBeUndefined();
  });

  it("ends the membership instead of deleting the user, in the focused tenant", async () => {
    await open();
    await click(button("Remove guest"));
    expect(calls).toEqual([{ method: "DELETE", url: "/v1/_users/guests/guest%3Aengineers%3Agil?tenant=acme", body: undefined }]);
  });

  it("admits a person", async () => {
    await open();
    await click(button("+ Guest"));
    await click(button("Admit"));
    expect(calls).toEqual([]); // the home is required
    await type("home tenant", "engineers");
    await type("home subject", " gil ");
    await click(host.querySelector<HTMLInputElement>("input[type=checkbox]"));
    await click(button("Admit"));
    expect(calls).toEqual([
      {
        method: "POST",
        url: "/v1/_users/guests?tenant=acme",
        body: { home_tenant: "engineers", home_subject: "gil", access_mode: "tenant", groups: ["deployers"] },
      },
    ]);
  });

  it("changes only the field that was edited", async () => {
    await open();
    await click(button("Edit membership"));
    await type("note", "ticket-8");
    await click(button("Save"));
    expect(calls).toEqual([
      { method: "PATCH", url: "/v1/_users/guests/guest%3Aengineers%3Agil?tenant=acme", body: { note: "ticket-8" } },
    ]);
  });

  it("offers nothing about guests where the deployment has them off", async () => {
    guests = new Response("404 page not found", { status: 404 });
    await open();
    expect(button("+ Guest")).toBeUndefined();
    expect(host.querySelector(".settings-error")).toBeNull();
    expect(button("Delete")).toBeTruthy();
  });

  it("still lists the users when the guests cannot be read, and says so", async () => {
    guests = new Response(JSON.stringify({ code: "guest_list_failed", error: "boom" }), { status: 500 });
    await open();
    expect(host.querySelector(".settings-error")?.textContent).toContain("boom");
    expect(host.querySelectorAll(".etree-row").length).toBeGreaterThan(2);
  });
});
