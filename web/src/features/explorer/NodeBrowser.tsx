import { useVirtualizer } from "@tanstack/react-virtual";
import { Archive, ArrowDown, ArrowUp, CloudCheck, CloudCog, EyeOff, Lock, MoreVertical, Star } from "lucide-react";
import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type DragEvent,
  type MouseEvent,
} from "react";
import { useTranslation } from "react-i18next";
import type { DriveNode, SortKey } from "@/api/types";
import { FileIcon } from "@/components/FileIcon";
import { Checkbox, Spinner, Tooltip } from "@/components/ui/controls";
import { ContextMenu, DropdownMenu, type MenuEntry } from "@/components/ui/overlays";
import { cn } from "@/lib/cn";
import { formatBytes, formatDate, formatNumber } from "@/lib/format";
import { useMediaQuery } from "@/lib/media";
import { folderSizeNote, formatNodeSize, nodeSize } from "@/lib/nodeSize";
import { moveFocus, select, selectAll, toggle, type Selection } from "@/lib/selection";
import { endNodeDrag, startNodeDrag, useFolderDrop } from "./dnd";
import type { SortPref, ViewMode } from "./useListing";

export type BrowserNode = DriveNode & { parent_path?: string };

export interface NodeBrowserProps<T extends BrowserNode> {
  items: T[];
  view: ViewMode;
  selection: Selection;
  onSelection: (s: Selection) => void;
  onOpen: (n: T) => void;
  menuFor: (targets: T[]) => MenuEntry[];
  backgroundMenu?: MenuEntry[];
  sort?: SortPref;
  onSort?: (s: SortPref) => void;
  showLocation?: boolean;
  onLocation?: (n: T) => void;
  hasMore?: boolean;
  loadMore?: () => void;
  loadingMore?: boolean;
  /** Enables dragging rows and dropping onto folder rows (explorer only). */
  dnd?: boolean;
  /** Page-level shortcuts (F2, Del, Ctrl+C...). Return true when handled. */
  onShortcut?: (e: KeyboardEvent, selected: T[]) => boolean;
  label: string;
}

const LIST_ROW = 40;
const LIST_ROW_MOBILE = 56;
const CHIP_ROW = 56;
const CARD_ROW = 188;
const SECTION_ROW = 36;

function StatusIcon({ node }: { node: DriveNode }) {
  const { t } = useTranslation();
  // Folders keep an empty cell so the grid columns stay aligned.
  if (node.kind === "dir") return <span aria-hidden />;
  if (node.status === "caption_pending") {
    return (
      <Tooltip label={t("status.captionPending")}>
        <span className="inline-flex text-warn" aria-label={t("status.captionPending")}>
          <CloudCog className="anim-pulse size-4" />
        </span>
      </Tooltip>
    );
  }
  return (
    <Tooltip label={t("status.stored")}>
      <span className="inline-flex text-ok" aria-label={t("status.stored")}>
        <CloudCheck className="size-4" />
      </span>
    </Tooltip>
  );
}

function SortHeader({
  label,
  k,
  sort,
  onSort,
  className,
}: {
  label: string;
  k: SortKey;
  sort?: SortPref;
  onSort?: (s: SortPref) => void;
  className?: string;
}) {
  const active = sort?.sort === k;
  if (!onSort || !sort) return <span className={className}>{label}</span>;
  return (
    <button
      type="button"
      onClick={() => onSort({ sort: k, order: active && sort.order === "asc" ? "desc" : "asc" })}
      className={cn(
        "inline-flex items-center gap-1 rounded px-1 -mx-1 hover:text-ink",
        active && "font-medium text-ink",
        className,
      )}
      aria-sort={active ? (sort.order === "asc" ? "ascending" : "descending") : undefined}
    >
      {label}
      {active && (sort.order === "asc" ? <ArrowUp className="size-3.5" /> : <ArrowDown className="size-3.5" />)}
    </button>
  );
}

interface RowCtx<T extends BrowserNode> {
  props: Pick<NodeBrowserProps<T>, "selection" | "onSelection" | "onOpen" | "menuFor" | "dnd" | "showLocation" | "onLocation">;
  selectedItems: T[];
  focused: boolean;
  coarse: boolean;
  onRowClick: (e: MouseEvent, n: T) => void;
  onRowContext: (n: T) => void;
  dragLabel: (n: T) => string;
}

function useRowHandlers<T extends BrowserNode>(n: T, ctx: RowCtx<T>) {
  const { props } = ctx;
  const selected = props.selection.selected.has(n.id);
  const drop = useFolderDrop(props.dnd && n.kind === "dir" ? { id: n.id, name: n.name } : null);
  const targets = selected ? ctx.selectedItems : [n];
  return {
    selected,
    drop,
    entries: () => props.menuFor(targets),
    rowProps: {
      "data-id": n.id,
      role: "option" as const,
      "aria-selected": selected,
      draggable: props.dnd && !ctx.coarse,
      onDragStart: (e: DragEvent) => startNodeDrag(e, targets, ctx.dragLabel(n)),
      onDragEnd: endNodeDrag,
      onClick: (e: MouseEvent) => ctx.onRowClick(e, n),
      onDoubleClick: () => !ctx.coarse && props.onOpen(n),
      onContextMenu: () => ctx.onRowContext(n),
      ...drop.props,
    },
  };
}

function ListRowView<T extends BrowserNode>({ n, ctx, mobile }: { n: T; ctx: RowCtx<T>; mobile: boolean }) {
  const { t, i18n } = useTranslation();
  const { props } = ctx;
  const { selected, drop, entries, rowProps } = useRowHandlers(n, ctx);
  const isFocus = ctx.focused && props.selection.focus === n.id;
  const anySelected = props.selection.selected.size > 0;
  const meta = (
    <>
      {nodeSize(n) !== null && (
        <>
          <span className="tabular">{formatNodeSize(n, i18n.language)}</span>
          <span aria-hidden>·</span>
        </>
      )}
      <span className="tabular">{formatDate(n.modified_at, i18n.language)}</span>
    </>
  );
  return (
    <ContextMenu entries={entries}>
      <div
        {...rowProps}
        className={cn(
          "group relative grid h-full items-center gap-3 rounded-lg px-2 text-sm transition-colors duration-75 select-none",
          mobile
            ? anySelected
              ? "grid-cols-[auto_minmax(0,1fr)_auto]"
              : "grid-cols-[minmax(0,1fr)_auto]"
            : props.showLocation
              ? "grid-cols-[20px_minmax(0,1fr)_minmax(0,0.7fr)_112px_88px_32px]"
              : "grid-cols-[20px_minmax(0,1fr)_24px_128px_96px_32px]",
          selected ? "bg-accent-soft" : "hover:bg-hover",
          drop.over && "bg-accent-soft ring-1 ring-accent ring-inset",
          isFocus && "ring-1 ring-accent-line ring-inset",
        )}
      >
        {!mobile && (
          <Checkbox
            checked={selected}
            onCheckedChange={() => props.onSelection(toggle(props.selection, n.id))}
            label={t("browser.select", { name: n.name })}
            tabIndex={-1}
            className={cn(!selected && !anySelected && "opacity-0 group-hover:opacity-100 focus-visible:opacity-100")}
          />
        )}
        {mobile && anySelected ? (
          <Checkbox
            checked={selected}
            onCheckedChange={() => props.onSelection(toggle(props.selection, n.id))}
            label={t("browser.select", { name: n.name })}
            tabIndex={-1}
            className="ml-1"
          />
        ) : null}
        <div className="flex min-w-0 items-center gap-3">
          <FileIcon node={n} size={mobile ? "lg" : "md"} />
          <div className="min-w-0">
            <div className="flex min-w-0 items-center gap-1.5">
              <span className="truncate" title={n.name}>
                {n.name}
              </span>
              <FlagMarks node={n} />
              {n.encrypted && n.kind === "file" && !mobile && (
                <Lock className="size-3 shrink-0 text-ink-3" aria-label={t("details.encrypted")} />
              )}
            </div>
            {mobile && (
              <div className="mt-0.5 flex items-center gap-1.5 text-xs text-ink-2">
                {n.kind === "file" && n.status === "caption_pending" && <CloudCog className="anim-pulse size-3.5 text-warn" />}
                {meta}
                {props.showLocation && n.parent_path && <span className="truncate">· {n.parent_path}</span>}
              </div>
            )}
          </div>
        </div>
        {!mobile && props.showLocation && (
          <button
            type="button"
            className="truncate text-left text-xs text-ink-2 hover:text-accent hover:underline"
            onClick={(e) => {
              e.stopPropagation();
              props.onLocation?.(n);
            }}
            title={n.parent_path}
          >
            {n.parent_path || "/"}
          </button>
        )}
        {!mobile && !props.showLocation && <StatusIcon node={n} />}
        {!mobile && <span className="text-xs text-ink-2 tabular">{formatDate(n.modified_at, i18n.language)}</span>}
        {!mobile && (
          <span className="text-right text-xs text-ink-2 tabular" title={folderSizeNote(n, t, i18n.language)}>
            {formatNodeSize(n, i18n.language)}
          </span>
        )}
        <RowMenuButton entries={entries} name={n.name} />
      </div>
    </ContextMenu>
  );
}

/** Subtle star / archived / hidden markers shown next to a name. */
function FlagMarks({ node }: { node: DriveNode }) {
  const { t } = useTranslation();
  if (!node.is_starred && !node.is_archived && !node.is_hidden) return null;
  return (
    <span className="inline-flex shrink-0 items-center gap-1">
      {node.is_starred && <Star className="size-3.5 fill-amber-400 text-amber-400" aria-label={t("flags.starred")} />}
      {node.is_archived && <Archive className="size-3 text-ink-3" aria-label={t("flags.archived")} />}
      {node.is_hidden && <EyeOff className="size-3 text-ink-3" aria-label={t("flags.hidden")} />}
    </span>
  );
}

function RowMenuButton({ entries, name }: { entries: () => MenuEntry[]; name: string }) {
  const { t } = useTranslation();
  return (
    <DropdownMenu
      align="end"
      entries={entries}
      trigger={
        <button
          type="button"
          tabIndex={-1}
          aria-label={t("browser.actionsFor", { name })}
          onClick={(e) => e.stopPropagation()}
          onDoubleClick={(e) => e.stopPropagation()}
          className="inline-flex size-8 items-center justify-center rounded-md text-ink-3 opacity-100 hover:bg-press hover:text-ink md:opacity-0 md:group-hover:opacity-100 md:group-aria-selected:opacity-100 data-[state=open]:opacity-100"
        >
          <MoreVertical className="size-4" />
        </button>
      }
    />
  );
}

function FolderChipView<T extends BrowserNode>({ n, ctx }: { n: T; ctx: RowCtx<T> }) {
  const { i18n } = useTranslation();
  const { props } = ctx;
  const { selected, drop, entries, rowProps } = useRowHandlers(n, ctx);
  const isFocus = ctx.focused && props.selection.focus === n.id;
  return (
    <ContextMenu entries={entries}>
      <div
        {...rowProps}
        className={cn(
          "group flex h-12 min-w-0 items-center gap-3 rounded-xl border px-3 text-sm font-medium transition-colors select-none",
          selected ? "border-accent-line bg-accent-soft" : "border-line bg-raised hover:bg-hover",
          drop.over && "border-accent bg-accent-soft",
          isFocus && "ring-1 ring-accent-line",
        )}
      >
        <FileIcon node={n} />
        <div className="min-w-0 flex-1">
          <div className="truncate" title={n.name}>
            {n.name}
          </div>
          {nodeSize(n) !== null && (
            <div className="text-2xs font-normal text-ink-2 tabular">{formatNodeSize(n, i18n.language)}</div>
          )}
        </div>
        <FlagMarks node={n} />
        <RowMenuButton entries={entries} name={n.name} />
      </div>
    </ContextMenu>
  );
}

function FileCardView<T extends BrowserNode>({ n, ctx }: { n: T; ctx: RowCtx<T> }) {
  const { i18n } = useTranslation();
  const { props } = ctx;
  const { selected, entries, rowProps } = useRowHandlers(n, ctx);
  const isFocus = ctx.focused && props.selection.focus === n.id;
  return (
    <ContextMenu entries={entries}>
      <div
        {...rowProps}
        className={cn(
          "group flex h-[176px] min-w-0 flex-col rounded-xl border p-1.5 transition-colors select-none",
          selected ? "border-accent-line bg-accent-soft" : "border-line bg-raised hover:bg-hover",
          isFocus && "ring-1 ring-accent-line",
        )}
      >
        <div
          className={cn(
            "flex flex-1 items-center justify-center rounded-lg",
            selected ? "bg-[color-mix(in_srgb,var(--accent)_8%,transparent)]" : "bg-shelf",
          )}
        >
          <FileIcon node={n} size="xl" />
        </div>
        <div className="flex items-center gap-2 px-1.5 pt-2 pb-0.5">
          <div className="min-w-0 flex-1">
            <div className="truncate text-sm font-medium" title={n.name}>
              {n.name}
            </div>
            <div className="mt-0.5 flex items-center gap-1.5 text-2xs text-ink-2 tabular">
              <FlagMarks node={n} />
              <StatusIcon node={n} />
              {formatBytes(n.size, i18n.language)}
            </div>
          </div>
          <RowMenuButton entries={entries} name={n.name} />
        </div>
      </div>
    </ContextMenu>
  );
}

const ListRow = memo(ListRowView) as typeof ListRowView;
const FolderChip = memo(FolderChipView) as typeof FolderChipView;
const FileCard = memo(FileCardView) as typeof FileCardView;

type GridRow<T> =
  | { type: "section"; label: string; key: string }
  | { type: "chips"; items: T[]; key: string }
  | { type: "cards"; items: T[]; key: string };

/** Virtualized list/grid with Drive-style selection, keyboard and context menus. */
export function NodeBrowser<T extends BrowserNode>(props: NodeBrowserProps<T>) {
  const { t, i18n } = useTranslation();
  const { items, view, selection, onSelection, onOpen, menuFor, dnd, showLocation, onLocation } = props;
  const scrollRef = useRef<HTMLDivElement>(null);
  const [focused, setFocused] = useState(false);
  const [width, setWidth] = useState(800);
  const mobile = !useMediaQuery("(min-width: 768px)");
  const coarse = useMediaQuery("(pointer: coarse)");

  useLayoutEffect(() => {
    const el = scrollRef.current;
    if (!el) return;
    const ro = new ResizeObserver(([entry]) => setWidth(entry!.contentRect.width));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  const order = useMemo(() => items.map((n) => n.id), [items]);
  const byId = useMemo(() => new Map(items.map((n) => [n.id, n])), [items]);
  const selectedItems = useMemo(
    () => [...selection.selected].map((id) => byId.get(id)).filter((n): n is T => !!n),
    [selection.selected, byId],
  );

  const cols = Math.max(2, Math.floor((width - 8) / 184));
  const gridRows = useMemo<GridRow<T>[]>(() => {
    if (view !== "grid") return [];
    const dirs = items.filter((n) => n.kind === "dir");
    const files = items.filter((n) => n.kind === "file");
    const rows: GridRow<T>[] = [];
    if (dirs.length) {
      rows.push({ type: "section", label: t("browser.folders"), key: "s-d" });
      for (let i = 0; i < dirs.length; i += cols) rows.push({ type: "chips", items: dirs.slice(i, i + cols), key: `d${i}` });
    }
    if (files.length) {
      if (dirs.length) rows.push({ type: "section", label: t("browser.files"), key: "s-f" });
      for (let i = 0; i < files.length; i += cols) rows.push({ type: "cards", items: files.slice(i, i + cols), key: `f${i}` });
    }
    return rows;
  }, [items, view, cols, t]);

  const rowHeight = mobile ? LIST_ROW_MOBILE : LIST_ROW;
  const count = view === "grid" ? gridRows.length : items.length;
  const virtualizer = useVirtualizer({
    count,
    getScrollElement: () => scrollRef.current,
    estimateSize: (i) => {
      if (view !== "grid") return rowHeight;
      const row = gridRows[i];
      return row?.type === "section" ? SECTION_ROW : row?.type === "chips" ? CHIP_ROW : CARD_ROW;
    },
    overscan: 10,
    getItemKey: (i) => (view === "grid" ? (gridRows[i]?.key ?? i) : (items[i]?.id ?? i)),
  });
  useEffect(() => virtualizer.measure(), [view, mobile, cols, virtualizer]);

  // Load the next page as the end comes into view.
  const virtualItems = virtualizer.getVirtualItems();
  const lastIndex = virtualItems[virtualItems.length - 1]?.index ?? 0;
  const { hasMore, loadMore, loadingMore } = props;
  useEffect(() => {
    if (hasMore && !loadingMore && lastIndex >= count - 15) loadMore?.();
  }, [hasMore, loadingMore, lastIndex, count, loadMore]);

  const scrollToId = useCallback(
    (id: string) => {
      if (view === "grid") {
        const idx = gridRows.findIndex((r) => r.type !== "section" && r.items.some((n) => n.id === id));
        if (idx >= 0) virtualizer.scrollToIndex(idx, { align: "auto" });
      } else {
        const idx = order.indexOf(id);
        if (idx >= 0) virtualizer.scrollToIndex(idx, { align: "auto" });
      }
    },
    [view, gridRows, order, virtualizer],
  );

  const onRowClick = useCallback(
    (e: MouseEvent, n: T) => {
      e.stopPropagation();
      if (coarse && !e.shiftKey && !e.ctrlKey && !e.metaKey) {
        // Touch: tap opens; once something is selected, taps toggle.
        if (selection.selected.size > 0) onSelection(toggle(selection, n.id));
        else onOpen(n);
        return;
      }
      onSelection(select(selection, order, n.id, { shift: e.shiftKey, toggle: e.ctrlKey || e.metaKey }));
    },
    [coarse, selection, onSelection, order, onOpen],
  );

  const onRowContext = useCallback(
    (n: T) => {
      if (!selection.selected.has(n.id)) onSelection(select(selection, order, n.id, { shift: false, toggle: false }));
    },
    [selection, onSelection, order],
  );

  const dragLabel = useCallback(
    (n: T) => {
      const c = selection.selected.has(n.id) ? selection.selected.size : 1;
      return c === 1 ? n.name : t("browser.itemsCount", { count: c, formatted: formatNumber(c, i18n.language) });
    },
    [selection.selected, t, i18n.language],
  );

  const ctx = useMemo<RowCtx<T>>(
    () => ({
      props: { selection, onSelection, onOpen, menuFor, dnd, showLocation, onLocation },
      selectedItems, focused, coarse, onRowClick, onRowContext, dragLabel,
    }),
    [selection, onSelection, onOpen, menuFor, dnd, showLocation, onLocation,
      selectedItems, focused, coarse, onRowClick, onRowContext, dragLabel],
  );

  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    if ((e.target as HTMLElement).closest("input,textarea")) return;
    if (props.onShortcut?.(e, selectedItems)) {
      e.preventDefault();
      return;
    }
    const mod = e.ctrlKey || e.metaKey;
    let step = 0;
    const page = Math.max(1, Math.floor((scrollRef.current?.clientHeight ?? 400) / rowHeight) - 1);
    switch (e.key) {
      case "ArrowDown":
        step = view === "grid" ? cols : 1;
        break;
      case "ArrowUp":
        step = view === "grid" ? -cols : -1;
        break;
      case "ArrowRight":
        step = view === "grid" ? 1 : 0;
        break;
      case "ArrowLeft":
        step = view === "grid" ? -1 : 0;
        break;
      case "PageDown":
        step = page;
        break;
      case "PageUp":
        step = -page;
        break;
      case "Home":
        step = -order.length;
        break;
      case "End":
        step = order.length;
        break;
      case "Enter": {
        const n = selection.focus ? byId.get(selection.focus) : selectedItems[0];
        if (n) props.onOpen(n);
        e.preventDefault();
        return;
      }
      case " ":
        if (selection.focus) onSelection(toggle(selection, selection.focus));
        e.preventDefault();
        return;
      case "Escape":
        if (selection.selected.size) {
          onSelection({ selected: new Set(), anchor: null, focus: selection.focus });
          e.preventDefault();
        }
        return;
      case "a":
      case "A":
        if (mod) {
          onSelection(selectAll(order));
          e.preventDefault();
        }
        return;
      default:
        return;
    }
    if (step === 0) return;
    e.preventDefault();
    const next = moveFocus(selection, order, step, e.shiftKey);
    onSelection(next);
    if (next.focus) scrollToId(next.focus);
  };

  const listHeader = !mobile && view === "list" && (
    <div
      className={cn(
        "sticky top-0 z-10 grid h-9 items-center gap-3 border-b border-line bg-paper px-2 text-xs text-ink-2",
        props.showLocation
          ? "grid-cols-[20px_minmax(0,1fr)_minmax(0,0.7fr)_112px_88px_32px]"
          : "grid-cols-[20px_minmax(0,1fr)_24px_128px_96px_32px]",
      )}
      role="row"
    >
      <Checkbox
        checked={
          items.length > 0 && selection.selected.size === items.length
            ? true
            : selection.selected.size > 0
              ? "indeterminate"
              : false
        }
        onCheckedChange={(v) => onSelection(v ? selectAll(order) : { selected: new Set(), anchor: null, focus: null })}
        label={t("browser.selectAll")}
        tabIndex={-1}
      />
      <SortHeader label={t("browser.name")} k="name" sort={props.sort} onSort={props.onSort} />
      {props.showLocation ? <span>{t("browser.location")}</span> : <span><span className="sr-only">{t("browser.status")}</span></span>}
      <SortHeader label={t("browser.modified")} k="modified" sort={props.sort} onSort={props.onSort} />
      <SortHeader label={t("browser.size")} k="size" sort={props.sort} onSort={props.onSort} className="justify-self-end" />
      <span />
    </div>
  );

  const body = (
    <div
      ref={scrollRef}
      tabIndex={0}
      role="listbox"
      aria-multiselectable
      aria-label={props.label}
      onKeyDown={onKeyDown}
      onFocus={() => setFocused(true)}
      onBlur={(e) => {
        if (!e.currentTarget.contains(e.relatedTarget as Node)) setFocused(false);
      }}
      onClick={(e) => {
        if (e.target === e.currentTarget || (e.target as HTMLElement).dataset.blank !== undefined) {
          onSelection({ selected: new Set(), anchor: null, focus: null });
        }
      }}
      className="scroll-thin relative min-h-0 flex-1 overflow-y-auto px-2 pb-24 outline-none focus-visible:shadow-none md:px-3 md:pb-6"
    >
      {listHeader}
      <div data-blank style={{ height: virtualizer.getTotalSize(), position: "relative" }}>
        {virtualItems.map((v) => {
          const style = {
            position: "absolute" as const,
            top: 0,
            left: 0,
            width: "100%",
            height: v.size,
            transform: `translateY(${v.start}px)`,
          };
          if (view !== "grid") {
            const n = items[v.index]!;
            return (
              <div key={v.key} style={style} className="py-px">
                <ListRow n={n} ctx={ctx} mobile={mobile} />
              </div>
            );
          }
          const row = gridRows[v.index]!;
          if (row.type === "section") {
            return (
              <div key={v.key} style={style} className="flex items-end px-1 pb-2 text-xs font-medium text-ink-2" data-blank>
                {row.label}
              </div>
            );
          }
          return (
            <div
              key={v.key}
              style={{ ...style, gridTemplateColumns: `repeat(${cols}, minmax(0, 1fr))` }}
              className="grid gap-2.5 pb-2.5"
              data-blank
            >
              {row.items.map((n) =>
                row.type === "chips" ? <FolderChip key={n.id} n={n} ctx={ctx} /> : <FileCard key={n.id} n={n} ctx={ctx} />,
              )}
            </div>
          );
        })}
      </div>
      {loadingMore && (
        <div className="flex justify-center py-3">
          <Spinner />
        </div>
      )}
    </div>
  );

  return props.backgroundMenu ? <ContextMenu entries={props.backgroundMenu}>{body}</ContextMenu> : body;
}

export function ListSkeleton({ rows = 8 }: { rows?: number }) {
  return (
    <div className="px-3 pt-11" aria-hidden>
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className="flex h-10 items-center gap-3 px-2">
          <div className="skeleton size-[22px] rounded-[5px]" />
          <div className="skeleton h-3" style={{ width: `${30 + ((i * 37) % 40)}%` }} />
          <div className="ml-auto skeleton h-3 w-16" />
          <div className="skeleton h-3 w-12" />
        </div>
      ))}
    </div>
  );
}

