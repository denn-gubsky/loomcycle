/**
 * The surface tree's types, as a program meets them. The checks are the
 * compiler's (`npm run typecheck:tests`): each `@ts-expect-error` line fails
 * the build when it compiles. surface-tree-drift.test.ts holds the types to
 * the runtime's catalog.
 */

import { expect, it } from "vitest";
import type { SurfaceNode, SurfacePatchOp } from "../src/index.js";

const quiz: SurfaceNode = {
  id: "quiz",
  type: "card",
  title: "Which bird is silent in flight?",
  children: [
    { id: "pic", type: "image", emoji: "🦉", alt: "An owl" },
    {
      id: "a",
      type: "choice",
      label: "The owl",
      value: { answer: 1 },
      on: {
        press: {
          event: "answered",
          wake: true,
          then: [{ op: "update", id: "a", props: { selected: true, emoji: null } }],
        },
      },
    },
    { id: "d", type: "x-dial", turns: 3, on: { turned: { event: "turned" } } },
  ],
};

const patch: SurfacePatchOp[] = [
  { op: "insert", parent: "quiz", index: 0, node: { id: "t", type: "text", text: "Hi" } },
  { op: "remove", id: "pic" },
];

export const wrong: SurfaceNode[] = [
  // @ts-expect-error: no such type
  { id: "a", type: "headline", text: "Hi" },
  // @ts-expect-error: a misspelt prop
  { id: "a", type: "heading", txt: "Hi" },
  // @ts-expect-error: no id
  { type: "heading", text: "Hi" },
  // @ts-expect-error: no such style
  { id: "a", type: "card", style: "shiny" },
  // @ts-expect-error: text holds no children
  { id: "a", type: "text", children: [] },
  // @ts-expect-error: a button has no change
  { id: "a", type: "button", on: { change: { event: "go" } } },
  // @ts-expect-error: a stat binds no label
  { id: "a", type: "stat", from: { label: "/x" } },
  // @ts-expect-error: a source is one place
  { id: "a", type: "sound", src: { file: "a.mp3", inbox: "a.mp3" } },
  // @ts-expect-error: a panel needs a label
  { id: "a", type: "tabs", children: [{ id: "b", type: "stack" }] },
  // @ts-expect-error: a custom component holds no children
  { id: "a", type: "x-dial", children: [] },
];

// @ts-expect-error: an update cannot change the type
export const retype: SurfacePatchOp = { op: "update", id: "a", props: { type: "text" } };

/** The union narrows on `type`. */
function columns(node: SurfaceNode): string[] {
  return node.type === "table" ? node.columns.map((c) => c.key) : [];
}

it("types a tree as plain data", () => {
  expect(columns({ id: "t", type: "table", columns: [{ key: "at" }] })).toEqual(["at"]);
  expect(quiz.type).toBe("card");
  expect(patch).toHaveLength(2);
});
