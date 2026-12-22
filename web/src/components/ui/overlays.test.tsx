// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { ConfirmDialog } from "./overlays";

await i18n.changeLanguage("en");
afterEach(cleanup);

describe("ConfirmDialog", () => {
  it("stays open and explains a rejected action", async () => {
    const { ApiError } = await import("@/api/client");
    const onOpenChange = vi.fn();
    render(
      <ConfirmDialog
        open
        onOpenChange={onOpenChange}
        title="Delete?"
        confirmLabel="Delete user"
        onConfirm={() => Promise.reject(new ApiError(409, "user_in_use", "in use"))}
      />,
    );
    await userEvent.setup().click(screen.getByRole("button", { name: "Delete user" }));
    expect((await screen.findByRole("alert")).textContent).toContain("disable the account instead");
    expect(onOpenChange).not.toHaveBeenCalled();
  });
});
