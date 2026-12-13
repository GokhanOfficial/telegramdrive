import { useQuery } from "@tanstack/react-query";
import {
  ChevronRight,
  Copy,
  Download,
  Eye,
  FolderInput,
  FilePlus,
  FolderPlus,
  FolderX,
  HardDriveUpload,
  LayoutGrid,
  List,
  MoreHorizontal,
  PanelRight,
  Send,
  Trash2,
  Upload,
  UploadCloud,
  X,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate, useParams } from "react-router";
import { isApiError } from "@/api/client";
import { nodes } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { DriveNode, Id, PathEntry } from "@/api/types";
import { commands, currentFolder } from "@/app/commands";
import { useMe } from "@/app/session";
import { Button, EmptyState, IconButton, Notice } from "@/components/ui/controls";
import { DropdownMenu, Sheet } from "@/components/ui/overlays";
import { mediaKind } from "@/features/preview/media";
import { useMediaPreview } from "@/features/preview/useMediaPreview";
import { cn } from "@/lib/cn";
import { formatNumber } from "@/lib/format";
import { useIsMobile } from "@/lib/media";
import { prune } from "@/lib/selection";
import { readPref, writePref } from "@/lib/storage";
import { downloadNodes } from "./actions";
import { useBrowserController } from "./controller";
import { DetailsBody, type DetailsTarget } from "./DetailsPanel";
import { useFolderDrop } from "./dnd";
import { ListSkeleton, NodeBrowser } from "./NodeBrowser";
import { useListing, useSortPref, useViewMode } from "./useListing";

function Crumb({ entry, current, label }: { entry: PathEntry; current: boolean; label: string }) {
  const navigate = useNavigate();
  const drop = useFolderDrop(current ? null : { id: entry.id, name: label });
  return (
    <button
      type="button"
      {...drop.props}
      onClick={() => navigate(entry.id === "0" ? "/files" : `/files/${entry.id}`)}
      aria-current={current ? "page" : undefined}
      className={cn(
        "inline-flex max-w-56 min-w-0 items-center gap-2 rounded-lg px-2 py-1 transition-colors",
        current ? "font-semibold text-ink" : "text-ink-2 hover:bg-hover hover:text-ink",
        drop.over && "bg-accent-soft ring-1 ring-accent",
      )}
    >
      <span className="truncate">{label}</span>
    </button>
  );
}

function Breadcrumbs({ path, mobile }: { path: PathEntry[]; mobile: boolean }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const label = (e: PathEntry) => (e.id === "0" ? t("nav.myFiles") : e.name);
  const max = mobile ? 2 : 4;
  const hidden = path.length > max ? path.slice(1, path.length - (max - 1)) : [];
  const shown = path.length > max ? [path[0]!, ...path.slice(path.length - (max - 1))] : path;
  return (
    <nav aria-label={t("browser.breadcrumb")} className="flex min-w-0 items-center text-base md:text-lg">
      {shown.map((e, i) => (
        <span key={e.id} className="flex min-w-0 items-center">
          {i > 0 && <ChevronRight className="size-4 shrink-0 text-ink-3" />}
          {i === 1 && hidden.length > 0 && (
            <>
              <DropdownMenu
                trigger={
                  <button type="button" className="rounded-lg px-2 py-1 text-ink-2 hover:bg-hover" aria-label={t("browser.morePath")}>
                    …
                  </button>
                }
                entries={hidden.map((h) => ({ key: h.id, label: label(h), onSelect: () => navigate(`/files/${h.id}`) }))}
              />
              <ChevronRight className="size-4 shrink-0 text-ink-3" />
            </>
          )}
          <Crumb entry={e} current={i === shown.length - 1} label={label(e)} />
        </span>
      ))}
    </nav>
  );
}

const DETAILS_KEY = "tgd.details";

export function ExplorerPage() {
  const { t, i18n } = useTranslation();
  const navigate = useNavigate();
  const params = useParams();
  const folderId: Id = params.id && /^\d+$/.test(params.id) ? params.id : "0";
  const mobile = useIsMobile();
  const needsStorage = useMe().data?.storage_ready === false;
  const [sort, setSort] = useSortPref();
  const [view, setView] = useViewMode(folderId);
  const [details, setDetailsState] = useState(() => readPref<boolean>(DETAILS_KEY, false));
  const setDetails = useCallback((v: boolean | ((p: boolean) => boolean)) => {
    setDetailsState((prev) => {
      const next = typeof v === "function" ? v(prev) : v;
      if (!mobile) writePref(DETAILS_KEY, next);
      return next;
    });
  }, [mobile]);

  const nodeQuery = useQuery({ queryKey: ["node", folderId], queryFn: ({ signal }) => nodes.get(folderId, signal) });
  const listing = useListing(folderId, sort.sort, sort.order);
  const folderName = folderId === "0" ? t("nav.myFiles") : (nodeQuery.data?.name ?? "");
  const folder = useMemo(() => ({ id: folderId, name: folderName }), [folderId, folderName]);

  const parents = nodeQuery.data && folderId !== "0" ? [...nodeQuery.data.path.slice(1), nodeQuery.data] : [];
  const locationText = "/" + parents.map((p) => p.name).join("/");
  // Following along in the list only matters when something is selected; on
  // touch screens selecting would switch the list into selection mode.
  const followRef = useRef<(id: Id) => void>(() => undefined);
  const preview = useMediaPreview({
    items: listing.items,
    hasMore: listing.hasNextPage,
    loadMore: () => {
      if (!listing.isFetchingNextPage) void listing.fetchNextPage();
    },
    locationOf: () => locationText,
    onNavigate: (id) => followRef.current(id),
  });
  const openPreview = preview.open;

  const open = useCallback(
    (n: DriveNode) => {
      if (n.kind === "dir") navigate(`/files/${n.id}`);
      else if (mediaKind(n)) openPreview(n);
      else downloadNodes([n]);
    },
    [navigate, openPreview],
  );
  const ctl = useBrowserController({
    folder,
    items: listing.items,
    onOpen: open,
    onPreview: openPreview,
    onToggleDetails: () => setDetails((d) => !d),
  });
  const { selection, setSelection } = ctl;
  followRef.current = (id) =>
    setSelection((s) => (s.selected.size ? { selected: new Set([id]), anchor: id, focus: id } : s));

  useEffect(() => {
    currentFolder.set(folderId);
    setSelection({ selected: new Set(), anchor: null, focus: null });
  }, [folderId, setSelection]);
  useEffect(
    () =>
      commands.on((c) => {
        if (c === "new-folder") ctl.openNewFolder();
        else if (c === "new-note") ctl.openNewNote();
      }),
    [ctl],
  );
  useEffect(() => {
    setSelection((s) => prune(s, new Set(listing.items.map((n) => n.id))));
  }, [listing.items, setSelection]);
  useEffect(() => {
    document.title = `${folderName || t("nav.myFiles")} · TelegramDrive`;
  }, [folderName, t]);

  const drop = useFolderDrop(folderName ? folder : null, { files: true });
  const selectedItems = listing.items.filter((n) => selection.selected.has(n.id));

  const path: PathEntry[] = nodeQuery.data
    ? folderId === "0"
      ? [{ id: "0", name: "" }]
      : [...nodeQuery.data.path, { id: folderId, name: nodeQuery.data.name }]
    : [{ id: "0", name: "" }];

  const detailsTarget: DetailsTarget = {
    node: selectedItems.length === 1 ? selectedItems[0]! : selectedItems.length === 0 ? (nodeQuery.data ?? null) : null,
    location: selectedItems.length === 1 ? locationText : path.length > 1 ? "/" + path.slice(1, -1).map((p) => p.name).join("/") : "/",
    childCount: selectedItems.length === 0 ? listing.total : undefined,
    selectionCount: selectedItems.length,
    selectionBytes: selectedItems.reduce((s, n) => s + (n.kind === "file" ? n.size : 0), 0),
  };
  if (selectedItems.length === 0 && folderId === "0" && nodeQuery.data) {
    detailsTarget.node = { ...nodeQuery.data, name: t("nav.myFiles") };
    detailsTarget.location = "/";
  }

  const notFound = isApiError(nodeQuery.error) && nodeQuery.error.status === 404;

  let content: ReactNode;
  if (notFound) {
    content = (
      <EmptyState
        icon={<FolderX className="size-10" strokeWidth={1.4} />}
        title={t("explorer.notFound")}
        body={t("explorer.notFoundBody")}
        action={<Button onClick={() => navigate("/files")}>{t("explorer.backToRoot")}</Button>}
      />
    );
  } else if (listing.isError) {
    content = (
      <div className="p-4">
        <Notice tone="danger" action={<Button size="sm" onClick={() => void listing.refetch()}>{t("common.retry")}</Button>}>
          {errorMessage(listing.error, t)}
        </Notice>
      </div>
    );
  } else if (listing.isPending || (!listing.complete && listing.items.length === 0)) {
    content = <ListSkeleton />;
  } else if (listing.items.length === 0) {
    content = (
      <EmptyState
        icon={<UploadCloud className="size-11" strokeWidth={1.3} />}
        title={folderId === "0" ? t("explorer.emptyRootTitle") : t("explorer.emptyTitle")}
        body={needsStorage ? t("explorer.emptyNeedsStorage") : t("explorer.emptyBody")}
        action={
          <>
            {needsStorage ? (
              <Button variant="primary" icon={<HardDriveUpload className="size-4" />} onClick={() => navigate("/settings/telegram")}>
                {t("storage.action")}
              </Button>
            ) : (
              <Button variant="primary" icon={<Upload className="size-4" />} onClick={() => commands.emit("upload-files")}>
                {t("nav.uploadFiles")}
              </Button>
            )}
            <Button icon={<FolderPlus className="size-4" />} onClick={ctl.openNewFolder}>
              {t("nav.newFolder")}
            </Button>
            {!needsStorage && (
              <Button icon={<FilePlus className="size-4" />} onClick={ctl.openNewNote}>
                {t("nav.newNote")}
              </Button>
            )}
            {!needsStorage && (
              <Button icon={<Send className="size-4" />} onClick={() => commands.emit("telegram-import")}>
                {t("nav.telegramImport")}
              </Button>
            )}
          </>
        }
      />
    );
  } else {
    content = (
      <NodeBrowser
        items={listing.items}
        view={view}
        selection={selection}
        onSelection={setSelection}
        onOpen={open}
        menuFor={ctl.menuFor}
        backgroundMenu={ctl.backgroundMenu}
        sort={sort}
        onSort={setSort}
        hasMore={listing.hasNextPage}
        loadMore={() => void listing.fetchNextPage()}
        loadingMore={listing.isFetchingNextPage}
        onShortcut={(e, sel) => {
          if (e.key === "Backspace" && !e.metaKey && !e.ctrlKey && path.length > 1) {
            const parent = path[path.length - 2]!;
            navigate(parent.id === "0" ? "/files" : `/files/${parent.id}`);
            return true;
          }
          return ctl.onShortcut(e, sel);
        }}
        dnd
        label={folderName}
      />
    );
  }

  const count = selection.selected.size;

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex min-h-14 items-center gap-2 px-3 pt-2 pb-1 md:px-5">
        {count > 0 ? (
          <div className="anim-fade flex h-10 min-w-0 flex-1 items-center gap-1 rounded-full bg-accent-soft pr-2 pl-1">
            <IconButton label={t("browser.clearSelection")} size="sm" onClick={() => setSelection({ selected: new Set(), anchor: null, focus: null })}>
              <X className="size-4" />
            </IconButton>
            <span className="mr-2 text-sm font-medium whitespace-nowrap tabular">
              {t("browser.selectedCount", { count, formatted: formatNumber(count, i18n.language) })}
            </span>
            <div className="ml-auto flex items-center gap-0.5 md:ml-2">
              {selectedItems.length === 1 && mediaKind(selectedItems[0]!) && (
                <IconButton label={t("actions.preview")} size="sm" onClick={() => openPreview(selectedItems[0]!)}>
                  <Eye className="size-4" />
                </IconButton>
              )}
              <IconButton label={t("actions.download")} size="sm" onClick={() => downloadNodes(selectedItems)}>
                <Download className="size-4" />
              </IconButton>
              <IconButton label={t("actions.moveTo")} size="sm" onClick={() => ctl.openTransfer("move", selectedItems)}>
                <FolderInput className="size-4" />
              </IconButton>
              <IconButton label={t("actions.copyTo")} size="sm" onClick={() => ctl.openTransfer("copy", selectedItems)}>
                <Copy className="size-4" />
              </IconButton>
              <IconButton label={t("actions.trash")} size="sm" onClick={() => void ctl.actions.moveToTrash(selectedItems)}>
                <Trash2 className="size-4" />
              </IconButton>
              <DropdownMenu
                align="end"
                entries={ctl.menuFor(selectedItems)}
                trigger={
                  <button type="button" aria-label={t("browser.moreActions")} className="inline-flex size-7 items-center justify-center rounded-md text-ink-2 hover:bg-hover hover:text-ink">
                    <MoreHorizontal className="size-4" />
                  </button>
                }
              />
            </div>
          </div>
        ) : (
          <>
            <div className="min-w-0 flex-1">
              <Breadcrumbs path={path} mobile={mobile} />
            </div>
          </>
        )}
        <div className="flex shrink-0 items-center gap-1">
          <div className="flex rounded-full border border-line p-0.5" role="group" aria-label={t("browser.view")}>
            <IconButton label={t("browser.listView")} size="sm" active={view === "list"} onClick={() => setView("list")} className="rounded-full">
              <List className="size-4" />
            </IconButton>
            <IconButton label={t("browser.gridView")} size="sm" active={view === "grid"} onClick={() => setView("grid")} className="rounded-full">
              <LayoutGrid className="size-4" />
            </IconButton>
          </div>
          <IconButton label={t("browser.toggleDetails")} active={details} onClick={() => setDetails((d) => !d)}>
            <PanelRight className="size-[18px]" />
          </IconButton>
        </div>
      </div>
      {listing.complete && listing.total > 0 && (
        <p className="sr-only" aria-live="polite">
          {t("browser.itemsCount", { count: listing.total, formatted: formatNumber(listing.total, i18n.language) })}
        </p>
      )}
      <div className="flex min-h-0 flex-1">
        <section {...drop.props} className="relative flex min-w-0 flex-1 flex-col" aria-label={folderName}>
          {content}
          {drop.over && (
            <div className="anim-fade pointer-events-none absolute inset-2 z-20 flex items-end justify-center rounded-2xl border-2 border-dashed border-accent bg-[color-mix(in_srgb,var(--accent)_6%,transparent)] pb-10">
              <div className="flex items-center gap-2 rounded-full bg-accent px-4 py-2 text-sm font-medium text-accent-ink shadow-pop">
                <UploadCloud className="size-4" />
                {t("explorer.dropHere", { name: folderName })}
              </div>
            </div>
          )}
        </section>
        {details && !mobile && (
          <aside className="anim-panel hidden w-[320px] shrink-0 border-l border-line bg-shelf md:block" aria-label={t("details.title")}>
            <DetailsBody target={detailsTarget} onClose={() => setDetails(false)} />
          </aside>
        )}
      </div>
      {mobile && (
        <Sheet open={details} onOpenChange={setDetails} title={t("details.title")}>
          <DetailsBody target={detailsTarget} />
        </Sheet>
      )}
      {ctl.dialogs}
      {preview.element}
    </div>
  );
}
