import { describe, expect, it } from "vitest";
import type { Catalog } from "@loomcycle/i18n/catalog";
import { checkCatalog } from "@loomcycle/i18n/testing";
import { NAMESPACE, SAME_AS_ENGLISH, en } from "./i18n/en";
import { messages as ukMessages } from "./i18n/uk";
import { messages as ruMessages } from "./i18n/ru";
import uk from "./locales/uk";
import ru from "./locales/ru";

describe("catalogs", () => {
  for (const [lang, messages] of [["uk", ukMessages], ["ru", ruMessages]] as const) {
    it(`TestCatalog_${lang}_MatchesEnglish`, () => {
      const { errors, warnings } = checkCatalog(en, messages as Catalog, lang, { sameAsEnglish: SAME_AS_ENGLISH });
      expect(errors).toEqual([]);
      expect(warnings).toEqual([]);
    });
  }

  it("TestCatalog_BundlesCarryTheNamespaceAndEveryKey", () => {
    for (const b of [uk, ru]) {
      expect(b.namespace).toBe(NAMESPACE);
      expect(Object.keys(b.messages).length).toBe(Object.keys(en).length);
    }
  });
});
