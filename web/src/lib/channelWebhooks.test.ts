import { describe, expect, it } from "vitest";
import { bindingLabel, bindingsChanged, bindingsFromRows, rowsFromBindings } from "./channelWebhooks";

describe("a channel's webhook bindings in the form", () => {
  it("round-trip, a number param read back as its text", () => {
    const rows = rowsFromBindings([{ name: "crm", params: { topic: "orders", urgency: 3 } }, { name: "audit" }]);
    expect(bindingsFromRows(rows)).toEqual([{ name: "crm", params: { topic: "orders", urgency: "3" } }, { name: "audit" }]);
  });

  it("drop a row with no name and a param with no key", () => {
    expect(bindingsFromRows([{ name: " ", params: [] }, { name: "crm", params: [{ key: "", value: "x" }] }])).toEqual([{ name: "crm" }]);
  });

  it("count as changed only when what would be sent differs", () => {
    const before = [{ name: "crm", params: { urgency: 3 } }];
    expect(bindingsChanged(before, rowsFromBindings(before))).toBe(false);
    expect(bindingsChanged(undefined, [])).toBe(false);
    expect(bindingsChanged(before, [])).toBe(true);
  });

  it("label a binding with its params", () => {
    expect(bindingLabel({ name: "crm", params: { topic: "orders" } })).toBe("crm (topic=orders)");
    expect(bindingLabel({ name: "crm" })).toBe("crm");
  });
});
