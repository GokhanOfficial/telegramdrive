import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect, useSyncExternalStore } from "react";
import type { ApiError } from "@/api/client";
import { auth } from "@/api/endpoints";
import { endKratosSession } from "@/api/kratos";
import type { ClientConfig, MeResponse, User } from "@/api/types";

export const meKey = ["me"] as const;

export function useMe() {
  const locked = useKeyLocked();
  return useQuery({
    queryKey: meKey,
    queryFn: ({ signal }) => fetchMe(signal),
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

/** Where Kratos is and where account security lives. */
export function useAuthConfig() {
  return useQuery({ queryKey: ["auth-config"], queryFn: auth.config, staleTime: Infinity });
}

// ---- session state ---------------------------------------------------------------

/**
 * Whether the session behind the open page still works. Losing it or the
 * server never navigates away: uploads and playback stay on screen and the
 * shell shows a banner.
 */
export type SessionState = "ok" | "ended" | "unreachable";

let sessionState: SessionState = "ok";
const sessionListeners = new Set<() => void>();

export function setSessionState(next: SessionState): void {
  if (sessionState === next) return;
  sessionState = next;
  sessionListeners.forEach((l) => l());
}

export function useSessionState(): SessionState {
  return useSyncExternalStore(
    (fn) => {
      sessionListeners.add(fn);
      return () => sessionListeners.delete(fn);
    },
    () => sessionState,
  );
}

/** Follows API failures while somebody is signed in. */
export function noteSessionFailure(e: ApiError): void {
  if ((e.status === 401 && (e.code === "unauthenticated" || e.code === "second_factor_required")) || e.code === "account_disabled") {
    setSessionState("ended");
  } else if (sessionState !== "ended" && (e.code === "auth_unavailable" || e.code === "network")) {
    setSessionState("unreachable");
  }
}

async function fetchMe(signal?: AbortSignal): Promise<MeResponse> {
  const me = await auth.me(signal);
  setSessionState("ok");
  return me;
}

/** Asks again who is signed in. Another person gets a fresh page, not the old one's lists. */
export async function refreshMe(qc: QueryClient): Promise<MeResponse> {
  const before = qc.getQueryData<MeResponse>(meKey)?.user.id;
  const me = await fetchMe();
  if (before !== undefined && before !== me.user.id) window.location.assign("/files");
  else qc.setQueryData(meKey, me);
  return me;
}

/** Ends the session at Kratos and in this server's cache. */
export async function signOut(base: string): Promise<void> {
  // Without an answer from here, the server notices within seconds on its own.
  await endKratosSession(base, () => auth.logout().catch(() => undefined));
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
