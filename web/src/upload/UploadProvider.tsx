import { useQueryClient } from "@tanstack/react-query";
import { createContext, useContext, useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from "react";
import type { Id } from "@/api/types";
import { WorkerHasher } from "@/hash/hasher";
import { isActive, UploadManager, type UploadView } from "./manager";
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
  const [manager] = useState(
    () =>
      new UploadManager({
        transport: httpTransport,
        hasher: new WorkerHasher(),
        storage: localUploadStorage(userId),
        concurrency,
        dedupMinBytes,
        // Coalesce progress notifications to ~8 renders per second.
        schedule: (f) => setTimeout(f, 120),
        onCompleted: (_node, parentId) => {
          touched.current.add(parentId);
          if (flush.current) return;
          flush.current = setTimeout(() => {
            flush.current = null;
            const parents = [...touched.current];
            touched.current.clear();
            for (const p of parents) void qc.invalidateQueries({ queryKey: ["children", p] });
            void qc.invalidateQueries({ queryKey: ["tree"] });
            void qc.invalidateQueries({ queryKey: ["me"] });
            void qc.invalidateQueries({ queryKey: ["recent"] });
            void qc.invalidateQueries({ queryKey: ["storage"] });
          }, 400);
        },
      }),
  );
  useEffect(() => manager.setConcurrency(concurrency), [manager, concurrency]);
  useEffect(() => manager.setDedupMinBytes(dedupMinBytes), [manager, dedupMinBytes]);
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

export function useUploads(): UploadView[] {
  const m = useUploadManager();
  return useSyncExternalStore(m.subscribe, m.getSnapshot);
}
