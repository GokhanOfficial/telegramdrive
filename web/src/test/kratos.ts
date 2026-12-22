import { vi } from "vitest";
import type { AuthConfig, MeResponse } from "@/api/types";
import type { KratosNode } from "@/api/kratos";

export const meFixture = (user: Partial<MeResponse["user"]> = {}): MeResponse => ({
  user: { id: "1", username: "ada", role: "user", locale: "en", quota_bytes: null, used_bytes: 0, root_id: "0", ...user },
  config: { dedup_min_bytes: 1, upload_concurrency: 1, trash_retention_days: 1, max_path_bytes: 1 },
});

export const authConfig = (over: Partial<AuthConfig> = {}): AuthConfig => ({
  kratos_public_url: "/_auth",
  portal_settings_url: "",
  invite_signup: true,
  ...over,
});

export const json = (status: number, body?: unknown, headers?: Record<string, string>) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status, headers });
export const apiError = (status: number, code: string) => json(status, { error: { code, message: code } });
export const kratosError = (status: number, id: string) => json(status, { error: { id, code: status, message: "for developers" } });

export const node = (name: string, value: unknown = "", group = "default", extra: Partial<KratosNode> = {}): KratosNode => ({
  type: "input",
  group,
  attributes: { name, value },
  messages: [],
  ...extra,
});

let flows = 0;
/** A flow in the shape Kratos v1.3.1 answers with. */
export function flow(kind: "login" | "settings", nodes: KratosNode[], messages: { id: number; type?: string }[] = []) {
  const id = `flow-${++flows}`;
  return {
    id,
    expires_at: new Date(Date.now() + 600_000).toISOString(),
    ui: {
      action: `http://internal.example.com/some/base/self-service/${kind}?flow=${id}`,
      nodes: [node("csrf_token", `csrf-${id}`), ...nodes],
      messages: messages.map((m) => ({ type: "error", text: "English text from Kratos", ...m })),
    },
  };
}

export const passkeyOptions = JSON.stringify({ publicKey: { challenge: "AQID", rpId: "example.com", allowCredentials: [] } });
export const firstFactor = (messages?: { id: number }[]) =>
  flow("login", [node("identifier"), node("password", "", "password"), node("passkey_challenge", passkeyOptions, "passkey"), node("passkey_login", "", "passkey")], messages);
export const secondFactor = (messages?: { id: number }[]) =>
  flow("login", [node("totp_code", "", "totp"), node("lookup_secret", "", "lookup_secret")], messages);

export interface Call {
  method: string;
  url: string;
  body: Record<string, unknown> | undefined;
  init: RequestInit;
}

type Handler = (call: Call) => Response | Promise<Response>;

/**
 * Replaces fetch with a route table keyed by "METHOD /path" (query ignored).
 * An array answers one call after another and repeats its last entry.
 */
export function stubServer(routes: Record<string, Handler | Handler[]>) {
  const calls: Call[] = [];
  const table = new Map(Object.entries(routes));
  const fetch = vi.fn(async (input: string, init: RequestInit = {}) => {
    const call: Call = {
      method: init.method ?? "GET",
      url: input,
      body: typeof init.body === "string" ? (JSON.parse(init.body) as Record<string, unknown>) : undefined,
      init,
    };
    calls.push(call);
    const handler = table.get(`${call.method} ${input.split("?")[0]}`);
    if (!handler) throw new Error(`unexpected request ${call.method} ${input}`);
    if (!Array.isArray(handler)) return handler(call);
    return (handler.length > 1 ? handler.shift()! : handler[0]!)(call);
  });
  vi.stubGlobal("fetch", fetch);
  return {
    calls,
    /** Requests to one route, in order. */
    to: (route: string) => calls.filter((c) => `${c.method} ${c.url.split("?")[0]}` === route),
    set: (route: string, handler: Handler | Handler[]) => table.set(route, handler),
  };
}

/** Makes the browser offer passkeys that `get` and `create` answer. */
export function stubPasskeys(over: { get?: () => Promise<unknown>; create?: () => Promise<unknown> } = {}) {
  const bytes = new Uint8Array([1, 2, 3]).buffer;
  const get = vi.fn(
    over.get ??
      (async () => ({
        id: "cred",
        rawId: bytes,
        type: "public-key",
        response: { authenticatorData: bytes, clientDataJSON: bytes, signature: bytes, userHandle: null },
      })),
  );
  const create = vi.fn(over.create ?? (async () => null));
  vi.stubGlobal("PublicKeyCredential", function PublicKeyCredential() {});
  Object.defineProperty(navigator, "credentials", { value: { get, create }, configurable: true });
  return { get, create };
}
