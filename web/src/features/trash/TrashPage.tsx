import { useInfiniteQuery, useQueryClient } from "@tanstack/react-query";
import { useVirtualizer } from "@tanstack/react-virtual";
import { RotateCcw, Trash2, X } from "lucide-react";
import { useEffect, useMemo, useRef, useState, type MouseEvent } from "react";
import { useTranslation } from "react-i18next";
import { trash } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { TrashedNode } from "@/api/types";
import { useClientConfig } from "@/app/session";
import { invalidateAndBroadcast } from "@/app/tabSync";
import { FileIcon } from "@/components/FileIcon";
import { Button, Checkbox, EmptyState, IconButton, Notice, Spinner } from "@/components/ui/controls";
import { ConfirmDialog, ContextMenu, type MenuEntry } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { useNodeActions } from "@/features/explorer/actions";
import { ListSkeleton } from "@/features/explorer/NodeBrowser";
import { cn } from "@/lib/cn";
import { formatNumber, formatRelative } from "@/lib/format";
import { useIsMobile } from "@/lib/media";
import { folderSizeNote, formatNodeSize } from "@/lib/nodeSize";
import { emptySelection, prune, select, selectAll, toggle, type Selection } from "@/lib/selection";

export function TrashPage() {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const config = useClientConfig();
  const qc = useQueryClient();
  const mobile = useIsMobile();
  const actions = useNodeActions();
  const [selection, setSelection] = useState<Selection>(emptySelection);
  const [confirm, setConfirm] = useState<"delete" | "empty" | null>(null);
  const scrollRef = useRef<HTMLDivElement>(null);

  const query = useInfiniteQuery({
    queryKey: ["trash"],
    initialPageParam: null as string | null,
    queryFn: ({ pageParam, signal }) => trash.list(pageParam, signal),
    getNextPageParam: (last) => last.next_cursor ?? undefined,
  });
  const items = useMemo(() => query.data?.pages.flatMap((p) => p.items) ?? [], [query.data]);
  const order = useMemo(() => items.map((n) => n.id), [items]);
  const total = query.data?.pages[0]?.total ?? 0;
  useEffect(() => setSelection((s) => prune(s, new Set(order))), [order]);
  useEffect(() => {
    document.title = `${t("nav.trash")} · TelegramDrive`;
  }, [t]);

  const selected = items.filter((n) => selection.selected.has(n.id));
  const virtualizer = useVirtualizer({
    count: items.length,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => (mobile ? 60 : 48),
    overscan: 10,
  });
  const virtualItems = virtualizer.getVirtualItems();
  const last = virtualItems[virtualItems.length - 1]?.index ?? 0;
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = query;
  useEffect(() => {
    if (hasNextPage && !isFetchingNextPage && last >= items.length - 15) void fetchNextPage();
  }, [hasNextPage, isFetchingNextPage, last, items.length, fetchNextPage]);

  const refresh = () => {
    invalidateAndBroadcast(qc, [["trash"], ["me"], ["storage"]]);
  };

  const deleteForever = async (targets: TrashedNode[]) => {
    try {
      await trash.deleteForever(targets.map((n) => n.id));
      toast.success(t("trash.deleted", { count: targets.length }));
      setSelection(emptySelection);
    } catch (e) {
      toast.error(errorMessage(e, t));
    } finally {
      refresh();
    }
  };
  const [pendingDelete, setPendingDelete] = useState<TrashedNode[]>([]);

  const menuFor = (n: TrashedNode): MenuEntry[] => {
    const targets = selection.selected.has(n.id) ? selected : [n];
    return [
      { key: "restore", label: t("trash.restore"), icon: <RotateCcw className="size-4" />, onSelect: () => void actions.restore(targets.map((x) => x.id)) },
      "separator",
      {
        key: "delete",
        label: t("trash.deleteForever"),
        icon: <Trash2 className="size-4" />,
        danger: true,
        onSelect: () => {
          setPendingDelete(targets);
          setConfirm("delete");
        },
      },
    ];
  };

  const onRowClick = (e: MouseEvent, n: TrashedNode) => {
    setSelection(select(selection, order, n.id, { shift: e.shiftKey, toggle: e.ctrlKey || e.metaKey || mobile }));
  };

  const count = selection.selected.size;
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex min-h-14 flex-wrap items-center gap-2 px-4 pt-2 pb-1 md:px-5">
        {count > 0 ? (
          <div className="anim-fade flex h-10 min-w-0 flex-1 items-center gap-1 rounded-full bg-accent-soft pr-2 pl-1">
            <IconButton label={t("browser.clearSelection")} size="sm" onClick={() => setSelection(emptySelection)}>
              <X className="size-4" />
            </IconButton>
            <span className="mr-auto text-sm font-medium tabular">
              {t("browser.selectedCount", { count, formatted: formatNumber(count, lang) })}
            </span>
            <Button size="sm" variant="ghost" icon={<RotateCcw className="size-4" />} onClick={() => void actions.restore(selected.map((n) => n.id))}>
              {t("trash.restore")}
            </Button>
            <Button
              size="sm"
              variant="ghost"
              className="text-danger"
              icon={<Trash2 className="size-4" />}
              onClick={() => {
                setPendingDelete(selected);
                setConfirm("delete");
              }}
            >
              {t("trash.deleteForever")}
            </Button>
          </div>
        ) : (
          <>
            <h1 className="min-w-0 flex-1 text-base font-semibold md:text-lg">{t("nav.trash")}</h1>
            {items.length > 0 && (
              <Button variant="secondary" size="sm" onClick={() => setConfirm("empty")} icon={<Trash2 className="size-4" />}>
                {t("trash.empty")}
              </Button>
            )}
          </>
        )}
      </div>
      <p className="px-4 pb-2 text-xs text-ink-2 md:px-5">{t("trash.retention", { count: config.trash_retention_days })}</p>

      {query.isPending ? (
        <ListSkeleton />
      ) : query.isError ? (
        <div className="p-4">
          <Notice tone="danger">{errorMessage(query.error, t)}</Notice>
        </div>
      ) : items.length === 0 ? (
        <EmptyState icon={<Trash2 className="size-10" strokeWidth={1.4} />} title={t("trash.emptyTitle")} body={t("trash.emptyBody")} />
      ) : (
        <div
          ref={scrollRef}
          role="listbox"
          aria-multiselectable
          aria-label={t("nav.trash")}
          tabIndex={0}
          onKeyDown={(e) => {
            if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "a") {
              e.preventDefault();
              setSelection(selectAll(order));
            }
            if (e.key === "Escape") setSelection(emptySelection);
            if (e.key === "Delete" && selected.length) {
              setPendingDelete(selected);
              setConfirm("delete");
            }
          }}
          className="scroll-thin min-h-0 flex-1 overflow-y-auto px-2 pb-6 outline-none md:px-3"
        >
          {!mobile && (
            <div className="sticky top-0 z-10 grid h-9 grid-cols-[20px_minmax(0,1fr)_minmax(0,0.8fr)_120px_120px_88px] items-center gap-3 border-b border-line bg-paper px-2 text-xs text-ink-2">
              <Checkbox
                checked={count > 0 && count === items.length ? true : count > 0 ? "indeterminate" : false}
                onCheckedChange={(v) => setSelection(v ? selectAll(order) : emptySelection)}
                label={t("browser.selectAll")}
                tabIndex={-1}
              />
              <span>{t("browser.name")}</span>
              <span>{t("trash.originalLocation")}</span>
              <span>{t("trash.deletedAt")}</span>
              <span>{t("trash.purgeAt")}</span>
              <span className="text-right">{t("browser.size")}</span>
            </div>
          )}
          <div style={{ height: virtualizer.getTotalSize(), position: "relative" }}>
            {virtualItems.map((v) => {
              const n = items[v.index]!;
              const isSel = selection.selected.has(n.id);
              const folderPath = n.original_path.slice(0, Math.max(1, n.original_path.lastIndexOf("/"))) || "/";
              return (
                <div key={n.id} className="absolute inset-x-0 py-px" style={{ height: v.size, transform: `translateY(${v.start}px)` }}>
                  <ContextMenu entries={menuFor(n)}>
                    <div
                      role="option"
                      aria-selected={isSel}
                      onClick={(e) => onRowClick(e, n)}
                      onContextMenu={() => !isSel && setSelection(select(selection, order, n.id, { shift: false, toggle: false }))}
                      className={cn(
                        "group grid h-full items-center gap-3 rounded-lg px-2 text-sm select-none",
                        mobile ? "grid-cols-[minmax(0,1fr)]" : "grid-cols-[20px_minmax(0,1fr)_minmax(0,0.8fr)_120px_120px_88px]",
                        isSel ? "bg-accent-soft" : "hover:bg-hover",
                      )}
                    >
                      {!mobile && (
                        <Checkbox checked={isSel} onCheckedChange={() => setSelection(toggle(selection, n.id))} label={t("browser.select", { name: n.name })} tabIndex={-1} />
                      )}
                      <div className="flex min-w-0 items-center gap-3">
                        <FileIcon node={n} size={mobile ? "lg" : "md"} />
                        <div className="min-w-0">
                          <div className="truncate">{n.name}</div>
                          {mobile && (
                            <div className="truncate text-xs text-ink-2">
                              {t("trash.purgeIn", { when: formatRelative(n.purge_at, lang) })} · {folderPath}
                            </div>
                          )}
                        </div>
                      </div>
                      {!mobile && (
                        <>
                          <span className="truncate text-xs text-ink-2" title={n.original_path}>
                            {folderPath}
                          </span>
                          <span className="text-xs text-ink-2 tabular">{formatRelative(n.trashed_at, lang)}</span>
                          <span className="text-xs text-ink-2 tabular">{formatRelative(n.purge_at, lang)}</span>
                          <span className="text-right text-xs text-ink-2 tabular" title={folderSizeNote(n, t, lang)}>{formatNodeSize(n, lang)}</span>
                        </>
                      )}
                    </div>
                  </ContextMenu>
                </div>
              );
            })}
          </div>
          {query.isFetchingNextPage && (
            <div className="flex justify-center py-3">
              <Spinner />
            </div>
          )}
          <p className="pt-3 text-center text-xs text-ink-3 tabular">
            {t("browser.itemsCount", { count: total, formatted: formatNumber(total, lang) })}
          </p>
        </div>
      )}

      <ConfirmDialog
        open={confirm === "delete"}
        onOpenChange={(o) => !o && setConfirm(null)}
        title={t("trash.confirmDeleteTitle", { count: pendingDelete.length })}
        body={t("trash.confirmDeleteBody")}
        confirmLabel={t("trash.deleteForever")}
        danger
        onConfirm={() => deleteForever(pendingDelete)}
      />
      <ConfirmDialog
        open={confirm === "empty"}
        onOpenChange={(o) => !o && setConfirm(null)}
        title={t("trash.confirmEmptyTitle")}
        body={t("trash.confirmEmptyBody", { count: total })}
        confirmLabel={t("trash.empty")}
        danger
        onConfirm={async () => {
          try {
            await trash.empty();
            toast.success(t("trash.emptied"));
          } catch (e) {
            toast.error(errorMessage(e, t));
          } finally {
            refresh();
          }
        }}
      />
    </div>
  );
}
