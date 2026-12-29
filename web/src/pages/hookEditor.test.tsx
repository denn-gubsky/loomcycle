// @vitest-environment happy-dom
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import HookDefEditModal from "../../../packages/library/src/components/HookDefEditModal";
import { LibraryDataProvider } from "../../../packages/library/src/lib/dataLayer";

// Here and not in the Library package: its own tests run against the released
// @loomcycle/def-fields, and the lock is that package's.
describe("the hook editor", () => {
  it("shows the code read-only, with the reason, to someone who may not store code (RFC JF)", () => {
    const forkSource = { def_id: "h1", name: "gate", version: 1, definition: { event: "pre", body: { kind: "code-js", code: "function hook(ev) {}" } } };
    const html = (codeReadOnly: boolean) =>
      renderToStaticMarkup(
        <LibraryDataProvider value={{} as never}>
          <HookDefEditModal mode="fork" forkSource={forkSource as never} codeReadOnly={codeReadOnly} onClose={() => {}} onSaved={() => {}} />
        </LibraryDataProvider>,
      );
    expect(html(true)).toMatch(/<textarea[^>]*readOnly=""[^>]*>function hook/);
    expect(html(true)).toContain("you may not store new or changed code");
    expect(html(false)).not.toContain("readOnly");
  });
});
