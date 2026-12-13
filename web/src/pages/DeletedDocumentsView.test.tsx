// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import DeletedDocumentsView from "./DeletedDocumentsView";

// RFC HW P4a: the "Recently deleted" page lists what a scope's deletes still
// keep, with the time left and the space held, and restores one.

(
  globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true;

const DAY = 86_400_000_000_000; // ns
const now = Date.now() * 1_000_000;

function listing(documents: unknown[], chunks: unknown[] = []) {
  return {
    documents,
    chunks,
    truncated: false,
    retention_days: 30,
    held_bytes: 2048,
  };
}

type Call = { url: string; body: Record<string, unknown> };

function stub(responses: Array<{ status: number; body: unknown }>): Call[] {
  const calls: Call[] = [];
  let i = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push({
        url: String(input),
        body: JSON.parse(String(init?.body ?? "{}")),
      });
      const r = responses[Math.min(i++, responses.length - 1)]!;
      return new Response(
        typeof r.body === "string" ? r.body : JSON.stringify(r.body),
        { status: r.status },
      );
    }),
  );
  return calls;
}

async function settle() {
  for (let i = 0; i < 6; i++)
    await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function mount(): Promise<{ root: Root; el: HTMLElement }> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () =>
    root.render(
      <MemoryRouter>
        <Routes>
          <Route
            element={
              <Outlet
                context={{ principal: null, userId: "", focusTenant: "" }}
              />
            }
          >
            <Route path="/" element={<DeletedDocumentsView />} />
          </Route>
        </Routes>
      </MemoryRouter>,
    ),
  );
  await settle();
  return { root, el };
}

afterEach(() => {
  vi.unstubAllGlobals();
  document.body.innerHTML = "";
});

describe("DeletedDocumentsView", () => {
  it("lists each deletion with its name, the time left and the space held", async () => {
    const calls = stub([
      {
        status: 200,
        body: listing([
          {
            document_id: "d1",
            title: "Quarterly plan",
            paths: ["/notes/plan"],
            deleted_at: now - DAY,
            deleted_by: "alice",
            restorable_until: now + 29 * DAY,
            chunk_count: 4,
            held_bytes: 2048,
          },
        ]),
      },
    ]);
    const { el } = await mount();
    expect(calls[0]!.body).toEqual({ op: "list_deleted", scope: "user" });
    const text = el.textContent ?? "";
    expect(text).toContain("Quarterly plan");
    expect(text).toContain("/notes/plan");
    expect(text).toMatch(/2[89] days/);
    expect(text).toContain("2.0 KiB");
  });

  it("restores a document and refreshes the list", async () => {
    const calls = stub([
      {
        status: 200,
        body: listing([
          {
            document_id: "d1",
            title: "Plan",
            paths: ["/p"],
            deleted_at: now,
            deleted_by: "a",
            restorable_until: now + DAY,
            chunk_count: 1,
            held_bytes: 10,
          },
        ]),
      },
      {
        status: 200,
        body: { restored: true, document_id: "d1", chunks_restored: 1 },
      },
      { status: 200, body: listing([]) },
    ]);
    const { el } = await mount();
    const btn = [...el.querySelectorAll("button")].find(
      (b) => b.textContent === "Restore",
    )!;
    await act(async () => btn.click());
    await settle();
    expect(calls[1]!.body).toEqual({
      op: "restore_document",
      scope: "user",
      id: "d1",
    });
    expect(calls[2]!.body).toEqual({ op: "list_deleted", scope: "user" });
    expect(el.textContent).toContain("Nothing deleted");
  });

  it("shows the server's refusal when a name was taken", async () => {
    stub([
      {
        status: 200,
        body: listing([
          {
            document_id: "d1",
            title: "Plan",
            paths: ["/p"],
            deleted_at: now,
            deleted_by: "a",
            restorable_until: now + DAY,
            chunk_count: 1,
            held_bytes: 10,
          },
        ]),
      },
      {
        status: 422,
        body: {
          code: "tool_refused",
          tool: "Document",
          error:
            "restore_document: the name /p was taken by something else since the delete",
        },
      },
    ]);
    const { el } = await mount();
    const btn = [...el.querySelectorAll("button")].find(
      (b) => b.textContent === "Restore",
    )!;
    await act(async () => btn.click());
    await settle();
    expect(el.textContent).toContain("the name /p was taken");
  });
});
