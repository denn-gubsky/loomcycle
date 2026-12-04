import { describe, expect, it } from "vitest";
import { reviewLocale } from "./reviewLocale";

function memStore() {
  const m = new Map<string, string>();
  return {
    getItem: (k: string) => m.get(k) ?? null,
    setItem: (k: string, v: string) => void m.set(k, v),
    removeItem: (k: string) => void m.delete(k),
  };
}

describe("reviewLocale", () => {
  it("takes uk or ru from the URL and keeps it for the tab", () => {
    const s = memStore();
    expect(reviewLocale("?lang=uk", s)).toBe("uk");
    expect(reviewLocale("?agent=x", s)).toBe("uk");
    expect(reviewLocale("?lang=ru", s)).toBe("ru");
    expect(reviewLocale("", s)).toBe("ru");
  });

  it("is English without a switch, and ?lang=en ends one", () => {
    const s = memStore();
    expect(reviewLocale("", s)).toBeNull();
    reviewLocale("?lang=uk", s);
    expect(reviewLocale("?lang=en", s)).toBeNull();
    expect(reviewLocale("", s)).toBeNull();
  });

  it("ignores a language with no bundles", () => {
    expect(reviewLocale("?lang=de", memStore())).toBeNull();
  });

  it("works with storage blocked", () => {
    expect(reviewLocale("?lang=uk", null)).toBe("uk");
    expect(reviewLocale("", null)).toBeNull();
  });
});
