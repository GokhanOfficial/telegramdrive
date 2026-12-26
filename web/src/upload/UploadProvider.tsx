import { useQueryClient } from "@tanstack/react-query";
import { createContext, useCallback, useContext, useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from "react";
import type { Id } from "@/api/types";
import { useSessionState } from "@/app/session";
import { resolveConflicts } from "@/features/explorer/conflictPrompt";
import { WorkerHasher } from "@/hash/hasher";
import { isActive, UploadManager, type AddEntry, type UploadView } from "./manager";
import { httpTransport, localUploadStorage } from "./transport";

const Ctx = createContext<UploadManager | null>(null);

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
  const touched = useRef(new Set<Id>());
  const flush = useRef<ReturnType<typeof setTimeout> | null>(null);
  const [manager] = useState(() => {
    // Refreshes the folders that changed, a few hundred milliseconds apart at most.
    const refresh = (parentId: Id) => {
      touched.current.add(parentId);
      if (flush.current) return;
      flush.current = setTimeout(() => {
        flush.current = null;
        const parents = [...touched.current];
        touched.current.clear();
        for (const p of parents) void qc.invalidateQueries({ queryKey: ["children", p] });
        for (const key of ["tree", "me", "recent", "search", "storage"]) void qc.invalidateQueries({ queryKey: [key] });
      }, 400);
    };
    return new UploadManager({
      transport: httpTransport,
      hasher: new WorkerHasher(),
      storage: localUploadStorage(userId),
      concurrency,
      dedupMinBytes,
      // Coalesce progress notifications to ~8 renders per second.
      schedule: (f) => setTimeout(f, 120),
      onCompleted: (_node, parentId) => refresh(parentId),
      // A folder upload adds folders above the files, also to the one on screen.
      onFolder: refresh,
    });
  });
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
