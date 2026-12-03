import { describe, expect, it } from "vitest";
import type { ChannelDescriptor } from "../../api";
import { editable, groupChannels, sectionOf } from "./sections";

const ch = (name: string, source: string, over: Partial<ChannelDescriptor> = {}): ChannelDescriptor =>
  ({ name, source, scope: "tenant", message_count: 1, ...over }) as ChannelDescriptor;

const rows = [
  ch("pcparts-in", "runtime"),
  ch("documents/ingested", "yaml", { description: "new uploads" }),
  ch("memory/subjects", "yaml"),
  ch("_system/interrupts/pending", "orphan"),
  ch("documents/0101a323877fa6c3c57ab25245bac110/chunks", "document"),
  ch("stray", "orphan"),
  ch("browser.cmd", "yaml"),
];

const names = (cs: ChannelDescriptor[]) => cs.map((c) => c.name);

describe("sectionOf", () => {
  it("puts _system/* under system whatever declares it", () => {
    expect(sectionOf(ch("_system/interrupts/pending", "orphan"))).toBe("system");
    expect(sectionOf(ch("_system/x", "yaml"))).toBe("system");
  });
  it("keeps a document change feed in its own section", () => {
    expect(sectionOf(ch("documents/abc/chunks", "document"))).toBe("documents");
  });
  it("sorts the rest by where it is declared", () => {
    expect(sectionOf(ch("a", "runtime"))).toBe("runtime");
    expect(sectionOf(ch("a", "yaml"))).toBe("yaml");
    expect(sectionOf(ch("a", "orphan"))).toBe("orphan");
    expect(sectionOf(ch("a", "something-new"))).toBe("orphan");
  });
});

describe("groupChannels", () => {
  it("groups every channel, sorted by name", () => {
    const g = groupChannels(rows, "");
    expect(names(g.runtime)).toEqual(["pcparts-in"]);
    expect(names(g.yaml)).toEqual(["browser.cmd", "documents/ingested", "memory/subjects"]);
    expect(names(g.system)).toEqual(["_system/interrupts/pending"]);
    expect(names(g.orphan)).toEqual(["stray"]);
    expect(names(g.documents)).toEqual(["documents/0101a323877fa6c3c57ab25245bac110/chunks"]);
  });
  it("filters on the name or the description, ignoring case", () => {
    const g = groupChannels(rows, " UPLOADS ");
    expect(names(g.yaml)).toEqual(["documents/ingested"]);
    expect(g.runtime).toEqual([]);
    expect(names(groupChannels(rows, "documents").documents)).toHaveLength(1);
  });
});

describe("editable", () => {
  it("lets only a runtime channel be edited or deleted here", () => {
    expect(editable(ch("a", "runtime"))).toBe(true);
    expect(editable(ch("a", "yaml"))).toBe(false);
    expect(editable(ch("a", "orphan"))).toBe(false);
  });
});
