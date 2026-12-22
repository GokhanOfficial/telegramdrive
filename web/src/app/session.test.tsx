// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, renderHook, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/client";
import type { MeResponse } from "@/api/types";
import i18n from "@/i18n";
import { apiError, authConfig, firstFactor, json, meFixture, stubPasskeys, stubServer } from "@/test/kratos";
import { UploadProvider, useUploadManager } from "@/upload/UploadProvider";
import { App } from "./App";
import { SessionBanner } from "./SessionBanner";
import { AccountMenu } from "./Shell";
import { meKey, noteSessionFailure, setKeyLocked, setSessionState, useKeyLocked, useKeyLockSync, useSessionState } from "./session";

await i18n.changeLanguage("en");
const me = meFixture();

const client = () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  qc.setQueryData(meKey, me);
  return qc;
};
const show = (ui: React.ReactNode, qc = client()) => {
  render(
    <QueryClientProvider client={qc}>
      <MemoryRouter>{ui}</MemoryRouter>
    </QueryClientProvider>,
  );
  return userEvent.setup();
};

beforeEach(() => {
  setSessionState("ok");
  stubPasskeys();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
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
describe("losing the session", () => {
  const ended = new ApiError(401, "unauthenticated", "");

  it("keeps the page and continues after signing in on top of it", async () => {
    const server = stubServer({
      "GET /api/auth/config": () => json(200, authConfig()),
      "GET /_auth/self-service/login/browser": () => json(200, firstFactor()),
      "POST /_auth/self-service/login": () => json(200, {}),
      "GET /api/auth/me": () => json(200, me),
    });
    const user = show(
      <>
        <SessionBanner />
        <p>Video in progress</p>
      </>,
    );
    act(() => noteSessionFailure(ended));
    expect((await screen.findByRole("alert")).textContent).toContain("Your session has ended.");
    await user.click(await screen.findByRole("button", { name: "Sign in" }));
    await user.click(await screen.findByRole("button", { name: "Sign in with a passkey" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    expect(screen.getByText("Video in progress")).toBeTruthy();
    expect(server.to("GET /api/auth/me")).toHaveLength(1);
  });

  it("tells an unreachable server apart and recovers without a sign-in", async () => {
    const server = stubServer({
      "GET /api/auth/config": () => json(200, authConfig()),
      "GET /api/auth/me": [() => apiError(503, "auth_unavailable"), () => json(200, me)],
    });
    const user = show(<SessionBanner />);
    act(() => noteSessionFailure(new ApiError(0, "network", "")));
    expect((await screen.findByRole("alert")).textContent).toContain("The server can't be reached.");
    expect(screen.queryByRole("button", { name: "Sign in" })).toBeNull();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(server.to("GET /api/auth/me")).toHaveLength(1));
    expect(screen.getByRole("alert")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it("does not take other refusals for a lost session", () => {
    const state = renderHook(() => useSessionState());
    act(() => {
      noteSessionFailure(new ApiError(403, "forbidden", ""));
      noteSessionFailure(new ApiError(500, "internal", ""));
      noteSessionFailure(new ApiError(503, "telegram_unavailable", ""));
    });
    expect(state.result.current).toBe("ok");
    act(() => noteSessionFailure(ended));
    // A network error afterwards must not hide that a sign-in is needed.
    act(() => noteSessionFailure(new ApiError(0, "network", "")));
    expect(state.result.current).toBe("ended");
  });

  it("resumes uploads that stopped over it", async () => {
    const server = stubServer({ "POST /api/uploads": () => apiError(401, "unauthenticated") });
    let manager: ReturnType<typeof useUploadManager> | undefined;
    const Grab = () => {
      manager = useUploadManager();
      return null;
    };
    show(
      <UploadProvider userId="1" concurrency={1} dedupMinBytes={1e9}>
        <Grab />
      </UploadProvider>,
    );
    act(() => manager!.add([{ file: new File(["x"], "a.txt"), parentId: "0" }]));
    await waitFor(() => expect(manager!.getSnapshot()[0]).toMatchObject({ state: "error", error: "unauthenticated" }));
    act(() => setSessionState("ended"));
    expect(server.to("POST /api/uploads")).toHaveLength(1);
    act(() => setSessionState("ok"));
    await waitFor(() => expect(server.to("POST /api/uploads")).toHaveLength(2));
  });
});

describe("opening the app", () => {
  beforeEach(() => window.history.replaceState(null, "", "/files/7?x=1"));

  it("goes to the sign-in page without a session", async () => {
    stubServer({
      "GET /api/setup": () => json(200, { step: "done" }),
      "GET /api/auth/me": () => apiError(401, "unauthenticated"),
      "GET /api/auth/config": () => json(200, authConfig()),
      "GET /_auth/self-service/login/browser": () => json(200, firstFactor()),
    });
    render(<App />);
    expect(await screen.findByRole("heading", { name: "Sign in" })).toBeTruthy();
    expect(window.location.search).toBe("?next=%2Ffiles%2F7%3Fx%3D1");
  });

  it("does not call an outage a sign-out", async () => {
    stubServer({
      "GET /api/setup": () => json(200, { step: "done" }),
      "GET /api/auth/me": () => apiError(503, "auth_unavailable"),
    });
    render(<App />);
    expect(await screen.findByText(/sign-in service can't be reached/)).toBeTruthy();
    expect(window.location.pathname).toBe("/files/7");
  });
});

describe("account menu", () => {
  it("links to the account portal only when there is one", async () => {
    const open = vi.fn();
    vi.stubGlobal("open", open);
    const portal = "https://auth.example.com/settings";
    stubServer({ "GET /api/auth/config": () => json(200, authConfig({ portal_settings_url: portal })) });
    const user = show(<AccountMenu />);
    await user.click(screen.getByRole("button", { name: "Account" }));
    await user.click(await screen.findByRole("menuitem", { name: "Account & passkey settings" }));
    expect(open).toHaveBeenCalledWith(portal, "_blank", "noopener");
    cleanup();

    stubServer({ "GET /api/auth/config": () => json(200, authConfig()) });
    const other = show(<AccountMenu />);
    await other.click(screen.getByRole("button", { name: "Account" }));
    expect(await screen.findByRole("menuitem", { name: "Settings" })).toBeTruthy();
    expect(screen.queryByRole("menuitem", { name: "Account & passkey settings" })).toBeNull();
  });

  it("ends the session at Kratos and in the server's cache", async () => {
    const server = stubServer({
      "GET /api/auth/config": () => json(200, authConfig()),
      "GET /_auth/self-service/logout/browser": () => json(200, { logout_token: "t/1" }),
      "POST /api/auth/logout": () => json(204),
      "GET /_auth/self-service/logout": () => json(204),
    });
    const qc = client();
    const user = show(
      <Routes>
        <Route path="/" element={<AccountMenu />} />
        <Route path="/login" element={<p>Signed out</p>} />
      </Routes>,
      qc,
    );
    await waitFor(() => expect(server.calls).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Account" }));
    await user.click(await screen.findByRole("menuitem", { name: "Sign out" }));
    expect(await screen.findByText("Signed out")).toBeTruthy();
    expect(qc.getQueryData(meKey)).toBeUndefined();
    expect(server.calls.slice(1, 4).map((c) => c.url)).toEqual(["/_auth/self-service/logout/browser", "/api/auth/logout", "/_auth/self-service/logout?token=t%2F1"]);
  });
});
