// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { admin } from "@/api/endpoints";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import { EncryptionSection } from "./SystemSections";

vi.mock("@/app/session", () => ({
  useMe: () => ({ data: { encryption_enabled: true } }),
  useKeyLocked: () => false,
  setKeyLocked: vi.fn(),
}));

await i18n.changeLanguage("en");
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const show = (require_unlock: boolean, key_file_present: boolean) => {
  vi.spyOn(admin, "vault").mockResolvedValue({ require_unlock, key_file_present });
  render(
    <QueryClientProvider client={new QueryClient()}>
      <TooltipProvider><EncryptionSection /></TooltipProvider>
    </QueryClientProvider>,
  );
};

it("tells an unprotected key apart from a protected one, and points to the steps", async () => {
  show(false, true);
  expect(await screen.findByText("Not protected")).toBeTruthy();
  expect(screen.getByRole("link", { name: /How to protect the key/ }).getAttribute("href")).toContain("deploy/README.md#");
});

it("shows no steps once the key is protected", async () => {
  show(true, false);
  expect(await screen.findByText("Protected")).toBeTruthy();
  expect(screen.queryByRole("link")).toBeNull();
});

it("does not call the key protected while the old key file is still there", async () => {
  show(true, true);
  expect(await screen.findByText("Key file still on disk")).toBeTruthy();
  expect(screen.queryByText("Protected")).toBeNull();
  expect(screen.getByRole("link")).toBeTruthy();
});
