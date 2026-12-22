import { expect, it } from "vitest";
import type { DriveNode } from "@/api/types";
import { selectionSize } from "./nodeSize";

const node = (name: string, kind: "dir" | "file", bytes: number | null, parent_path?: string) =>
  ({ name, kind, size: kind === "file" ? bytes : 0, folder_size: kind === "dir" ? bytes : null, parent_path }) as DriveNode & {
    parent_path?: string;
  };

it("adds folder sizes and flags a total that misses one", () => {
  const known = [node("a", "file", 5), node("d", "dir", 10)];
  expect(selectionSize(known)).toEqual({ selectionBytes: 15, selectionPartial: false });
  expect(selectionSize([...known, node("e", "dir", null)])).toEqual({ selectionBytes: 15, selectionPartial: true });
});

it("counts items inside a selected folder once", () => {
  const items = [
    node("docs", "dir", 10, "/"),
    node("sub", "dir", null, "/docs"),
    node("a", "file", 4, "/docs/sub"),
    node("b", "file", 3, "/docs-old"),
  ];
  expect(selectionSize(items)).toEqual({ selectionBytes: 13, selectionPartial: false });
  // An uncounted parent must not swallow its children.
  expect(selectionSize([node("docs", "dir", null, "/"), node("a", "file", 4, "/docs")])).toEqual({ selectionBytes: 4, selectionPartial: true });
});
