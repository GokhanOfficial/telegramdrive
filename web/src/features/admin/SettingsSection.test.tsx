// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import type { Setting } from "@/api/types";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import { SettingsSection } from "./SystemSections";

vi.mock("./ProxySection", () => ({ ProxySection: () => null }));

await i18n.changeLanguage("en");
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("turns the folder size job off by sending 0, and shows 0 when it is off", async () => {
  // The server omits `min` when it is zero.
  let setting: Setting = {
    key: "folder-size-minutes", group: "storage", type: "int", value: 60, default: 60, locked: false, source: null, max: 10080,
  };
  const sent: unknown[] = [];
  vi.stubGlobal("fetch", vi.fn(async (_url: string, init?: RequestInit) => {
    if (init?.method === "PATCH") {
      const body = JSON.parse(String(init.body)) as { values: Record<string, number> };
      sent.push(body);
      setting = { ...setting, value: body.values["folder-size-minutes"]! };
    }
    return new Response(JSON.stringify({ settings: [setting] }), { headers: { "Content-Type": "application/json" } });
  }));
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <TooltipProvider>
        <SettingsSection />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  const user = userEvent.setup();
  const input = await screen.findByLabelText<HTMLInputElement>("Folder size interval (minutes)");
  expect(screen.getByText(/0 turns this off/)).toBeTruthy();

  await user.clear(input);
  await user.type(input, "0");
  expect(input.validity.valid).toBe(true);
  await user.click(screen.getByRole("button", { name: "Save" }));

  await waitFor(() => expect(sent).toEqual([{ values: { "folder-size-minutes": 0 } }]));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
  expect(input.value).toBe("0");
});
