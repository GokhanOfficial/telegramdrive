// Client for the Ory Kratos self-service API (browser flows as JSON, v1.3).
// `base` is KRATOS_PUBLIC_URL: a path on this origin when the server proxies a
// bundled Kratos, or the URL of a central one.
import { ApiError, parseRetryAfter } from "./client";

export interface KratosMessage {
  id: number;
  type: string;
  text: string;
  context?: Record<string, unknown>;
}

export interface KratosNode {
  type: string;
  group: string;
  attributes: {
    name?: string;
    value?: unknown;
    type?: string;
    /** Image nodes. */
    src?: string;
    /** Text nodes. */
    id?: string;
    text?: KratosMessage;
  };
  messages: KratosMessage[];
  meta?: { label?: KratosMessage };
}

export interface KratosFlow {
  id: string;
  expires_at: string;
  ui: { action: string; nodes: KratosNode[]; messages?: KratosMessage[] };
}

export interface KratosSession {
  id: string;
  authenticated_at?: string;
  issued_at?: string;
  devices?: { user_agent?: string }[];
}

/** Kratos rejected the submitted values; `messages` say why. */
export class FlowError extends Error {
  readonly messages: KratosMessage[];

  constructor(messages: KratosMessage[]) {
    super("The submission was rejected.");
    this.name = "FlowError";
    this.messages = messages;
  }
}

interface Reply {
  status: number;
  data: unknown;
  retryAfter: number | null;
}

async function request(base: string, path: string, init: { method?: string; body?: unknown; signal?: AbortSignal } = {}): Promise<Reply> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (init.body !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch(base + path, {
    method: init.method ?? "GET",
    headers,
    credentials: "include",
    cache: "no-store",
    body: init.body === undefined ? undefined : JSON.stringify(init.body),
    signal: init.signal,
  });
  const data: unknown = res.status === 204 ? null : await res.json().catch(() => null);
  return { status: res.status, data, retryAfter: parseRetryAfter(res.headers.get("Retry-After")) };
}

/**
 * Turns an error reply into an ApiError whose code has local copy. The text
 * Kratos sends is for developers and is never shown.
 */
function toError({ status, data, retryAfter }: Reply): ApiError {
  const e = (data as { error?: { id?: unknown; code?: unknown } } | null)?.error;
  const id = typeof e?.id === "string" ? e.id : "";
  // This server's proxy answers in its own format, where `code` is a string.
  const own = typeof e?.code === "string" ? e.code : "";
  let code = "sign_in_failed";
  if (own) code = own;
  else if (status === 410 || status === 404 || id === "self_service_flow_expired" || id === "security_csrf_violation") code = "flow_expired";
  else if (id.startsWith("session_")) code = id;
  else if (status === 429) code = "rate_limited";
  else if (status >= 500) code = "auth_unavailable";
  return new ApiError(status, code, "", {}, retryAfter);
}

function asFlow(data: unknown): KratosFlow | null {
  const flow = data as KratosFlow | null;
  return flow && typeof flow.id === "string" && Array.isArray(flow.ui?.nodes) ? flow : null;
}

/** Starts a flow. `query` is for example `?aal=aal2` or `?refresh=true`. */
export async function startFlow(base: string, kind: "login" | "settings", query = "", signal?: AbortSignal): Promise<KratosFlow> {
  const reply = await request(base, `/self-service/${kind}/browser${query}`, { signal });
  const flow = reply.status === 200 ? asFlow(reply.data) : null;
  if (!flow) throw toError(reply);
  return flow;
}

export type SubmitResult =
  | { kind: "done"; flow: KratosFlow | null }
  | { kind: "second_factor" }
  | { kind: "invalid"; flow: KratosFlow };

/** Submits a flow to its action. The host always stays `base`; only path and query come from the flow. */
export async function submitFlow(base: string, flow: KratosFlow, payload: Record<string, unknown>): Promise<SubmitResult> {
  const action = new URL(flow.ui.action, window.location.origin);
  const path = action.pathname.slice(action.pathname.indexOf("/self-service/"));
  const reply = await request(base, path + action.search, {
    method: "POST",
    body: { csrf_token: nodeValue(flow, "csrf_token"), ...payload },
  });
  if (reply.status === 200) return { kind: "done", flow: asFlow(reply.data) };
  if (reply.status === 400) {
    const next = asFlow(reply.data);
    if (next) return { kind: "invalid", flow: next };
  }
  if (reply.status === 422) {
    const target = (reply.data as { redirect_browser_to?: unknown } | null)?.redirect_browser_to;
    if (typeof target === "string" && target.includes("aal=aal2")) return { kind: "second_factor" };
  }
  const error = toError(reply);
  // A login refused without an error id: the identity itself is switched off.
  if (reply.status === 401 && error.code === "sign_in_failed" && path.startsWith("/self-service/login")) {
    throw new ApiError(401, "account_disabled", "");
  }
  throw error;
}

/**
 * Ends the session at Kratos. `beforeEnd` runs while the session still exists,
 * so the server can drop it from its cache first.
 */
export async function endKratosSession(base: string, beforeEnd: () => Promise<unknown> = async () => {}): Promise<void> {
  const reply = await request(base, "/self-service/logout/browser");
  if (reply.status === 401) return; // already signed out
  const token = (reply.data as { logout_token?: unknown } | null)?.logout_token;
  if (reply.status !== 200 || typeof token !== "string") throw toError(reply);
  await beforeEnd();
  const end = await request(base, `/self-service/logout?token=${encodeURIComponent(token)}`);
  if (end.status >= 400 && end.status !== 401) throw toError(end);
}

/** The current session and the user's other active ones. */
export async function fetchSessions(base: string, signal?: AbortSignal): Promise<{ current: KratosSession; others: KratosSession[] }> {
  const [current, others] = await Promise.all([
    request(base, "/sessions/whoami", { signal }),
    request(base, "/sessions", { signal }),
  ]);
  if (current.status !== 200) throw toError(current);
  if (others.status !== 200) throw toError(others);
  return { current: current.data as KratosSession, others: Array.isArray(others.data) ? (others.data as KratosSession[]) : [] };
}

/** Ends one other session, or all of them without an id. */
export async function revokeSession(base: string, id?: string): Promise<void> {
  const reply = await request(base, id ? `/sessions/${encodeURIComponent(id)}` : "/sessions", { method: "DELETE" });
  if (reply.status >= 400) throw toError(reply);
}

// ---- Reading flows ---------------------------------------------------------------

export function findNode(flow: KratosFlow | null | undefined, name: string): KratosNode | undefined {
  return flow?.ui.nodes.find((n) => (n.attributes.name ?? n.attributes.id) === name);
}

export function nodeValue(flow: KratosFlow | null | undefined, name: string): string {
  const v = findNode(flow, name)?.attributes.value;
  return typeof v === "string" ? v : "";
}

export function flowErrors(flow: KratosFlow): KratosMessage[] {
  return [...(flow.ui.messages ?? []), ...flow.ui.nodes.flatMap((n) => n.messages)].filter((m) => m.type === "error");
}

export function isExpired(flow: KratosFlow, now = Date.now()): boolean {
  const at = Date.parse(flow.expires_at);
  // A little early, so the flow does not run out while the request travels.
  return Number.isFinite(at) && at - 5_000 <= now;
}
