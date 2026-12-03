import { describe, expect, it } from "vitest";
import type { ChannelDescriptor } from "../../api";
import { displayName, editable, groupChannels, groupWorkspaces, readOnly, sectionOf } from "./sections";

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

const wsCh = (id: string, name: string, channel: string, from: string, over: Partial<ChannelDescriptor> = {}) =>
  ch(`_ws/${id}/${channel}`, "workspace", {
    workspace: { id, name, state: "ready", channel, from },
    ...over,
  });

describe("workspace channels", () => {
  it("sit in their own section, named as the agent names them", () => {
    const c = wsCh("ws_1", "sim", "done", "app");
    expect(sectionOf(c)).toBe("workspace");
    expect(displayName(c)).toBe("@sim/done");
    expect(displayName(ch("plain", "runtime"))).toBe("plain");
  });
  it("are found by the agent's name as well as the stored one", () => {
    const rs = [wsCh("ws_1", "sim", "done", "app"), ch("other", "runtime")];
    expect(names(groupChannels(rs, "@sim/").workspace)).toEqual(["_ws/ws_1/done"]);
    expect(names(groupChannels(rs, "_ws/ws_1").workspace)).toEqual(["_ws/ws_1/done"]);
  });
  it("are read-only and never editable", () => {
    const c = wsCh("ws_1", "sim", "done", "app");
    expect(readOnly(c)).toBe(true);
    expect(editable(c)).toBe(false);
    expect(readOnly(ch("a", "runtime"))).toBe(false);
  });
});

describe("groupWorkspaces", () => {
  it("groups by workspace, its channels by name with _runtime last", () => {
    const g = groupWorkspaces([
      wsCh("ws_b", "zeta", "x", "app"),
      wsCh("ws_a", "sim", "_runtime", "runtime"),
      wsCh("ws_a", "sim", "progress", "app"),
      wsCh("ws_a", "sim", "control", "agent"),
    ]);
    expect(g.map((w) => w.label)).toEqual(["sim", "zeta"]);
    expect(names(g[0]!.channels)).toEqual(["_ws/ws_a/control", "_ws/ws_a/progress", "_ws/ws_a/_runtime"]);
  });
  it("tells two workspaces of one name apart by id, and names the tenant when listed", () => {
    const g = groupWorkspaces([
      wsCh("ws_2", "sim", "done", "app"),
      wsCh("ws_1", "sim", "done", "app"),
      ch("_ws/ws_3/done", "workspace", {
        workspace: { id: "ws_3", name: "sim", tenant_id: "acme", state: "lost", channel: "done", from: "app" },
      }),
    ]);
    expect(g.map((w) => w.label)).toEqual(["acme / sim", "sim (ws_1)", "sim (ws_2)"]);
    expect(g[0]!.title).toContain("lost");
  });
});
