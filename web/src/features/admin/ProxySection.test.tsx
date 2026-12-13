// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { admin } from "@/api/endpoints";
import type { TelegramProxyConfig } from "@/api/types";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import { ProxySection } from "./ProxySection";

await i18n.changeLanguage("en");

beforeAll(() => {
  // Radix Select needs these in jsdom.
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.setPointerCapture ??= () => {};
  Element.prototype.releasePointerCapture ??= () => {};
  Element.prototype.scrollIntoView ??= () => {};
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const cfg = (extra: Partial<TelegramProxyConfig> = {}): TelegramProxyConfig => ({
  type: "none",
  host: "",
  port: 0,
  username: "",
  has_password: false,
  has_secret: false,
  locked: false,
  source: null,
  ...extra,
});

function setup(initial: TelegramProxyConfig) {
  vi.spyOn(admin, "telegramProxy").mockResolvedValue(initial);
  const update = vi.spyOn(admin, "updateTelegramProxy").mockImplementation(async (b) => ({ ...initial, type: b.type }));
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <TooltipProvider>
        <ProxySection />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return { update, user: userEvent.setup() };
}

async function pick(user: ReturnType<typeof userEvent.setup>, name: string) {
  await user.click(await screen.findByRole("combobox", { name: "Proxy type" }));
  await user.click(await screen.findByRole("option", { name }));
}

describe("ProxySection", () => {
  it("reveals the fields that match the selected type", async () => {
    const { user } = setup(cfg());
    await screen.findByRole("combobox", { name: "Proxy type" });
    expect(screen.queryByLabelText("Host")).toBeNull();

    await pick(user, "SOCKS5");
    expect(screen.getByLabelText("Host")).toBeTruthy();
    expect(screen.getByLabelText("Port")).toBeTruthy();
    expect(screen.getByLabelText("Username (optional)")).toBeTruthy();
    expect(screen.getByLabelText("Password (optional)")).toBeTruthy();
    expect(screen.queryByLabelText("Secret")).toBeNull();

    await pick(user, "MTProxy");
    expect(screen.getByLabelText("Host")).toBeTruthy();
    expect(screen.getByLabelText("Secret")).toBeTruthy();
    expect(screen.queryByLabelText("Username (optional)")).toBeNull();

    await pick(user, "Direct (no proxy)");
    expect(screen.queryByLabelText("Host")).toBeNull();
  }, 20_000);

  it("omits the password when left blank and sends clear_password on clear", async () => {
    const { user, update } = setup(cfg({ type: "socks5", host: "p.example", port: 1080, username: "bob", has_password: true }));
    const pw = (await screen.findByLabelText("Password (optional)")) as HTMLInputElement;
    expect(pw.placeholder).toContain("Saved");

    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    expect(update.mock.calls[0]![0]).toEqual({ type: "socks5", host: "p.example", port: 1080, username: "bob" });

    await user.click(await screen.findByRole("button", { name: "Clear saved password" }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
    expect(update.mock.calls[1]![0]).toEqual({ type: "socks5", host: "p.example", port: 1080, username: "bob", clear_password: true });
  });

  it("rejects an out-of-range port without calling the API", async () => {
    const { user, update } = setup(cfg({ type: "mtproxy", host: "h", port: 443, has_secret: true }));
    const port = await screen.findByLabelText("Port");
    await user.clear(port);
    await user.type(port, "70000");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Port must be between 1 and 65535.")).toBeTruthy();
    expect(update).not.toHaveBeenCalled();
  });

  it("disables editing when locked and shows the source", async () => {
    const { update } = setup(cfg({ type: "socks5", host: "p", port: 1080, locked: true, source: "environment" }));
    expect(await screen.findByText(/set by|environment/)).toBeTruthy();
    expect(screen.getByText(/environment/)).toBeTruthy();
    expect((screen.getByLabelText("Host") as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByLabelText("Port") as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
    expect(update).not.toHaveBeenCalled();
  });
});
