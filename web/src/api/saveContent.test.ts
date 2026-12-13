import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "./client";
import { nodes } from "./endpoints";

afterEach(() => vi.unstubAllGlobals());

describe("nodes.saveContent", () => {
  it("PUTs the raw text with the CSRF and optimistic-lock headers", async () => {
    const fetchMock = vi.fn(async () => new Response(JSON.stringify({ id: "7" }), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    const out = await nodes.saveContent("7", "héllo", { expectedModified: "2026-12-01T00:00:00Z", mime: "text/markdown" });
    expect(out).toEqual({ id: "7" });
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe("/api/nodes/7/content");
    expect(init.method).toBe("PUT");
    expect(init.body).toBe("héllo");
    expect(init.credentials).toBe("same-origin");
    expect(init.headers).toMatchObject({
      "X-TGD-CSRF": "1",
      "Content-Type": "text/markdown; charset=utf-8",
      "X-TGD-Expected-Modified": "2026-12-01T00:00:00Z",
    });
  });

  it("defaults to plain text and omits the lock header", async () => {
    const fetchMock = vi.fn(async () => new Response("{}", { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    await nodes.saveContent("7", "x");
    const init = (fetchMock.mock.calls[0] as unknown as [string, RequestInit])[1];
    expect(init.headers).toEqual({ Accept: "application/json", "X-TGD-CSRF": "1", "Content-Type": "text/plain; charset=utf-8" });
  });

  it("throws the server's error code", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ error: { code: "edit_conflict", message: "changed" } }), { status: 409 })),
    );
    const err = await nodes.saveContent("7", "x").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 409, code: "edit_conflict" });
  });
});
