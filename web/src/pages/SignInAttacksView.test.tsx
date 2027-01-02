// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import type { AuthGuardView } from "../api";
import SignInAttackBanner from "../components/SignInAttackBanner";
import { NAMESPACE, en } from "../i18n/en";
import { attackNotice } from "../lib/signInAttacks";
import SignInAttacksView from "./SignInAttacksView";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const NOW = "2026-12-26T09:00:00Z";

const guard = (): AuthGuardView => ({
  mode: "observe",
  blocking: false,
  attacks: [
    { id: "atk_1", target: "bearer", running: true, started_at: NOW, active_at: NOW, surfaces: ["http", "grpc"], credentials: 900, sources: 200, guesses: 1000, would_refuse: 700, would_refuse_right: 3 },
    { id: "atk_0", target: "password:web", running: false, started_at: NOW, active_at: NOW, ended_at: NOW, surfaces: ["password"], credentials: 120, sources: 12, guesses: 150, would_refuse: 0, would_refuse_right: 0 },
  ],
  caught: [
    { id: "src_1", address: "203.0.113.7", caught_at: NOW, caught_until: NOW, target: "bearer", credentials: 10 },
    { id: "src_2", caught_at: NOW, caught_until: NOW, target: "bearer", credentials: 11 },
  ],
  alarms: [
    { id: "alm_1", kind: "attack_started", attack_id: "atk_1", target: "bearer", created_at: NOW, email: { state: "failed", at: NOW, error: "connect: refused" } },
    { id: "alm_2", kind: "caught_source_real_credential", source_id: "src_1", address: "203.0.113.7", target: "bearer", created_at: NOW },
    { id: "alm_0", kind: "attack_ended", attack_id: "atk_0", target: "password:web", created_at: NOW, seen_at: NOW, seen_by: "ann" },
  ],
  email: { host: "smtp.example.com", port: 587, tls: "starttls", username: "loom", password_env: "LOOMCYCLE_SMTP_PASSWORD", password_set: false, from: "a@b.c", to: ["ops@example.com"], last: { state: "failed", at: NOW, error: "connect: refused" } },
});

let root: Root;
let host: HTMLElement;
let calls: string[];
let view: AuthGuardView;

beforeEach(() => {
  calls = [];
  view = guard();
  vi.stubGlobal("confirm", () => true);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      calls.push(`${init?.method ?? "GET"} ${url}${url.endsWith("/release") ? " " + init?.body : ""}`);
      if (url === "/v1/_authguard") return new Response(JSON.stringify(view));
      if (url.endsWith("/email/test")) return new Response(JSON.stringify({ code: "email_failed", error: "sign-in: the server answered 535" }), { status: 502 });
      const seen = /alarms\/(.+)\/seen$/.exec(url);
      if (seen) view.alarms = view.alarms.map((a) => (a.id === seen[1] ? { ...a, seen_at: NOW, seen_by: "ann" } : a));
      return new Response(null, { status: 204 });
    }),
  );
  host = document.body.appendChild(document.createElement("div"));
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
});

async function render(node: ReactNode) {
  await act(async () => root.render(<MemoryRouter>{node}</MemoryRouter>));
  await act(async () => {});
}

async function click(text: string) {
  const b = [...host.querySelectorAll("button")].find((x) => x.textContent === text);
  expect(b, text).toBeDefined();
  await act(async () => b!.click());
  await act(async () => {});
}

describe("SignInAttackBanner", () => {
  it("shows an attack nobody marked as seen, and goes when it is", async () => {
    await render(<SignInAttackBanner />);
    const text = host.textContent ?? "";
    for (const want of ["Attack on sign-in.", "1,000 guesses from 200 addresses", "http, grpc", "blocked nothing", "right secret came from a caught address", "connect: refused"]) {
      expect(text).toContain(want);
    }
    expect(host.querySelector("a")?.getAttribute("href")).toBe("/sign-in-attacks");
    await click("Seen");
    expect(calls.filter((c) => c.endsWith("/seen"))).toEqual(["POST /v1/_authguard/alarms/alm_1/seen", "POST /v1/_authguard/alarms/alm_2/seen"]);
    expect(host.textContent).toBe("");
  });

  it("is silent without an unseen alarm, and does not say nothing was blocked when something was", () => {
    const v = guard();
    expect(attackNotice(null)).toBeNull();
    expect(attackNotice({ ...v, alarms: v.alarms.slice(2) })).toBeNull();
    expect(attackNotice({ ...v, blocking: true })?.blocking).toBe(true);
    expect(attackNotice(v)?.attacks.map((a) => a.id)).toEqual(["atk_1"]);
  });

  it("names a team whose message was stopped, and says nothing of sign-in", async () => {
    view = { ...guard(), email: undefined, attacks: [], alarms: [{ id: "alm_3", kind: "team_walk_stopped", target: "team acme/wave, channel jobs", created_at: NOW }] };
    await render(<SignInAttackBanner />);
    expect(host.textContent).toContain("A team’s message was stopped.");
    expect(host.textContent).toContain("team acme/wave, channel jobs");
    expect(host.textContent).not.toContain("only observes");
  });
});

describe("SignInAttacksView", () => {
  it("lists what was found, releases an address and says why a test email failed", async () => {
    await render(<SignInAttacksView />);
    const text = host.textContent ?? "";
    for (const want of ["203.0.113.7", "not remembered", "is not set", "smtp.example.com:587 (starttls)", "ann,", "not sent: connect: refused"]) {
      expect(text).toContain(want);
    }
    await click("Release");
    expect(calls).toContain('POST /v1/_authguard/release {"id":"src_1"}');
    expect(host.textContent).toContain("Released.");
    await click("Send a test email");
    expect(host.querySelector(".settings-error")?.textContent).toBe("The email was not sent.sign-in: the server answered 535");
  });

  it("names the setting when no email is configured", async () => {
    view = { mode: "limits", blocking: false, attacks: [], caught: [], alarms: [] };
    await render(<SignInAttacksView />);
    expect(host.textContent).toContain("auth.guard.alarm.email");
    expect(host.textContent).toContain("The search for attacks is off");
  });

  it("leaves no English in the pseudo-locale, page and banner", async () => {
    await render(
      <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
        <SignInAttackBanner />
        <SignInAttacksView />
      </LoomcycleI18nProvider>,
    );
    const data = [/\b[A-Z][a-z]{2} \d/, /\b[AP]M\b/, "http", "grpc", "password", "bearer", "ann", "loom", "connect: refused", /203\.0\.113/, /smtp\.example/, /LOOMCYCLE_/, "ops@example.com", "a@b.c", /GET \/v1/];
    expect(findUntranslatedText(host, { allow: data })).toEqual([]);
  });
});
