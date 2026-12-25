// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { OutboundDefinition, OutboundDetail } from "./OutboundWebhooks";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const ROW = (version: number, retired: boolean) => ({
  def_id: `owd_v${version}`,
  name: "notify-crm",
  level: "tenant",
  user_id: "",
  version,
  parent_def_id: "",
  description: "",
  content_sha256: "ab",
  created_at: "2026-12-10T00:00:00Z",
  created_by: "op",
  retired,
});

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

describe("an outbound webhook's pane", () => {
  // With url_credential, url is only the public start: a pane without it
  // would show a webhook that posts to a bare host.
  it("TestOutboundDefinition_ShowsTheURLCredential", () => {
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
    act(() => root!.render(<OutboundDefinition def={{ url: "https://example.invalid", url_credential: "$cred:team-hook" }} />));
    expect(host.textContent).toContain("url_credential$cred:team-hook");
  });

  // Retiring a version that is not the active one changes nothing in the
  // name's summary (count, active pointer), so the pane must read its
  // versions again on its own after the action.
  it("TestOutboundDetail_RetiringAnInactiveVersionShowsItRetired", async () => {
    let v1Retired = false;
    vi.stubGlobal("confirm", () => true);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body)) as { op: string; def_id?: string; retired?: boolean };
        const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
        if (body.op === "retire") {
          v1Retired = body.retired === true;
          return json({ def_id: body.def_id, retired: v1Retired });
        }
        if (body.op === "list") return json({ versions: [ROW(2, false), ROW(1, v1Retired)] });
        if (body.op === "get") return json({ ...(body.def_id === "owd_v1" ? ROW(1, v1Retired) : ROW(2, false)), definition: { url: "https://example.invalid/hook" } });
        if (body.op === "deliveries") return json({ name: "notify-crm", deliveries: [] });
        return json({});
      }),
    );
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
    const entry = { name: "notify-crm", version_count: 2, live_version_count: 2, latest_version: 2, active_def_id: "owd_v2", last_updated: "" };
    await act(async () =>
      root!.render(
        <OutboundDetail level={{ level: "tenant" }} entry={entry} onSelectSection={() => {}} onNewVersion={() => {}} onChanged={() => {}} />,
      ),
    );
    await settle();
    // Open v1, then retire it.
    await act(async () => host!.querySelectorAll<HTMLButtonElement>(".integ-version")[1]!.click());
    await settle();
    await act(async () => host!.querySelector<HTMLButtonElement>(".console-detail-header button.danger")!.click());
    await settle();
    expect(v1Retired).toBe(true);
    const v1 = host.querySelectorAll(".integ-version")[1]!;
    expect(v1.querySelector(".console-mark-warn")).not.toBeNull();
  });
});
