import { describe, expect, it } from "vitest";
import { accentTextColor, appFromSearch, brandedCard, parseAppBranding } from "./appBranding";

describe("accentTextColor", () => {
  it("puts black text on a light accent and white on a dark one", () => {
    expect(accentTextColor("#ffffff")).toBe("#000000");
    expect(accentTextColor("#ffd700")).toBe("#000000");
    expect(accentTextColor("#7fdbff")).toBe("#000000");
    expect(accentTextColor("#000000")).toBe("#ffffff");
    expect(accentTextColor("#1f6feb")).toBe("#ffffff");
    expect(accentTextColor("#8B0000")).toBe("#ffffff");
  });

  it("falls back to white for a value that is not #rrggbb", () => {
    expect(accentTextColor("red")).toBe("#ffffff");
  });
});

describe("parseAppBranding", () => {
  it("keeps a same-origin logo path and a #rrggbb accent", () => {
    expect(
      parseAppBranding({ label: "Loomboard", logo_url: "/v1/_oauth/clients/loomboard/logo", accent: "#1f6feb" }),
    ).toEqual({ label: "Loomboard", logoUrl: "/v1/_oauth/clients/loomboard/logo", accent: "#1f6feb", colors: {} });
  });

  it("drops a logo from elsewhere and an accent that is not a colour", () => {
    expect(
      parseAppBranding({ label: "Loomboard", logo_url: "https://evil.example/x.svg", accent: "#1f6feb; background: url(x)" }),
    ).toEqual({ label: "Loomboard", logoUrl: "", accent: "", colors: {} });
    expect(parseAppBranding({ label: "x", logo_url: "//evil.example/v1/_oauth/clients/x/logo" })?.logoUrl).toBe("");
  });

  it("is no app without a label", () => {
    expect(parseAppBranding({ logo_url: "/v1/_oauth/clients/x/logo" })).toBeNull();
    expect(parseAppBranding(undefined)).toBeNull();
  });
});

describe("appFromSearch", () => {
  it("reads a client id from ?app= and ignores anything else", () => {
    expect(appFromSearch("?app=loomboard")).toBe("loomboard");
    expect(appFromSearch("?app=Loom%20board")).toBe("");
    expect(appFromSearch("")).toBe("");
  });
});

describe("brandedCard", () => {
  it("sets the accent only through the card's custom properties", () => {
    const card = brandedCard({ label: "x", logoUrl: "", accent: "#ffd700", colors: {} });
    expect(card.className).toBe("login-card login-branded");
    expect(card.style).toEqual({ "--login-accent": "#ffd700", "--login-accent-fg": "#000000" });
  });

  it("leaves an unbranded card as it was", () => {
    expect(brandedCard(null)).toEqual({ className: "login-card" });
    expect(brandedCard({ label: "x", logoUrl: "", accent: "", colors: {} })).toEqual({ className: "login-card" });
  });
});
