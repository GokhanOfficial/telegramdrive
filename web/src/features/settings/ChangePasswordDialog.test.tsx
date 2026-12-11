// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, renderHook, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { MeResponse } from "@/api/types";
import { meKey, setKeyLocked, useKeyLocked, useKeyLockSync } from "@/app/session";
import { ConfirmDialog } from "@/components/ui/overlays";
import i18n from "@/i18n";
import { ChangePasswordDialog } from "./ChangePasswordDialog";

await i18n.changeLanguage("en");

const me: MeResponse = {
  user: { id: "1", username: "ada", role: "user", locale: "en", quota_bytes: null, used_bytes: 0, root_id: "0", totp_enabled: true, has_password: true },
  config: { dedup_min_bytes: 1, upload_concurrency: 1, trash_retention_days: 1, max_path_bytes: 1 },
};

const reply = (status: number, code?: string) =>
  new Response(code ? JSON.stringify({ error: { code, message: code } }) : null, { status });

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("ChangePasswordDialog", () => {
  it("keeps the form open on a wrong current password, then submits with the TOTP code", async () => {
    const outcomes = [reply(403, "invalid_credentials"), reply(204)];
    const fetch = vi.fn(async (url: string, _init: RequestInit) => (url === "/api/auth/me" ? new Response(JSON.stringify(me)) : outcomes.shift()!));
    vi.stubGlobal("fetch", fetch);
    const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
    client.setQueryData(meKey, me);
    const onChanged = vi.fn();
    render(
      <QueryClientProvider client={client}>
        <ChangePasswordDialog onClose={() => undefined} onChanged={onChanged} />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();
    const current = screen.getByLabelText("Current password");
    await user.type(current, "wrong password!");
    await user.type(screen.getByLabelText("New password"), "a new long password");
    await user.type(screen.getByLabelText("Confirm new password"), "a new long password");
    const submit = screen.getByRole("button", { name: "Update password" });
    expect((submit as HTMLButtonElement).disabled).toBe(true); // TOTP still missing
    await user.type(screen.getByLabelText("Authentication code"), "123456");
    await user.click(submit);

    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Your current password is wrong.");
    expect(current.getAttribute("aria-invalid")).toBe("true");
    expect(document.activeElement).toBe(current);
    expect(onChanged).not.toHaveBeenCalled();

    await user.clear(current);
    await user.type(current, "right password!");
    await user.click(submit);
    expect(onChanged).toHaveBeenCalledOnce();
    // The success path also refetches "me", so pick the second password request.
    const sent = fetch.mock.calls.filter(([url]) => url === "/api/auth/password");
    expect(sent).toHaveLength(2);
    expect(JSON.parse(String(sent[1]![1].body))).toEqual({
      current_password: "right password!",
      new_password: "a new long password",
      totp_code: "123456",
    });
  });
});

describe("key lock sync", () => {
  it("follows fresh responses and ignores ones without the field", () => {
    setKeyLocked(false);
    const lock = renderHook(() => useKeyLocked());
    const sync = renderHook((p: { data: MeResponse; dataUpdatedAt: number }) => useKeyLockSync(p), {
      initialProps: { data: { ...me, key_locked: true } as MeResponse, dataUpdatedAt: 1 },
    });
    lock.rerender();
    expect(lock.result.current).toBe(true);

    sync.rerender({ data: me, dataUpdatedAt: 2 });
    lock.rerender();
    expect(lock.result.current).toBe(true);

    // A 423 set the flag after an "unlocked" answer; the next identical answer clears it.
    const unlocked = { ...me, key_locked: false };
    sync.rerender({ data: unlocked, dataUpdatedAt: 3 });
    setKeyLocked(true);
    sync.rerender({ data: unlocked, dataUpdatedAt: 4 });
    lock.rerender();
    expect(lock.result.current).toBe(false);
  });
});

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
