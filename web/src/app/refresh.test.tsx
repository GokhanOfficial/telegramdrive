// @vitest-environment jsdom
// What a change on the server marks stale: a page opened again shortly after
// would otherwise show the cached answer.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, renderHook, waitFor } from "@testing-library/react";
import { useEffect, type ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "@/components/ui/controls";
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
});
