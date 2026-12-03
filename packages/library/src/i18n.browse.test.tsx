// @vitest-environment happy-dom
// The browser in the pseudo-locale: the tabs, the name tree, the lineage panel
// and the definition views. Text left in plain English skipped the catalog.
import { describe, expect, it } from "vitest";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import Library from "./Library";
import { FIXTURE_TEXT, byText, click, pseudoProps, render, stubDataLayer } from "./i18n/testkit";

describe("pseudo-locale", () => {
  it("TestLibrary_BrowserHasNoHardCodedEnglish", async () => {
    const el = await render(<Library dataLayer={stubDataLayer()} {...pseudoProps()} />);
    await click(byText(el, "*", "researcher"));
    expect(findUntranslatedText(el, { allow: FIXTURE_TEXT })).toEqual([]);
  });
});

