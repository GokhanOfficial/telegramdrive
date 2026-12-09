import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useSyncExternalStore } from "react";
import { auth } from "@/api/endpoints";
import type { ClientConfig, MeResponse, User } from "@/api/types";

export const meKey = ["me"] as const;

export function useMe() {
  return useQuery({ queryKey: meKey, queryFn: ({ signal }) => auth.me(signal), retry: false, staleTime: 60_000 });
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

// ---- master-key lock state (learned from 423 key_locked responses) -------------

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
