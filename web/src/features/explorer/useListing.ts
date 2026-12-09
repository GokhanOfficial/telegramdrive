import { useInfiniteQuery } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";
import { nodes } from "@/api/endpoints";
import type { DriveNode, Id, NodeKind, SortKey, SortOrder } from "@/api/types";
import { readPref, writePref } from "@/lib/storage";

type PageParam = { kind: NodeKind; cursor: string | null };

const PAGE = 500;

/**
 * Lists a folder with folders first: the dir listing is paged to its end,
 * then the file listing, each following the server's next_cursor. Rows load
 * on demand as the virtual list scrolls, so 20k+ entries stay cheap.
 */
export function useListing(folderId: Id, sort: SortKey, order: SortOrder) {
  const query = useInfiniteQuery({
    queryKey: ["children", folderId, sort, order],
    initialPageParam: { kind: "dir", cursor: null } as PageParam,
    queryFn: async ({ pageParam, signal }) => {
      const page = await nodes.children(
        folderId,
        { sort, order, kind: pageParam.kind, cursor: pageParam.cursor, limit: PAGE },
        signal,
      );
      return { ...page, kind: pageParam.kind };
    },
    getNextPageParam: (last): PageParam | undefined => {
      if (last.next_cursor) return { kind: last.kind, cursor: last.next_cursor };
      if (last.kind === "dir") return { kind: "file", cursor: null };
      return undefined;
    },
    // Caption sync after a rename or move is visible as "pending": poll until done.
    refetchInterval: (q) =>
      q.state.data?.pages.some((p) => p.items.some((n) => n.status === "caption_pending")) ? 4000 : false,
  });

  const { items, dirTotal, fileTotal } = useMemo(() => {
    const out: DriveNode[] = [];
    let dirTotal = 0;
    let fileTotal: number | null = null;
    for (const p of query.data?.pages ?? []) {
      out.push(...p.items);
      if (p.kind === "dir") dirTotal = p.total;
      else fileTotal = p.total;
    }
    return { items: out, dirTotal, fileTotal };
  }, [query.data]);

  // The first file page follows the last dir page immediately so an empty
  // folder (or one with only folders) is known to be complete.
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = query;
  const needFiles = fileTotal === null && hasNextPage && !isFetchingNextPage && !!query.data;
  useEffect(() => {
    if (needFiles) void fetchNextPage();
  }, [needFiles, fetchNextPage]);

  return {
    ...query,
    items,
    total: dirTotal + (fileTotal ?? 0),
    complete: fileTotal !== null && !hasNextPage,
  };
}

// ---- per-folder view preferences ----------------------------------------------------

export type ViewMode = "list" | "grid";
const VIEW_KEY = "tgd.view";
const isViewMap = (v: unknown): v is Record<string, ViewMode> => typeof v === "object" && v !== null;

/** List/grid choice remembered per folder (last choice is the default for new folders). */
export function useViewMode(folderId: Id): [ViewMode, (v: ViewMode) => void] {
  const [map, setMap] = useState(() => readPref<Record<string, ViewMode>>(VIEW_KEY, {}, isViewMap));
  const mode = map[folderId] ?? map["*"] ?? "list";
  const set = (v: ViewMode) => {
    setMap((prev) => {
      const next: Record<string, ViewMode> = { ...prev, [folderId]: v, "*": v };
      const keys = Object.keys(next);
      if (keys.length > 400) for (const k of keys.slice(0, keys.length - 400)) if (k !== "*") delete next[k];
      writePref(VIEW_KEY, next);
      return next;
    });
  };
  return [mode, set];
}

export interface SortPref {
  sort: SortKey;
  order: SortOrder;
}
const isSort = (v: unknown): v is SortPref =>
  typeof v === "object" &&
  v !== null &&
  ["name", "modified", "size"].includes((v as SortPref).sort) &&
  ["asc", "desc"].includes((v as SortPref).order);

export function useSortPref(): [SortPref, (s: SortPref) => void] {
  const [pref, setPref] = useState(() => readPref<SortPref>("tgd.sort", { sort: "name", order: "asc" }, isSort));
  return [
    pref,
    (s) => {
      writePref("tgd.sort", s);
      setPref(s);
    },
  ];
}
