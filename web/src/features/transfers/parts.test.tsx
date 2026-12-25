// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { accounts } from "@/api/endpoints";
import type { AccountStatus } from "@/api/types";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import { AccountQuotas } from "./parts";

await i18n.changeLanguage("en");
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it("gives the account name and the username a line each, with the full text on hover", async () => {
  const account = {
    id: "1", kind: "bot", label: "Upload bot 1", username: "example_drive_1_bot", premium: false, enabled: true, paused_until: null,
    used_today: 0, daily_quota: 1000, active_parts: 0, channels_total: 1, channels_accessible: 1,
  } as unknown as AccountStatus;
  vi.spyOn(accounts, "status").mockResolvedValue({ accounts: [account] });
  render(
    <QueryClientProvider client={new QueryClient()}>
      <TooltipProvider><AccountQuotas enabled /></TooltipProvider>
    </QueryClientProvider>,
  );
  const name = await screen.findByText("Upload bot 1");
  const username = screen.getByText("@example_drive_1_bot");
  expect(username.parentElement).not.toBe(name.parentElement);
  expect(name.title).toBe("Upload bot 1");
  expect(username.title).toBe("@example_drive_1_bot");
});
