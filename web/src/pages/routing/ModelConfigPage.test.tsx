// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ModelConfigLayer, ModelConfigResult, ModelConfigView, Principal } from "../../api";
import RoutingView from "../RoutingView";
import fixture from "./views.fixture.json";

// The page mounted for real against a stub that answers as the server does: what
// is under test is which calls an edit turns into.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const inherited = (fixture as unknown as { inherited: ModelConfigView }[])[0]!.inherited;

const operator: Principal = { tenant_id: "acme", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false };
const admin: Principal = { ...operator, scopes: ["substrate:admin"], is_admin: true };

function config(over: Partial<ModelConfigResult> = {}): ModelConfigResult {
  return {
    scope: "tenant",
    tenant: "acme",
    revision: 4,
    layer: {},
    inherited,
    effective: inherited,
    can_edit: true,
    policy: { self_service: true, providers: ["*"], models: ["*"], own_providers: false, operator_key: "allow" },
    providers: [
      { id: "primary", driver: "openai", key: "tenant", key_name: "PRIMARY_API_KEY", reachable: true },
      { id: "secondary", driver: "openai", key: "operator", reachable: false },
    ],
    agents: [
      { name: "writer", tier: "middle", provider: "primary", model: "model-a" },
      { name: "pinned", fixed: true, provider: "primary", model: "model-a" },
    ],
    ...over,
  };
}

type Call = { method: string; url: string; body?: Record<string, unknown> };
type Answer = [status: number, body: unknown] | Promise<[status: number, body: unknown]>;

let calls: Call[];
// Overrides of the stub, keyed "METHOD path" without the query.
let answers: Record<string, (c: Call) => Answer>;

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  calls = [];
  answers = {};
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const c: Call = { method: init?.method ?? "GET", url: String(input), body: typeof init?.body === "string" ? JSON.parse(init.body) : undefined };
      calls.push(c);
      const hit = answers[`${c.method} ${c.url.split("?")[0]}`];
      const [status, body] = hit
        ? await hit(c)
        : c.url.startsWith("/v1/_model_config")
          ? [200, config()]
          : c.url.startsWith("/v1/_routing")
            ? [200, { generated_at: new Date().toISOString(), admin: false, user_tiers: [{ name: "", tiers: [{ tier: "middle", cascade: [{ provider: "primary", model: "model-a", primary: true, available: true }] }] }] }]
            : [200, {}];
      return new Response(JSON.stringify(body), { status });
    }),
  );
});

let root: Root | undefined;
let el: HTMLElement;
afterEach(() => {
  act(() => root?.unmount());
  el?.remove();
  root = undefined;
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function mount(principal: Principal | null = operator) {
  el = document.createElement("div");
  document.body.appendChild(el);
  root = createRoot(el);
  await act(async () =>
    root!.render(
      <MemoryRouter>
        <Routes>
          <Route element={<Outlet context={{ principal }} />}>
            <Route path="/" element={<RoutingView />} />
          </Route>
        </Routes>
      </MemoryRouter>,
    ),
  );
  await settle();
}

const button = (name: string): HTMLButtonElement => {
  const b = [...el.querySelectorAll("button")].find((x) => x.textContent?.trim() === name || x.getAttribute("aria-label") === name);
  if (!b) throw new Error(`no "${name}" button in: ${el.textContent}`);
  return b;
};
const has = (name: string) => [...el.querySelectorAll("button")].some((x) => x.textContent?.trim() === name || x.getAttribute("aria-label") === name);

async function click(b: HTMLElement) {
  await act(async () => b.click());
  await settle();
}

/** Selects a tree row by its path of names. */
async function open(...path: string[]) {
  let scope: Element = el.querySelector('[role="tree"]')!;
  let item: Element | undefined;
  for (const name of path) {
    item = [...scope.querySelectorAll('[role="treeitem"]')].find((x) => x.querySelector(":scope > .etree-row > .etree-name")?.textContent === name);
    if (!item) throw new Error(`no row "${name}" in: ${scope.textContent}`);
    scope = item;
  }
  await click(item!.querySelector<HTMLElement>(":scope > .etree-row")!);
}

async function type(input: HTMLInputElement | HTMLSelectElement, value: string) {
  const proto = input instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
  await act(async () => {
    Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(input, value);
    input.dispatchEvent(new Event(input instanceof HTMLSelectElement ? "change" : "input", { bubbles: true }));
  });
  await settle();
}

async function pick(provider: string | null, model: string, submit: string) {
  const form = el.querySelector<HTMLFormElement>(".routing-picker")!;
  if (provider) await type(form.querySelector("select")!, provider);
  await type(form.querySelector("input")!, model);
  await click([...form.querySelectorAll("button")].find((b) => b.textContent === submit)!);
}

const patches = () => calls.filter((c) => c.method === "PATCH");
const text = () => el.textContent ?? "";

describe("the routing page as an editor", () => {
  it("adds a model to a tier, checks it, and saves it as one change of the version it read", async () => {
    answers["GET /v1/_model_config/providers/secondary/models"] = () => [200, config({ models: ["model-b", "model-z"] })];
    answers["PATCH /v1/_model_config"] = (c) =>
      c.body!.dry_run
        ? [200, config({ dry_run: true, changed: true, moves: [{ from: "primary/model-a", to: "secondary/model-z", agents: ["writer", "editor"] }], warnings: [{ path: "tiers.middle", message: "no price" }] })]
        : [200, config({ revision: 5, changed: true })];
    await mount();
    await open("default routing", "middle");
    expect(text()).toContain("followed by 1 agent");
    expect(text()).toContain("1 agent names its own model");

    await pick("secondary", "model-z", "Add");
    await click(button("Move secondary/model-z up"));
    await click(button("Move secondary/model-z up"));
    expect(text()).toContain("1 change");
    expect(patches()).toHaveLength(0);

    await click(button("Check"));
    expect(text()).toContain("2 agents move from primary/model-a to secondary/model-z");
    expect(text()).toContain("no price");

    await click(button("Save"));
    const want = { tiers: { middle: [{ provider: "secondary", model: "model-z" }, "fast", { provider: "secondary", model: "model-b" }] } };
    expect(patches().map((c) => c.body)).toEqual([
      { base_revision: 4, patch: want, dry_run: true },
      { base_revision: 4, patch: want, dry_run: false },
    ]);
    expect(text()).toContain("Saved as version 5.");
    expect(has("Save")).toBe(false);
  });

  it("drops a check's answer once the draft changes again", async () => {
    answers["PATCH /v1/_model_config"] = () => [200, config({ dry_run: true, changed: true, moves: [{ from: "a/b", to: "c/d", agents: ["writer"] }] })];
    await mount();
    await open("default routing", "middle");
    await click(button("Remove fast"));
    await click(button("Check"));
    expect(text()).toContain("1 agent moves from a/b to c/d");
    await click(button("Reset"));
    expect(text()).not.toContain("1 agent moves");
    expect(has("Save")).toBe(false);
  });

  it("puts a refusal beside the entry it is about and keeps the edit", async () => {
    answers["PATCH /v1/_model_config"] = () => [400, { code: "invalid_model_config", error: "refused", problems: [{ path: "models.fast", message: 'model "x" is not in the list the operator allows' }] }];
    await mount();
    await open("model aliases", "fast");
    await pick("primary", "x", "Use this");
    await click(button("Save"));
    expect(el.querySelector('.routing-problem[role="alert"]')?.textContent).toContain("not in the list the operator allows");
    expect(has("Save")).toBe(true);
  });

  it("carries an edit over to the version someone else saved, and does not save it by itself", async () => {
    let current = config();
    answers["GET /v1/_model_config"] = () => [200, current];
    answers["PATCH /v1/_model_config"] = (c) => {
      if (c.body!.base_revision === 5) return [200, config({ revision: 6 })];
      const layer: ModelConfigLayer = { tiers: { high: ["fast"] } };
      current = config({ revision: 5, layer });
      return [409, { code: "revision_conflict", error: "changed since base_revision" }];
    };
    await mount();
    await open("model aliases", "fast");
    await pick("primary", "x", "Use this");
    await click(button("Save"));
    expect(text()).toContain("Someone else saved a change");
    expect(patches()).toHaveLength(1);
    await click(button("Save"));
    expect(patches()[1]!.body).toEqual({ base_revision: 5, patch: { models: { fast: { provider: "primary", model: "x" } } }, dry_run: false });
  });

  it("takes an entry of the tenant's out with null, so that the inherited one shows again", async () => {
    const layer: ModelConfigLayer = { models: { fast: { provider: "secondary", model: "model-c" } } };
    answers["GET /v1/_model_config"] = () => [200, config({ layer, effective: { ...inherited, models: { ...inherited.models, fast: { provider: "secondary", model: "model-c", source: "tenant" } } } })];
    await mount();
    await open("model aliases", "fast");
    expect(text()).toContain("model-c");
    await click(button("Reset"));
    await click(button("Save"));
    expect(patches()[0]!.body!.patch).toEqual({ models: null });
  });

  it("keeps an edit made while a save is on its way", async () => {
    let done = (_: [number, unknown]) => {};
    let current = config();
    answers["GET /v1/_model_config"] = () => [200, current];
    answers["PATCH /v1/_model_config"] = (c) => {
      current = config({ revision: 5, layer: c.body!.patch as ModelConfigLayer });
      return new Promise((r) => (done = r));
    };
    await mount();
    await open("model aliases", "fast");
    await pick("primary", "x", "Use this");
    await click(button("Save"));
    await open("model aliases", "slow");
    await pick("primary", "y", "Use this");
    done([200, current]);
    await settle();
    expect(text()).toContain("Saved as version 5.");
    expect(text()).toContain("1 change");
    await click(button("Save"));
    expect(patches()[1]!.body).toEqual({ base_revision: 5, patch: { models: { slow: { provider: "primary", model: "y" } } }, dry_run: false });
  });

  it("does not say a conflict was settled when the newer version could not be read", async () => {
    await mount();
    answers["GET /v1/_model_config"] = () => [500, { code: "internal", error: "boom" }];
    answers["PATCH /v1/_model_config"] = () => [409, { code: "revision_conflict", error: "changed" }];
    await open("model aliases", "fast");
    await pick("primary", "x", "Use this");
    await click(button("Save"));
    expect(text()).toContain("boom");
    expect(text()).not.toContain("Someone else saved a change");
    expect(has("Save")).toBe(true);
  });

  it("has the unsaved draft again after the page was left", async () => {
    await mount();
    await open("model aliases", "fast");
    await pick("primary", "x", "Use this");
    act(() => root!.unmount());
    el.remove();
    await mount({ ...operator, subject: "someone-else" });
    expect(has("Save")).toBe(false);
    act(() => root!.unmount());
    el.remove();
    await mount();
    expect(text()).toContain("1 change");
    await click(button("Discard"));
    act(() => root!.unmount());
    el.remove();
    await mount();
    expect(has("Save")).toBe(false);
  });

  it("leaves an emptied number box empty, and does not save over one it cannot read", async () => {
    const pro = (n: number) => ({ ...inherited, user_tiers: { default: { ...inherited.user_tiers.default!, retry_attempts: n } } });
    answers["GET /v1/_model_config"] = () => [200, config({ layer: { user_tiers: { default: { retry_attempts: 3 } } }, effective: pro(3) })];
    await mount();
    await open("user tiers", "default");
    const box = () => [...el.querySelectorAll<HTMLLabelElement>("label")].find((l) => l.textContent === "repeats of a failed call")!.querySelector("input")!;
    box().focus();
    await type(box(), "");
    expect(box().value).toBe("");
    await type(box(), "5");
    expect(box().value).toBe("5");
    await type(box(), "1,250");
    await click(button("Save"));
    expect(patches()).toHaveLength(0);
    expect(text()).toContain("Write a whole number");
    await type(box(), "7");
    await click(button("Save"));
    expect(patches()[0]!.body!.patch).toEqual({ user_tiers: { default: { retry_attempts: 7 } } });
  });

  it("takes a price away when its last number is cleared, instead of making the model free", async () => {
    await mount();
    await open("model aliases", "fast");
    const box = () => [...el.querySelectorAll<HTMLLabelElement>(".routing-price label")].find((l) => l.textContent === "input")!.querySelector("input")!;
    await type(box(), "5");
    expect(text()).toContain("1 change");
    await type(box(), "");
    expect(has("Save")).toBe(false);
    expect(text()).toContain("no price");
  });

  it("offers an earlier version, or none, when what is stored cannot be used", async () => {
    let broken = true;
    answers["GET /v1/_model_config"] = () => [200, broken ? { scope: "tenant", tenant: "acme", revision: 4, can_edit: false, problems: [{ path: "", message: "cannot be read" }] } : config()];
    answers["GET /v1/_model_config/revisions"] = () => [200, { revisions: [{ revision: 3, action: "update" }] }];
    answers["DELETE /v1/_model_config"] = () => ((broken = false), [200, config({ revision: 5 })]);
    await mount();
    expect(text()).toContain("cannot be read");
    expect(has("version 3")).toBe(true);
    await click(button("Empty this layer"));
    expect(calls.find((c) => c.method === "DELETE")!.url).toContain("base_revision=4");
    expect(el.querySelector('[role="tree"]')).not.toBeNull();
  });

  it("asks a provider for its models once", async () => {
    await mount();
    await open("model aliases", "fast");
    await pick("primary", "x", "Use this");
    await open("model aliases", "slow");
    await pick("primary", "y", "Use this");
    expect(calls.filter((c) => c.url.includes("/providers/primary/models"))).toHaveLength(1);
  });

  it("keeps a way into the tree for the keyboard when no row is selected", async () => {
    await mount();
    await click(button("history"));
    expect(el.querySelectorAll('[role="treeitem"][tabindex="0"]')).toHaveLength(1);
  });

  it("counts only the agents that follow a tier, and names those a change moves", async () => {
    answers["GET /v1/_model_config"] = () => [200, config({ agents: [{ name: "writer", tier: "middle" }, { name: "own-list", tier: "middle", fixed: true }] })];
    answers["PATCH /v1/_model_config"] = () => [200, config({ dry_run: true, changed: true, moves: [{ from: "a/b", to: "c/d", agents: ["writer"] }] })];
    await mount();
    await open("default routing", "middle");
    expect(text()).toContain("followed by 1 agent");
    await click(button("Remove fast"));
    await click(button("Check"));
    expect(el.querySelector(".routing-moves details")!.textContent).toContain("writer");
  });

  it("can show again a name that is hidden here and gone below", async () => {
    answers["GET /v1/_model_config"] = () => [200, config({ layer: { hide: { models: ["old"] } } })];
    await mount();
    await open("model aliases", "old");
    await click(button("Show again"));
    await click(button("Save"));
    expect(patches()[0]!.body!.patch).toEqual({ hide: null });
  });

  it("tries a model and says what it cost, or that it has no price", async () => {
    answers["POST /v1/_model_config:test"] = () => [200, config({ test: { ok: true, provider: "primary", model: "model-a", answer: "hello", duration_ms: 1500, input_tokens: 5, output_tokens: 3 } })];
    await mount();
    await open("model aliases", "fast");
    await click(button("Try it"));
    expect(calls.find((c) => c.url.includes(":test"))!.body).toEqual({ provider: "primary", model: "model-a" });
    expect(text()).toContain("hello");
    expect(text()).toContain("1.5 s · 8 tokens · no price, cost not counted");
  });

  it("edits a price without losing the fields it does not show", async () => {
    const priced = { ...inherited, pricing: { ...inherited.pricing, models: { "primary/model-a": { input: 10, per_minute: 2, source: "yaml" as const } } } };
    answers["GET /v1/_model_config"] = () => [200, config({ inherited: priced, effective: priced })];
    await mount();
    await open("model aliases", "fast");
    const box = [...el.querySelectorAll<HTMLLabelElement>(".routing-price label")].find((l) => l.textContent === "output")!.querySelector("input")!;
    await type(box, "0.");
    expect(box.value).toBe("0.");
    await type(box, "0.5");
    await click(button("Save"));
    expect(patches()[0]!.body!.patch).toEqual({ pricing: { models: { "primary/model-a": { input: 10, per_minute: 2, output: 0.5, currency: "USD" } } } });
  });

  it("offers no change where the tenant may not make one", async () => {
    answers["GET /v1/_model_config"] = () => [200, config({ can_edit: false })];
    await mount();
    await open("default routing", "middle");
    expect(el.querySelector(".routing-picker")).toBeNull();
    for (const name of ["Hide", "Try it", "new alias", "Remove fast"]) expect(has(name)).toBe(false);
  });

  it("restores a version only after showing what it would do", async () => {
    answers["GET /v1/_model_config/revisions"] = (c) => [200, config({ revisions: [{ revision: 2, action: "update", created_by: "ops", ...(c.url.includes("revision=2") ? { layer: { tiers: { low: ["fast"] } } } : {}) }] })];
    answers["POST /v1/_model_config:restore"] = (c) => [200, config({ dry_run: c.body!.dry_run === true, changed: true, moves: [{ from: "a/b", to: "c/d", agents: ["writer"] }] })];
    await mount();
    await click(button("history"));
    await click(button("version 2"));
    expect(text()).toContain("1 agent moves from a/b to c/d");
    await click(button("Restore version 2"));
    expect(calls.filter((c) => c.url.includes(":restore")).map((c) => c.body)).toEqual([
      { revision: 2, base_revision: 4, dry_run: true },
      { revision: 2, base_revision: 4, dry_run: false },
    ]);
  });
});

describe("a provider of the tenant's own", () => {
  const allowed = { self_service: true, providers: ["*"], models: ["*"], own_providers: true, operator_key: "allow" as const };
  const field = (label: string) => [...el.querySelectorAll<HTMLLabelElement>(".routing-provider-form label")].find((l) => l.querySelector("span")?.textContent === label)!.querySelector("input")!;
  const fill = async (key: string) => {
    await click(button("add a provider"));
    await type(field("name"), "acme-gateway");
    await type(field("address"), "https://llm.acme.example/v1");
    if (key) await type(field("key"), key);
    await click(button("Create"));
  };
  const creates = () => calls.filter((c) => c.url === "/v1/_credentialdef" && c.body!.op === "create");
  let held: { name: string }[];
  beforeEach(() => {
    held = [];
    answers["GET /v1/_model_config"] = () => [200, config({ policy: allowed })];
    answers["POST /v1/_credentialdef"] = (c) => [200, c.body!.op === "list" ? { scope: "tenant", credentials: held } : {}];
  });

  it("is added with its key in a new credential, for its address alone, and never in the document", async () => {
    await mount();
    await fill("sk-secret");
    const stored = creates()[0]!.body! as { name: string };
    expect(stored).toEqual({ op: "create", scope: "tenant", name: expect.stringMatching(/^OWN_PROVIDER_ACME_GATEWAY_KEY_[0-9A-F]{8}$/), value: "sk-secret", allowed_urls: ["https://llm.acme.example/v1"] });
    expect(JSON.stringify({ ...sessionStorage })).not.toContain("sk-secret");
    expect(text()).toContain("https://llm.acme.example/v1");
    expect(button("List its models").disabled).toBe(true);
    await open("default routing", "middle");
    await pick("acme-gateway", "llama-70b", "Add");
    expect(calls.filter((c) => c.url.includes("/providers/acme-gateway/"))).toHaveLength(0);
    await click(button("Save"));
    expect(patches()[0]!.body!.patch).toEqual({
      providers: { "acme-gateway": { driver: "openai", base_url: "https://llm.acme.example/v1", credential: stored.name } },
      tiers: { middle: ["fast", { provider: "secondary", model: "model-b" }, { provider: "acme-gateway", model: "llama-70b" }] },
    });
  });

  it("keeps the saved key until the change of key and address is saved", async () => {
    const saved = { driver: "openai" as const, base_url: "https://old.acme.example/v1", credential: "OWN_PROVIDER_ACME_GATEWAY_KEY_00000000" };
    answers["GET /v1/_model_config"] = () => [
      200,
      config({ policy: allowed, layer: { providers: { "acme-gateway": saved } }, providers: [...config().providers!, { id: "acme-gateway", driver: "openai", key: "tenant", key_name: saved.credential, own: true }] }),
    ];
    await mount();
    await click([...el.querySelectorAll<HTMLElement>('[role="treeitem"]')].find((x) => x.textContent?.startsWith("acme-gateway"))!.querySelector<HTMLElement>(".etree-name")!);
    await type(field("address"), "https://new.acme.example/v1");
    await type(field("new key"), "sk-new");
    await click(button("Use this"));
    const names = creates().map((c) => (c.body as { name: string }).name);
    expect(names).toHaveLength(1);
    expect(names[0]).not.toBe(saved.credential);
    await click(button("Save"));
    expect(patches()[0]!.body!.patch).toEqual({ providers: { "acme-gateway": { base_url: "https://new.acme.example/v1", credential: names[0] } } });
  });

  it("wants a key or to be told that none is needed, and can be taken out again", async () => {
    await mount();
    await fill("");
    expect(field("key").required).toBe(true);
    await click(field("This address takes no key"));
    if (has("Create")) await click(button("Create"));
    expect(calls.filter((c) => c.url === "/v1/_credentialdef")).toHaveLength(0);
    expect(text()).toContain("1 change");
    await click(button("Delete"));
    expect(has("Save")).toBe(false);
  });

  it("is not offered where the policy keeps it out, and its key is not asked for in another tenant", async () => {
    answers["GET /v1/_model_config"] = () => [200, config()];
    await mount();
    expect(has("add a provider")).toBe(false);
    act(() => root!.unmount());
    el.remove();
    answers["GET /v1/_model_config"] = () => [200, config({ tenant: "globex", policy: allowed })];
    await mount(admin);
    await click(button("add a provider"));
    await type(field("name"), "gw");
    expect(el.querySelector('input[type="password"]')).toBeNull();
    expect(text()).toContain("OWN_PROVIDER_GW_KEY");
  });
});

describe("a speech alias", () => {
  it("can be pointed at another model, keeps its kind, and cannot be hidden", async () => {
    const c = config();
    const speech = { provider: "primary", model: "tts-1", kind: "synthesizer", source: "yaml" as const };
    c.effective!.models["voice"] = speech;
    c.inherited!.models["voice"] = speech;
    answers["GET /v1/_model_config"] = () => [200, c];
    await mount();
    await click([...el.querySelectorAll<HTMLElement>(".etree-name")].find((x) => x.textContent === "voice")!);
    expect(has("Hide")).toBe(false);
    expect(has("Try it")).toBe(false);
    expect(text()).toContain("per million characters");
    await pick("primary", "tts-1-hd", "Use this");
    await click(button("Save"));
    expect(patches()[0]!.body!.patch).toEqual({ models: { voice: { provider: "primary", model: "tts-1-hd", kind: "synthesizer" } } });
  });
});

describe("a media alias", () => {
  it("can be pointed at another model and priced by the file, and offers only providers that make media", async () => {
    const c = config();
    const draw = { provider: "primary", model: "img-1", kind: "image_generator", source: "yaml" as const };
    c.effective!.models["draw"] = draw;
    c.inherited!.models["draw"] = draw;
    c.effective!.pricing.models["primary/img-1"] = { per_piece: 0.04, source: "yaml" } as never;
    answers["GET /v1/_model_config"] = () => [200, c];
    await mount();
    await click([...el.querySelectorAll<HTMLElement>(".etree-name")].find((x) => x.textContent === "draw")!);
    expect(has("Hide")).toBe(false);
    expect(has("Try it")).toBe(false);
    expect(text()).toContain("0.04 USD per file");
    await pick("primary", "img-2", "Use this");
    const perFile = [...el.querySelectorAll<HTMLLabelElement>(".routing-price-fields label")].find((l) => l.textContent!.includes("per file"))!;
    await type(perFile.querySelector("input")!, "0.05");
    await click(button("Save"));
    expect(patches()[0]!.body!.patch).toEqual({
      models: { draw: { provider: "primary", model: "img-2", kind: "image_generator" } },
      pricing: { models: { "primary/img-2": { per_piece: 0.05, currency: "USD" } } },
    });
  });
});

describe("an admin", () => {
  it("edits the layer on screen, not the tenant typed since", async () => {
    answers["GET /v1/_model_config"] = (c) => [200, c.url.includes("scope=deployment") ? config({ scope: "deployment", tenant: undefined, policy: undefined }) : config({ tenant: new URLSearchParams(c.url.split("?")[1]).get("tenant") ?? "acme" })];
    await mount(admin);
    const box = el.querySelector<HTMLInputElement>(".telemetry-tenant input")!;
    await type(box, "globex");
    await click(button("Load"));
    await type(box, "initech");
    await open("model aliases", "fast");
    // A half-made change holds the choice of tenant.
    await pick("primary", "x", "Use this");
    expect(button("Load").disabled).toBe(true);
    await click(button("Save"));
    expect(patches()[0]!.url).toBe("/v1/_model_config?tenant=globex");

    await click(button("Deployment"));
    expect(text()).toContain("every tenant inherits this");
    await pick("primary", "y", "Use this");
    await click(button("Save"));
    expect(patches()[1]!.url).toBe("/v1/_model_config?scope=deployment");
  });

  it("of no tenant starts on the deployment's layer", async () => {
    answers["GET /v1/_model_config"] = (c) =>
      c.url.includes("scope=deployment") ? [200, config({ scope: "deployment", tenant: undefined, policy: undefined })] : [400, { code: "bad_request", error: "name the tenant, or use scope deployment" }];
    await mount(null);
    expect(text()).toContain("every tenant inherits this");
    expect(el.querySelector(".settings-error")).toBeNull();
  });

  it("stores only the policy fields that were changed", async () => {
    answers["GET /v1/_model_config"] = () => [200, config({ stored_policy: { operator_key: "deny" } })];
    await mount(admin);
    await open("what the tenant may change");
    await type([...el.querySelectorAll<HTMLLabelElement>("label")].find((l) => l.textContent?.startsWith("models it may name"))!.querySelector("input")!, "model-*, gpt-*");
    await click(button("Save policy"));
    const put = calls.find((c) => c.method === "PUT")!;
    expect(put.url).toBe("/v1/_model_config/policy?tenant=acme");
    expect(put.body).toEqual({ policy: { operator_key: "deny", models: ["model-*", "gpt-*"] } });
  });
});

describe("the default model", () => {
  it.each([
    ["none is set", {}, "none set", false],
    ["one is set", { provider: "primary", model: "model-a" }, "primary/model-a", true],
  ] as const)("is named when %s", async (_, defaults, shown, by) => {
    const view = { ...inherited, defaults: { ...defaults, source: "yaml" as const } };
    answers["GET /v1/_model_config"] = () => [200, config({ inherited: view, effective: view })];
    await mount();
    expect(text()).toContain(`default model${shown}`);
    await open("defaults");
    expect(text()).toContain(shown);
    expect([...el.querySelectorAll("code")].some((c) => c.textContent === "/")).toBe(false);
    expect(text().includes("set by the configuration file")).toBe(by);
  });
});

describe("the routing page without a model configuration to read", () => {
  it("shows what runs now, as it did before", async () => {
    answers["GET /v1/_model_config"] = () => [403, { code: "forbidden", error: "no" }];
    await mount();
    expect(text()).toContain("which provider & model each tier runs now");
    expect(text()).toContain("model-a");
    expect(el.querySelector(".acl-denied, .settings-error")).toBeNull();
  });

  it("says so when the read failed for another reason", async () => {
    answers["GET /v1/_model_config"] = () => [500, { code: "internal", error: "the model configuration request failed" }];
    await mount();
    expect(text()).toContain("the model configuration request failed");
    expect(text()).toContain("model-a");
  });
});
