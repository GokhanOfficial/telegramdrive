// @vitest-environment jsdom
import { act, cleanup, render, screen } from "@testing-library/react";
import { useSyncExternalStore } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { FolderTree } from "./FolderTree";
import { Sidebar } from "./Shell";

vi.mock("./FolderTree", () => ({ FolderTree: vi.fn(() => null) }));
vi.mock("./session", () => ({ useUser: () => ({ role: "user", used_bytes: 0, quota_bytes: null }) }));
vi.mock("@/features/explorer/dnd", () => ({ useFolderDrop: () => ({ props: {} }) }));
const updates = new EventTarget();
let uploads: { state: string }[] = [];
vi.mock("@/upload/UploadProvider", () => ({
  useUploads: () => useSyncExternalStore((fn) => {
    updates.addEventListener("progress", fn);
    return () => updates.removeEventListener("progress", fn);
  }, () => uploads),
}));

await i18n.changeLanguage("en");
afterEach(cleanup);

it("updates the transfers badge without rendering the folder tree", () => {
  render(<MemoryRouter><Sidebar /></MemoryRouter>);
  const count = vi.mocked(FolderTree).mock.calls.length;
  expect(count).toBeGreaterThan(0);
  for (const active of [1, 2, 0]) {
    uploads = [...Array.from({ length: active }, () => ({ state: "uploading" })), { state: "done" }];
    act(() => { updates.dispatchEvent(new Event("progress")); });
    const transfers = screen.getByRole("link", { name: /Transfers/ });
    expect(transfers.textContent).toBe(active ? `Transfers${active}` : "Transfers");
  }
  expect(FolderTree).toHaveBeenCalledTimes(count);
});
