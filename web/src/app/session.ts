import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useSyncExternalStore } from "react";
import { auth } from "@/api/endpoints";
import type { ClientConfig, MeResponse, User } from "@/api/types";

export const meKey = ["me"] as const;

export function useMe() {
  const locked = useKeyLocked();
  return useQuery({
    queryKey: meKey,
    queryFn: ({ signal }) => auth.me(signal),
    retry: false,
    staleTime: 60_000,
    // While locked, notice an unlock done elsewhere (another admin or tab).
    refetchInterval: (q) => (locked && q.state.data ? 30_000 : false),
  });
}

/** The signed-in user; only valid inside the authenticated shell. */
export function useUser(): User {
  const qc = useQueryClient();
  const { data } = useMe();
  const me = data ?? qc.getQueryData<MeResponse>(meKey);
  if (!me) throw new Error("useUser outside an authenticated route");
  return me.user;
}

export function useClientConfig(): ClientConfig {
  const { data } = useMe();
  return (
    data?.config ?? { dedup_min_bytes: 50_000_000, upload_concurrency: 3, trash_retention_days: 30, max_path_bytes: 1024 }
  );
}

// ---- master-key lock state (from /auth/me and 423 key_locked responses) --------

let locked = false;
const lockListeners = new Set<() => void>();

export function setKeyLocked(v: boolean): void {
  if (locked === v) return;
  locked = v;
  lockListeners.forEach((l) => l());
}

export function useKeyLocked(): boolean {
  return useSyncExternalStore(
    (fn) => {
      lockListeners.add(fn);
      return () => lockListeners.delete(fn);
    },
    () => locked,
  );
}

/**
 * Mirrors `key_locked` from every fresh "me" response into the lock store.
 * Responses without the field leave the current state alone.
 */
export function useKeyLockSync({ data, dataUpdatedAt }: { data?: MeResponse; dataUpdatedAt: number }): void {
  useEffect(() => {
    if (typeof data?.key_locked === "boolean") setKeyLocked(data.key_locked);
  }, [data, dataUpdatedAt]);
}
