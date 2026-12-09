// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import uk from "../i18n/locales/uk";
import { VolumeDownloadButton } from "./VolumeDownloadButton";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const route = "/v1/volumes/docs/files/board/minutes%20v2.pdf";

async function clickDownload(status: number, locale?: "uk"): Promise<{ host: HTMLElement; fetchMock: ReturnType<typeof vi.fn> }> {
  const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
    status === 200 ? new Response("%PDF", { status }) : new Response('{"error":"not found"}', { status, statusText: "Not Found" }),
  );
  vi.stubGlobal("fetch", fetchMock);
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  const button = <VolumeDownloadButton downloadPath={route} />;
  act(() =>
    root!.render(
      locale ? (
        <LoomcycleI18nProvider locale={locale} catalogs={[uk]}>
          {button}
        </LoomcycleI18nProvider>
      ) : (
        button
      ),
    ),
  );
  await act(async () => host!.querySelector("button")!.click());
  for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
  return { host, fetchMock };
}

describe("VolumeDownloadButton", () => {
  it("fetches the volume route with the session and shows no error", async () => {
    vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:x");
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
    const { host, fetchMock } = await clickDownload(200);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(String(fetchMock.mock.calls[0][0])).toContain(route);
    expect(fetchMock.mock.calls[0][1]?.credentials).toBe("same-origin");
    expect(host.querySelector(".err")).toBeNull();
  });

  it("reads a 404 as not available to the viewer, not a raw error", async () => {
    const { host } = await clickDownload(404);
    expect(host.querySelector(".err")?.textContent?.trim()).toBe("not available to you");
  });

  it("says so in Ukrainian", async () => {
    const { host } = await clickDownload(404, "uk");
    expect(host.querySelector(".err")?.textContent?.trim()).toBe("вам недоступно");
    expect(host.querySelector("button")?.textContent).toBe("завантажити");
  });
});
