import type { ErrorBody } from "./types";

/** Header the server requires on every mutating request (CSRF guard). */
export const CSRF_HEADER = "X-TGD-CSRF";

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly details: Record<string, unknown>;
  /** Seconds from the Retry-After header, when the server sent one. */
  readonly retryAfter: number | null;

  constructor(
    status: number,
    code: string,
    message: string,
    details: Record<string, unknown> = {},
    retryAfter: number | null = null,
  ) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.details = details;
    this.retryAfter = retryAfter;
  }
}

type Method = "GET" | "POST" | "PATCH" | "PUT" | "DELETE";

export type Query = Record<string, string | number | boolean | undefined | null>;

export function withQuery(path: string, query?: Query): string {
  if (!query) return path;
  const qs = new URLSearchParams();
  for (const [k, v] of Object.entries(query)) {
    if (v !== undefined && v !== null && v !== "") qs.set(k, String(v));
  }
  const s = qs.toString();
  return s ? `${path}?${s}` : path;
}

/** Parses a Retry-After header value (seconds or HTTP date) into seconds. */
export function parseRetryAfter(value: string | null, now = Date.now()): number | null {
  if (!value) return null;
  const n = Number(value);
  if (Number.isFinite(n) && n >= 0) return n;
  const at = Date.parse(value);
  if (Number.isNaN(at)) return null;
  return Math.max(0, Math.ceil((at - now) / 1000));
}

/** Builds an ApiError from a status, a response body text and headers. */
export function errorFromResponse(status: number, statusText: string, text: string, retryAfter: string | null): ApiError {
  let body: Partial<ErrorBody> = {};
  try {
    body = JSON.parse(text) as ErrorBody;
  } catch {
    // Non-JSON error (proxy, crash): fall through to a generic code.
  }
  const e = body.error;
  return new ApiError(
    status,
    e?.code ?? `http_${status}`,
    e?.message ?? statusText,
    e?.details ?? {},
    parseRetryAfter(retryAfter),
  );
}

type Listener = (e: ApiError) => void;
const listeners = new Set<Listener>();

/**
 * Observes every API failure (session, reachability and key-locked handling).
 * A request that got no answer is reported with status 0 and code `network`.
 */
export function onApiError(fn: Listener): () => void {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

export function reportApiError(e: ApiError): void {
  listeners.forEach((l) => l(e));
}

async function send(url: string, init: RequestInit): Promise<Response> {
  try {
    return await fetch(url, init);
  } catch (e) {
    if (e instanceof TypeError) reportApiError(new ApiError(0, "network", ""));
    throw e;
  }
}

async function finish<T>(res: Response): Promise<T> {
  if (!res.ok) {
    const err = errorFromResponse(res.status, res.statusText, await res.text().catch(() => ""), res.headers.get("Retry-After"));
    reportApiError(err);
    throw err;
  }
  if (res.status === 204) return undefined as T;
  const text = await res.text();
  return (text ? JSON.parse(text) : undefined) as T;
}

export async function request<T>(method: Method, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (method !== "GET") headers[CSRF_HEADER] = "1";
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const res = await send(`/api${path}`, {
    method,
    headers,
    credentials: "same-origin",
    body: body === undefined ? undefined : JSON.stringify(body),
    signal,
  });
  return finish<T>(res);
}

/** PUTs a raw text body (not JSON); the response is JSON like any other call. */
export async function putText<T>(path: string, text: string, headers: Record<string, string> = {}, signal?: AbortSignal): Promise<T> {
  const res = await send(`/api${path}`, {
    method: "PUT",
    headers: { Accept: "application/json", [CSRF_HEADER]: "1", ...headers },
    credentials: "same-origin",
    body: text,
    signal,
  });
  return finish<T>(res);
}

export const get = <T>(path: string, query?: Query, signal?: AbortSignal) =>
  request<T>("GET", withQuery(path, query), undefined, signal);
export const post = <T>(path: string, body?: unknown) => request<T>("POST", path, body ?? {});
export const put = <T>(path: string, body: unknown) => request<T>("PUT", path, body);
export const patch = <T>(path: string, body: unknown) => request<T>("PATCH", path, body);
export const del = <T = void>(path: string) => request<T>("DELETE", path);

export function isApiError(e: unknown, code?: string): e is ApiError {
  return e instanceof ApiError && (code === undefined || e.code === code);
}
