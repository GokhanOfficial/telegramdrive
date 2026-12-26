// @vitest-environment jsdom
// What a change on the server marks stale: a page opened again shortly after
// would otherwise show the cached answer.
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { cleanup, render, renderHook, waitFor } from "@testing-library/react";
import { useEffect, type ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "@/components/ui/controls";
import { subscribeTabSync } from "@/app/tabSync";
import { useInvalidateTree } from "@/features/explorer/actions";
import { ArchiveJobsDock } from "@/features/archive/ArchiveJobsDock";
import { useRefreshOnCompleted } from "@/features/imports/hooks";
import { UploadProvider, useUploadManager } from "@/upload/UploadProvider";

vi.mock("@/hash/hasher", () => ({ WorkerHasher: class {} }));
vi.mock("@/upload/transport", () => ({
  localUploadStorage: () => ({ load: () => [], save: () => undefined }),
  httpTransport: {
    ensureDir: async (parent: string, name: string) => `${parent}/${name}`,
    create: async () => ({ status: "completed", node: { id: "99" } }),
  },
}));

const client = () => new QueryClient({ defaultOptions: { queries: { retry: false } } });
const wrapper =
  (qc: QueryClient) =>
  ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={qc}>
      <MemoryRouter>{children}</MemoryRouter>
    </QueryClientProvider>
  );
const seed = (qc: QueryClient, keys: unknown[][]) => keys.forEach((k) => qc.setQueryData(k, {}));
const stale = (qc: QueryClient, key: unknown[]) => qc.getQueryState(key)?.isInvalidated;

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("cache refresh", () => {
  it("after a folder upload, covers the folder it was started in and searches", async () => {
    const qc = client();
    seed(qc, [["children", "0"], ["search", "x"]]);
    function Start() {
      const manager = useUploadManager();
      useEffect(() => {
        manager.add([{ file: new File(["x"], "a.txt"), parentId: "0", dirs: ["New"] }]);
      }, [manager]);
      return null;
    }
    render(
      <UploadProvider userId="1" concurrency={1} dedupMinBytes={1e9}>
        <Start />
      </UploadProvider>,
      { wrapper: wrapper(qc) },
    );
    await waitFor(() => expect(stale(qc, ["children", "0"])).toBe(true));
    await waitFor(() => expect(stale(qc, ["search", "x"])).toBe(true));
  });

  it("refreshes only affected tree parents and coalesces large multi-batch uploads", async () => {
    const qc = client();
    const refetches = new Map<string, number>();
    const ids = Array.from({ length: 20 }, (_, i) => String(i));
    function ActiveTrees() {
      for (const id of ids) {
        // eslint-disable-next-line react-hooks/rules-of-hooks
        useQuery({
          queryKey: ["tree", id],
          queryFn: async () => {
            refetches.set(id, (refetches.get(id) ?? 0) + 1);
            return [];
          },
          staleTime: 60_000,
        });
      }
      const manager = useUploadManager();
      useEffect(() => {
        const batch = (n: number, dirs?: string[]) =>
          Array.from({ length: n }, (_, i) => ({ file: new File(["x"], `f${i}.txt`), parentId: "0", dirs }));
        // Three batches totaling 1,050 files targeting only root "0".
        manager.add(batch(350, ["Photos"]));
        manager.add(batch(350));
        manager.add(batch(350));
      }, [manager]);
      return null;
    }
    render(
      <UploadProvider userId="1" concurrency={8} dedupMinBytes={1e9}>
        <ActiveTrees />
      </UploadProvider>,
      { wrapper: wrapper(qc) },
    );
    // Wait for initial tree fetches plus upload flush.
    await waitFor(() => expect(refetches.get("0")).toBeGreaterThanOrEqual(2), { timeout: 5000 });
    // Unrelated tree parents (1..19) must not be refetched after initial mount.
    const extraTreeRefetches = ids.slice(1).reduce((sum, id) => sum + ((refetches.get(id) ?? 0) - 1), 0);
    expect(extraTreeRefetches).toBe(0);
    // Affected parent "0" should coalesce cleanly (at most 3 total fetches including initial).
    expect(refetches.get("0")!).toBeLessThanOrEqual(3);
  });

  it("covers searches as imports complete", () => {
    const qc = client();
    seed(qc, [["search", "x"]]);
    const { rerender } = renderHook(({ done }) => useRefreshOnCompleted(done), {
      wrapper: wrapper(qc),
      initialProps: { done: 0 },
    });
    rerender({ done: 1 });
    expect(stale(qc, ["search", "x"])).toBe(true);
  });

  it("covers searches when an archive job finishes", async () => {
    let state = "running";
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ jobs: [{ id: "1", state }] }), { status: 200 })),
    );
    const qc = client();
    seed(qc, [["search", "x"]]);
    render(
      <TooltipProvider>
        <ArchiveJobsDock />
      </TooltipProvider>,
      { wrapper: wrapper(qc) },
    );
    await waitFor(() => expect(qc.getQueryCache().getAll().some((q) => q.state.data && q.queryKey[0] !== "search")).toBe(true));
    state = "done";
    await qc.refetchQueries({ predicate: (q) => q.queryKey[0] !== "search" });
    await waitFor(() => expect(stale(qc, ["search", "x"])).toBe(true));
  });

  it("broadcasts invalidations across open tabs via BroadcastChannel without echoing back", async () => {
    const tab1 = client();
    const tab2 = client();
    seed(tab1, [["children", "0"], ["search", "x"]]);
    seed(tab2, [["children", "0"], ["search", "x"]]);
    const stop1 = subscribeTabSync(tab1);
    const stop2 = subscribeTabSync(tab2);
    const tab1Invalidate = vi.spyOn(tab1, "invalidateQueries");
    try {
      const { result } = renderHook(() => useInvalidateTree(), { wrapper: wrapper(tab1) });
      result.current();
      const countAfterLocal = tab1Invalidate.mock.calls.length;

      await waitFor(() => expect(stale(tab2, ["children", "0"])).toBe(true));
      await waitFor(() => expect(stale(tab2, ["search", "x"])).toBe(true));
      // Tab 1 must not re-invalidate itself from its own broadcast or Tab 2's reaction.
      expect(tab1Invalidate).toHaveBeenCalledTimes(countAfterLocal);
    } finally {
      stop1();
      stop2();
    }
  });

  it("falls back to storage events when BroadcastChannel is unavailable", async () => {
    vi.stubGlobal("BroadcastChannel", undefined);
    const tab1 = client();
    const tab2 = client();
    seed(tab2, [["children", "0"], ["search", "x"]]);
    const stop2 = subscribeTabSync(tab2);
    try {
      function Start() {
        const manager = useUploadManager();
        useEffect(() => {
          manager.add([{ file: new File(["x"], "a.txt"), parentId: "0" }]);
        }, [manager]);
        return null;
      }
      render(
        <UploadProvider userId="1" concurrency={1} dedupMinBytes={1e9}>
          <Start />
        </UploadProvider>,
        { wrapper: wrapper(tab1) },
      );
      await waitFor(() => expect(localStorage.getItem("tgd.cache.sync")).toBeTruthy());
      // Simulate the browser delivering the storage event to the other tab.
      window.dispatchEvent(
        new StorageEvent("storage", {
          key: "tgd.cache.sync",
          newValue: localStorage.getItem("tgd.cache.sync"),
        }),
      );
      expect(stale(tab2, ["children", "0"])).toBe(true);
      expect(stale(tab2, ["search", "x"])).toBe(true);
    } finally {
      stop2();
      localStorage.removeItem("tgd.cache.sync");
    }
  });
});
