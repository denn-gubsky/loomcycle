import { afterEach, expect, it, vi } from "vitest";
import { signOutToAnotherAccount } from "./PendingView";

afterEach(() => vi.unstubAllGlobals());

async function destination(body: object): Promise<unknown> {
  const assign = vi.fn();
  vi.stubGlobal("window", { location: { assign } });
  vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify(body), { status: 200 })));
  await signOutToAnotherAccount();
  return assign.mock.calls[0]?.[0];
}

it("signs a waiting person out to a login page that asks for another account", async () => {
  expect(await destination({})).toBe("/ui/login?another_account=1");
});

it("follows the provider's own end-session page", async () => {
  expect(await destination({ end_session_url: "https://idp.example/logout" })).toBe("https://idp.example/logout");
});
