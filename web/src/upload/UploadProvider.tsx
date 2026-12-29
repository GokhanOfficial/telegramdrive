import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { createContext, useCallback, useContext, useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from "react";
import type { DriveNode, Id } from "@/api/types";
import { useSessionState } from "@/app/session";
import { invalidateAndBroadcast } from "@/app/tabSync";
import { resolveConflicts } from "@/features/explorer/conflictPrompt";
import { WorkerHasher } from "@/hash/hasher";
import { isActive, UploadManager, type AddEntry, type UploadView } from "./manager";
import { httpTransport, localUploadStorage } from "./transport";

const Ctx = createContext<UploadManager | null>(null);

const IDLE_FLUSH_MS = 400;
const ACTIVE_THROTTLE_MS = 2000;

/**
 * Returns the tree query parents affected by newly ensured folders: each parent
 * that gained a subfolder, plus any cached ancestor whose row still shows
 * `has_subdirs: false` (so its expand chevron appears).
 */
function affectedTreeParents(qc: QueryClient, folderParents: readonly Id[]): Id[] {
  if (folderParents.length === 0) return [];
  const out = new Set<Id>(folderParents);
  for (const [key, nodes] of qc.getQueriesData<DriveNode[]>({ queryKey: ["tree"] })) {
    const parent = key[1];
    if (typeof parent !== "string" || out.has(parent) || !Array.isArray(nodes)) continue;
    if (nodes.some((n) => out.has(n.id) && !n.has_subdirs)) out.add(parent);
  }
  return [...out];
}

export function UploadProvider({
  userId,
  concurrency,
  dedupMinBytes,
  children,
}: {
  userId: Id;
  concurrency: number;
  dedupMinBytes: number;
  children: ReactNode;
}) {
  const qc = useQueryClient();
  const touchedChildren = useRef(new Set<Id>());
  const touchedTree = useRef(new Set<Id>());
  const flush = useRef<ReturnType<typeof setTimeout> | null>(null);
  const flushDueAt = useRef(0);
  const lastFlushAt = useRef(0);
  const [manager] = useState(() => {
    let instance: UploadManager | null = null;
    const runFlush = () => {
      flush.current = null;
      flushDueAt.current = 0;
      lastFlushAt.current = Date.now();
      const parents = [...touchedChildren.current];
      touchedChildren.current.clear();
      const treeParents = affectedTreeParents(qc, [...touchedTree.current]);
      touchedTree.current.clear();
      if (parents.length === 0 && treeParents.length === 0) return;
      const keys: (readonly unknown[])[] = [
        ...parents.map((p) => ["children", p] as const),
        ...treeParents.map((p) => ["tree", p] as const),
        ["me"],
        ["recent"],
        ["search"],
        ["storage"],
      ];
      invalidateAndBroadcast(qc, keys);
    };
    // Coalesce refreshes: flush quickly for the first arrival or once uploads go
    // idle, and throttle during sustained large batches to avoid request storms.
    const schedule = () => {
      const now = Date.now();
      if (flush.current && flushDueAt.current <= now + IDLE_FLUSH_MS) return;
      const hasActive = instance?.hasActive() ?? false;
      const delay =
        hasActive && lastFlushAt.current > 0
          ? Math.max(IDLE_FLUSH_MS, lastFlushAt.current + ACTIVE_THROTTLE_MS - now)
          : IDLE_FLUSH_MS;
      const dueAt = now + delay;
      if (flush.current) {
        if (dueAt >= flushDueAt.current) return;
        clearTimeout(flush.current);
      }
      flushDueAt.current = dueAt;
      flush.current = setTimeout(runFlush, delay);
    };
    instance = new UploadManager({
      transport: httpTransport,
      hasher: new WorkerHasher(),
      storage: localUploadStorage(userId),
      concurrency,
      dedupMinBytes,
      // Coalesce progress notifications to ~8 renders per second.
      schedule: (f) => setTimeout(f, 120),
      onCompleted: (_node, parentId) => {
        touchedChildren.current.add(parentId);
        schedule();
      },
      // A folder upload adds folders above the files, also to the one on screen.
      onFolder: (parentId) => {
        touchedChildren.current.add(parentId);
        touchedTree.current.add(parentId);
        schedule();
      },
    });
    return instance;
  });
  useEffect(
    () => () => {
      if (flush.current) clearTimeout(flush.current);
    },
    [],
  );
  useEffect(() => manager.setConcurrency(concurrency), [manager, concurrency]);
  useEffect(() => manager.setDedupMinBytes(dedupMinBytes), [manager, dedupMinBytes]);
  const session = useSessionState();
  useEffect(() => {
    // Uploads that stopped because the session ended go on after signing in again.
    if (session === "ok") for (const u of manager.getSnapshot()) if (u.error === "unauthenticated") manager.retry(u.key);
  }, [manager, session]);
  useEffect(() => {
    const warn = (e: BeforeUnloadEvent) => {
      if (manager.getSnapshot().some(isActive)) e.preventDefault();
    };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [manager]);
  return <Ctx.Provider value={manager}>{children}</Ctx.Provider>;
}

export function useUploadManager(): UploadManager {
  const m = useContext(Ctx);
  if (!m) throw new Error("useUploadManager outside UploadProvider");
  return m;
}

/**
 * Queues entries after asking what to do with files whose name already exists
 * in their target folder (Replace / Keep both / Skip). Folder-tree uploads
 * (entries with `dirs`) merge into existing folders and are not checked.
 */
export function useEnqueueUploads(): (entries: AddEntry[]) => Promise<void> {
  const manager = useUploadManager();
  return useCallback(
    async (entries: AddEntry[]) => {
      const direct = entries.filter((e) => !e.dirs?.length);
      const byParent = new Map<Id, AddEntry[]>();
      for (const e of direct) byParent.set(e.parentId, [...(byParent.get(e.parentId) ?? []), e]);
      const decisions = new Map<Id, Map<string, "replace" | "keep_both" | "skip">>();
      for (const [parent, list] of byParent) {
        const d = await resolveConflicts(
          parent,
          list.map((e) => ({ name: e.file.name, kind: "file" as const })),
        );
        if (d === null) return; // cancelled: nothing is queued
        decisions.set(parent, d);
      }
      const out: AddEntry[] = [];
      for (const e of entries) {
        const d = e.dirs?.length ? undefined : decisions.get(e.parentId)?.get(e.file.name);
        if (d === "skip") continue;
        out.push(d ? { ...e, conflict: d } : e);
      }
      if (out.length) manager.add(out);
    },
    [manager],
  );
}

export function useUploads(): UploadView[] {
  const m = useUploadManager();
  return useSyncExternalStore(m.subscribe, m.getSnapshot);
}
