// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ChunkDetail, ChunkRow, Principal } from "../api";
import DocumentAssistantPanel from "./DocumentAssistantPanel";

// DocumentAssistantPanel after it became a wrapper of AgentAssistantPanel (RFC HU
// P6): it still starts doc/manager with the document's [context] block, the outline
// on the first turn only, and the same run metadata.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const run = vi.hoisted(() => ({ start: vi.fn(), send: vi.fn() }));
vi.mock("../hooks/useRunStream", () => ({
  useRunStream: () => ({
    events: [],
    status: "running",
    agentId: "",
    sessionId: "",
    runId: "",
    error: null,
    pendingInterrupt: null,
    answerInterrupt: () => {},
    awaitingInput: false,
    lastUsage: null,
    start: run.start,
    startDraft: () => {},
    attach: () => {},
    sendMessage: () => {},
    send: run.send,
    cancel: () => {},
    compact: () => {},
    reset: () => {},
  }),
}));
// The started pane: one send box the test can drive.
vi.mock("./LiveRunPane", () => ({
  default: ({ onSend }: { onSend: (t: string) => void }) => (
    <button type="button" className="steer" onClick={() => onSend("and again")} />
  ),
}));

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  vi.unstubAllGlobals();
  run.start.mockClear();
  run.send.mockClear();
});

const principal = { tenant_id: "t", subject: "ops", scopes: [], is_admin: false, legacy: false } as Principal;

describe("DocumentAssistantPanel", () => {
  it("TestDocumentAssistantPanel_StartsDocManagerWithTheDocumentContext", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ entries: [{ name: "doc/manager", in_static: true }] }), { status: 200 })));
    const chunks: ChunkRow[] = [
      { id: "c1", document_id: "d1", position: 0, title: "Root", revision: 1 },
      { id: "c2", document_id: "d1", parent_id: "c1", position: 0, title: "Intro", revision: 2 },
    ];
    const selected: ChunkDetail = { ...chunks[1], body: "Hello" };
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
    await act(async () =>
      root!.render(
        <MemoryRouter>
          <Routes>
            <Route element={<Outlet context={{ principal, userId: "" }} />}>
              <Route
                path="/"
                element={
                  <DocumentAssistantPanel
                    documentId="d1"
                    scope="user"
                    selectedChunkId="c2"
                    chunks={chunks}
                    selectedChunk={selected}
                    onChanged={() => {}}
                    onStopped={() => {}}
                  />
                }
              />
            </Route>
          </Routes>
        </MemoryRouter>,
      ),
    );
    for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
    const box = host.querySelector("textarea")!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(box, "tidy it");
      box.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => host!.querySelector<HTMLButtonElement>("button.primary")!.click());

    expect(run.start).toHaveBeenCalledTimes(1);
    const req = run.start.mock.calls[0][0];
    expect(req.agent).toBe("doc/manager");
    expect(req.user_id).toBe("ops");
    expect(req.interactive).toBe(true);
    expect(req.metadata).toEqual({ document_id: "d1", scope: "user", selected_chunk_id: "c2" });
    expect(req.prompt).toBe(
      [
        "[context] document_id=d1 scope=user selected_chunk_id=c2",
        "",
        "document outline (titles only — get_chunk for any body):",
        "- Root [c1]",
        "  - Intro [c2]  ← selected",
        "",
        "selected chunk [c2] rev=2",
        "title: Intro",
        "body:",
        "Hello",
        "[/context]",
        "",
        "tidy it",
      ].join("\n"),
    );

    // A later turn carries the selection, not the outline again.
    await act(async () => host!.querySelector<HTMLButtonElement>("button.steer")!.click());
    expect(run.send).toHaveBeenCalledTimes(1);
    const steer = run.send.mock.calls[0][0] as string;
    expect(steer.startsWith("[context] document_id=d1 scope=user selected_chunk_id=c2\n\nselected chunk [c2]")).toBe(true);
    expect(steer).not.toContain("document outline");
    expect(steer.endsWith("[/context]\n\nand again")).toBe(true);
  });
});
