// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import { meKey } from "@/app/session";
import { apiError, authConfig, firstFactor, flow, json, kratosError, meFixture, node, stubPasskeys, stubServer } from "@/test/kratos";
import SettingsPage from "./SettingsPage";

await i18n.changeLanguage("en");

function open(tab: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(meKey, meFixture());
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <MemoryRouter initialEntries={[`/settings/${tab}`]}>
          <Routes>
            <Route path="/settings/:tab?" element={<SettingsPage />} />
          </Routes>
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return userEvent.setup();
}

const settings = () =>
  flow("settings", [
    node("password", "", "password"),
    node("passkey_create_data", "{}", "passkey"),
    node("passkey_remove", "pk-1", "passkey", { meta: { label: { id: 1, type: "info", text: "", context: { display_name: "Laptop" } } } }),
    node("totp_code", "", "totp"),
  ]);
const routes = {
  "GET /api/auth/me": () => json(200, meFixture()),
  "GET /api/auth/config": () => json(200, authConfig()),
  "GET /_auth/self-service/settings/browser": () => json(200, settings()),
  "GET /_auth/sessions/whoami": () => json(200, { id: "s1", authenticated_at: new Date().toISOString() }),
  "GET /_auth/sessions": () => json(200, [{ id: "s2", devices: [{ user_agent: "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0" }] }]),
  "GET /_auth/self-service/login/browser": () => json(200, firstFactor()),
  "POST /_auth/self-service/login": () => json(200, {}),
};

beforeEach(() => stubPasskeys());
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("hands account security to the portal when one is configured", async () => {
  const server = stubServer({ ...routes, "GET /api/auth/config": () => json(200, authConfig({ portal_settings_url: "https://auth.example.com/settings" })) });
  open("security");
  expect((await screen.findByRole("link", { name: "Account & passkey settings" })).getAttribute("href")).toBe("https://auth.example.com/settings");
  expect(server.calls.some((c) => c.url.includes("self-service"))).toBe(false);
});

it("confirms who it is when Kratos wants a recent sign-in, then finishes the change", async () => {
  const server = stubServer({
    ...routes,
    "POST /_auth/self-service/settings": [() => kratosError(403, "session_refresh_required"), () => json(200, settings())],
  });
  const user = open("security");
  await user.type(await screen.findByLabelText("New password"), "a long password");
  await user.type(screen.getByLabelText("Confirm new password"), "a long password");
  await user.click(screen.getByRole("button", { name: "Update password" }));
  const dialog = await screen.findByRole("dialog", { name: "Confirm it's you" });
  await user.click(await within(dialog).findByRole("button", { name: "Sign in with a passkey" }));
  await waitFor(() => expect(server.to("POST /_auth/self-service/settings")).toHaveLength(2));
  expect(server.to("POST /_auth/self-service/settings")[1]!.body).toMatchObject({ method: "password", password: "a long password" });
  expect(server.to("GET /_auth/self-service/login/browser")[0]!.url).toContain("?refresh=true");
  await waitFor(() => expect(screen.getByLabelText("New password")).toHaveProperty("value", ""));
});

it("removes passkeys and ends other sessions", async () => {
  const server = stubServer({
    ...routes,
    "POST /_auth/self-service/settings": () => json(200, settings()),
    "DELETE /_auth/sessions/s2": () => json(204),
  });
  const user = open("security");
  await user.click(await screen.findByRole("button", { name: "Remove Laptop" }));
  await waitFor(() => expect(server.to("POST /_auth/self-service/settings")[0]?.body).toMatchObject({ method: "passkey", passkey_remove: "pk-1" }));
  await user.click(await screen.findByRole("button", { name: "Sign out Firefox on Linux" }));
  await waitFor(() => expect(server.to("DELETE /_auth/sessions/s2")).toHaveLength(1));
});

it("re-authenticates in place before creating an app password", async () => {
  const server = stubServer({
    ...routes,
    "GET /api/auth/app-passwords": () => json(200, { items: [] }),
    "GET /api/auth/s3-credentials": () => json(200, { items: [] }),
    "POST /api/auth/app-passwords": [
      () => apiError(403, "reauthentication_required"),
      () => json(201, { id: "1", label: "laptop", created_at: "2030-01-01T00:00:00Z", password: "generated-secret" }),
    ],
  });
  const user = open("connections");
  await user.click((await screen.findAllByRole("button", { name: "Create" }))[0]!);
  const create = await screen.findByRole("dialog", { name: "New app password" });
  await user.type(within(create).getByLabelText("Name"), "laptop");
  await user.click(within(create).getByRole("button", { name: "Create" }));
  const confirm = await screen.findByRole("dialog", { name: "Confirm it's you" });
  await user.click(await within(confirm).findByRole("button", { name: "Sign in with a passkey" }));
  expect(await screen.findByRole("dialog", { name: "laptop is ready" })).toBeTruthy();
  expect(server.to("POST /api/auth/app-passwords").map((c) => c.body)).toEqual([{ label: "laptop" }, { label: "laptop" }]);
});
