import type { QueryClient } from "@tanstack/react-query";

const CHANNEL = "tgd.cache";
const STORAGE_KEY = "tgd.cache.sync";

interface SyncMessage {
  sender: string;
  keys: readonly (readonly unknown[])[];
}

const clientIds = new WeakMap<QueryClient, string>();
const openChannels = new WeakMap<QueryClient, BroadcastChannel>();
let seq = 0;

function idOf(qc: QueryClient): string {
  let id = clientIds.get(qc);
  if (!id) {
    id = `t${Date.now().toString(36)}-${++seq}-${Math.random().toString(36).slice(2, 8)}`;
    clientIds.set(qc, id);
  }
  return id;
}

function isSyncMessage(value: unknown): value is SyncMessage {
  if (typeof value !== "object" || value === null) return false;
  const candidate = value as Record<string, unknown>;
  return typeof candidate.sender === "string" && Array.isArray(candidate.keys);
}

function applyMessage(client: QueryClient, myId: string, value: unknown): void {
  if (!isSyncMessage(value) || value.sender === myId) return;
  for (const queryKey of value.keys) {
    if (Array.isArray(queryKey) && queryKey.length > 0) {
      void client.invalidateQueries({ queryKey });
    }
  }
}

/**
 * Listens for cache invalidations broadcast by other tabs so lists stay fresh
 * even with `refetchOnWindowFocus: false`. Uses `BroadcastChannel` when
 * available and falls back to `localStorage` `storage` events otherwise.
 */
export function subscribeTabSync(client: QueryClient): () => void {
  const myId = idOf(client);
  if (typeof BroadcastChannel === "function") {
    try {
      const ch = new BroadcastChannel(CHANNEL);
      openChannels.set(client, ch);
      ch.onmessage = (event) => applyMessage(client, myId, event.data);
      return () => {
        if (openChannels.get(client) === ch) openChannels.delete(client);
        ch.onmessage = null;
        ch.close();
      };
    } catch {
      // Fall through to storage events when BroadcastChannel is restricted.
    }
  }
  if (typeof window === "undefined") return () => undefined;
  const onStorage = (event: StorageEvent) => {
    if (event.key !== STORAGE_KEY || !event.newValue) return;
    try {
      applyMessage(client, myId, JSON.parse(event.newValue));
    } catch {
      // Ignore malformed payloads.
    }
  };
  window.addEventListener("storage", onStorage);
  return () => window.removeEventListener("storage", onStorage);
}

/** Notifies other open tabs to invalidate the given query keys. */
export function broadcastInvalidation(client: QueryClient, keys: readonly (readonly unknown[])[]): void {
  if (keys.length === 0) return;
  const message: SyncMessage = { sender: idOf(client), keys };
  if (typeof BroadcastChannel === "function") {
    try {
      const existing = openChannels.get(client);
      if (existing) {
        existing.postMessage(message);
        return;
      }
      const temp = new BroadcastChannel(CHANNEL);
      try {
        temp.postMessage(message);
      } finally {
        temp.close();
      }
      return;
    } catch {
      // Fall through to localStorage fallback.
    }
  }
  if (typeof window === "undefined") return;
  try {
    window.localStorage?.setItem(STORAGE_KEY, JSON.stringify({ ...message, t: Date.now(), n: ++seq }));
  } catch {
    // Ignore storage quota or private-mode errors.
  }
}

/** Invalidates the given query keys locally and broadcasts them to other tabs. */
export function invalidateAndBroadcast(client: QueryClient, keys: readonly (readonly unknown[])[]): void {
  for (const queryKey of keys) void client.invalidateQueries({ queryKey });
  broadcastInvalidation(client, keys);
}
