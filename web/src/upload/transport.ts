import { ApiError, CSRF_HEADER, errorFromResponse, reportApiError } from "@/api/client";
import { nodes, uploads } from "@/api/endpoints";
import type { ChunkResponse, Id } from "@/api/types";
import type { PersistedUpload, UploadStorage, UploadTransport } from "./manager";

/** PUT with upload progress; fetch() cannot report request-body progress. */
function putWithProgress(
  url: string,
  body: Blob,
  onProgress: (sent: number) => void,
  signal: AbortSignal,
): Promise<ChunkResponse> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) return reject(new DOMException("Aborted", "AbortError"));
    const xhr = new XMLHttpRequest();
    xhr.open("PUT", url);
    xhr.setRequestHeader(CSRF_HEADER, "1");
    xhr.setRequestHeader("Content-Type", "application/octet-stream");
    xhr.setRequestHeader("Accept", "application/json");
    xhr.upload.onprogress = (ev) => onProgress(ev.loaded);
    const onAbort = () => xhr.abort();
    signal.addEventListener("abort", onAbort, { once: true });
    const cleanup = () => signal.removeEventListener("abort", onAbort);
    xhr.onload = () => {
      cleanup();
      if (xhr.status >= 200 && xhr.status < 300) {
        try {
          resolve(JSON.parse(xhr.responseText) as ChunkResponse);
        } catch {
          reject(new ApiError(xhr.status, "invalid_response", "Unreadable server response"));
        }
        return;
      }
      const err = errorFromResponse(xhr.status, xhr.statusText, xhr.responseText, xhr.getResponseHeader("Retry-After"));
      reportApiError(err);
      reject(err);
    };
    xhr.onerror = () => {
      cleanup();
      reportApiError(new ApiError(0, "network", ""));
      reject(new TypeError("Network error"));
    };
    xhr.ontimeout = xhr.onerror;
    xhr.onabort = () => {
      cleanup();
      reject(new DOMException("Aborted", "AbortError"));
    };
    xhr.send(body);
  });
}

export const httpTransport: UploadTransport = {
  create: uploads.create,
  status: uploads.status,
  cancel: async (id: Id) => {
    await uploads.cancel(id);
  },
  putChunk: (uploadId, partNo, offset, body, onProgress, signal) =>
    putWithProgress(
      `/api/uploads/${encodeURIComponent(uploadId)}/parts/${partNo}?offset=${offset}`,
      body,
      onProgress,
      signal,
    ),
  ensureDir: async (parentId, name) => (await nodes.mkdir({ parent_id: parentId, name, exist_ok: true })).id,
};

const STORAGE_KEY = "tgd.uploads.v1";

/** Persists resumable sessions per user in localStorage. */
export function localUploadStorage(userId: Id): UploadStorage {
  const key = `${STORAGE_KEY}.${userId}`;
  return {
    load() {
      try {
        const raw = localStorage.getItem(key);
        const parsed: unknown = raw ? JSON.parse(raw) : [];
        return Array.isArray(parsed) ? (parsed as PersistedUpload[]).filter((p) => p && typeof p.uploadId === "string") : [];
      } catch {
        return [];
      }
    },
    save(items) {
      try {
        if (items.length === 0) localStorage.removeItem(key);
        else localStorage.setItem(key, JSON.stringify(items));
      } catch {
        // Storage full or blocked: resume after reload is best-effort.
      }
    },
  };
}
