import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from "react";
import { imports, nodes } from "@/api/endpoints";
import type { Id, ImportSession, ImportSessionState } from "@/api/types";
import { invalidateAndBroadcast } from "@/app/tabSync";

/** Default refresh rate of live import state. */
export const POLL_MS = 3000;

/** Sessions that still change on their own, so their views keep polling. */
export const isActiveState = (s: ImportSessionState) => s === "listening" || s === "queued" || s === "running";

/** Explorer caches that show imported files; refreshed as imports complete. */
const EXPLORER_KEYS = [["children"], ["node"], ["tree"], ["storage"], ["me"], ["recent"], ["search"]] as const;

interface ImportTracker {
  /** Session IDs kept under background polling until they leave active states. */
  tracked: Set<Id>;
  /** Tracked IDs that have appeared in at least one `/imports` list response. */
  seenInList: Set<Id>;
  /** Last observed completed file count per session ID. */
  completed: Map<Id, number>;
  listeners: Set<() => void>;
}

const trackers = new WeakMap<QueryClient, ImportTracker>();

function trackerFor(qc: QueryClient): ImportTracker {
  let tr = trackers.get(qc);
  if (!tr) {
    tr = { tracked: new Set(), seenInList: new Set(), completed: new Map(), listeners: new Set() };
    trackers.set(qc, tr);
  }
  return tr;
}

function notify(tr: ImportTracker): void {
  tr.listeners.forEach((fn) => fn());
}

/**
 * Records a newly started import so completion always invalidates explorer and
 * search caches—even if it finishes before the first queue poll or after the
 * import dialog is closed.
 */
export function noteStartedImport(qc: QueryClient, session: ImportSession): void {
  const tr = trackerFor(qc);
  if (!tr.completed.has(session.id)) tr.completed.set(session.id, 0);
  reconcileImportSessions(qc, [session], { trackActive: true });
}

/**
 * Compares observed import sessions against the last seen completed counts,
 * invalidating affected queries whenever any session completes more files.
 */
export function reconcileImportSessions(
  qc: QueryClient,
  sessions: readonly ImportSession[],
  opts?: { trackActive?: boolean; completeList?: boolean },
): void {
  const tr = trackerFor(qc);
  let grew = false;
  let trackedChanged = false;
  const present = new Set<Id>();

  for (const s of sessions) {
    present.add(s.id);
    if (opts?.completeList) tr.seenInList.add(s.id);
    const prev = tr.completed.get(s.id);
    const done = s.counts.completed;
    if (prev !== undefined && done > prev) grew = true;
    tr.completed.set(s.id, prev === undefined ? done : Math.max(prev, done));

    if (isActiveState(s.state)) {
      if (opts?.trackActive && !tr.tracked.has(s.id)) {
        tr.tracked.add(s.id);
        trackedChanged = true;
      }
    } else if (tr.tracked.delete(s.id)) {
      tr.seenInList.delete(s.id);
      trackedChanged = true;
    }
  }

  if (opts?.completeList) {
    for (const id of [...tr.tracked]) {
      // Only drop a missing session after we have seen it in the list at least
      // once, so a stale pre-start list response cannot untrack a new import.
      if (!present.has(id) && tr.seenInList.has(id)) {
        tr.tracked.delete(id);
        tr.seenInList.delete(id);
        trackedChanged = true;
      }
    }
  }

  if (trackedChanged) notify(tr);
  if (grew) invalidateAndBroadcast(qc, EXPLORER_KEYS);
}

/**
 * Shell-level watcher: keeps polling started imports even when the dialog is
 * closed, and stops as soon as no tracked session remains active.
 */
export function useTrackedImports(pollMs = POLL_MS): void {
  const qc = useQueryClient();
  const subscribe = useCallback(
    (onStoreChange: () => void) => {
      const tr = trackerFor(qc);
      tr.listeners.add(onStoreChange);
      return () => tr.listeners.delete(onStoreChange);
    },
    [qc],
  );
  const hasTracked = useSyncExternalStore(
    subscribe,
    () => trackerFor(qc).tracked.size > 0,
    () => false,
  );
  const list = useQuery({
    queryKey: ["imports", "list"],
    queryFn: ({ signal }) => imports.list(signal),
    enabled: hasTracked,
    refetchInterval: hasTracked ? pollMs : false,
  });
  useEffect(() => {
    if (list.data) reconcileImportSessions(qc, list.data.sessions, { completeList: true });
  }, [list.data, qc]);
}

/** Refreshes the explorer whenever `completed` grows (not on first sight of a value). */
export function useRefreshOnCompleted(completed: number | undefined): void {
  const qc = useQueryClient();
  const prev = useRef<number | undefined>(undefined);
  useEffect(() => {
    if (completed === undefined) return;
    if (prev.current !== undefined && completed > prev.current) {
      invalidateAndBroadcast(qc, EXPLORER_KEYS);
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
