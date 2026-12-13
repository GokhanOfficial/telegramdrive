// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/client";
import { nodes } from "@/api/endpoints";
import type { DriveNode } from "@/api/types";
import i18n from "@/i18n";
import TextPreview from "./TextPreview";
import { useMediaPreview } from "./useMediaPreview";

await i18n.changeLanguage("en");

const node = (name: string, size = 5): DriveNode => ({
  id: "7",
  uid: "uid-7",
  parent_id: "0",
  name,
  kind: "file",
  size,
  mime: "text/plain",
  encrypted: false,
  status: "stored",
  part_count: 1,
  created_at: "2026-12-01T00:00:00Z",
  modified_at: "2026-12-01T00:00:00Z",
  has_subdirs: false,
});

function Host({
  initial,
  extra,
}: {
  initial: DriveNode;
  extra: { initialEdit?: boolean; onDirtyChange?: (d: boolean) => void };
}) {
  const [cur, setCur] = useState(initial);
  return (
    <TextPreview
      node={cur}
      src={`/api/nodes/${cur.id}/content?inline=1`}
      topbar={null}
      onDownload={() => undefined}
      onSaved={setCur}
      {...extra}
    />
  );
}

function show(
  n: DriveNode,
  body: string | null,
  extra: { initialEdit?: boolean; onDirtyChange?: (d: boolean) => void; headers?: Record<string, string>; status?: number } = {},
) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => new Response(body, { status: extra.status ?? 200, headers: extra.headers })),
  );
  const client = new QueryClient();
  const invalidate = vi.spyOn(client, "invalidateQueries");
  render(
    <QueryClientProvider client={client}>
      <Host initial={n} extra={extra} />
    </QueryClientProvider>,
  );
  return { invalidate };
}

const area = () => screen.findByRole<HTMLTextAreaElement>("textbox", { name: /Editing/ });
const saved = (text: string, id = "8", modified_at = "2026-12-02T00:00:00Z"): DriveNode => ({
  ...node("a.txt", text.length),
  id,
  modified_at,
});

beforeEach(() => localStorage.clear());
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("text editor", () => {
  it("saves the draft with the expected modification time, then refreshes the listings", async () => {
    const save = vi
      .spyOn(nodes, "saveContent")
      .mockResolvedValueOnce(saved("hello world", "8", "2026-12-02T00:00:00Z"))
      .mockResolvedValueOnce(saved("hello world!", "9", "2026-12-03T00:00:00Z"));
    const { invalidate } = show(node("a.txt"), "hello");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Edit" }));
    const box = await area();
    const saveButton = screen.getByRole("button", { name: "Save" });
    expect(saveButton).toHaveProperty("disabled", true);

    await user.type(box, " world");
    expect(saveButton).toHaveProperty("disabled", false);
    await user.click(saveButton);

    await waitFor(() => expect(save).toHaveBeenCalledWith("7", "hello world", { mime: "text/plain", expectedModified: "2026-12-01T00:00:00Z" }));
    await waitFor(() => expect(saveButton).toHaveProperty("disabled", true));
    expect(invalidate.mock.calls.map((c) => (c[0]?.queryKey as string[])[0])).toEqual(["children", "node", "tree", "storage", "search", "recent"]);

    // A second save targets the new node ID and the time the first one produced.
    await user.type(box, "!");
    fireEvent.keyDown(box, { key: "s", ctrlKey: true });
    await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
    expect(save.mock.calls[1]![0]).toBe("8");
    expect(save.mock.calls[1]![2]).toEqual({ mime: "text/plain", expectedModified: "2026-12-02T00:00:00Z" });
  });

  it("keeps the preview modal open in edit mode when save returns a new node ID before the listing refetches", async () => {
    const initial = node("note.md", 5);
    const replaced = saved("hello!", "99", "2026-12-02T00:00:00Z");
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("hello", { status: 200 })),
    );
    const save = vi.spyOn(nodes, "saveContent").mockResolvedValueOnce(replaced);
    const client = new QueryClient();
    function ModalHarness() {
      // Listing stays stale (never contains "99" or even the newly opened note).
      const preview = useMediaPreview({ items: [] });
      return (
        <>
          <button type="button" onClick={() => preview.open(initial, { edit: true })}>
            Open note
          </button>
          {preview.element}
        </>
      );
    }
    render(
      <MemoryRouter>
        <QueryClientProvider client={client}>
          <ModalHarness />
        </QueryClientProvider>
      </MemoryRouter>,
    );
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Open note" }));
    const box = await area();
    await user.type(box, "!");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith("7", "hello!", expect.any(Object)));
    // Modal and editor stay mounted with the updated draft.
    expect((await area()).value).toBe("hello!");
  });

  it("offers Edit on an empty file and can open straight in the editor", async () => {
    show(node("new.md", 0), null, { initialEdit: true, status: 416 });
    expect((await area()).value).toBe("");
    expect(screen.getByRole("button", { name: "Bold" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Preview" })).toBeTruthy();
  });

  it("shows the empty file's Edit button in the reader", async () => {
    show(node("empty.txt", 0), null, { status: 416 });
    expect(await screen.findByRole("button", { name: "Edit" })).toBeTruthy();
  });

  it("does not offer Edit for a file it only partly loaded", async () => {
    show(node("big.txt", 3 * 1024 * 1024), "x".repeat(2 * 1024 * 1024), {
      status: 206,
      headers: { "Content-Range": `bytes 0-${2 * 1024 * 1024 - 1}/${3 * 1024 * 1024}` },
    });
    await screen.findByText(/Showing the first/);
    expect(screen.queryByRole("button", { name: "Edit" })).toBeNull();
  });

  it("keeps the draft and says why when the save fails", async () => {
    const save = vi
      .spyOn(nodes, "saveContent")
      .mockRejectedValueOnce(new ApiError(409, "edit_conflict", "conflict"))
      .mockResolvedValueOnce(saved("mine"));
    show(node("a.txt"), "hello");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Edit" }));
    const box = await area();
    await user.clear(box);
    await user.type(box, "mine");
    await user.click(screen.getByRole("button", { name: "Save" }));

    expect((await screen.findByRole("alert")).textContent).toContain("changed somewhere else");
    expect(box.value).toBe("mine");

    await user.click(screen.getByRole("button", { name: "Overwrite anyway" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
    expect(save.mock.calls[1]![2]).toEqual({ mime: "text/plain", expectedModified: undefined });
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it("asks before throwing changes away and reports the dirty state", async () => {
    const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
    const dirty = vi.fn();
    show(node("a.txt"), "hello", { onDirtyChange: dirty });
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Edit" }));
    await user.type(await area(), "!");
    await waitFor(() => expect(dirty).toHaveBeenLastCalledWith(true));

    await user.click(screen.getByRole("button", { name: "Cancel" }));
    expect(confirm).toHaveBeenCalledTimes(1);
    expect((await area()).value).toBe("hello!");

    confirm.mockReturnValue(true);
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    await screen.findByRole("button", { name: "Edit" });
    expect(dirty).toHaveBeenLastCalledWith(false);
  });

  it("refuses to save text beyond 2 MiB", async () => {
    const save = vi.spyOn(nodes, "saveContent");
    show(node("a.txt", 0), null, { initialEdit: true, status: 416 });
    const box = await area();
    fireEvent.change(box, { target: { value: "é".repeat(1024 * 1024 + 1) } });
    expect(await screen.findByText(/over the 2 MB limit/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Save" })).toHaveProperty("disabled", true);
    expect(save).not.toHaveBeenCalled();
  });

  it("formats the selection from the Markdown toolbar and previews the draft", async () => {
    show(node("a.md"), "hello world");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Edit" }));
    const box = await area();
    box.setSelectionRange(6, 11);
    await user.click(screen.getByRole("button", { name: "Bold" }));
    await waitFor(() => expect(box.value).toBe("hello **world**"));
    expect(box.selectionStart).toBe(8);
    expect(box.selectionEnd).toBe(13);

    await user.click(screen.getByRole("button", { name: "Preview" }));
    expect((await screen.findByText("world")).tagName).toBe("STRONG");
    await user.click(screen.getByRole("button", { name: "Write" }));
    expect((await area()).value).toBe("hello **world**");
  });
});
