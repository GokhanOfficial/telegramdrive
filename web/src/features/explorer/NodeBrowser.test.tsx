// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { DriveNode } from "@/api/types";
import { FileIcon } from "@/components/FileIcon";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import { emptySelection, selectAll } from "@/lib/selection";
import { NodeBrowser } from "./NodeBrowser";

vi.mock("./dnd", () => ({ endNodeDrag: vi.fn(), useFolderDrop: () => ({ props: {} }) }));
vi.mock("@/lib/media", () => ({ useMediaQuery: () => false }));
vi.mock("@/components/FileIcon", () => ({ FileIcon: vi.fn(() => null) }));
vi.mock("@tanstack/react-virtual", () => ({
  useVirtualizer: ({ count }: { count: number }) => ({
    measure: () => {},
    getTotalSize: () => 400,
    getVirtualItems: () => Array.from({ length: count }, (_, index) => ({ index, key: index, size: 40, start: index * 40 })),
  }),
}));

await i18n.changeLanguage("en");
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

const items: DriveNode[] = ["docs", "one.txt"].map((name, i) => ({
  id: String(i + 1), uid: name, name, parent_id: "0", kind: i ? "file" : "dir", size: 1, mime: "",
  encrypted: false, status: "stored", part_count: i, has_subdirs: false,
  created_at: "2025-01-01T12:00:00Z", modified_at: "2025-01-01T12:00:00Z",
}));

it.each(["list", "grid"] as const)("reuses %s rows and builds menus only for the current targets", async (view) => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  const menuFor = vi.fn((targets: DriveNode[]) => [
    { key: "open", label: `Open ${targets.length}`, onSelect: vi.fn() },
  ]);
  const props = { items, view, menuFor, onOpen: vi.fn(), onSelection: vi.fn(), label: "Files" };
  const page = (selection = emptySelection, loadingMore = false) => (
    <TooltipProvider><NodeBrowser {...props} selection={selection} loadingMore={loadingMore} /></TooltipProvider>
  );
  const { rerender } = render(page());
  expect(screen.getAllByRole("option")).toHaveLength(2);
  const rendered = vi.mocked(FileIcon).mock.calls.length;
  rerender(page(emptySelection, true));
  expect(FileIcon).toHaveBeenCalledTimes(rendered);
  rerender(page(selectAll(["1", "2"])));
  expect(menuFor).not.toHaveBeenCalled();
  fireEvent.contextMenu(screen.getByText("one.txt"));
  expect(await screen.findByText("Open 2")).toBeTruthy();
  expect(menuFor).toHaveBeenCalledWith(items);
});
