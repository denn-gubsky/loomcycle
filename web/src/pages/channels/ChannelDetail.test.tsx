import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { ChannelDescriptor } from "../../api";
import ChannelDetail from "./ChannelDetail";

const render = (c: ChannelDescriptor) =>
  renderToStaticMarkup(createElement(ChannelDetail, { channel: c, onEdit: () => {}, onDelete: () => {} }));

describe("ChannelDetail", () => {
  it("shows a workspace's channel read-only: its declaration and messages, no tabs and no actions", () => {
    const html = render({
      name: "_ws/ws_1/done",
      source: "workspace",
      scope: "tenant",
      message_count: 3,
      max_messages: 16,
      workspace: { id: "ws_1", name: "sim", state: "ready", channel: "done", from: "app", wake: true, listen: true },
    });
    expect(html).toContain("@sim/done");
    expect(html).toContain("_ws/ws_1/done");
    expect(html).toContain("wakes the run");
    expect(html).toContain('aria-label="Messages"');
    expect(html).not.toContain('role="tab"');
    expect(html).not.toContain(">Edit<");
    expect(html).not.toContain(">Delete<");
    expect(html).not.toContain("Release");
  });

  it("keeps the tabs and actions of a channel created at runtime", () => {
    const html = render({ name: "inbox", source: "runtime", scope: "tenant", message_count: 0 });
    expect(html).toContain('role="tab"');
    expect(html).toContain(">publish<");
    expect(html).toContain(">Edit<");
  });
});
