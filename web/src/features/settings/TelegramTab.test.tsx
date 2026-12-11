// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { AdminAccount, Channel, MeResponse } from "@/api/types";
import { meKey, useMe } from "@/app/session";
import { TooltipProvider } from "@/components/ui/controls";
import { AddAccountPanel } from "@/features/admin/AddAccount";
import { EditAccountDialog } from "@/features/telegram/AccountDialogs";
import { StorageSetupBanner } from "@/features/telegram/StorageSetup";
import { meAccounts } from "@/api/endpoints";
import i18n from "@/i18n";
import { TelegramTab } from "./TelegramTab";

await i18n.changeLanguage("en");

const hash = "0123456789abcdef0123456789abcdef";

const me = (extra: Partial<MeResponse> = {}): MeResponse => ({
  user: { id: "7", username: "ada", role: "user", locale: "en", quota_bytes: null, used_bytes: 0, root_id: "0", totp_enabled: false },
  config: { dedup_min_bytes: 1, upload_concurrency: 1, trash_retention_days: 1, max_path_bytes: 1 },
  storage_ready: false,
  own_accounts_count: 0,
  own_channels_count: 0,
  ...extra,
});

const bot: AdminAccount = {
  id: "3",
  kind: "bot",
  label: "Ada bot",
  username: "ada_bot",
  premium: false,
  enabled: true,
  paused_until: null,
  used_today: 0,
  daily_quota: 1024,
  active_parts: 0,
  channels_accessible: 0,
  channels_total: 0,
  telegram_id: 1,
  rps: 20,
  max_concurrent_parts: 2,
  last_error: null,
  created_at: "2026-12-01T00:00:00Z",
  missing_channels: [],
};

const channel: Channel = {
  id: "9",
  telegram_id: 1234567890,
  title: "Ada files",
  owner: { id: "7", username: "ada" },
  message_count: 0,
  active: true,
  vault_published: true,
  admin_accounts: 0,
  missing_accounts: [{ id: "3", label: "Ada bot", username: "ada_bot", kind: "bot" }],
};

type Handler = (body: unknown) => unknown;

/** Routes "METHOD /path" to handlers; anything else fails the test loudly. */
function server(routes: Record<string, Handler>) {
  const calls: { route: string; body: unknown }[] = [];
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    const route = `${init.method} ${url}`;
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    calls.push({ route, body });
    const handler = routes[route];
    if (!handler) return new Response(JSON.stringify({ error: { code: "not_found", message: route } }), { status: 404 });
    const out = handler(body);
    return out === undefined ? new Response(null, { status: 204 }) : new Response(JSON.stringify(out));
  });
  return calls;
}

/** Keeps "me" observed, as the app shell does, so invalidation refetches it. */
function Observe({ children }: { children: ReactNode }) {
  useMe();
  return <>{children}</>;
}

function mount(ui: ReactNode, initial: MeResponse) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(meKey, initial);
  return render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <MemoryRouter>
          <Observe>{ui}</Observe>
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("Settings → Telegram", () => {
  it("requires own API credentials when the server has none, then adds the bot through /me", async () => {
    let added = false;
    const calls = server({
      "GET /api/me/accounts": () => ({ accounts: added ? [bot] : [], server_api_configured: false }),
      "GET /api/me/channels": () => ({ channels: [] }),
      "GET /api/auth/me": () => me({ own_accounts_count: added ? 1 : 0 }),
      "POST /api/me/accounts": () => {
        added = true;
        return bot;
      },
    });
    mount(<TelegramTab />, me());
    const user = userEvent.setup();
    await screen.findByText(/Start with a bot/);
    await user.click(screen.getByRole("button", { name: "Add account" }));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByText(/no default Telegram API credentials/)).toBeTruthy();
    await user.type(dialog.getByLabelText("Bot token"), "123:abc");
    const submit = dialog.getByRole("button", { name: "Add bot" }) as HTMLButtonElement;
    expect(submit.disabled).toBe(true);
    await user.type(dialog.getByLabelText("API ID"), "4242");
    await user.type(dialog.getByLabelText("API hash"), "short");
    expect(dialog.getByText("The API hash is 32 characters: 0–9 and a–f.")).toBeTruthy();
    expect(submit.disabled).toBe(true);
    await user.clear(dialog.getByLabelText("API hash"));
    await user.type(dialog.getByLabelText("API hash"), hash);
    await user.click(submit);

    expect(await screen.findByText("Ada bot")).toBeTruthy();
    expect(calls.find((c) => c.route === "POST /api/me/accounts")?.body).toEqual({ kind: "bot", token: "123:abc", app_id: 4242, app_hash: hash });
    // "me" is refetched, so the checklist advances without a reload.
    await waitFor(() => expect(document.querySelector('li[data-state="done"]')).toBeTruthy());
  });

  it("keeps the credentials optional and omits them when the server has a default", async () => {
    const calls = server({
      "GET /api/me/accounts": () => ({ accounts: [], server_api_configured: true }),
      "GET /api/me/channels": () => ({ channels: [] }),
      "GET /api/auth/me": () => me(),
      "POST /api/me/accounts": () => bot,
    });
    mount(<TelegramTab />, me());
    const user = userEvent.setup();
    await screen.findByText(/Start with a bot/);
    await user.click(screen.getByRole("button", { name: "Add account" }));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.queryByLabelText("API ID")).toBeNull();
    expect(dialog.getByRole("button", { name: /Custom Telegram API credentials/ }).getAttribute("aria-expanded")).toBe("false");
    await user.type(dialog.getByLabelText("Bot token"), "123:abc");
    await user.click(dialog.getByRole("button", { name: "Add bot" }));
    await waitFor(() => expect(calls.some((c) => c.route === "POST /api/me/accounts")).toBe(true));
    expect(calls.find((c) => c.route === "POST /api/me/accounts")?.body).toEqual({ kind: "bot", token: "123:abc" });
  });

  it("turns storage ready after an access check on the user's channel", async () => {
    let granted = false;
    const calls = server({
      "GET /api/me/accounts": () => ({ accounts: [bot], server_api_configured: true }),
      "GET /api/me/channels": () => ({ channels: [granted ? { ...channel, admin_accounts: 1, missing_accounts: [] } : channel] }),
      "GET /api/auth/me": () => me({ storage_ready: granted, own_accounts_count: 1, own_channels_count: 1 }),
      "POST /api/me/channels/check": () => {
        granted = true;
        return { checked: 1, granted: 1, missing: 0, errors: 0 };
      },
    });
    mount(<TelegramTab />, me({ own_accounts_count: 1, own_channels_count: 1 }));
    const user = userEvent.setup();
    await screen.findByText("Ada files");
    expect(document.querySelector('li[data-state="attention"]')).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Check access to Ada files" }));
    expect(await screen.findByText("Your storage is ready.")).toBeTruthy();
    expect(screen.getByText("1 account has access")).toBeTruthy();
    expect(calls.find((c) => c.route === "POST /api/me/channels/check")?.body).toEqual({ channel_id: "9" });
  });

  it("connects a pasted message link as the channel ID", async () => {
    const calls = server({
      "GET /api/me/accounts": () => ({ accounts: [bot] }),
      "GET /api/me/channels": () => ({ channels: [] }),
      "GET /api/auth/me": () => me(),
      "POST /api/me/channels": () => channel,
    });
    mount(<TelegramTab />, me());
    const user = userEvent.setup();
    await screen.findByText("Ada bot");
    await user.click(await screen.findByRole("button", { name: "Connect channel" }));
    const dialog = within(screen.getByRole("dialog"));
    // No Premium account: nothing offers to create the channel.
    expect(dialog.queryByRole("radio")).toBeNull();
    expect(dialog.getByText("@ada_bot")).toBeTruthy();
    await user.type(dialog.getByLabelText("Channel ID"), "https://t.me/c/1234567890/5");
    await user.click(dialog.getByRole("button", { name: "Connect channel" }));
    await waitFor(() => expect(calls.some((c) => c.route === "POST /api/me/channels")).toBe(true));
    expect(calls.find((c) => c.route === "POST /api/me/channels")?.body).toEqual({ telegram_id: 1234567890 });
  });
});

describe("Settings → Telegram channel creation", () => {
  it("lets a Premium account create the channel with a body the strict decoder accepts", async () => {
    const calls = server({
      "GET /api/me/accounts": () => ({ accounts: [{ ...bot, kind: "user", premium: true }] }),
      "GET /api/me/channels": () => ({ channels: [] }),
      "GET /api/auth/me": () => me(),
      "POST /api/me/channels": () => channel,
    });
    mount(<TelegramTab />, me());
    const user = userEvent.setup();
    await screen.findByText("Ada bot");
    await user.click(await screen.findByRole("button", { name: "Connect channel" }));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.queryByRole("textbox")).toBeNull();
    await user.click(dialog.getByRole("button", { name: "Create channel" }));
    await waitFor(() => expect(calls.some((c) => c.route === "POST /api/me/channels")).toBe(true));
    // The server rejects unknown fields, such as a channel title.
    expect(calls.find((c) => c.route === "POST /api/me/channels")?.body).toEqual({});
  });
});

describe("QR sign-in", () => {
  it("sends custom credentials and drops the QR box once Telegram asks for the 2FA password", async () => {
    const view = { id: "q1", expires_at: new Date(Date.now() + 60_000).toISOString() };
    const calls = server({
      "POST /api/me/accounts/qr": () => ({ ...view, step: "starting" }),
      "GET /api/me/accounts/qr/q1": () => ({ ...view, step: "password" }),
      "DELETE /api/me/accounts/qr/q1": () => undefined,
    });
    mount(<AddAccountPanel api={meAccounts} serverApiConfigured={false} onAdded={() => undefined} />, me());
    const user = userEvent.setup();
    await user.click(screen.getByRole("tab", { name: /QR/ }));
    await user.type(screen.getByLabelText("API ID"), "4242");
    await user.type(screen.getByLabelText("API hash"), hash);
    await user.click(screen.getByRole("button", { name: "Show QR code" }));
    expect(await screen.findByLabelText("Two-step verification password")).toBeTruthy();
    expect(document.querySelector(".bg-white")).toBeNull();
    expect(calls.find((c) => c.route === "POST /api/me/accounts/qr")?.body).toEqual({ app_id: 4242, app_hash: hash });
  });
});

describe("EditAccountDialog API credentials", () => {
  it("replaces credentials with a complete pair", async () => {
    const calls = server({ "PATCH /api/me/accounts/3": () => bot, "GET /api/auth/me": () => me() });
    const onClose = vi.fn();
    mount(<EditAccountDialog api={meAccounts} account={bot} serverApiConfigured onClose={onClose} />, me());
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Use custom credentials" }));
    await user.type(screen.getByLabelText("API ID"), "4242");
    await user.type(screen.getByLabelText("API hash"), hash);
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    const body = calls.find((c) => c.route === "PATCH /api/me/accounts/3")?.body;
    expect(body).toMatchObject({ app_id: 4242, app_hash: hash });
    expect(body).not.toHaveProperty("clear_api_credentials");
  });

  it("shows the custom API ID and can reset to the server default", async () => {
    const calls = server({
      "PATCH /api/me/accounts/3": () => bot,
      "GET /api/auth/me": () => me(),
    });
    const onClose = vi.fn();
    mount(
      <EditAccountDialog api={meAccounts} account={{ ...bot, has_custom_api_credentials: true, custom_app_id: 4242 }} serverApiConfigured onClose={onClose} />,
      me(),
    );
    const user = userEvent.setup();
    expect(screen.getByText("Using custom credentials · API ID 4242")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Reset to server default" }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(calls.find((c) => c.route === "PATCH /api/me/accounts/3")?.body).toMatchObject({ clear_api_credentials: true });
    expect(calls.find((c) => c.route === "PATCH /api/me/accounts/3")?.body).not.toHaveProperty("app_id");
  });

  it("blocks saving a half-entered replacement and won't reset without a server default", async () => {
    server({});
    mount(
      <EditAccountDialog api={meAccounts} account={{ ...bot, has_custom_api_credentials: true, custom_app_id: 4242 }} serverApiConfigured={false} onClose={() => undefined} />,
      me(),
    );
    const user = userEvent.setup();
    expect((screen.getByRole("button", { name: "Reset to server default" }) as HTMLButtonElement).disabled).toBe(true);
    await user.click(screen.getByRole("button", { name: "Replace credentials" }));
    await user.type(screen.getByLabelText("API ID"), "1");
    expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe("StorageSetupBanner", () => {
  it("marks what is done and what is still missing", () => {
    mount(<StorageSetupBanner me={me({ own_accounts_count: 1 })} />, me());
    const [account, channelStep] = screen.getAllByRole("listitem");
    expect(account!.getAttribute("data-state")).toBe("done");
    expect(channelStep!.getAttribute("data-state")).toBe("todo");
    expect(screen.getByRole("button", { name: "Set up Telegram" })).toBeTruthy();
  });
});
