import { useInfiniteQuery } from "@tanstack/react-query";
import { Clock3, PanelRight, SearchX } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate, useSearchParams } from "react-router";
import { nodes } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { DriveNode, Id, LocatedNode, Page } from "@/api/types";
import { Button, EmptyState, IconButton, Notice } from "@/components/ui/controls";
import { Sheet } from "@/components/ui/overlays";
import { mediaKind } from "@/features/preview/media";
import { useMediaPreview } from "@/features/preview/useMediaPreview";
import { formatNumber } from "@/lib/format";
import { useIsMobile } from "@/lib/media";
import { prune } from "@/lib/selection";
import { downloadNodes } from "./actions";
import { useBrowserController } from "./controller";
import { DetailsBody, type DetailsTarget } from "./DetailsPanel";
import { ListSkeleton, NodeBrowser } from "./NodeBrowser";

function FlatList({
  title,
  queryKey,
  fetchPage,
  empty,
  enabled = true,
}: {
  title: ReactNode;
  queryKey: unknown[];
  fetchPage: (cursor: string | null, signal: AbortSignal) => Promise<Page<LocatedNode>>;
  empty: ReactNode;
  enabled?: boolean;
}) {
  const { t, i18n } = useTranslation();
  const navigate = useNavigate();
  const mobile = useIsMobile();
  const [details, setDetails] = useState(false);
  const query = useInfiniteQuery({
    queryKey,
    initialPageParam: null as string | null,
    queryFn: ({ pageParam, signal }) => fetchPage(pageParam, signal),
    getNextPageParam: (last) => last.next_cursor ?? undefined,
    enabled,
  });
  const items = useMemo(() => query.data?.pages.flatMap((p) => p.items) ?? [], [query.data]);
  const total = query.data?.pages[0]?.total ?? 0;

  const openLocation = useCallback(
    (n: LocatedNode) => navigate(n.parent_id && n.parent_id !== "0" ? `/files/${n.parent_id}` : "/files"),
    [navigate],
  );
  const followRef = useRef<(id: Id) => void>(() => undefined);
  const preview = useMediaPreview({
    items,
    hasMore: query.hasNextPage,
    loadMore: () => {
      if (!query.isFetchingNextPage) void query.fetchNextPage();
    },
    locationOf: (n: DriveNode) => (n as LocatedNode).parent_path || "/",
    onNavigate: (id) => followRef.current(id),
  });
  const openPreview = preview.open;
  const open = useCallback(
    (n: LocatedNode) => {
      if (n.kind === "dir") navigate(`/files/${n.id}`);
      else if (mediaKind(n)) openPreview(n);
      else downloadNodes([n]);
    },
    [navigate, openPreview],
  );
  const ctl = useBrowserController({
    folder: null,
    items,
    onOpen: open,
    onPreview: openPreview,
    onToggleDetails: () => setDetails((d) => !d),
  });
  const { selection, setSelection } = ctl;
  followRef.current = (id) =>
    setSelection((s) => (s.selected.size ? { selected: new Set([id]), anchor: id, focus: id } : s));
  useEffect(() => setSelection((s) => prune(s, new Set(items.map((n) => n.id)))), [items, setSelection]);

  const selected = items.filter((n) => selection.selected.has(n.id));
  const target: DetailsTarget = {
    node: selected.length === 1 ? selected[0]! : null,
    location: selected[0]?.parent_path ?? "/",
    selectionCount: selected.length,
    selectionBytes: selected.reduce((s, n) => s + (n.kind === "file" ? n.size : 0), 0),
  };

  let content: ReactNode;
  if (!enabled) content = empty;
  else if (query.isPending) content = <ListSkeleton />;
  else if (query.isError) {
    content = (
      <div className="p-4">
        <Notice tone="danger" action={<Button size="sm" onClick={() => void query.refetch()}>{t("common.retry")}</Button>}>
          {errorMessage(query.error, t)}
        </Notice>
      </div>
    );
  } else if (items.length === 0) content = empty;
  else {
    content = (
      <NodeBrowser
        items={items}
        view="list"
        selection={selection}
        onSelection={setSelection}
        onOpen={open}
        menuFor={(targets) => [
          { key: "location", label: t("actions.openLocation"), onSelect: () => openLocation(targets[0]!) },
          "separator",
          ...ctl.menuFor(targets),
        ]}
        showLocation
        onLocation={openLocation}
        hasMore={query.hasNextPage}
        loadMore={() => void query.fetchNextPage()}
        loadingMore={query.isFetchingNextPage}
        onShortcut={ctl.onShortcut}
        label={typeof title === "string" ? title : ""}
      />
    );
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex min-h-14 items-center gap-3 px-4 pt-2 pb-1 md:px-5">
        <h1 className="min-w-0 flex-1 truncate text-base font-semibold md:text-lg">{title}</h1>
        {enabled && query.data && (
          <span className="text-xs text-ink-2 tabular">
            {t("browser.itemsCount", { count: total, formatted: formatNumber(total, i18n.language) })}
          </span>
        )}
        <IconButton label={t("browser.toggleDetails")} active={details} onClick={() => setDetails((d) => !d)}>
          <PanelRight className="size-[18px]" />
        </IconButton>
      </div>
      <div className="flex min-h-0 flex-1">
        <section className="flex min-w-0 flex-1 flex-col">{content}</section>
        {details && !mobile && (
          <aside className="anim-panel w-[320px] shrink-0 border-l border-line bg-shelf">
            <DetailsBody target={target} onClose={() => setDetails(false)} />
          </aside>
        )}
      </div>
      {mobile && (
        <Sheet open={details} onOpenChange={setDetails} title={t("details.title")}>
          <DetailsBody target={target} />
        </Sheet>
      )}
      {ctl.dialogs}
      {preview.element}
    </div>
  );
}

export function SearchPage() {
  const { t } = useTranslation();
  const [params] = useSearchParams();
  const q = (params.get("q") ?? "").trim();
  useEffect(() => {
    document.title = `${q || t("search.label")} · TelegramDrive`;
  }, [q, t]);
  return (
    <FlatList
      key={q}
      title={q ? t("search.resultsFor", { q }) : t("search.label")}
      queryKey={["search", q]}
      fetchPage={(cursor, signal) => nodes.search(q, cursor, signal)}
      enabled={q.length > 0}
      empty={
        <EmptyState
          icon={<SearchX className="size-10" strokeWidth={1.4} />}
          title={q ? t("search.noneTitle") : t("search.promptTitle")}
          body={q ? t("search.noneBody") : t("search.promptBody")}
        />
      }
    />
  );
}

export function RecentPage() {
  const { t } = useTranslation();
  useEffect(() => {
    document.title = `${t("nav.recent")} · TelegramDrive`;
  }, [t]);
  return (
    <FlatList
      title={t("nav.recent")}
      queryKey={["recent"]}
      fetchPage={(cursor, signal) => nodes.recent(cursor, signal)}
      empty={<EmptyState icon={<Clock3 className="size-10" strokeWidth={1.4} />} title={t("recent.emptyTitle")} body={t("recent.emptyBody")} />}
    />
  );
}
