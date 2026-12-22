// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { DriveNode } from "@/api/types";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import { DetailsBody, type DetailsTarget } from "./DetailsPanel";

vi.mock("./actions", () => ({ useNodeActions: () => ({}) }));

await i18n.changeLanguage("en");
afterEach(cleanup);

const folder: DriveNode = {
  id: "1", uid: "docs", name: "docs", parent_id: "0", kind: "dir", size: 0, mime: "",
  encrypted: false, status: "stored", part_count: 0, has_subdirs: false,
  created_at: "2025-01-01T12:00:00Z", modified_at: "2025-01-01T12:00:00Z",
};
const show = (target: Partial<DetailsTarget>) =>
  render(
    <TooltipProvider>
      <DetailsBody target={{ node: null, location: "/", selectionCount: 1, selectionBytes: 0, selectionPartial: false, ...target }} />
    </TooltipProvider>,
  );

it.each([[2048, "2 KB"], [0, "0 B"]])("shows a folder size of %d with its calculation time", (folder_size, text) => {
  show({ node: { ...folder, folder_size, folder_size_at: "2025-03-01T12:00:00Z" } });
  expect(screen.getByText(text)).toBeTruthy();
  expect(screen.getByText(/^Calculated Mar 1, 2025/)).toBeTruthy();
});

it("says when a folder size is unknown, except for the virtual root", () => {
  show({ node: folder });
  expect(screen.getByText("Not calculated")).toBeTruthy();
  expect(screen.queryByText("0 B")).toBeNull();
  cleanup();
  show({ node: { ...folder, id: "0" } });
  expect(screen.queryByText("Not calculated")).toBeNull();
});

it("marks a selection total that misses a folder as a lower bound", () => {
  show({ selectionCount: 2, selectionBytes: 2048, selectionPartial: true });
  expect(screen.getByText("At least 2 KB")).toBeTruthy();
  cleanup();
  show({ selectionCount: 2, selectionPartial: true });
  expect(screen.queryByText(/0 B/)).toBeNull();
});
