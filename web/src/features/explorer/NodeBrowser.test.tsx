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
const media = vi.hoisted(() => ({ wide: false }));
vi.mock("@/lib/media", () => ({ useMediaQuery: () => media.wide }));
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
  media.wide = false;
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

it("shows the stored size of folders, and never 0 B for an unknown one", () => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  const folder = (id: string, extra: Partial<DriveNode>): DriveNode => ({ ...items[0]!, id, uid: id, name: id, size: 0, ...extra });
  const folders = [
    folder("known", { folder_size: 2048, folder_size_at: "2025-03-01T12:00:00Z" }),
    folder("empty", { folder_size: 0, folder_size_at: "2025-03-01T12:00:00Z" }),
    folder("pending", { folder_size: null, folder_size_at: null }),
    folder("old-server", {}),
  ];
  const props = { items: folders, selection: emptySelection, menuFor: () => [], onOpen: vi.fn(), onSelection: vi.fn(), label: "Files" };
  const page = (view: "list" | "grid") => <TooltipProvider><NodeBrowser {...props} view={view} /></TooltipProvider>;
  const texts = () => screen.getAllByRole("option").map((r) => r.textContent ?? "");

  const { unmount } = render(page("list"));
  let rows = texts();
  expect(rows[0]).toContain("2 KB·");
  expect(rows[1]).toContain("0 B·");
  for (const row of rows.slice(2)) expect(row).not.toMatch(/—|·|0 B/);
  unmount();

  media.wide = true;
  const { rerender } = render(page("list"));
  rows = texts();
  expect(rows[0]).toContain("2 KB");
  expect(rows[1]).toContain("0 B");
  for (const row of rows.slice(2)) {
    expect(row).toContain("—");
    expect(row).not.toContain("0 B");
  }
  expect(screen.getAllByTitle("Not calculated")).toHaveLength(2);

  rerender(page("grid"));
  rows = texts();
  expect(rows).toEqual(["known2 KB", "empty0 B", "pending", "old-server"]);
});

it("gives every column of the list a header cell of its own", () => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  media.wide = true;
  const props = { items, view: "list" as const, selection: emptySelection, menuFor: () => [], onOpen: vi.fn(), onSelection: vi.fn(), label: "Files" };
  render(<TooltipProvider><NodeBrowser {...props} sort={{ sort: "name", order: "asc" }} onSort={vi.fn()} /></TooltipProvider>);
  const header = screen.getByRole("button", { name: "Modified" }).parentElement!;
  const columns = /grid-cols-\[([^\]]+)\]/.exec(header.className)![1]!.split("_").length;
  // An sr-only element is out of the flow: as a direct child it shifts the headers after it.
  expect([...header.children].filter((c) => !c.classList.contains("sr-only"))).toHaveLength(columns);
});
