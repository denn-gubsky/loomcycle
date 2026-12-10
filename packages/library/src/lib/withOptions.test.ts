import { describe, expect, it } from "vitest";
import { agentDefRegistry } from "@loomcycle/def-fields";
import { withOptions } from "../components/LibraryEditModal";

// The agent editor offers the tenant's outbound webhook names in the
// `webhooks` grant by handing the field options on its copy of the registry.
describe("withOptions", () => {
  it("sets the names on the one string-list field and leaves the registry alone", () => {
    const reg = withOptions(agentDefRegistry, "volumes", ["work", "docs"]);
    expect(reg.fields.find((f) => f.key === "volumes")?.options).toEqual(["work", "docs"]);
    expect(agentDefRegistry.fields.find((f) => f.key === "volumes")?.options).toBeUndefined();
    expect(reg.fields.filter((f) => f.options !== undefined && f.type === "string-list")).toHaveLength(1);
  });

  it("returns the registry itself when there are no names", () => {
    expect(withOptions(agentDefRegistry, "volumes", [])).toBe(agentDefRegistry);
  });
});
