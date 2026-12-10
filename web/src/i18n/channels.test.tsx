// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import type { CatalogBundle } from "@loomcycle/i18n/catalog";
import { DEF_FIELDS_NAMESPACE, defFieldsEnglish } from "@loomcycle/def-fields";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import ChannelsView from "../pages/ChannelsView";

// The Channels page (RFC HQ P9b) in the pseudo-locale: every catalog string
// comes out accented, so a plain English word left on the page is a literal
// nobody extracted. The page is mounted against a stubbed server with a channel
// in every section; each row is opened, each tab of a runtime channel is opened
// and its form submitted (so the result and error text set in code is checked
// too), and the create and edit modals are opened.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const NOW = "2026-12-01T10:00:00Z";

const CHANNELS = [
  {
    name: "inbox",
    description: "work items",
    source: "runtime",
    scope: "user",
    semantic: "queue",
    default_ttl: 60,
    max_messages: 100,
    hold: true,
    held_count: 2,
    hooks: { on_publish: ["redact"] },
    webhooks: [{ name: "crm", params: { topic: "orders" } }],
    awaiting_hooks_count: 1,
    message_count: 3,
    oldest_visible_at: NOW,
    newest_visible_at: NOW,
  },
  { name: "events", source: "yaml", scope: "global", semantic: "topic", message_count: 0 },
  {
    name: "_ws/ws_1/done",
    source: "workspace",
    scope: "tenant",
    message_count: 1,
    workspace: {
      id: "ws_1",
      name: "sim",
      tenant_id: "acme",
      state: "ready",
      channel: "done",
      from: "app",
      wake: true,
      listen: false,
      owner_run_id: "run_9",
      max_per_minute: 10,
      max_bytes: 4096,
      schema: { type: "object" },
    },
  },
  { name: "_system/interrupts/pending", source: "runtime", scope: "global", message_count: 0 },
  { name: "stray", source: "orphan", message_count: 1 },
  { name: "documents/abc/chunks", source: "document", message_count: 4 },
];

const MESSAGES = [
  { id: "m1", value: { hello: "world" }, published_at: NOW, published_by: "_workspace_app" },
  { id: "m2", value: { n: 2 }, published_at: NOW, published_by: "_system" },
];

function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url === "/v1/_channels" && method === "GET") return json({ channels: CHANNELS });
      if (url === "/v1/_hookdef/names") return json({ names: [{ name: "redact" }] });
      if (url.includes("/peek")) return json({ messages: MESSAGES });
      if (url.endsWith("/publish")) return json({ msg_id: "m3", visible_at: NOW });
      if (url === "/v1/_channels/_broadcast") {
        return json({
          published: 1,
          failed: 1,
          results: [
            { channel: "inbox", msg_id: "m4", visible_at: NOW },
            { channel: "nope", error: "channel not declared" },
          ],
        });
      }
      if (url === "/v1/_channels/_await") {
        return json({
          satisfied: false,
          timed_out: true,
          mode: "any",
          fired: ["inbox"],
          total_messages: 2,
          results: { inbox: { messages: MESSAGES } },
        });
      }
      if (url.endsWith("/release")) return json({ released_count: 1, still_held: 1 });
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

let root: Root | undefined;
let host: HTMLElement | undefined;
let confirmed: string[] = [];
beforeEach(() => {
  localStorage.clear();
  stubServer();
  confirmed = [];
  vi.stubGlobal("confirm", (m: string) => {
    confirmed.push(m);
    return false;
  });
});
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

const PSEUDO_CATALOGS = [pseudoBundle(NAMESPACE, en), pseudoBundle(DEF_FIELDS_NAMESPACE, defFieldsEnglish)];

async function render(catalogs: CatalogBundle[] = PSEUDO_CATALOGS, locale: string = PSEUDO_LOCALE) {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () =>
    root!.render(
      <LoomcycleI18nProvider locale={locale} catalogs={catalogs}>
        <MemoryRouter>
          <ChannelsView />
        </MemoryRouter>
      </LoomcycleI18nProvider>,
    ),
  );
  await settle();
  return host;
}

// Text the page shows that is not its to translate.
const ALLOWED: (string | RegExp)[] = [
  // components/console/parts.tsx (shared, translated by its own area): the
  // breadcrumb's label, the tree toggles and the collapse / show buttons.
  "Breadcrumb",
  /\b(collapse|expand)\b/,
  "Collapse the",
  "Show the",
  // The pseudo-locale has no dates of its own: Intl writes them in English.
  /\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\b/,
  /\b[AP]M\b/,
  // Data: channel names and descriptions, the workspace and its tenant, ids,
  // message bodies and times, a hook event and hook name, the server's
  // broadcast error, the text typed into the payload box and the browser's
  // own JSON parse error quoted in ours.
  "inbox",
  "work items",
  // An outbound webhook binding: its name and literal param.
  /\bcrm\b/,
  /\b(topic|orders)\b/,
  "events",
  "stray",
  /_ws\/\S+/,
  /_system\/\S+/,
  /documents\/\S+/,
  "@sim/done",
  /\bsim\b/,
  "acme",
  "ws_1",
  "run_9",
  "redact",
  "on_publish",
  "channel_publish",
  /^m\d$/,
  /\{[\s\S]*\}/,
  "{bad",
  /Expected property name[^\]]*/,
  /\d{4}-\d\d-\d\dT[\d:]+Z/,
  "channel not declared",
  "nope",
  // Identifiers the glossary keeps in English: field keys (scope_id, n,
  // user_id / agent_id, as the placeholder of scope_id), the scope in a
  // row mark's title (scope=user), and the wire values shown as they are on
  // the wire: sources, scopes, semantics, a workspace's state and side, the
  // await modes and the scope options.
  /\b(scope|user|agent)_id\b/,
  /scope=\w+/,
  /=(any|all|at_least)\b/,
  /^(runtime|yaml|orphan|document|workspace|user|global|tenant|agent|queue|topic|ready|any|all|at_least|n)$/,
  /\b(app|user|ready)\b/,
  // Example values in placeholders: channel names.
  "c1, c2, c3",
];

const untranslated = (el: Element) => findUntranslatedText(el, { allow: ALLOWED });

const click = async (b: Element | null | undefined) => {
  expect(b).toBeTruthy();
  await act(async () => (b as HTMLElement).click());
  await settle();
};

async function setValue(el: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  await act(async () => {
    Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(el, value);
    el.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

const primary = (el: HTMLElement) => el.querySelector<HTMLButtonElement>(".channel-form .console-primary");

describe("the Channels page leaves no English in the pseudo-locale", () => {
  it("TestChannelsView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render();
    const found = new Set(untranslated(el));

    // Open the closed section (the document feeds), then every channel's row.
    await click(el.querySelector('[role=treeitem][aria-expanded="false"] > .etree-row'));
    const leaves = () => el.querySelectorAll<HTMLElement>("[role=treeitem]:not([aria-expanded]) > .etree-row");
    expect(leaves().length).toBe(CHANNELS.length);
    for (let i = 0; i < CHANNELS.length; i++) {
      await click(leaves()[i]);
      for (const s of untranslated(el)) found.add(s);
    }

    // The runtime channel with a hold: its tabs and forms.
    const inbox = [...el.querySelectorAll<HTMLElement>("[role=tree] .etree-row")].find((r) =>
      r.textContent?.includes("inbox"),
    );
    await click(inbox);
    const tab = (i: number) => el.querySelectorAll<HTMLElement>("[role=tab]")[i];
    expect(el.querySelectorAll("[role=tab]").length).toBe(5);

    // publish: first an empty payload (the error), then a deferred publish.
    await click(tab(1));
    const payload = el.querySelector<HTMLTextAreaElement>(".channel-form textarea")!;
    await setValue(payload, "");
    await click(primary(el));
    for (const s of untranslated(el)) found.add(s);
    await setValue(payload, "{bad");
    await click(primary(el));
    expect(el.querySelector(".error-banner")).not.toBeNull();
    for (const s of untranslated(el)) found.add(s);
    await setValue(payload, '{"a":1}');
    await click(primary(el));
    expect(el.querySelector(".flash-ok")).not.toBeNull();
    for (const s of untranslated(el)) found.add(s);

    // broadcast, with user scope shown, then sent.
    await click(tab(2));
    await act(async () => {
      const sel = el.querySelector<HTMLSelectElement>(".channel-form select")!;
      sel.value = "user";
      sel.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await click(primary(el));
    for (const s of untranslated(el)) found.add(s);
    await setValue(el.querySelector<HTMLInputElement>(".channel-fan-row input")!, "alice");
    await click(primary(el));
    expect(el.querySelector(".flash-warn")).not.toBeNull();
    for (const s of untranslated(el)) found.add(s);

    // await, in at_least mode with a bad n, then sent.
    await click(tab(3));
    await act(async () => {
      const sel = el.querySelectorAll<HTMLSelectElement>(".channel-form select")[1]!;
      sel.value = "at_least";
      sel.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await setValue(el.querySelector<HTMLInputElement>('.channel-form input[type="number"]')!, "0");
    await click(primary(el));
    for (const s of untranslated(el)) found.add(s);
    await setValue(el.querySelector<HTMLInputElement>('.channel-form input[type="number"]')!, "1");
    await click(primary(el));
    expect(el.querySelector(".channel-fan-channel")).not.toBeNull();
    for (const s of untranslated(el)) found.add(s);

    // release: a bad count, then one.
    await click(tab(4));
    const count = el.querySelector<HTMLInputElement>(".channel-form input")!;
    await setValue(count, "-1");
    await click(primary(el));
    for (const s of untranslated(el)) found.add(s);
    await setValue(count, "1");
    await click(primary(el));
    expect(el.querySelector(".flash-ok")).not.toBeNull();
    for (const s of untranslated(el)) found.add(s);

    // Delete asks first: the question is the catalog's.
    await click([...el.querySelectorAll<HTMLElement>(".console-detail-header button")].find((b) => b.className === "danger"));
    expect(confirmed).toHaveLength(1);
    expect(confirmed[0]).not.toMatch(/Delete channel/);

    // The edit modal, then the create modal.
    await click(el.querySelector(".console-detail-header button:not(.danger):not(.console-primary)"));
    expect(el.querySelector(".modal")).not.toBeNull();
    // The channel's webhook binding, read back into the form, and one more row.
    expect(el.querySelectorAll(".channel-webhook-row").length).toBe(1);
    await click(el.querySelector(".channel-webhooks > .library-schema-hint-toggle"));
    expect(el.querySelectorAll(".channel-webhook-row").length).toBe(2);
    for (const s of untranslated(el)) found.add(s);
    await click(el.querySelector(".modal-buttons button"));
    await click(el.querySelector(".console-toolbar .console-primary"));
    expect(el.querySelector(".modal")).not.toBeNull();
    for (const s of untranslated(el)) found.add(s);

    expect([...found]).toEqual([]);
  });

  it("TestChannelsView_UkrainianBundleTranslates", async () => {
    const el = await render([uk], "uk");
    expect(el.querySelector("h2")?.textContent).toBe("Канали");
    expect(el.textContent).toContain("середовище виконання");
  });
});
