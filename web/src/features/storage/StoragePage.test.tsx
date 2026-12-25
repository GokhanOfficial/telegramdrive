// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { storage, trash } from "@/api/endpoints";
import type { LocatedNode, StorageBandwidth, StorageSummary } from "@/api/types";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import StoragePage from "./StoragePage";

await i18n.changeLanguage("en");

const GB = 1024 ** 3;

const summary = (extra: Partial<StorageSummary> = {}): StorageSummary => ({
  generated_at: "2026-12-11T10:00:00Z",
  used_bytes: 5 * GB,
  quota_bytes: null,
  file_count: 120,
  folder_count: 9,
  categories: [
    { kind: "photos", bytes: 2 * GB, count: 90 },
    { kind: "videos", bytes: 2 * GB, count: 4 },
    { kind: "documents", bytes: GB / 2, count: 20 },
    { kind: "archives", bytes: GB / 2, count: 6 },
  ],
  trash: { bytes: 0, count: 0 },
  encrypted: { bytes: 5 * GB, count: 120 },
  top_folders: [{ id: "4", name: "Holiday", path: "/Holiday", bytes: 3 * GB, file_count: 60 }],
  monthly: [
    { month: "2026-11", bytes: GB, count: 10 },
    { month: "2026-12", bytes: 4 * GB, count: 110 },
  ],
  ...extra,
});

const bandwidth: StorageBandwidth = {
  generated_at: "2026-12-11T10:00:00Z",
  days: 30,
  window: { uploaded_bytes: 7 * GB, downloaded_bytes: 3 * GB, upload_count: 41, download_count: 12 },
  today: { uploaded_bytes: GB, downloaded_bytes: 0 },
  all_time: { uploaded_bytes: 20 * GB, downloaded_bytes: 9 * GB },
  daily: [
    { date: "2026-12-10", uploaded_bytes: GB, downloaded_bytes: 0 },
    { date: "2026-12-11", uploaded_bytes: 2 * GB, downloaded_bytes: GB },
  ],
};

const file = (id: string, name: string, size: number): LocatedNode => ({
  id,
  uid: id,
  parent_id: "4",
  name,
  kind: "file",
  size,
  mime: "video/mp4",
  encrypted: true,
  status: "stored",
  part_count: 1,
  created_at: "2026-12-01T00:00:00Z",
  modified_at: "2026-12-01T00:00:00Z",
  has_subdirs: false,
  parent_path: "/Holiday",
});

function setup(data: StorageSummary = summary()) {
  vi.spyOn(storage, "summary").mockResolvedValue(data);
  vi.spyOn(storage, "bandwidth").mockResolvedValue(bandwidth);
  const files = vi
    .spyOn(storage, "files")
    .mockResolvedValue({ items: [file("1", "trip.mp4", 2 * GB)], next_cursor: null, total: 1 });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <MemoryRouter>
          <StoragePage />
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return { files };
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("StoragePage", () => {
  it("breaks usage down by type even when the quota is unlimited", async () => {
    setup();
    expect((await screen.findAllByText("5 GB")).length).toBeGreaterThan(0);
    expect(screen.getByText("Unlimited storage")).toBeTruthy();
    const photos = screen.getByRole("button", { name: "Show Photos" });
    expect(within(photos).getByText(/^90 files/)).toBeTruthy();
    expect(within(photos).getByText("2 GB")).toBeTruthy();
    // Kinds with nothing stored are present but can't be opened.
    expect((screen.getByRole("button", { name: "Show Audio" }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText("Holiday")).toBeTruthy();
  });

  it("doesn't round a tiny type up to a whole percent", async () => {
    setup(summary({ categories: [{ kind: "archives", bytes: 99 * GB, count: 7 }, { kind: "photos", bytes: GB / 4, count: 4 }] }));
    expect(within(await screen.findByRole("button", { name: "Show Photos" })).getByText("4 files · <1%")).toBeTruthy();
    expect(within(screen.getByRole("button", { name: "Show Archives" })).getByText("7 files · 99%")).toBeTruthy();
  });

  it("shows free space and warns when close to the quota", async () => {
    setup(summary({ quota_bytes: 5.2 * GB }));
    expect(await screen.findByText(/You've used 96% of your storage/)).toBeTruthy();
    expect(screen.getByText("96% used")).toBeTruthy();
  });

  it("filters the largest files by the picked type", async () => {
    const { files } = setup();
    await screen.findByText("trip.mp4");
    expect(files).toHaveBeenLastCalledWith(expect.objectContaining({ category: undefined }), expect.anything());
    await userEvent.click(screen.getByRole("button", { name: "Show Videos" }));
    await waitFor(() => expect(files).toHaveBeenLastCalledWith(expect.objectContaining({ category: "videos" }), expect.anything()));
  });

  it("reports the user's own upload and download volume", async () => {
    setup();
    const card = (await screen.findByRole("heading", { name: "Bandwidth" })).closest("section")!;
    await within(card).findByText("41 transfers");
    expect(within(card).getByText("7 GB")).toBeTruthy();
    expect(within(card).getByText("12 transfers")).toBeTruthy();
    expect(within(card).getByText("3 GB")).toBeTruthy();
    expect(within(card).getByText("20 GB")).toBeTruthy();
    expect(within(card).getByText("9 GB")).toBeTruthy();
  });

  it("empties the trash only after confirmation", async () => {
    const empty = vi.spyOn(trash, "empty").mockResolvedValue(undefined);
    setup(summary({ trash: { bytes: GB, count: 3 } }));
    await userEvent.click(await screen.findByRole("button", { name: "Empty trash" }));
    expect(empty).not.toHaveBeenCalled();
    const dialog = await screen.findByRole("dialog");
    await userEvent.click(within(dialog).getByRole("button", { name: "Empty trash" }));
    await waitFor(() => expect(empty).toHaveBeenCalledOnce());
  });

  it("shows an empty state for a drive with nothing in it", async () => {
    setup(
      summary({
        used_bytes: 0,
        file_count: 0,
        folder_count: 0,
        categories: [],
        encrypted: { bytes: 0, count: 0 },
        top_folders: [],
        monthly: [],
      }),
    );
    expect(await screen.findByText("Nothing stored yet")).toBeTruthy();
    expect(screen.queryByText("Largest files")).toBeNull();
  });
});
