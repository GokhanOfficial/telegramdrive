// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { apiError, authConfig, firstFactor, flow, json, kratosError, meFixture, node, passkeyOptions, secondFactor, stubPasskeys, stubServer } from "@/test/kratos";
import { InvitePage } from "./InvitePage";
import { LoginPage } from "./LoginPage";

await i18n.changeLanguage("en");

const START = "GET /_auth/self-service/login/browser";
const SUBMIT = "POST /_auth/self-service/login";
const ME = "GET /api/auth/me";
const ok = () => json(200, { session: { id: "s" } });
const base = {
  "GET /api/setup": () => json(200, { step: "done" }),
  "GET /api/auth/config": () => json(200, authConfig()),
  [START]: () => json(200, firstFactor()),
  [ME]: () => json(200, meFixture()),
};

function Where() {
  const { pathname, search } = useLocation();
  return <p data-testid="where">{pathname + search}</p>;
}

function open(path = "/login") {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter initialEntries={[path]}>
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/invite/:token" element={<InvitePage />} />
          <Route path="*" element={<Where />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return userEvent.setup();
}

const arrived = async () => (await screen.findByTestId("where")).textContent;
const alertText = async () => (await screen.findByRole("alert")).textContent;

async function fillPassword(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await screen.findByRole("tab", { name: "Password" }));
  await user.type(screen.getByLabelText("Username or email"), "ada");
  await user.type(screen.getByLabelText("Password", { selector: "input" }), "secret");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
}

beforeEach(() => stubPasskeys());
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("sign-in page", () => {
  it("signs in with a passkey by default, without leaving the page", async () => {
    const server = stubServer({ ...base, [SUBMIT]: ok });
    const user = open("/login?next=%2Fstarred%3Fa%3D1");
    expect((await screen.findByRole("tab", { name: "Passkey" })).getAttribute("aria-selected")).toBe("true");
    expect(screen.queryByText(/SSO|OIDC/i)).toBeNull();
    await user.click(screen.getByRole("button", { name: "Sign in with a passkey" }));
    expect(await arrived()).toBe("/starred?a=1");

    const start = server.to(START)[0]!;
    expect(start.init).toMatchObject({ credentials: "include", headers: { Accept: "application/json" } });
    const [sent] = server.to(SUBMIT);
    // The host of the action is Kratos's own; the request stays on the public base.
    expect(sent!.url).toMatch(/^\/_auth\/self-service\/login\?flow=flow-\d+$/);
    expect(sent!.init.credentials).toBe("include");
    expect(sent!.body).toMatchObject({ method: "passkey", csrf_token: expect.stringContaining("csrf-flow-") });
    expect(JSON.parse(String(sent!.body!.passkey_login))).toMatchObject({ id: "cred", rawId: "AQID", type: "public-key" });
    expect(server.to(ME)).toHaveLength(1);
  });

  it("explains a wrong password in the card and accepts the next try", async () => {
    const server = stubServer({ ...base, [SUBMIT]: [() => json(400, firstFactor([{ id: 4000006 }])), ok] });
    const user = open();
    await fillPassword(user);
    expect(await alertText()).toBe("Wrong username, email or password.");
    expect(server.to(ME)).toHaveLength(0);
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    expect(await arrived()).toBe("/files");
    expect(server.to(SUBMIT)[1]!.body).toMatchObject({ method: "password", identifier: "ada", password: "secret" });
    expect(server.to(START)).toHaveLength(1);
  });

  it("renews an expired flow and submits again on its own", async () => {
    const server = stubServer({ ...base, [SUBMIT]: [() => kratosError(410, "self_service_flow_expired"), ok] });
    const user = open();
    await fillPassword(user);
    expect(await arrived()).toBe("/files");
    expect(server.to(START)).toHaveLength(2);
    const [first, second] = server.to(SUBMIT);
    expect(second!.url).not.toBe(first!.url);
    expect(second!.body!.csrf_token).not.toBe(first!.body!.csrf_token);
  });

  it("renews a flow that ran out while the page was open before using it", async () => {
    const stale = { ...firstFactor(), expires_at: new Date(Date.now() - 1000).toISOString() };
    const server = stubServer({ ...base, [START]: [() => json(200, stale), () => json(200, firstFactor())], [SUBMIT]: ok });
    const user = open();
    await fillPassword(user);
    expect(await arrived()).toBe("/files");
    expect(server.to(SUBMIT)).toHaveLength(1);
    expect(server.to(SUBMIT)[0]!.url).not.toContain(stale.id);
  });

  it("asks for the second factor and also takes a recovery code", async () => {
    const server = stubServer({
      ...base,
      [START]: [() => json(200, firstFactor()), () => json(200, secondFactor())],
      [SUBMIT]: [ok, () => json(400, secondFactor([{ id: 4000008 }])), ok],
      [ME]: [() => apiError(401, "second_factor_required"), () => json(200, meFixture())],
    });
    const user = open();
    await fillPassword(user);
    await user.type(await screen.findByLabelText("Authentication code"), "123 456");
    await user.click(screen.getByRole("button", { name: "Verify" }));
    expect(await alertText()).toContain("That code isn't correct.");
    expect(server.to(START)[1]!.url).toContain("?aal=aal2");
    expect(server.to(SUBMIT)[1]!.body).toMatchObject({ method: "totp", totp_code: "123456" });

    await user.click(screen.getByRole("button", { name: "Use a recovery code" }));
    expect(screen.queryByRole("alert")).toBeNull();
    await user.type(screen.getByLabelText("Recovery code"), "abcd1234");
    await user.click(screen.getByRole("button", { name: "Verify" }));
    expect(await arrived()).toBe("/files");
    expect(server.to(SUBMIT)[2]!.body).toMatchObject({ method: "lookup_secret", lookup_secret: "abcd1234" });
  });

  it.each([
    ["the drive disabled the account", { [SUBMIT]: ok, [ME]: () => apiError(403, "account_disabled") }, "This account is disabled. Ask an administrator."],
    ["Kratos disabled the identity", { [SUBMIT]: () => json(401, { error: { code: 401 } }) }, "This account is disabled. Ask an administrator."],
    ["there were too many attempts", { [SUBMIT]: () => apiError(429, "rate_limited") }, "Too many"],
    ["Kratos is down", { [SUBMIT]: () => json(502) }, "The sign-in service can't be reached."],
    ["the cookie never arrived", { [SUBMIT]: ok, [ME]: () => apiError(401, "unauthenticated") }, "this site didn't receive the session"],
    ["Kratos sends an unknown message", { [SUBMIT]: () => json(400, firstFactor([{ id: 4999999 }])) }, "This didn't work."],
  ])("explains when %s", async (_name, routes, text) => {
    stubServer({ ...base, ...routes });
    const user = open();
    await fillPassword(user);
    const shown = await alertText();
    expect(shown).toContain(text);
    expect(shown).not.toContain("English text from Kratos");
    expect(screen.getByLabelText("Username or email")).toHaveProperty("value", "ada");
  });

  it("takes a new challenge after a cancelled or refused passkey", async () => {
    stubPasskeys({ get: () => Promise.reject(new DOMException("closed", "NotAllowedError")) });
    const server = stubServer({ ...base, [SUBMIT]: [() => json(400, firstFactor([{ id: 4000015 }])), ok] });
    const user = open();
    await user.click(await screen.findByRole("button", { name: "Sign in with a passkey" }));
    expect(await alertText()).toBe("The passkey prompt was closed or timed out.");
    expect(server.to(SUBMIT)).toHaveLength(0);

    stubPasskeys();
    await user.click(screen.getByRole("button", { name: "Sign in with a passkey" }));
    expect(await screen.findByText("No account uses this passkey.")).toBeTruthy();
    expect(server.to(START)).toHaveLength(2);
    await user.click(screen.getByRole("button", { name: "Sign in with a passkey" }));
    expect(await arrived()).toBe("/files");
  });

  it("shows only the password form when passkeys are not available", async () => {
    vi.stubGlobal("PublicKeyCredential", undefined);
    stubServer(base);
    open();
    expect(await screen.findByLabelText("Username or email")).toBeTruthy();
    expect(screen.queryByRole("tab")).toBeNull();
  });

  it("enters directly with a session from elsewhere and never follows a foreign next", async () => {
    stubServer({ ...base, [START]: () => kratosError(400, "session_already_available") });
    open("/login?next=%2F%5Cevil.example.com");
    expect(await arrived()).toBe("/files");
  });

  it("offers a retry when the flow cannot start", async () => {
    stubServer({ ...base, [START]: [() => apiError(503, "auth_unavailable"), () => json(200, firstFactor())] });
    const user = open();
    await user.click(await screen.findByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("tab", { name: "Passkey" })).toBeTruthy();
  });

  it("talks to a central Kratos at its own URL and explains the first administrator", async () => {
    const central = "https://id.example.com";
    const server = stubServer({
      "GET /api/setup": () => json(200, { step: "admin" }),
      "GET /api/auth/config": () => json(200, authConfig({ kratos_public_url: central, invite_signup: false })),
      [`GET ${central}/self-service/login/browser`]: () => json(200, flow("login", [node("identifier"), node("password", "", "password"), node("passkey_challenge", passkeyOptions)])),
    });
    open();
    expect(await screen.findByText(/first person who signs in with the administrator role/)).toBeTruthy();
    await waitFor(() => expect(server.calls.some((c) => c.url.startsWith(central) && c.init.credentials === "include")).toBe(true));
    expect(screen.queryByText(/docker compose/)).toBeNull();
  });
});

describe("invitation page", () => {
  const invite = { "GET /api/invites/tok": () => json(200, { expires_at: "2030-01-01T00:00:00Z" }) };

  it("creates the account and signs in with it", async () => {
    const server = stubServer({
      ...base,
      ...invite,
      [ME]: [() => apiError(401, "unauthenticated"), () => json(200, meFixture())],
      "POST /api/invites/tok/accept": [() => apiError(409, "username_conflict"), () => json(201)],
      [SUBMIT]: ok,
    });
    const user = open("/invite/tok");
    await user.type(await screen.findByLabelText("Email"), "ada@example.com");
    await user.type(screen.getByLabelText("Username"), "ada");
    await user.type(screen.getByLabelText("Password"), "a long password");
    await user.type(screen.getByLabelText("Confirm password"), "a long password");
    await user.click(screen.getByRole("button", { name: "Create account" }));
    expect(await screen.findByText("An account with this username or email already exists.")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Create account" }));
    expect(await arrived()).toBe("/files");
    expect(server.to("POST /api/invites/tok/accept")[1]!.body).toEqual({ email: "ada@example.com", username: "ada", password: "a long password" });
    expect(server.to(SUBMIT)[0]!.body).toMatchObject({ method: "password", identifier: "ada" });
  });

  it("sends people to the central sign-in and back", async () => {
    stubServer({ ...base, ...invite, "GET /api/auth/config": () => json(200, authConfig({ invite_signup: false })), [ME]: () => apiError(401, "unauthenticated") });
    open("/invite/tok");
    expect((await screen.findByRole("link", { name: "Sign in" })).getAttribute("href")).toBe("/login?next=%2Finvite%2Ftok");
    expect(screen.queryByLabelText("Password")).toBeNull();
  });

  it("lets a signed-in person accept as they are", async () => {
    const server = stubServer({ ...base, ...invite, "POST /api/invites/tok/accept": () => json(204) });
    const user = open("/invite/tok");
    await user.click(await screen.findByRole("button", { name: "Accept invitation" }));
    expect(await arrived()).toBe("/files");
    expect(server.to("POST /api/invites/tok/accept")).toHaveLength(1);
  });
});
