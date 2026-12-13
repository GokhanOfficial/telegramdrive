// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ConflictMatch } from "@/api/types";
import i18n from "@/i18n";
import { ConflictDialog, type ConflictItem } from "./ConflictDialog";

await i18n.changeLanguage("en");
afterEach(cleanup);

const match = (name: string, kind: "file" | "dir" = "file"): ConflictMatch => ({
  name,
  id: `id-${name}`,
  kind,
  size: 2048,
  modified_at: "2024-05-01T10:00:00Z",
});
const item = (name: string, existing: "file" | "dir" = "file", incoming: "file" | "dir" = "file"): ConflictItem => ({
  name,
  existing: match(name, existing),
  incoming,
});

function setup(items: ConflictItem[]) {
  const onResolve = vi.fn();
  const onCancel = vi.fn();
  render(<ConflictDialog items={items} onResolve={onResolve} onCancel={onCancel} />);
  return { onResolve, onCancel, user: userEvent.setup() };
}
const btn = (name: RegExp) => screen.getByRole("button", { name });

describe("ConflictDialog", () => {
  it.each([
    [/^replace$/i, "replace"],
    [/^keep both$/i, "keep_both"],
    [/^skip$/i, "skip"],
  ])("resolves a single conflict via %s", async (label, decision) => {
    const { onResolve, user } = setup([item("a.txt")]);
    expect(screen.getByTestId("conflict-existing").textContent).toContain("2 KB");
    expect(screen.queryByText(/apply to all/i)).toBeNull();
    await user.click(btn(label));
    expect(onResolve).toHaveBeenCalledWith(new Map([["a.txt", decision]]));
  });

  it("walks through conflicts one by one", async () => {
    const { onResolve, user } = setup([item("a.txt"), item("b.txt")]);
    await user.click(btn(/^skip$/i));
    expect(onResolve).not.toHaveBeenCalled();
    await user.click(btn(/^replace$/i));
    expect(onResolve).toHaveBeenCalledWith(
      new Map([
        ["a.txt", "skip"],
        ["b.txt", "replace"],
      ]),
    );
  });

  it("applies one choice to all remaining conflicts", async () => {
    const { onResolve, user } = setup([item("a.txt"), item("b.txt"), item("c.txt")]);
    await user.click(screen.getByRole("checkbox", { name: /apply to all remaining conflicts \(3\)/i }));
    await user.click(btn(/^keep both$/i));
    expect(onResolve).toHaveBeenCalledTimes(1);
    expect(onResolve).toHaveBeenCalledWith(
      new Map([
        ["a.txt", "keep_both"],
        ["b.txt", "keep_both"],
        ["c.txt", "keep_both"],
      ]),
    );
  });

  it("never replaces a folder, even through apply-to-all", async () => {
    const { onResolve, user } = setup([item("a.txt"), item("docs", "dir", "dir")]);
    await user.click(screen.getByRole("checkbox", { name: /apply to all/i }));
    await user.click(btn(/^replace$/i));
    expect(onResolve).toHaveBeenCalledWith(
      new Map([
        ["a.txt", "replace"],
        ["docs", "keep_both"],
      ]),
    );
  });

  it("disables Replace for folders and explains why", () => {
    setup([item("docs", "dir", "dir")]);
    expect((btn(/^replace$/i) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(/folders can't be replaced/i)).toBeTruthy();
    expect((btn(/^keep both$/i) as HTMLButtonElement).disabled).toBe(false);
  });

  it("cancels the whole batch", async () => {
    const { onCancel, onResolve, user } = setup([item("a.txt"), item("b.txt")]);
    await user.click(btn(/^cancel$/i));
    expect(onCancel).toHaveBeenCalled();
    expect(onResolve).not.toHaveBeenCalled();
  });
});
