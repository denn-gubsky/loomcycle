// @vitest-environment happy-dom
import { describe, expect, it } from "vitest";
import type { Catalog } from "@loomcycle/i18n";
import { checkCatalog } from "@loomcycle/i18n/testing";
import Library from "./Library";
import { NAMESPACE, SAME_AS_ENGLISH, en, sections } from "./i18n/en";
import { messages as ukMessages } from "./i18n/uk";
import { messages as ruMessages } from "./i18n/ru";
import uk from "./locales/uk";
import ru from "./locales/ru";
import { render, stubDataLayer } from "./i18n/testkit";

describe("catalogs", () => {
  it("TestCatalog_SectionsDefineDisjointKeys", () => {
    const total = Object.values(sections).map((s) => Object.keys(s).length).reduce((a, b) => a + b, 0);
    expect(Object.keys(en).length).toBe(total);
  });

  for (const [lang, messages] of [["uk", ukMessages], ["ru", ruMessages]] as const) {
    it(`TestCatalog_${lang}_MatchesEnglish`, () => {
      const { errors } = checkCatalog(en, messages as Catalog, lang, { sameAsEnglish: SAME_AS_ENGLISH });
      expect(errors).toEqual([]);
    });
  }

  it("TestCatalog_BundlesCarryTheNamespaceAndEveryKey", () => {
    for (const b of [uk, ru]) {
      expect(b.namespace).toBe(NAMESPACE);
      expect(Object.keys(b.messages).length).toBe(Object.keys(en).length);
    }
  });
});

describe("locale props", () => {
  it("TestLibrary_RootCarriesTheLangItRendersIn", async () => {
    const el = await render(<Library dataLayer={stubDataLayer()} locale="uk" catalogs={[uk]} />);
    expect(el.querySelector(".loomcycle-library")?.getAttribute("lang")).toBe("uk");
  });

  it("TestLibrary_NoLangAttributeWithoutALocale", async () => {
    const el = await render(<Library dataLayer={stubDataLayer()} />);
    expect(el.querySelector(".loomcycle-library")?.hasAttribute("lang")).toBe(false);
  });
});
