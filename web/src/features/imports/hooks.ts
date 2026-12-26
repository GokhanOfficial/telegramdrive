import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { nodes } from "@/api/endpoints";
import type { Id, ImportSessionState } from "@/api/types";

/** Default refresh rate of live import state. */
export const POLL_MS = 3000;

/** Sessions that still change on their own, so their views keep polling. */
export const isActiveState = (s: ImportSessionState) => s === "listening" || s === "queued" || s === "running";

/** Explorer caches that show imported files; refreshed as imports complete. */
const EXPLORER_KEYS = [["children"], ["node"], ["tree"], ["storage"], ["me"], ["recent"], ["search"]] as const;

/** Refreshes the explorer whenever `completed` grows (not on first sight of a value). */
export function useRefreshOnCompleted(completed: number | undefined): void {
  const qc = useQueryClient();
  const prev = useRef<number | undefined>(undefined);
  useEffect(() => {
    if (completed === undefined) return;
    if (prev.current !== undefined && completed > prev.current) {
      for (const queryKey of EXPLORER_KEYS) void qc.invalidateQueries({ queryKey });
    }
    prev.current = completed;
  }, [completed, qc]);
}

/** Re-renders every `ms` while `active`, returning the current time. */
export function useNow(active: boolean, ms = 1000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!active) return;
    setNow(Date.now());
    const id = setInterval(() => setNow(Date.now()), ms);
    return () => clearInterval(id);
  }, [active, ms]);
  return now;
}

/** "04:59": whole seconds left, never negative. */
export function formatCountdown(msLeft: number): string {
  const s = Math.max(0, Math.ceil(msLeft / 1000));
  return `${String(Math.floor(s / 60)).padStart(2, "0")}:${String(s % 60).padStart(2, "0")}`;
}


export interface ImportOptions {
  target: Id;
  encrypt: boolean;
}

/** Path of a folder as "/" or "/Documents/Reports". */
export function useFolderPath(id: Id): string {
  const q = useQuery({ queryKey: ["node", id], queryFn: ({ signal }) => nodes.get(id, signal) });
  if (id === "0") return "/";
  if (!q.data) return "…";
  return "/" + [...q.data.path.slice(1), { name: q.data.name }].map((p) => p.name).join("/");
}

